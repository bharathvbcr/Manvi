package computer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type Desktop interface {
	Observe(context.Context, Session) (Observation, error)
	Resolve(context.Context, Session, string, Selector) (Node, error)
	Act(context.Context, Session, Action) (Receipt, error)
	Approve(context.Context, Session, Action) (string, error)
	Control(context.Context, Session, string) (Session, error)
	Resume(context.Context, Session, string) (Session, error)
	HumanAct(context.Context, Session, Action) (Receipt, error)
}

// Focuser is required for native approval revalidation and explicit focus.
// It invalidates older observations without changing the session epoch.
type Focuser interface {
	Focus(context.Context, Session) (Session, error)
}

// Overlayer renders or clears a click-through guide overlay in ModeGuide sessions.
type Overlayer interface {
	ShowOverlay(context.Context, Session, OverlayCommand) (OverlayReceipt, error)
}
type Control struct {
	Kind          string `json:"kind"`
	ActionID      string `json:"action_id,omitempty"`
	ObservationID string `json:"observation_id,omitempty"`
	Epoch         uint64 `json:"epoch"`
	Action        Action `json:"action"`
	// reply carries the run's verdict on admission: nil once the control passed
	// the epoch fence, ErrStaleControlEpoch if it was dropped. Set by Run.Send.
	reply chan<- error
}
type Record struct {
	SchemaVersion int             `json:"schema_version,omitempty"`
	Kind          string          `json:"kind"`
	Stage         string          `json:"stage,omitempty"`
	StepKind      string          `json:"step_kind,omitempty"`
	ActionID      string          `json:"action_id"`
	Actor         string          `json:"actor"`
	Epoch         uint64          `json:"epoch"`
	StrategyIndex int             `json:"strategy_index,omitempty"`
	RecoveryID    string          `json:"recovery_id,omitempty"`
	Target        string          `json:"target,omitempty"`
	NativePath    []uint32        `json:"native_path,omitempty"`
	LadderOrder   []int           `json:"ladder_order,omitempty"`
	Observation   *Observation    `json:"observation,omitempty"`
	Receipt       *Receipt        `json:"receipt,omitempty"`
	Event         *workflow.Event `json:"event,omitempty"`
	Timing        *ActionTiming   `json:"timing,omitempty"`
	Script        *ScriptRecord   `json:"script,omitempty"`
	Reason        string          `json:"reason,omitempty"`
}

// RuntimeRecoveryRule is a policy-verified read-only recovery rule graduated
// from runtime memory. Only press/click actions with effect "read" are allowed.
type RuntimeRecoveryRule struct {
	ID           string   `json:"id"`
	BlockingName string   `json:"blocking_name,omitempty"`
	BlockingRole string   `json:"blocking_role,omitempty"`
	ActionKind   string   `json:"action_kind"`
	Target       Selector `json:"target"`
	Max          int      `json:"max,omitempty"`
}

// RuntimeHints supplies optional learned runtime adaptations to StartRun.
// It may only permute compiled rungs, append policy-allowed native_path or
// visual fallbacks, apply a bounded startup settle wait, or apply verified
// read-only recoveries.
type RuntimeHints struct {
	MemoryDigest        string                         `json:"memory_digest,omitempty"`
	StartupSettleMillis int64                          `json:"startup_settle_millis,omitempty"`
	TargetOrder         map[string][]int               `json:"target_order,omitempty"`
	FallbackSelectors   map[string][]workflow.Selector `json:"fallback_selectors,omitempty"`
	AutoRecoveries      []RuntimeRecoveryRule          `json:"auto_recoveries,omitempty"`
}

func cloneRuntimeHints(h *RuntimeHints) *RuntimeHints {
	if h == nil {
		return nil
	}
	out := &RuntimeHints{
		MemoryDigest:        h.MemoryDigest,
		StartupSettleMillis: h.StartupSettleMillis,
	}
	if len(h.TargetOrder) > 0 {
		out.TargetOrder = make(map[string][]int, len(h.TargetOrder))
		for k, v := range h.TargetOrder {
			out.TargetOrder[k] = append([]int(nil), v...)
		}
	}
	if len(h.FallbackSelectors) > 0 {
		out.FallbackSelectors = make(map[string][]workflow.Selector, len(h.FallbackSelectors))
		for k, list := range h.FallbackSelectors {
			cp := make([]workflow.Selector, len(list))
			for i, s := range list {
				cp[i] = s.Clone()
			}
			out.FallbackSelectors[k] = cp
		}
	}
	if len(h.AutoRecoveries) > 0 {
		out.AutoRecoveries = make([]RuntimeRecoveryRule, len(h.AutoRecoveries))
		for i, rule := range h.AutoRecoveries {
			rule.Target = ownedSelector(rule.Target)
			out.AutoRecoveries[i] = rule
		}
	}
	return out
}

type RunOptions struct {
	// Assisted permits one read-only policy-allowed recovery while paused.
	Assisted bool
	// ReadOnlyAllowlist overrides the default Back/Dismiss assisted recovery
	// allowlist when populated from PolicyDocument.ReadOnlyTargets.
	ReadOnlyAllowlist []Selector
	// Hints carries optional learned startup settle, ladder ordering, and
	// read-only auto-recovery rules from the runtime memory store.
	Hints *RuntimeHints
	// Mode selects the execution mode (drive, dry_run, background, guide) and must
	// agree with the attached Session.Mode. Empty adopts the session's mode, or
	// ModeDrive so existing batch replay callers are unchanged.
	Mode    SessionMode
	Program *workflow.Program
	Inputs  map[string]workflow.Value
	Desktop Desktop
	// Session is the attached native identity. When Desktop is a *Client and
	// Session.ID is empty, StartRun waits for AttachFocusedReady using
	// Session.RunID and Session.Window.PID rather than failing NewState with a
	// generic identity error. Generated capability Invoke still receives a
	// session the host already attached.
	Session Session
	Privacy PrivacyPolicy
	// OffDesktop is what http_request and exec_script may reach. Nil refuses both.
	OffDesktop *OffDesktopPolicy
	// ScriptRunner judges and runs run_command, run_applescript and
	// run_browser_script. Nil refuses all three.
	ScriptRunner *ScriptRunner
	OnRecord     func(Record) error
	// reduce replaces workflow.Reduce; tests set it to drive the loop with a
	// reducer they control. Nil means workflow.Reduce.
	reduce      func(*workflow.Program, workflow.State, workflow.Event, map[string]workflow.Value) (workflow.State, []workflow.Command, error)
	autoTracker *autoRecoveryTracker
	// guideDrew is set before the run asks for a guide overlay of its own.
	guideDrew *atomic.Bool
	// recoveryInput is set while a learned recovery's input is with the desktop,
	// and stays set when nobody can say what became of it. Each launched command
	// has its own.
	recoveryInput *atomic.Bool
}
type RunResult struct {
	Initial     workflow.State   `json:"initial"`
	State       workflow.State   `json:"state"`
	Events      []workflow.Event `json:"events"`
	Result      workflow.Result  `json:"result"`
	Receipts    []Receipt        `json:"receipts,omitempty"`
	LastReceipt *Receipt         `json:"last_receipt,omitempty"`
	Error       string           `json:"error,omitempty"`
}
type Run struct {
	control       chan Control
	done          chan struct{}
	mu            sync.RWMutex
	state         workflow.State
	observation   *Observation
	result        RunResult
	err           error
	controller    string
	interventions []InterventionRequest
	intervSeq     uint64
}

func StartRun(ctx context.Context, opts RunOptions) (*Run, error) {
	if opts.Program == nil {
		return nil, errors.New("program required")
	}
	if tiers := opts.Program.TierNames(); len(tiers) > 0 && len(opts.Program.Capability().Steps) == 0 {
		return nil, fmt.Errorf("program has only execution tiers (%s); choose one with SelectTier", strings.Join(tiers, ", "))
	}
	if opts.Desktop == nil && opts.Program.HasUISteps() {
		return nil, errors.New("program and desktop required")
	}
	mode, err := NormalizeSessionMode(opts.Mode)
	if err != nil {
		return nil, err
	}
	opts.Mode = mode
	if opts.Session.Mode != "" {
		sessionMode, err := NormalizeSessionMode(opts.Session.Mode)
		if err != nil {
			return nil, err
		}
		if opts.Mode == ModeDrive && sessionMode != ModeDrive {
			opts.Mode = sessionMode
		} else if sessionMode != opts.Mode {
			return nil, fmt.Errorf("run mode %q does not match attached session mode %q", opts.Mode, sessionMode)
		}
	}
	if err := opts.Program.ValidateInputs(opts.Inputs); err != nil {
		return nil, err
	}
	if opts.Desktop != nil {
		if err := attachNativeSession(ctx, &opts); err != nil {
			return nil, err
		}
	} else {
		if opts.Session.RunID == "" {
			return nil, errors.New("headless run requires run identity")
		}
		if opts.Session.ID == "" {
			opts.Session.ID = opts.Session.RunID + ":headless"
		}
		if opts.Session.Epoch == 0 {
			opts.Session.Epoch = 1
		}
		opts.Desktop = headlessDesktop{}
	}
	initial, err := workflow.NewState(opts.Program, opts.Session.RunID, opts.Session.ID, opts.Session.Epoch)
	if err != nil {
		return nil, err
	}
	inputCopy := make(map[string]workflow.Value, len(opts.Inputs))
	for k, v := range opts.Inputs {
		inputCopy[k] = v
	}
	opts.Inputs = inputCopy
	opts.ReadOnlyAllowlist = ownedSelectors(opts.ReadOnlyAllowlist)
	opts.Hints = cloneRuntimeHints(opts.Hints)
	opts.Privacy = EffectivePolicy(opts.Program, opts.Privacy, opts.Inputs)
	surface := opts.Session.EffectiveSurface()
	if surface.ValidIdentity() {
		s := surface.Clone()
		opts.Privacy.Surface = &s
		if w, ok := s.OSWindow(); ok {
			opts.Privacy.PID = w.PID
			opts.Privacy.WindowID = w.ID
		}
	} else {
		opts.Privacy.PID = opts.Session.Window.PID
		opts.Privacy.WindowID = opts.Session.Window.ID
	}
	r := &Run{control: make(chan Control, 16), done: make(chan struct{}), state: initial, controller: ControllerAutomation}
	go r.execute(ctx, opts, initial)
	return r, nil
}

// attachNativeSession is the host path that used to skip readiness: a *Client
// with no session identity waits for the focused window instead of starting
// the interpreter against an empty identity. Non-client desktops (test
// doubles, generated Invoke with a pre-attached Session) are unchanged.
func attachNativeSession(ctx context.Context, opts *RunOptions) error {
	if opts.Session.ID != "" {
		return nil
	}
	client, ok := opts.Desktop.(*Client)
	if !ok {
		return nil
	}
	if opts.Session.RunID == "" || opts.Session.Window.PID == 0 {
		return errors.New("unattached native run requires run identity and target PID")
	}
	session, _, err := client.AttachReadyWithMode(ctx, opts.Session.RunID, opts.Session.Window.PID, nil, opts.Mode)
	if err != nil {
		return err
	}
	opts.Session = session
	return nil
}
func (r *Run) Controller() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.controller
}
func (r *Run) Interventions() []InterventionRequest {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]InterventionRequest, len(r.interventions))
	copy(out, r.interventions)
	return out
}
func (r *Run) setController(controller string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.controller = controller
	if n := len(r.interventions); n > 0 && r.interventions[n-1].Status == InterventionRequested {
		r.interventions[n-1].Controller = controller
	}
}
func (r *Run) noteIntervention(req InterventionRequest) InterventionRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.intervSeq++
	req.Sequence = r.intervSeq
	if req.ID == "" {
		req.ID = fmt.Sprintf("%s:intervention:%d", req.Run, r.intervSeq)
	}
	if req.Controller == "" {
		req.Controller = r.controller
	}
	if req.Status == "" {
		req.Status = InterventionRequested
	}
	r.interventions = append(r.interventions, req)
	return req
}
func (r *Run) finishIntervention(status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishInterventionLocked(status)
}
func (r *Run) finishInterventionLocked(status string) {
	for i := len(r.interventions) - 1; i >= 0; i-- {
		if r.interventions[i].Status == InterventionRequested {
			r.interventions[i].Status = status
			if status == InterventionReturned {
				r.controller = ControllerAutomation
				r.interventions[i].Controller = ControllerAutomation
			}
			return
		}
	}
}

// ErrStaleControlEpoch is returned by Send when the run refused the control
// because its epoch is not the run's current one. The control was dropped; read
// Snapshot again and resend with the epoch it now carries.
var ErrStaleControlEpoch = errors.New("stale control epoch")

// ErrRunEnded is returned by Send when the run finished before it could answer.
var ErrRunEnded = errors.New("run has ended")

// Send delivers a control to the run and waits for the run's verdict on its
// epoch. A nil return means the control passed the epoch fence and is being
// acted on; later refusals (for example resume of a run that is not idle) are
// still reported through OnRecord only.
func (r *Run) Send(ctx context.Context, control Control) error {
	control.Action = ownedAction(control.Action)
	reply := make(chan error, 1)
	control.reply = reply
	select {
	case <-r.done:
		return ErrRunEnded
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return ErrRunEnded
	case r.control <- control:
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return settled(reply, ctx.Err())
	case <-r.done:
		return settled(reply, ErrRunEnded)
	}
}

// settled is the answer the run already gave, or other when it gave none. An
// admitted control can itself end the run or cancel the caller's context, and
// its answer is sent before either, so the answer wins: a caller told an
// admitted control was not would send it again.
func settled(reply <-chan error, other error) error {
	select {
	case err := <-reply:
		return err
	default:
		return other
	}
}
func (r *Run) Snapshot() workflow.State {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return ownedState(r.state)
}
func (r *Run) Observation() *Observation {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.observation == nil {
		return nil
	}
	o := ownedObservation(*r.observation)
	return &o
}
func (r *Run) Wait(ctx context.Context) (RunResult, error) {
	select {
	case <-ctx.Done():
		return RunResult{}, ctx.Err()
	case <-r.done:
		r.mu.RLock()
		defer r.mu.RUnlock()
		out := r.result
		out.Initial = ownedState(out.Initial)
		out.State = ownedState(out.State)
		out.Events = append([]workflow.Event(nil), out.Events...)
		for i := range out.Events {
			out.Events[i].Observation = out.Events[i].Observation.Clone()
			out.Events[i].Timings = out.Events[i].Timings.Clone()
		}
		if len(out.Receipts) > 0 {
			receipts := make([]Receipt, len(out.Receipts))
			for i, rec := range out.Receipts {
				receipts[i] = ownedReceipt(rec)
			}
			out.Receipts = receipts
		}
		if out.LastReceipt != nil {
			last := ownedReceipt(*out.LastReceipt)
			out.LastReceipt = &last
		}
		return out, r.err
	}
}
func (r *Run) Done() <-chan struct{}             { return r.done }
func ownedState(s workflow.State) workflow.State { return s.Clone() }
func ownedObservation(o Observation) Observation {
	o.Surface = o.Surface.Clone()
	if o.Screenshot != nil {
		sc := *o.Screenshot
		if sc.DeltaRect != nil {
			rect := *sc.DeltaRect
			sc.DeltaRect = &rect
		}
		o.Screenshot = &sc
	}
	if o.ChangedRect != nil {
		// Preserve the difference between nil and an explicit empty rectangle.
		rect := append([]uint32{}, (*o.ChangedRect)...)
		o.ChangedRect = &rect
	}
	nodes := make([]Node, len(o.Nodes))
	for i, n := range o.Nodes {
		nodes[i] = n
		nodes[i].Actions = append([]string(nil), n.Actions...)
		nodes[i].Handle = n.Handle.Clone()
		if n.Value != nil {
			v := *n.Value
			nodes[i].Value = &v
		}
		if n.Parent != nil {
			v := *n.Parent
			nodes[i].Parent = &v
		}
		if n.Identifier != nil {
			v := *n.Identifier
			nodes[i].Identifier = &v
		}
		if n.Bounds != nil {
			v := *n.Bounds
			nodes[i].Bounds = &v
		}
		if n.ToggleState != nil {
			v := *n.ToggleState
			nodes[i].ToggleState = &v
		}
	}
	o.Nodes = nodes
	o.Timings = o.Timings.Clone()
	return o
}

func elapsedUint64Millis(started time.Time) uint64 {
	d := time.Since(started).Milliseconds()
	if d < 0 {
		return 0
	}
	return uint64(d)
}

func eventTimingsFromObservation(obs *Observation, observeMS *uint64) *workflow.EventTimings {
	var t *ObservationTimings
	if obs != nil {
		t = obs.Timings
	}
	if t == nil && observeMS == nil {
		return nil
	}
	out := &workflow.EventTimings{
		ObserveMillis: cloneUint64Ptr(observeMS),
	}
	if t != nil {
		out.WorkerSpawnMillis = cloneUint64Ptr(t.WorkerSpawnMillis)
		out.TreeWalk1Millis = cloneUint64Ptr(t.TreeWalk1Millis)
		out.SettlePauseMillis = cloneUint64Ptr(t.SettlePauseMillis)
		out.ScreenshotCaptureMillis = cloneUint64Ptr(t.ScreenshotCaptureMillis)
		out.TreeWalk2Millis = cloneUint64Ptr(t.TreeWalk2Millis)
		out.SanitizeFrameMillis = cloneUint64Ptr(t.SanitizeFrameMillis)
		out.ResolveMillis = cloneUint64Ptr(t.ResolveMillis)
	}
	return out
}

func eventTimingsFromReceipt(receipt *Receipt) *workflow.EventTimings {
	if receipt == nil || receipt.Timings == nil {
		return nil
	}
	return &workflow.EventTimings{
		WorkerSpawnMillis: cloneUint64Ptr(receipt.Timings.WorkerSpawnMillis),
		DispatchMillis:    cloneUint64Ptr(receipt.Timings.DispatchMillis),
	}
}

type workResult struct {
	epoch               uint64
	command             workflow.Command
	observation         *Observation
	observationRecorded bool
	event               workflow.Event
	err                 error
	resume              bool
	human               bool
	actor               string
	receipt             *Receipt
	fingerprint         [32]byte
	takeoverFingerprint [32]byte
	// semantic is the semantic digest of the latest capture, bound to its mask
	// placement. fingerprinted says fingerprint was computed from a captured frame.
	semantic      [32]byte
	fingerprinted bool
	// retain is set by a successful observe or observe_after so the next step may
	// resolve against it instead of capturing the same screen again.
	retain         *retainedObservation
	observeMillis  *uint64
	sanitizeMillis *uint64
	target         string
	nativePath     []uint32
	ladderOrder    []int
	// inputUnknown says err leaves the outcome of a learned recovery's input open.
	inputUnknown bool
}

type autoRecoveryTracker struct {
	mu     sync.Mutex
	counts map[string]int
	seq    int
}

func (t *autoRecoveryTracker) tryAcquire(rule RuntimeRecoveryRule) (int, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts == nil {
		t.counts = map[string]int{}
	}
	maxUses := rule.Max
	if maxUses <= 0 {
		maxUses = 2
	}
	if maxUses > 5 {
		maxUses = 5
	}
	if t.counts[rule.ID] >= maxUses {
		return 0, 0, false
	}
	t.counts[rule.ID]++
	t.seq++
	return t.counts[rule.ID], t.seq, true
}

// boundedStartupSettle computes the startup settle wait from RuntimeHints,
// strictly bounded by Limits.ActiveSeconds and never widening capability limits.
func boundedStartupSettle(hints *RuntimeHints, limits workflow.Limits) time.Duration {
	if hints == nil || hints.StartupSettleMillis <= 0 {
		return 0
	}
	maxMillis := int64(5000)
	if limits.ActiveSeconds > 0 {
		quarter := int64(limits.ActiveSeconds) * 1000 / 4
		if quarter < maxMillis {
			maxMillis = quarter
		}
	}
	if maxMillis <= 0 {
		return 0
	}
	ms := hints.StartupSettleMillis
	if ms > maxMillis {
		ms = maxMillis
	}
	return time.Duration(ms) * time.Millisecond
}

// reuseMaxAge bounds how old a retained observation may be when a later step
// resolves against it. It is far below the broker's own 120 s observation TTL:
// the broker only refuses an observation that is long dead, while this keeps a
// step's decision close to the screen the previous step left behind.
const reuseMaxAge = 5 * time.Second

// runnerWorkTimeout bounds a single runner-initiated desktop operation. It must
// exceed the native broker's HELPER_TIMEOUT (12 s in
// native/crates/manvi-desktop/src/broker.rs) by at least 2 seconds so slow
// observations are reaped by the broker and return helper_timeout before
// client-side abandonment. A variable, not a constant, only so tests can
// shorten it.
var runnerWorkTimeout = 14 * time.Second

// workDrainTimeout bounds how long a run that is over waits for work it cancelled.
// It covers the time a stopped program gets to close its output (hostChild.run).
// A record that comes later still is refused, never delivered after Wait.
var workDrainTimeout = 4 * time.Second

// captureKeeper holds the one capture a later read step may resolve against, and
// enforces the reuse invariant from the acts this loop actually launched,
// independently of the reducer: the first frame taken after any dispatch is never
// kept, whatever kind of capture it is (a step's post-action capture, the one
// after a recovery click, the first one after a resume), so that a reducer fault
// cannot make the runner keep one. Only a frame that follows another frame since
// the last dispatch is kept.
type captureKeeper struct {
	since int
	kept  *retainedObservation
}

// screenChanged is called for everything the loop does that can change what is on
// screen, other than capturing or looking up: every act, every control, and every
// window activation (a command that refocuses). Not for "dispatch" as the
// implementation happens to define it: for anything that reaches the desktop and
// is not a pure capture or lookup.
func (k *captureKeeper) screenChanged() { k.since, k.kept = 0, nil }

// captured is called for every capture the loop took; got is nil when the
// capture produced no usable frame.
func (k *captureKeeper) captured(got *retainedObservation) {
	k.kept = nil
	if got == nil {
		return
	}
	k.since++
	if k.since >= 2 {
		k.kept = got
	}
}

// retainedObservation is the sanitized result of the latest capture plus the
// executor-private digests computed from the raw frame. Raw pixels are not kept:
// reuse is limited to semantic locators, which need only the sanitized tree and
// the semantic digest. It lives in the run goroutine and is never recorded.
type retainedObservation struct {
	safe     Observation
	semantic [32]byte
	takeover [32]byte
	at       time.Time
}

func (r *Run) execute(ctx context.Context, opts RunOptions, initial workflow.State) {
	s := initial
	session := opts.Session
	events := []workflow.Event{}
	var receipts []Receipt
	results := make(chan workResult, 2)
	var executionErr error
	var cancelWork context.CancelFunc
	var pending bool
	var inputPending bool
	var assistedUsed bool
	var reviewed [32]byte
	var reviewedTakeover [32]byte
	var keeper captureKeeper
	opts.autoTracker = &autoRecoveryTracker{}
	opts.guideDrew = &atomic.Bool{}
	var apply func(workflow.Event) ([]workflow.Command, error)
	lastClock := time.Now()
	interventionStart := time.Time{}
	var interventionElapsed time.Duration
	var elapsed time.Duration
	reduce := opts.reduce
	if reduce == nil {
		reduce = workflow.Reduce
	}
	onRecord := opts.OnRecord
	var recordMu sync.Mutex
	recordsClosed := false
	record := func(rec Record) error {
		if onRecord == nil {
			return nil
		}
		rec = ownedRecord(rec)
		rec.Reason = opts.Privacy.Scrub(rec.Reason)
		recordMu.Lock()
		defer recordMu.Unlock()
		if recordsClosed {
			return ErrRunEnded
		}
		return onRecord(rec)
	}
	opts.OnRecord = record
	publish := func() { r.mu.Lock(); r.state = ownedState(s); r.mu.Unlock() }
	// work is every goroutine the run started; stopping tells them that nobody
	// reads results any more.
	var work sync.WaitGroup
	stopping := make(chan struct{})
	deliver := func(result workResult) {
		select {
		case results <- result:
		case <-stopping:
		}
	}
	// recoveryInput is the pending command's RunOptions.recoveryInput.
	recoveryInput := &atomic.Bool{}
	defer func() {
		close(stopping)
		if cancelWork != nil {
			cancelWork()
		}
		// Only what this run drew: the host may be showing an overlay of its own.
		if opts.guideDrew.Load() {
			if ov, ok := opts.Desktop.(Overlayer); ok {
				clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_, _ = ov.ShowOverlay(clearCtx, session, OverlayCommand{ActionID: "guide:clear", Verb: OverlayClear})
				cancel()
			}
		}
		if (executionErr != nil || s.Phase != workflow.Completed) && !isHeadless(opts.Desktop) {
			fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			updated, fenceErr := opts.Desktop.Control(fenceCtx, session, "pause")
			cancel()
			if fenceErr == nil {
				session = updated
				_, fenceErr = apply(workflow.Event{Kind: "fence", NextEpoch: updated.Epoch, Reason: "terminal input fence"})
				// Even a failed journal must expose the actual broker epoch so
				// the caller can detach; failure remains explicit in RunResult.
				s.Epoch = updated.Epoch
			}
			executionErr = errors.Join(executionErr, fenceErr)
		}
		if executionErr != nil && !s.Terminal() {
			if inputPending || recoveryInput.Load() || (opts.Mode.AllowsInput() && (s.Phase == workflow.Acting || s.Phase == workflow.PostAction)) {
				s.Phase = workflow.Unknown
			} else {
				s.Phase = workflow.Failed
			}
			s.Reason = opts.Privacy.Scrub(executionErr.Error())
			// This state was set without Reduce (the error event itself could not be
			// journaled), so the clearing Reduce does must be done here: a finished
			// state carries neither field, which a strict decoder would reject.
			s.Reuse, s.Captures = "", 0
		}
		// What a step that was still running did belongs in the journal, and a host
		// closes its journal once Wait returns.
		drained := make(chan struct{})
		go func() { work.Wait(); close(drained) }()
		drain := time.NewTimer(workDrainTimeout)
		select {
		case <-drained:
		case <-drain.C:
		}
		drain.Stop()
		recordMu.Lock()
		recordsClosed = true
		recordMu.Unlock()
		r.mu.Lock()
		r.state = ownedState(s)
		var lastReceipt *Receipt
		if len(receipts) > 0 {
			cp := ownedReceipt(receipts[len(receipts)-1])
			lastReceipt = &cp
		}
		r.result = RunResult{Initial: initial, State: ownedState(s), Events: events, Result: workflow.ResultFromState(opts.Program, s), Receipts: receipts, LastReceipt: lastReceipt}
		if executionErr != nil {
			r.result.Error = opts.Privacy.Scrub(executionErr.Error())
		}
		if s.Phase == workflow.Cancelled || s.Phase == workflow.Failed || s.Phase == workflow.Unknown {
			r.finishInterventionLocked(InterventionAbandoned)
		}
		r.err = executionErr
		r.mu.Unlock()
		close(r.done)
	}()
	clock := func() {
		now := time.Now()
		if s.Phase != workflow.Paused && s.Phase != workflow.AwaitingApproval {
			elapsed += now.Sub(lastClock)
		}
		lastClock = now
	}
	interruption := func(kind, reason string) workflow.Event {
		e := workflow.Event{Kind: kind, Reason: reason}
		if inputPending || recoveryInput.Load() {
			e.Delivery = "unknown"
		} else if !opts.Mode.AllowsInput() {
			// Whatever is pending, this mode sent nothing.
			e.Delivery = "not_sent"
		}
		return e
	}
	// step reduces one event into s without publishing it. apply is step plus
	// publish; the automation pause below uses step so that Paused is published
	// only once the fence has moved the epoch.
	step := func(event workflow.Event) ([]workflow.Command, error) {
		clock()
		event.Sequence = s.Sequence + 1
		event.RunID = s.RunID
		event.SessionID = s.SessionID
		event.Epoch = s.Epoch
		event.ElapsedMillis = elapsed.Milliseconds()
		safe := event
		safe.Reason = opts.Privacy.Scrub(safe.Reason)
		safe.Observation.Reason = opts.Privacy.Scrub(safe.Observation.Reason)
		if safe.Observation.Value.Type == "string" {
			safe.Observation.Value.Text = opts.Privacy.Scrub(safe.Observation.Value.Text)
		}
		next, commands, err := reduce(opts.Program, s, safe, opts.Inputs)
		if err != nil {
			return nil, err
		}
		if err := record(Record{Kind: "event", ActionID: event.ActionID, Actor: "automation", Epoch: s.Epoch, Event: &safe}); err != nil {
			return nil, err
		}
		stepAdvanced := next.StepIndex != s.StepIndex
		s = next
		events = append(events, safe)
		if stepAdvanced {
			interventionElapsed = 0
		}
		if s.Phase == workflow.Paused || s.Phase == workflow.AwaitingApproval {
			if interventionStart.IsZero() {
				interventionStart = time.Now()
			}
			r.emitStuckIntervention(opts.Program, s)
		} else if !interventionStart.IsZero() {
			if !stepAdvanced {
				interventionElapsed += time.Since(interventionStart)
			}
			interventionStart = time.Time{}
		}
		return commands, nil
	}
	apply = func(event workflow.Event) ([]workflow.Command, error) {
		commands, err := step(event)
		if err != nil {
			return nil, err
		}
		publish()
		return commands, nil
	}
	fencePausedControl := func() {
		fenceCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		updated, fenceErr := opts.Desktop.Control(fenceCtx, session, "pause")
		cancel()
		if fenceErr != nil {
			executionErr = fenceErr
			return
		}
		session = updated
		if _, err := apply(workflow.Event{Kind: "fence", NextEpoch: updated.Epoch, Reason: "paused control timeout fence"}); err != nil {
			executionErr = err
		}
	}
	launch := func(command workflow.Command) {
		if command.Kind == "request_approval" {
			return
		}
		if pending {
			executionErr = errors.New("execution attempted overlapping native requests")
			return
		}
		if command.Kind == "act" || command.Kind == "check_script" || command.Kind == "run_script" || ((command.Kind == "observe" || command.Kind == "resolve") && (command.Step.Kind == "extract" || command.Step.Kind == "assert" || command.Step.Kind == "branch" || command.Step.Kind == "wait")) {
			actor := "automation"
			if command.RecoveryID != "" {
				actor = "recovery"
			}
			if err := record(Record{Kind: "action_started", Stage: command.Kind, StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: actor, Epoch: s.Epoch, RecoveryID: command.RecoveryID}); err != nil {
				executionErr = err
				return
			}
		}
		pending = true
		acts := command.Kind == "act" || command.Kind == "run_script"
		inputPending = acts && opts.Mode.AllowsInput()
		if acts || command.Refocus {
			// An act outdates every earlier capture; a refocus activates the window
			// before it captures. Either way the next frame is the first one taken
			// after something that can change the screen.
			keeper.screenChanged()
		}
		retained := keeper.kept
		if command.Kind == "act" {
			// Not to act on again: it is where the target node the step chose can be
			// looked up, for what the privacy policy says about it and its bounds.
			if chosen := r.Observation(); chosen != nil && chosen.ID == command.ObservationID {
				retained = &retainedObservation{safe: *chosen}
			}
		}
		workCtx, cancel := context.WithTimeout(ctx, workTimeout(opts, command))
		cancelWork = cancel
		capturedSession := session
		outputs := ownedState(s).Outputs
		review := reviewed
		recoveryInput = &atomic.Bool{}
		workOpts := opts
		workOpts.recoveryInput = recoveryInput
		work.Go(func() {
			deliver(perform(workCtx, workOpts, capturedSession, outputs, command, review, retained))
		})
	}
	start := func() {
		commands, err := apply(workflow.Event{Kind: "start"})
		if err != nil {
			executionErr = err
			return
		}
		for _, cmd := range commands {
			launch(cmd)
		}
	}
	// The run is ready while it lets the application settle, and listens.
	var settled <-chan time.Time
	if settle := boundedStartupSettle(opts.Hints, opts.Program.Capability().Limits); settle > 0 {
		timer := time.NewTimer(settle)
		defer timer.Stop()
		settled = timer.C
	} else {
		start()
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for !s.Terminal() && executionErr == nil {
		select {
		case <-ctx.Done():
			_, reduceErr := apply(interruption("cancel", "caller cancelled"))
			executionErr = errors.Join(ctx.Err(), reduceErr)
		case <-settled:
			settled = nil
			if s.Phase == workflow.Ready {
				start()
			}
		case <-ticker.C:
			clock()
			if elapsed > time.Duration(opts.Program.Capability().Limits.ActiveSeconds)*time.Second {
				if cancelWork != nil {
					cancelWork()
				}
				_, err := apply(interruption("cancel", "active deadline"))
				executionErr = errors.Join(errors.New("active execution deadline exceeded"), err)
			}
			if !interventionStart.IsZero() && interventionElapsed+time.Since(interventionStart) > time.Duration(opts.Program.Capability().Limits.InterventionSeconds)*time.Second {
				_, err := apply(interruption("cancel", "intervention deadline"))
				executionErr = errors.Join(errors.New("intervention deadline exceeded"), err)
			}
		case result := <-results:
			if result.epoch != s.Epoch {
				continue
			}
			pending = false
			recoveryInput = &atomic.Bool{}
			// The reuse invariant, derived here from the acts this loop actually
			// launched, independently of the reducer: the first frame taken after a
			// dispatch is never kept, whatever kind of capture it is (a step's
			// post-action capture, the capture after a recovery click, the first one
			// after a resume). Only a frame that follows another frame since the
			// last dispatch is.
			switch result.command.Kind {
			case "observe", "observe_after":
				keeper.captured(result.retain)
			case "resolve":
				// Keeps the capture it resolved against, and its age.
			default:
				keeper.screenChanged()
			}
			inputPending = result.human && result.receipt != nil && result.receipt.Delivery != "not_sent"
			if cancelWork != nil {
				cancelWork()
				cancelWork = nil
			}
			if result.human && result.receipt != nil {
				if err := record(Record{Kind: "human_action", ActionID: result.receipt.ActionID, Actor: result.actor, Epoch: s.Epoch, Receipt: result.receipt}); err != nil {
					executionErr = err
					continue
				}
			} else if !result.human && result.receipt != nil {
				receipts = append(receipts, ownedReceipt(*result.receipt))
			}
			if result.observation != nil {
				reviewed = result.nextReviewed(reviewed)
				reviewedTakeover = result.takeoverFingerprint
				safe := ownedObservation(*result.observation)
				r.mu.Lock()
				r.observation = &safe
				r.mu.Unlock()
				actor := "automation"
				if result.human {
					actor = result.actor
					if actor == "" {
						actor = "human"
					}
				}
				if !result.observationRecorded {
					rec := Record{Kind: "observation", Stage: result.command.Kind, StepKind: result.command.Step.Kind, ActionID: result.command.ActionID, Actor: actor, Epoch: s.Epoch, Observation: &safe, RecoveryID: result.command.RecoveryID, StrategyIndex: result.event.Observation.StrategyIndex, Target: result.target, NativePath: result.nativePath, LadderOrder: result.ladderOrder}
					if err := record(rec); err != nil {
						executionErr = err
						continue
					}
				}
			}
			if result.resume {
				if result.err != nil {
					if errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, context.Canceled) {
						fencePausedControl()
					}
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: result.err.Error()}); err != nil {
						executionErr = errors.Join(executionErr, err)
					}
					continue
				}
				resumeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				updated, err := opts.Desktop.Resume(resumeCtx, session, result.observation.ID)
				cancel()
				if err != nil {
					executionErr = err
					continue
				}
				session = updated
				commands, err := apply(workflow.Event{Kind: "resume", NextEpoch: updated.Epoch})
				if err != nil {
					executionErr = err
					continue
				}
				r.finishIntervention(InterventionReturned)
				for _, cmd := range commands {
					launch(cmd)
				}
				continue
			}
			if result.human {
				if result.err != nil {
					if errors.Is(result.err, context.DeadlineExceeded) || errors.Is(result.err, context.Canceled) {
						fencePausedControl()
					}
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Actor: result.actor, Reason: result.err.Error()}); err != nil {
						executionErr = errors.Join(executionErr, err)
					}
				}
				if executionErr == nil && result.receipt != nil && (result.receipt.Delivery == "unknown" || (result.receipt.Delivery == "sent" && result.err != nil)) {
					_, executionErr = apply(workflow.Event{Kind: "human_unknown", ActionID: result.receipt.ActionID, Reason: "human action requires outcome reconciliation"})
				}
				if executionErr == nil {
					inputPending = false
				}
				continue
			}
			if result.err != nil {
				var changed *approvalChanged
				if result.inputUnknown {
					result.event = workflow.Event{Kind: "error", Delivery: "unknown", Reason: result.err.Error()}
				} else if errors.As(result.err, &changed) {
					result.event = workflow.Event{Kind: "approval_changed", ActionID: s.ActionID(opts.Program), Reason: "application state changed during approval; review the fresh observation"}
				} else {
					result.event = workflow.Event{Kind: "error", Reason: result.err.Error()}
					var captureError *BrokerError
					observing := result.command.Kind == "observe" || result.command.Kind == "observe_after"
					if transient, ok := TransientObservation(result.err); observing && ok {
						result.event = workflow.Event{Kind: "observe_failed", ActionID: result.command.ActionID, FailureCode: transient.Code, Reason: transient.Error()}
						if result.observeMillis != nil {
							result.event.Timings = &workflow.EventTimings{ObserveMillis: cloneUint64Ptr(result.observeMillis)}
						}
					}
					if observing && errors.As(result.err, &captureError) && captureError.Delivery == "not_sent" && captureError.Code == "external_interaction" {
						result.event = workflow.Event{Kind: "external_interaction", ActionID: result.command.ActionID, FailureCode: captureError.Code, Reason: captureError.Error()}
					}
					if s.Phase == workflow.Acting {
						delivery := "unknown"
						if result.receipt == nil {
							delivery = "not_sent"
						}
						var e *BrokerError
						if errors.As(result.err, &e) {
							delivery = e.Delivery
						}
						// A returned receipt indicating possible delivery outranks an
						// inconsistent error. Never let not_sent turn a delivered input
						// into an automatic retry.
						if result.receipt != nil && (result.receipt.Delivery == "sent" || result.receipt.Delivery == "unknown") {
							delivery = "unknown"
						} else if !opts.Mode.AllowsInput() {
							delivery = "not_sent"
						}
						result.event = workflow.Event{Kind: "receipt", ActionID: s.ActionID(opts.Program), Delivery: delivery, Reason: result.err.Error()}
						if e != nil {
							result.event.FailureCode = e.Code
						}
					}
				}
			}
			// The reduced state is not published until the epoch is final: a
			// Paused snapshot must never carry the pre-fence epoch, because a
			// client resumes with the epoch it reads and the fence would
			// refuse it. The desktop is still stopped before anything is
			// published or launched, so the fence loses nothing by going first.
			commands, err := step(result.event)
			if err != nil {
				executionErr = err
				continue
			}
			if s.Phase != workflow.Paused {
				publish()
			} else {
				fenceCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				updated, fenceErr := opts.Desktop.Control(fenceCtx, session, "pause")
				cancel()
				if fenceErr != nil {
					executionErr = fenceErr
					continue
				}
				session = updated
				if _, fenceErr = apply(workflow.Event{Kind: "pause", NextEpoch: updated.Epoch, Reason: s.Reason, FailureCode: string(s.Cause)}); fenceErr != nil {
					executionErr = fenceErr
					continue
				}
			}
			for _, cmd := range commands {
				launch(cmd)
			}
		case control := <-r.control:
			if control.Epoch != s.Epoch {
				if control.reply != nil {
					control.reply <- ErrStaleControlEpoch
				}
				if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "stale control epoch"}); err != nil {
					executionErr = err
				}
				continue
			}
			if control.reply != nil {
				control.reply <- nil
			}
			// Any control (a pause, a takeover, a human or assisted action, a
			// resume) can change the screen or the epoch under a kept capture and
			// can itself be a dispatch, so none survives one.
			keeper.screenChanged()
			switch control.Kind {
			case "approve", "deny":
				event := workflow.Event{Kind: control.Kind, ActionID: control.ActionID, Observation: workflow.Observation{ID: control.ObservationID}}
				commands, err := apply(event)
				if err != nil {
					if logErr := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: err.Error()}); logErr != nil {
						executionErr = logErr
					}
					continue
				}
				for _, cmd := range commands {
					launch(cmd)
				}
			case "pause", "takeover":
				if s.Phase == workflow.Paused && !pending && !inputPending {
					if control.Kind == "takeover" {
						r.setController(ControllerHuman)
					}
					continue
				}
				fenceCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				updated, err := opts.Desktop.Control(fenceCtx, session, "pause")
				cancel()
				if err != nil {
					executionErr = err
					continue
				}
				if cancelWork != nil {
					cancelWork()
					cancelWork = nil
				}
				pending = false
				session = updated
				e := interruption("pause", "human takeover")
				e.FailureCode = string(workflow.FailureHumanTakeover)
				e.NextEpoch = updated.Epoch
				recoveryInput = &atomic.Bool{}
				_, err = apply(e)
				if err != nil {
					executionErr = err
				} else {
					r.setController(ControllerHuman)
				}
			case "resume", "handback", "refresh", "focus":
				if control.Kind == "refresh" && isHeadless(opts.Desktop) {
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "this run has no desktop to refresh"}); err != nil {
						executionErr = err
					}
					continue
				}
				if control.Kind == "focus" {
					if !opts.Mode.RequiresForeground() {
						if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: fmt.Sprintf("mode %s never focuses the target window", opts.Mode)}); err != nil {
							executionErr = err
						}
						continue
					}
					if _, ok := opts.Desktop.(Focuser); !ok {
						if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "desktop does not support focus"}); err != nil {
							executionErr = err
						}
						continue
					}
				}
				if s.Phase != workflow.Paused || pending {
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "resume/refresh requires idle paused run"}); err != nil {
						executionErr = err
					}
					continue
				}
				if control.Kind == "resume" || control.Kind == "handback" {
					if err := s.ValidateResume(opts.Program); err != nil {
						if logErr := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: err.Error()}); logErr != nil {
							executionErr = logErr
						}
						continue
					}
				}
				if isHeadless(opts.Desktop) {
					// Nothing to capture first: the step starts over at its own gate.
					updated, err := opts.Desktop.Resume(ctx, session, "")
					if err != nil {
						executionErr = err
						continue
					}
					session = updated
					commands, err := apply(workflow.Event{Kind: "resume", NextEpoch: updated.Epoch})
					if err != nil {
						executionErr = err
						continue
					}
					r.finishIntervention(InterventionReturned)
					for _, cmd := range commands {
						launch(cmd)
					}
					continue
				}
				pending = true
				workCtx, cancel := context.WithTimeout(ctx, runnerWorkTimeout)
				cancelWork = cancel
				capturedSession := session
				resume := control.Kind == "resume" || control.Kind == "handback"
				work.Go(func() {
					if opts.Mode.RequiresForeground() {
						if f, ok := opts.Desktop.(Focuser); ok {
							_, err := f.Focus(workCtx, capturedSession)
							if err != nil {
								deliver(workResult{epoch: capturedSession.Epoch, err: err, resume: resume, human: !resume})
								return
							}
						}
					}
					raw, err := opts.Desktop.Observe(workCtx, capturedSession)
					result := workResult{epoch: capturedSession.Epoch, err: err, resume: resume, human: !resume, command: workflow.Command{Kind: "refresh"}}
					if err == nil {
						if result.err = result.capture(raw, opts.Privacy); result.err == nil {
							result.attachSanitizeTiming()
							result.fingerprint, result.fingerprinted = result.semantic, true
						}
					}
					deliver(result)
				})
			case "human_act", "assisted_action":
				if s.Phase != workflow.Paused || pending {
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "human action requires idle paused run"}); err != nil {
						executionErr = err
					}
					continue
				}
				if isHeadless(opts.Desktop) {
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "this run has no desktop to act on"}); err != nil {
						executionErr = err
					}
					continue
				}
				actor := "human"
				if control.Kind == "assisted_action" {
					actor = "model_recovery"
				}
				if err := modeRefusesHumanAction(opts.Mode, session, control.Action.Kind); err != nil {
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Actor: actor, Reason: err.Error()}); err != nil {
						executionErr = err
					}
					continue
				}
				var recoverySelector Selector
				review, reviewErr := reviewHumanAction(control, r.Observation(), reviewedTakeover)
				if reviewErr != nil {
					if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Actor: actor, Reason: reviewErr.Error()}); err != nil {
						executionErr = err
					}
					continue
				}
				if control.Kind == "assisted_action" {
					var err error
					recoverySelector, err = validateRecovery(control, r.Observation(), opts.Assisted, assistedUsed, opts.ReadOnlyAllowlist...)
					if err != nil {
						if recordErr := record(Record{Kind: "control_refused", Epoch: s.Epoch, Actor: "model_recovery", Reason: err.Error()}); recordErr != nil {
							executionErr = recordErr
						}
						continue
					}
					assistedUsed = true
					actor = "model_recovery"
				}
				pending = true
				inputPending = true
				workCtx, cancel := context.WithTimeout(ctx, runnerWorkTimeout)
				cancelWork = cancel
				capturedSession := session
				a := review.action
				if err := record(Record{Kind: "action_started", Stage: control.Kind, StepKind: a.Kind, ActionID: a.ActionID, Actor: actor, Epoch: s.Epoch}); err != nil {
					executionErr = err
					continue
				}
				work.Go(func() {
					fresh, freshErr := revalidateHumanAction(workCtx, opts, capturedSession, review)
					err := freshErr
					var targetNode *Node
					if err == nil {
						a.ObservationID = fresh.observation.ID
						a.TargetID = fresh.targetID
						targetNode = observedNode(a, fresh.observation, nil)
						a.Sensitive = a.Sensitive || (targetNode != nil && opts.Privacy.protects(*targetNode))
						err = record(Record{Kind: "observation", Stage: "human_revalidation", StepKind: a.Kind, ActionID: a.ActionID, Actor: actor, Epoch: capturedSession.Epoch, Observation: fresh.observation})
					}
					if err == nil && actor == "model_recovery" {
						node, resolveErr := opts.Desktop.Resolve(workCtx, capturedSession, a.ObservationID, recoverySelector)
						err = resolveErr
						if err == nil && (node.ID != a.TargetID || !node.Enabled || !nodeMatchesSelector(fresh.observation.Nodes, node, recoverySelector)) {
							err = errors.New("recovery target changed")
						}
					}

					if err == nil {
						err = workCtx.Err()
					}
					if err == nil && a.Effect == "change" {
						a.ApprovalID, err = opts.Desktop.Approve(workCtx, capturedSession, a)
					}
					receipt := Receipt{ActionID: a.ActionID, Delivery: "not_sent"}
					if err == nil {
						err = workCtx.Err()
					}
					if err == nil {
						dispatchStart := time.Now()
						receipt, err = opts.Desktop.HumanAct(workCtx, capturedSession, a)
						receipt = opts.Privacy.SanitizeReceipt(receipt, targetNode)
						if err == nil {
							if receipt.Timings == nil {
								receipt.Timings = &ReceiptTimings{}
							}
							if receipt.Timings.DispatchMillis == nil {
								ms := elapsedUint64Millis(dispatchStart)
								receipt.Timings.DispatchMillis = &ms
							}
						} else {
							receipt = Receipt{ActionID: a.ActionID, Delivery: "unknown"}
							var e *BrokerError
							if errors.As(err, &e) && e.Delivery == "not_sent" {
								receipt.Delivery = "not_sent"
							}
						}
					}
					result := workResult{epoch: capturedSession.Epoch, human: true, actor: actor, err: err, receipt: &receipt, command: workflow.Command{Kind: "human_after", ActionID: a.ActionID, Step: workflow.Step{Kind: a.Kind}}}
					if err == nil && receipt.Delivery == "sent" {
						raw, observeErr := opts.Desktop.Observe(workCtx, capturedSession)
						if observeErr == nil {
							if safeErr := result.capture(raw, opts.Privacy); safeErr == nil {
								result.attachSanitizeTiming()
								result.fingerprint, result.fingerprinted = result.semantic, true
							} else {
								observeErr = safeErr
							}
						}
						if observeErr != nil {
							result.err = observeErr
						}
					}
					deliver(result)
				})
			case "cancel":
				_, executionErr = apply(interruption("cancel", "cancelled"))
			default:
				if err := record(Record{Kind: "control_refused", Epoch: s.Epoch, Reason: "unsupported control"}); err != nil {
					executionErr = err
				}
			}
		}
	}
	if executionErr != nil && !s.Terminal() {
		_, err := apply(interruption("error", executionErr.Error()))
		executionErr = errors.Join(executionErr, err)
	}
}

func (r *Run) emitStuckIntervention(p *workflow.Program, s workflow.State) {
	r.mu.RLock()
	for _, existing := range r.interventions {
		if existing.Status == InterventionRequested {
			r.mu.RUnlock()
			return
		}
	}
	r.mu.RUnlock()
	step := ""
	capID := ""
	if p != nil {
		capID = p.Capability().ID
		if s.StepIndex >= 0 && s.StepIndex < len(p.Capability().Steps) {
			step = p.Capability().Steps[s.StepIndex].ID
		}
	}
	frame := s.Observation.ID
	req := InterventionRequest{
		Run:           s.RunID,
		Capability:    capID,
		Step:          step,
		ReasonCode:    StuckReasonCode(s),
		ObservationID: s.Observation.ID,
		FrameID:       frame,
		Controller:    ControllerAutomation,
		Status:        InterventionRequested,
		Reason:        s.Reason,
	}
	r.noteIntervention(req)
}

// orderedLadder permutes compiled rungs according to hints.TargetOrder[targetName]
// and optionally appends policy-verified native_path or visual fallbacks from
// hints.FallbackSelectors[targetName]. It never drops a compiled rung. The second
// result is each rung's compiled index, or len(compiled)+n for fallback n.
func orderedLadder(targetName string, target workflow.Selector, step workflow.Step, hints *RuntimeHints) ([]workflow.Selector, []int) {
	compiled := target.Ladder()
	if hints == nil || targetName == "" {
		order := make([]int, len(compiled))
		for i := range compiled {
			order[i] = i
		}
		return compiled, order
	}
	seen := make([]bool, len(compiled))
	rungs := make([]workflow.Selector, 0, len(compiled))
	order := make([]int, 0, len(compiled))
	for _, idx := range hints.TargetOrder[targetName] {
		if idx < 0 || idx >= len(compiled) || seen[idx] {
			continue
		}
		seen[idx] = true
		rungs = append(rungs, compiled[idx])
		order = append(order, idx)
	}
	for i, rung := range compiled {
		if !seen[i] {
			rungs = append(rungs, rung)
			order = append(order, i)
		}
	}
	for j, fb := range hints.FallbackSelectors[targetName] {
		// A fallback is one plain desktop rung, never a ladder or a foreign backend.
		if fb.Backend != nil || len(fb.Strategies) > 0 {
			continue
		}
		if fb.Visual != nil {
			if step.Kind != "click" || step.Effect != "change" {
				continue
			}
		} else if len(fb.NativePath) == 0 {
			continue
		}
		rungs = append(rungs, fb.Clone())
		order = append(order, len(compiled)+j)
	}
	return rungs, order
}

// resolveLadder walks Target strategies in order, one Desktop.Resolve per rung,
// and stops at the first unique match. Ambiguous or missing rungs are skipped.
// Every visual rung is checked against validateVisualPrivacy before invoking
// the native resolver, even if an uncompiled selector reaches the runner.
func resolveLadder(ctx context.Context, d Desktop, s Session, raw Observation, privacy PrivacyPolicy, target workflow.Selector) (ResolvedTarget, int, error) {
	resolved, idx, _, err := resolveLadderWithHints(ctx, d, s, raw, privacy, "", target, workflow.Step{}, nil)
	return resolved, idx, err
}

func resolveLadderWithHints(ctx context.Context, d Desktop, s Session, raw Observation, privacy PrivacyPolicy, targetName string, target workflow.Selector, step workflow.Step, hints *RuntimeHints) (ResolvedTarget, int, []int, error) {
	ladder, order := orderedLadder(targetName, target, step, hints)
	compiled := len(target.Ladder())
	var lastErr error
	for i, rung := range ladder {
		// A learned fallback can only help. When it does not, the answer is the
		// one the reviewed ladder gave.
		learned := order[i] >= compiled
		if rung.Visual != nil {
			if err := validateVisualPrivacy(raw, privacy, rung.Visual); err != nil {
				if learned {
					continue
				}
				return ResolvedTarget{}, 0, order, err
			}
		}
		resolved, err := resolveTarget(ctx, d, s, raw.ID, selectorFrom(rung))
		if err != nil {
			if !learned {
				lastErr = err
			}
			continue
		}
		return resolved, i, order, nil
	}
	if lastErr == nil {
		lastErr = &BrokerError{Code: "target_missing", Delivery: "not_sent", Message: "locator ladder exhausted"}
	}
	return ResolvedTarget{}, 0, order, lastErr
}

// resolveStep resolves a step's target against raw and records how: the rungs
// tried, the node's native path, and the time it took.
func (r *workResult) resolveStep(ctx context.Context, opts RunOptions, session Session, raw Observation, command workflow.Command) (ResolvedTarget, int, error) {
	start := time.Now()
	target, index, order, err := resolveLadderWithHints(ctx, opts.Desktop, session, raw, opts.Privacy, command.Step.Target, command.Selector, command.Step, opts.Hints)
	millis := elapsedUint64Millis(start)
	r.target, r.ladderOrder, r.nativePath = command.Step.Target, order, nil
	if target.Node != nil {
		r.nativePath = target.Node.Handle.osPath()
	}
	if r.observation != nil {
		if r.observation.Timings == nil {
			r.observation.Timings = &ObservationTimings{}
		}
		r.observation.Timings.ResolveMillis = &millis
	}
	return target, index, err
}

// ladderRung is the compiled rung behind the position that was tried, or nil when
// they are the same (see workflow.Observation.LadderRung).
func (r *workResult) ladderRung(tried int) *int {
	rung := r.ladderOrder[tried]
	if rung == tried && rung < len(r.command.Selector.Ladder()) {
		return nil
	}
	return &rung
}

// reviewSelector is command's selector with every rung the run may try, learned
// fallbacks included. What a person's approval is bound to depends on whether
// one of them is visual.
func reviewSelector(opts RunOptions, command workflow.Command) workflow.Selector {
	rungs, _ := orderedLadder(command.Step.Target, command.Selector, command.Step, opts.Hints)
	return workflow.Selector{Strategies: rungs}
}

// tryRuntimeAutoRecovery applies the first learned read-only recovery that fits
// what is blocking the step. The broker still holds each one to the session's
// read-only policy, and a mode that posts no input never runs any. One that is
// refused before dispatch changes nothing: the step goes on as if the rule had not
// been there. opts.recoveryInput says whether input may be on its way.
func tryRuntimeAutoRecovery(ctx context.Context, opts RunOptions, session Session, raw Observation, command workflow.Command, tracker *autoRecoveryTracker) (bool, error) {
	if opts.Hints == nil || len(opts.Hints.AutoRecoveries) == 0 || tracker == nil {
		return false, nil
	}
	if !opts.Mode.AllowsInput() {
		return false, nil
	}
	for _, rule := range opts.Hints.AutoRecoveries {
		if modeRefusesKind(opts.Mode, session, rule.ActionKind) != nil {
			continue
		}
		if rule.ID == "" || (rule.ActionKind != "press" && rule.ActionKind != "click") {
			continue
		}
		if rule.BlockingName != "" || rule.BlockingRole != "" {
			matchedBlocking := false
			for _, n := range raw.Nodes {
				if (rule.BlockingName == "" || n.Name == rule.BlockingName) && (rule.BlockingRole == "" || n.Role == rule.BlockingRole) {
					matchedBlocking = true
					break
				}
			}
			if !matchedBlocking {
				continue
			}
		}
		// Require unique enabled target in raw observation before resolving.
		node, err := opts.Desktop.Resolve(ctx, session, raw.ID, rule.Target)
		if err != nil || !node.Enabled {
			continue
		}
		count, seq, ok := tracker.tryAcquire(rule)
		if !ok {
			continue
		}
		actionID := fmt.Sprintf("%s:runtime_recovery:%s:%d", session.RunID, rule.ID, seq)
		if err := opts.OnRecord(Record{
			Kind:       "action_started",
			Stage:      "runtime_recovery",
			StepKind:   rule.ActionKind,
			ActionID:   actionID,
			Actor:      "recovery",
			Epoch:      session.Epoch,
			RecoveryID: rule.ID,
			Target:     command.Step.Target,
		}); err != nil {
			return false, err
		}
		a := Action{
			ActionID:      actionID,
			ObservationID: raw.ID,
			TargetID:      node.ID,
			Kind:          rule.ActionKind,
			Effect:        "read",
			RecoveryScope: fmt.Sprintf("runtime:%s:%d", rule.ID, count),
		}
		if opts.Privacy.protects(node) {
			a.Sensitive = true
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if opts.recoveryInput != nil {
			opts.recoveryInput.Store(true)
		}
		receipt, actErr := opts.Desktop.Act(ctx, session, a)
		receipt = opts.Privacy.SanitizeReceipt(receipt, &node)
		done := Record{Kind: "receipt", Stage: "runtime_recovery", StepKind: rule.ActionKind, ActionID: actionID, Actor: "recovery", Epoch: session.Epoch, RecoveryID: rule.ID, Target: command.Step.Target, Receipt: &receipt}
		if actErr != nil {
			receipt = Receipt{ActionID: actionID, Delivery: "unknown"}
			var brokerErr *BrokerError
			if errors.As(actErr, &brokerErr) && brokerErr.Delivery == "not_sent" {
				receipt.Delivery = "not_sent"
			}
			done.Reason = actErr.Error()
		}
		known := receipt.Delivery == "sent" || receipt.Delivery == "not_sent"
		if known && opts.recoveryInput != nil {
			opts.recoveryInput.Store(false)
		}
		if err := opts.OnRecord(done); err != nil {
			return false, errors.Join(actErr, err)
		}
		switch {
		case !known:
			return false, errors.Join(actErr, fmt.Errorf("outcome of learned recovery %s is unknown", rule.ID))
		case receipt.Delivery == "sent":
			return true, nil
		}
	}
	return false, nil
}

// performResolve decides a step against the capture the previous step left
// behind, in place of a new one. It is an optimisation that may only confirm: a
// stale or foreign capture, a failed resolve, or anything the reducer would
// have to guess about answers reuse_declined, and the run observes afresh
// exactly as it did before captures were reused. Only context errors are
// returned as errors, because those must stop the run, not retry it; a timeout of
// the step's own context is a decline.
func performResolve(ctx context.Context, opts RunOptions, session Session, outputs map[string]workflow.Value, command workflow.Command, kept *retainedObservation) workResult {
	r := workResult{epoch: session.Epoch, command: command}
	decline := func(code, reason string) workResult {
		// A timeout of this step's own context is only a reason not to trust the
		// reused capture; a caller cancellation still stops the run.
		if err := ctx.Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return workResult{epoch: session.Epoch, command: command, err: err}
		}
		return workResult{epoch: session.Epoch, command: command, event: workflow.Event{Kind: "reuse_declined", ActionID: command.ActionID, FailureCode: code, Reason: reason}}
	}
	switch {
	case kept == nil || kept.safe.ID == "" || kept.safe.ID != command.ObservationID:
		return decline("stale_observation", "no retained capture matches the observation to resolve against")
	case kept.safe.Epoch != session.Epoch || !kept.safe.Complete:
		return decline("stale_observation", "retained capture belongs to another epoch or is incomplete")
	case time.Since(kept.at) > reuseMaxAge:
		return decline("stale_observation", "retained capture is too old to decide this step")
	}
	rungs, _ := orderedLadder(command.Step.Target, command.Selector, command.Step, opts.Hints)
	for _, rung := range rungs {
		if rung.Visual != nil {
			return decline("unsupported", "visual locators are resolved against a fresh capture")
		}
	}
	safe := ownedObservation(kept.safe)
	r.observation = &safe
	r.fingerprint, r.takeoverFingerprint, r.semantic, r.fingerprinted = kept.semantic, kept.takeover, kept.semantic, true
	o := workflow.Observation{ID: safe.ID, Complete: true, Target: command.Step.Target}
	target, index, err := r.resolveStep(ctx, opts, session, safe, command)
	if err != nil {
		return decline("unresolved", err.Error())
	}
	if target.Node == nil {
		return decline("unresolved", "resolve returned no node")
	}
	node := *target.Node
	o.Matches, o.StrategyIndex, o.TargetID, o.Actionable = 1, index, node.ID, node.Enabled
	o.LadderRung = r.ladderRung(index)
	o.Value, err = observedValue(opts, outputs, command, safe, node)
	if err != nil {
		return decline("unresolved", err.Error())
	}
	r.event = workflow.Event{
		Kind:        "observed",
		ActionID:    command.ActionID,
		Observation: o,
		Timings:     &workflow.EventTimings{ResolveMillis: cloneUint64Ptr(safe.Timings.ResolveMillis)},
	}
	return r
}

// observedValue derives the typed value an observation exports for node from the
// sanitized tree. Merely scrubbing the serialized string event misses numeric
// projections.
func observedValue(opts RunOptions, outputs map[string]workflow.Value, command workflow.Command, safe Observation, node Node) (workflow.Value, error) {
	var visible *Node
	for i := range safe.Nodes {
		if safe.Nodes[i].ID == node.ID {
			visible = &safe.Nodes[i]
			break
		}
	}
	if visible == nil {
		return workflow.Value{}, errors.New("resolved target missing from sanitized observation")
	}
	text := visible.Name
	if visible.Value != nil {
		text = *visible.Value
	}
	typ := "string"
	currency := ""
	switch command.Step.Kind {
	case "extract":
		typ = command.Step.OutputType
		currency = command.Step.Currency
	case "assert", "branch", "wait":
		if command.Step.Predicate.Op != "exists" {
			expected, err := workflow.Resolve(command.Step.Predicate.Expected, opts.Inputs, outputs)
			if err != nil {
				return workflow.Value{}, err
			}
			typ = expected.Type
			currency = expected.Currency
		}
	}
	return ParseValue(text, typ, currency)
}

func perform(ctx context.Context, opts RunOptions, session Session, outputs map[string]workflow.Value, command workflow.Command, reviewed [32]byte, kept *retainedObservation) workResult {
	if command.Kind == "check_script" {
		return performCheckScript(ctx, opts, session, command)
	}
	if command.Kind == "run_script" {
		return performRunScript(ctx, opts, session, command)
	}
	if command.Kind == "resolve" {
		return performResolve(ctx, opts, session, outputs, command, kept)
	}
	r := workResult{epoch: session.Epoch, command: command}
	if command.DelayMillis > 0 {
		timer := time.NewTimer(time.Duration(command.DelayMillis) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			r.err = ctx.Err()
			return r
		case <-timer.C:
		}
	}
	if command.Kind == "act" {
		if workflow.IsOffDesktopStepKind(command.Step.Kind) {
			return executeOffDesktopStep(ctx, opts, session, outputs, command)
		}
		a := Action{ActionID: command.ActionID, ObservationID: command.ObservationID, TargetID: command.TargetID, Kind: command.Step.Kind, Effect: command.Step.Effect}
		if command.RecoveryID != "" {
			a.RecoveryScope = fmt.Sprintf("%s:%d", command.RecoveryID, command.RecoveryCount)
		}
		var targetNode *Node
		if command.RecoveryID != "" || a.TargetID == "" || a.ObservationID == "" {
			raw, err := opts.Desktop.Observe(ctx, session)
			if err != nil {
				r.err = err
				return r
			}
			if err := r.capture(raw, opts.Privacy); err != nil {
				r.err = err
				return r
			}
			r.attachSanitizeTiming()
			target, index, err := r.resolveStep(ctx, opts, session, raw, command)
			if err != nil {
				r.err = err
				return r
			}
			safe := *r.observation
			o := workflow.Observation{ID: raw.ID, Complete: raw.Complete, Reason: raw.TruncatedReason, Matches: 1, StrategyIndex: index, Target: command.Step.Target}
			if target.Visual != nil {
				visual, err := publicVisualMatch(safe, *target.Visual)
				if err != nil {
					r.err = err
					return r
				}
				o.Visual = &visual
				o.TargetID = target.Visual.TargetID
				o.Actionable = true
				a.TargetID = target.Visual.TargetID
			} else {
				node := *target.Node
				targetNode = target.Node
				o.TargetID = node.ID
				o.Actionable = node.Enabled
				a.TargetID = node.ID
			}
			a.ObservationID = raw.ID
			r.event = workflow.Event{Kind: "observed", ActionID: command.ActionID, Observation: o}
			if err := opts.OnRecord(Record{Kind: "observation", Stage: "recovery_resolve", StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "recovery", Epoch: session.Epoch, Observation: &safe, RecoveryID: command.RecoveryID, StrategyIndex: index, Target: r.target, NativePath: r.nativePath, LadderOrder: r.ladderOrder}); err != nil {
				r.err = err
				return r
			}
			r.observationRecorded = true
		}
		if targetNode == nil {
			targetNode = observedNode(a, r.observation, kept)
		}
		if a.Kind == "set_value" || a.Kind == "type_text" || a.Kind == "scroll" {
			v, err := workflow.Resolve(command.Step.Input, opts.Inputs, outputs)
			if err != nil {
				r.err = err
				return r
			}
			if a.Kind == "scroll" {
				if v.Type != "integer" || v.Integer < -20 || v.Integer > 20 || v.Integer == 0 {
					r.err = errors.New("invalid scroll input")
					return r
				}
				n := int32(v.Integer)
				a.ScrollY = &n
			} else {
				text := v.Display()
				a.Text = &text
			}
		}
		if a.Kind == "key_chord" {
			if err := workflow.ValidateKeyChord(command.Step.Modifiers, command.Step.Key); err != nil {
				r.err = err
				return r
			}
			if len(command.Step.Modifiers) > 0 {
				a.Modifiers = append([]string(nil), command.Step.Modifiers...)
			}
			a.Key = command.Step.Key
		}
		if actionIsSensitive(opts, command, targetNode) {
			a.Sensitive = true
		}
		if ov, ok := opts.Desktop.(Overlayer); ok && opts.Mode == ModeGuide {
			bounds, targetName, err := resolveGuideTarget(ctx, opts, session, command, a, r.observation, kept)
			if err != nil {
				r.err = err
				return r
			}
			if opts.guideDrew != nil {
				opts.guideDrew.Store(true)
			}
			label := guideOverlayLabel(opts, command, a, targetName)
			if _, err := ov.ShowOverlay(ctx, session, OverlayCommand{ActionID: command.ActionID, Verb: OverlayHighlight, Bounds: &bounds, Label: label}); err != nil {
				r.err = err
				return r
			}
			receipt := Receipt{
				ActionID:           command.ActionID,
				Delivery:           "dry_run",
				DispatchedAtMillis: uint64(time.Now().UnixMilli()),
				Verified:           false,
			}
			r.receipt = &receipt
			r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: receipt.Delivery}
			return r
		}
		if !modeDispatches(opts.Mode, session) {
			reason := fmt.Sprintf("mode %s planned %s without OS input", opts.Mode, a.Kind)
			code := string(opts.Mode) + "_no_input"
			if err := opts.OnRecord(Record{Kind: "planned_action", Stage: string(opts.Mode), StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "planner", Epoch: session.Epoch, Reason: reason}); err != nil {
				r.err = err
				return r
			}
			r.receipt = &Receipt{ActionID: a.ActionID, Delivery: "not_sent"}
			r.err = &BrokerError{Code: code, Delivery: "not_sent", Message: reason}
			r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: "not_sent", FailureCode: code, Reason: reason}
			return r
		}
		if err := modeRefusesKind(opts.Mode, session, a.Kind); err != nil {
			r.receipt = &Receipt{ActionID: a.ActionID, Delivery: "not_sent"}
			r.err = err
			r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: "not_sent", FailureCode: err.Code, Reason: err.Message}
			return r
		}
		if a.Effect == "change" {
			if opts.Mode.RequiresForeground() {
				f, ok := opts.Desktop.(Focuser)
				if !ok {
					r.err = errors.New("desktop cannot focus for approval revalidation")
					return r
				}
				if _, err := f.Focus(ctx, session); err != nil {
					r.err = err
					return r
				}
			}
			raw, err := opts.Desktop.Observe(ctx, session)
			if err != nil {
				r.err = err
				return r
			}
			if r.fingerprint, err = r.approval(raw, opts.Privacy, reviewSelector(opts, command)); err != nil {
				r.err = err
				return r
			}
			r.attachSanitizeTiming()
			if r.fingerprint != reviewed {
				r.err = &approvalChanged{}
				return r
			}
			target, index, err := r.resolveStep(ctx, opts, session, raw, command)
			if err != nil {
				r.err = err
				return r
			}
			a.ObservationID = raw.ID
			if target.Visual != nil {
				a.TargetID = target.Visual.TargetID
			} else {
				a.TargetID = target.Node.ID
				targetNode = target.Node
				if actionIsSensitive(opts, command, targetNode) {
					a.Sensitive = true
				}
			}
			if err := opts.OnRecord(Record{Kind: "observation", Stage: "approval_revalidation", StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "automation", Epoch: session.Epoch, Observation: r.observation, RecoveryID: command.RecoveryID, StrategyIndex: index, Target: r.target, NativePath: r.nativePath, LadderOrder: r.ladderOrder}); err != nil {
				r.err = err
				return r
			}
			r.observationRecorded = true
			approval, err := opts.Desktop.Approve(ctx, session, a)
			if err != nil {
				r.err = err
				return r
			}
			a.ApprovalID = approval
		}
		dispatchStart := time.Now()
		receipt, err := opts.Desktop.Act(ctx, session, a)
		receipt = opts.Privacy.SanitizeReceipt(receipt, targetNode)
		if err == nil {
			if receipt.Timings == nil {
				receipt.Timings = &ReceiptTimings{}
			}
			if receipt.Timings.DispatchMillis == nil {
				ms := elapsedUint64Millis(dispatchStart)
				receipt.Timings.DispatchMillis = &ms
			}
		}
		r.err = err
		r.receipt = &receipt
		r.event = workflow.Event{Kind: "receipt", ActionID: command.ActionID, Delivery: receipt.Delivery, Timings: eventTimingsFromReceipt(&receipt)}
		return r
	}
	if command.Refocus && opts.Mode.RequiresForeground() {
		f, ok := opts.Desktop.(Focuser)
		if !ok {
			r.err = errors.New("desktop cannot focus for pre-dispatch recovery")
			return r
		}
		if _, err := f.Focus(ctx, session); err != nil {
			r.err = err
			return r
		}
	}
	// A monotonic reading taken before the call, so the frame is never dated later
	// than it was taken and a wall-clock step cannot stretch or shrink its age.
	// The broker's own frame stamps are wall-clock and are not used.
	capturedAt := time.Now()
	raw, err := opts.Desktop.Observe(ctx, session)
	obsMS := elapsedUint64Millis(capturedAt)
	r.observeMillis = &obsMS
	if err != nil {
		r.err = err
		return r
	}
	if r.fingerprint, err = r.approval(raw, opts.Privacy, reviewSelector(opts, command)); err != nil {
		r.err = err
		return r
	}
	r.attachSanitizeTiming()
	safe := *r.observation
	o := workflow.Observation{ID: raw.ID, Complete: raw.Complete, Reason: raw.TruncatedReason, Target: command.Step.Target}
	autoRecovered := false
	if command.Kind != "observe_after" {
		target, index, err := r.resolveStep(ctx, opts, session, raw, command)
		if err != nil && command.Kind == "observe" && command.RecoveryID == "" {
			recovered, recErr := tryRuntimeAutoRecovery(ctx, opts, session, raw, command, opts.autoTracker)
			if recErr != nil {
				r.err = recErr
				r.inputUnknown = opts.recoveryInput != nil && opts.recoveryInput.Load()
				return r
			}
			if recovered {
				autoRecovered = true
				capturedAt = time.Now()
				raw, err = opts.Desktop.Observe(ctx, session)
				obsMS = elapsedUint64Millis(capturedAt)
				if err != nil {
					r.err = err
					return r
				}
				if r.fingerprint, err = r.approval(raw, opts.Privacy, reviewSelector(opts, command)); err != nil {
					r.err = err
					return r
				}
				r.attachSanitizeTiming()
				o = workflow.Observation{ID: raw.ID, Complete: raw.Complete, Reason: raw.TruncatedReason, Target: command.Step.Target}
				target, index, err = r.resolveStep(ctx, opts, session, raw, command)
			}
		}
		safe = *r.observation
		if err != nil {
			reason, matches, handled := ExplainResolve(err, command.Selector.Primary(), raw)
			if !handled {
				r.err = err
				return r
			}
			o.Matches = matches
			o.Reason = reason
			// Exists-predicate recoveries can match an unresolved step target.
			o.Value = workflow.Value{Type: "string"}
		} else {
			o.Matches = 1
			o.StrategyIndex, o.LadderRung = index, r.ladderRung(index)
			if target.Visual != nil {
				visual, err := publicVisualMatch(safe, *target.Visual)
				if err != nil {
					r.err = err
					return r
				}
				o.Visual = &visual
				o.TargetID = target.Visual.TargetID
				o.Actionable = true
				r.event = workflow.Event{Kind: "observed", ActionID: command.ActionID, Observation: o, Timings: eventTimingsFromObservation(r.observation, r.observeMillis)}
				return r
			}
			node := *target.Node
			o.TargetID = node.ID
			o.Actionable = node.Enabled
			o.Value, err = observedValue(opts, outputs, command, safe, node)
			if err != nil {
				r.err = err
				return r
			}
		}
	}
	r.event = workflow.Event{Kind: "observed", ActionID: command.ActionID, Observation: o, Timings: eventTimingsFromObservation(r.observation, r.observeMillis)}
	// Offered to the run loop, which keeps it only if it is not the first frame
	// taken since the last dispatch (see the result handler). It cannot see a
	// dispatch made inside this step, so a frame that follows one is not offered.
	if raw.Complete && !autoRecovered {
		r.retain = &retainedObservation{safe: ownedObservation(safe), semantic: r.semantic, takeover: r.takeoverFingerprint, at: capturedAt}
	}
	return r
}

// observedNode finds the action's target in the observation that chose it, when
// this run still holds that one.
func observedNode(a Action, observed *Observation, kept *retainedObservation) *Node {
	if observed == nil && kept != nil {
		observed = &kept.safe
	}
	if observed == nil || a.TargetID == "" || observed.ID != a.ObservationID {
		return nil
	}
	i := slices.IndexFunc(observed.Nodes, func(n Node) bool { return n.ID == a.TargetID })
	if i < 0 {
		return nil
	}
	return &observed.Nodes[i]
}

func actionIsSensitive(opts RunOptions, command workflow.Command, target *Node) bool {
	if target != nil && opts.Privacy.protects(*target) {
		return true
	}
	if opts.Program != nil && command.Step.Input.Source == "input" {
		for _, p := range opts.Program.Capability().Parameters {
			if p.Name == command.Step.Input.Key && p.Sensitive {
				return true
			}
		}
	}
	for _, rung := range command.Selector.Ladder() {
		probe := Node{Role: rung.Role, Name: rung.Name}
		if len(rung.NativePath) > 0 {
			probe.Handle = OSPathHandle(rung.NativePath...)
		}
		if rung.Identifier != "" {
			id := rung.Identifier
			probe.Identifier = &id
		}
		if (probe.Role != "" || probe.Name != "" || probe.Identifier != nil || len(rung.NativePath) > 0) && opts.Privacy.sensitive(probe) {
			return true
		}
	}
	return false
}

// failedScriptDelivery is failedDelivery for a script step. The step's read label
// counts only if the gate would have run it unasked; otherwise nothing says that a
// script which failed changed nothing first.
func failedScriptDelivery(step workflow.Step, rec ScriptRecord) string {
	if rec.Executed && rec.SafetyRule != "" {
		return "unknown"
	}
	return failedDelivery(step, rec.Executed)
}

func performCheckScript(ctx context.Context, opts RunOptions, session Session, command workflow.Command) workResult {
	r := workResult{epoch: session.Epoch, command: command}
	rule, reason := "", ""
	if opts.ScriptRunner == nil {
		rule, reason = "script_runner.unconfigured", "host-plane script runner is not configured"
	} else if refused := modeRefusesHostStep(opts.Mode, command.Step.Kind); refused != nil {
		rule, reason = "mode."+refused.Code, refused.Message
	}
	if rule != "" {
		rec := ScriptRecord{
			Kind:           command.Step.Kind,
			Effect:         command.Step.Effect,
			Root:           command.Step.Root,
			Origin:         command.Step.Origin,
			Decision:       string(SafetyDeny),
			PolicyRule:     rule,
			PolicySeverity: "hard",
			Reason:         reason,
		}
		if err := opts.OnRecord(Record{Kind: "script_decision", Stage: "check_script", StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "automation", Epoch: session.Epoch, Script: &rec, Reason: rec.Reason}); err != nil {
			r.err = err
			return r
		}
		r.event = workflow.Event{Kind: "script_denied", ActionID: command.ActionID, FailureCode: string(workflow.FailurePolicyDenied), Reason: rec.Reason}
		return r
	}
	decision, rec := opts.ScriptRunner.Check(ctx, command.Step, opts.Privacy)
	if err := opts.OnRecord(Record{Kind: "script_decision", Stage: "check_script", StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "automation", Epoch: session.Epoch, Script: &rec, Reason: rec.Reason}); err != nil {
		r.err = err
		return r
	}
	switch decision {
	case SafetyDeny:
		r.event = workflow.Event{Kind: "script_denied", ActionID: command.ActionID, FailureCode: string(workflow.FailurePolicyDenied), Reason: rec.Reason}
	case SafetyConfirm:
		r.event = workflow.Event{
			Kind:        "script_checked",
			ActionID:    command.ActionID,
			Delivery:    "needs_approval",
			Observation: workflow.Observation{ID: rec.DecisionID, Complete: true, Actionable: true, Reason: rec.Reason},
			Reason:      rec.Reason,
		}
	case SafetyAllow:
		r.event = workflow.Event{
			Kind:        "script_checked",
			ActionID:    command.ActionID,
			Delivery:    "allow",
			Observation: workflow.Observation{ID: rec.DecisionID, Complete: true, Actionable: true},
		}
	default:
		r.event = workflow.Event{Kind: "script_denied", ActionID: command.ActionID, FailureCode: string(workflow.FailurePolicyDenied), Reason: "unrecognized safety gate decision"}
	}
	return r
}

func performRunScript(ctx context.Context, opts RunOptions, session Session, command workflow.Command) workResult {
	r := workResult{epoch: session.Epoch, command: command}
	if opts.ScriptRunner == nil {
		r.event = workflow.Event{Kind: "script_denied", ActionID: command.ActionID, FailureCode: string(workflow.FailurePolicyDenied), Reason: "host-plane script runner is not configured"}
		return r
	}
	if refused := modeRefusesHostStep(opts.Mode, command.Step.Kind); refused != nil {
		r.event = workflow.Event{Kind: "script_denied", ActionID: command.ActionID, FailureCode: string(workflow.FailurePolicyDenied), Reason: refused.Message}
		return r
	}
	if modeHoldsHostStep(opts.Mode) {
		// check_script has judged it already; that is all a preview does.
		return planHostStep(opts, session, command)
	}
	rec, err := opts.ScriptRunner.Execute(ctx, command.Step, opts.Privacy)
	if recordErr := opts.OnRecord(Record{Kind: "script_result", Stage: "run_script", StepKind: command.Step.Kind, ActionID: command.ActionID, Actor: "automation", Epoch: session.Epoch, Script: &rec, Reason: rec.Reason}); recordErr != nil {
		// The journal is what failed, not the script. A run that cannot write
		// down what it did must not report that it did nothing.
		if rec.Executed {
			r.receipt = &Receipt{ActionID: command.ActionID, Delivery: "unknown"}
		}
		r.err = recordErr
		return r
	}
	if err != nil {
		if rec.Decision == string(SafetyDeny) {
			r.event = workflow.Event{Kind: "script_denied", ActionID: command.ActionID, FailureCode: string(workflow.FailurePolicyDenied), Reason: rec.Reason}
			return r
		}
		r.event = workflow.Event{Kind: "script_failed", ActionID: command.ActionID, Delivery: failedScriptDelivery(command.Step, rec), FailureCode: string(workflow.FailureScriptFailed), Reason: rec.Reason}
		if rec.Executed {
			took := uint64(max(rec.DurationMillis, 0))
			r.event.Timings = &workflow.EventTimings{DispatchMillis: &took}
		}
		return r
	}
	// The script's own duration, without the second policy check Execute makes.
	took := uint64(max(rec.DurationMillis, 0))
	timings := &workflow.EventTimings{DispatchMillis: &took}
	value := workflow.Value{}
	if command.Step.Output != "" {
		if rec.StdoutTruncated {
			r.event = workflow.Event{Kind: "script_failed", ActionID: command.ActionID, Delivery: failedScriptDelivery(command.Step, rec), Timings: timings, FailureCode: string(workflow.FailureScriptFailed), Reason: "script output exceeds the size limit, so the step's output would be a part of it"}
			return r
		}
		// The final line ending belongs to the program's printing, not to the
		// value it printed; a shell's $(...) drops it for the same reason.
		value = workflow.Value{Type: "string", Text: strings.TrimRight(rec.Stdout, "\r\n")}
	}
	r.event = workflow.Event{
		Kind:     "script_completed",
		Timings:  timings,
		ActionID: command.ActionID,
		Delivery: "sent",
		Observation: workflow.Observation{
			ID:       command.ActionID + ":result",
			Complete: true,
			Value:    value,
		},
	}
	return r
}

func ParseValue(text, typ, currency string) (workflow.Value, error) {
	s := strings.TrimSpace(text)
	v := workflow.Value{Type: typ, Currency: currency}
	switch typ {
	case "string":
		v.Text = text
	case "integer":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return v, errors.New("observed integer is invalid")
		}
		v.Integer = n
	case "boolean":
		b, err := strconv.ParseBool(s)
		if err != nil {
			return v, errors.New("observed boolean is invalid")
		}
		v.Boolean = b
	case "money":
		n, err := parseMinorUnits(s, currency)
		if err != nil {
			return v, err
		}
		v.Integer = n
	default:
		return v, fmt.Errorf("unsupported output type %q", typ)
	}
	return v, v.Validate()
}

func parseMinorUnits(s, currency string) (int64, error) {
	if currency != "" && strings.HasSuffix(s, " "+currency) {
		s = strings.TrimSpace(strings.TrimSuffix(s, " "+currency))
	}
	negative := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	if strings.HasPrefix(s, "$") {
		if currency != "USD" {
			return 0, errors.New("dollar symbol requires USD")
		}
		s = strings.TrimPrefix(s, "$")
	}
	if !negative && strings.HasPrefix(s, "-") {
		negative = true
		s = strings.TrimPrefix(s, "-")
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 || parts[0] == "" {
		return 0, errors.New("invalid money")
	}
	groups := strings.Split(parts[0], ",")
	digits := func(s string) bool {
		if s == "" {
			return false
		}
		for _, r := range s {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	for i, g := range groups {
		if !digits(g) || (len(groups) > 1 && ((i == 0 && len(g) > 3) || (i > 0 && len(g) != 3))) {
			return 0, errors.New("invalid grouped money")
		}
	}
	whole, err := strconv.ParseUint(strings.Join(groups, ""), 10, 64)
	if err != nil {
		return 0, errors.New("money outside bounds")
	}
	var fraction uint64
	if len(parts) == 2 {
		if len(parts[1]) != 2 || !digits(parts[1]) {
			return 0, errors.New("money requires two fractional digits")
		}
		fraction = uint64(parts[1][0]-'0')*10 + uint64(parts[1][1]-'0')
	}
	limit := uint64(math.MaxInt64)
	if negative {
		limit++
	}
	if whole > limit/100 || whole*100 > limit-fraction {
		return 0, errors.New("money outside bounds")
	}
	minor := whole*100 + fraction
	if negative {
		if minor == uint64(math.MaxInt64)+1 {
			return math.MinInt64, nil
		}
		return -int64(minor), nil
	}
	return int64(minor), nil
}

func resolveGuideTarget(ctx context.Context, opts RunOptions, session Session, command workflow.Command, a Action, obs *Observation, kept *retainedObservation) (Bounds, string, error) {
	findNode := func(o *Observation) (Bounds, string, bool) {
		if o == nil || a.TargetID == "" {
			return Bounds{}, "", false
		}
		for _, n := range o.Nodes {
			if n.ID == a.TargetID && n.Bounds != nil && n.Bounds.Width > 0 && n.Bounds.Height > 0 {
				return *n.Bounds, n.Name, true
			}
		}
		return Bounds{}, "", false
	}
	if b, name, ok := findNode(obs); ok {
		return b, name, nil
	}
	if kept != nil {
		if b, name, ok := findNode(&kept.safe); ok && kept.safe.ID == a.ObservationID {
			return b, name, nil
		}
	}
	raw, err := opts.Desktop.Observe(ctx, session)
	if err != nil {
		return Bounds{}, "", err
	}
	target, _, _, err := resolveLadderWithHints(ctx, opts.Desktop, session, raw, opts.Privacy, command.Step.Target, command.Selector, command.Step, opts.Hints)
	if err != nil {
		return Bounds{}, "", err
	}
	if target.Visual != nil {
		sb := target.Visual.ScreenBounds
		if sb.Width > 0 && sb.Height > 0 {
			return Bounds{X: sb.X, Y: sb.Y, Width: sb.Width, Height: sb.Height}, command.Step.Target, nil
		}
	}
	if target.Node != nil {
		if target.Node.Bounds != nil && target.Node.Bounds.Width > 0 && target.Node.Bounds.Height > 0 {
			return *target.Node.Bounds, target.Node.Name, nil
		}
		if b, ok := raw.Surface.EffectiveBounds(); ok && b.Width > 0 && b.Height > 0 {
			return b, target.Node.Name, nil
		}
	}
	return Bounds{}, "", errors.New("guide overlay target has no valid bounds")
}

func guideOverlayLabel(opts RunOptions, command workflow.Command, a Action, targetName string) string {
	target := strings.TrimSpace(targetName)
	if target == "" {
		target = strings.TrimSpace(command.Step.Target)
	}
	if target == "" {
		target = "target"
	}
	sensitiveInput := a.Sensitive
	if opts.Program != nil && command.Step.Input.Source == "input" {
		for _, p := range opts.Program.Capability().Parameters {
			if p.Name == command.Step.Input.Key && p.Sensitive {
				sensitiveInput = true
				break
			}
		}
	}
	var label string
	switch a.Kind {
	case "click", "press", "double_click":
		label = fmt.Sprintf("Click %s", target)
	case "type_text", "set_value":
		if sensitiveInput {
			label = fmt.Sprintf("Enter %s in %s", redactedText, target)
		} else if a.Text != nil {
			label = fmt.Sprintf("Enter %q in %s", *a.Text, target)
		} else {
			label = fmt.Sprintf("Enter value in %s", target)
		}
	case "scroll":
		if a.ScrollY != nil {
			label = fmt.Sprintf("Scroll %s (%d)", target, *a.ScrollY)
		} else {
			label = fmt.Sprintf("Scroll %s", target)
		}
	case "key_chord":
		label = fmt.Sprintf("Press %s in %s", strings.Join(append(slices.Clone(a.Modifiers), a.Key), "+"), target)
	default:
		label = fmt.Sprintf("%s %s", a.Kind, target)
	}
	label = opts.Privacy.Scrub(label)
	const maxOverlayLabelBytes = 256
	if len(label) > maxOverlayLabelBytes {
		runes := []rune(label)
		for len(string(runes)) > maxOverlayLabelBytes {
			runes = runes[:len(runes)-1]
		}
		label = string(runes)
	}
	return label
}
