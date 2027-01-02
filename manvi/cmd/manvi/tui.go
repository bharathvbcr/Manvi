package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

const tuiUsage = `manvi tui — full-screen interactive terminal interface

Usage:
  manvi [flags] [--] [PROMPT...]
  manvi tui [flags] [--] [PROMPT...]

Flags:
  --prompt TEXT              Initial prompt to submit once the TUI opens
  -p TEXT                    Short alias for --prompt
  -c, --continue             Resume the most recent saved session
  --resume ID                Resume a saved session by id or unique prefix
  --permission-mode MODE     Starting permission mode (plan, ask, auto, full-access)
  --mode MODE                Alias for --permission-mode
  --                         End flag parsing; treat remaining tokens as literal prompt text
  -h, --help                 Show this help
`

type tuiOptions struct {
	prompt         string
	resume         string
	continueLast   bool
	permissionMode string
	showHelp       bool
}

func parseTUIArgs(args []string) (tuiOptions, error) {
	if len(args) == 0 {
		return tuiOptions{}, nil
	}
	if helpRequested(args) {
		return tuiOptions{showHelp: true}, nil
	}
	values, positional, err := parseInterleavedFlags(args, clidocs.TUIFlags)
	if err != nil {
		return tuiOptions{}, fmt.Errorf("manvi tui: %w", err)
	}
	rawPrompt, hasPrompt := values[clidocs.TUIFlagPrompt.Name]
	if hasPrompt && len(positional) > 0 {
		return tuiOptions{}, fmt.Errorf("manvi tui: unexpected argument(s) %q when --prompt/-p is set", strings.Join(positional, " "))
	}
	p := strings.TrimSpace(rawPrompt)
	if !hasPrompt && len(positional) > 0 {
		p = strings.TrimSpace(strings.Join(positional, " "))
	}
	var continueLast bool
	if rawCont, ok := values[clidocs.TUIFlagContinue.Name]; ok {
		b, parseErr := strconv.ParseBool(rawCont)
		if parseErr != nil {
			return tuiOptions{}, fmt.Errorf("manvi tui: invalid boolean value %q for --%s", rawCont, clidocs.TUIFlagContinue.Name)
		}
		continueLast = b
	}
	resumeID := strings.TrimSpace(values[clidocs.TUIFlagResume.Name])
	if continueLast && resumeID != "" {
		return tuiOptions{}, errors.New("manvi tui: -c/--continue and --resume cannot be used together")
	}
	pm, err := resolvePermissionModeFlags(values[clidocs.TUIFlagPermissionMode.Name], values[clidocs.TUIFlagMode.Name])
	if err != nil {
		return tuiOptions{}, fmt.Errorf("manvi tui: %w", err)
	}
	return tuiOptions{
		prompt:         p,
		resume:         resumeID,
		continueLast:   continueLast,
		permissionMode: pm,
	}, nil
}

// runTUIWithEnv parses TUI arguments and answers help before loading config or
// scaffolding the repository, via the shared staged command lifecycle.
func runTUIWithEnv(env *dispatchEnv, args []string) error {
	return dispatchTUI(env, args)
}

// runTUI starts the full-screen face.
func runTUI(reg *flags.Registry, args []string) error {
	opts, err := parseTUIArgs(args)
	if err != nil {
		return err
	}
	if opts.showHelp {
		_, err := fmt.Fprint(os.Stdout, tuiUsage)
		return err
	}
	return runTUIOpts(reg, opts)
}

func runTUIOpts(reg *flags.Registry, opts tuiOptions) error {
	if err := applyPermissionMode(reg, opts.permissionMode); err != nil {
		return fmt.Errorf("manvi tui: %w", err)
	}
	host := &harnessHost{
		reg:          reg,
		sessions:     map[string]*tuiSession{},
		firstSession: make(chan string, 1),
		initialOpts:  opts,
	}

	// The credential backstop, armed before the first frame. `manvi run`,
	// `manvi watch` and `manvi probe` each wired one and this face wired none,
	// so the one face that is a live terminal — the one where a leaked key is
	// read by a human and scrolled into their scrollback — was the only one
	// printing provider error bodies unredacted.
	_, scrubber := host.creds()

	ctx, cancel := context.WithCancel(context.Background()) //nolint:gocritic // TUI entry point originates the interactive lifecycle root context
	defer cancel()

	// A stop signal ends the run the way a quit does. The terminal is raw, so a
	// Ctrl-C from the keyboard is a key and never reaches here — except while an
	// external editor owns the terminal in cooked mode, when pauseInterrupt
	// suppresses SIGINT cancellation so Ctrl-C stays inside the editor. What
	// does end the run is the window closing (SIGHUP), a supervisor (SIGTERM),
	// or an interrupt sent to the process while raw mode is active. With no
	// handler the default action killed the process on the spot: the alternate
	// screen, mouse reporting and bracketed paste stayed on, the tty stayed raw,
	// the sessions' leases were never released and a turn in flight never saved
	// its log. Cancelling the run's context takes the loop's ordinary exit
	// instead, whose deferred steps restore the terminal and wait for the turns,
	// and the lease release below follows it.
	stopped, pauseInterrupt, releaseSignals := cancelOnSignal(cancel, tuiStopSignals...)
	defer releaseSignals()

	runner, err := tui.New(tui.Config{
		Host:           host,
		Title:          "manvi",
		FirstSession:   true,
		Scrubber:       scrubber,
		PauseInterrupt: pauseInterrupt,
	})
	if errors.Is(err, term.ErrNotATerminal) {
		// Named rather than generic. "not a terminal" sends an operator looking
		// for a bug; naming the face that does work sends them somewhere.
		return errors.New("manvi tui needs an interactive terminal on both stdin and stdout; " +
			"use 'manvi watch' for a pipe, or 'manvi watch --json' for CI")
	}
	if err != nil {
		return err
	}
	host.runner = runner

	restoreMCPRefusalStderr := suppressMCPRefusalsOnStderr()
	defer restoreMCPRefusalStderr()

	// Started before the loop and cancelled with it. The index is the one piece
	// of startup whose cost scales with the repository rather than with the
	// command, so it runs beside the UI instead of in front of it.
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		host.refreshIndexInBackground(ctx)
	}()
	host.startDaemonPoller(ctx)

	if opts.prompt != "" {
		go func() {
			select {
			case sid := <-host.firstSession:
				// Re-buffer for any other listener (e.g. background index refresh).
				select {
				case host.firstSession <- sid:
				default:
				}
				_ = host.Submit(ctx, sid, opts.prompt)
			case <-ctx.Done():
			}
		}()
	}

	runErr := runner.Run(ctx)

	// Drain all queued and in-flight session saves before releasing leases and
	// exiting so clean shutdown never drops the latest turn.
	host.Flush()
	if err := host.closeSessionStore(); err != nil {
		fmt.Fprintf(os.Stderr, "manvi: closing the session store: %v\n", err)
	}

	// Sessions hold leases. A lease that outlives the process is a task no
	// other builder can take until its TTL lapses, so releasing is not
	// best-effort cleanup — it is the last required step, and it runs on a
	// fresh context because the one the UI used is being cancelled.
	releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 20*time.Second) //nolint:gocritic // post-exit lease release must outlive the cancelled TUI context
	defer releaseCancel()
	if err := host.releaseAll(releaseCtx); err != nil {
		fmt.Fprintf(os.Stderr, "manvi: some sessions did not release cleanly: %v\n", err)
	}
	// Whatever the run started and abandoned on the way out -- the index build
	// above, whose kill is a goroutine this process would otherwise outrun --
	// is ended before the process is. An index writer that outlives the session
	// that owns it writes into a repository nobody is watching.
	if problem := endRun(cancel, refreshDone, indexRefreshBound, endLeftoverChildren); problem != "" {
		fmt.Fprintf(os.Stderr, "manvi: %s\n", problem)
	}
	// Read last, so a signal that arrived at any point up to here is reported,
	// including the first one taken while the leases were being released: the
	// handler is still installed then, so it did not kill the process and it
	// did not reach the loop either.
	return stoppedBy(stopped(), runErr)
}

// indexRefreshBound is how long a quit waits for the index refresh to return
// once it has been cancelled. The devmap client abandons a cancelled call at
// once, so the goroutine normally returns in milliseconds; the bound is for one
// that does not, which must not hold the exit. Two seconds leaves the sweep its
// own childrenReapBound after it.
const indexRefreshBound = 2 * time.Second

// endRun ends what the run started and abandoned: the run's context is
// cancelled (a plain quit never cancelled it before, so the refresh was only
// ever ended by the sweep), the refresh goroutine is waited for, for at most
// bound, and only then is sweep run for whatever is still there. A refresh that
// does not return within bound is reported with the sweep's own problems and
// does not delay the sweep.
//
// What the cancel does to the devmap child is not softer than the sweep: the
// pinned DevCouncil client's cancel is itself a group SIGKILL (proc.ConfigureGroup,
// used by devmap's invoke), and its capability probe runs detached from
// cancellation (Client.Probe, deliberately: its result is cached for the next
// caller). Both are DevCouncil's to change (ft-4e2e8926). Until that lands the
// gain is the ordering: the quit has cancelled the build and waited for the
// client to return before it sweeps, instead of sweeping first.
func endRun(cancel context.CancelFunc, refreshDone <-chan struct{}, bound time.Duration, sweep func() string) string {
	cancel()
	var problems []string
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-refreshDone:
	case <-timer.C:
		problems = append(problems, fmt.Sprintf("the index refresh did not stop within %v of the run ending", bound))
	}
	if problem := sweep(); problem != "" {
		problems = append(problems, problem)
	}
	return strings.Join(problems, "; ")
}

// stoppedBy is what a TUI run returns once it is over: the run's own error if
// it failed for a reason of its own, else, when a stop signal arrived, an error
// naming it. A supervisor that stopped the process wants to know it did not
// finish by itself, and it is reported as a failure.
func stoppedBy(sig os.Signal, runErr error) error {
	if sig != nil && (runErr == nil || errors.Is(runErr, context.Canceled)) {
		return fmt.Errorf("stopped by %v", sig)
	}
	return runErr
}

// tuiStopSignals are the signals that end a TUI run.
var tuiStopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// cancelOnSignal cancels the run on the first of sigs and returns which one
// arrived (nil if none has), a pauseInterrupt function that temporarily
// suppresses os.Interrupt cancellation while keeping SIGINT caught (not
// SIG_IGN, so child processes inherit default SIGINT handling), and a function
// that stops listening.
//
// Only the first active signal is taken. Once it has been, the handler is
// removed, so a second signal during the shutdown it started gets the default
// action: an operator who sends another is asking for the process gone now, and
// the bounded waits in the teardown are not a reason to refuse them.
func cancelOnSignal(cancel context.CancelFunc, sigs ...os.Signal) (received func() os.Signal, pauseInterrupt func() (resume func()), release func()) {
	var (
		hasInterrupt bool
		stopSigs     []os.Signal
	)
	for _, sig := range sigs {
		if sig == os.Interrupt {
			hasInterrupt = true
		} else {
			stopSigs = append(stopSigs, sig)
		}
	}

	var interruptCh chan os.Signal
	if hasInterrupt {
		interruptCh = make(chan os.Signal, 1)
		signal.Notify(interruptCh, os.Interrupt)
	}
	var stopCh chan os.Signal
	if len(stopSigs) > 0 {
		stopCh = make(chan os.Signal, 1)
		signal.Notify(stopCh, stopSigs...)
	}

	stopAll := func() {
		if interruptCh != nil {
			signal.Stop(interruptCh)
		}
		if stopCh != nil {
			signal.Stop(stopCh)
		}
	}

	pauseReq := make(chan chan struct{})
	resumeReq := make(chan chan struct{})
	done := make(chan struct{})
	stoppedCh := make(chan struct{})
	var (
		mu  sync.Mutex
		got os.Signal
	)

	go func() {
		defer close(stoppedCh)
		pauseDepth := 0
		for {
			select {
			case ack := <-pauseReq:
				pauseDepth++
				close(ack)
			case ack := <-resumeReq:
				for drained := false; !drained; {
					select {
					case <-interruptCh:
					default:
						drained = true
					}
				}
				if pauseDepth > 0 {
					pauseDepth--
				}
				close(ack)
			case sig := <-interruptCh:
				if pauseDepth > 0 {
					continue
				}
				mu.Lock()
				got = sig
				mu.Unlock()
				stopAll()
				cancel()
				return
			case sig := <-stopCh:
				mu.Lock()
				got = sig
				mu.Unlock()
				stopAll()
				cancel()
				return
			case <-done:
				return
			}
		}
	}()

	pauseInterrupt = func() func() {
		ack := make(chan struct{})
		select {
		case pauseReq <- ack:
			select {
			case <-ack:
			case <-stoppedCh:
			}
		case <-stoppedCh:
			return func() {}
		}
		var resumeOnce sync.Once
		return func() {
			resumeOnce.Do(func() {
				ack := make(chan struct{})
				select {
				case resumeReq <- ack:
					select {
					case <-ack:
					case <-stoppedCh:
					}
				case <-stoppedCh:
				}
			})
		}
	}

	var once sync.Once
	return func() os.Signal {
			mu.Lock()
			defer mu.Unlock()
			return got
		}, pauseInterrupt, func() {
			once.Do(func() {
				stopAll()
				close(done)
			})
		}
}

// tuiSession is one session's own harness state.
//
// Each gets its own log, gate, and tool pipeline rather than sharing one. A
// shared log would interleave two turns' records into a single history, and
// that history is the only thing a model request is projected from.
type tuiSession struct {
	id    string
	title string
	// storeID is the identifier this session is persisted under, which is not
	// the same string as id.
	//
	// id is a tab label — "S1", "S2" — assigned in the order tabs open, and it
	// is neither stable across runs nor a valid session identifier: the store
	// requires lowercase hex, and it refused every one of these. Separating the
	// two is what lets the label stay legible while the file stays resumable by
	// the same `manvi run --resume` the headless face uses.
	storeID string

	log      *session.Log
	gate     *gate.Gate
	native   *devcouncil.Registry
	pipeline *tools.Registry
	// dynamicTools holds the last dynamic turn's projected registry so
	// consecutive dynamic turns preserve activated tools/groups without ever
	// mutating the base s.pipeline. Cleared whenever a turn leaves dynamic mode,
	// so re-entering it starts without the earlier activations.
	dynamicTools *tools.Registry
	// turn keeps what the per-turn skills and harness-spec resolution carries
	// between turns: the faults of the last turn, so a standing condition is
	// reported once and not on every turn of the session, and the roles a spec
	// registered, so the next spec replaces them.
	turn turnState
	// subMeter totals what this session's sub-agents have spent, so the usage
	// this face reports is the whole bill rather than the dispatching agent's
	// share of it.
	subMeter *subAgentMeter
	// liveUsage tracks cumulative in-turn token spend from parent StepEnd
	// records and s.subMeter deltas to post ActionLiveUsage to the TUI runner.
	liveUsage *liveTurnUsage

	// attachMu guards the resolved-provider block below.
	//
	// One turn per session means a session's own goroutine is the only writer
	// during normal work. A settings change is the exception: `/flags set
	// llm.provider.default` drops the cached provider so the next turn resolves
	// it again, and that drop runs on the command's goroutine while another
	// session's turn may be starting on its own. The window is small and the
	// consequence is not — a torn read here hands the agent loop a provider
	// with someone else's model name.
	attachMu sync.Mutex
	provider llm.Provider
	model    string
	effort   string
	// effortCeiling is how far a turn in this session may raise effort when it
	// stops making progress. Resolved at attach beside effort, because the two
	// are only serviceable together and a ceiling found to be wrong after a
	// prompt has been typed reads as the harness losing the turn.
	effortCeiling string
	registry      *llm.Registry
	// tiers is the checked tier profile children of this session are placed
	// on, resolved at attach with the provider it was checked against; nil off
	// anthropic.
	tiers agents.TierProfile
	// roster is the operator's team, resolved at attach with the tiers.
	roster agents.Roster
	// fallbacks are the tiers' fallbacks, resolved at attach with the tiers.
	fallbacks map[agents.Tier]agents.TierSpec

	// lifeMu serializes turn execution against CloseSession so no Submit or
	// Command starts once closing begins and devcouncil_release_task never
	// runs concurrently with an active turn.
	lifeMu      sync.Mutex
	closing     bool
	activeTurns int
	turnsIdle   chan struct{}
}

func (s *tuiSession) beginTurn() error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closing {
		return fmt.Errorf("session %s is closing", s.id)
	}
	if s.activeTurns == 0 {
		s.turnsIdle = make(chan struct{})
	}
	s.activeTurns++
	return nil
}

func (s *tuiSession) endTurn() {
	s.lifeMu.Lock()
	if s.activeTurns > 0 {
		s.activeTurns--
		if s.activeTurns == 0 && s.turnsIdle != nil {
			close(s.turnsIdle)
			s.turnsIdle = nil
		}
	}
	s.lifeMu.Unlock()
}

func (s *tuiSession) beginClose(ctx context.Context) error {
	s.lifeMu.Lock()
	s.closing = true
	waitCh := s.turnsIdle
	s.lifeMu.Unlock()
	if waitCh == nil {
		return nil
	}
	select {
	case <-waitCh:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("session %s still has an active turn: %w", s.id, ctx.Err())
	}
}

type saveRequest struct {
	sessionID string
	storeID   string
	log       *session.Log
	store     *session.Store
}

// sessionSaver serialises and coalesces background saves for one TUI session.
//
// It holds a bounded single-slot pending request: if one or more turns finish
// while a previous Store.Save is still in flight, they coalesce into one
// follow-up Store.Save that persists the latest log state after the in-flight
// save completes. The worker goroutine exits once the queue drains so idle
// sessions do not retain goroutines.
type sessionSaver struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending *saveRequest
	running bool
	active  bool
}

func (w *sessionSaver) enqueue(h *harnessHost, req saveRequest) {
	w.mu.Lock()
	w.pending = &req
	if !w.active {
		w.active = true
		go w.run(h)
	}
	w.mu.Unlock()
}

func (w *sessionSaver) run(h *harnessHost) {
	for {
		w.mu.Lock()
		if w.pending == nil {
			w.active = false
			w.running = false
			if w.cond != nil {
				w.cond.Broadcast()
			}
			w.mu.Unlock()
			return
		}
		req := *w.pending
		w.pending = nil
		w.running = true
		w.mu.Unlock()

		// Runs outside w.mu, h.saveMu, and h.mu so interactive turns and other
		// sessions never block on disk fsync.
		if err := h.execSave(req); err != nil {
			h.reportPersistError(req.sessionID, err)
		}
	}
}

func (w *sessionSaver) flush() {
	w.mu.Lock()
	if w.cond == nil {
		w.cond = sync.NewCond(&w.mu)
	}
	for w.active || w.pending != nil || w.running {
		w.cond.Wait()
	}
	w.mu.Unlock()
}

func (h *harnessHost) sessionSaver(storeID string) *sessionSaver {
	h.saveMu.Lock()
	defer h.saveMu.Unlock()
	if h.saves == nil {
		h.saves = map[string]*sessionSaver{}
	}
	w := h.saves[storeID]
	if w == nil {
		w = &sessionSaver{}
		h.saves[storeID] = w
	}
	return w
}

func (h *harnessHost) execSave(req saveRequest) error {
	if h.saveSession != nil {
		_, err := h.saveSession(req.store, req.storeID, req.log)
		return err
	}
	_, err := req.store.Save(req.storeID, req.log)
	return err
}

func (h *harnessHost) reportPersistError(sessionID string, err error) {
	if err == nil {
		return
	}
	// Reported, never silent. A session that is not being written to disk
	// looks exactly like one that is, right up to the moment someone needs
	// it back.
	h.sinkFor(sessionID).Emit(ui.Event{
		Kind: ui.KindNotice, At: time.Now().UTC(),
		Text: "this session is not being saved: " + err.Error(),
	})
}

// Flush blocks until every in-flight and queued background session save has
// finished. Called on clean TUI shutdown and during panic recovery so queued
// turns are durable before exit.
func (h *harnessHost) Flush() {
	h.saveMu.Lock()
	savers := make([]*sessionSaver, 0, len(h.saves))
	for _, w := range h.saves {
		savers = append(savers, w)
	}
	h.saveMu.Unlock()
	for _, w := range savers {
		w.flush()
	}
}

func (h *harnessHost) flushSession(s *tuiSession) {
	if s == nil || s.storeID == "" {
		return
	}
	h.saveMu.Lock()
	w := h.saves[s.storeID]
	h.saveMu.Unlock()
	if w != nil {
		w.flush()
	}
}

// persist schedules a session's log to be written to the same store the
// headless face resumes from.
//
// Called at the end of every turn, it hands the save to the session's
// background coalescing worker rather than blocking the interactive prompt on
// disk fsync. Rapid consecutive turns coalesce into at most one follow-up save
// behind an in-flight write, and clean TUI shutdown and panic recovery call
// Flush to drain all queued writes synchronously. A hard kill (SIGKILL) or
// sudden power loss before the background worker finishes writeNew can lose
// the most recent turn.
func (h *harnessHost) persist(s *tuiSession) error {
	if s == nil || s.log == nil {
		return nil
	}
	if s.storeID == "" {
		// A session that never got an identifier cannot be written anywhere.
		// Reported rather than skipped: silently not saving is the behaviour
		// being replaced.
		return errors.New("this session has no durable identifier")
	}
	store := h.sessionStore()
	h.sessionSaver(s.storeID).enqueue(h, saveRequest{
		sessionID: s.id,
		storeID:   s.storeID,
		log:       s.log,
		store:     store,
	})
	return nil
}

// attached is the resolved provider block, taken as one consistent snapshot.
type attached struct {
	provider      llm.Provider
	registry      *llm.Registry
	model         string
	effort        string
	effortCeiling string
	tiers         agents.TierProfile
	roster        agents.Roster
	fallbacks     map[agents.Tier]agents.TierSpec
}

// attachment reads the block under the lock. A caller that read the five fields
// separately could pick up a provider from before a settings change and a model
// from after it.
func (s *tuiSession) attachment() attached {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	return attached{s.provider, s.registry, s.model, s.effort, s.effortCeiling, s.tiers, s.roster, s.fallbacks}
}

// detach drops the resolved provider so the next turn resolves it again.
func (s *tuiSession) detach() {
	s.attachMu.Lock()
	defer s.attachMu.Unlock()
	s.provider, s.registry, s.model, s.effort, s.effortCeiling = nil, nil, "", "", ""
	s.tiers = nil
	s.roster = agents.Roster{}
	s.fallbacks = nil
}

type harnessHost struct {
	reg    *flags.Registry
	runner *tui.Runner

	// busyTurns is injected in tests. tui.New refuses to build a runner
	// without a real terminal, so the alternative to a seam here is a guard
	// about concurrent turns that is never exercised by a test. Nil means ask
	// the runner, which is what every production path does.
	busyTurns func(exclude string) []string
	// rebuildRegistry is injected in tests; nil builds the registry from the
	// configuration as a new process would.
	rebuildRegistry func() (*flags.Registry, error)
	// sinks is injected in tests, for the same reason: without a runner every
	// event a command or a turn reports goes nowhere, so what the transcript
	// would have said could not be asserted at all. Nil means ask the runner.
	sinks func(sessionID string) ui.Sink
	// workspaceRootOverride pins the workspace root in tests without chdir.
	workspaceRootOverride string

	// credOnce guards the two fields below, which are built on first use rather
	// than in a constructor: a harnessHost assembled by a test sets only the
	// fields that test needs, and a nil resolver reached from a turn would be a
	// panic in production code that no test covers.
	// Daemon client and parked-approval deduplication for scheduled sessions.
	daemonMu sync.Mutex
	daemon   *daemonClient
	// syncMu runs one daemon poll at a time and guards approvalCards, the parked
	// approvals this terminal has put to its operator. With polls in order, one
	// begun before an answer can never bring that answer's card back.
	syncMu        sync.Mutex
	approvalCards map[string]*approvalCard
	noDaemonSpawn bool
	// daemonPost takes what a daemon poll reports in place of the runner. Set in
	// tests, where there is no terminal to build a runner for.
	daemonPost func(tui.Action)
	credOnce   sync.Once
	// resolver is this process's one credential resolver, and scrubber is the
	// backstop armed from it. One of each, shared: a scrubber armed from a
	// resolver that some other part of the process replaced is a backstop that
	// does not hold the values actually in use.
	resolver *credentials.Resolver
	scrubber *credentials.Scrubber

	// firstSession carries the id of the session that opens first. The index
	// refresh runs before any session exists and has to report into a
	// transcript, and reporting into whichever session happens to be on screen
	// when it finishes would put a startup fact into a turn it has nothing to
	// do with. Buffered, and sent to once, so the send never blocks the UI.
	firstSession chan string
	announceOnce sync.Once
	initialOpts  tuiOptions
	resumedOnce  sync.Once

	mu       sync.Mutex
	sessions map[string]*tuiSession
	seq      int

	// store persists every session this process runs. One for the process,
	// not one per save: a Store remembers the generation it last wrote, and
	// refuses to replace a generation it has no record of as another run's
	// work — so a store built fresh for each turn refused every save after the
	// first. Built on first use, against the directory current at that moment.
	storeMu  sync.Mutex
	store    *session.Store
	storeDir string

	// saves coordinates per-session asynchronous coalesced persistence, keyed
	// by tuiSession.storeID. saveMu guards only map lookup/creation and is
	// never held while calling Store.Save or waiting in Flush.
	saveMu sync.Mutex
	saves  map[string]*sessionSaver
	// saveSession is injected in tests to observe or gate background saves;
	// nil calls store.Save directly.
	saveSession func(store *session.Store, storeID string, log *session.Log) (session.SaveReport, error)

	// turnLockHeld is true on temporary hosts (such as daemon scheduled turns)
	// whose caller already holds the cross-process session turn lock across
	// Store.Load through host.Flush.
	turnLockHeld bool
}

// sessionStore returns this process's session store for the current state
// directory.
func (h *harnessHost) sessionStore() *session.Store {
	h.storeMu.Lock()
	defer h.storeMu.Unlock()
	if dir := sessionsDir(); h.store == nil || h.storeDir != dir {
		if h.store != nil {
			// The store it replaces holds its database open; left open it
			// leaks a handle per state-directory change, and on Windows keeps
			// that directory from being removed.
			_ = h.store.Close()
		}
		h.store, h.storeDir = session.NewStore(dir), dir
	}
	return h.store
}

// closeSessionStore closes the session store's database. Saves are flushed
// first, so nothing queued is lost; a later sessionStore call opens it again.
func (h *harnessHost) closeSessionStore() error {
	h.Flush()
	h.storeMu.Lock()
	defer h.storeMu.Unlock()
	if h.store == nil {
		return nil
	}
	err := h.store.Close()
	h.store, h.storeDir = nil, ""
	return err
}

// Commands lists the slash commands, which are the CLI subcommands, plus
// /compact, which acts on an open conversation and so has no CLI form.
//
// Same names, same arguments, same code. A TUI with its own parallel command
// implementations is a second surface to keep in step, and the two diverge on
// the first fix applied to only one.
func (h *harnessHost) Commands() []tui.CommandSpec {
	specs := make([]tui.CommandSpec, len(hostSlashCommands()))
	for i, cmd := range hostSlashCommands() {
		specs[i] = cmd.spec
	}
	return specs
}

// newSessionState builds one session's harness state: its tool surface, the
// gate that judges it, and its log.
//
// Split out of NewSession so the wiring can be asserted without a terminal.
// The invariant it carries is one line long and was wrong for as long as the
// TUI has existed: the gate a session answers /check and /allow from must be
// the gate its tool surface writes through, not a second one built beside it.
// Two gates are two ledgers and two navigation indexes, and nothing in the
// running system ever prints which of them answered.
func newSessionState(ctx context.Context, reg *flags.Registry, id, storeID string, approver ui.Approver) (*tuiSession, error) {
	return newSessionStateWithLog(ctx, reg, id, storeID, newSessionLog(), approver)
}

// newSessionStateWithLog builds one session's harness state backed by log,
// replaying any recorded tool activations when resuming an existing session.
func newSessionStateWithLog(ctx context.Context, reg *flags.Registry, id, storeID string, log *session.Log, approver ui.Approver) (*tuiSession, error) {
	// The session's own approval seam is attached to its tools, so a blocked
	// write escalates to this session's card rather than to whichever one
	// happens to be on screen. The surface is the agent's: it carries the
	// work_* board tools, named in their audit trail by storeID.
	native, pipeline, err := agentTools(ctx, reg, approver, storeID)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = newSessionLog()
	}
	if log.Len() > 0 {
		replayToolActivations(log, pipeline)
	}
	attachToolActivationLogger(log, pipeline)
	attachLeaseLogger(log, native)
	return &tuiSession{
		id: id, title: "session " + id, storeID: storeID,
		log:    log,
		gate:   native.Gate(),
		native: native, pipeline: pipeline,
		subMeter:  &subAgentMeter{},
		liveUsage: &liveTurnUsage{},
	}, nil
}

// sessionLeaseSink persists task lease acquisitions and releases to the
// session log so live sessions and resumed sessions project ui.KindLease.
// The lease token is a credential and is deliberately never recorded.
type sessionLeaseSink struct {
	sess *devcouncil.Session
	log  *session.Log
}

func (s sessionLeaseSink) HoldLease(taskID, _ string) {
	if s.log == nil || taskID == "" {
		return
	}
	owner := ""
	if s.sess != nil {
		owner = s.sess.State().Owner
	}
	_, _ = s.log.Append(session.LeaseChanged, session.LeaseChangedData{
		TaskID: taskID,
		Action: "acquired",
		Owner:  owner,
	})
}

func (s sessionLeaseSink) DropLease(taskID string) {
	if s.log == nil || taskID == "" {
		return
	}
	owner := ""
	if s.sess != nil {
		owner = s.sess.State().Owner
	}
	_, _ = s.log.Append(session.LeaseChanged, session.LeaseChangedData{
		TaskID: taskID,
		Action: "released",
		Owner:  owner,
	})
}

func attachLeaseLogger(log *session.Log, native *devcouncil.Registry) {
	if log == nil || native == nil {
		return
	}
	root := native.RootSession()
	if root == nil {
		return
	}
	root.SetLeaseSink(sessionLeaseSink{sess: root, log: log})
}

// liveTurnUsage tracks cumulative in-turn token spend across parent StepEnd
// events and delegated sub-agent completions.
type liveTurnUsage struct {
	mu           sync.Mutex
	parentIn     int
	parentOut    int
	subBeforeIn  int
	subBeforeOut int
}

func (u *liveTurnUsage) start(subBaseline devcouncil.SubAgentUsage) {
	if u == nil {
		return
	}
	u.mu.Lock()
	u.parentIn = 0
	u.parentOut = 0
	u.subBeforeIn = subBaseline.InputTokens
	u.subBeforeOut = subBaseline.OutputTokens
	u.mu.Unlock()
}

func (u *liveTurnUsage) addParent(in, out int, subNow devcouncil.SubAgentUsage) (int, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if in > 0 {
		u.parentIn += in
	}
	if out > 0 {
		u.parentOut += out
	}
	return u.totalsLocked(subNow)
}

func (u *liveTurnUsage) onSubAgent(subNow devcouncil.SubAgentUsage) (int, int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.totalsLocked(subNow)
}

func (u *liveTurnUsage) totalsLocked(subNow devcouncil.SubAgentUsage) (int, int) {
	subIn := subNow.InputTokens - u.subBeforeIn
	if subIn < 0 {
		subIn = 0
	}
	subOut := subNow.OutputTokens - u.subBeforeOut
	if subOut < 0 {
		subOut = 0
	}
	return u.parentIn + subIn, u.parentOut + subOut
}

// toolArgsEvery is how often a call whose arguments are still streaming is
// reported. The terminal needs to know only that bytes arrive.
const toolArgsEvery = time.Second

// toolArgsWatch reports the arguments of a call while the model writes them.
// ui.Project leaves those chunks out, as the call is logged whole a moment later
// and would be drawn twice; without this a long one reads as a stalled turn.
type toolArgsWatch struct {
	mu   sync.Mutex
	last time.Time
}

// action is the report chunk event e calls for: one for every start, and for
// deltas no more than one in toolArgsEvery.
func (w *toolArgsWatch) action(id string, e session.Event) (tui.ActionToolArguments, bool) {
	// Most chunks are text. They are told apart from the raw bytes, which costs
	// a scan of one piece; the decoded kind is what decides.
	start := bytes.Contains(e.Data, []byte(llm.ChunkToolCallStart))
	if !start && !bytes.Contains(e.Data, []byte(llm.ChunkToolCallDelta)) {
		return tui.ActionToolArguments{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !start && e.At.Sub(w.last) < toolArgsEvery {
		return tui.ActionToolArguments{}, false
	}
	var chunk llm.Chunk
	if err := json.Unmarshal(e.Data, &chunk); err != nil {
		// The projection of the same event says so in the transcript.
		return tui.ActionToolArguments{}, false
	}
	switch chunk.Kind {
	case llm.ChunkToolCallStart:
	case llm.ChunkToolCallDelta:
		if e.At.Sub(w.last) < toolArgsEvery {
			return tui.ActionToolArguments{}, false
		}
	default:
		return tui.ActionToolArguments{}, false
	}
	w.last = e.At
	return tui.ActionToolArguments{SessionID: id, At: e.At, Tool: chunk.ToolName}, true
}

func attachLiveUsageObserver(s *tuiSession, post func(tui.Action)) {
	if s == nil || post == nil {
		return
	}
	if s.liveUsage == nil {
		s.liveUsage = &liveTurnUsage{}
	}
	if s.log != nil {
		var toolArgs toolArgsWatch
		s.log.Observe(func(e session.Event) {
			switch e.Type {
			case session.AssistantChunk:
				if a, ok := toolArgs.action(s.id, e); ok {
					post(a)
				}
			case session.TurnStart:
				s.liveUsage.start(s.subMeter.Total())
			case session.StepEnd:
				if len(e.Data) == 0 {
					return
				}
				var data session.StepEndData
				if err := json.Unmarshal(e.Data, &data); err != nil {
					return
				}
				if data.Usage.InputTokens <= 0 && data.Usage.OutputTokens <= 0 {
					return
				}
				in, out := s.liveUsage.addParent(data.Usage.InputTokens, data.Usage.OutputTokens, s.subMeter.Total())
				post(tui.ActionLiveUsage{SessionID: s.id, InputTokens: in, OutputTokens: out})
			}
		})
	}
	if s.subMeter != nil {
		s.subMeter.SetObserver(func() {
			in, out := s.liveUsage.onSubAgent(s.subMeter.Total())
			if in <= 0 && out <= 0 {
				return
			}
			post(tui.ActionLiveUsage{SessionID: s.id, InputTokens: in, OutputTokens: out})
		})
	}
}

// Settings reports the flag catalogue for the settings picker.
//
// Generated from the registry, like `manvi flags` is, so the picker cannot list
// a setting the harness does not have or miss one it does. It is a read: the
// picker arms `/flags set`, and that command is the only thing that moves a
// value.
func (h *harnessHost) Settings() []tui.SettingSpec {
	keys := h.reg.Keys()
	specs := make([]tui.SettingSpec, 0, len(keys))
	for _, key := range keys {
		def, ok := h.reg.Def(key)
		if !ok {
			continue
		}
		// What the harness obeys, not what is stored: under the dev posture
		// policy.file.mode is stored "enforce" and obeyed as "advisory", and
		// a picker reading the stored value marked the gate "at its safest"
		// while it only reported. The same resolver as `manvi flags`, so the
		// two cannot disagree.
		value, err := effectiveFlagValue(h.reg, key)
		if err != nil {
			// Listed with the failure in place of the value rather than
			// dropped. A setting missing from the picker reads as a setting the
			// harness does not have, which is the opposite of what a lookup
			// error means.
			specs = append(specs, tui.SettingSpec{
				Key: key, Value: "unreadable: " + err.Error(),
				Origin: "error", Mutable: string(def.Mutable),
				Safety: def.Safety, Summary: def.Description,
			})
			continue
		}
		specs = append(specs, tui.SettingSpec{
			Key:      key,
			Value:    value.Raw,
			Origin:   string(value.Origin),
			Mutable:  string(def.Mutable),
			Safety:   def.Safety,
			AtSafest: !def.Safety || value.Raw == safestValue(def),
			Choices:  def.Values,
			Summary:  def.Description,
		})
	}
	return specs
}

// NewSession builds a session and its harness state.
func (h *harnessHost) NewSession(ctx context.Context) (string, string, error) {
	h.mu.Lock()
	h.seq++
	id := fmt.Sprintf("S%d", h.seq)
	h.mu.Unlock()

	// Minted here rather than derived from the tab label, which is not a valid
	// identifier and is reused by the next run's first tab. It is minted before
	// the tool surface because the surface names its board audit trail by it.
	var (
		storeID    string
		resumedLog *session.Log
		err        error
	)
	var resumeRef string
	var continueLatest bool
	h.resumedOnce.Do(func() {
		resumeRef = h.initialOpts.resume
		continueLatest = h.initialOpts.continueLast
	})
	if continueLatest {
		st := h.sessionStore()
		latest, latestErr := st.Latest()
		if latestErr != nil {
			return "", "", fmt.Errorf("--continue: %w", latestErr)
		}
		resumeRef = latest
	}
	if resumeRef != "" {
		st := h.sessionStore()
		resolvedID, loadErr := st.Resolve(resumeRef)
		if loadErr != nil {
			return "", "", fmt.Errorf("--resume %q: %w", resumeRef, loadErr)
		}
		loaded, _, loadErr := st.Load(resolvedID)
		if loadErr != nil {
			return "", "", fmt.Errorf("--resume %q: %w", resumeRef, loadErr)
		}
		storeID = resolvedID
		resumedLog = loaded
	} else {
		storeID, err = session.NewID()
		if err != nil {
			return "", "", fmt.Errorf("this session could not be given a durable identifier: %w", err)
		}
	}
	var approver ui.Approver
	if h.runner != nil {
		approver = h.runner.Approver(id)
	}
	var s *tuiSession
	restoreStderr := suppressMCPRefusalsOnStderr()
	if resumedLog != nil {
		s, err = newSessionStateWithLog(ctx, h.reg, id, storeID, resumedLog, approver)
	} else {
		s, err = newSessionState(ctx, h.reg, id, storeID, approver)
	}
	restoreStderr()
	if err != nil {
		return "", "", err
	}

	sink := h.sinkFor(id)
	// The face reads the log rather than a stream emitted beside it, so what
	// the terminal shows is by construction what the model saw.
	s.log.Observe(ui.ProjectSink(sink))
	attachLiveUsageObserver(s, func(a tui.Action) {
		if h.runner != nil {
			h.runner.Send(a)
		}
	})

	h.mu.Lock()
	h.sessions[id] = s
	h.mu.Unlock()
	h.announceSession(s, sink, resumedLog)
	// Last: an initial prompt starts on this, and its events belong after the
	// banner and the replayed transcript.
	h.announceOnce.Do(func() { h.firstSession <- s.id })
	return s.id, s.title, nil
}

// announceSession emits what a new tab opens with: the banner, the MCP and model
// notices and, for a resumed session, its saved transcript.
func (h *harnessHost) announceSession(s *tuiSession, sink ui.Sink, resumedLog *session.Log) {
	posture, _, _ := h.reg.String(flags.HarnessPosture)
	if h.isPlanMode() {
		posture = permissionModePlan
	}
	provider, _, _ := h.reg.String(flags.LLMDefaultProvider)
	model, unresolved := h.describeModel(provider)
	wsRoot := projectRoot()
	gitBranch := resolveGitBranch(wsRoot)
	// Weakened settings ride on the session's opening event rather than a
	// notice of their own. They are still announced on every session and still
	// held on the status bar, which folds them from whichever event carries
	// them; what changed is that the banner, which already states the posture
	// in a sentence, draws the rest beneath it instead of a second entry
	// repeating "harness.posture=dev" under a headline that said nothing else.
	sink.Emit(ui.Event{
		Kind: ui.KindSessionStart, At: time.Now().UTC(),
		Posture: posture, Model: model, Weakened: weakenedNames(h.reg),
		WorkspaceRoot: wsRoot, GitBranch: gitBranch,
	})
	// Surface refused MCP declarations on the event wire so they appear in the
	// TUI transcript and mark Status.Degraded rather than disappearing into
	// alt-screen stderr.
	if core := harnessCoreFor(s.pipeline); core != nil && core.mcp != nil {
		if skipped := core.mcp.Skipped(); len(skipped) > 0 {
			lines, more := mcpRefusalLines(skipped, bootRefusalNotices)
			if more > 0 {
				lines = append(lines, fmt.Sprintf("+%d more declarations not offered; `manvi doctor` lists them", more))
			}
			summary := fmt.Sprintf("mcp: %d declaration(s) not offered", len(skipped))
			sink.Emit(ui.Event{
				Kind:     ui.KindNotice,
				At:       time.Now().UTC(),
				Text:     "MCP declarations not offered: " + fmt.Sprintf("%d", len(skipped)),
				Detail:   strings.Join(lines, "\n"),
				Degraded: []string{summary},
			})
		}
	}
	// The banner has room for a word and the reason is a sentence, so the
	// reason goes here rather than being lost to the word. It is emitted per
	// session on the same rule as the weakened settings above: a session
	// that cannot send a turn is not a fact that stops being true because an
	// earlier session already said it.
	if unresolved != "" {
		sink.Emit(ui.Event{
			Kind: ui.KindNotice, At: time.Now().UTC(),
			Text:     provider + " has no usable model: " + unresolved,
			Degraded: []string{"a turn cannot be sent until a model is set"},
		})
	}
	if resumedLog != nil {
		held := ""
		if s.native != nil {
			held = s.native.Session().TaskID
		}
		replayResumedLog(sink, resumedLog.Events(), held)
	}
}

// resolveGitBranch reads the repository's current branch name directly from
// .git/HEAD without spawning a git subprocess. Supports both standard .git
// directories and worktree/submodule .git pointer files.
func resolveGitBranch(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	gitPath := filepath.Join(root, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return ""
	}
	gitDir := gitPath
	if !info.IsDir() {
		raw, err := readBoundedFile(gitPath, 1024)
		if err != nil {
			return ""
		}
		line := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(line, "gitdir:") {
			return ""
		}
		target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
		if target == "" {
			return ""
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		gitDir = filepath.Clean(target)
	}
	headBytes, err := readBoundedFile(filepath.Join(gitDir, "HEAD"), 512)
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(headBytes))
	if head == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(head, "ref:"); ok {
		ref := strings.TrimSpace(rest)
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return branch
		}
		return ref
	}
	if len(head) >= 7 {
		return head[:7]
	}
	return head
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // reads repository .git/HEAD metadata from resolved project root
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

// replayResumedLeases projects the lease history a resumed log recorded, then
// states the lease this session actually holds.
//
// A lease belongs to the process that checked it out. A resumed session's
// registry starts out holding nothing, so an acquisition the earlier run never
// released — it crashed, or was killed before shutdown gave the lease back — is
// history rather than a lease this session can renew or release. Replayed on
// its own it left the status bar, dashboard, switcher and inspector naming a
// task this session does not hold, and closing the session released nothing
// because nothing was held. The closing event settles every view on held.
func replayResumedLeases(sink ui.Sink, events []session.Event, held string) {
	shown := ""
	for _, e := range events {
		if e.Type != session.LeaseChanged {
			continue
		}
		for _, out := range ui.Project(e) {
			sink.Emit(out)
			if out.Kind == ui.KindLease {
				shown = out.TaskID
			}
		}
	}
	settleResumedLease(sink, shown, held)
}

// settleResumedLease states the lease this session holds when the replayed
// history ended on another.
func settleResumedLease(sink ui.Sink, shown, held string) {
	if shown == held {
		return
	}
	text := "holding the lease on " + held
	if shown != "" {
		text = "the lease on " + shown + " was taken by the resumed run and is not held by this session"
	}
	sink.Emit(ui.Event{Kind: ui.KindLease, At: time.Now().UTC(), TaskID: held, Text: text})
}

// describeModel reports the model that would be used, and — when there is none
// — the resolver's own account of why, for the caller to emit beside the banner.
//
// A nil provider is passed deliberately: this fills a banner at session start,
// and the local adapter's model list is a network round trip to a server that
// may not be up. Configuration alone answers this — MANVI_MODEL, or the
// provider's own setting — and anything it cannot answer is honestly
// "unconfigured" rather than worth blocking the first frame on.
//
// The reason is returned rather than discarded, which is the repair. The
// resolver does not fail vaguely: it answers `set MANVI_MODEL — anthropic
// serves: claude-opus-5, …`, naming the variable to set and the values that
// would work. All of that was being thrown away for the word "unconfigured",
// which tells an operator that something is wrong and nothing about what to do,
// on the one screen where they have not yet done anything else to look at.
func (h *harnessHost) describeModel(provider string) (label, unresolved string) {
	model, _, err := resolveModelFor(context.Background(), provider, nil, h.reg) //nolint:gocritic // nil provider makes resolveModelFor config-only with no network I/O
	if err != nil {
		return provider + " (unconfigured)", err.Error()
	}
	return model, ""
}

// CloseSession flushes any pending save and releases whatever the session held.
func (h *harnessHost) CloseSession(ctx context.Context, id string) error {
	h.mu.Lock()
	s := h.sessions[id]
	h.mu.Unlock()
	if s == nil {
		return nil
	}
	if err := s.beginClose(ctx); err != nil {
		return err
	}
	h.mu.Lock()
	owned := h.sessions[id] == s
	if owned {
		delete(h.sessions, id)
	}
	h.mu.Unlock()
	if !owned {
		return nil
	}
	h.flushSession(s)
	return s.release(ctx)
}

// release gives back the session's lease, if it holds one.
//
// It goes through the tool an agent would call rather than reaching into the
// store, so shutdown exercises the same path — including its policy checks —
// that a release during a turn does.
func (s *tuiSession) release(ctx context.Context) error {
	if s.native == nil || s.native.Session().TaskID == "" {
		return nil
	}
	result := s.pipeline.Run(ctx, tools.Call{
		ID: "shutdown", Name: "devcouncil_release_task", Arguments: []byte(`{}`),
	})
	if result.IsError {
		return errors.New(result.Text)
	}
	return nil
}

func (h *harnessHost) releaseAll(ctx context.Context) error {
	h.mu.Lock()
	sessions := make([]*tuiSession, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.sessions = map[string]*tuiSession{}
	h.mu.Unlock()

	var failures []string
	for _, s := range sessions {
		if err := s.beginClose(ctx); err != nil {
			failures = append(failures, s.id+": "+err.Error())
			continue
		}
		if err := s.release(ctx); err != nil {
			failures = append(failures, s.id+": "+err.Error())
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

func (h *harnessHost) session(id string) (*tuiSession, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[id]
	if !ok {
		return nil, fmt.Errorf("no session %s", id)
	}
	return s, nil
}

// Cancel is a no-op beyond the context the runner already cancelled: the agent
// loop stops on its context, and the lease is released by CloseSession rather
// than here, because a cancelled turn's task is still checked out to this
// session and taking it away mid-edit would be worse than holding it.
func (h *harnessHost) Cancel(string) {}

// Files implements tui.FileCompleter, supplying workspace-relative file paths
// for @-mention completion in the composer. Skips hidden/vendor/build trees
// and bounds the walk so completion stays instantaneous on large repositories.
//
// The paths start at the workspace root, as the viewer and the agent's file
// tools read them from there and not from where the session was started.
func (h *harnessHost) Files(query string) []string {
	root := h.workspaceRoot()
	const maxFiles = 200
	q := strings.ToLower(strings.TrimSpace(query))
	var out []string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // an unreadable entry is skipped so the rest of the suggestions still come back
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "target" || name == "tmp") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil //nolint:nilerr // a path that cannot be made relative to the root is skipped, not offered
		}
		rel = filepath.ToSlash(rel)
		if q == "" || strings.Contains(strings.ToLower(rel), q) {
			out = append(out, rel)
			if len(out) >= maxFiles {
				return fs.SkipAll
			}
		}
		return nil
	})
	return out
}

func (h *harnessHost) workspaceRoot() string {
	if h != nil && strings.TrimSpace(h.workspaceRootOverride) != "" {
		return h.workspaceRootOverride
	}
	return projectRoot()
}

// ReadWorkspaceFile implements tui.FileReader, performing workspace-bounded,
// symlink-safe, FIFO-safe, hardlink-safe, size-capped reads through treefile.
func (h *harnessHost) ReadWorkspaceFile(reqPath string, maxBytes int64) (tui.FileReadResult, error) {
	wsRoot := h.workspaceRoot()
	if strings.TrimSpace(wsRoot) == "" {
		return tui.FileReadResult{}, errors.New("workspace root is unavailable")
	}
	if maxBytes <= 0 {
		maxBytes = tui.DefaultFileViewMaxBytes
	}
	raw := strings.TrimSpace(reqPath)
	if raw == "" || strings.ContainsRune(raw, 0) || winpath.IsUNCOrDevicePath(raw) {
		return tui.FileReadResult{}, fmt.Errorf("%w: invalid file path", treefile.ErrRefused)
	}

	var rel string
	if filepath.IsAbs(raw) {
		r, err := filepath.Rel(wsRoot, raw)
		if err != nil || r == "." || !filepath.IsLocal(r) {
			// The workspace may be named through a link to it.
			if r = belowAlias(wsRoot, raw); r == "" {
				return tui.FileReadResult{}, fmt.Errorf("%w: %q is outside the workspace", treefile.ErrRefused, raw)
			}
		}
		rel = r
	} else {
		cleaned := filepath.Clean(filepath.FromSlash(raw))
		if cleaned == "." || !filepath.IsLocal(cleaned) {
			return tui.FileReadResult{}, fmt.Errorf("%w: %q leaves the workspace", treefile.ErrRefused, raw)
		}
		rel = cleaned
	}

	dir := filepath.Dir(rel)
	leaf := filepath.Base(rel)
	var (
		parent *os.Root
		err    error
	)
	if dir == "." {
		parent, err = treefile.Open(wsRoot)
	} else {
		parent, err = treefile.OpenDir(wsRoot, dir, 0)
	}
	if err != nil {
		return tui.FileReadResult{}, err
	}
	defer func() { _ = parent.Close() }()

	data, totalSize, truncated, err := treefile.ReadPrefix(parent, leaf, treefile.ReadOptions{
		Limit:      maxBytes,
		SingleLink: true,
	})
	if err != nil {
		return tui.FileReadResult{}, err
	}

	displayPath := filepath.ToSlash(rel)
	binary := tui.IsBinarySample(data, truncated)
	if binary || !tui.IsUTF8(data, truncated) {
		if text, ok := tui.DecodeLatin1(data); ok {
			return tui.FileReadResult{
				Path:      displayPath,
				Content:   text,
				Size:      totalSize,
				Read:      int64(len(data)),
				Truncated: truncated,
				Encoding:  "Latin-1",
			}, nil
		}
	}
	if binary {
		res := tui.FileReadResult{
			Path:   displayPath,
			Size:   totalSize,
			Binary: true,
		}
		if _, ok := ui.SniffImageMediaType(data); ok && totalSize <= ui.MaxImageBytes {
			if truncated {
				if data, err = treefile.ReadFile(parent, leaf, treefile.ReadOptions{Limit: ui.MaxImageBytes, SingleLink: true}); err != nil {
					return tui.FileReadResult{}, err
				}
			}
			res.Image = data
		}
		return res, nil
	}
	return tui.FileReadResult{
		Path:      displayPath,
		Content:   string(data),
		Size:      totalSize,
		Read:      int64(len(data)),
		Truncated: truncated,
	}, nil
}

// belowAlias returns the workspace-relative path of abs when wsRoot itself
// (or one of its trusted parent directories) is a symlink whose canonical path
// is a lexical prefix of abs, or "" otherwise.
//
// Only the trusted wsRoot is canonicalized; zero filesystem I/O is ever
// performed on the untrusted abs input, preventing outbound SMB probes on
// Windows UNC paths or stat walks on attacker-controlled directories.
func belowAlias(wsRoot, abs string) string {
	if winpath.IsUNCOrDevicePath(abs) {
		return ""
	}
	cleanAbs := filepath.Clean(abs)
	if evalRoot, err := filepath.EvalSymlinks(wsRoot); err == nil {
		if r := lexicalRelBelow(evalRoot, cleanAbs); r != "" {
			return r
		}
	}
	// Also check single-hop symlink expansions along the trusted wsRoot itself
	// (e.g. when wsRoot is behind a symlinked parent on a host where /var is
	// itself a symlink to /private/var and abs uses the unexpanded /var prefix).
	cleanRoot := filepath.Clean(wsRoot)
	for anc := cleanRoot; ; anc = filepath.Dir(anc) {
		if target, err := os.Readlink(anc); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(anc), target)
			}
			expanded := filepath.Clean(target)
			if anc != cleanRoot {
				if suffix, relErr := filepath.Rel(anc, cleanRoot); relErr == nil && suffix != "." {
					expanded = filepath.Join(expanded, suffix)
				}
			}
			if r := lexicalRelBelow(expanded, cleanAbs); r != "" {
				return r
			}
		}
		if anc == filepath.Dir(anc) {
			break
		}
	}
	return ""
}

func lexicalRelBelow(root, cleanAbs string) string {
	r, err := filepath.Rel(filepath.Clean(root), cleanAbs)
	if err != nil || r == "." || !filepath.IsLocal(r) {
		return ""
	}
	return r
}

// ReadArtifact implements tui.FileReader for DevCouncil artifacts, reading
// through the existing artifact containment store.
func (h *harnessHost) ReadArtifact(name string, maxBytes int64) (tui.FileReadResult, error) {
	if maxBytes <= 0 {
		maxBytes = tui.DefaultFileViewMaxBytes
	}
	store, err := newArtifactStoreFor(h.workspaceRoot())
	if err != nil {
		return tui.FileReadResult{}, err
	}
	art, err := store.Get(name)
	if err != nil {
		return tui.FileReadResult{}, err
	}
	raw := []byte(art.Content)
	totalSize := int64(len(raw))
	truncated := false
	if totalSize > maxBytes {
		raw = raw[:maxBytes]
		truncated = true
	}
	meta := ""
	if art.Revision > 0 {
		meta = fmt.Sprintf("rev %d", art.Revision)
	}
	if summary := strings.TrimSpace(art.Metadata.Summary); summary != "" {
		if meta != "" {
			meta += " · "
		}
		meta += summary
	}
	if tui.IsBinarySample(raw, truncated) {
		return tui.FileReadResult{
			Path:         art.Name,
			Size:         totalSize,
			Binary:       true,
			IsArtifact:   true,
			ArtifactMeta: meta,
		}, nil
	}
	return tui.FileReadResult{
		Path:         art.Name,
		Content:      string(raw),
		Size:         totalSize,
		Read:         int64(len(raw)),
		Truncated:    truncated,
		IsArtifact:   true,
		ArtifactMeta: meta,
	}, nil
}

// Command runs a harness command, with its output going to the session's
// transcript instead of stdout.
func (h *harnessHost) Command(ctx context.Context, sessionID, name, args string) error {
	s, err := h.session(sessionID)
	if err != nil {
		return err
	}
	if err := s.beginTurn(); err != nil {
		return err
	}
	defer s.endTurn()
	sink := h.sinkFor(sessionID)
	sink.Emit(ui.Event{
		Kind: ui.KindToolStart, At: time.Now().UTC(),
		Tool: "/" + name, Detail: args,
	})

	var out bytes.Buffer
	fields, err := splitArgs(args)
	if err != nil {
		// Answered as a failure, like any command that failed: see below.
		sink.Emit(ui.Event{Kind: ui.KindToolResult, At: time.Now().UTC(), IsError: true})
		sink.Emit(ui.Event{Kind: ui.KindError, At: time.Now().UTC(), Text: err.Error()})
		return nil //nolint:nilerr // the argument error is reported to the transcript as an error event, which is where the user reads it
	}
	// changed is the flag a `/flags set` moved, or "". Returned rather than acted
	// on inside runCommand because what a moved flag invalidates is this host's
	// business — the gates and providers it has already built — and none of the
	// command implementations know those exist.
	changed, err := h.runCommand(ctx, s, sessionID, name, fields, &out)

	text := strings.TrimRight(out.String(), "\n")
	if err != nil {
		// Always answered, even with nothing printed: the start row is paired
		// with its result, and one never answered read "Running /issues" for
		// the rest of the session.
		sink.Emit(ui.Event{Kind: ui.KindToolResult, At: time.Now().UTC(), Text: text, IsError: true})
		sink.Emit(ui.Event{Kind: ui.KindError, At: time.Now().UTC(), Text: err.Error()})
		// Reported into the transcript and not returned: a command that failed
		// is not a reason to end the session, and the runner would render the
		// same string a second time.
		return nil
	}
	if text == "" {
		text = "(no output)"
	}
	result := ui.Event{Kind: ui.KindToolResult, At: time.Now().UTC(), Tool: "/" + name, Text: text}
	if changed != "" {
		notice, failures := h.applyFlagChangeFrom(sessionID, changed)
		result.Posture = notice.Posture
		result.Weakened = notice.Weakened
		result.Model = notice.Model
		sink.Emit(result)
		for _, f := range failures {
			sink.Emit(ui.Event{Kind: ui.KindError, At: time.Now().UTC(), Text: f})
		}
		return nil
	}
	sink.Emit(result)
	return nil
}

// commandEnv carries the per-invocation host, session, and output buffer for a
// TUI slash command handler.
type commandEnv struct {
	host      *harnessHost
	session   *tuiSession
	sessionID string
	name      string
	out       *bytes.Buffer
}

// slashCommandHandler executes one registered TUI slash command under a
// cancellable turn context and returns the flag key moved by the command, if
// any.
type slashCommandHandler func(ctx context.Context, env commandEnv, args []string) (string, error)

// hostSlashCommand binds one host slash command's advertised CommandSpec
// metadata (including ArgPolicy) to its context-first execution handler.
type hostSlashCommand struct {
	spec    tui.CommandSpec
	handler slashCommandHandler
}

// hostSlashCommands is the single ordered source of truth for host-handled TUI
// slash commands. UI-local commands (help, clear, quit, etc.) live solely in
// manvi/ui/tui's uiCommands table.
var hostSlashCommands = sync.OnceValue(func() []hostSlashCommand {
	return []hostSlashCommand{
		{
			spec: tui.CommandSpec{
				Name:      "doctor",
				Args:      clidocs.FormatCommandArgs("doctor"),
				ArgPolicy: tui.ArgsNone,
				Summary:   "check config, store, and gates",
				Detail:    "Inspect configuration, store reachability, and weakened gates.",
			},
			handler: func(ctx context.Context, env commandEnv, _ []string) (string, error) {
				return "", doctorForSurface(ctx, env.out, env.host.reg, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:      "compact",
				ArgPolicy: tui.ArgsNone,
				Summary:   "summarize conversation, free context",
				Detail:    "Have the model summarize the conversation and continue from the summary. The transcript on screen stays.",
				Mutating:  true,
			},
			handler: func(ctx context.Context, env commandEnv, _ []string) (string, error) {
				return "", env.host.compactCommand(ctx, env.session, env.sessionID, env.out)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "flags",
				Args:    clidocs.FormatCommandArgs("flags"),
				Summary: "inspect or change harness settings",
				Detail:  "List settings, their values, where each came from, and how to move one.",
			},
			handler: func(_ context.Context, env commandEnv, args []string) (string, error) {
				if err := env.host.refuseFlagMoveDuringATurn(env.sessionID, args); err != nil {
					return "", err
				}
				return flagsCommand(env.out, env.host.reg, args, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:      "providers",
				Args:      clidocs.FormatCommandArgs("providers"),
				ArgPolicy: tui.ArgsNone,
				Summary:   "list model providers and status",
				Detail:    "Show model backends and whether each one is usable.",
			},
			handler: func(ctx context.Context, env commandEnv, _ []string) (string, error) {
				return "", showProviders(ctx, env.out, env.host.reg)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:      "agents",
				Args:      clidocs.FormatCommandArgs("agents"),
				ArgPolicy: tui.ArgsNone,
				Summary:   "show sub-agent roles and tiers",
				Detail:    "Show sub-agent roles, the tier each runs on, and that tier's model.",
			},
			handler: func(_ context.Context, env commandEnv, _ []string) (string, error) {
				return "", showAgents(env.out, env.host.reg)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "budget",
				Args:    clidocs.FormatCommandArgs("budget"),
				Summary: "show hosted provider spend vs budget",
				Detail:  "Show hosted provider spend against MANVI_BUDGET_DAILY_USD and MANVI_BUDGET_RUN_USD.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", budgetCommand(ctx, env.out, args)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "local",
				Args:    clidocs.FormatCommandArgs("local"),
				Summary: "find local model servers",
				Detail:  "Discover local model servers and what models they serve.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", showLocalForSurface(ctx, env.out, env.host.reg, args, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:     "use",
				Aliases:  []string{"global"},
				Args:     clidocs.FormatCommandArgs("use"),
				Summary:  "switch cloud or local model server",
				Detail:   "Run on the cloud or on a local model server, for this and every new manvi.",
				Mutating: true,
			},
			handler: handleUseSlashCommand,
		},
		{
			spec: tui.CommandSpec{
				Name:      "tiers",
				Args:      clidocs.FormatCommandArgs("tiers"),
				ArgPolicy: tui.ArgsNone,
				Summary:   "show agent tier models and origins",
				Detail:    "Show which model each agent tier runs, and where each value came from.",
			},
			handler: func(_ context.Context, env commandEnv, _ []string) (string, error) {
				return "", showTiersForSurface(env.out, env.host.reg, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:      "version",
				ArgPolicy: tui.ArgsNone,
				Summary:   "show build version", // TUI /version rejects arguments; CLI flags run from a shell
				Detail:    "Show which build this is.",
			},
			handler: func(_ context.Context, env commandEnv, _ []string) (string, error) {
				writeVersion(env.out)
				return "", nil
			},
		},
		{
			spec: tui.CommandSpec{
				Name:     "pull",
				Args:     clidocs.FormatCommandArgs("pull"),
				Summary:  "fast-forward current git branch",
				Detail:   "Fast-forward the current branch; refuses a dirty tree.",
				Mutating: true,
			},
			handler: handleIdleQuickActionSlashCommand,
		},
		{
			spec: tui.CommandSpec{
				Name:     "push",
				Args:     clidocs.FormatCommandArgs("push"),
				Summary:  "push current branch to upstream",
				Detail:   "Push the current branch to its configured upstream.",
				Mutating: true,
			},
			handler: handleIdleQuickActionSlashCommand,
		},
		{
			spec: tui.CommandSpec{
				Name:    "issues",
				Args:    clidocs.FormatCommandArgs("issues"),
				Summary: "list open GitHub issues",
				Detail:  "Report open GitHub issues, newest activity first.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", runQuickActionForSurface(ctx, env.out, projectRoot(), env.name, args, osQuickCommandRunner{}, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "tools",
				Args:    clidocs.FormatCommandArgs("tools"),
				Summary: "list native DevCouncil tools",
				Detail:  "List the native DevCouncil tools an agent can call.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", toolsCommand(ctx, env.out, env.host.reg, args)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "lease",
				Aliases: []string{"leases"},
				Args:    "[list|acquire|release]", // bare /lease defaults to list
				Summary: "manage active leases",
				Detail:  "List, acquire, or release active leases in the store.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				if env.name == "leases" {
					return "", leaseForSurface(ctx, env.out, append([]string{"list"}, args...), surfaceSession)
				}
				if len(args) == 0 {
					return "", leaseForSurface(ctx, env.out, []string{"list"}, surfaceSession)
				}
				return "", leaseForSurface(ctx, env.out, args, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "check",
				Args:    clidocs.FormatCommandArgs("check"),
				Summary: "evaluate write or cmd vs policy",
				Detail:  "Evaluate a write or command against policy, and say why.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				// The session's own gate, so what this reports is what will
				// actually decide the session's next write.
				err := checkForSurface(ctx, env.out, env.session.gate, args, surfaceSession)
				if errors.Is(err, errCheckBlocked) || errors.Is(err, errCheckHardBlocked) {
					// A block is this command's answer, not its failure. On the CLI
					// it is a non-zero exit status because a script has nothing else
					// to read; here the decision is already in the transcript above,
					// and reporting it a second time as an error would tell the
					// operator the command did not run.
					return "", nil
				}
				return "", err
			},
		},
		{
			spec: tui.CommandSpec{
				Name:     "allow",
				Args:     clidocs.FormatCommandArgs("allow"),
				Summary:  "record a human policy override",
				Detail:   "Record a human override for a blocked path or command.",
				Mutating: true,
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", allowForSurface(ctx, env.out, env.session.gate, args, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:     "tool",
				Args:     clidocs.FormatCommandArgs("tool"),
				Summary:  "call a native tool directly",
				Mutating: true,
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				// The session's own pipeline: it carries this session's lease, and
				// its approval seam, so a blocked write raises a card here rather
				// than being refused by a registry nobody is watching.
				_, scrubber := env.host.creds()
				return "", callTool(ctx, env.out, env.out, scrubber, env.session.pipeline, args)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "map",
				Args:    "[status|build|rebuild]", // bare /map defaults to status
				Summary: "manage repository navigation index",
				Detail:  "Repository index for navigation and the neighbour rule.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", mapCommand(ctx, env.out, env.host.reg, args)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "probe",
				Args:    clidocs.FormatCommandArgs("probe"),
				Summary: "test a live provider request",
				Detail:  "Test a real live request against a provider.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", probeForSurface(ctx, env.out, env.host.reg, args, surfaceSession)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "reflect",
				Args:    clidocs.FormatCommandArgs("reflect"),
				Summary: "turn session into lesson artifact",
				Detail:  "Turn a finished session into a lesson artifact.",
			},
			handler: func(ctx context.Context, env commandEnv, args []string) (string, error) {
				return "", reflectCommand(ctx, env.out, env.out, env.host.reg, args)
			},
		},
		{
			spec: tui.CommandSpec{
				Name:      "gusset-check",
				Args:      clidocs.FormatCommandArgs("gusset-check"),
				ArgPolicy: tui.ArgsNone,
				Summary:   "verify linked Rust Gusset engine",
				Detail:    "Verify the linked Rust Gusset engine.",
			},
			handler: func(_ context.Context, env commandEnv, _ []string) (string, error) {
				return "", gussetCheck(env.out) //nolint:contextcheck // a bounded local probe that sets its own deadline; the session context has nothing to cancel in it
			},
		},
		{
			spec: tui.CommandSpec{
				Name:    "schedule",
				Args:    "<delay|at> [prompt] | list | cancel [id]",
				Summary: "schedule unattended session resume",
				Detail:  "Schedule a follow-up turn in the detached manvi serve daemon, list pending schedules, or cancel one.",
			},
			handler: handleScheduleSlashCommand,
		},
		{
			spec: tui.CommandSpec{
				Name:    "logo",
				Args:    clidocs.FormatCommandArgs("logo"),
				Summary: "show DevCouncil harness logo",
				Detail:  "Show the DevCouncil harness logo mark.",
			},
			handler: func(_ context.Context, env commandEnv, args []string) (string, error) {
				return "", showLogoBlocks(env.out, logoWidth(), args)
			},
		},
	}
})

// slashCommands is the unified context-first dispatch map derived from
// hostSlashCommands. Every registered command receives the turn ctx
// unconditionally so Ctrl+C and Runner.shutdownTurns can abort running commands
// and withdraw open approval cards without waiting for turnDrainTimeout.
var slashCommands = sync.OnceValue(func() map[string]slashCommandHandler {
	m := make(map[string]slashCommandHandler, len(hostSlashCommands()))
	for _, cmd := range hostSlashCommands() {
		m[cmd.spec.Name] = cmd.handler
		for _, alias := range cmd.spec.Aliases {
			m[alias] = cmd.handler
		}
	}
	return m
})

var hostSlashCommandsByName = sync.OnceValue(func() map[string]hostSlashCommand {
	m := make(map[string]hostSlashCommand, len(hostSlashCommands()))
	for _, cmd := range hostSlashCommands() {
		m[cmd.spec.Name] = cmd
		for _, alias := range cmd.spec.Aliases {
			m[alias] = cmd
		}
	}
	return m
})

func handleUseSlashCommand(_ context.Context, env commandEnv, args []string) (string, error) {
	return env.host.useCommand(env.sessionID, env.out, args)
}

func handleIdleQuickActionSlashCommand(ctx context.Context, env commandEnv, args []string) (string, error) {
	if busy := env.host.busyElsewhere(env.sessionID); len(busy) > 0 {
		return "", fmt.Errorf("/%s needs every session idle; active sessions: %s", env.name, strings.Join(busy, ", "))
	}
	return "", runQuickActionForSurface(ctx, env.out, projectRoot(), env.name, args, osQuickCommandRunner{}, surfaceSession)
}

func (h *harnessHost) formatSlashCommandUsage(name string) string {
	if entry, ok := hostSlashCommandsByName()[name]; ok {
		spec := entry.spec
		line := "  /" + spec.Name
		if spec.Args != "" {
			line += " " + spec.Args
		}
		if spec.Summary != "" {
			line += "  " + spec.Summary
		}
		return "usage:\n" + line + "\n"
	}
	for _, spec := range h.Commands() {
		if spec.Name == name {
			line := "  /" + spec.Name
			if spec.Args != "" {
				line += " " + spec.Args
			}
			if spec.Summary != "" {
				line += "  " + spec.Summary
			}
			return "usage:\n" + line + "\n"
		}
	}
	return "usage:\n  /" + name + "\n"
}

// runCommand runs one harness command, writing what it prints to out. It
// returns the flag a `/flags set` moved, or "".
func (h *harnessHost) runCommand(ctx context.Context, s *tuiSession, sessionID, name string,
	fields []string, out *bytes.Buffer) (string, error) {
	entry, ok := hostSlashCommandsByName()[name]
	if !ok {
		return "", fmt.Errorf("unknown command %q", name)
	}
	if name != "use" && name != "global" && name != "flags" && helpRequested(fields) {
		// The same rule as the CLI's, which these commands do not pass
		// through: '/check PATH --help' judged the write, and '/leases --help'
		// listed leases instead of printing usage. use and flags answer help
		// with their own fuller text.
		out.WriteString(h.formatSlashCommandUsage(name))
		return "", nil
	}
	if entry.spec.ArgPolicy == tui.ArgsNone {
		if _, cli := clidocs.LookupCommand(name); !cli && len(fields) > 0 {
			return "", fmt.Errorf("/%s takes no arguments", name)
		}
		if err := requireNoArgsForSurface(name, fields, surfaceSession); err != nil {
			return "", err
		}
	}
	return entry.handler(ctx, commandEnv{
		host:      h,
		session:   s,
		sessionID: sessionID,
		name:      name,
		out:       out,
	}, fields)
}

// refuseFlagMoveDuringATurn holds the rule the flags package states and could
// not enforce: a safety flag may only be moved outside a running turn.
//
// The registry is one object shared by every session, so a setting moved while
// another session is mid-turn changes the rules that turn is being judged by,
// halfway through — and the turn's own report, written at the end, describes
// the settings it finds then rather than the ones it ran under. One session is
// safe by construction, because the runner allows one turn per session and this
// command is that session's turn. More than one is not.
//
// It refuses every set, not only the safety ones. A relaxed grants.* ceiling or
// a switched provider mid-turn is the same kind of surprise, and a rule with
// exceptions is a rule an operator has to remember.
func (h *harnessHost) refuseFlagMoveDuringATurn(sessionID string, fields []string) error {
	if len(fields) == 0 || fields[0] != "set" {
		return nil
	}
	return h.refuseWhileBusy(sessionID, "a setting")
}

// refuseWhileBusy is the refusal behind every command that moves what the
// shared registry says: what names the thing being moved.
func (h *harnessHost) refuseWhileBusy(sessionID, what string) error {
	busy := h.busyElsewhere(sessionID)
	if len(busy) == 0 {
		return nil
	}
	return fmt.Errorf("%s cannot be moved while a turn is running elsewhere: %s. "+
		"Let it finish, or cancel it with ctrl+c in that session — a turn judged by rules "+
		"that changed halfway through cannot report which ones it ran under",
		what, strings.Join(busy, ", "))
}

// useCommand is /use: runUse, which validates and writes the user config
// exactly as 'manvi use' does, and then the part a process that exits does not
// need — carrying what was written into the registry this host keeps.
//
// runUse rebuilds a registry to print what the next run will see; this host's
// is one object shared by every session and built before the write, so without
// the step below the file would change and the running face would not. It
// returns the key that reloads the provider, or "" when nothing moved here.
func (h *harnessHost) useCommand(sessionID string, out *bytes.Buffer, fields []string) (string, error) {
	if useWrites(fields) {
		if err := h.refuseWhileBusy(sessionID, "the provider choice"); err != nil {
			return "", err
		}
	}
	rebuild := h.rebuildRegistry
	if rebuild == nil {
		rebuild = func() (*flags.Registry, error) { return newRegistry(configPath()) }
	}
	written, err := applyUse(out, h.reg, fields, rebuild, surfaceSession)
	if errors.Is(err, errSavedButUnloadable) {
		return "", fmt.Errorf("%w; this face did not switch and runs on what it had", err)
	}
	if err != nil || len(written) == 0 {
		return "", err
	}
	// Every key is checked before any is moved, so the face adopts the whole
	// choice or none of it: a provider from the new choice with a model from
	// the old one is a combination nobody asked for. Set refuses an unknown
	// key, an invalid value, or one its mutability forbids; the values were
	// just loaded by the rebuild, so mutability is what is left to check.
	var adopt []configPair
	for _, p := range written {
		current, err := h.reg.Lookup(p.key)
		if err != nil {
			return "", fmt.Errorf("saved, but this face did not switch: it could not read %s: %w", p.key, err)
		}
		if current.Origin == flags.OriginEnv {
			// A human-authority Set outranks the environment, which no other
			// process lets the saved choice do. Applying it here would make the
			// face run on something every new manvi will not.
			_, _ = fmt.Fprintf(out, "%s is set in this environment, so this face keeps %s for %s; new manvi processes read the saved %s only where it is unset\n",
				flags.EnvKey(p.key), current.Raw, p.key, p.value)
			continue
		}
		if d, ok := h.reg.Def(p.key); !ok || (d.Mutable != flags.HumanOnly && d.Mutable != flags.AgentSettable) {
			return "", fmt.Errorf("saved, but this face did not switch: %s is read once when manvi starts, so the saved choice takes effect in the next manvi", p.key)
		}
		adopt = append(adopt, p)
	}
	moved := false
	for _, p := range adopt {
		if err := h.reg.Set(flags.Human, p.key, p.value); err != nil {
			return h.reloadedKey(moved), fmt.Errorf("saved, but this face could not adopt %s: %w", p.key, err)
		}
		moved = true
	}
	if !moved {
		return "", nil
	}
	return flags.LLMDefaultProvider, nil
}

// reloadedKey is the key applyFlagChange is given when /use moved something
// before it stopped on an error, so the sessions do not keep a provider built
// from values the registry no longer holds.
func (h *harnessHost) reloadedKey(moved bool) string {
	if moved {
		h.applyFlagChange(flags.LLMDefaultProvider)
	}
	return ""
}

// useWrites reports whether /use's arguments ask for a change. A bare /use, its
// --json status and a help request only read, and stay allowed mid-turn.
func useWrites(fields []string) bool {
	for _, f := range fields {
		switch f {
		case "--json", "-json", "-h", "--help", "help":
		default:
			return true
		}
	}
	return false
}

// sinkFor is a session's event sink.
//
// Nil runner means nothing is listening — a host built for a test, or one whose
// terminal never started. Returning a sink that discards is the only safe
// answer: Runner.Sink closes over a channel the constructor makes, so calling
// it on a nil runner hands back a sink whose first Emit blocks for ever on a
// nil channel, and a harness that hangs on its first event is worse than one
// that reports into nothing.
func (h *harnessHost) sinkFor(sessionID string) ui.Sink {
	if h.sinks != nil {
		return h.sinks(sessionID)
	}
	if h.runner == nil {
		return ui.SinkFunc(func(ui.Event) {})
	}
	return h.runner.Sink(sessionID)
}

// busyElsewhere lists the sessions other than this one with a turn in flight.
func (h *harnessHost) busyElsewhere(exclude string) []string {
	if h.busyTurns != nil {
		return h.busyTurns(exclude)
	}
	if h.runner == nil {
		return nil
	}
	return h.runner.Busy(exclude)
}

// reloadPlan says which of the harness's own snapshots a moved flag invalidates.
//
// Most of the catalogue is read at the point of use, so a change lands on the
// next decision with nothing to do here. These two are the exceptions, and each
// is a place the harness copied a value out of the registry into something
// long-lived. TestReloadPlanMatchesTheFlagCatalogue holds this in step with
// flags.ReachOf, so a namespace classified as needing a reload cannot be one
// nothing reloads.
type reloadPlan struct {
	// grantPolicy: gate.grantPolicyFrom copies six grants.* flags into the
	// ledger's policy when the gate is built.
	grantPolicy bool
	// provider: attachProvider resolves the provider, model and effort once and
	// caches them on the session.
	provider bool
}

func (p reloadPlan) any() bool { return p.grantPolicy || p.provider }

func reloadPlanFor(key string) reloadPlan {
	return reloadPlan{
		grantPolicy: strings.HasPrefix(key, "grants."),
		provider:    strings.HasPrefix(key, "llm."),
	}
}

// applyFlagChange reloads what the change invalidated and tells every session
// what the settings are now.
//
// Every session, not the one that typed it: the registry is one object, so a
// safety flag moved in session two is a fact about session one's next turn as
// well. A weakened-settings notice that appeared only where it was typed would
// leave the other transcripts describing a strictness that had stopped being
// true.
//
// Safe to mutate session state from here because refuseFlagMoveDuringATurn has
// already established that no other session has a turn in flight, and this
// session's turn is this command.
func (h *harnessHost) applyFlagChange(key string) {
	h.applyFlagChangeFrom("", key)
}

// applyFlagChangeFrom reloads what the change invalidated across every session,
// broadcasts the settings notice and any reload failures to every session other
// than originSessionID, and returns the notice metadata and failures for the
// originating session to fold into its single tool result.
func (h *harnessHost) applyFlagChangeFrom(originSessionID, key string) (ui.Event, []string) {
	plan := reloadPlanFor(key)

	h.mu.Lock()
	ids := make([]string, 0, len(h.sessions))
	for id := range h.sessions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sessions := make([]*tuiSession, 0, len(ids))
	for _, id := range ids {
		sessions = append(sessions, h.sessions[id])
	}
	h.mu.Unlock()

	var failures []string
	for _, s := range sessions {
		if plan.grantPolicy && s.gate != nil {
			if err := s.gate.ReloadPolicy(); err != nil {
				// Reported, never swallowed. A ledger left on the old policy
				// while the flag table reports the new one is the exact
				// divergence ReloadPolicy exists to close.
				failures = append(failures, fmt.Sprintf("%s: grant policy not reloaded: %v", s.id, err))
			}
		}
		if plan.provider {
			// Dropped rather than re-resolved here: resolving talks to a
			// provider, and doing that inside a settings command would make
			// `/flags set` hang on an unreachable server. The next turn
			// re-attaches, which is the path that already reports its failures
			// where an operator will see them.
			s.detach()
		}
	}

	notice := h.settingsNotice(key, plan)
	for _, id := range ids {
		if originSessionID != "" && id == originSessionID {
			continue
		}
		sink := h.sinkFor(id)
		sink.Emit(notice)
		for _, f := range failures {
			sink.Emit(ui.Event{Kind: ui.KindError, At: time.Now().UTC(), Text: f})
		}
	}
	return notice, failures
}

// weakenedNames renders the safety settings sitting off their defaults, each
// as KEY=VALUE (ORIGIN). The key leads so a reader of the list — the session
// banner among them, which drops the posture's own entry while it states the
// posture in words — can tell which setting an entry is about.
func weakenedNames(reg *flags.Registry) []string {
	weak := reg.Weakened()
	if len(weak) == 0 {
		return nil
	}
	names := make([]string, 0, len(weak))
	for _, v := range weak {
		names = append(names, fmt.Sprintf("%s=%s (%s)", v.Key, v.Raw, v.Origin))
	}
	return names
}

// settingsNotice is what every session is told after a setting moves.
//
// It carries the posture and the full weakened list, not just the key that
// changed, because both are facts about the whole harness rather than about one
// transcript. The status bar folds them in: the posture chip answers "right
// now", and the weakened list accumulates, so a session that ran a turn under a
// relaxed setting goes on saying so after the setting is put back.
func (h *harnessHost) settingsNotice(key string, plan reloadPlan) ui.Event {
	posture, _, _ := h.reg.String(flags.HarnessPosture)
	names := weakenedNames(h.reg)
	value, _ := h.reg.Lookup(key)
	text := fmt.Sprintf("%s is now %s", key, value.Raw)
	if plan.any() {
		text += "; this session's " + strings.Join(reloadedWhat(plan), " and ") + " reloaded"
	}
	ev := ui.Event{
		Kind: ui.KindNotice, At: time.Now().UTC(),
		Text: text, Posture: posture, Weakened: names,
	}
	if plan.provider {
		// What the next turn will run, read from the registry alone: resolving
		// it would ask the provider, which is what applyFlagChange avoids. An
		// empty local model is left for that turn to name.
		switch st := useStatusFor(h.reg); {
		case st.Model != "":
			ev.Model = st.Model
		case st.Provider != "":
			// No model named yet (a local server that serves one picks it on
			// the next turn): the provider, rather than the model of the
			// provider just switched away from.
			ev.Model = st.Provider
		}
	}
	return ev
}

func reloadedWhat(p reloadPlan) []string {
	var what []string
	if p.grantPolicy {
		what = append(what, "grant policy")
	}
	if p.provider {
		what = append(what, "model provider")
	}
	return what
}

// splitArgs splits a slash command's arguments the way a shell would.
//
// strings.Fields is the obvious choice and it cannot express the arguments this
// surface actually takes: `--json {"content":"package calc"}` has a space inside
// a value, and splitting on whitespace hands the JSON decoder half an object.
// The CLI never hit this because the shell did the quoting before the process
// started; inside the TUI there is no shell, so the quoting has to happen here.
//
// Single quotes are literal, double quotes allow backslash escapes, and an
// unterminated quote is an error rather than a silently truncated argument.
func splitArgs(s string) ([]string, error) {
	var (
		args    []string
		cur     strings.Builder
		started bool
		quote   rune
	)
	flush := func() {
		if started {
			args = append(args, cur.String())
			cur.Reset()
			started = false
		}
	}

	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case quote == '\'' && r == '\'':
			quote = 0
		case quote == '"' && r == '"':
			quote = 0
		case quote == '"' && r == '\\' && i+1 < len(runes):
			i++
			cur.WriteRune(runes[i])
			started = true
		case quote != 0:
			cur.WriteRune(r)
			started = true
		case r == '\'' || r == '"':
			quote = r
			// An opened quote starts an argument even if it turns out empty,
			// so `--reason ""` is one empty argument rather than none.
			started = true
		case r == ' ' || r == '\t':
			flush()
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	flush()
	return args, nil
}

// Submit runs one turn with text and optional multimodal image attachments.
func (h *harnessHost) Submit(ctx context.Context, sessionID, text string, images ...llm.ImageBlock) error {
	if len(images) > 0 {
		if err := ui.ValidateImages(images); err != nil {
			return err
		}
	}
	s, err := h.session(sessionID)
	if err != nil {
		return err
	}
	if err := s.beginTurn(); err != nil {
		return err
	}
	defer s.endTurn()
	sink := h.sinkFor(sessionID)
	unlock, err := h.lockSessionTurn(ctx, s, sink)
	if err != nil {
		return &tui.InputRefusedError{Text: text, Images: images, Err: err}
	}
	defer unlock()
	// A panic in the turn is recovered by the runner and reported as an error,
	// which leaves the terminal intact; it must not also lose the log. The log
	// is enqueued and flushed synchronously here on the way past and the panic
	// carried on to that recover.
	defer func() {
		if rec := recover(); rec != nil {
			_ = h.persist(s)
			h.Flush()
			panic(rec)
		}
	}()

	// Before anything is built on the log: a wake-up may have advanced it.
	if err := h.reloadIfAdvanced(ctx, s, sink); err != nil {
		return &tui.InputRefusedError{Text: text, Images: images, Err: err}
	}

	loop, at, err := h.sessionLoop(ctx, s, sessionID)
	if err != nil {
		return err
	}

	// Taken before the turn runs, so what it spends on children can be told
	// apart from what earlier turns of this session already spent.
	before := s.subMeter.ByModel()
	s.liveUsage.start(s.subMeter.Total())

	runCtx := withRetryStatus(ctx, sink)

	content := make([]llm.ContentBlock, 0, 1+len(images))
	if text != "" || len(images) == 0 {
		content = append(content, llm.TextBlock{Text: text})
	}
	for _, img := range images {
		content = append(content, img)
	}
	outcome, err := loop.Run(runCtx, llm.Message{
		Role:    llm.RoleUser,
		Content: content,
	})
	// Persisted whether or not the turn succeeded, and before the error is
	// returned. A turn that failed part-way still produced a log, and that log
	// is the only account of what it did — losing it is losing the evidence for
	// the failure the operator is about to investigate.
	//
	// This face persisted nothing at all until now, while root.go's own comment
	// said "headless and TUI sessions persist". Only the headless path ever
	// called Save: closing the window discarded the whole conversation, and the
	// resume that the CLI advertises had no counterpart here.
	h.persistOrSay(s, sink)
	h.flushSession(s)
	own := turnUsage(at.provider, at.model, outcome)
	delegated := s.subMeter.Since(before)
	if err != nil {
		if own.Any() || len(delegated) > 0 {
			sink.Emit(usageEvent(own, delegated))
		}
		return err
	}
	h.reportTurn(sink, own, delegated, outcome)
	return nil
}

// sessionLoop builds the loop for one request of this session, attaching a
// provider first if the session has none, and returns it with the provider
// snapshot it was built from. A turn and /compact both come through here, so the
// summary is asked for under the same model, prompt and tools the next turn uses.
func (h *harnessHost) sessionLoop(ctx context.Context, s *tuiSession, sessionID string) (*agent.Loop, attached, error) {
	if s.attachment().provider == nil {
		if err := h.attachProvider(ctx, s); err != nil {
			// Returned rather than swallowed. A harness that accepts a prompt
			// and quietly does nothing because it has no credential is worse
			// than one that refuses: the operator waits for a reply that was
			// never going to come.
			return nil, attached{}, err
		}
	}
	// One snapshot for the whole turn. Reading the fields individually would
	// let a settings change land between two of them and start a turn with a
	// provider from before it and a model from after.
	at := s.attachment()
	if at.provider == nil {
		return nil, attached{}, errors.New("no model provider is attached to this session")
	}

	systemPrompt, postTurn, turnTools, coreOnly, err := h.prepareTurn(ctx, s, sessionID, at)
	if err != nil {
		return nil, attached{}, err
	}

	loop, err := newTurnLoop(ctx, turnFace{
		maxTokens: tuiMaxTokens(at.provider.Name()),
		maxSteps:  maxSteps(h.reg),
		readOnly:  h.isPlanMode(),

		autoCompact: autoCompact(h.reg),
		check: &sensor{
			native:  s.native,
			log:     s.log,
			flags:   h.reg,
			policy:  postTurnPolicyFromSpec(postTurn, h.reg),
			command: operatorVerifyCommand(),
		},
	}, turnDeps{
		provider: at.provider, models: at.registry, model: at.model,
		effort: at.effort, effortCeiling: at.effortCeiling,
		systemPrompt:    systemPrompt,
		coreToolsOnly:   coreOnly,
		assertInvariant: assertInvariant(h.reg),
		sessionID:       sessionID,
		log:             s.log, tools: turnTools,
	})
	if err != nil {
		return nil, attached{}, err
	}
	return loop, at, nil
}

// withRetryStatus reports each transport retry made under the returned context
// as a status on sink.
func withRetryStatus(ctx context.Context, sink ui.Sink) context.Context {
	return transport.WithRetryObserver(ctx, func(_ context.Context, info transport.RetryInfo) {
		sink.Emit(ui.Event{
			Kind:        ui.KindStatus,
			At:          time.Now().UTC(),
			Phase:       "retrying",
			Attempt:     info.Attempt,
			MaxAttempts: info.MaxAttempts,
			HTTPStatus:  info.Status,
			WaitMillis:  info.Delay.Milliseconds(),
			Text:        fmt.Sprintf("retrying (attempt %d/%d)", info.Attempt, info.MaxAttempts),
		})
	})
}

// compactCommand is /compact: the session's own model summarizes the
// conversation, and the summary takes its place in the context window.
func (h *harnessHost) compactCommand(ctx context.Context, s *tuiSession, sessionID string, out io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sink := h.sinkFor(sessionID)
	unlock, err := h.lockSessionTurn(ctx, s, sink)
	if err != nil {
		return err
	}
	defer unlock()
	// Answered before a provider is attached, so an empty session needs no
	// credential to be told there is nothing to do.
	if err := h.reloadIfAdvanced(ctx, s, sink); err != nil {
		return err
	}
	if s.log == nil {
		return agent.ErrNothingToSummarize
	}
	history, err := s.log.DeriveMessagesView()
	if err != nil {
		return err
	}
	if len(history) == 0 {
		return agent.ErrNothingToSummarize
	}
	loop, at, err := h.sessionLoop(ctx, s, sessionID)
	if err != nil {
		return err
	}
	report, outcome, err := loop.Summarize(withRetryStatus(ctx, sink))
	// Reported and saved whether or not a summary came back: a reply that was
	// refused was still paid for, and its cost is in the log.
	if own := turnUsage(at.provider, at.model, outcome); own.Any() {
		sink.Emit(usageEvent(own, nil))
	}
	h.persistOrSay(s, sink)
	h.flushSession(s)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "compacted %d message(s): about %d tokens of conversation are now %d; a request is about %d with the prompt and tools\n\n%s\n",
		report.Messages, report.Before, report.After, report.Request, report.Text)
	return nil
}

// persistOrSay persists the session and reports a failure to sink, never
// silently. A session that is not being written to disk looks exactly like one
// that is, right up to the moment someone needs it back.
func (h *harnessHost) persistOrSay(s *tuiSession, sink ui.Sink) {
	if err := h.persist(s); err != nil {
		sink.Emit(ui.Event{
			Kind: ui.KindNotice, At: time.Now().UTC(),
			Text: "this session is not being saved: " + err.Error(),
		})
	}
}

func (h *harnessHost) isPlanMode() bool {
	return isPlanPermissionMode(h.initialOpts.permissionMode)
}

// prepareTurn assembles what one submission's turn runs with — the system
// prompt, recorded with any fault in its assembly, the projected turn-scoped
// tool registry, and the sub-agent runner re-attached to the session's current
// provider, model and effort — and returns the prompt, any spec-configured
// post-turn policy, the turn registry and whether the turn is narrowed to the
// core tools.
func (h *harnessHost) prepareTurn(ctx context.Context, s *tuiSession, sessionID string, at attached) (string, *harness.PostTurnPolicy, *tools.Registry, bool, error) {
	coreOnly := coreToolsOnly(h.reg, at.provider.Name())
	subRunner, caps := harnessFor(s.pipeline)
	surface := buildTurnSurface(s.pipeline, coreOnly, dynamicToolsEnabled(h.reg, at.provider.Name()), s.dynamicTools)
	turnTools := surface.tools
	dynamic := surface.dynamic
	if h.isPlanMode() {
		turnTools = readOnlyTools(turnTools)
	}
	if dynamic {
		prepareSessionTools(h.reg, s.log, turnTools, at.provider.Name())
	}
	promptOpts := PromptOptions{
		Provider:                at.provider.Name(),
		TaskToolsOffered:        taskToolsOffered(turnTools, coreOnly),
		BatchOffered:            batchToolOffered(turnTools, coreOnly),
		ArtifactToolsOffered:    artifactToolsOffered(turnTools, coreOnly),
		SubagentToolsOffered:    subagentToolsOffered(turnTools, coreOnly),
		DynamicTools:            dynamic,
		ActiveGroups:            turnTools.ActiveGroups(),
		AvailableExtendedGroups: turnTools.ExtendedGroups(),
		CodeMapAvailable:        codeMapAvailable(caps, turnTools, dynamic, coreOnly),
		DocLookupAvailable:      caps.DocLookup,
		Areas:                   caps.Areas,
		Workspace:               currentWorkspacePaths(s.native.Root()),
		NavTools:                turnTools.ActiveGroupSchemas(tools.GroupNav, coreOnly),
	}
	spec := resolveTurnInputs(ctx, h.reg, turnInputs{
		skills: s.native, repoRead: s.native.RepoReader, root: s.native.Root(), roles: s.native.Roles(), pipeline: turnTools,
	}, &s.turn, &promptOpts)
	systemPrompt, promptReport, promptFaults := assemblePromptReported(h.reg, promptOpts)
	// Surfaced in the transcript rather than on stderr. Under the alternate
	// screen stderr goes nowhere a person can read, which is how a prompt
	// missing four of its sections came to look identical to a whole one.
	promptSink := h.sinkFor(sessionID)
	if notice := coreOnlyOverridesDynamicNotice(h.reg, at.provider.Name()); notice != "" {
		promptSink.Emit(ui.Event{
			Kind: ui.KindNotice, At: time.Now().UTC(),
			Text: notice,
		})
	}
	for _, fault := range promptFaults {
		promptSink.Emit(ui.Event{
			Kind: ui.KindNotice, At: time.Now().UTC(),
			Text: "system prompt: " + fault,
		})
	}
	if err := recordPromptAssembly(s.log, promptReport, systemPrompt,
		promptTokenBudget(h.reg, at.provider.Name()), spec); err != nil {
		return "", nil, nil, false, err
	}
	if surface.dynamic {
		s.dynamicTools = turnTools
	} else {
		s.dynamicTools = nil
	}

	// Re-attached on every submission rather than once at session start: the
	// provider, model and effort are all switchable mid-session from this face,
	// and a child running under the model the user chose two turns ago would be
	// a surprise nothing reported.
	if runner := subRunner; runner != nil {
		runner.attach(subAgentConfig{
			provider:        at.provider,
			models:          at.registry,
			model:           at.model,
			effort:          at.effort,
			effortCeiling:   at.effortCeiling,
			tiers:           at.tiers,
			roster:          at.roster,
			fallbacks:       at.fallbacks,
			registry:        turnTools,
			native:          s.native,
			meter:           s.subMeter,
			coreToolsOnly:   coreOnly,
			assertInvariant: assertInvariant(h.reg),
			autoCompact:     autoCompact(h.reg),
			systemPrompt:    systemPrompt,
			sessionID:       sessionID,
			// The same sink this session's own events go to, so a child's gate
			// refusals appear in the transcript that is meant to account for
			// the turn rather than vanishing with the child.
			sink: h.sinkFor(sessionID),
		})
	}
	return systemPrompt, spec.PostTurn, turnTools, coreOnly, nil
}

// reportTurn puts a finished turn's spend and outcome in front of the
// operator: one usage line covering the turn and the children it delegated to,
// then one line per outcome notice. delegated is what this turn's children
// spent, by model.
func (h *harnessHost) reportTurn(sink ui.Sink, own devcouncil.SubAgentUsage, delegated []devcouncil.SubAgentUsage, outcome agent.Outcome) {
	// This turn's delegated spend, not the session's: the meter accumulates
	// across every turn of the session, so the caller passes the difference
	// against the snapshot taken before the turn ran. Reporting the running
	// total per turn would count the first turn's children again in every turn
	// after it.
	sink.Emit(usageEvent(own, delegated))
	// The same owner the headless face uses. The TUI used to hand-roll its own
	// subset and silently omitted repeats, stalls, malformed calls and every
	// decoding compensation.
	for _, n := range outcomeNotices(outcome, maxSteps(h.reg)) {
		sink.Emit(outcomeEvent(n, time.Now().UTC()))
	}
}

// outcomeEvent is one outcome notice as the transcript draws it.
func outcomeEvent(n outcomeNotice, at time.Time) ui.Event {
	kind := ui.KindReport
	if len(n.Degraded) > 0 {
		kind = ui.KindNotice
	}
	return ui.Event{
		Kind: kind, At: at,
		Text: n.Text, Degraded: n.Degraded,
		QualificationKind: n.QualificationKind,
	}
}

// tuiMaxTokens is the output bound the TUI names for a turn: 0 for the local
// provider so local.Adapter applies its discovered and clamped output cap, and
// 8192 for hosted providers.
//
// Unlike `manvi run`, which leaves the bound to every adapter, this face names
// 8192 for hosted providers. For local servers the adapter discovers the
// context window and clamps llm.local.max_output_tokens against it, so leaving
// maxTokens at 0 matches `manvi run` and avoids sending an unclamped flag value
// above a smaller server's window.
func tuiMaxTokens(provider string) int {
	if provider == "local" {
		return 0
	}
	return 8192
}

// creds returns this host's credential resolver and the scrubber armed from it.
//
// WatchAll runs on every call, not only the first. buildProvider registers the
// requirement for the provider it is building, so a credential that was not a
// requirement when the UI started — a provider switched to mid-session — is not
// in the watched set until after it has been resolved once.
func (h *harnessHost) creds() (*credentials.Resolver, *credentials.Scrubber) {
	h.credOnce.Do(func() {
		if h.resolver == nil {
			h.resolver = credentials.NewResolver()
		}
		if h.scrubber == nil {
			h.scrubber = newArmedScrubber(h.resolver)
		}
	})
	armScrubber(h.scrubber, h.resolver)
	return h.resolver, h.scrubber
}

// attachProvider resolves the provider, credential, and model for a session.
func (h *harnessHost) attachProvider(ctx context.Context, s *tuiSession) error {
	name, _, err := h.reg.String(flags.LLMDefaultProvider)
	if err != nil {
		return err
	}
	resolver, _ := h.creds()
	provider, err := buildProvider(ctx, name, h.reg, resolver, io.Discard, "")
	if err != nil {
		return err
	}
	// Checked at attach, as the effort is: a tier this provider cannot serve is
	// a configuration mistake, and found here it names the tier rather than
	// arriving as a refused request in the middle of a delegated turn.
	tiers, err := checkTiers(h.reg, name)
	if err != nil {
		return err
	}
	// Re-armed after the build, which is when the provider's own credential
	// requirement became known to the resolver. Before this call the scrubber
	// could not have been watching the key this session is about to use.
	h.creds()

	team, err := buildTeamRegistry(ctx, h.reg, resolver, io.Discard, provider, tiers)
	if err != nil {
		return err
	}
	// Re-armed again: the team's other providers resolved their credentials
	// just now, and the scrubber must watch those keys before any turn runs.
	h.creds()
	registry, err := registerSessionLLM(s.pipeline, team)
	if err != nil {
		return err
	}

	model, _, err := resolveModelFor(ctx, name, provider, h.reg)
	if err != nil {
		return err
	}
	effort, err := h.resolveEffort(registry, name, model)
	if err != nil {
		return err
	}
	ceiling, err := h.resolveEffortCeiling(provider, model, effort)
	if err != nil {
		return err
	}
	s.attachMu.Lock()
	s.provider, s.registry, s.model, s.effort = provider, registry, model, effort
	s.effortCeiling = ceiling
	s.tiers = tiers.Profile()
	s.roster = tiers.Roster
	s.fallbacks = tiers.Fallbacks()
	s.attachMu.Unlock()
	return nil
}

// resolveEffortCeiling reads how far a stuck turn may raise the effort above
// what resolveEffort settled, and checks that ladder against the model that
// will receive it.
//
// It is checked at attach for the same reason the tier itself is: a ceiling the
// model cannot reach is a configuration mistake, and one discovered mid-turn
// would surface as a refused request rather than as the setting that is wrong.
// The plan is built by the function the agent loop uses, so there is one
// answer rather than two that can drift.
func (h *harnessHost) resolveEffortCeiling(provider llm.Provider, model, effort string) (string, error) {
	ceiling, _, err := h.reg.String(flags.LLMEffortCeiling)
	if err != nil {
		return "", err
	}
	if ceiling == "" {
		return "", nil
	}
	capability, ok := provider.Capability(model)
	if !ok {
		return "", fmt.Errorf("%s=%s: %s cannot describe model %q, so the ceiling cannot be checked "+
			"against the tiers it accepts", flags.EnvKey(flags.LLMEffortCeiling), ceiling,
			provider.Name(), model)
	}
	if _, err := agent.PlanEffort(capability, effort, ceiling); err != nil {
		return "", fmt.Errorf("%s=%s: %w", flags.EnvKey(flags.LLMEffortCeiling), ceiling, err)
	}
	return ceiling, nil
}

// resolveEffort reads the reasoning tier this session will send, and checks it
// against the model that will receive it.
//
// The check happens here as well as at request assembly because the two
// failures read differently to an operator. A level the model does not accept
// is a configuration mistake, and found at attach it names the setting that is
// wrong; found at assembly it arrives as a refused request after a prompt has
// already been typed, which reads as the harness losing the turn.
//
// Empty stays empty. An unset effort means the field is omitted entirely and
// the provider's own default applies — the harness does not pick a tier on the
// operator's behalf, for the same reason it does not pick a model.
func (h *harnessHost) resolveEffort(registry *llm.Registry, provider, model string) (string, error) {
	effort, key, _, err := mainEffort(h.reg, provider)
	if err != nil {
		return "", err
	}
	if effort == "" {
		return "", nil
	}
	// Resolve is the same capability gate the agent loop uses before every
	// request, so attach cannot accept a value the turn would then refuse.
	if _, _, err := registry.Resolve(provider, llm.Request{Model: model, Effort: effort}); err != nil {
		return "", fmt.Errorf("%s=%s: %w", flags.EnvKey(key), effort, err)
	}
	return effort, nil
}
