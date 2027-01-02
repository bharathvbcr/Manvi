package serve

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// ManagedSession is one provider connection, never an external terminal.
type ManagedSession interface {
	PID() int
	Initialize(context.Context) error
	Effective() codingagent.Effective
	StartTurn(context.Context, string) error
	// ContinueTurn sends a follow-up message on the same session after a turn
	// completed. A refusal (codingagent.ContinueRefused) wrote nothing; any
	// other error means a frame may have gone and is never retried. A provider
	// without the mechanism refuses with codingagent.ErrContinueUnsupported.
	ContinueTurn(context.Context, string) error
	// Done is closed once the provider process has exited and been reaped,
	// whatever ended it. A run parked between turns reads nothing from the
	// provider, so this is the only way it learns the process is gone. A session
	// that owns no process returns a channel that is never closed (or nil).
	Done() <-chan struct{}
	Next(context.Context) (codingagent.Event, error)
	ValidateResponse(codingagent.Request, codingagent.Response) error
	Respond(context.Context, codingagent.Request, codingagent.Response) error
	Close() (codingagent.Exit, error)
}

// ManagedFactory returns a spawned, uninitialized session on success. On error
// it owns startup cleanup; the runner never dereferences an error result or
// interprets an ordinary error as proof that the provider did not start.
type ManagedFactory func(context.Context, codingagent.Options) (ManagedSession, error)

// ManagedServers gives the servers a session of provider working in cwd is
// started with. It is asked before the attempt is claimed, so that an error from
// it leaves the saved attempt and its follow-up as they were. A nil list leaves
// the choice to the factory; an empty one means none.
type ManagedServers func(ctx context.Context, provider, mode, cwd string) ([]codingagent.McpServer, error)

// SetSessionServers is called once, before the runner is used.
func (r *ManagedRunner) SetSessionServers(servers ManagedServers) {
	r.servers = servers
}

// MaxManagedSessions bounds the provider processes one runner holds at once.
// How many agents run concurrently is the user's choice, enforced where every
// attempt is admitted: the task store's runs.prepare, which a host passes the
// user's limit. A run reaches this runner only after the store admitted it,
// so this is a resource ceiling, not a second product limit, and it equals
// dc-store's MAX_ACTIVE_RUNS_CEILING so it can never refuse what the store
// let through. It was a fixed 2, which refused a third session the store and
// the host had both already accepted.
const MaxManagedSessions = 64

// managedStore is the part of the task store a managed run speaks to. It is
// *store.Client in production; a test wraps it to hold one call, so it can show
// what is and is not blocked behind that call.
type managedStore interface {
	Workbench(ctx context.Context, method string, input json.RawMessage) (json.RawMessage, error)
	CreateDecision(ctx context.Context, request store.DecisionRequest) (json.RawMessage, error)
	ClaimDecision(ctx context.Context, request store.DecisionRequest, requestID string, revision int64) (json.RawMessage, error)
}

type ManagedRunner struct {
	client      managedStore
	factory     ManagedFactory
	servers     ManagedServers
	failureText func(error) string
	mu          sync.Mutex
	jobs        map[string]*managedJob
	// follows is armed follow-ups keyed by the run that queued them. The record
	// is process memory: when this sidecar exits, a message that was not yet
	// launched is gone. taken is set when a later attempt's factory starts, so
	// two polls cannot launch two processes; a failure before that factory
	// leaves the record so the host can retry.
	follows map[string]*armedFollow
	// history retains compact post-run receipts (bounded LRU + TTL) once jobs
	// finish or are swept from r.jobs, without keeping job.output, callbacks,
	// or provider references. Guarded by mu.
	history      map[string]*runHistoryEntry
	historyOrder *list.List
	closed       bool
	// harness resolves the harness an attempt names; nil until SetHarness.
	harness *HarnessResolver
	// checkoutMu makes the conflict check on a checkout and the attempt's
	// registration on it one step; see enterCheckout. Taken before mu and before
	// any job's mu.
	checkoutMu sync.Mutex
	// readers are the verification and scan jobs holding a checkout to read its
	// diff, each a lease from Lease; guarded by checkoutMu. A harness attempt is
	// refused on a checkout a reader holds, and a reader is refused on a checkout
	// a harness attempt has taken, so the block is never in a diff being read.
	readers []*checkoutReader
	// blocked is the checkouts whose harness block no live run holds and that
	// has not been taken out, each with why; guarded by mu. See blockedCheckout.
	blocked []*blockedCheckout
	// reapStop ends the background reapers of held checkouts when the runner
	// closes; made when the first hold is taken, closed once by Close.
	reapStop chan struct{}
	stopOnce sync.Once
	// budgetKey and requireBudget configure signed capability budget envelope
	// verification on Prepare. When budgetKey is set or WAYLODE_BUDGET_KEY_PATH
	// is configured, Prepare fails closed on missing/invalid/exhausted envelopes.
	budgetKey        *[32]byte
	requireBudget    bool
	creditAuthorizer func() RelayCreditAuthorizer
	now              func() time.Time
	// pool enforces aggregate dollar budgets across grouped managed and Mavi runs.
	pool *BudgetPool
	// steward senses host CPU, memory, swap, and disk pressure, surfaces active
	// directives in telemetry, and gates new session launches during severe load.
	steward *HostResourceSteward
	// maviSessions tracks local interactive Mavi sessions hosted behind the
	// same progress-aware supervisor; guarded by mu.
	maviSessions map[string]*maviSessionEntry
	// maviEvictTimer fires at the earliest finished Mavi session's TTL
	// deadline so finished ring buffers are reclaimed without waiting for
	// another MaviStart; stopped in Close; guarded by mu.
	maviEvictTimer *time.Timer
	// maviFinishedTTL overrides the default maviFinishedTTL in tests when > 0.
	maviFinishedTTL time.Duration
	// memguard is the optional Unix socket client for memguard telemetry and
	// pre-termination coordination; guarded by mu.
	memguard *MemguardClient
	// forgeStatus reads cached Forge availability without blocking on SSH;
	// defaults to ReadCachedForgeStatus when nil; guarded by mu.
	forgeStatus func() ForgeStatus
	// forgeRefresher keeps ~/.cache/forge-route/status.json warm in the
	// background when MANVI_FORGE_OFFLOAD is enabled; stopped in Close;
	// guarded by mu.
	forgeRefresher *ForgeStatusRefresher
	// stateDir, shimDir, shimProgram, shimEnabled, and shimLauncher configure
	// per-run supervisor shims and on-disk run-state manifests for crash/upgrade
	// adoption; guarded by mu.
	stateDir     string
	shimDir      string
	shimProgram  string
	shimEnabled  bool
	shimLauncher shimLauncherFunc
}

// StartForgeStatusRefresher starts (or replaces) the runner's opt-in
// background Forge status cache refresher. It is a no-op if the runner is
// closed or if Forge offload is not enabled.
func (r *ManagedRunner) StartForgeStatusRefresher(cfg ForgeRefresherConfig) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	prev := r.forgeRefresher
	r.forgeRefresher = nil
	r.mu.Unlock()
	prev.Stop()

	next := StartForgeStatusRefresher(cfg)
	if next == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		next.Stop()
		return
	}
	prev2 := r.forgeRefresher
	r.forgeRefresher = next
	r.mu.Unlock()
	prev2.Stop()
}

// SetForgeStatusReader overrides how ManagedRunner reads cached Forge
// availability during pressure admission (for deterministic testing).
func (r *ManagedRunner) SetForgeStatusReader(fn func() ForgeStatus) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.forgeStatus = fn
	steward := r.steward
	r.mu.Unlock()
	if steward != nil {
		steward.SetForgeStatusSource(fn)
	}
}

// SetMemguardClient attaches an optional memguard socket client to the runner.
// Passing nil detaches any previously attached client without closing it.
func (r *ManagedRunner) SetMemguardClient(c *MemguardClient) {
	r.mu.Lock()
	r.memguard = c
	r.mu.Unlock()
	if c != nil {
		c.SetPreTerminateHandler(r.handleMemguardPreTerminate)
	}
}

// memguardAdmission refuses a new managed run with a retryable E_BUSY while an
// attached memguard reports warning or critical pressure or hot swap. It runs
// beside HostResourceSteward's severe-tier gate, not instead of it: warning
// pressure and swap_hot are an immediate refusal here, while the steward only
// reaches severe after its hysteresis.
func (r *ManagedRunner) memguardAdmission() *Error {
	return r.memguardAdmissionFor(AdmissionOpLaunch)
}

func (r *ManagedRunner) memguardAdmissionFor(op AdmissionOperation) *Error {
	r.mu.Lock()
	mg := r.memguard
	forgeReader := r.forgeStatus
	refresher := r.forgeRefresher
	nowFn := r.now
	r.mu.Unlock()
	if mg == nil {
		return nil
	}
	// Forge-aware admission relaxes this gate, so it takes its own opt-in on
	// top of offload itself; with offload alone the gate is exactly main's.
	if !ForgeOffloadEnabled() || !ForgePressureAdmitEnabled() {
		return mg.AdmissionErrorFor(op)
	}
	var st ForgeStatus
	if forgeReader != nil {
		st = forgeReader()
	} else {
		now := time.Now()
		if nowFn != nil {
			now = nowFn()
		}
		st = ReadCachedForgeStatus("", now, defaultForgeCacheMaxAge)
	}
	err := mg.AdmissionErrorWithForgeFor(op, st.Available, st.Reason)
	if err != nil && refresher != nil && !st.Available && (st.StaleOrMissing || st.CachedError) {
		lvl, swapHot, connected := mg.PressureState()
		if connected && lvl < memguardPressureCritical && (lvl >= memguardPressureWarning || swapHot) {
			refresher.TriggerNow()
		}
	}
	return err
}

func (r *ManagedRunner) memguardRegister(jobID string, pgid int) {
	if pgid <= 0 {
		return
	}
	r.mu.Lock()
	mg := r.memguard
	r.mu.Unlock()
	if mg != nil {
		mg.Register(jobID, pgid, memguardDefaultDrain)
	}
}

func (r *ManagedRunner) memguardUnregister(jobID string, pgid int) {
	r.mu.Lock()
	mg := r.memguard
	r.mu.Unlock()
	if mg != nil {
		mg.Unregister(jobID, pgid)
	}
}

// jobChildPGID records a child process group the job's worker started
// (active) or reaped, and registers or unregisters it with memguard. A start
// reported after the job's final sweep is dropped: registering it then would
// leave memguard holding a group number no unregister will ever clear, which a
// later, unrelated process group could reuse.
func (r *ManagedRunner) jobChildPGID(job *managedJob, pgid int, active bool) {
	if job == nil || pgid <= 0 {
		return
	}
	job.mu.Lock()
	if active && job.memguardSwept {
		job.mu.Unlock()
		return
	}
	if active {
		if job.childPGIDs == nil {
			job.childPGIDs = make(map[int]struct{})
		}
		job.childPGIDs[pgid] = struct{}{}
	} else {
		delete(job.childPGIDs, pgid)
	}
	job.mu.Unlock()
	if active {
		r.memguardRegister(job.id, pgid)
	} else {
		r.memguardUnregister(job.id, pgid)
	}
}

func (r *ManagedRunner) memguardUnregisterJob(job *managedJob, workerPGID int) {
	if job == nil {
		return
	}
	job.mu.Lock()
	job.memguardSwept = true
	var childPGIDs []int
	if len(job.childPGIDs) > 0 {
		childPGIDs = make([]int, 0, len(job.childPGIDs))
		for pgid := range job.childPGIDs {
			childPGIDs = append(childPGIDs, pgid)
		}
		clear(job.childPGIDs)
	}
	job.mu.Unlock()

	r.memguardUnregister(job.id, workerPGID)
	for _, pgid := range childPGIDs {
		r.memguardUnregister(job.id, pgid)
	}
}

func (r *ManagedRunner) handleMemguardPreTerminate(ev MemguardPreTerminate) {
	r.mu.Lock()
	mg := r.memguard
	var job *managedJob
	if ev.JobID != "" {
		job = r.jobs[ev.JobID]
	}
	if job == nil && ev.PGID > 0 {
		for _, candidate := range r.jobs {
			candidate.mu.Lock()
			pid := 0
			if candidate.provider != nil {
				pid = candidate.provider.PID()
			}
			_, childMatch := candidate.childPGIDs[ev.PGID]
			candidate.mu.Unlock()
			if pid == ev.PGID || childMatch {
				job = candidate
				break
			}
		}
	}
	r.mu.Unlock()
	if job == nil {
		return
	}
	select {
	case <-job.done:
		return
	default:
	}
	reason := fmt.Errorf("cancelled due to host memory pressure (%s): memguard pre-termination notice for pgid %d (drain %dms)", ev.Reason, ev.PGID, ev.DrainMS)
	job.mu.Lock()
	if job.cancelReason == nil {
		job.cancelReason = reason
	}
	job.mu.Unlock()
	if mg != nil {
		mg.logf("cancelling managed run %s (pgid %d): %v", job.id, ev.PGID, reason)
	}
	job.cancel()
}

func (r *ManagedRunner) budgetPool() *BudgetPool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pool == nil {
		r.pool = NewBudgetPool()
	}
	return r.pool
}

// ResourceSteward returns the host resource steward attached to this runner.
func (r *ManagedRunner) ResourceSteward() *HostResourceSteward {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.steward
}

// SetResourceSteward replaces the runner's host resource steward (for example,
// to share one steward with serve.Server or inject a deterministic sampler in
// tests). Passing nil disables host resource gating and telemetry on this runner.
func (r *ManagedRunner) SetResourceSteward(steward *HostResourceSteward) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.steward = steward
	forgeFn := r.forgeStatus
	r.mu.Unlock()
	if steward != nil && forgeFn != nil {
		steward.SetForgeStatusSource(forgeFn)
	}
}

func (r *ManagedRunner) checkResourceAdmission() *Error {
	return r.checkResourceAdmissionFor(AdmissionOpLaunch)
}

func (r *ManagedRunner) checkResourceAdmissionFor(op AdmissionOperation) *Error {
	return r.ResourceSteward().CheckAdmissionFor(op)
}

// checkPressureAdmission enforces the unified Forge-aware Mac pressure
// admission gate across managed launches, continuations, and Mavi sessions.
// It never runs synchronous SSH probes and must be called without holding job.mu.
func (r *ManagedRunner) checkPressureAdmission() *Error {
	return r.checkPressureAdmissionFor(AdmissionOpLaunch)
}

func (r *ManagedRunner) checkPressureAdmissionFor(op AdmissionOperation) *Error {
	if err := r.memguardAdmissionFor(op); err != nil {
		return err
	}
	return r.checkResourceAdmissionFor(op)
}

type managedRun struct {
	ID             string `json:"id"`
	Revision       int64  `json:"revision"`
	Kind           string `json:"kind"`
	State          string `json:"state"`
	Provider       string `json:"provider"`
	Mode           string `json:"permission_mode"`
	Bypass         bool   `json:"bypass_acknowledged"`
	Cwd            string `json:"cwd"`
	Owner          string `json:"owner_id"`
	Session        string `json:"session_id"`
	SourceRevision int64  `json:"source_revision"`
	Brief          struct {
		Markdown string `json:"markdown"`
	} `json:"brief"`
	Thread        string  `json:"provider_thread_id"`
	Turn          *string `json:"provider_turn_id"`
	ProviderState string  `json:"provider_state"`
	Configuration string  `json:"effective_configuration"`
}
type managedJob struct {
	// activateMu serialises Activate for this run, so a retry waits for the first
	// call and gets its receipt. It is held across Activate's store round trips;
	// mu, which the serve read loop takes for follow, never is. Taken before mu.
	activateMu         sync.Mutex
	mu                 sync.Mutex
	id, owner, session string
	preparation        generationRequest
	// harnessRef is the harness the host asked this attempt to carry, zero for
	// none. harnessDigest is the digest of the spec it resolved to, harnessFile
	// the instruction file its block was written to, and materialised what takes
	// the block out again; all four are set before the provider exists.
	harnessRef    ManagedHarness
	harnessDigest string
	harnessFile   string
	materialised  *harnessMaterialisation
	// budgetEnvelope is the caller's verified envelope token and childEnvelope
	// is the strictly attenuated child envelope injected into the provider env.
	budgetEnvelope string
	childEnvelope  string
	// gitHooksPath is the optional host-materialized hooks shim directory
	// injected into the child process via GIT_CONFIG_COUNT (core.hooksPath).
	gitHooksPath string
	// revisableHold is set by the finish of a run that ended through the run's own
	// Close, so that a hold it takes may later revise the run (see reviseHeldRun).
	// A run abandoned before it was active is recorded unresolved whatever Close
	// says, and keeps that.
	revisableHold bool
	// checkout is the resolved directory this attempt runs in and checkoutInfo
	// the directory itself, which is what checkouts are compared by (see
	// sameCheckout); wantsHarness is whether it asked for a harness, and recovery
	// what Prepare found and cleared there before anything else (see
	// enterCheckout).
	checkout     string
	checkoutInfo os.FileInfo
	wantsHarness bool
	recovery     string
	// ctx is the job's lifetime and cancel ends it: Stop, Close and the
	// two-hour bound all act through it. Every provider call derives from it,
	// so a session that owns no process still ends when the job does.
	ctx          context.Context
	cancel       context.CancelFunc
	cancelReason error
	ready, done  chan struct{}
	initDone     chan struct{}
	provider     ManagedSession
	childPGIDs   map[int]struct{}
	// memguardSwept is set by memguardUnregisterJob; child groups reported
	// after it are not registered.
	memguardSwept   bool
	configuration   string
	phase           string
	err             error
	activated       bool
	activation      json.RawMessage
	readyActivation json.RawMessage
	callbacks       map[string]*managedCallback
	// unanswered is set when a request of an inspect run was denied because
	// nobody decided it, and cleared when a person's decision is delivered. Only
	// the run's own drive loop touches it.
	unanswered bool
	output     strings.Builder
	truncated  bool
	// tools is the latest snapshot of each provider tool call, replaced by id.
	// It is not appended to output until a protocol write, so the text the turn
	// is still producing stays text. wake is a buffered hint that a decision
	// was saved; a nil channel means nobody is listening and a nudge is a no-op.
	tools []codingagent.Tool
	wake  chan struct{}
	// pending is set by Wake and cleared when decisions() runs, so a hint that
	// arrives in the same moment as a provider frame is still applied.
	pending atomic.Bool
	// followSet is one message queued while this run is still going. It is
	// read once, after finish releases the checkout. providerName, cwd and mode
	// are copied from the saved attempt so the next attempt can be checked
	// against them. parentID, when set, is the run whose armed follow-up this
	// attempt continues, and turnText is that message.
	followSet     bool
	followMessage string
	followUnkept  bool
	providerName  string
	cwd, mode     string
	parentID      string
	followThread  string
	turnText      string
	settled       bool
	// maxContinue is the follow-up turns this run was prepared to take after its
	// first, and cont their state; both are zero/nil for a run that takes one
	// turn, which is every run unless the host asked. cont is guarded by mu.
	maxContinue int
	cont        *continuation
	// Supervisor caps and budget-pool membership configured at Prepare time.
	maxTurns     int
	maxBudgetUSD float64
	stallLimit   int
	budgetGroup  string
	supervisor   *supervisedSession
	// isolation is the requested effective isolation policy passed at Prepare
	// time; effectiveIsolation is the verified receipt returned in ManagedPrepared.
	isolation          *sandbox.IsolationPolicy
	effectiveIsolation *sandbox.EffectiveIsolation
	// streamEvents holds a bounded ring of live turn events for cursor-based
	// work.runs.managed.follow streaming; guarded by mu.
	streamSeq    int64
	streamEvents []ManagedStreamEvent
	streamNotify chan struct{}
	// Per-run supervisor shim and process-identity metadata; guarded by mu
	// (except detached which is atomic so drive/abandon observe it lock-free).
	processID    int
	processStart string
	shimSocket   string
	shimPID      int
	shimStart    string
	threadID     string
	turnID       string
	lastSeq      uint64
	detached     atomic.Bool
}

const (
	maxManagedStreamEvents = 512
	defaultFollowWaitMS    = 25
	maxFollowWaitMS        = 250
)

// ManagedStreamRequest is a wire-safe projection of a pending codingagent.Request
// emitted over cursor-based work.runs.managed.follow streaming.
type ManagedStreamRequest struct {
	ID         string                 `json:"id"`
	DecisionID string                 `json:"decision_id,omitempty"`
	ThreadID   string                 `json:"thread_id,omitempty"`
	TurnID     string                 `json:"turn_id,omitempty"`
	Kind       string                 `json:"kind"`
	Payload    string                 `json:"payload"`
	Digest     string                 `json:"digest,omitempty"`
	Questions  []codingagent.Question `json:"questions,omitempty"`
}

// ManagedStreamEvent is one live delta or lifecycle event from a managed run,
// delivered additively by work.runs.managed.follow when after_seq is supplied.
type ManagedStreamEvent struct {
	Seq              int64                 `json:"seq"`
	TurnID           string                `json:"turn_id,omitempty"`
	Text             string                `json:"text,omitempty"`
	Status           string                `json:"status,omitempty"`
	ResolvedID       string                `json:"resolved_id,omitempty"`
	CancelledID      string                `json:"cancelled_id,omitempty"`
	Tools            []codingagent.Tool    `json:"tools,omitempty"`
	Request          *ManagedStreamRequest `json:"request,omitempty"`
	CostUSD          float64               `json:"cost_usd,omitempty"`
	TruncatedBySteps bool                  `json:"truncated_by_steps,omitempty"`
}

func (j *managedJob) pushStreamEvent(ev ManagedStreamEvent) {
	j.mu.Lock()
	j.streamSeq++
	ev.Seq = j.streamSeq
	j.streamEvents = append(j.streamEvents, ev)
	if len(j.streamEvents) > maxManagedStreamEvents {
		j.streamEvents = j.streamEvents[len(j.streamEvents)-maxManagedStreamEvents:]
	}
	ch := j.streamNotify
	j.streamNotify = make(chan struct{})
	j.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (j *managedJob) notifyStream() {
	j.mu.Lock()
	ch := j.streamNotify
	j.streamNotify = make(chan struct{})
	j.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

type managedCallback struct {
	request  codingagent.Request
	captured store.DecisionRequest
	// delivered is set once the human's decision was written to the provider.
	// From then on nothing is awaited from a person, so the expiry that guards
	// an unanswered callback no longer applies; the row is already resolved,
	// whether or not the provider ever confirms (Codex does, Claude does not).
	delivered bool
	refused   bool // nobody decided it in time and the run denied it
}
type ManagedPrepared struct {
	ProtocolVersion int    `json:"protocol_version"`
	ID              string `json:"id"`
	Owner           string `json:"owner_id"`
	Session         string `json:"session_id"`
	PID             int    `json:"process_id"`
	Phase           string `json:"phase"`
	// HarnessDigest is the digest of the harness written into the checkout for
	// this attempt, absent when none was asked for. A host records it beside the
	// run; the same digest is in the run's effective configuration.
	HarnessDigest string `json:"harness_digest,omitempty"`
	// HarnessRecovery says that this Prepare took, out of the checkout, a harness
	// block a run that never finished had left, before doing anything else. Absent
	// when there was nothing to take out.
	HarnessRecovery string `json:"harness_recovery,omitempty"`
	// EffectiveIsolation is the resolved containment receipt actually enforced
	// for this prepared managed run.
	EffectiveIsolation *sandbox.EffectiveIsolation `json:"effective_isolation,omitempty"`
}

// ErrHarnessBusy means the checkout is held: a managed run with a harness is
// live on it, or this attempt asks for a harness and another run is. Retryable
// once that run ends.
const ErrHarnessBusy = "E_HARNESS_BUSY"

func harnessBusy(format string, args ...any) *Error {
	return &Error{Code: ErrHarnessBusy, Message: fmt.Sprintf(format, args...), Retryable: true}
}

// checkoutReader is one lease in the checkout table: a job that reads a
// worktree's diff, by what it is, for the refusal that names it.
type checkoutReader struct {
	info os.FileInfo
	path string
	what string
}

// CheckoutLease takes a worktree for a job that reads its diff and returns the
// function that gives it back. The error is a refusal and nothing is held. The
// release is idempotent and safe to call from any goroutine, and a job calls it
// on every way it can end.
type CheckoutLease func(worktree string) (release func(), e *Error)

// Lease is the CheckoutLease for jobs of one kind, named in the refusal a
// harness attempt gets while one is held ("verification", "scan"). A lease is
// refused while a managed harness block may be in the worktree (HarnessBusy), or
// while an attempt that carries a harness has claimed it: its block is about to
// be, or already is, in the diff. The check and the claim are one step under
// checkoutMu, the lock enterCheckout takes for the reverse check, so a reader
// and a harness attempt that arrive together cannot both be admitted.
//
// A reader does not refuse an attempt without a harness: such a run writes the
// agent's own work, which is what is verified.
func (r *ManagedRunner) Lease(what string) CheckoutLease {
	return func(worktree string) (func(), *Error) {
		resolved, info, ok := resolvedCheckout(worktree)
		if !ok {
			return nil, badRoot("%s worktree does not exist or cannot be resolved", what)
		}
		r.checkoutMu.Lock()
		defer r.checkoutMu.Unlock()
		if e := r.HarnessBusy(resolved); e != nil {
			return nil, e
		}
		if e := r.harnessClaim(resolved, info); e != nil {
			return nil, e
		}
		reader := &checkoutReader{info: info, path: resolved, what: what}
		r.readers = append(r.readers, reader)
		var once sync.Once
		return func() {
			once.Do(func() {
				r.checkoutMu.Lock()
				defer r.checkoutMu.Unlock()
				r.readers = slices.DeleteFunc(r.readers, func(held *checkoutReader) bool { return held == reader })
			})
		}, nil
	}
}

// harnessClaim refuses a reader when a live attempt that carries a harness has
// claimed the checkout (enterCheckout) but not yet written its block, which
// HarnessBusy cannot see: it reports blocks written. The block is about to be in
// the diff the reader would take. checkoutMu is held, so no attempt is between
// its check and its claim.
func (r *ManagedRunner) harnessClaim(resolved string, info os.FileInfo) *Error {
	r.mu.Lock()
	jobs := make([]*managedJob, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	for _, j := range jobs {
		select {
		case <-j.done:
			continue
		default:
		}
		j.mu.Lock()
		claimed := j.wantsHarness && checkoutsOverlap(j.checkoutInfo, j.checkout, info, resolved)
		j.mu.Unlock()
		if claimed {
			return harnessBusy("a managed run is preparing a harness on this worktree: its block is about to be in the checkout, so a diff taken now would not be the agent's; try again when the run has ended")
		}
	}
	return nil
}

// enterCheckout is what an attempt does about its checkout before anything else
// touches it, and it does it for every attempt, with a harness or without:
//
//   - one live harness per checkout. An attempt that asks for a harness is
//     refused while any other managed run is live on that checkout, and an
//     attempt that does not is refused while a run with a harness is, because the
//     block is in the instruction file and in the checkout's diff until that run
//     ends, and a second run would read it as repository content and have it in
//     its own diff. Two attempts without a harness share a checkout as they
//     always did. The check and the claim are one step under checkoutMu.
//   - an attempt that asks for a harness is also refused while a verification or
//     scan holds the checkout to read its diff (Lease): the block would be in the
//     diff the verdict is about. The reverse is Lease's refusal.
//   - a block a run left behind (Manvi died mid-run) is taken out, by the same
//     exact-bytes rule as any restore, and reported in the prepare result. A block
//     the agent edited inside, or a record that is not a block Manvi wrote, is
//     refused once, typed, and the record is cleared. Any other failure to take a
//     block out (the file cannot be read, or is past the bound) is refused, typed,
//     and the record is kept: the block may still be in the file, so every attempt
//     on the checkout is refused until the cause is put right.
//
// A checkout that cannot be resolved has nothing to guard; a harness attempt on
// one is refused where its spec is read.
func (r *ManagedRunner) enterCheckout(job *managedJob, run managedRun) error {
	wants := job.harnessRef != (ManagedHarness{})
	resolved, info, ok := resolvedCheckout(run.Cwd)
	if !ok {
		if wants {
			return badRoot("cwd does not exist or cannot be resolved")
		}
		return nil // nothing to guard for an attempt with no harness
	}
	r.checkoutMu.Lock()
	defer r.checkoutMu.Unlock()
	if reason := r.heldReason(resolved, info); reason != "" {
		r.recheckHeld(resolved, info)
		return harnessBusy("%s", reason)
	}
	if wants {
		for _, reader := range r.readers {
			if checkoutsOverlap(reader.info, reader.path, info, resolved) {
				return harnessBusy("a %s is reading this checkout's diff, and an attempt with a harness would put its block in what it reads; try again when it ends", reader.what)
			}
		}
	}
	r.mu.Lock()
	others := make([]*managedJob, 0, len(r.jobs))
	for _, o := range r.jobs {
		if o != job {
			others = append(others, o)
		}
	}
	r.mu.Unlock()
	for _, o := range others {
		select {
		case <-o.done:
			continue
		default:
		}
		o.mu.Lock()
		same, harnessed := checkoutsOverlap(o.checkoutInfo, o.checkout, info, resolved), o.wantsHarness
		o.mu.Unlock()
		switch {
		case !same:
		case wants:
			return harnessBusy("another managed run is live on this checkout, and an attempt with a harness takes it alone: its block would be in the other run's diff; try again when that run ends")
		case harnessed:
			return harnessBusy("a managed run with a harness is live on this checkout: its block is in the instruction file and in the checkout's diff until it ends; try again when that run ends")
		}
	}
	note, err := recoverPendingHarness(resolved)
	r.settleBlocked(info, resolved, "", err)
	if err != nil {
		return err
	}
	job.mu.Lock()
	job.checkout, job.checkoutInfo, job.wantsHarness, job.recovery = resolved, info, wants, note
	job.mu.Unlock()
	return nil
}

// resolvedCheckout is a directory with its symbolic links resolved, the
// directory itself as the file system names it, and whether both could be had.
func resolvedCheckout(dir string) (string, os.FileInfo, bool) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil, false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", nil, false
	}
	return resolved, info, true
}

// closeMargin is what ManagedRunner.Close allows a run beyond codingagent's close
// budget: the receipt and the release that follow the connection's close.
const closeMargin = 2 * time.Second

// managedCloseWait is how long ManagedRunner.Close waits for its runs.
func managedCloseWait() time.Duration { return codingagent.CloseBudget() + closeMargin }

// sameCheckout says whether two checkouts are one directory. A checkout is keyed
// by the directory, not by how its path is spelled: on a case-insensitive volume
// .../MyRepo and .../myrepo are two spellings of one directory and so one
// checkout, and a case-folded string would be wrong on a case-sensitive volume,
// where they are two. os.SameFile compares what the file system calls the
// directory (device and inode; on Windows the volume serial number and file
// index), so it is right on both, and a link to the directory is the directory.
// A job with no directory (nil) is on no checkout.
func sameCheckout(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b)
}

// checkoutsOverlap says whether two checkouts share files that one working tree
// owns: they are one directory (sameCheckout), or one lies inside the other with no
// git working-tree boundary between them (hasGitBoundary). A run started in a
// subdirectory of a worktree (a monorepo package is where agents are most often
// pointed) writes files the worktree's other runs and verifications read, and a
// run at the root writes the subdirectory's, so a hold or a live harness on either
// holds the other. A linked worktree nested in a repository (Waylode puts them
// under <repo>/.claude/worktrees and .gitpulse/worktrees) is another working tree
// with its own files, and a submodule is a repository of its own: neither is
// overlapped by its container. The paths are the resolved ones (resolvedCheckout),
// compared by mcp.PathIsInside, the repository's one containment rule; two sibling
// directories do not overlap. A path that cannot be compared is taken to overlap,
// since this is a refusal's test and the failure it must not have is admitting.
// A checkout with no directory (nil) overlaps nothing.
func checkoutsOverlap(aInfo os.FileInfo, aPath string, bInfo os.FileInfo, bPath string) bool {
	if sameCheckout(aInfo, bInfo) {
		return true
	}
	if aInfo == nil || bInfo == nil || aPath == "" || bPath == "" {
		return false
	}
	for _, pair := range [2][2]string{{aPath, bPath}, {bPath, aPath}} {
		outer, inner := pair[0], pair[1]
		outerInfo := aInfo
		if outer == bPath {
			outerInfo = bInfo
		}
		inside, err := mcp.PathIsInside(outer, inner)
		if err != nil {
			return true
		}
		if inside && !hasGitBoundary(outerInfo, outer, inner) {
			return true
		}
	}
	return false
}

// hasGitBoundary says whether a separate git working tree starts between outer and
// inner, where inner is inside outer. Walking from inner up to, and not including,
// outer, a directory D holds a boundary only if it holds a marker the outer tree's
// own records confirm:
//
//   - the walk reads .git with Lstat; a directory with no .git entry is no
//     boundary, and no git process runs for it. An Lstat error other than
//     not-exist ends the walk with no boundary, which is overlap: the check fails
//     closed.
//   - (a) the marker is well formed (wellFormedGitMarker): a real .git directory
//     holding HEAD, or a regular file reading "gitdir: <path>" where the path is a
//     directory. A symlink named .git is never well formed. This is read from the
//     file system, not from git's output, so it does not depend on locale or PATH.
//   - (b) the outer checkout's index tracks no file under D (indexTracksUnder).
//
// (b) is the part an agent cannot forge. (a) is a file anyone running in the tree
// can write, and the hold exists for exactly that agent or its straggler. But a
// forged repository in a directory the outer tree tracks is still a directory
// whose files the outer tree owns, and its index says so; a genuine linked
// worktree or embedded repository sits in a directory the outer tree does not
// track (git status in the outer does not descend into an embedded repository, and
// the diff captured for the outer names none of its files; see
// TestGitDiffOfARootDoesNotCaptureANestedLanesFiles), and a submodule is a gitlink
// entry, which is not a tracked file under it. Git failing, timing out or the
// outer being unreadable is not a boundary: overlap holds. When the outer is not
// inside a git repository at all there is no index to consult and (a) alone
// decides, so a forged repository in a plain, non-git outer is believed; that outer
// has no records of what it owns.
//
// outer is found by sameCheckout as well as by spelling, because inner may reach it
// through a case variant on a case-insensitive volume, and a walk that stepped past
// it would read the repository's own .git as a boundary. The path of D below outer
// is built from the names of the chain between them, outer's child first and D
// last, each in the spelling the file system stores (onDiskName), never from a
// string comparison of the two paths. The chain is complete before any D is
// judged, and the candidates are then judged from inner outward. A component
// whose stored spelling cannot be settled (no entry, or two that differ only by
// case) is overlap.
func hasGitBoundary(outerInfo os.FileInfo, outer, inner string) bool {
	// First climb from inner to outer, so that the names of the whole chain are
	// known: the path of D below outer is its ancestors' names down to D, which a
	// climb from inner cannot know until it arrives.
	var chain []string // directories from inner up to, not including, outer
	for dir := inner; ; {
		if info, err := os.Stat(dir); err == nil && sameCheckout(outerInfo, info) {
			break
		}
		if dir == outer {
			break
		}
		chain = append(chain, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
	for i, dir := range chain {
		_, err := os.Lstat(filepath.Join(dir, ".git"))
		switch {
		case err == nil:
			names := make([]string, 0, len(chain)-i)
			for j := len(chain) - 1; j >= i; j-- {
				name, ok := onDiskName(chain[j])
				if !ok {
					return false
				}
				names = append(names, name)
			}
			rel := filepath.ToSlash(filepath.Join(names...))
			if wellFormedGitMarker(dir) && !indexTracksUnder(outer, rel) {
				return true
			}
		case !errors.Is(err, os.ErrNotExist):
			return false
		}
	}
	return false
}

// onDiskName is the name the file system stores for dir within its parent. inner
// may spell dir in another case on a case-insensitive volume, and the outer index
// is queried case-sensitively, so the query must carry the stored spelling. An
// entry spelled exactly like dir wins (on a case-sensitive volume it is the one
// directory, and on a case-insensitive one it is the stored name). Otherwise
// exactly one entry may match with its case folded; none, several, or a parent
// that cannot be read is not answerable, and the caller fails closed.
func onDiskName(dir string) (string, bool) {
	name := filepath.Base(dir)
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		return "", false
	}
	folded := ""
	matches := 0
	for _, e := range entries {
		if e.Name() == name {
			return name, true
		}
		if strings.EqualFold(e.Name(), name) {
			folded = e.Name()
			matches++
		}
	}
	return folded, matches == 1
}

// gitMarkerMax bounds how much of a .git file wellFormedGitMarker reads.
const gitMarkerMax = 4096

// wellFormedGitMarker says whether dir/.git is something git would take as the
// start of a repository: a directory (not a link to one) holding HEAD, or a
// regular file (not a link) whose first line is "gitdir: <path>" naming a
// directory that exists, a relative path being read from dir.
func wellFormedGitMarker(dir string) bool {
	marker := filepath.Join(dir, ".git")
	info, err := os.Lstat(marker)
	if err != nil {
		return false
	}
	switch {
	case info.Mode().IsDir():
		_, err := os.Stat(filepath.Join(marker, "HEAD"))
		return err == nil
	case info.Mode().IsRegular():
		f, err := os.Open(marker) // #nosec G304 -- the path is a .git entry under a checkout being asked about.
		if err != nil {
			return false
		}
		defer func() { _ = f.Close() }()
		buf := make([]byte, gitMarkerMax)
		n, _ := io.ReadFull(f, buf)
		line, _, _ := strings.Cut(string(buf[:n]), "\n")
		target, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "gitdir: ")
		if !ok || target == "" {
			return false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		st, err := os.Stat(target)
		if err != nil {
			return false
		}
		return st.IsDir()
	}
	return false
}

// indexTrackingTimeout bounds the one git process indexTracksUnder starts.
const indexTrackingTimeout = 3 * time.Second

// gitlinkMode is the index mode of a submodule's entry.
const gitlinkMode = "160000"

// gitlinkEntryMax is the size of one `ls-files -z --stage` entry for a path of
// length 0 in the longest object format (sha256): mode, space, 64 hex digits,
// space, stage, tab, and the terminating NUL.
const gitlinkEntryMax = len(gitlinkMode) + 1 + 64 + 1 + 1 + 1 + 1

// indexTracksUnder says whether the index of the git checkout holding outer lists
// anything at or under rel (slash-separated, relative to outer) other than rel
// itself being a submodule, or whether that cannot be told. True means "tracked or
// unknown", the fail-closed answer: git failing or timing out is true. False is a
// successful run listing nothing, or listing exactly one entry, a gitlink whose
// path is rel (D itself is a submodule), or an outer that lies in no repository,
// where there is no index. Any other entry, a gitlink deeper down included, is a
// file the outer tree owns: a forged marker at D with a submodule planted beside
// tracked files must not read as a boundary. It runs git through runGit, the
// host's one git runner, which pins core.hooksPath and core.fsmonitor and builds
// the child's environment (so a GIT_DIR a parent exported cannot change the
// answer, and GIT_OPTIONAL_LOCKS=0 keeps it from taking the index lock). The read
// is capped at the size of the one exempt entry, so a second entry of any kind
// is output past the cap, which runGit reports as truncated, and that is tracked:
// the work is bounded however many files are tracked. It judges output and exit
// status, never git's messages. --literal-pathspecs makes rel a path and not a
// pattern.
func indexTracksUnder(outer, rel string) bool {
	if !insideGitRepository(outer) {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), indexTrackingTimeout)
	defer cancel()
	out, truncated, err := runGit(ctx, outer, gitlinkEntryMax+len(rel), "--literal-pathspecs", "ls-files", "-z", "--stage", "--", rel)
	if err != nil || truncated {
		return true
	}
	if len(out) == 0 {
		return false
	}
	meta, path, ok := strings.Cut(strings.TrimSuffix(string(out), "\x00"), "\t")
	if !ok || strings.ContainsRune(path, 0) || path != rel {
		return true
	}
	return !strings.HasPrefix(meta, gitlinkMode+" ")
}

// insideGitRepository says whether outer, or a directory above it, holds a .git
// entry: whether there is a repository whose index could know what outer owns. It
// reads the file system with Lstat, as hasGitBoundary does.
func insideGitRepository(outer string) bool {
	for dir := outer; ; {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// HarnessBusy reports, for a worktree, whether a harness block may be in it: a
// managed run with a harness is live on it, or one left a record that has not
// been applied (and, when this process tried to apply it and could not, why).
// Anything that captures the worktree's diff asks first and refuses, so no check
// judges a change the agent did not make. It is refused and not worked around by
// excluding the span: a refusal is honest about what the diff would have held.
// Nil means no block is known to be there.
func (r *ManagedRunner) HarnessBusy(worktree string) *Error {
	resolved, info, ok := resolvedCheckout(worktree)
	if !ok {
		return nil
	}
	r.mu.Lock()
	jobs := make([]*managedJob, 0, len(r.jobs))
	for _, j := range r.jobs {
		jobs = append(jobs, j)
	}
	r.mu.Unlock()
	for _, j := range jobs {
		select {
		case <-j.done:
			continue
		default:
		}
		j.mu.Lock()
		live := checkoutsOverlap(j.checkoutInfo, j.checkout, info, resolved) && j.materialised != nil
		j.mu.Unlock()
		if live {
			return harnessBusy("a managed harness run is in progress on this worktree: its block is in the checkout until the run ends, so its diff is not the agent's; verify again when the run has ended")
		}
	}
	if reason := r.heldReason(resolved, info); reason != "" {
		return harnessBusy("%s", reason)
	}
	if harnessRecordPending(resolved) {
		// What is said comes from the record and the file on disk, not from what this
		// process remembers: after a restart nothing is remembered, and the next
		// prepare may refuse as well as succeed.
		note, refused := leftBlockNote(resolved)
		switch {
		case refused:
			return harnessBusy("a managed harness run left its block in this worktree and taking it out is refused, so the block may still be in the instruction file and every work.runs.managed.prepare on this checkout is refused until that is put right: %s", note)
		case r.blockedReason(info) != "":
			return harnessBusy("a managed harness run left its block in this worktree and taking it out failed: %s; the block may still be in the instruction file, and every work.runs.managed.prepare on this checkout is refused until that is put right (%s)", r.blockedReason(info), note)
		}
		return harnessBusy("a managed harness run left its block in this worktree and it has not been taken out (%s); the next work.runs.managed.prepare on this checkout takes it out and reports it, or refuses naming why", note)
	}
	return nil
}

// ManagedHarness names the harness a managed attempt should carry. Only a
// repository's own spec (.devcouncil/harness/<name>.json in the checkout) or a
// named spec the process registered is accepted; an inline spec is refused.
//
// Inline is refused here although harness.resolve takes it, because over this
// plane the spec is not advice a host composes but text written into the file an
// unattended agent obeys. A repository or named spec is an artifact somebody
// reviewed and can be named again; an inline one would exist nowhere but in one
// request, whose retry identity and 4 KiB bound it would also have to carry.
type ManagedHarness struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ManagedPrepareParams is work.runs.managed.prepare's request.
type ManagedPrepareParams struct {
	ID               string `json:"id"`
	RequestID        string `json:"request_id"`
	ExpectedRevision int64  `json:"expected_revision"`
	// Harness is the harness to materialise into the checkout for this attempt.
	// Optional; absent means the attempt runs as it always has.
	Harness *ManagedHarness `json:"harness,omitempty"`
	// MaxContinuations is how many follow-up turns this attempt may take after
	// its first through work.runs.managed.continue. Optional; absent or zero
	// means the attempt takes one turn and ends, as it always has. At most
	// codingagent.MaxContinuations, and only for a provider in
	// codingagent.ContinuableProviders. See managed_continue.go.
	MaxContinuations int `json:"max_continuations,omitempty"`
	// MaxTurns, when > 0, caps agentic steps/turns both in the provider CLI
	// (e.g. Claude's --max-turns) and in Manvi's stream supervisor.
	MaxTurns int `json:"max_turns,omitempty"`
	// MaxBudgetUSD, when > 0, caps cumulative spend for this session both in
	// the provider CLI (e.g. Claude's --max-budget-usd) and in Manvi's supervisor.
	MaxBudgetUSD float64 `json:"max_budget_usd,omitempty"`
	// StallLimit, when > 0, overrides agent.NoProgressLimit (3) for consecutive
	// no-progress tool steps before Manvi cancels the session.
	StallLimit int `json:"stall_limit,omitempty"`
	// BudgetGroup, when set, attaches this run to a shared budget pool group
	// registered via work.budget.register.
	BudgetGroup string `json:"budget_group,omitempty"`
	// BudgetEnvelope is the HMAC-signed capability budget envelope (`gpbe_...`)
	// authorizing this managed spawn and carrying remaining depth/spawn/USD caps.
	BudgetEnvelope string `json:"budget_envelope,omitempty"`
	// EstimatedCostNano is the estimated nano-USD cost of this managed spawn
	// checked against USDCeilingNano and persisted in dc-store.
	EstimatedCostNano uint64 `json:"estimated_cost_nano,omitempty"`
	// Isolation is the effective isolation policy delegated by the host for this
	// managed run. Optional; absent means host-native posture for backward
	// compatibility with older hosts.
	Isolation *sandbox.IsolationPolicy `json:"isolation,omitempty"`
	// GitHooksPath is an optional absolute path to a host-materialized Git hooks
	// shim directory (e.g. `<git-common-dir>/waylode-hooks`) injected into the
	// managed child process via GIT_CONFIG_COUNT (`core.hooksPath`) without
	// mutating repository config.
	GitHooksPath string `json:"git_hooks_path,omitempty"`
}

// SetBudgetKey configures the per-profile HMAC key and requires a verified
// capability budget envelope on every ManagedRunner.Prepare call.
func (r *ManagedRunner) SetBudgetKey(key [32]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := key
	r.budgetKey = &k
	r.requireBudget = true
}

// SetCreditAuthorizer wires a fail-closed relay credit authorizer consulted
// during authorizeBudgetEnvelope before spawning a budgeted managed run.
func (r *ManagedRunner) SetCreditAuthorizer(auth RelayCreditAuthorizer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if auth == nil {
		r.creditAuthorizer = nil
		return
	}
	r.creditAuthorizer = func() RelayCreditAuthorizer { return auth }
}

// SetCreditAuthorizerProvider wires a dynamic resolver for the fail-closed
// relay credit authorizer consulted during authorizeBudgetEnvelope. Returning
// nil disables relay credit enforcement for the current call.
func (r *ManagedRunner) SetCreditAuthorizerProvider(fn func() RelayCreditAuthorizer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.creditAuthorizer = fn
}

// SetHarness gives the runner the means to resolve a harness. Without it an
// attempt that names one is refused, never run without it.
func (r *ManagedRunner) SetHarness(h *HarnessResolver) error {
	if err := h.check(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.harness = h
	return nil
}

// ManagedActivateParams is the wire parameter shape for work.runs.managed.activate.
type ManagedActivateParams struct {
	ID      string `json:"id"`
	Owner   string `json:"owner_id"`
	Session string `json:"session_id"`
	PID     int    `json:"process_id"`
	Birth   string `json:"process_start"`
}

// ManagedStopParams is the wire parameter shape for work.runs.managed.stop.
type ManagedStopParams struct {
	ID string `json:"id"`
}

// harnessRef decodes and checks the optional harness member of a preparation.
// Absent or null is no harness.
func (r *ManagedRunner) harnessRef(raw json.RawMessage) (ManagedHarness, *Error) {
	var ref ManagedHarness
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return ref, nil
	}
	if e := decodeParams(raw, "work.runs.managed.prepare harness", &ref, jsonv2.RejectUnknownMembers(true)); e != nil {
		return ref, e
	}
	switch ref.Kind {
	case HarnessKindRepo, HarnessKindNamed:
	case HarnessKindInline:
		return ManagedHarness{}, harnessRefused("an inline harness is not accepted over the managed plane: commit the spec to %s or register it as a named spec", harness.SpecsDir)
	default:
		return ManagedHarness{}, badRequest("harness kind %q is not one of %s, %s", ref.Kind, HarnessKindRepo, HarnessKindNamed)
	}
	if !harness.ValidName(ref.Name) {
		return ManagedHarness{}, badRequest("harness name %s is not a spec name", harness.QuoteName(ref.Name))
	}
	r.mu.Lock()
	served := r.harness != nil
	r.mu.Unlock()
	if !served {
		return ManagedHarness{}, harnessRefused("this build serves no harness, so the attempt is not started without the one it names")
	}
	return ref, nil
}

// resolveHarness reads and judges the harness for one attempt against the
// provider the run names, and returns the checkout's root, which the spec is
// read from and written under. It reads and judges; it writes nothing.
func (r *ManagedRunner) resolveHarness(ctx context.Context, run managedRun, ref ManagedHarness) (harness.Spec, string, error) {
	// The run's cwd is where the host put the checkout and may be spelled through
	// a symlink (/var for /private/var); it is resolved once here, and the
	// resolved path must still be the top of a git work tree.
	resolved, err := filepath.EvalSymlinks(run.Cwd)
	if err != nil {
		return harness.Spec{}, "", badRoot("cwd does not exist or cannot be resolved: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "cwd", resolved)
	if e != nil {
		return harness.Spec{}, "", e
	}
	r.mu.Lock()
	h := r.harness
	r.mu.Unlock()
	spec, e := h.resolveSpec(ctx, run.Provider, root, HarnessSpecRef{Kind: ref.Kind, Name: ref.Name})
	if e != nil {
		return harness.Spec{}, "", e
	}
	return spec, root, nil
}

// takeMaterialised hands finish what takes the harness block out of the
// checkout, once: the job no longer holds it afterwards.
func (j *managedJob) takeMaterialised() *harnessMaterialisation {
	j.mu.Lock()
	defer j.mu.Unlock()
	m := j.materialised
	j.materialised = nil
	return m
}

// managedOwnerID is the owner a managed attempt records:
// manvi-{this process's pid}-{unix nanos now}-{random}. A host reconciling
// after a crash can then prove the owner gone — no process with that pid, or
// one that started after the stamp — the way it already proves a terminal
// launch's owner gone. A random id alone named nothing that could be checked,
// so an attempt whose Manvi died before activation held its checkout forever.
func managedOwnerID() (string, error) {
	token, err := generationID()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("manvi-%d-%d-%s", os.Getpid(), time.Now().UnixNano(), token), nil
}

// NewManagedRunner restores the budget pool from the store before it returns;
// ctx ends that wait and is not kept.
func NewManagedRunner(ctx context.Context, client *store.Client, factory ManagedFactory, failureText func(error) string) (*ManagedRunner, error) {
	if client == nil || factory == nil || failureText == nil {
		return nil, errors.New("managed runner requires a store, provider factory and error scrubber")
	}
	pool, err := restoreBudgetPool(ctx, client)
	if err != nil {
		return nil, err
	}
	return &ManagedRunner{client: client, factory: factory, failureText: failureText, jobs: make(map[string]*managedJob), follows: make(map[string]*armedFollow), history: make(map[string]*runHistoryEntry), historyOrder: list.New(), pool: pool, maviSessions: make(map[string]*maviSessionEntry)}, nil
}
func (r *ManagedRunner) run(ctx context.Context, id string) (managedRun, json.RawMessage, error) {
	input, err := json.Marshal(struct {
		ID string `json:"id"`
	}{id})
	if err != nil {
		return managedRun{}, nil, err
	}
	raw, err := r.client.Workbench(ctx, "runs.get", input)
	if err != nil {
		return managedRun{}, nil, err
	}
	var result struct {
		Item managedRun `json:"item"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Item.ID != id || result.Item.Revision < 1 {
		return managedRun{}, nil, errors.New("invalid managed run record")
	}
	return result.Item, raw, nil
}

// Prepare claims and opens the provider without sending the task brief. The
// native host must inspect the returned PID's OS creation identity, then call
// Activate. Merely reading a run or its status never starts a model turn.
func (r *ManagedRunner) Prepare(ctx context.Context, raw json.RawMessage) (ManagedPrepared, error) {
	if e := r.memguardAdmission(); e != nil {
		return ManagedPrepared{}, e
	}
	fields, err := decodeWireObject(raw, 8192)
	if err != nil {
		return ManagedPrepared{}, err
	}
	maxContinue, e := continuationBudget(fields["max_continuations"])
	if e != nil {
		return ManagedPrepared{}, e
	}
	maxTurns, maxBudgetUSD, stallLimit, budgetGroup, se := parseSupervisorOptions(fields)
	if se != nil {
		return ManagedPrepared{}, se
	}
	if budgetGroup != "" {
		if berr := r.budgetPool().CheckAdmission(budgetGroup); berr != nil {
			return ManagedPrepared{}, berr
		}
	}
	var request generationRequest
	if decodeWireParams(raw, &request) != nil || request.ID == "" || request.RequestID == "" || request.ExpectedRevision < 1 {
		return ManagedPrepared{}, errors.New("managed preparation requires a saved attempt and request identity")
	}
	if rerr := r.checkResourceAdmission(); rerr != nil {
		return ManagedPrepared{}, rerr
	}
	var rawEnvelope string
	if rawEnv, ok := fields["budget_envelope"]; ok && len(rawEnv) > 0 && string(rawEnv) != "null" {
		if err := json.Unmarshal(rawEnv, &rawEnvelope); err != nil {
			return ManagedPrepared{}, errors.New("budget_envelope must be a string")
		}
		rawEnvelope = strings.TrimSpace(rawEnvelope)
	}
	var estimatedCostNano uint64
	if rawCost, ok := fields["estimated_cost_nano"]; ok && len(rawCost) > 0 && string(rawCost) != "null" {
		if err := json.Unmarshal(rawCost, &estimatedCostNano); err != nil {
			return ManagedPrepared{}, errors.New("estimated_cost_nano must be a non-negative integer")
		}
	}
	childEnvelope, err := r.authorizeBudgetEnvelope(ctx, request.RequestID, rawEnvelope, estimatedCostNano)
	if err != nil {
		return ManagedPrepared{}, err
	}
	parentID, err := followParent(fields["parent_run_id"])
	if err != nil {
		return ManagedPrepared{}, err
	}
	if parentID == request.ID {
		return ManagedPrepared{}, errors.New("a follow-up names the run it continues")
	}
	if parentID != "" {
		if err := r.followAvailable(parentID); err != nil {
			return ManagedPrepared{}, err
		}
	}
	harnessRef, e := r.harnessRef(fields["harness"])
	if e != nil {
		return ManagedPrepared{}, e
	}
	isolationPolicy, isoErr := parseManagedIsolation(fields["isolation"])
	if isoErr != nil {
		return ManagedPrepared{}, isoErr
	}
	gitHooksPath, hooksErr := parseManagedGitHooksPath(fields["git_hooks_path"])
	if hooksErr != nil {
		return ManagedPrepared{}, hooksErr
	}
	var swept []*managedJob
	defer func() {
		for _, j := range swept {
			r.recordHistoryIfAbsent(j)
		}
	}()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return ManagedPrepared{}, &Error{
			Code:      ErrClosed,
			Message:   "managed runner is closed",
			Retryable: false,
			Reason:    ReasonRunnerClosed,
		}
	}
	job := r.jobs[request.ID]
	if job != nil {
		// A finished job is history, not a claim on the id. One that failed
		// before runs.claim succeeded left the store row prepared, so the
		// corrected retry (a new request identity included) must be admitted;
		// one that ran to the end is refused by the store, which no longer
		// finds the attempt prepared.
		select {
		case <-job.done:
			if r.history[request.ID] == nil {
				swept = append(swept, job)
			}
			delete(r.jobs, request.ID)
			job = nil
		default:
		}
	}
	if job == nil {
		active := 0
		for id, j := range r.jobs {
			select {
			case <-j.done:
				if r.history[id] == nil {
					swept = append(swept, j)
				}
				delete(r.jobs, id)
			default:
				active++
			}
		}
		if active >= MaxManagedSessions {
			r.mu.Unlock()
			return ManagedPrepared{}, &Error{
				Code:         ErrBusy,
				Message:      fmt.Sprintf("%d managed sessions are already active, the most one machine supervises; finish or stop one first", MaxManagedSessions),
				Retryable:    true,
				Reason:       ReasonSessionCapReached,
				RetryAfterMs: retryAfterSessionCapMs,
			}
		}
		owner, err := managedOwnerID()
		if err != nil {
			r.mu.Unlock()
			return ManagedPrepared{}, err
		}
		session, err := generationID()
		if err != nil {
			r.mu.Unlock()
			return ManagedPrepared{}, err
		}
		// The job outlives the request that prepared it, so it keeps the request's
		// values and drops its cancellation.
		jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Hour)
		job = &managedJob{id: request.ID, owner: owner, session: session, preparation: request, harnessRef: harnessRef, parentID: parentID, ctx: jobCtx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}), initDone: make(chan struct{}), wake: make(chan struct{}, 1), phase: "preparing", callbacks: make(map[string]*managedCallback), maxContinue: maxContinue, cont: newContinuation(maxContinue), maxTurns: maxTurns, maxBudgetUSD: maxBudgetUSD, stallLimit: stallLimit, budgetGroup: budgetGroup, budgetEnvelope: rawEnvelope, childEnvelope: childEnvelope, isolation: isolationPolicy, gitHooksPath: gitHooksPath}
		r.jobs[request.ID] = job
		go r.prepare(jobCtx, job)
	} else if job.preparation != request || job.harnessRef != harnessRef || job.parentID != parentID || job.maxContinue != maxContinue || job.maxTurns != maxTurns || job.maxBudgetUSD != maxBudgetUSD || job.stallLimit != stallLimit || job.budgetGroup != budgetGroup || !sameIsolationPolicy(job.isolation, isolationPolicy) || job.gitHooksPath != gitHooksPath {
		r.mu.Unlock()
		return ManagedPrepared{}, errors.New("retry the original managed preparation request")
	}
	r.mu.Unlock()
	select {
	case <-job.ready:
	case <-ctx.Done():
		return ManagedPrepared{}, ctx.Err()
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.err != nil {
		return ManagedPrepared{}, job.err
	}
	if job.provider == nil {
		return ManagedPrepared{}, errors.New("managed process is no longer available")
	}
	return ManagedPrepared{
		ProtocolVersion:    2,
		ID:                 job.id,
		Owner:              job.owner,
		Session:            job.session,
		PID:                job.provider.PID(),
		Phase:              job.phase,
		HarnessDigest:      job.harnessDigest,
		HarnessRecovery:    job.recovery,
		EffectiveIsolation: job.effectiveIsolation,
	}, nil
}

func parseManagedGitHooksPath(raw json.RawMessage) (string, *Error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil
	}
	var hooksPath string
	if err := json.Unmarshal(raw, &hooksPath); err != nil {
		return "", badRequest("git_hooks_path must be a string")
	}
	hooksPath = strings.TrimSpace(hooksPath)
	if hooksPath == "" {
		return "", nil
	}
	if strings.ContainsAny(hooksPath, "\x00\r\n") {
		return "", badRequest("git_hooks_path must not contain control characters")
	}
	if !filepath.IsAbs(hooksPath) {
		return "", badRequest("git_hooks_path must be an absolute path")
	}
	return hooksPath, nil
}

func parseManagedIsolation(raw json.RawMessage) (*sandbox.IsolationPolicy, *Error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var pol sandbox.IsolationPolicy
	if err := json.Unmarshal(raw, &pol); err != nil {
		return nil, badRequest("isolation policy is invalid: %v", err)
	}
	if pol.Posture == "" {
		pol.Posture = sandbox.PostureNative
	}
	if !pol.Posture.Valid() {
		return nil, badRequest("invalid isolation posture %q", pol.Posture)
	}
	if pol.Runtime != "" && !pol.Runtime.Valid() {
		return nil, badRequest("invalid isolation runtime %q", pol.Runtime)
	}
	if pol.Egress.Mode == "" {
		pol.Egress.Mode = sandbox.EgressOpen
	}
	if !pol.Egress.Mode.Valid() {
		return nil, badRequest("invalid isolation egress mode %q", pol.Egress.Mode)
	}
	return &pol, nil
}

func sameIsolationPolicy(a, b *sandbox.IsolationPolicy) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ab, bb)
}

func resolveManagedIsolation(ctx context.Context, provider, mode string, pol *sandbox.IsolationPolicy) (*sandbox.EffectiveIsolation, []string, error) {
	return sandbox.ResolveEffectiveIsolation(ctx, sandbox.IsolationResolveRequest{
		Provider: provider,
		Mode:     mode,
		Policy:   pol,
	})
}
func (r *ManagedRunner) prepare(ctx context.Context, job *managedJob) {
	defer close(job.ready)
	run, _, err := r.run(ctx, job.id)
	if err == nil {
		job.providerName, job.cwd, job.mode = run.Provider, run.Cwd, run.Mode
		// Refused before the claim and before the checkout is entered, so the
		// saved attempt stays prepared and the host can retry without follow-ups.
		if job.maxContinue > 0 && !codingagent.SupportsContinue(run.Provider) {
			err = continueUnsupported("the %s adapter cannot take a follow-up turn, so a run prepared with max_continuations is refused rather than started without it", run.Provider)
		}
	}
	// The bound is checked on the turn the provider will receive, not on the
	// brief alone: a brief just under the adapter's limit would otherwise pass
	// here and be refused by StartTurn after the process was already claimed.
	// A follow-up's turn is the queued message, not the task brief again.
	if err == nil && job.parentID != "" {
		turnText, matchErr := r.followMessage(job.parentID, run.Provider, run.Cwd, run.Mode)
		if matchErr != nil {
			err = matchErr
		} else if len(withHarnessNote(turnText, harnessFileFor(job.harnessRef, run.Provider))) > 128*1024 || strings.TrimSpace(turnText) == "" {
			err = errors.New("a managed attempt must be fresh, name a provider with a managed adapter, and carry a complete brief within 128 KiB")
		} else {
			job.turnText = turnText
		}
	}
	if err == nil && (run.State != "prepared" || run.Kind != "managed" || !codingagent.IsManagedProvider(run.Provider) || run.Revision != job.preparation.ExpectedRevision || len(withHarnessNote(managedTurn(run.Provider, run.Mode, run.Brief.Markdown, job.maxContinue), harnessFileFor(job.harnessRef, run.Provider))) > 128*1024 || strings.TrimSpace(run.Brief.Markdown) == "") {
		err = errors.New("a managed attempt must be fresh, name a provider with a managed adapter, and carry a complete brief within 128 KiB")
	}
	// The store serve runs is judged by the run's folder too, harness or not,
	// before the checkout is entered or the attempt claimed.
	if err == nil {
		if e := hostprogram.CheckHost(ctx, run.Cwd); e != nil {
			err = dependencyError("component", e)
		}
	}
	var servers []codingagent.McpServer
	if err == nil && r.servers != nil {
		var e error
		if servers, e = r.servers(ctx, run.Provider, run.Mode, run.Cwd); e != nil {
			err = dependencyError("component", e)
		}
	}
	if err == nil {
		err = r.enterCheckout(job, run) //nolint:contextcheck // the reaper recheckHeld may start is a runner-lifetime worker ended by Close; this attempt's context must not end it
	}
	// A harness is resolved and judged before the attempt is claimed, so a
	// refused one leaves the saved attempt prepared and the host free to
	// correct it. Nothing is written until the claim has succeeded.
	var isolationEnv []string
	if err == nil {
		var effIso *sandbox.EffectiveIsolation
		effIso, isolationEnv, err = resolveManagedIsolation(ctx, run.Provider, run.Mode, job.isolation)
		if err == nil {
			job.mu.Lock()
			job.effectiveIsolation = effIso
			job.mu.Unlock()
		}
	}
	var spec harness.Spec
	var root string
	if err == nil && job.harnessRef != (ManagedHarness{}) {
		spec, root, err = r.resolveHarness(ctx, run, job.harnessRef)
		if err == nil {
			job.mu.Lock()
			job.harnessDigest = spec.Digest()
			job.mu.Unlock()
		}
	}
	claimed := false
	if err == nil {
		claim, e := json.Marshal(struct {
			generationRequest
			Owner   string `json:"owner_id"`
			Session string `json:"session_id"`
			Kind    string `json:"kind"`
		}{job.preparation, job.owner, job.session, "managed"})
		err = e
		if err == nil {
			_, err = r.client.Workbench(ctx, "runs.claim", claim)
			claimed = err == nil
		}
	}
	// The harness is written into the checkout after the claim and before any
	// process exists, so a failed write aborts the run with nothing running: it
	// never starts without the spec it was asked to carry. It is taken out again
	// when the run finishes, by finish, whichever way it ends.
	aborted := false
	if err == nil && job.harnessRef != (ManagedHarness{}) {
		var m *harnessMaterialisation
		m, err = materialiseHarness(root, run.Provider, spec)
		aborted = err != nil
		job.mu.Lock()
		job.materialised = m
		if m != nil {
			job.harnessFile = m.File
		}
		job.mu.Unlock()
	}
	var provider ManagedSession
	resume := ""
	if err == nil && job.parentID != "" {
		thread, ok := r.takeFollow(job.parentID)
		if !ok {
			err = errors.New("that follow-up is already being launched")
		} else {
			resume = thread
		}
	}
	var shimReady ShimReady
	if err == nil {
		var extraEnv []string
		if job.childEnvelope != "" {
			extraEnv = append(extraEnv,
				BudgetEnvelopeEnv+"="+job.childEnvelope,
				LegacyBudgetEnvelopeEnv+"="+job.childEnvelope,
			)
		}
		if len(isolationEnv) > 0 {
			extraEnv = append(extraEnv, isolationEnv...)
		}
		opts := codingagent.Options{
			Provider:          run.Provider,
			Cwd:               run.Cwd,
			Mode:              run.Mode,
			McpServers:        servers,
			AcknowledgeBypass: run.Bypass,
			Resume:            resume,
			MaxTurns:          job.maxTurns,
			MaxBudgetUSD:      job.maxBudgetUSD,
			ExtraEnv:          extraEnv,
			GitHooksPath:      job.gitHooksPath,
			OnChildPGID:       func(pgid int, active bool) { r.jobChildPGID(job, pgid, active) },
		}
		r.mu.Lock()
		useShim := r.shimEnabled
		r.mu.Unlock()
		if useShim {
			provider, shimReady, err = r.launchShimSession(ctx, job, opts)
		} else {
			provider, err = r.factory(ctx, opts)
		}
	}
	// The slot was taken so a second poll cannot start a second process. A
	// factory that never started one gives the slot back; the host can retry.
	// Once the factory has succeeded or failed ambiguously, the entry is deleted
	// immediately so its up-to-128 KiB message buffer is freed and follow status
	// does not linger in "launching".
	if job.parentID != "" && resume != "" {
		if err != nil && codingagent.NoProcessStarted(err) {
			r.releaseFollow(job.parentID, resume)
		} else {
			r.consumeFollow(job.parentID, resume)
		}
	}
	// A failing factory owns its startup cleanup. Its error may contain a typed
	// nil session; never dereference an error result or infer that no process ran.
	if err != nil {
		provider = nil
	}
	if err == nil && provider == nil {
		err = errors.New("managed factory returned no process")
	}
	var sup *supervisedSession
	if err == nil && provider != nil {
		if job.budgetGroup != "" {
			if berr := r.budgetPool().AttachRun(job.budgetGroup, job.id, job.cancel); berr != nil {
				err = berr
			}
		}
		if err == nil {
			sup = newSupervisedSession(provider, SupervisorConfig{
				RunID:        job.id,
				MaxTurns:     job.maxTurns,
				MaxBudgetUSD: job.maxBudgetUSD,
				StallLimit:   job.stallLimit,
				BudgetGroup:  job.budgetGroup,
				Pool:         r.budgetPool(),
				Steward:      r.ResourceSteward(),
				Cancel:       job.cancel,
			})
			provider = sup
		}
	}
	job.mu.Lock()
	job.provider = provider
	job.followThread = resume
	job.supervisor = sup
	job.err = err
	if err == nil && provider != nil {
		job.phase = "awaiting_activation"
		job.processID = provider.PID()
		if shimReady.OK {
			job.shimSocket = shimReady.SocketPath
			job.shimPID = shimReady.ShimPID
			job.shimStart = shimReady.ShimStart
			job.processStart = shimReady.ProviderStart
		}
	} else {
		job.phase = "failed"
	}
	job.mu.Unlock()
	if err == nil && provider != nil {
		r.saveJobManifest(job, false, "")
		r.memguardRegister(job.id, provider.PID())
	}
	if err != nil {
		if provider != nil {
			r.memguardUnregisterJob(job, provider.PID())
			_, closeErr := provider.Close()
			err = errors.Join(err, closeErr)
		}
		if claimed {
			outcome, providerState := "unresolved", "unresolved"
			if aborted || codingagent.NoProcessStarted(err) {
				outcome, providerState = "failed", "failed"
			} else if errors.Is(err, context.Canceled) {
				// Stop or Close ended the preparation. The factory owns its
				// cleanup, so a started process still cannot be ruled out and
				// the outcome stays unresolved, but the provider's state is
				// known to be an interruption rather than a failure.
				providerState = "interrupted"
			}
			// finish keeps its store error on the job (job.err), which is
			// where this goroutine's caller reads the run's end from.
			_ = r.finish(job, outcome, nil, err, providerState, nil)
		}
		job.endContinuation()
		r.recordHistory(job)
		job.cancel()
		close(job.done)
		return
	}
	// An abandoned preparation cannot keep a helper alive indefinitely. The
	// activation signal is the persisted running state, checked without a turn.
	go func() {
		timer := time.NewTimer(5 * time.Minute)
		defer timer.Stop()
		select {
		case <-job.done:
			return
		case <-ctx.Done():
		case <-timer.C:
		}
		if job.detached.Load() {
			job.mu.Lock()
			wasActivated := job.activated
			job.mu.Unlock()
			if !wasActivated {
				close(job.done)
			}
			return
		}
		job.mu.Lock()
		activated := job.activated
		if !activated {
			job.activated = true
		}
		job.mu.Unlock()
		if !activated {
			exit, closeErr := provider.Close()
			r.memguardUnregisterJob(job, provider.PID())
			// The store error, if any, is kept on the job by finish.
			_ = r.finish(job, "unresolved", nil, errors.Join(errors.New("managed preparation ended before activation"), closeErr), "interrupted", unconfirmedSession(provider, exit))
			job.endContinuation()
			r.recordHistory(job)
			job.cancel()
			close(job.done)
		}
	}()
}

// Activate is host-only. process_start must be a fresh native OS observation of
// this exact prepared PID; the renderer is never allowed to supply that evidence.
type managedActivateParams struct {
	ID      string `json:"id"`
	Owner   string `json:"owner_id"`
	Session string `json:"session_id"`
	PID     int    `json:"process_id"`
	Birth   string `json:"process_start"`
}

func (r *ManagedRunner) Activate(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > 4096 {
		return nil, errors.New("activation params exceed 4096 bytes")
	}
	var in ManagedActivateParams
	if err := decodeWireParams(raw, &in); err != nil {
		return nil, err
	}
	if in.ID == "" || strings.TrimSpace(in.Birth) == "" || len(in.Birth) > 256 {
		return nil, errors.New("activation requires native process identity evidence")
	}
	r.mu.Lock()
	job := r.jobs[in.ID]
	closed := r.closed
	r.mu.Unlock()
	if job == nil || closed {
		return nil, errors.New("the managed session is not owned by this host")
	}
	// Activations of one run are taken one at a time, and a second waits for the
	// first and answers with its receipt. job.mu is not that wait: it guards fields
	// that the serve read loop reads (follow), and the two store round trips below
	// are not done under it.
	job.activateMu.Lock()
	defer job.activateMu.Unlock()
	receipt, claimed, err := job.claimActivation(in.Owner, in.Session, in.PID)
	if err != nil || !claimed {
		return receipt, err
	}
	launched := false
	defer func() {
		if !launched {
			job.cancel()
			go r.abandon(job, errors.New("managed activation did not produce a confirmed running receipt"))
		}
	}()
	// Derive a bounded store context from job.ctx rather than the caller's ctx:
	// a client disconnect must not cancel runs.started after claimActivation has
	// marked the job activated, while Stop and Close still cancel activation
	// through job.ctx.
	storeCtx, stopStore := context.WithTimeout(job.ctx, managedActivateStoreBudget)
	defer stopStore()
	run, _, err := r.run(storeCtx, job.id)
	if err != nil {
		return nil, err
	}
	requestID, err := generationID()
	if err != nil {
		return nil, err
	}
	input, err := json.Marshal(struct {
		ID       string `json:"id"`
		Request  string `json:"request_id"`
		Revision int64  `json:"expected_revision"`
		Owner    string `json:"owner_id"`
		Session  string `json:"session_id"`
		PID      int    `json:"process_id"`
		Birth    string `json:"process_start"`
	}{job.id, requestID, run.Revision, job.owner, job.session, in.PID, in.Birth})
	if err != nil {
		return nil, err
	}
	result, err := r.client.Workbench(storeCtx, "runs.started", input)
	if err != nil {
		return nil, err
	}
	job.mu.Lock()
	job.activation = append(json.RawMessage(nil), result...)
	job.phase = "running"
	job.processID = in.PID
	if job.processStart == "" {
		job.processStart = in.Birth
	}
	checkoutRoot := job.checkout
	harnessFile := job.harnessFile
	var harnessNonce string
	if job.materialised != nil {
		harnessNonce = job.materialised.pending.Nonce
	}
	procStart := job.processStart
	turnText := job.turnText
	job.mu.Unlock()
	if checkoutRoot != "" && in.PID > 0 {
		_ = writeCheckoutHold(checkoutRoot, persistedCheckoutHold{
			RunID:        job.id,
			OwnerID:      job.owner,
			ProcessID:    in.PID,
			ProcessStart: procStart,
			HarnessFile:  harnessFile,
			HarnessNonce: harnessNonce,
			Since:        time.Now().Unix(),
		})
	}
	r.saveJobManifest(job, false, "")
	launched = true
	// A follow-up's session already has the task. Sending the brief again would
	// repeat the first turn. The queued message is the one turn this process gets.
	brief := managedTurn(run.Provider, run.Mode, run.Brief.Markdown, job.maxContinue)
	if job.parentID != "" {
		brief = turnText
	}
	initDone := job.initDone
	go r.drive(job, brief)
	// Wait briefly for provider.Initialize + runs.protocol("ready") so the
	// activate receipt (and immediate store reads) already carry the real
	// provider_thread_id for Waylode agent_bus registration, without ever
	// failing activation if provider init takes longer than the grace window.
	if initDone != nil {
		timer := time.NewTimer(managedActivateInitWait)
		select {
		case <-initDone:
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		job.mu.Lock()
		if len(job.readyActivation) > 0 {
			result = append(json.RawMessage(nil), job.readyActivation...)
			job.activation = append(json.RawMessage(nil), result...)
		}
		job.mu.Unlock()
	}
	return result, nil
}

// claimActivation checks an activation against the prepared process and, when it
// is the first, takes the one launch this job gets: claimed is true and nothing
// has been written. When the job was already activated it returns the receipt
// (claimed false), or the refusal if that activation produced none. It holds
// job.mu for these checks and nothing else.
func (j *managedJob) claimActivation(owner, session string, pid int) (receipt json.RawMessage, claimed bool, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.provider == nil || j.err != nil || owner != j.owner || session != j.session || pid != j.provider.PID() {
		return nil, false, errors.New("activation does not match the prepared process")
	}
	if j.parentID != "" && strings.TrimSpace(j.turnText) == "" {
		return nil, false, errors.New("the follow-up has no message")
	}
	if j.activated {
		if len(j.activation) > 0 {
			return append(json.RawMessage(nil), j.activation...), false, nil
		}
		return nil, false, errors.New("activation is already consumed or unresolved")
	}
	j.activated = true // A lost store reply cannot launch twice.
	return nil, true, nil
}

// managedTurn is the one message a managed provider receives: what the
// launching side knows about this attempt, then the task brief exactly as the
// store recorded it.
//
// How to work is not repeated here. The store's brief opens with the agent
// guidance every handoff carries, and the run snapshot records it, so a
// managed agent and a terminal agent are told the same thing by construction.
// What only the launcher knows goes here instead:
//
//   - The permission mode decides whether the agent may finish the task. An
//     inspect attempt must not change the task's status, so it is never told
//     how to. The external-terminal lane states the same scope in Waylode's
//     launch argument; the wording matches on purpose.
//   - The turn is unattended and single: approvals reach the host's decision
//     queue, but a question asked in prose gets no answer before it ends.
//   - A Claude session here runs with `--setting-sources user` (see
//     claudeArgs), which leaves the repository's project context unloaded:
//     measured on Claude Code 2.1.289, the project CLAUDE.md is absent from
//     the session's context. The agent must read those files itself, or it
//     works with none of the repository's rules.
//
// managedActivateInitWait bounds how long Activate waits for provider.Initialize
// and runs.protocol("ready") to surface provider_thread_id in the activate
// receipt before returning the confirmed runs.started receipt.
var managedActivateInitWait = 2 * time.Second

// managedActivateStoreBudget bounds Activate's store round trips (runs.get and
// runs.started) on a context derived from job.ctx so client disconnects do not
// abandon an activated run.
var managedActivateStoreBudget = 30 * time.Second

func managedTurn(provider, mode, brief string, maxContinue int) string {
	var opening string
	if maxContinue > 0 {
		opening = fmt.Sprintf(
			"You are a managed coding agent that Manvi started for a saved Waylode task, in the checkout that is your working directory. This is an unattended multi-turn session (up to %d follow-up turns after the first): permission requests go to the host's approval queue, and the host or peer agents may deliver follow-up messages between turns. Nobody can answer a question you ask in text while a turn is running, so when you finish a step or need a person's decision, stop cleanly and state what is done or needed.",
			maxContinue,
		)
	} else {
		opening = "You are a managed coding agent that Manvi started for a saved Waylode task, in the checkout that is your working directory. This is one unattended turn: permission requests go to the host's approval queue, but nobody can answer a question you ask in text before the turn ends, so when you need a person's decision, stop and say what is needed."
	}
	parts := []string{opening}
	switch provider {
	case "claude":
		parts = append(parts, "This session loads user settings only, so the repository's project instructions, rules, skills and MCP servers were not loaded for you. Before anything else, read the repository's AGENTS.md and CLAUDE.md, and any rules or skills directories it has, and follow them.")
	case "agy":
		parts = append(parts, "This session disables default customizations, so repository-local hooks and custom plugins were not loaded automatically. Before anything else, read the repository's AGENTS.md and GEMINI.md, and any rules or skills directories it has, and follow them.")
	}
	if mode == "inspect" {
		parts = append(parts, "Inspect and propose a plan; do not modify files or change the task's status.")
	} else {
		parts = append(parts, "Carry out the saved task within the selected permission mode. Use any attached MCP tools discovered in this session to coordinate handoffs with peer agents and, when every acceptance criterion is met and your verification passed, mark the task done using the task-completion tool with the id on the brief's Task: line and a short summary of what changed and how you verified it; if anything is unfinished or needs a person's judgement, set status to review instead and say what remains. If no task-completion tool is attached to this session, end your turn by stating the task id, the status you would have set, and that summary.")
	}
	parts = append(parts, "Do not publish changes (push, merge, release) on the user's behalf.")
	// Say the brief carries guidance only when this brief does. Manvi and the
	// store that renders briefs ship separately, so a store that predates the
	// section must not be described as having it.
	if strings.Contains(brief, managedGuidanceHeading) {
		parts = append(parts, "The task brief follows. It opens with the agent guidance every Waylode handoff carries, then the saved task.")
	} else {
		parts = append(parts, "The task brief follows. Before you change anything, read the repository's own instructions and the code the task touches, and verify your work with the project's own checks.")
	}
	return strings.Join(append(parts, brief), "\n\n")
}

// managedGuidanceHeading is the section dc-store's brief renders its agent
// guidance under (dc-store `AGENT_GUIDANCE_HEADING`).
const managedGuidanceHeading = "\n## Agent guidance\n"

func (r *ManagedRunner) abandon(job *managedJob, cause error) {
	exit, err := job.provider.Close()
	r.memguardUnregisterJob(job, job.provider.PID())
	// The store error, if any, is kept on the job by finish.
	_ = r.finish(job, "unresolved", nil, errors.Join(cause, err), "interrupted", unconfirmedSession(job.provider, exit))
	job.endContinuation()
	r.recordHistory(job)
	close(job.done)
}

// The effective configuration is written once and never revised.
//
// The store enforces this — a second, different value is refused as
// "the provider identity and effective configuration are immutable for this
// attempt" — and that is the right rule: it is the record of what the run was
// approved under, and a record that can change under the reader is not one. An
// adapter therefore has to be able to describe itself *before* its first turn,
// rather than filling the record in as the stream reveals things.
func (r *ManagedRunner) protocol(ctx context.Context, job *managedJob, state, thread string, turn *string) error {
	_, err := r.protocolReceipt(ctx, job, state, thread, turn)
	return err
}

func (r *ManagedRunner) protocolReceipt(ctx context.Context, job *managedJob, state, thread string, turn *string) (json.RawMessage, error) {
	run, _, err := r.run(ctx, job.id)
	if err != nil {
		return nil, err
	}
	id, err := generationID()
	if err != nil {
		return nil, err
	}
	output, truncated := savedOutput(job)
	input, err := marshalProtocol(job, run.Revision, id, thread, turn, state, output, truncated)
	if err != nil {
		return nil, err
	}
	if over := len(input) - maxProtocolRequest; over > 0 {
		// The store refuses a request over 256 KiB, and the output is counted in
		// unescaped bytes while JSON writes a backslash, a quote or a newline as two
		// and `<`, `>` or `&` as six. Fit the encoded output into what is left, cutting
		// at a whole escape and dropping the tool snapshot first, rather than losing
		// the run's output to a refused write.
		budget := encodedLen(output) - over
		output, truncated = fitOutput(job.output.String(), budget)
		if input, err = marshalProtocol(job, run.Revision, id, thread, turn, state, output, truncated); err != nil {
			return nil, err
		}
	}
	var checkpointSeq uint64
	if d, ok := unwrapDetachable(job.provider); ok {
		checkpointSeq = d.LastSeq()
	}
	res, err := r.client.Workbench(ctx, "runs.protocol", input)
	if err == nil && checkpointSeq > 0 {
		job.mu.Lock()
		if checkpointSeq > job.lastSeq {
			job.lastSeq = checkpointSeq
		}
		job.mu.Unlock()
	}
	return res, err
}

// maxProtocolRequest is the store's cap on one workbench request.
const maxProtocolRequest = 256 << 10

// encodedLen is the size of s as a JSON string, quotes included.
func encodedLen(s string) int {
	b, err := json.Marshal(s)
	if err != nil {
		return len(s) * 6
	}
	return len(b)
}

// fitOutput returns the longest prefix of text, cut at a whole escape, whose JSON
// encoding is at most budget bytes, and marks the record truncated.
func fitOutput(text string, budget int) (string, bool) {
	lo, hi := 0, len(text)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if encodedLen(codingagent.CutNeutralised(text, mid)) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return codingagent.CutNeutralised(text, lo), true
}

func marshalProtocol(job *managedJob, revision int64, id, thread string, turn *string, state, output string, truncated bool) ([]byte, error) {
	return json.Marshal(struct {
		ID            string  `json:"id"`
		Request       string  `json:"request_id"`
		Revision      int64   `json:"expected_revision"`
		Owner         string  `json:"owner_id"`
		Session       string  `json:"session_id"`
		Thread        string  `json:"provider_thread_id"`
		Turn          *string `json:"provider_turn_id"`
		State         string  `json:"provider_state"`
		Configuration string  `json:"effective_configuration"`
		Output        string  `json:"output"`
		Truncated     bool    `json:"output_truncated"`
	}{job.id, id, revision, job.owner, job.session, thread, turn, state, job.configuration, output, truncated})
}
func (r *ManagedRunner) drive(job *managedJob, brief string) {
	defer close(job.done)
	defer job.notifyStream()
	defer r.budgetPool().DetachRun(job.budgetGroup, job.id)
	defer r.memguardUnregisterJob(job, job.provider.PID())
	defer job.cancel()
	// Runs before done closes: no follow-up is taken once this loop is gone,
	// one that was claimed in the same instant is answered rather than left,
	// and a compact post-run receipt is archived in r.history.
	defer func() {
		if job.detached.Load() {
			return
		}
		job.endContinuation()
		r.recordHistory(job)
	}()
	initSignaled := false
	signalInit := func() {
		if !initSignaled {
			initSignaled = true
			if job.initDone != nil {
				close(job.initDone)
			}
		}
	}
	defer signalInit()
	// Derived from the job's context, never from Background: Stop and Close
	// cancel the job, and that must end Initialize, StartTurn, Next and the
	// decision round-trips for any ManagedSession, not only one whose reads die
	// with its child process. The 45-minute bound is the model turn's
	// active-time budget on top of that. A follow-up turn gets a budget of its
	// own, so cancel is whichever turn's is current.
	ctx, cancel := context.WithTimeout(job.ctx, managedTurnBudget)
	defer func() { cancel() }()
	err := job.provider.Initialize(ctx)
	status := "failed"
	thread := ""
	configured := false
	unresolvedEnd := false
	if err == nil {
		var encoded []byte
		// The adapter's own description, flattened, with the digest of the harness
		// written for this attempt beside it when there is one. The string is
		// still the effective configuration it always was; the key is additive
		// and absent without a harness.
		encoded, err = json.Marshal(struct {
			codingagent.Effective
			HarnessDigest string `json:"harness_digest,omitempty"`
		}{job.provider.Effective(), job.harnessDigest})
		if err == nil {
			job.configuration = string(encoded)
			thread = job.provider.Effective().Thread.ID
			var readyReceipt json.RawMessage
			readyReceipt, err = r.protocolReceipt(ctx, job, "ready", thread, nil)
			configured = err == nil
			if configured && len(readyReceipt) > 0 {
				job.mu.Lock()
				job.threadID = thread
				job.readyActivation = append(json.RawMessage(nil), readyReceipt...)
				job.mu.Unlock()
				r.saveJobManifest(job, false, "")
			}
		}
	}
	signalInit()
	if err == nil {
		job.startedFirstTurn()
		err = job.provider.StartTurn(ctx, withHarnessNote(brief, job.harnessFile))
	}
	var turn *string
	lastCheckpoint := time.Time{}
	for err == nil {
		e, readErr := r.await(ctx, job)
		if readErr != nil {
			if job.detached.Load() {
				return
			}
			if ctx.Err() != nil {
				err = ctx.Err()
				break
			}
			// A decision was saved, or the earliest unanswered callback reached
			// its own deadline. Read decisions before declaring the expiry, so
			// one that landed in time is delivered.
			if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				if err = r.decisions(ctx, job); err != nil {
					break
				}
				if err = r.callbackExpiry(job); err != nil {
					break
				}
				continue
			}
			err = readErr
			break
		}
		changed := false
		if e.Text != "" {
			remaining := job.outputLimit() - job.output.Len()
			if remaining < 0 {
				remaining = 0
			}
			text := e.Text
			if len(text) > remaining {
				// Cut at a whole escape: the seam has already escaped this text.
				text = codingagent.CutNeutralised(text, remaining)
				job.truncated = true
			}
			if text != "" {
				job.output.WriteString(text)
				changed = true
			}
		}
		if noteTools(job, e.Tools) {
			changed = true
		}
		checkpointed := false
		if e.TurnID != "" && turn == nil {
			v := e.TurnID
			turn = &v
			job.mu.Lock()
			job.turnID = v
			job.mu.Unlock()
			err = r.protocol(ctx, job, "running", thread, turn)
			checkpointed = true
			lastCheckpoint = time.Now()
			r.saveJobManifest(job, false, "")
			if err != nil {
				break
			}
		}
		if e.Request != nil {
			if turn == nil {
				v := e.Request.TurnID
				turn = &v
				err = r.protocol(ctx, job, "running", thread, turn)
				checkpointed = true
				lastCheckpoint = time.Now()
				if err != nil {
					break
				}
			}
			id, eid := generationID()
			if eid != nil {
				err = eid
				break
			}
			requestID, eid := generationID()
			if eid != nil {
				err = eid
				break
			}
			capture := store.DecisionRequest{ID: id, RequestID: requestID, RunID: job.id, OwnerID: job.owner, SessionID: job.session, ProviderThreadID: e.Request.ThreadID, ProviderTurnID: e.Request.TurnID, ProtocolRequestID: e.Request.ID, Kind: e.Request.Kind, Payload: e.Request.Payload, Deadline: e.Request.ExpiresAt.Unix()}
			_, err = r.client.CreateDecision(ctx, capture)
			if err != nil {
				break
			}
			job.mu.Lock()
			job.callbacks[e.Request.ID] = &managedCallback{request: *e.Request, captured: capture}
			job.mu.Unlock()
			// A decision can already be saved by the time the row exists.
			if err = r.decisions(ctx, job); err != nil {
				break
			}
		}
		// Once one request went unanswered, the next is not waited for, and is
		// denied before anybody is shown it.
		shown := e.Request
		if shown != nil {
			if callback := job.callbacks[shown.ID]; callback != nil {
				if session, ok := refuserFor(job); ok && job.unanswered && !callback.delivered {
					if err = r.refuse(ctx, job, session, callback); err != nil {
						break
					}
				}
				if callback.refused {
					shown = nil
				}
			}
		}
		if e.Text != "" || len(e.Tools) > 0 || shown != nil || e.ResolvedID != "" || e.CancelledID != "" || e.Status != "" || e.TurnID != "" {
			se := ManagedStreamEvent{
				TurnID:           e.TurnID,
				Text:             e.Text,
				Status:           e.Status,
				ResolvedID:       e.ResolvedID,
				CancelledID:      e.CancelledID,
				Tools:            append([]codingagent.Tool(nil), e.Tools...),
				CostUSD:          e.CostUSD,
				TruncatedBySteps: e.TruncatedBySteps,
			}
			if shown != nil {
				decID := ""
				if cb := job.callbacks[shown.ID]; cb != nil {
					decID = cb.captured.ID
				}
				se.Request = &ManagedStreamRequest{
					ID:         shown.ID,
					DecisionID: decID,
					ThreadID:   shown.ThreadID,
					TurnID:     shown.TurnID,
					Kind:       shown.Kind,
					Payload:    shown.Payload,
					Digest:     shown.Digest,
					Questions:  append([]codingagent.Question(nil), shown.Questions...),
				}
			}
			job.pushStreamEvent(se)
		}
		if e.ResolvedID != "" {
			callback := job.callbacks[e.ResolvedID]
			if callback == nil {
				err = errors.New("provider resolved a request absent from durable capture")
				break
			}
			// Kept on failure: the run is ending, and the final settle still owes
			// the row a receipt.
			if err = r.resolve(ctx, job, callback, "resolved", "Provider confirmed callback resolution"); err != nil {
				break
			}
			job.mu.Lock()
			delete(job.callbacks, e.ResolvedID)
			job.mu.Unlock()
		}
		if e.CancelledID != "" {
			// A callback the provider withdrew before it was answered. One
			// already delivered has nothing to withdraw, and one never captured
			// is not ours to resolve.
			if callback := job.callbacks[e.CancelledID]; callback != nil && !callback.delivered {
				if err = r.resolve(ctx, job, callback, "cancelled", withdrawnReason); err != nil {
					break
				}
				job.mu.Lock()
				delete(job.callbacks, e.CancelledID)
				job.mu.Unlock()
			}
		}
		if job.pending.Load() {
			if err = r.decisions(ctx, job); err != nil {
				break
			}
		}
		if e.Status != "" {
			status = e.Status
			// A completed turn of a run prepared for follow-ups does not end the
			// run: it is checkpointed as still running and parked until the host
			// sends the next message, the idle budget runs out, or the run is
			// stopped. Any other status ends it as it always did.
			if status == "completed" && turn != nil && job.canContinue() {
				cancel() // the finished turn's active-time budget is spent
				resumed, halted, parkErr := r.awaitContinuation(job, thread, turn)
				if parkErr != nil {
					err, unresolvedEnd = parkErr, halted
					break
				}
				if resumed {
					job.unanswered = false // whoever sent the follow-up is there
					// Derived from the job's context, not from the finished turn's, so
					// nothing nests however many follow-ups a run takes.
					ctx, cancel = turnContext(job) //nolint:fatcontext // see above
					lastCheckpoint = time.Time{}
					continue
				}
			}
			break
		}
		if configured && turn != nil && changed && !checkpointed && time.Since(lastCheckpoint) >= outputCheckpoint {
			if err = r.protocol(ctx, job, "running", thread, turn); err != nil {
				break
			}
			lastCheckpoint = time.Now()
			r.saveJobManifest(job, false, "")
		}
	}
	if job.detached.Load() {
		return
	}
	exit, closeErr := job.provider.Close()
	err = errors.Join(err, closeErr)
	receiptCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if settleErr := r.settleCallbacks(receiptCtx, job, "The managed connection ended; callback delivery may be uncertain"); settleErr != nil {
		err = errors.Join(err, settleErr)
	}
	if err != nil {
		status = "failed"
		if errors.Is(err, context.Canceled) {
			status = "interrupted"
			job.mu.Lock()
			reason := job.cancelReason
			job.mu.Unlock()
			if reason != nil {
				err = errors.Join(reason, err)
			}
		}
	}
	if unresolvedEnd {
		// A follow-up whose delivery cannot be told from a lost one. The store
		// accepts unresolved from running; the run's reason carries the cause.
		status = "unresolved"
	}
	finalState := status
	protocolOK := false
	if configured {
		if protocolErr := r.protocol(receiptCtx, job, status, thread, turn); protocolErr != nil {
			err = errors.Join(err, protocolErr)
		} else {
			protocolOK = true
		}
		finalState = "" // The protocol record owns the initialized provider state.
	}
	outcome, code := runOutcome(exit, closeErr)
	// A hold taken by this finish is one a later Close may settle: the run is
	// revised then to what outcome would have been had the group been gone now.
	job.mu.Lock()
	job.revisableHold = true
	job.mu.Unlock()
	finishErr := r.finish(job, outcome, code, err, finalState, unconfirmedSession(job.provider, exit))
	// Arm only after finish has released the checkout, and never for a timeout.
	// A provider-reported failure and a clean stop both arm. The queued message
	// is snapshotted here: a follow that arrives after this is refused.
	if followTerminal(status, protocolOK, closeErr == nil, err, finishErr) {
		r.armFollow(job, thread)
	} else {
		job.mu.Lock()
		job.settled = true
		if job.followSet {
			job.followUnkept = true
		}
		job.mu.Unlock()
	}
}

// outputCheckpoint is how often a still-running turn writes its text and tool
// snapshot. The final protocol at Close is not gated by it. Tests shorten it.
var outputCheckpoint = time.Second

// managedTurnBudget is the model turn's active-time limit. Tests shorten it.
// Serve tests do not use t.Parallel.
var managedTurnBudget = 45 * time.Minute

const (
	maxManagedOutput = 131072
	maxManagedTools  = 64
	toolsMarker      = "\n[tools]\n"
)

// callbackWaitSlice caps how long await blocks on a single monotonic timer
// while an unanswered callback is open, so a host waking from OS sleep
// re-evaluates wall-clock expiry within one slice. Tests shorten it.
var callbackWaitSlice = time.Second

func (r *ManagedRunner) wallNow() time.Time {
	return r.nowTime().Round(0)
}

// await blocks on the provider until the next frame, a decision wake, or the
// earliest unanswered callback's own wall-clock deadline. With no callback
// open there is no timer: the read waits on the provider. A nil wake channel
// never fires.
func (r *ManagedRunner) await(ctx context.Context, job *managedJob) (codingagent.Event, error) {
	deadline := time.Time{}
	for _, callback := range job.callbacks {
		if callback.delivered {
			continue
		}
		if until := waitsUntil(job, callback); deadline.IsZero() || until.Before(deadline) {
			deadline = until
		}
	}
	if !deadline.IsZero() && !r.wallNow().Before(deadline) {
		return codingagent.Event{}, context.DeadlineExceeded
	}
	wakeCtx, stopWake := context.WithCancel(ctx)
	defer stopWake()
	if job.wake != nil {
		go func() {
			select {
			case <-job.wake:
				stopWake()
			case <-wakeCtx.Done():
			}
		}()
	}
	if deadline.IsZero() {
		return job.provider.Next(wakeCtx)
	}
	for {
		now := r.wallNow()
		if !now.Before(deadline) {
			return codingagent.Event{}, context.DeadlineExceeded
		}
		wait := deadline.Sub(now)
		if callbackWaitSlice > 0 && wait > callbackWaitSlice {
			wait = callbackWaitSlice
		}
		observe, cancel := context.WithTimeout(wakeCtx, wait)
		e, err := job.provider.Next(observe)
		cancel()
		if err == nil {
			return e, nil
		}
		if wakeCtx.Err() != nil {
			return codingagent.Event{}, wakeCtx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) && r.wallNow().Before(deadline) {
			continue
		}
		return codingagent.Event{}, err
	}
}

func (r *ManagedRunner) callbackExpiry(job *managedJob) error {
	now := r.wallNow()
	for _, callback := range job.callbacks {
		if !callback.delivered && !now.Before(storeExpiry(callback)) {
			return errors.New("the managed provider request expired without confirmation")
		}
	}
	return nil
}

// savedOutput is the record written by runs.protocol. The tool snapshot is
// appended only when the whole suffix fits in the existing output cap; a
// snapshot that would have to be cut mid-JSON is omitted and the record is
// marked truncated. The in-memory text is left unchanged.
func savedOutput(job *managedJob) (string, bool) {
	text := job.output.String()
	truncated := job.truncated
	if len(job.tools) == 0 {
		return text, truncated
	}
	// Tool.Input stays raw in the Event (see codingagent.neutraliseEvent); it is
	// neutralised here, where it is rendered, on a copy so merging keeps the raw value.
	rendered := make([]codingagent.Tool, len(job.tools))
	for i, tool := range job.tools {
		tool.Input = codingagent.NeutraliseToolInput(tool.Input)
		rendered[i] = tool
	}
	payload, err := json.Marshal(rendered)
	if err != nil {
		return text, true
	}
	suffix := toolsMarker + string(payload)
	if len(text)+len(suffix) > maxManagedOutput {
		return text, true
	}
	return text + suffix, truncated
}

// noteTools merges this frame's tools into the job snapshot, replacing by id
// and keeping a prior field when the new one is empty. Past maxManagedTools,
// further new ids are dropped and the output is marked truncated.
func noteTools(job *managedJob, incoming []codingagent.Tool) bool {
	changed := false
	for _, tool := range incoming {
		// Defence in depth for a provider that is not one of the adapters: the
		// adapters bound a tool before the seam escapes it, so the bound here is the
		// raw limit times codingagent.MaxEscapeGrowth, never the raw limit (which
		// would drop or cut a legitimately escaped tool). A tool with no valid ID is
		// dropped and the record marked truncated.
		tool, ok := codingagent.BoundRenderedTool(tool)
		if !ok {
			job.truncated = true
			continue
		}
		idx := -1
		for i := range job.tools {
			if job.tools[i].ID == tool.ID {
				idx = i
				break
			}
		}
		if idx >= 0 {
			merged := mergeTool(job.tools[idx], tool)
			if merged != job.tools[idx] {
				job.tools[idx] = merged
				changed = true
			}
			continue
		}
		if len(job.tools) >= maxManagedTools {
			job.truncated = true
			continue
		}
		job.tools = append(job.tools, tool)
		changed = true
	}
	return changed
}

func mergeTool(prev, next codingagent.Tool) codingagent.Tool {
	if next.Name == "" {
		next.Name = prev.Name
	}
	if next.Status == "" {
		next.Status = prev.Status
	}
	if next.ParentID == "" {
		next.ParentID = prev.ParentID
	}
	if next.Input == "" {
		next.Input = prev.Input
	}
	if next.Output == "" {
		next.Output = prev.Output
	}
	return next
}

func nudge(job *managedJob) {
	if job == nil {
		return
	}
	job.pending.Store(true)
	if job.wake == nil {
		return
	}
	select {
	case job.wake <- struct{}{}:
	default:
	}
}

// Wake asks the drive loop of a live run to read decisions now. An unknown or
// ended run is a no-op, and an empty id wakes every live job: a decision
// payload names the callback, not the run. It never fails the decision that
// triggered it.
type managedWakeParams struct {
	ID string `json:"id,omitempty"`
}

func (r *ManagedRunner) Wake(raw json.RawMessage) error {
	var in managedWakeParams
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &in) != nil {
		return errors.New("wake requires a managed run identity")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if in.ID == "" {
		for _, job := range r.jobs {
			nudge(job)
		}
		return nil
	}
	nudge(r.jobs[in.ID])
	return nil
}

// maxFollowMessage is the same bound StartTurn already enforces. The body cap
// leaves room for the JSON around that message.
const maxFollowMessage = 128 * 1024

// armedFollow is one queued message waiting for a new process. It is keyed by
// the run that queued it. The sidecar is the only copy: when that process
// exits, a message that was not launched is gone.
type armedFollow struct {
	threadID, message, provider, cwd, mode string
	taken                                  bool
	armedAt                                time.Time
}

type followResult struct {
	State         string               `json:"state"`
	ThreadID      string               `json:"thread_id,omitempty"`
	Message       string               `json:"message,omitempty"`
	Provider      string               `json:"provider,omitempty"`
	Cwd           string               `json:"cwd,omitempty"`
	Mode          string               `json:"mode,omitempty"`
	Events        []ManagedStreamEvent `json:"events,omitempty"`
	NextSeq       int64                `json:"next_seq,omitempty"`
	Ended         bool                 `json:"ended,omitempty"`
	Phase         string               `json:"phase,omitempty"`
	CheckoutLease string               `json:"checkout_lease,omitempty"`
}

// followTerminal reports whether a queued follow-up may be armed. A timeout is
// never armed, even when the provider state was recorded as failed. A
// provider-reported failure and a clean stop both arm when the close, the
// protocol receipt, and the store finish all succeeded.
func followTerminal(status string, protocolOK, closeOK bool, cause, finishErr error) bool {
	if !protocolOK || !closeOK || finishErr != nil {
		return false
	}
	if errors.Is(cause, context.DeadlineExceeded) {
		return false
	}
	switch status {
	case "completed", "failed", "interrupted":
		return true
	default:
		return false
	}
}

func managedID(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= 256 && !strings.ContainsRune(s, '\x00')
}

func followParent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var id string
	if json.Unmarshal(raw, &id) != nil || !managedID(id) {
		return "", errors.New("a follow-up names the run it continues")
	}
	return id, nil
}

func (r *ManagedRunner) followAvailable(id string) error {
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneFollowsLocked(now)
	f := r.follows[id]
	if f == nil {
		return errors.New("no follow-up is armed for that run")
	}
	if f.taken {
		return errors.New("that follow-up is already being launched")
	}
	return nil
}

func (r *ManagedRunner) followMessage(id, provider, cwd, mode string) (string, error) {
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneFollowsLocked(now)
	f := r.follows[id]
	if f == nil {
		return "", errors.New("no follow-up is armed for that run")
	}
	if f.taken {
		return "", errors.New("that follow-up is already being launched")
	}
	if f.provider != provider || f.cwd != cwd || f.mode != mode {
		return "", errors.New("the follow-up does not match this attempt")
	}
	return f.message, nil
}

func (r *ManagedRunner) takeFollow(id string) (string, bool) {
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneFollowsLocked(now)
	f := r.follows[id]
	if f == nil || f.taken || !managedID(f.threadID) {
		return "", false
	}
	f.taken = true
	return f.threadID, true
}

func (r *ManagedRunner) releaseFollow(id, thread string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.follows[id]
	if f != nil && f.threadID == thread {
		f.taken = false
	}
}

func (r *ManagedRunner) consumeFollow(id, thread string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.follows[id]
	if f != nil && f.threadID == thread {
		delete(r.follows, id)
	}
}

func (r *ManagedRunner) armFollow(job *managedJob, thread string) {
	job.mu.Lock()
	set, message := job.followSet, job.followMessage
	provider, cwd, mode := job.providerName, job.cwd, job.mode
	job.settled = true
	canArm := set && strings.TrimSpace(message) != "" && managedID(thread)
	if set && !canArm {
		job.followUnkept = true
	}
	job.mu.Unlock()
	if !canArm {
		return
	}
	now := r.nowTime()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.follows == nil {
		r.follows = make(map[string]*armedFollow)
	}
	r.pruneFollowsLocked(now)
	if r.follows[job.id] != nil {
		return
	}
	for maxArmedFollows > 0 && len(r.follows) >= maxArmedFollows {
		if !r.evictOldestUntakenFollowLocked() {
			break
		}
	}
	r.follows[job.id] = &armedFollow{threadID: thread, message: message, provider: provider, cwd: cwd, mode: mode, armedAt: now}
}

// Follow queues one message on a live run, or reports that queue. A second
// message while one is pending is refused. An empty message is a status read.
// The message is not sent on the process that is closing; the next attempt's
// StartTurn receives it after this run has released the checkout.
type managedFollowParams struct {
	ID       string  `json:"id"`
	Message  *string `json:"message,omitempty"`
	AfterSeq *int64  `json:"after_seq,omitempty"`
	WaitMS   int     `json:"wait_ms,omitempty"`
}

func (r *ManagedRunner) Follow(raw json.RawMessage) (followResult, error) {
	if len(raw) > maxFollowMessage+1024 || !utf8.Valid(raw) {
		return followResult{}, errors.New("a follow-up accepts one bounded, nonblank message")
	}
	var in managedFollowParams
	if err := decodeWireParams(raw, &in); err != nil || !managedID(in.ID) {
		return followResult{}, errors.New("follow-up requires a managed run identity")
	}
	if in.Message == nil {
		if in.AfterSeq != nil {
			return r.followStream(in.ID, *in.AfterSeq, in.WaitMS)
		}
		return r.followStatus(in.ID)
	}
	message := *in.Message
	if strings.TrimSpace(message) == "" || len(message) > maxFollowMessage {
		return followResult{}, errors.New("a follow-up accepts one bounded, nonblank message")
	}
	return r.queueFollow(in.ID, message)
}

func (r *ManagedRunner) followStream(id string, afterSeq int64, waitMS int) (followResult, error) {
	if afterSeq < 0 {
		return followResult{}, errors.New("after_seq must be non-negative")
	}
	if waitMS <= 0 {
		waitMS = defaultFollowWaitMS
	}
	if waitMS > maxFollowWaitMS {
		waitMS = maxFollowWaitMS
	}
	r.mu.Lock()
	job := r.jobs[id]
	r.mu.Unlock()
	if job == nil {
		return followResult{
			State:         "ended",
			Ended:         true,
			NextSeq:       afterSeq,
			CheckoutLease: "released",
		}, nil
	}

	collect := func() ([]ManagedStreamEvent, int64, bool, string, string, string, string, string, chan struct{}) {
		job.mu.Lock()
		defer job.mu.Unlock()
		if job.streamNotify == nil {
			job.streamNotify = make(chan struct{})
		}
		var out []ManagedStreamEvent
		for _, ev := range job.streamEvents {
			if ev.Seq > afterSeq {
				out = append(out, ev)
			}
		}
		ended := false
		select {
		case <-job.done:
			ended = true
		default:
		}
		lease := "active"
		if ended || job.settled {
			lease = "released"
		}
		return out, job.streamSeq, ended, job.phase, lease, job.providerName, job.cwd, job.mode, job.streamNotify
	}

	events, nextSeq, ended, phase, lease, provider, cwd, mode, notify := collect()
	if len(events) == 0 && !ended {
		timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
		select {
		case <-notify:
		case <-job.done:
		case <-timer.C:
		}
		timer.Stop()
		events, nextSeq, ended, phase, lease, provider, cwd, mode, _ = collect()
	}

	state := "streaming"
	if ended {
		state = "ended"
	}
	return followResult{
		State:         state,
		Provider:      provider,
		Cwd:           cwd,
		Mode:          mode,
		Events:        events,
		NextSeq:       nextSeq,
		Ended:         ended,
		Phase:         phase,
		CheckoutLease: lease,
	}, nil
}

func (r *ManagedRunner) queueFollow(id, message string) (followResult, error) {
	now := r.nowTime()
	r.mu.Lock()
	r.pruneFollowsLocked(now)
	closed := r.closed
	job := r.jobs[id]
	armed := r.follows[id]
	r.mu.Unlock()
	if closed {
		return followResult{}, errors.New("managed runner is closed")
	}
	if armed != nil {
		return followResult{}, errors.New("a follow-up is already queued for this run")
	}
	if job == nil {
		return followResult{}, errors.New("this host does not own the managed run")
	}
	select {
	case <-job.done:
		return followResult{}, errors.New("a follow-up can only be queued while the managed run is still going")
	default:
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if job.settled {
		return followResult{}, errors.New("a follow-up can only be queued while the managed run is still going")
	}
	if job.followSet {
		return followResult{}, errors.New("a follow-up is already queued for this run")
	}
	job.followSet = true
	job.followMessage = message
	return followResult{State: "queued", Message: message}, nil
}

func (r *ManagedRunner) followStatus(id string) (followResult, error) {
	now := r.nowTime()
	r.mu.Lock()
	r.pruneFollowsLocked(now)
	f := r.follows[id]
	job := r.jobs[id]
	var hist *runHistoryEntry
	if f == nil && job == nil {
		hist = r.lookupHistoryLocked(id, now)
	}
	r.mu.Unlock()
	if f != nil {
		state := "ready"
		if f.taken {
			state = "launching"
		}
		return followResult{State: state, ThreadID: f.threadID, Message: f.message, Provider: f.provider, Cwd: f.cwd, Mode: f.mode}, nil
	}
	if job != nil {
		job.mu.Lock()
		set, settled, unkept, message := job.followSet, job.settled, job.followUnkept, job.followMessage
		job.mu.Unlock()
		if set && !settled {
			return followResult{State: "queued", Message: message}, nil
		}
		if unkept {
			return followResult{}, errors.New("the follow-up was not kept; this run did not end in a way that can resume")
		}
	}
	if hist != nil && hist.followUnkept {
		return followResult{}, errors.New("the follow-up was not kept; this run did not end in a way that can resume")
	}
	return followResult{}, errors.New("no follow-up is queued for this run")
}

// sessionRefuser is a session that can be told no for a request nobody decided,
// after the request's time is up.
type sessionRefuser interface {
	Refuse(context.Context, codingagent.Request, string) error
}

// refuserFor is the session to deny unanswered requests on. Only an inspect run
// is carried on past one: every other run ends, as callbackExpiry says.
func refuserFor(job *managedJob) (sessionRefuser, bool) {
	if job.mode != "inspect" {
		return nil, false
	}
	session := job.provider
	if supervised, ok := session.(*supervisedSession); ok {
		session = supervised.inner
	}
	refuser, ok := session.(sessionRefuser)
	return refuser, ok
}

// refusedMessage is what the model is told, and refusedReason what is recorded.
const (
	refusedMessage = "Nobody answered this permission request. Carry on without it."
	refusedReason  = "Nobody answered in time; the request was denied"
)

// refusalLead is how long before its expiry an inspect run's callback stops
// being waited for: a decision saved by then can still be claimed and
// delivered. Tests shorten it.
var refusalLead = 10 * time.Second

// beforeRefusalWrite runs between reading a pending row and cancelling it, the
// moment a person's decision can still arrive. Tests use it.
var beforeRefusalWrite = func() {}

// storeExpiry is when the store stops taking a decision or a claim on the
// callback: its deadline is in whole seconds.
func storeExpiry(callback *managedCallback) time.Time {
	if callback.request.ExpiresAt.IsZero() {
		return time.Time{}
	}
	return time.Unix(callback.request.ExpiresAt.Unix(), 0)
}

// waitsUntil is when a callback stops being waited for.
func waitsUntil(job *managedJob, callback *managedCallback) time.Time {
	expiry := storeExpiry(callback)
	if expiry.IsZero() {
		return time.Time{}
	}
	if _, ok := refuserFor(job); ok {
		return expiry.Add(-refusalLead)
	}
	return expiry
}

// refuse denies one callback nobody decided. The row is cancelled first: the
// store then takes no decision on it, so a late approval has nowhere to go. A
// decision that arrived while the row was being read is delivered instead.
func (r *ManagedRunner) refuse(ctx context.Context, job *managedJob, session sessionRefuser, callback *managedCallback) error {
	id := callback.request.ID
	for attempt := 0; ; attempt++ {
		// Past its expiry a saved decision cannot be delivered, so it is
		// cancelled with the rest.
		pendingOnly := r.wallNow().Before(storeExpiry(callback))
		closed, err := r.settle(ctx, job, callback, pendingOnly, "cancelled", refusedReason)
		if closed {
			break
		}
		if attempt > 0 {
			return errors.Join(err, errors.New("an unanswered request could not be denied"))
		}
		if deliverErr := r.deliverDecided(ctx, job); deliverErr != nil {
			return errors.Join(err, deliverErr)
		}
		if callback.delivered || job.callbacks[id] != callback {
			return nil
		}
	}
	job.mu.Lock()
	callback.delivered = true // nothing more is awaited from a person
	callback.refused = true
	job.mu.Unlock()
	job.unanswered = true
	if err := session.Refuse(ctx, callback.request, refusedMessage); err != nil && !onlyWithdrawn(err) {
		return err
	}
	return nil
}

// refuseExpired denies, in an inspect run, every callback no longer waited for.
func (r *ManagedRunner) refuseExpired(ctx context.Context, job *managedJob) error {
	session, ok := refuserFor(job)
	if !ok {
		return nil
	}
	now := r.wallNow()
	for _, callback := range job.callbacks {
		if !callback.delivered && !now.Before(waitsUntil(job, callback)) {
			if err := r.refuse(ctx, job, session, callback); err != nil {
				return err
			}
			if callback.refused {
				job.pushStreamEvent(ManagedStreamEvent{CancelledID: callback.request.ID})
			}
		}
	}
	return nil
}

func (r *ManagedRunner) decisions(ctx context.Context, job *managedJob) error {
	job.pending.Store(false)
	if len(job.callbacks) == 0 {
		return nil
	}
	// Saved decisions first: one saved in time counts, however late it is read.
	if err := r.deliverDecided(ctx, job); err != nil {
		return err
	}
	return r.refuseExpired(ctx, job)
}

// deliverDecided writes every saved decision to the provider.
func (r *ManagedRunner) deliverDecided(ctx context.Context, job *managedJob) error {
	input, err := json.Marshal(struct {
		Run   string `json:"run_id"`
		State string `json:"state"`
		Limit int    `json:"limit"`
	}{job.id, "decided", 32})
	if err != nil {
		return err
	}
	raw, err := r.client.Workbench(ctx, "decisions.list", input)
	if err != nil {
		return err
	}
	var page struct {
		Items []struct {
			ID       string  `json:"id"`
			Revision int64   `json:"revision"`
			Request  string  `json:"protocol_request_id"`
			Decision string  `json:"decision"`
			Answer   *string `json:"answer"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &page) != nil {
		return errors.New("invalid saved decisions")
	}
	for _, item := range page.Items {
		callback := job.callbacks[item.Request]
		if callback == nil || callback.captured.ID != item.ID {
			return errors.New("saved decision belongs to another live callback")
		}
		// An inspect run denies this one below: it can no longer be delivered.
		if _, ok := refuserFor(job); ok && !r.wallNow().Before(storeExpiry(callback)) {
			continue
		}
		response := codingagent.Response{Decision: item.Decision}
		if item.Decision == "answer" {
			if item.Answer == nil {
				return errors.New("saved question has no answer")
			}
			if len(callback.request.Questions) == 1 {
				response.Answers = map[string][]string{callback.request.Questions[0].ID: {*item.Answer}}
			} else if json.Unmarshal([]byte(*item.Answer), &response.Answers) != nil {
				return errors.New("multiple questions require answers keyed by question identity")
			}
		}
		withdrawn, err := r.answer(ctx, job, callback, response, item.Revision)
		if withdrawn {
			if err = r.resolve(ctx, job, callback, "cancelled", withdrawnReason); err != nil {
				return err
			}
			job.mu.Lock()
			delete(job.callbacks, item.Request)
			job.mu.Unlock()
			continue
		}
		if err != nil {
			return err
		}
		// Respond succeeded, so the decision is delivered. Recorded now rather
		// than waiting for a provider confirmation: only Codex sends one, and a
		// Claude approval was otherwise left live until the run ended and then
		// recorded as cancelled, the opposite of what happened.
		job.mu.Lock()
		callback.delivered = true
		job.mu.Unlock()
		job.unanswered = false // a person is there again
		if err = r.resolve(ctx, job, callback, "resolved", deliveredReason); err != nil {
			return err
		}
	}
	return nil
}

// answer delivers one saved decision: the adapter's check, the durable claim,
// then the write. The provider can withdraw the callback at either end of that
// (the turn finishing between the check and the write is the second), and both
// are the same benign outcome: withdrawn is true and err is the adapter's
// ErrCallbackWithdrawn, which the caller records as a cancelled decision and
// carries on. Any other error is returned with withdrawn false.
func (r *ManagedRunner) answer(ctx context.Context, job *managedJob, callback *managedCallback, response codingagent.Response, revision int64) (withdrawn bool, err error) {
	id, err := generationID()
	if err != nil {
		return false, err
	}
	if err = job.provider.ValidateResponse(callback.request, response); err != nil {
		return onlyWithdrawn(err), err
	}
	if _, err = r.client.ClaimDecision(ctx, callback.captured, id, revision); err != nil {
		return false, err
	}
	if err = job.provider.Respond(ctx, callback.request, response); err != nil {
		return onlyWithdrawn(err), err
	}
	return false, nil
}

// onlyWithdrawn reports whether err is the adapter's withdrawal and nothing
// else: it may carry context (a single %w wrap), but an error joined to it
// (errors.Join, a second %w) is a different failure the withdrawal must not
// swallow.
func onlyWithdrawn(err error) bool {
	for err != nil {
		if err == codingagent.ErrCallbackWithdrawn { //nolint:errorlint // identity is the point: errors.Is would match a joined error
			return true
		}
		wrapped, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = wrapped.Unwrap()
	}
	return false
}

// deliveredReason is the receipt for a decision written to the provider.
const deliveredReason = "Decision delivered to the provider"

// withdrawnReason is the receipt for a callback the provider cancelled.
const withdrawnReason = "The provider withdrew the request before it was answered"

func (r *ManagedRunner) resolve(ctx context.Context, job *managedJob, callback *managedCallback, state, reason string) error {
	_, err := r.settle(ctx, job, callback, false, state, reason)
	return err
}

// settle closes a callback's row and reports whether it is closed afterwards.
// With pendingOnly a row somebody has decided is left open.
func (r *ManagedRunner) settle(ctx context.Context, job *managedJob, callback *managedCallback, pendingOnly bool, state, reason string) (bool, error) {
	input, err := json.Marshal(struct {
		ID string `json:"id"`
	}{callback.captured.ID})
	if err != nil {
		return false, err
	}
	raw, err := r.client.Workbench(ctx, "decisions.get", input)
	if err != nil {
		return false, err
	}
	var row struct {
		Item struct {
			Revision int64  `json:"revision"`
			State    string `json:"state"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &row) != nil {
		return false, errors.New("invalid callback receipt")
	}
	if row.Item.State == "resolved" || row.Item.State == "cancelled" {
		return true, nil
	}
	if pendingOnly && row.Item.State != "pending" {
		return false, nil
	}
	if pendingOnly {
		beforeRefusalWrite()
	}
	id, err := generationID()
	if err != nil {
		return false, err
	}
	input, err = json.Marshal(struct {
		ID       string `json:"id"`
		Request  string `json:"request_id"`
		Revision int64  `json:"expected_revision"`
		Owner    string `json:"owner_id"`
		Session  string `json:"session_id"`
		State    string `json:"state"`
		Reason   string `json:"reason"`
	}{callback.captured.ID, id, row.Item.Revision, job.owner, job.session, state, reason})
	if err != nil {
		return false, err
	}
	_, err = r.client.Workbench(ctx, "decisions.resolve", input)
	return err == nil, err
}

// finish records the end of a run. unconfirmed is the session whose process is
// not confirmed gone (see unconfirmedSession), nil when it is, or when the run has no
// session to ask again (a factory that failed owns its own cleanup).
func (r *ManagedRunner) finish(job *managedJob, outcome string, code *int, cause error, providerState string, unconfirmed ManagedSession) error {
	// Before anything is recorded, and whatever the run's end: the checkout is
	// given back without the harness block. A restore that fails is part of the
	// reason the run is recorded with, typed, because a block left behind is a
	// change in the checkout the agent did not make. Its record is kept (see
	// recoverPendingHarness), and why is kept beside it for HarnessBusy.
	//
	// The exception is a process not confirmed gone: it may be reading and
	// writing the instruction file, and a restore is a read and then a write over
	// it, so it would overwrite the agent's edit in between and give the checkout
	// to the next run while the agent may still be in it. The block and its record
	// stay, the checkout is held (holdCheckout), and the run is recorded
	// unresolved, as the caller already records it. A run with no block is held
	// the same way, with nothing to leave in place: what it would give the next
	// run is a checkout an agent, or a tool the agent started, may still be
	// writing.
	m := job.takeMaterialised()
	if unconfirmed != nil && r.holdCheckout(job, unconfirmed, m) {
		r.saveJobManifest(job, true, "")
		// A harness run says what it left behind. A plain run left nothing, and its
		// reason stays what failed; the hold is told by the refusals (holdMessage).
		if m != nil {
			cause = errors.Join(cause, errors.New("the agent process is not confirmed to have exited, so its harness block was left in the checkout and the checkout is held"))
		}
	} else {
		job.mu.Lock()
		checkoutRoot := job.checkout
		job.mu.Unlock()
		_ = removeCheckoutHold(checkoutRoot)
		r.deleteManifest(job.id)
		if restoreErr := m.Restore(); restoreErr != nil {
			cause = errors.Join(cause, restoreErr)
			job.mu.Lock()
			info, root := job.checkoutInfo, job.checkout
			job.mu.Unlock()
			r.settleBlocked(info, root, job.id, fmt.Errorf("run %s: %w", job.id, restoreErr))
		}
	}
	_, storeErr := r.recordRun(job, outcome, code, cause, providerState)
	job.mu.Lock()
	job.phase = outcome
	job.err = errors.Join(cause, storeErr)
	job.mu.Unlock()
	return storeErr
}

// runOutcome is how a run whose provider was closed is recorded: exited, with the
// agent's code, when Close reaped it and had nothing to add, else unresolved.
// Provider failure and callback uncertainty do not imply that a reaped process is
// alive. Their reasons are preserved; task acceptance remains separate.
func runOutcome(exit codingagent.Exit, closeErr error) (string, *int) {
	if !exit.Reaped || closeErr != nil {
		return "unresolved", nil
	}
	if exit.Code < 0 {
		return "exited", nil
	}
	code := exit.Code
	return "exited", &code
}

// recordRun is the one place a run's end is written to the store (runs.finish),
// for finish and for the revision of a held run alike. from, when given, are the
// states the stored run must still be in: a run in any other state has been
// finalised by someone and is not rewritten (written is false, the error nil).
func (r *ManagedRunner) recordRun(job *managedJob, outcome string, code *int, cause error, providerState string, from ...string) (written bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, _, err := r.run(ctx, job.id)
	if err != nil {
		return false, err
	}
	if len(from) > 0 && !slices.Contains(from, run.State) {
		return false, nil
	}
	reason := "Managed provider connection ended; task acceptance requires review"
	if cause != nil {
		reason = r.failureText(cause)
		if len(reason) > 2048 {
			reason = reason[:2048]
			for !utf8.ValidString(reason) {
				reason = reason[:len(reason)-1]
			}
		}
	}
	id, err := generationID()
	if err != nil {
		return false, err
	}
	input, err := json.Marshal(struct {
		ID            string `json:"id"`
		Request       string `json:"request_id"`
		Revision      int64  `json:"expected_revision"`
		Owner         string `json:"owner_id"`
		Session       string `json:"session_id"`
		Outcome       string `json:"outcome"`
		Exit          *int   `json:"exit_code"`
		Reason        string `json:"reason"`
		ProviderState string `json:"provider_state,omitempty"`
	}{job.id, id, run.Revision, job.owner, job.session, outcome, code, reason, providerState})
	if err != nil {
		return false, err
	}
	if _, err = r.client.Workbench(ctx, "runs.finish", input); err != nil {
		return false, err
	}
	return true, nil
}

type managedStopParams struct {
	ID string `json:"id"`
}

func (r *ManagedRunner) Stop(raw json.RawMessage) error {
	if len(raw) > 1024 {
		return errors.New("stop params exceed 1024 bytes")
	}
	var in ManagedStopParams
	if err := decodeWireParams(raw, &in); err != nil {
		return err
	}
	if in.ID == "" {
		return errors.New("stop requires a managed run identity")
	}
	r.mu.Lock()
	job := r.jobs[in.ID]
	r.mu.Unlock()
	if job == nil {
		return runEnded("this host does not own the managed run")
	}
	select {
	case <-job.done:
		return runEnded("the managed run has already ended")
	default:
	}
	job.cancel()
	return nil
}

// Close cancels every run and waits for them to finish. One deadline covers all
// the jobs together, not one per job: the runs are cancelled at once and reap in
// parallel, so the slowest of them is what the wait is for. The deadline is
// codingagent.CloseBudget (the longest a connection's own close can take) plus
// closeMargin for the run's bookkeeping after it, so a run that is still within its
// reap budget is not reported unresolved.
func (r *ManagedRunner) Close() error {
	r.mu.Lock()
	r.closed = true
	if r.maviEvictTimer != nil {
		r.maviEvictTimer.Stop()
		r.maviEvictTimer = nil
	}
	mg := r.memguard
	refresher := r.forgeRefresher
	r.forgeRefresher = nil
	if r.reapStop != nil {
		r.stopOnce.Do(func() { close(r.reapStop) })
	}
	var jobs []*managedJob
	for _, j := range r.jobs {
		jobs = append(jobs, j)
		j.cancel()
	}
	r.mu.Unlock()
	refresher.Stop()
	maviEntries := r.closeMaviSessions()
	if mg != nil {
		_ = mg.Close()
	}
	deadline := time.NewTimer(managedCloseWait())
	defer deadline.Stop()
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-deadline.C:
			return fmt.Errorf("managed shutdown remains unresolved for run %s", j.id)
		}
	}
	for _, entry := range maviEntries {
		select {
		case <-entry.done:
		case <-deadline.C:
			return fmt.Errorf("managed shutdown remains unresolved for mavi session %s", entry.id)
		}
	}
	return nil
}
