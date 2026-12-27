// Package studio plays demo steps against the real TUI.
//
// The screen is drawn by the same code a person's terminal is drawn by. What it
// shows is invented: a host with scripted sessions stands where the harness
// would be, and time is a counter that moves only when a step says so. That is
// what lets an agent record a demo without a model, a network or a repository,
// and get the same bytes every time.
package studio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// The defaults, and the bounds on what a caller may ask for.
const (
	DefaultCols = 120
	DefaultRows = 34
	// DefaultFPS matches the TUI's own 100 ms tick: nothing on screen moves
	// faster than that by itself.
	DefaultFPS = 10
	MaxFPS     = 60
	// MaxRecordedCells bounds the frames a studio keeps, over all of them. A cell
	// is about forty bytes, so this is about 320 MB.
	MaxRecordedCells = 8_000_000

	// maxReceipts bounds an improvised session, whose steps need not take time.
	maxReceipts = 10_000
	// keyPace is how fast a segment types its own set-up. A type step takes a
	// frame for each rune instead, as the contract says.
	keyPace = 40 * time.Millisecond
	// maxEffects bounds what one action may set off.
	maxEffects = 64
	// settleLimit is how long goto plays a segment's script before deciding the
	// segment is not going to appear.
	settleLimit = 12 * time.Second
)

// epoch is where every recording's clock starts, so two runs agree on every
// time the screen shows.
func epoch() time.Time { return time.Date(2026, time.January, 12, 9, 30, 0, 0, time.UTC) }

// Shell supplies the CLI segments: real commands' real output, already drawn.
type Shell interface {
	Segments() []spec.Segment
	Frame(ctx context.Context, segmentID string, cols, rows int) (*render.Buffer, error)
}

// Options configures a Studio. The zero value is a 120 by 34 dark screen at 10
// frames a second, without animation and without CLI segments.
type Options struct {
	Catalog    Catalog
	Shell      Shell
	Cols, Rows int
	Theme      string
	FPS        int
	Animate    bool
}

// Studio is one stage and its virtual clock. It is not safe for concurrent use.
type Studio struct {
	opts     Options
	interval time.Duration
	segments []spec.Segment
	scenes   map[string]scene
	shellIDs map[string]bool

	start, now time.Time
	stage      *tui.Stage
	host       *host

	segment string
	caption string
	// labs is set while a Labs segment is showing, and keeps its captions honest.
	labs bool
	// shot is the CLI segment on screen, drawn over the stage, or nil.
	shot *render.Buffer
	// painter draws shot the way the stage's own painter draws the TUI.
	painter *render.Painter

	screen *render.Buffer
	cursor render.Cursor
	// drawn is true while screen is what the stage would draw now. Drawing copies
	// the whole frame, so it is done once for each time something happened.
	drawn   bool
	pending bytes.Buffer
	// taken is what the last frame held, to leave out frames that change nothing.
	taken   spec.Frame
	hasShot bool
	// cut is set when the stage was replaced and nothing has been drawn since.
	cut bool

	frames   []spec.Frame
	marks    []spec.Mark
	receipts []spec.Receipt
	cells    int
}

// New builds a studio showing the empty launch screen.
func New(opts Options) (*Studio, error) {
	if opts.Cols == 0 {
		opts.Cols = DefaultCols
	}
	if opts.Rows == 0 {
		opts.Rows = DefaultRows
	}
	if opts.FPS == 0 {
		opts.FPS = DefaultFPS
	}
	if opts.Theme == "" {
		opts.Theme = "dark"
	}
	if err := spec.ValidateSize(opts.Cols, opts.Rows); err != nil {
		return nil, err
	}
	if opts.FPS < 1 || opts.FPS > MaxFPS {
		return nil, fmt.Errorf("%d frames a second is outside 1..%d", opts.FPS, MaxFPS)
	}
	if !slices.Contains(themeNames(), opts.Theme) {
		return nil, fmt.Errorf("unknown theme %q (one of %v)", opts.Theme, themeNames())
	}
	s := &Studio{
		opts: opts, interval: time.Second / time.Duration(opts.FPS),
		scenes: scenes(), shellIDs: map[string]bool{},
		start: epoch(), now: epoch(),
	}
	s.segments = stageSegments(featuresOf(opts.Catalog), s.scenes, opts.Catalog)
	if opts.Shell != nil {
		for _, seg := range opts.Shell.Segments() {
			if _, taken := s.scenes[seg.ID]; taken || s.shellIDs[seg.ID] {
				return nil, fmt.Errorf("CLI segment %q uses an id that is already taken", seg.ID)
			}
			s.shellIDs[seg.ID] = true
			s.segments = append(s.segments, seg)
		}
	}
	if err := s.newStage(); err != nil {
		return nil, err
	}
	return s, nil
}

// newStage replaces the stage. Every goto does this: a fresh stage has no card,
// modal or half-played turn to get out of, so a segment looks the same from
// wherever it was reached.
func (s *Studio) newStage() error {
	h := newHost(s.opts.Catalog, func() time.Time { return s.now })
	stage, err := tui.NewStage(tui.StageConfig{
		Host: h, Cols: s.opts.Cols, Rows: s.opts.Rows, Theme: s.opts.Theme,
		Start: s.now, Animate: s.opts.Animate, OpenImage: h.openImage,
	})
	if err != nil {
		return fmt.Errorf("opening the stage: %w", err)
	}
	s.stage, s.host = stage, h
	s.shot, s.painter = nil, nil
	s.pending.Reset()
	s.cut, s.drawn = true, false
	return nil
}

// Segments lists everything goto can open.
func (s *Studio) Segments() []spec.Segment { return slices.Clone(s.segments) }

// Tours lists the embedded tours and the two generated from this studio's
// segments, which therefore cannot miss one.
func (s *Studio) Tours() ([]spec.Tour, error) { return ToursFor(s.segments) }

func (s *Studio) known(id string) bool {
	return slices.ContainsFunc(s.segments, func(seg spec.Segment) bool { return seg.ID == id })
}

// refusal is a step that did not do what it promised, with its receipt code.
type refusal struct {
	code string
	err  error
}

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

func refuse(code, format string, args ...any) error {
	return &refusal{code: code, err: fmt.Errorf(format, args...)}
}

// Step performs one step and answers for it.
func (s *Studio) Step(ctx context.Context, step spec.Step) spec.Receipt {
	full := len(s.receipts) >= maxReceipts
	var err error
	if full {
		err = refuse(spec.CodeTooLong, "%d steps were played, which is as many as one recording holds", maxReceipts)
	} else {
		err = s.do(ctx, step)
	}
	r := spec.Receipt{Step: len(s.receipts) + 1, Do: step.Do, OK: err == nil}
	if err != nil {
		r.Code, r.Message = spec.CodeUnavailable, err.Error()
		var refused *refusal
		if errors.As(err, &refused) {
			r.Code = refused.code
		}
	}
	r.AtMS = s.now.Sub(s.start).Milliseconds()
	r.State = s.state()
	if !full {
		s.receipts = append(s.receipts, r)
	}
	return r
}

func (s *Studio) do(ctx context.Context, step spec.Step) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := step.Validate(); err != nil {
		return refuse(spec.CodeBadStep, "%w", err)
	}
	if err := s.room(step); err != nil {
		return err
	}
	switch step.Do {
	case spec.VerbGoto:
		return s.goTo(ctx, step.Segment)
	case spec.VerbKey:
		return s.key(ctx, step.Key)
	case spec.VerbType:
		return s.typeText(ctx, step.Text, s.interval)
	case spec.VerbWait:
		return s.advance(ctx, time.Duration(step.MS)*time.Millisecond)
	case spec.VerbCaption:
		s.setCaption(step.Text)
		return s.advance(ctx, s.interval)
	case spec.VerbMark:
		return s.mark(ctx, step.Name)
	case spec.VerbExpect:
		text, err := s.read()
		if err != nil {
			return err
		}
		if !strings.Contains(text, step.Text) {
			return refuse(spec.CodeExpectFailed, "the screen does not show %q", step.Text)
		}
		return nil
	case spec.VerbResize:
		return s.resize(ctx, step.Cols, step.Rows)
	case spec.VerbTheme:
		return s.theme(ctx, step.Name)
	}
	return refuse(spec.CodeBadStep, "no way to perform %q", step.Do)
}

// room refuses a step that would take the recording past its limits, before it
// plays, so the refusal leaves the recording as it was.
func (s *Studio) room(step spec.Step) error {
	need := s.interval
	switch step.Do {
	case spec.VerbWait:
		need = time.Duration(step.MS) * time.Millisecond
	case spec.VerbType:
		need = time.Duration(len([]rune(step.Text))+1) * s.interval
	case spec.VerbExpect:
		need = 0
	}
	return s.fits(need)
}

// fits reports whether the recording has d left. One interval is kept back for
// the last frame to be seen in.
func (s *Studio) fits(d time.Duration) error {
	if s.now.Sub(s.start)+d+s.interval > spec.MaxRecording {
		return refuse(spec.CodeTooLong, "that would take the recording past %s", spec.MaxRecording)
	}
	return nil
}

func (s *Studio) goTo(ctx context.Context, id string) error {
	if !s.known(id) {
		return refuse(spec.CodeUnknownSegment, "no segment %q; 'manvi demo segments' lists them", id)
	}
	var shot *render.Buffer
	if s.shellIDs[id] {
		var err error
		if shot, err = s.shellFrame(ctx, id); err != nil {
			return err
		}
	}
	if err := s.newStage(); err != nil {
		return err
	}
	s.segment = id
	if s.labs {
		s.caption = ""
	}
	s.labs = false
	if shot != nil {
		s.show(shot)
		return s.advance(ctx, s.interval)
	}
	sc := s.scenes[id]
	if sc.labs {
		s.labs = true
		s.setCaption(sc.title)
	}
	began := s.now
	if err := sc.setup(&director{s: s, ctx: ctx}); err != nil {
		return fmt.Errorf("opening %s: %w", id, err)
	}
	// The segment is on screen when its proof is, not when its script was
	// queued.
	for {
		missing := s.shows(sc.proof)
		if missing == nil && s.now.Sub(began) >= sc.settle {
			break
		}
		if s.now.Sub(began) >= settleLimit {
			return refuse(spec.CodeUnavailable, "%s did not appear: %w", id, missing)
		}
		if err := s.advance(ctx, max(s.interval, 50*time.Millisecond)); err != nil {
			return err
		}
	}
	if s.cut {
		return s.capture()
	}
	return nil
}

func (s *Studio) shellFrame(ctx context.Context, id string) (*render.Buffer, error) {
	buf, err := s.opts.Shell.Frame(ctx, id, s.opts.Cols, s.opts.Rows)
	if err != nil {
		return nil, fmt.Errorf("drawing %s: %w", id, err)
	}
	if buf == nil {
		return nil, fmt.Errorf("drawing %s: the shell returned no frame", id)
	}
	if buf.W != s.opts.Cols || buf.H != s.opts.Rows {
		return nil, fmt.Errorf("drawing %s: the shell drew %dx%d on a %dx%d screen", id, buf.W, buf.H, s.opts.Cols, s.opts.Rows)
	}
	return buf, nil
}

// show puts a finished picture on screen in place of the TUI.
func (s *Studio) show(shot *render.Buffer) {
	s.shot = shot
	s.painter = render.NewPainter(shot.W, shot.H, render.TrueColor)
	s.pending.Reset()
	s.cut, s.drawn = true, false
}

// key presses one key. A key that changes nothing on screen, in the state, or
// outside the TUI did not do what the step was for, and is not reported as
// though it had.
func (s *Studio) key(ctx context.Context, name string) error {
	key, ok := parseKey(name)
	if !ok {
		return refuse(spec.CodeUnknownKey, "no binding uses the key %q", name)
	}
	if err := s.live(); err != nil {
		return err
	}
	changed, err := s.press(ctx, key)
	if err != nil {
		return err
	}
	if !changed {
		return refuse(spec.CodeUnavailable, "%s does nothing on this screen", name)
	}
	return s.advance(ctx, s.interval)
}

// live refuses input while a CLI segment, which is a picture, is on screen.
func (s *Studio) live() error {
	if s.shot != nil {
		return refuse(spec.CodeUnavailable, "%s is a picture of a finished command and takes no input; goto a TUI segment first", s.segment)
	}
	return nil
}

// press sends one input event and reports whether anything came of it.
func (s *Studio) press(ctx context.Context, ev input.Event) (bool, error) {
	if err := s.probe(); err != nil {
		return false, err
	}
	before, cursor, was := s.screen, s.cursor, s.stage.State()
	effects := s.stage.Input(ev)
	if err := s.perform(ctx, effects); err != nil {
		return false, err
	}
	if err := s.probe(); err != nil {
		return false, err
	}
	return len(effects) > 0 || cursor != s.cursor || was != s.stage.State() || !sameCells(before, s.screen), nil
}

// typeText types one rune at a time, pace apart.
func (s *Studio) typeText(ctx context.Context, text string, pace time.Duration) error {
	for _, r := range text {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return refuse(spec.CodeBadStep, "type sends printable text; %q is a key", r)
		}
	}
	if err := s.live(); err != nil {
		return err
	}
	took := false
	for _, r := range text {
		key := input.Key{Runes: []rune{r}}
		if r == ' ' {
			key.Type = input.KeySpace
		}
		// Once one rune has shown, the rest need no picture of their own.
		var err error
		if took {
			err = s.perform(ctx, s.stage.Input(key))
		} else {
			took, err = s.press(ctx, key)
		}
		if err != nil {
			return err
		}
		if err := s.advance(ctx, pace); err != nil {
			return err
		}
	}
	if !took {
		return refuse(spec.CodeUnavailable, "nothing on this screen takes typed text")
	}
	return s.advance(ctx, s.interval)
}

func (s *Studio) setCaption(text string) {
	if s.labs && text != "" && !strings.Contains(strings.ToLower(text), "scripted data") {
		text += " (scripted data)"
	}
	s.caption = text
}

func (s *Studio) mark(ctx context.Context, name string) error {
	if slices.ContainsFunc(s.marks, func(m spec.Mark) bool { return m.Name == name }) {
		return refuse(spec.CodeBadStep, "mark %q is already used, and marks name files", name)
	}
	if err := s.capture(); err != nil {
		return err
	}
	s.marks = append(s.marks, spec.Mark{Name: name, At: s.now.Sub(s.start), Frame: len(s.frames) - 1})
	// The clock moves on so that nothing later replaces the marked frame.
	return s.advance(ctx, s.interval)
}

func (s *Studio) resize(ctx context.Context, cols, rows int) error {
	if s.shot != nil {
		was := s.opts
		s.opts.Cols, s.opts.Rows = cols, rows
		shot, err := s.shellFrame(ctx, s.segment)
		if err != nil {
			s.opts = was
			return err
		}
		s.show(shot)
		return s.advance(ctx, s.interval)
	}
	if err := s.stage.Resize(cols, rows); err != nil {
		return err
	}
	s.opts.Cols, s.opts.Rows = cols, rows
	s.stage.Repaint()
	s.pending.Reset()
	s.cut, s.drawn = true, false
	return s.advance(ctx, s.interval)
}

func (s *Studio) theme(ctx context.Context, name string) error {
	if !slices.Contains(themeNames(), name) {
		return refuse(spec.CodeBadStep, "unknown theme %q (one of %v)", name, themeNames())
	}
	if s.shot != nil {
		return refuse(spec.CodeUnavailable, "%s keeps the colours the command printed; goto a TUI segment to change theme", s.segment)
	}
	if err := s.palette(name); err != nil {
		return err
	}
	if got := s.stage.State().Theme; got != name {
		return refuse(spec.CodeUnavailable, "the theme is %q after asking for %q", got, name)
	}
	s.opts.Theme = name
	return s.advance(ctx, s.interval)
}

// palette recolours this stage and no later one.
func (s *Studio) palette(name string) error {
	s.drawn = false
	return s.stage.SetTheme(name)
}

// Text is the current screen as text.
func (s *Studio) Text() string {
	text, err := s.read()
	if err != nil {
		return "the screen could not be drawn: " + err.Error()
	}
	return text
}

func (s *Studio) read() (string, error) {
	if err := s.probe(); err != nil {
		return "", err
	}
	return spec.PlainText(s.screen), nil
}

// State is what is on screen now, before any step as well as after one.
func (s *Studio) State() spec.State { return s.state() }

func (s *Studio) state() spec.State {
	st := s.stage.State()
	out := spec.State{
		Segment: s.segment, Mode: st.Mode, Overlay: st.Overlay, Focus: st.Focus,
		Sessions: st.Sessions, Session: st.Session, Busy: st.Busy, Approvals: st.Approvals,
		Theme: st.Theme, Cols: st.Cols, Rows: st.Rows,
	}
	if s.shot != nil {
		return spec.State{Segment: s.segment, Mode: "shell", Focus: "none", Theme: st.Theme, Cols: s.shot.W, Rows: s.shot.H}
	}
	return out
}

// Recording is a snapshot of everything played so far, as a recording of tour.
// It is how an improvised session is saved, and how Record ends. A mark's Frame
// is the frame that was on screen, which may have been recorded earlier.
func (s *Studio) Recording(tour spec.Tour) spec.Recording {
	rec := spec.Recording{
		Tour: tour, Duration: s.now.Sub(s.start),
		Frames: slices.Clone(s.frames), Marks: slices.Clone(s.marks), Receipts: slices.Clone(s.receipts),
	}
	rec.Background, rec.Foreground = s.stage.Colors()
	if n := len(rec.Frames); n > 0 && rec.Frames[n-1].At >= rec.Duration {
		rec.Duration = rec.Frames[n-1].At + s.interval
	}
	return rec
}

// advance lets virtual time pass, playing what is due and recording each frame
// that differs from the one before it.
func (s *Studio) advance(ctx context.Context, d time.Duration) error {
	if err := s.fits(d); err != nil {
		return err
	}
	if s.cut {
		if err := s.capture(); err != nil {
			return err
		}
	}
	end := s.now.Add(d)
	for s.now.Before(end) {
		if err := ctx.Err(); err != nil {
			return err
		}
		since := s.now.Sub(s.start)
		tick := s.start.Add(since.Truncate(s.interval) + s.interval)
		next := end
		if tick.Before(next) {
			next = tick
		}
		if at, waiting := s.host.next(); waiting && at.Before(next) {
			next = at
		}
		if next.After(s.now) {
			step := next.Sub(s.now)
			// The clock is set first, so a script started by an effect is timed
			// from the moment the effect came out.
			s.now = next
			if s.shot == nil {
				if err := s.perform(ctx, s.stage.Advance(step)); err != nil {
					return err
				}
			}
		}
		if err := s.playDue(ctx); err != nil {
			return err
		}
		if s.now.Equal(tick) || s.now.Equal(end) && d >= s.interval {
			if err := s.capture(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Studio) playDue(ctx context.Context) error {
	for range maxQueued {
		act, ok := s.host.due(s.now)
		if !ok {
			return nil
		}
		if err := s.dispatch(ctx, act); err != nil {
			return err
		}
	}
	return errors.New("the script keeps adding events to the same moment")
}

func (s *Studio) dispatch(ctx context.Context, act tui.Action) error {
	return s.perform(ctx, s.stage.Dispatch(act))
}

// perform answers the effects the TUI asked for. Nothing here reaches the
// machine: what a real session would hand to the terminal, the clipboard or an
// editor is answered with a notice that says it was not. Everything done to the
// stage passes through here, so this is where the drawn screen goes out of date.
func (s *Studio) perform(ctx context.Context, effects []tui.Effect) error {
	s.drawn = false
	todo := slices.Clone(effects)
	for n := 0; len(todo) > 0; n++ {
		if n >= maxEffects {
			return fmt.Errorf("one action set off more than %d effects", maxEffects)
		}
		e := todo[0]
		todo = todo[1:]
		if t, ok := e.(tui.EffectCloseSession); ok {
			if err := s.host.CloseSession(ctx, t.SessionID); err != nil {
				return err
			}
			todo = append(todo, s.stage.RemoveSession(t.SessionID)...)
			continue
		}
		follow, err := s.effect(ctx, e)
		if err != nil {
			follow = tui.ActionNotice{Text: err.Error(), Status: tui.StatusWarn}
		}
		if follow != nil {
			todo = append(todo, s.stage.Dispatch(follow)...)
		}
	}
	return ctx.Err()
}

func (s *Studio) effect(ctx context.Context, e tui.Effect) (tui.Action, error) {
	notice := func(text string) (tui.Action, error) {
		return tui.ActionNotice{Text: "demo: " + text, Status: tui.StatusInfo}, nil
	}
	switch t := e.(type) {
	case tui.EffectSubmit:
		return nil, s.host.Submit(ctx, t.SessionID, t.Text, t.ImageBlocks()...)
	case tui.EffectCommand:
		return nil, s.host.Command(ctx, t.SessionID, t.Name, t.Args)
	case tui.EffectCancel:
		s.host.Cancel(t.SessionID)
		return nil, nil
	case tui.EffectForceStop:
		s.host.drop(t.SessionID)
		return nil, nil
	case tui.EffectDecide:
		return nil, s.host.decide(t)
	case tui.EffectNewSession:
		id, title, err := s.host.NewSession(ctx)
		return s.opened(id, title, err)
	case tui.EffectResumeSession:
		id, title, err := s.host.ResumeSession(ctx, t.StoreID)
		return s.opened(id, title, err)
	case tui.EffectCopy:
		label := t.Label
		if label == "" {
			label = "text"
		}
		return notice(fmt.Sprintf("%s (%d bytes) was not put on the clipboard", label, len(t.Text)))
	case tui.EffectPasteClipboard:
		return notice("the clipboard was not read")
	case tui.EffectExternalEditor:
		return notice("no editor was opened; a real session opens $VISUAL or $EDITOR here")
	case tui.EffectSuspend:
		return notice("the terminal was not suspended")
	case tui.EffectQuit:
		return notice("quit was not carried out")
	case tui.EffectRedraw:
		// The stage repaints by itself.
		return nil, nil
	}
	return nil, fmt.Errorf("the demo has no answer for %T", e)
}

func (s *Studio) opened(id, title string, err error) (tui.Action, error) {
	if err != nil {
		return nil, err
	}
	hello := newScript(id, "open").ev(0, sessionStart(demoModel, "strict"))
	if err := s.host.play(id, hello); err != nil {
		return nil, err
	}
	return tui.ActionSessionAdded{ID: id, Title: title}, nil
}

// probe draws the screen without recording it. What the painter wrote is kept
// for the next frame, whose ANSI has to start from the last one recorded.
func (s *Studio) probe() error {
	if s.drawn {
		return nil
	}
	if s.shot != nil {
		copyCells(s.painter.Buffer(), s.shot)
		if err := s.painter.Flush(&s.pending, render.Cursor{}); err != nil {
			return fmt.Errorf("drawing: %w", err)
		}
		s.screen, s.cursor, s.drawn = s.shot, render.Cursor{}, true
		return nil
	}
	buf, cursor, err := s.stage.Render(&s.pending)
	if err != nil {
		return fmt.Errorf("drawing: %w", err)
	}
	s.screen, s.cursor, s.drawn = buf, cursor, true
	return nil
}

// capture records the screen if it, the cursor or the caption changed since the
// last frame kept.
func (s *Studio) capture() error {
	if err := s.probe(); err != nil {
		return err
	}
	at := s.now.Sub(s.start)
	if s.hasShot && s.taken.Caption == s.caption && s.taken.Cursor == s.cursor &&
		sameCells(s.taken.Buffer, s.screen) {
		if s.cut {
			// The new stage drew the same picture, and wrote all of it. The next
			// frame's bytes may still start with that: it repaints whole.
			s.cut = false
		}
		return nil
	}
	size := s.screen.W * s.screen.H
	if s.cells+size > MaxRecordedCells {
		return refuse(spec.CodeTooLong, "%d frames are recorded, which is as many as fit in %d cells", len(s.frames), MaxRecordedCells)
	}
	f := spec.Frame{At: at, Buffer: s.screen, Cursor: s.cursor, Caption: s.caption, ANSI: bytes.Clone(s.pending.Bytes())}
	s.pending.Reset()
	if last := len(s.frames) - 1; last >= 0 && s.frames[last].At == at {
		// Two pictures of one moment are one frame: the later one, reached by
		// everything written since the frame before. A cut starts over, because
		// its first write repaints whole.
		if !s.cut {
			f.ANSI = append(bytes.Clone(s.frames[last].ANSI), f.ANSI...)
		}
		s.cells += size - s.frames[last].Buffer.W*s.frames[last].Buffer.H
		s.frames[last] = f
	} else {
		s.frames = append(s.frames, f)
		s.cells += size
	}
	s.taken, s.hasShot, s.cut = f, true, false
	return nil
}

func sameCells(a, b *render.Buffer) bool {
	if a == b {
		return true
	}
	if a == nil || b == nil || a.W != b.W || a.H != b.H || len(a.Images()) != len(b.Images()) {
		return false
	}
	for y := range a.H {
		for x := range a.W {
			if a.Cell(x, y) != b.Cell(x, y) {
				return false
			}
		}
	}
	return true
}

func copyCells(dst, src *render.Buffer) {
	dst.Clear(render.Plain)
	for y := range src.H {
		for x := range src.W {
			c := src.Cell(x, y)
			if c.LinkID != 0 {
				c.LinkID = dst.RegisterLink(src.LinkURL(c.LinkID))
			}
			dst.SetCell(x, y, c)
		}
	}
}

// Record plays a whole tour. It stops at the first step that is not OK and
// returns what was recorded up to there, receipts included, with the error.
func Record(ctx context.Context, opts Options, tour spec.Tour) (spec.Recording, error) {
	if tour.Cols != 0 {
		opts.Cols = tour.Cols
	}
	if tour.Rows != 0 {
		opts.Rows = tour.Rows
	}
	if tour.Theme != "" {
		opts.Theme = tour.Theme
	}
	s, err := New(opts)
	if err != nil {
		return spec.Recording{Tour: tour}, err
	}
	if err := tour.Validate(s.known); err != nil {
		return spec.Recording{Tour: tour}, fmt.Errorf("tour %q: %w", tour.ID, err)
	}
	for i, step := range tour.Steps {
		if r := s.Step(ctx, step); !r.OK {
			return s.Recording(tour), fmt.Errorf("tour %q, step %d (%s): %s: %s", tour.ID, i+1, step.Do, r.Code, r.Message)
		}
	}
	return s.Recording(tour), nil
}
