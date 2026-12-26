package tui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

// Config wires the TUI to a harness.
type Config struct {
	// Host is what the UI can ask the harness to do. Required.
	Host Host
	// In and Out default to stdin and stdout.
	In, Out *os.File
	// Title is the window title.
	Title string
	// FirstSession, when set, is created at launch and revealed once the
	// startup Fold M unfold completes (or immediately when animation is off).
	FirstSession bool
	// Scrubber removes known credential values from everything on its way to
	// the frame. Optional only in the sense that an empty one is used when it
	// is nil; a caller that has resolved credentials must pass the scrubber
	// armed from them, because this face has no other backstop. The line
	// renderer and the JSON sink both take one for the same reason.
	Scrubber *credentials.Scrubber
	// PauseInterrupt suppresses process-level SIGINT cancellation while an
	// external interactive program owns the terminal (so Ctrl+C stays inside
	// the editor). Optional; when set, it is called before RunExternal leaves
	// raw mode and the returned resume function is deferred to run after
	// RunExternal re-enters raw mode.
	PauseInterrupt func() (resume func())
}

// sessionCoordinator serializes turn execution, cancellation, and close
// teardown for a single session.
type sessionCoordinator struct {
	state         SessionLifecycle
	cancel        context.CancelFunc
	turnDone      chan struct{}
	closeInFlight bool
}

// Runner owns the terminal, the painter, and the loop.
type Runner struct {
	cfg     Config
	term    *term.Terminal
	painter *render.Painter
	reader  *input.Reader
	app     *App

	// actions is the loop's inbox. The loop is its only consumer, so the loop
	// never sends to it with a blocking send: see loopPost.
	actions chan Action
	// local holds actions the loop raised for itself that found actions full.
	// Only the loop goroutine touches it; apply drains it before returning.
	local []Action
	// turns counts live turn goroutines, so shutdown can wait for them.
	turns sync.WaitGroup
	// editors counts an active external editor goroutine so shutdown waits for
	// terminal mode restoration before Stop runs.
	editors sync.WaitGroup

	mu       sync.Mutex
	sessions map[string]*sessionCoordinator
	// closeDrainTimeout overrides turnDrainTimeout for EffectCloseSession when
	// set (used by tests).
	closeDrainTimeout time.Duration
	// savedStderr and stderrWriter hold the capture installed for the run.
	savedStderr  *os.File
	stderrWriter *os.File
	// done closes when the runner stops. Every producer outside the loop
	// selects on it (see post), because after the stop nothing drains actions.
	done chan struct{}

	focused   bool
	ttyPaused bool

	// panics holds the report of each turn that panicked, written to the real
	// stderr once the terminal has been given back. See guardTurn.
	panics []string
}

// New builds a runner.
func New(cfg Config) (*Runner, error) {
	if cfg.Host == nil {
		return nil, errors.New("tui: a host is required; the UI performs nothing on its own")
	}
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.Scrubber == nil {
		cfg.Scrubber = credentials.NewScrubber()
	}
	t := term.New(cfg.In, cfg.Out)
	if !t.IsTerminal() {
		return nil, term.ErrNotATerminal
	}
	th := PickTheme(t.Profile(), t.Unicode())
	return &Runner{
		cfg:      cfg,
		term:     t,
		app:      newAppFor(th, cfg.Host, t.Profile(), t.Unicode()),
		actions:  make(chan Action, 512),
		sessions: map[string]*sessionCoordinator{},
		done:     make(chan struct{}),
		focused:  true,
	}, nil
}

// Sink returns an event sink that feeds a session's transcript.
//
// It is a ui.Sink like any other, which is the point: the harness writes to it
// exactly as it writes to the line renderer or the JSON face, and knows nothing
// about the terminal.
//
// Events go onto the queue as the harness wrote them. Cleaning happens in
// apply, on the way into the app, because this sink is one of several producers
// — the approval seam, captured stderr and the turn's own error are others —
// and each of them cleaning for itself is how three of the four came to be
// missed.
func (r *Runner) Sink(sessionID string) ui.Sink {
	return ui.SinkFunc(func(e ui.Event) {
		e = stampedEvent(e, time.Now())
		// A blocking send is deliberate while the runner is live: dropping an
		// event would leave a transcript that is missing something that
		// happened. It cannot deadlock the loop, because the loop never blocks
		// on this queue itself (its own sends go through loopPost) and drains
		// it continuously; and once the runner stops it returns rather than
		// parking its goroutine on a queue nobody will ever read.
		r.post(ActionEvent{SessionID: sessionID, Event: e})
	})
}

// stampedEvent gives an event that carries no time the time it was seen.
func stampedEvent(e ui.Event, now time.Time) ui.Event {
	if e.At.IsZero() {
		e.At = now.UTC()
	}
	return e
}

// Approver returns an approval seam bound to a session.
func (r *Runner) Approver(sessionID string) ui.Approver {
	return &Approver{SessionID: sessionID, Actions: r.actions, Done: r.done}
}

// Stopped is closed when the run ends and nothing reads actions any more.
func (r *Runner) Stopped() <-chan struct{} { return r.done }

// Send injects an action from outside the loop.
func (r *Runner) Send(a Action) { r.post(a) }

// post queues an action from a goroutine other than the loop's. It blocks
// while the runner is live, so nothing a producer reports is lost, and gives
// up when the runner stops.
func (r *Runner) post(a Action) {
	select {
	case r.actions <- a:
	case <-r.done:
	}
}

// loopPost queues an action the loop raises for itself. The loop is the only
// consumer of actions, so a blocking send here deadlocks the whole UI as soon
// as other sessions' streams have filled the queue. It sends without blocking
// and keeps the overflow in r.local, which apply drains before it returns.
// Loop goroutine only.
func (r *Runner) loopPost(a Action) {
	select {
	case r.actions <- a:
	default:
		r.local = append(r.local, a)
	}
}

// localQueued reports how many loop-raised actions are waiting in r.local.
func (r *Runner) localQueued() int { return len(r.local) }

// drainLocal applies the actions the loop queued for itself.
func (r *Runner) drainLocal(ctx context.Context) {
	for len(r.local) > 0 {
		a := r.local[0]
		r.local = r.local[1:]
		r.apply(ctx, a)
	}
}

// turnDrainTimeout bounds how long quitting waits for cancelled turns to
// finish saving their logs.
const turnDrainTimeout = 15 * time.Second

func (r *Runner) coordinatorLocked(sessionID string) *sessionCoordinator {
	if r.sessions == nil {
		r.sessions = map[string]*sessionCoordinator{}
	}
	sc := r.sessions[sessionID]
	if sc == nil {
		sc = &sessionCoordinator{state: SessionActive}
		r.sessions[sessionID] = sc
	}
	return sc
}

func (r *Runner) pruneCoordinatorLocked(sessionID string) {
	sc := r.sessions[sessionID]
	if sc != nil && sc.state == SessionActive && sc.cancel == nil && sc.turnDone == nil && !sc.closeInFlight {
		delete(r.sessions, sessionID)
	}
}

// shutdownTurns cancels every running turn and waits, up to d, for their
// goroutines. A turn's own tail persists its session, so waiting is what
// gets the cancelled turn's log onto disk before the caller releases the
// session's lease. A turn that outlives d is reported, not waited on forever.
func (r *Runner) shutdownTurns(d time.Duration) error {
	r.mu.Lock()
	ids := make([]string, 0, len(r.sessions))
	for id, sc := range r.sessions {
		if sc.cancel != nil {
			ids = append(ids, id)
			sc.cancel()
		}
	}
	r.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		r.cfg.Host.Cancel(id)
	}
	if !r.waitTurns(d) {
		r.mu.Lock()
		n := 0
		for _, sc := range r.sessions {
			if sc.cancel != nil {
				n++
			}
		}
		r.mu.Unlock()
		return fmt.Errorf("tui: %d turn(s) still running %s after quit; their logs may not be saved", n, d)
	}
	return nil
}

// waitTurns waits up to d for every turn goroutine and reports whether they
// all finished.
func (r *Runner) waitTurns(d time.Duration) bool {
	finished := make(chan struct{})
	go func() { r.turns.Wait(); close(finished) }()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-finished:
		return true
	case <-timer.C:
		return false
	}
}

// Busy lists the sessions with a turn in flight, excluding one.
//
// The exclusion is not a convenience: a slash command is itself run as a turn,
// so a command that asked "is anything running" without discounting its own
// caller would always answer yes. What the caller wants to know is whether it
// is alone — which is the question behind "a safety flag may only be moved
// outside a running turn". The registry is one object shared by every session,
// so a setting moved while another session is mid-turn changes the rules that
// turn is being judged by, halfway through.
func (r *Runner) Busy(exclude string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id, sc := range r.sessions {
		if id != exclude && sc.cancel != nil {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// frame bounds are the two ends of the redraw budget. Below minFrame a burst of
// streamed deltas would repaint faster than a terminal can show, which costs
// bandwidth and produces tearing over ssh; above maxIdle an animation stalls.
const (
	minFrame = 8 * time.Millisecond
	tickRate = 100 * time.Millisecond
	// maxActionDrain bounds how many queued harness actions the UI loop drains
	// per iteration before yielding to terminal input and frame painting.
	maxActionDrain = 64
)

// Run drives the UI until the operator quits or ctx is cancelled.
func (r *Runner) Run(ctx context.Context) (err error) {
	if err := r.term.Start(term.Options{
		AltScreen: true, Mouse: true, Motion: true, BracketedPaste: true, Focus: true, KittyKeyboard: true, Title: r.cfg.Title,
	}); err != nil {
		return err
	}
	// Start asked the host terminal for its background. When it answered, its
	// polarity replaces the environment's guess before the first frame, so a
	// light terminal without COLORFGBG is not painted with the dark theme.
	if light, known := r.term.MeasuredLightBackground(); known {
		r.app.Theme = PickThemeFor(r.term.Profile(), r.term.Unicode(), light)
	}
	r.app.Theme.Graphics = r.term.Graphics()
	if cwd, cwdErr := os.Getwd(); cwdErr == nil {
		r.app.Theme.WorkspaceRoot = cwd
	}
	// Registered first so it runs last: the producers are released (done is
	// closed) and the terminal is back before the wait, and a turn cancelled by
	// quitting finishes persisting before Run returns, which is before the
	// caller releases the sessions' leases.
	defer func() {
		if drainErr := r.shutdownTurns(turnDrainTimeout); drainErr != nil && err == nil {
			err = drainErr
		}
		// Last, so a turn that panicked while quitting is in it too.
		r.reportPanics()
	}()
	// Three registrations for one teardown. A panic here leaves the terminal in
	// raw mode on the alternate screen, where the shell that regains it shows
	// nothing the user types.
	defer func() {
		if rec := recover(); rec != nil {
			// Order matters: the terminal is restored and stderr is put back
			// before the panic resumes, or the trace is written in raw mode
			// onto an alternate screen that is about to be discarded.
			r.restoreStderr()
			_ = r.term.Stop()
			panic(rec)
		}
		if stopErr := r.term.Stop(); err == nil {
			err = stopErr
		}
	}()
	defer r.editors.Wait()

	// Anything written to stderr while the UI owns the screen lands on top of
	// the frame, and the painter — which believes it knows what every cell
	// holds — will not repaint over it. A stray log line from a dependency, or
	// a diagnostic from the harness itself, corrupts the display until
	// something forces a full redraw.
	//
	// So stderr is captured and turned into events. Nothing is lost; it is
	// shown inside the UI instead of over it, and the real stderr is restored
	// before any panic can need it.
	restoreStderr := r.captureStderr()
	defer restoreStderr()

	w, h := r.term.Size()
	r.painter = newFramePainter(w, h, r.term.Profile(), r.term.Graphics())
	// Through apply rather than straight to Dispatch, so apply is the only way
	// an action reaches the app. A second door is a second place for the
	// cleaning that happens there to be skipped.
	r.apply(ctx, ActionResize{W: w, H: h})

	r.reader = input.NewReader(r.cfg.In)
	go r.reader.Run()
	defer func() {
		if r.reader != nil {
			r.reader.Close()
		}
	}()
	defer close(r.done)

	if r.cfg.FirstSession {
		r.app.HoldLaunchSplash()
		r.runEffect(ctx, EffectNewSession{})
	}

	if err := r.draw(); err != nil {
		return err
	}

	ticker := time.NewTicker(tickRate)
	defer ticker.Stop()

	var (
		dirty     = false
		lastDraw  = time.Now()
		frameWait <-chan time.Time
		frameT    *time.Timer
		decoder   inputDecoder
	)
	armFrame := func(d time.Duration) {
		if frameT != nil {
			frameT.Stop()
		}
		frameT = time.NewTimer(d)
		frameWait = frameT.C
	}
	defer func() {
		if frameT != nil {
			frameT.Stop()
		}
	}()

	handleInput := func(ev input.Event, ok bool) (done bool, retErr error) {
		if !ok {
			return true, nil
		}
		if e, isErr := ev.(input.Error); isErr {
			if errors.Is(e.Err, io.EOF) {
				return true, nil
			}
			return true, e.Err
		}
		moved := false
		for _, act := range decoder.actions(ev) {
			r.apply(ctx, act)
			moved = true
		}
		if moved {
			dirty = true
		}
		return false, nil
	}

	for !r.app.Quitting() {
		var readerEvents <-chan input.Event
		if r.reader != nil && !r.ttyPaused {
			readerEvents = r.reader.Events()
		}
		select {
		case ev, ok := <-readerEvents:
			if done, err := handleInput(ev, ok); done {
				return err
			}

		case act := <-r.actions:
			r.apply(ctx, act)
			dirty = true

		case <-ticker.C:
			r.apply(ctx, ActionTick{})
			if r.app.TickMoved() {
				dirty = true
			}

		case <-r.term.Resized():
			r.syncTermSize(ctx, false)
			dirty = true

		case <-r.term.Resumed():
			r.syncTermSize(ctx, true)
			dirty = true

		case <-frameWait:
			frameWait = nil

		case <-ctx.Done():
			return ctx.Err()
		}

		if !dirty {
			continue
		}
		// Coalesce: drain up to maxActionDrain queued actions before painting,
		// yielding immediately if terminal input arrives so event bursts never
		// starve Ctrl+C or freeze frame updates.
		if r.reader != nil && !r.ttyPaused {
			readerEvents = r.reader.Events()
		} else {
			readerEvents = nil
		}
		if ev, ok, hasInput := r.drainActions(ctx, readerEvents); hasInput {
			if done, err := handleInput(ev, ok); done {
				return err
			}
		}

		if since := time.Since(lastDraw); since < minFrame {
			armFrame(minFrame - since)
			continue
		}
		if err := r.draw(); err != nil {
			return err
		}
		lastDraw = time.Now()
		dirty = false
	}
	return nil
}

// drainActions drains up to maxActionDrain queued actions from r.actions,
// checking readerEvents non-blockingly so terminal input (such as Ctrl+C) is
// never starved by a sustained burst of harness events.
func (r *Runner) drainActions(
	ctx context.Context,
	readerEvents <-chan input.Event,
) (ev input.Event, ok bool, hasInput bool) {
	for range maxActionDrain {
		if r.app != nil && r.app.Quitting() {
			return nil, false, false
		}
		if readerEvents != nil && !r.ttyPaused {
			select {
			case ev, ok = <-readerEvents:
				return ev, ok, true
			default:
			}
		}
		select {
		case act := <-r.actions:
			r.apply(ctx, act)
		default:
			return nil, false, false
		}
	}
	if readerEvents != nil && !r.ttyPaused {
		select {
		case ev, ok = <-readerEvents:
			return ev, ok, true
		default:
		}
	}
	return nil, false, false
}

// syncTermSize queries the current terminal dimensions, resizes (and optionally
// invalidates) the painter, and dispatches ActionResize to the app.
func (r *Runner) syncTermSize(ctx context.Context, invalidate bool) {
	if r.term != nil {
		w, h := r.term.Size()
		if r.painter != nil {
			r.painter.Resize(w, h)
			if invalidate {
				r.painter.Invalidate()
			}
		}
		r.apply(ctx, ActionResize{W: w, H: h})
	} else if invalidate && r.painter != nil {
		r.painter.Invalidate()
	}
}

// apply dispatches an action and runs whatever effects it asked for.
//
// Everything the loop shows enters through here — the harness's event sink, the
// approval seam, captured stderr, a session title from the store, the error a
// turn ended with — so this is where untrusted text is cleaned. One choke point
// rather than a Sanitize call at each of the several dozen places the app draws
// a string: the call sites are where this was missed in the first place, and a
// new one added tomorrow would miss it again.
func (r *Runner) apply(ctx context.Context, act Action) {
	switch t := act.(type) {
	case ActionFocus:
		r.focused = t.In
	case actionClipboardFallback:
		r.emitOSC52(t.Text, t.Label, os.Getenv)
		return
	case actionEditorDone:
		r.ttyPaused = false
		if r.cfg.In != nil && r.reader != nil {
			r.reader = input.NewReader(r.cfg.In)
			go r.reader.Run()
		}
		r.syncTermSize(ctx, true)
		if t.Err != nil {
			r.loopPost(ActionNotice{Text: "external editor failed: " + t.Err.Error(), Status: StatusWarn})
			return
		}
		if t.Edited == t.Initial {
			r.loopPost(ActionNotice{Text: "external editor: draft unchanged", Status: StatusInfo})
			return
		}
		clean, _ := sanitizeInputText(t.Edited, maxExternalEditorBytes)
		r.loopPost(ActionSetDraft{SessionID: t.SessionID, Text: clean})
		return
	case ActionApprovalRequest:
		// A parked request no view can show yet is sent again: say it once, when
		// there is a card to answer.
		shown := t.Unanswered == nil || (r.app != nil && r.app.viewByID(t.SessionID) != nil)
		if shown && !r.focused && !r.ttyPaused {
			r.term.Notify("MANVI: Approval Required", t.Request.Rule+" ("+t.Request.SubjectLabel()+")")
		}
	case ActionTurnEnded:
		if !r.focused && !r.ttyPaused {
			switch {
			case t.Canceled:
				r.term.Notify("MANVI: Turn Cancelled", "Session "+t.SessionID+" cancelled")
			case t.Err != nil:
				r.term.Notify("MANVI: Turn Failed", "Session "+t.SessionID+" failed")
			default:
				r.term.Notify("MANVI: Turn Finished", "Session "+t.SessionID+" completed")
			}
		}
	}
	for _, e := range r.app.admit(r.cfg.Scrubber, act) {
		r.runEffect(ctx, e)
	}
	r.drainLocal(ctx)
}

// cleanAction returns act with every untrusted string passed through clean.
//
// Actions carrying only the operator's own keystrokes and pointer positions are
// returned untouched: those are not third-party content, and rewriting what
// someone typed on the way to the composer would change what the harness sends
// on their behalf.
func cleanAction(act Action, clean func(string) string) Action {
	switch t := act.(type) {
	case ActionEvent:
		t.Event = ui.CleanEvent(t.Event, clean)
		return t

	case ActionApprovalRequest:
		t.Request = ui.CleanRequest(t.Request, clean)
		return t

	case ActionDaemonSync:
		// Prompts and errors out of the store: a wake-up's error quotes
		// whatever the provider or a command said.
		sessions := make([]DaemonSessionSummary, len(t.Sessions))
		for i, s := range t.Sessions {
			s.Prompt, s.LastError = clean(s.Prompt), clean(s.LastError)
			sessions[i] = s
		}
		t.Sessions = sessions
		return t

	case ActionNotice:
		// Captured stderr arrives this way, which means a subprocess's own
		// output — not the harness's — is in Text.
		t.Text = clean(t.Text)
		return t

	case ActionToolArguments:
		t.Tool = clean(t.Tool)
		return t

	case ActionSessionAdded:
		// Titles come out of the store, which sanitize.go names as untrusted
		// for exactly this reason: nothing about being persisted makes a string
		// safe to write to a terminal.
		t.Title = clean(t.Title)
		return t

	case ActionTurnEnded:
		t.Err = cleanError(t.Err, clean)
		return t

	case actionSessionCloseFailed:
		t.Err = cleanError(t.Err, clean)
		return t
	}
	return act
}

// cleanedError carries cleaned text over an error whose identity a caller may
// still need.
//
// A provider that fails with the request echoed back puts the API key inside
// Error(), and the app writes that string straight into the transcript. Replacing
// the error with a fresh one would make it safe and also make errors.Is stop
// working; wrapping keeps both, because Unwrap still reaches the original.
type cleanedError struct {
	err  error
	text string
}

func (e cleanedError) Error() string { return e.text }
func (e cleanedError) Unwrap() error { return e.err }

func cleanError(err error, clean func(string) string) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	cleaned := clean(text)
	if cleaned == text {
		return err
	}
	return cleanedError{err: err, text: cleaned}
}

// newFramePainter builds the painter a frame goes through.
func newFramePainter(w, h int, profile render.Profile, graphics render.GraphicsProtocol) *render.Painter {
	p := render.NewPainter(w, h, profile)
	p.SetGraphics(graphics)
	p.SetSynchronized(true)
	return p
}

// flushFrame draws the app, writes what changed to out, and returns where the
// caret was left.
func flushFrame(a *App, p *render.Painter, out io.Writer) (render.Cursor, error) {
	caret := a.Draw(p.Buffer())
	cursor := render.Cursor{}
	if caret.W > 0 {
		cursor = render.Cursor{X: caret.X, Y: caret.Y, Visible: true}
	}
	return cursor, p.Flush(out, cursor)
}

func (r *Runner) draw() error {
	if r.ttyPaused {
		return nil
	}
	if _, err := flushFrame(r.app, r.painter, r.term.Out()); err != nil {
		return err
	}
	// The tab follows the frame. Asked on every frame and written only when
	// the answer has changed, which the terminal keeps track of: see
	// term.SetTitle. After the draw, because a stall is measured against the
	// same moment the frame was.
	status := r.app.TermStatus()
	r.term.SetTitle(status.Title)
	r.term.SetProgress(status.Progress)
	return nil
}

// maxNoticeBytes bounds one captured stderr line. A diagnostic longer than this
// is truncated and marked rather than dropped: the drain must never stop, and a
// line too long to show is still evidence that something went wrong.
const maxNoticeBytes = 8 << 10

// captureStderr redirects os.Stderr into the event stream and returns the
// restore function.
func (r *Runner) captureStderr() func() {
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		// Not fatal. Without the capture a stray write corrupts a frame, which
		// a redraw fixes; refusing to start the UI over it would not be a
		// trade worth making.
		return func() {}
	}
	r.mu.Lock()
	r.savedStderr, r.stderrWriter = os.Stderr, pipeW
	r.mu.Unlock()
	os.Stderr = pipeW

	go func() {
		// Closing the read end when the drain ends is what turns a stalled
		// consumer into a failed write instead of a blocked one. It also
		// returns the descriptor, which the restore path cannot do: it only
		// holds the writer.
		defer func() { _ = pipeR.Close() }()

		reader := bufio.NewReaderSize(pipeR, 64<<10)
		for {
			line, truncated, err := readNotice(reader)
			if err != nil {
				// EOF is the writer being closed by restore, which is the
				// ordinary way this ends.
				return
			}
			text := strings.TrimSpace(line)
			if text == "" {
				continue
			}
			if truncated {
				text = fmt.Sprintf("%s … [truncated at %d bytes]", text, maxNoticeBytes)
			}
			select {
			case r.actions <- ActionNotice{Text: text, Status: StatusBlock}:
			case <-r.done:
				return
			}
		}
	}()
	return r.restoreStderr
}

// readNotice reads one captured stderr line, bounded.
//
// The bound is why this is not a bufio.Scanner. A Scanner stops permanently on
// the first token past its limit, and a drain that stops is not merely a lost
// diagnostic: nothing empties the pipe after that, its buffer fills, and the
// next write to os.Stderr blocks forever — wedging whichever goroutine was
// trying to report a problem. So an oversized line is truncated and its tail
// discarded to the next boundary, and reading continues. The caller is told it
// was truncated so the notice can say so; a diagnostic too long to show is
// still evidence, and dropping it silently is the failure this avoids.
func readNotice(r *bufio.Reader) (line string, truncated bool, err error) {
	var buf []byte
	for {
		chunk, readErr := r.ReadSlice('\n')
		if room := maxNoticeBytes - len(buf); room > 0 {
			if room > len(chunk) {
				room = len(chunk)
			}
			buf = append(buf, chunk[:room]...)
			if room < len(chunk) {
				truncated = true
			}
		} else if len(chunk) > 0 {
			truncated = true
		}
		switch {
		case errors.Is(readErr, bufio.ErrBufferFull):
			// More of this same line is waiting. Keep going: the tail is
			// counted and discarded above, never accumulated.
			continue
		case readErr == io.EOF && len(buf) > 0:
			// A final line with no terminator is still a line.
			return string(buf), truncated, nil
		case readErr != nil:
			return "", false, readErr
		default:
			return string(buf), truncated, nil
		}
	}
}

// realStderr returns the original stderr file descriptor saved while captureStderr
// is active, or nil when stderr is not redirected.
func (r *Runner) realStderr() *os.File {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.savedStderr
}

// restoreStderr puts the real stderr back. It is idempotent.
func (r *Runner) restoreStderr() {
	r.mu.Lock()
	saved, writer := r.savedStderr, r.stderrWriter
	r.savedStderr, r.stderrWriter = nil, nil
	r.mu.Unlock()
	if saved == nil {
		return
	}
	os.Stderr = saved
	// Closing ends the reader goroutine.
	_ = writer.Close()
}

// inputDecoder turns terminal events into actions and coalesces the pointer
// stream: any-motion tracking can deliver the same cell repeatedly, and a
// motion that crossed nothing is not worth a dispatch or a frame.
type inputDecoder struct {
	last  ActionMotion
	moved bool
}

func (d *inputDecoder) actions(ev input.Event) []Action {
	acts := actionsFor(ev)
	kept := acts[:0]
	for _, act := range acts {
		if m, ok := act.(ActionMotion); ok {
			if d.moved && m == d.last {
				continue
			}
			d.last, d.moved = m, true
		}
		kept = append(kept, act)
	}
	return kept
}

// actionsFor maps a terminal event onto the action vocabulary.
func actionsFor(ev input.Event) []Action {
	switch t := ev.(type) {
	case input.Key:
		// A plain printable keystroke is text; everything else is a binding.
		// The distinction is made here rather than in the dispatcher so the
		// dispatcher never has to know about modifiers.
		if t.Mod == 0 && t.Type == input.KeyRunes && len(t.Runes) > 0 {
			return []Action{ActionRune{Runes: t.Runes}}
		}
		if t.Mod == 0 && t.Type == input.KeySpace && len(t.Runes) > 0 {
			return []Action{ActionRune{Runes: []rune{' '}}}
		}
		return []Action{ActionKey{Binding: t.String()}}

	case input.Paste:
		return []Action{ActionPaste{Text: t.Text}}

	case input.Resize:
		return []Action{ActionResize{W: t.W, H: t.H}}

	case input.Focus:
		return []Action{ActionFocus{In: t.In}}

	case input.Mouse:
		switch t.Action {
		case input.MouseWheelUp:
			return []Action{ActionScroll{X: t.X, Y: t.Y, Delta: -3}}
		case input.MouseWheelDown:
			return []Action{ActionScroll{X: t.X, Y: t.Y, Delta: 3}}
		case input.MousePress:
			return []Action{ActionClick{X: t.X, Y: t.Y, Button: int(t.Button)}}
		case input.MouseRelease:
			return []Action{ActionRelease{X: t.X, Y: t.Y, Button: int(t.Button)}}
		case input.MouseMotion:
			// A drag and a bare hover arrive on the same action; the button
			// is what tells the dispatcher which it is.
			return []Action{ActionMotion{X: t.X, Y: t.Y, Button: int(t.Button)}}
		}
		return nil
	}
	return nil
}

// runEffect performs one effect. Anything that can block runs on its own
// goroutine and reports back as an Action.
func (r *Runner) runEffect(ctx context.Context, e Effect) {
	switch t := e.(type) {
	case EffectSubmit:
		r.startTurn(ctx, t.SessionID, func(c context.Context) error {
			return r.cfg.Host.Submit(c, t.SessionID, t.Text, t.ImageBlocks()...)
		})

	case EffectCommand:
		r.startTurn(ctx, t.SessionID, func(c context.Context) error {
			return r.cfg.Host.Command(c, t.SessionID, t.Name, t.Args)
		})

	case EffectCancel:
		r.mu.Lock()
		var cancel context.CancelFunc
		if sc := r.sessions[t.SessionID]; sc != nil {
			cancel = sc.cancel
		}
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		r.cfg.Host.Cancel(t.SessionID)

	case EffectForceStop:
		r.mu.Lock()
		var cancel context.CancelFunc
		if sc := r.sessions[t.SessionID]; sc != nil {
			cancel = sc.cancel
			sc.cancel = nil
			sc.turnDone = nil
			r.pruneCoordinatorLocked(t.SessionID)
		}
		r.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		r.cfg.Host.Cancel(t.SessionID)

	case EffectDecide:
		// The channel is buffered by the sender, so this never blocks the loop.
		select {
		case t.Reply <- t.Decision:
		default:
		}

	case EffectLeaveParked:
		select {
		case t.Unanswered <- struct{}{}:
		default:
		}

	case EffectNewSession:
		go func() {
			id, title, err := r.cfg.Host.NewSession(ctx)
			if err != nil {
				r.post(ActionNotice{Text: "could not start a session: " + err.Error(), Status: StatusBlock})
				return
			}
			r.post(ActionSessionAdded{ID: id, Title: title})
		}()

	case EffectResumeSession:
		go func() {
			resumer, ok := r.cfg.Host.(SessionResumer)
			if !ok {
				r.post(ActionNotice{Text: "host does not support resuming saved sessions in-TUI", Status: StatusWarn})
				return
			}
			id, title, err := resumer.ResumeSession(ctx, t.StoreID)
			if err != nil {
				r.post(ActionNotice{Text: "could not resume session: " + err.Error(), Status: StatusBlock})
				return
			}
			r.post(ActionSessionAdded{ID: id, Title: title})
		}()

	case EffectCloseSession:
		r.mu.Lock()
		sc := r.coordinatorLocked(t.SessionID)
		if sc.closeInFlight {
			r.mu.Unlock()
			return
		}
		sc.state = SessionClosing
		sc.closeInFlight = true
		cancel := sc.cancel
		done := sc.turnDone
		r.mu.Unlock()

		go func() {
			if cancel != nil {
				cancel()
			}
			r.cfg.Host.Cancel(t.SessionID)
			if done != nil {
				timeout := r.closeDrainTimeout
				if timeout <= 0 {
					timeout = turnDrainTimeout
				}
				timer := time.NewTimer(timeout)
				drained := false
				select {
				case <-r.done:
					// The loop is gone: nobody remains to see the removal, and
					// waiting out the drain timeout would only keep this
					// goroutine alive past shutdown.
					timer.Stop()
					r.mu.Lock()
					if cur := r.sessions[t.SessionID]; cur == sc {
						cur.state = SessionActive
						cur.closeInFlight = false
						r.pruneCoordinatorLocked(t.SessionID)
					}
					r.mu.Unlock()
					return
				case <-done:
					timer.Stop()
					drained = true
				case <-timer.C:
					select {
					case <-done:
						drained = true
					default:
					}
				}
				if !drained {
					r.mu.Lock()
					if cur := r.sessions[t.SessionID]; cur == sc {
						cur.state = SessionActive
						cur.closeInFlight = false
						r.pruneCoordinatorLocked(t.SessionID)
					}
					r.mu.Unlock()
					r.post(actionSessionCloseFailed{
						SessionID: t.SessionID,
						Err:       fmt.Errorf("could not close session: turn is still running after %s; lease remains held", timeout),
					})
					return
				}
			}
			// A session's teardown runs on a fresh context. Cancelling the work
			// is exactly what strands the lease it holds, and the release is the
			// call that undoes that damage — it cannot be made on the context
			// that was just cancelled.
			releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer releaseCancel()
			if err := r.cfg.Host.CloseSession(releaseCtx, t.SessionID); err != nil {
				r.post(ActionNotice{
					SessionID: t.SessionID,
					Text:      "session closed, but its cleanup failed: " + err.Error(),
					Status:    StatusBlock,
				})
			}
			r.mu.Lock()
			if cur := r.sessions[t.SessionID]; cur == sc {
				cur.state = SessionActive
				cur.closeInFlight = false
				r.pruneCoordinatorLocked(t.SessionID)
			}
			r.mu.Unlock()
			r.post(actionRemoveSession{ID: t.SessionID})
		}()

	case EffectCopy:
		r.copyToClipboard(ctx, t.Text, t.Label)

	case EffectPasteClipboard:
		go func() {
			payload, err := readNativeClipboardPayload(ctx, os.Getenv)
			if err != nil {
				if errors.Is(err, errClipboardImageInvalid) {
					r.post(ActionNotice{Text: err.Error(), Status: StatusWarn})
					return
				}
				r.post(ActionNotice{Text: "clipboard empty or unavailable — use terminal paste (Cmd+V)", Status: StatusWarn})
				return
			}
			if payload.Image != nil {
				r.post(ActionPasteImage{Image: *payload.Image})
				return
			}
			if payload.Text == "" {
				r.post(ActionNotice{Text: "clipboard empty or unavailable — use terminal paste (Cmd+V)", Status: StatusWarn})
				return
			}
			r.post(ActionPaste{Text: payload.Text})
		}()

	case EffectExternalEditor:
		if r.ttyPaused {
			return
		}
		if _, _, err := resolveExternalEditor(os.Getenv); err != nil {
			r.loopPost(ActionNotice{Text: "external editor unavailable: " + err.Error(), Status: StatusWarn})
			return
		}
		if r.reader != nil && !r.reader.CloseAndWait() {
			r.loopPost(ActionNotice{
				Text:   "input reader could not be paused — the first keystroke may be lost",
				Status: StatusWarn,
			})
		}
		r.ttyPaused = true
		r.editors.Add(1)
		go func() {
			defer r.editors.Done()
			var edited string
			runErr := func() error {
				if r.cfg.PauseInterrupt != nil {
					if resume := r.cfg.PauseInterrupt(); resume != nil {
						defer resume()
					}
				}
				return r.term.RunExternal(func() error {
					var err error
					edited, err = editInExternalEditor(t.Initial, os.Getenv, func(name string, args ...string) error {
						cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // resolved via trusted resolveExternalEditor
						cmd.Env = childenv.Inherit()
						cmd.Stdin = r.cfg.In
						cmd.Stdout = r.cfg.Out
						if stderr := r.realStderr(); stderr != nil {
							cmd.Stderr = stderr
						} else {
							cmd.Stderr = os.Stderr
						}
						return cmd.Run()
					})
					return err
				})
			}()
			r.post(actionEditorDone{
				SessionID: t.SessionID,
				Initial:   t.Initial,
				Edited:    edited,
				Err:       runErr,
			})
		}()

	case EffectSuspend:
		if err := r.term.Suspend(); err != nil {
			r.loopPost(ActionNotice{Text: "suspend failed: " + err.Error(), Status: StatusWarn})
		}
		r.painter.Invalidate()

	case EffectRedraw:
		r.painter.Invalidate()

	case EffectQuit:
		// Handled by the loop condition.
	}
}

// actionRemoveSession retires a session once the host has released it.
type actionRemoveSession struct{ ID string }

func (actionRemoveSession) action() {}

// actionSessionCloseFailed reports that closing a session could not complete
// before the turn drain timeout, so the view stays visible and its lease stays held.
type actionSessionCloseFailed struct {
	SessionID string
	Err       error
}

func (actionSessionCloseFailed) action() {}

// startTurn runs work for a session, reporting start and end as actions.
func (r *Runner) startTurn(parent context.Context, sessionID string, work func(context.Context) error) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	r.mu.Lock()
	sc := r.coordinatorLocked(sessionID)
	if sc.state == SessionClosing || sc.closeInFlight {
		r.mu.Unlock()
		cancel()
		r.loopPost(ActionNotice{
			SessionID: sessionID,
			Text:      "session is closing",
			Status:    StatusWarn,
		})
		return
	}
	if sc.cancel != nil {
		// One turn per session. Two would interleave their writes into one
		// session log, and that log is the only thing the model's history is
		// projected from.
		r.mu.Unlock()
		cancel()
		// Reported rather than dropped in silence. The composer queues a
		// prompt typed during a turn and says so; a slash command took a
		// different path, arrived here, and vanished — the operator saw the
		// command echo into the transcript and no result ever follow, which
		// reads as the harness having hung rather than having refused.
		r.loopPost(ActionNotice{
			SessionID: sessionID,
			Text:      "a turn is already running in this session — ctrl+c cancels it",
			Status:    StatusWarn,
		})
		return
	}
	sc.cancel = cancel
	sc.turnDone = done
	r.mu.Unlock()

	r.loopPost(ActionTurnStarted{SessionID: sessionID})
	r.turns.Add(1)
	go func() {
		defer r.turns.Done()
		defer close(done)
		defer func() {
			r.mu.Lock()
			if cur := r.sessions[sessionID]; cur == sc && cur.turnDone == done {
				cur.cancel = nil
				cur.turnDone = nil
				r.pruneCoordinatorLocked(sessionID)
			}
			r.mu.Unlock()
			cancel()
		}()
		err := r.guardTurn(ctx, work)
		canceled := errors.Is(err, context.Canceled)
		if canceled {
			// A cancel the operator asked for is not a failure to report as one.
			err = nil
		} else if err == nil && errors.Is(ctx.Err(), context.Canceled) {
			canceled = true
		}
		r.mu.Lock()
		active := r.sessions[sessionID] == sc && sc.turnDone == done
		r.mu.Unlock()
		if active {
			r.post(ActionTurnEnded{SessionID: sessionID, Err: err, Canceled: canceled})
		}
	}()
}

// guardTurn runs a turn's work and turns a panic in it into an error.
//
// The turn runs on its own goroutine, so nothing above it can recover: a panic
// there ends the process with the terminal still raw on the alternate screen,
// the session unsaved and every lease held. As an error it takes the ordinary
// route to the transcript, and the session stays usable. The stack is kept for
// reportPanics, because the transcript line has only the panic value.
func (r *Runner) guardTurn(ctx context.Context, work func(context.Context) error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			report := fmt.Sprintf("manvi: a turn panicked: %v\n%s", rec, debug.Stack())
			r.mu.Lock()
			r.panics = append(r.panics, report)
			r.mu.Unlock()
			err = fmt.Errorf("the turn failed with an internal error: %v", rec)
		}
	}()
	return work(ctx)
}

// reportPanics writes the stacks of the turns that panicked to stderr. It runs
// after the terminal is restored and stderr is back, which is the only time a
// trace is readable: written earlier it lands on an alternate screen that is
// about to be discarded. Credential values are removed first, because a panic
// value can carry whatever the code panicked over.
func (r *Runner) reportPanics() {
	r.mu.Lock()
	reports := r.panics
	r.panics = nil
	r.mu.Unlock()
	for _, report := range reports {
		_, _ = fmt.Fprintln(os.Stderr, r.cfg.Scrubber.Clean(report))
	}
}

// osc52Limit bounds a raw UTF-8 clipboard write so base64 encoding plus OSC 52
// framing fits within the common 100,000-byte terminal cap.
const osc52Limit = 74994

// actionClipboardFallback triggers OSC 52 on the UI loop when native OS
// clipboard copy fails or is unavailable.
type actionClipboardFallback struct {
	Text  string
	Label string
}

func (actionClipboardFallback) action() {}

// actionEditorDone delivers the result of an off-loop external editor run back
// to the UI loop.
type actionEditorDone struct {
	SessionID string
	Initial   string
	Edited    string
	Err       error
}

func (actionEditorDone) action() {}

// copyToClipboard writes the selection to the clipboard.
//
// In a live local terminal (not over SSH), it runs the native OS clipboard
// tool (pbcopy / wl-copy / xclip / xsel) off-loop so the UI never blocks and
// selections larger than osc52Limit are not overwritten by a truncated OSC 52
// sequence. When running remotely over SSH, when native copy fails, or where
// there is no native tool (Windows), it falls back to OSC 52 (wrapped in
// tmux/screen DCS passthrough when nested).
func (r *Runner) copyToClipboard(ctx context.Context, text, label string) {
	r.copyToClipboardWith(ctx, text, label, os.Getenv, writeNativeClipboard)
}

func (r *Runner) copyToClipboardWith(
	ctx context.Context,
	text, label string,
	getenv func(string) string,
	writeNative func(context.Context, string, func(string) string) (string, error),
) {
	if r.term == nil {
		r.loopPost(ActionCopyResult{
			Label: label,
			Err:   errors.New("terminal unavailable"),
		})
		return
	}
	if !r.term.Started() || isRemoteSession(getenv) {
		r.emitOSC52(text, label, getenv)
		return
	}
	go func() {
		if backend, err := writeNative(ctx, text, getenv); err == nil {
			r.post(ActionCopyResult{
				Label:   label,
				Bytes:   len(text),
				Backend: backend,
			})
			return
		}
		r.post(actionClipboardFallback{Text: text, Label: label})
	}()
}

func (r *Runner) emitOSC52(text, label string, getenv func(string) string) {
	if r.ttyPaused {
		r.loopPost(ActionCopyResult{
			Label:   label,
			Backend: "osc52",
			Err:     errors.New("terminal is paused"),
		})
		return
	}
	if r.term == nil || r.term.Out() == nil {
		r.loopPost(ActionCopyResult{
			Label:   label,
			Backend: "osc52",
			Err:     errors.New("terminal output unavailable"),
		})
		return
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	seq, copiedBytes, truncated, tmuxPassthrough := osc52Encode(text, getenv)
	if _, err := io.WriteString(r.term.Out(), seq); err != nil {
		r.loopPost(ActionCopyResult{
			Label:   label,
			Backend: "osc52",
			Err:     err,
		})
		return
	}
	r.loopPost(ActionCopyResult{
		Label:           label,
		Bytes:           copiedBytes,
		Backend:         "osc52",
		Truncated:       truncated,
		TmuxPassthrough: tmuxPassthrough,
	})
}

// newAppFor builds the App for a session someone watches, live or on a Stage,
// and tells it what the terminal can do.
//
// The capability is asked of the terminal rather than read back off the theme,
// because the plain theme reports NoColor whatever the terminal supports — so a
// user who tried plain once would be stuck with a colourless dark theme after
// switching back.
func newAppFor(th Theme, host Host, profile render.Profile, unicode bool) *App {
	a := NewApp(th, host)
	a.Profile = profile
	a.Unicode = unicode
	a.adaptiveWork = true
	return a
}
