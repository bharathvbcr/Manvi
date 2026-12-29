package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

// work.verify.task answers one question for a board task: is it really done,
// judged by evidence this process gathers itself rather than by the agent's
// word. It runs the operator's verification command and the rigor gates over
// the paths git says changed, asks DevMap which tests reach them, and has a
// read-only critic score each acceptance criterion.
//
// Authority. The op is host-plane: it is registered only by WorkbenchModule,
// which the owning host enables explicitly, and it is not an agent tool. It
// runs no command that arrives in the request. The only command it executes is
// VerifyDeps.Command, which the host takes from operator scope (see
// operatorVerifyCommand in cmd/manvi); the request names a worktree, two
// revisions and a board item, and nothing else.
//
// Shape. Verification outlives a lane request, whose deadline is a minute, so
// it follows the enhancement pattern: validate, durably claim, answer at once
// with the claimed record, and run on a job context of its own. Progress and
// the verdict are read back through work.verify.get.
//
// Ownership. A running record names the process that claimed it, beside the
// record and not in it (verifyOwner). Only that process settles a running record
// as "the process ended", and any other process does so only once the owner's
// pid and start time show it is gone (ownerEnded). A reader in a second process
// leaves a live owner's record running.
//
// Outcome. passed, failed or degraded, never a quiet fourth state. Passed
// requires every check the verification was set up to run to have run and every
// criterion to be met; a check that could not run degrades the verdict, and a
// defect found fails it whatever else could not run. "Every check" is those
// configured: with no MANVI_VERIFY_COMMAND (the default) no test or build runs,
// and a verification passes on the path-scoped gates alone. The record says so
// in rigor.source ("path-scoped gates" rather than "operator verification
// command"), so a reader can tell a pass that ran the project's own check from
// one that did not.

const (
	// OpVerifyTask starts, or replays, one verification.
	OpVerifyTask = "work.verify.task"
	// OpVerifyGet reads a verification record.
	OpVerifyGet = "work.verify.get"
	// OpVerifyCancel cancels a running verification job and releases its lease.
	OpVerifyCancel = "work.verify.cancel"

	// verifyEvidenceType is the dc-store evidence type a record is stored under.
	// Evidence rows are append-only; the newest row for a request_id is its
	// current state.
	verifyEvidenceType = "work.verify.task"
	// verifyRunSandbox labels the dc-store verification run row.
	verifyRunSandbox = "work.verify.task"

	// DefaultVerifyTimeout bounds one verification job end to end.
	DefaultVerifyTimeout = 15 * time.Minute
	// verifyMaxActive bounds concurrent verification jobs. Each holds a critic
	// turn and a verification command, so the bound is on cost, not on memory.
	verifyMaxActive = 4
	// verifyMaxAutoPerTask bounds automatic ("auto-*") verification runs per
	// task, mirroring GitPulse's desktop admission gate. Manual verifications
	// ("manual-*") are not subject to this cap.
	verifyMaxAutoPerTask = 3
	// autoVerifyRequestPrefix identifies unattended automatic verification
	// requests started by the background verification driver.
	autoVerifyRequestPrefix = "auto-"

	// maxVerifyChanged bounds how many changed paths one verification collects.
	// Past it the change set is reported as capped and the verdict degrades;
	// the paths beyond are counted, never silently dropped.
	maxVerifyChanged = 2000
	// maxVerifyGitOutput bounds one git listing read into memory.
	maxVerifyGitOutput = 8 << 20
	// maxVerifyDiffPrompt bounds the diff text handed to the critic.
	maxVerifyDiffPrompt = 32 << 10
	// maxVerifyDiffRead bounds the diff read before secret files are left out
	// of it and it is cut to maxVerifyDiffPrompt.
	maxVerifyDiffRead = 4 << 20
	// maxVerifyCriterionRunes bounds one criterion's text in a record and prompt.
	maxVerifyCriterionRunes = 1000
	// maxVerifyCriteria bounds how many criteria one verification judges.
	maxVerifyCriteria = 50

	// maxVerifyRecordBytes keeps a stored record under what one dcstore
	// argument carries (Linux caps a single argument at 128 KiB).
	maxVerifyRecordBytes = 60 << 10
)

// Verification outcomes.
const (
	VerifyPassed   = devcouncil.VerdictPassed
	VerifyFailed   = devcouncil.VerdictFailed
	VerifyDegraded = devcouncil.VerdictDegraded
)

// Verification states.
const (
	verifyRunning = "running"
	verifySettled = "settled"
)

// VerifyCritic runs one read-only critic turn and returns its final answer.
//
// The implementation owns read-only enforcement: it must give the critic a
// tool registry without write tools, not a registry it is asked not to use.
// worktree is the canonical root the verification judges. The implementation
// rebuilds the reads of that worktree (files, git, code graph, grep) for it and
// refuses a root that is not a git work tree; what else it takes from the
// process (policy rules, MCP and plugin tools, the repository map) is the
// implementation's to state.
// criteria is the number of acceptance criteria the prompt asks it to judge, so
// the implementation can state the verdict contract that matches.
type VerifyCritic interface {
	Judge(ctx context.Context, worktree, prompt string, criteria int) (string, error)
}

// VerifyDeps is everything a VerifyRunner takes from its host.
type VerifyDeps struct {
	// Client is the profile store holding the board item and the record.
	Client *store.Client
	// Critic judges the acceptance criteria.
	Critic VerifyCritic
	// Command is the operator's verification command, taken from operator
	// scope. Empty means none is configured, and the check runs without one.
	Command string
	// VerifierBinary and CoverageFile configure the rigor gates.
	VerifierBinary string
	// VerifierChosen says the person named VerifierBinary.
	VerifierChosen bool
	// VerifierRefused, when set, says why the person's setting runs nothing.
	VerifierRefused string
	CoverageFile    string
	// Devmap returns the code-intelligence client for a worktree.
	Devmap func(ctx context.Context, root string) DevmapClient
	// Lease, when set, takes the worktree in the managed runner's checkout table
	// for the life of the job: it refuses the verification when a managed harness
	// block may be in the worktree, and while the lease is held a managed harness
	// prepare on the worktree is refused. Nil means none is known (no managed
	// lane). See ManagedRunner.Lease.
	Lease CheckoutLease
	// NewVerifier builds the path verifier for a worktree. Nil uses
	// devcouncil.NewPathVerifier.
	NewVerifier func(root, verifierBinary, coverageFile string) (devcouncil.PathChecker, error)
	// Timeout bounds one job. Zero means DefaultVerifyTimeout.
	Timeout time.Duration
	// MaxAutoPerTask bounds unattended "auto-*" verifications per task.
	// Zero means verifyMaxAutoPerTask. Manual requests are never capped.
	MaxAutoPerTask int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// BudgetKey, when set, verifies work.verify.task budget_envelope tokens and
	// requires a valid envelope on every new verification.
	BudgetKey *[32]byte
	// RequireBudgetEnvelope forces verification requests to supply a valid
	// signed budget_envelope even when BudgetKey is resolved from WAYLODE_BUDGET_KEY_PATH.
	RequireBudgetEnvelope bool
	// CreditAuthorizer, when set, authorizes metered verification spend
	// fail-closed against `gitpulse-relay`.
	CreditAuthorizer RelayCreditAuthorizer
	// CreditAuthorizerProvider, when set, dynamically resolves the fail-closed
	// relay credit authorizer on each verification call. Returning nil disables
	// relay credit enforcement for that call. Takes precedence over
	// CreditAuthorizer when non-nil.
	CreditAuthorizerProvider func() RelayCreditAuthorizer
}

// VerifyRunner owns verification jobs. Storage claims make a request replay
// the same record after a lost reply; the in-process job table tells a replay
// whether this process is running the job, and the claim's owner (verifyOwner)
// whether the process that is has ended.
type VerifyRunner struct {
	deps  VerifyDeps
	owner verifyOwner

	mu     sync.Mutex
	jobs   map[string]*verifyJob // request_id -> live job
	closed bool
	wg     sync.WaitGroup
}

type verifyJob struct {
	itemID string
	cancel context.CancelFunc
	done   chan struct{}
}

// NewVerifyRunner validates deps and returns a runner.
func NewVerifyRunner(deps VerifyDeps) (*VerifyRunner, error) {
	if deps.Client == nil || nilInterface(deps.Critic) || deps.Devmap == nil {
		return nil, errors.New("verify runner requires storage, a critic and a devmap client source")
	}
	if deps.NewVerifier == nil {
		deps.NewVerifier = func(root, binary, coverage string) (devcouncil.PathChecker, error) {
			return devcouncil.NewPathVerifier(root, binary, coverage)
		}
	}
	if deps.Timeout <= 0 {
		deps.Timeout = DefaultVerifyTimeout
	}
	if deps.MaxAutoPerTask <= 0 {
		deps.MaxAutoPerTask = verifyMaxAutoPerTask
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &VerifyRunner{deps: deps, owner: currentVerifyOwner(), jobs: map[string]*verifyJob{}}, nil
}

// VerifyTaskParams is the work.verify.task request. It carries no command, no
// path list and no criteria: the changed paths come from git and the criteria
// from the stored board item.
type VerifyTaskParams struct {
	RequestID         string `json:"request_id"`
	ItemID            string `json:"item_id"`
	Worktree          string `json:"worktree"`
	Base              string `json:"base"`
	Head              string `json:"head"`
	BudgetEnvelope    string `json:"budget_envelope,omitempty"`
	EstimatedCostNano uint64 `json:"estimated_cost_nano,omitempty"`
}

// VerifyGetParams is the work.verify.get request.
type VerifyGetParams struct {
	ItemID    string `json:"item_id"`
	RequestID string `json:"request_id,omitempty"`
}

// VerifyCancelParams is the work.verify.cancel request.
type VerifyCancelParams struct {
	RequestID string `json:"request_id"`
}

// VerifyCancelResult is the work.verify.cancel answer.
type VerifyCancelResult struct {
	RequestID string `json:"request_id"`
	Cancelled bool   `json:"cancelled"`
}

// VerifyChanges describes the change set the verdict is about.
type VerifyChanges struct {
	// Paths are the changed paths examined, capped at what a record holds.
	Paths []string `json:"paths"`
	// Total counts every changed path git reported, including those past the
	// cap. Paths is a sample whenever Total exceeds its length.
	Total     int `json:"total"`
	Untracked int `json:"untracked"`
	// Capped is true when more paths changed than were collected.
	Capped bool `json:"capped"`
}

// VerifyRigor is the VerifyPaths result, bounded for storage.
type VerifyRigor struct {
	Verdict      string   `json:"verdict"`
	Source       string   `json:"source"`
	Examined     int      `json:"examined"`
	Findings     []string `json:"findings"`
	Degraded     []string `json:"degraded"`
	Omitted      []string `json:"omitted"`
	OmittedTotal int      `json:"omitted_total"`
}

// VerifyTests is what DevMap said about the tests that reach the change.
type VerifyTests struct {
	Candidates []string `json:"candidates"`
	Total      int      `json:"total"`
	// Truncated and WalkIncomplete are DevMap's own completeness signals. Either
	// one makes Candidates a lower bound and degrades the verdict.
	Truncated      bool   `json:"truncated"`
	WalkIncomplete string `json:"walk_incomplete"`
	IndexFresh     bool   `json:"index_fresh"`
	Generation     int    `json:"generation"`
	Queried        bool   `json:"queried"`
}

// VerifyCriterion is one acceptance criterion's finding.
type VerifyCriterion struct {
	Index    int      `json:"index"`
	Text     string   `json:"text"`
	Status   string   `json:"status"`
	Findings []string `json:"findings"`
}

// VerifyRecord is one verification, claimed and then settled.
type VerifyRecord struct {
	RequestID string `json:"request_id"`
	ItemID    string `json:"item_id"`
	RunID     string `json:"run_id"`
	State     string `json:"state"`
	// Outcome is empty while State is running.
	Outcome    string            `json:"outcome"`
	Worktree   string            `json:"worktree"`
	Base       string            `json:"base"`
	Head       string            `json:"head"`
	StartedAt  string            `json:"started_at"`
	FinishedAt string            `json:"finished_at"`
	Changes    VerifyChanges     `json:"changes"`
	Rigor      *VerifyRigor      `json:"rigor"`
	Tests      *VerifyTests      `json:"tests"`
	Criteria   []VerifyCriterion `json:"criteria"`
	// Degraded names every check that was owed and did not run or could not be
	// trusted. A passed record has none.
	Degraded       []string `json:"degraded"`
	CriticSummary  string   `json:"critic_summary"`
	CriticReadOnly bool     `json:"critic_read_only"`
}

// VerifyResult is what both ops answer.
type VerifyResult struct {
	Record VerifyRecord `json:"record"`
	// Replayed is true when the request was already known and nothing new was
	// started.
	Replayed bool `json:"replayed"`
}

func (p VerifyTaskParams) validate() error {
	for name, value := range map[string]string{
		"request_id": p.RequestID, "item_id": p.ItemID, "worktree": p.Worktree, "base": p.Base, "head": p.Head,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s is required", name)
		}
		if len(value) > 4096 || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\n\r") {
			return fmt.Errorf("%s is not a usable string", name)
		}
	}
	if len(p.RequestID) > 128 || len(p.ItemID) > 128 {
		return errors.New("request_id and item_id are at most 128 bytes")
	}
	if !filepath.IsAbs(p.Worktree) || filepath.Clean(p.Worktree) != p.Worktree {
		return errors.New("worktree must be a clean absolute path")
	}
	for _, rev := range []string{p.Base, p.Head} {
		if strings.HasPrefix(rev, "-") {
			return errors.New("base and head must be revisions, not options")
		}
	}
	return nil
}

// Start validates and durably claims one verification, then runs it on a job
// context that outlives the request. A request_id already known replays its
// record; nothing is run twice.
func (r *VerifyRunner) Start(ctx context.Context, raw json.RawMessage) (VerifyResult, error) {
	var params VerifyTaskParams
	if err := decodeOptionalWireParams(raw, &params); err != nil {
		return VerifyResult{}, &store.WorkbenchError{Code: "invalid_input", Message: err.Error()}
	}
	if err := params.validate(); err != nil {
		return VerifyResult{}, &store.WorkbenchError{Code: "invalid_input", Message: err.Error()}
	}
	// The worktree is the only root this job reads. It must exist and be the
	// top of a git work tree; nothing falls back to the process's directory.
	root, e := canonicalRepoRoot(ctx, "worktree", params.Worktree)
	if e != nil {
		return VerifyResult{}, e
	}
	// What is verified is the agent's diff. While a managed harness block is in
	// the worktree the diff is not, so the check refuses and does not judge it;
	// and while this job reads the diff, a harness prepare on the worktree is
	// refused. The lease is the same table entry for both, held until the job
	// ends: every return below gives it back, and the job's goroutine takes it
	// over once it exists.
	release := func() {}
	if lease := r.deps.Lease; lease != nil {
		held, e := lease(root)
		if e != nil {
			return VerifyResult{}, e
		}
		release = held
	}
	handedOver := false
	defer func() {
		if !handedOver {
			release()
		}
	}()

	// One claim at a time. The check-then-write below is not atomic in storage,
	// so two identical requests must not both find nothing and both claim.
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		msg := "the verification worker is closed"
		return VerifyResult{}, &workbenchTypedError{
			wire: &Error{Code: ErrClosed, Message: msg, Retryable: false, Reason: ReasonRunnerClosed},
			wb:   &store.WorkbenchError{Code: "closed", Message: msg},
		}
	}
	if known, err := r.lookupLocked(ctx, params.ItemID, params.RequestID); err != nil {
		return VerifyResult{}, err
	} else if known != nil {
		if known.Worktree != params.Worktree || known.Base != params.Base || known.Head != params.Head {
			return VerifyResult{}, &store.WorkbenchError{Code: "request_conflict",
				Message: "request_id was already used for a different worktree or revision range"}
		}
		return VerifyResult{Record: *known, Replayed: true}, nil
	}
	if len(r.jobs) >= verifyMaxActive {
		msg := "too many verifications are running"
		return VerifyResult{}, &workbenchTypedError{
			wire: &Error{Code: ErrBusy, Message: msg, Retryable: true, Reason: ReasonVerifyCapReached, RetryAfterMs: retryAfterSessionCapMs},
			wb:   &store.WorkbenchError{Code: "busy", Message: msg},
		}
	}
	if strings.HasPrefix(params.RequestID, autoVerifyRequestPrefix) {
		count, err := r.countAutoAttemptsLocked(ctx, params.ItemID)
		if err != nil {
			return VerifyResult{}, err
		}
		if count >= r.deps.MaxAutoPerTask {
			return VerifyResult{}, &store.WorkbenchError{
				Code: "budget_exceeded",
				Message: fmt.Sprintf(
					"auto-verification cap reached for task %s (%d/%d); use manual Verify to run another check",
					params.ItemID, count, r.deps.MaxAutoPerTask,
				),
			}
		}
	}
	if err := r.authorizeVerifyBudget(ctx, params); err != nil {
		return VerifyResult{}, err
	}

	item, err := r.item(ctx, params.ItemID)
	if err != nil {
		return VerifyResult{}, err
	}
	scope, err := resolveVerifyScope(ctx, params)
	if err != nil {
		return VerifyResult{}, &store.WorkbenchError{Code: "invalid_input", Message: err.Error()}
	}

	now := r.deps.Now().UTC().Format(time.RFC3339)
	record := VerifyRecord{
		RequestID: params.RequestID, ItemID: params.ItemID, RunID: "verify-" + params.ItemID + "-" + params.RequestID,
		State: verifyRunning, Worktree: params.Worktree, Base: params.Base, Head: params.Head, StartedAt: now,
		Changes: VerifyChanges{Paths: []string{}}, Degraded: []string{}, Criteria: []VerifyCriterion{},
		CriticReadOnly: true,
	}
	if err := r.persist(ctx, record); err != nil {
		return VerifyResult{}, err
	}

	jobCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.deps.Timeout)
	job := &verifyJob{itemID: params.ItemID, cancel: cancel, done: make(chan struct{})}
	r.jobs[params.RequestID] = job
	r.wg.Add(1)
	handedOver = true
	// Released once, as soon as the checks are done with the worktree and
	// before the verdict is recorded, so a caller that sees the verdict can
	// take the worktree at once. Persisting first left a window in which a
	// settled verification still refused a harness prepare (seen in the race
	// leg: TestAHarnessPrepareIsRefusedWhileAVerificationHoldsTheWorktree). The
	// deferred call covers a job that never reaches that line.
	releaseOnce := sync.OnceFunc(release)
	go func() {
		defer r.wg.Done()
		defer releaseOnce()
		defer close(job.done)
		defer cancel()
		settled := r.executeBounded(jobCtx, record, item, scope)
		releaseOnce()
		// Settled on a context of its own: the job context is exactly what ended
		// when the deadline fired or the host shut down, and the verdict that
		// says so still has to be recorded.
		settleCtx, settleCancel := context.WithTimeout(context.WithoutCancel(jobCtx), 10*time.Second)
		defer settleCancel()
		if err := r.persist(settleCtx, settled); err != nil {
			// The running claim stays in storage. It is unresolved work, never an
			// implicit pass; the next read in this process settles it as degraded.
			log.Printf("verification %s settlement unresolved: %v", settled.RequestID, err)
		}
		r.mu.Lock()
		delete(r.jobs, params.RequestID)
		r.mu.Unlock()
	}()
	return VerifyResult{Record: record}, nil
}

// verifyStopGrace is how long a job gets, after its context ends (the deadline,
// Close), to hand back the record its checks settled. A check that ignores
// cancellation (a critic stuck in a provider call) is abandoned after it.
var verifyStopGrace = 2 * time.Second

// executeBounded runs the checks so that the job, and the worktree lease it
// holds, end at the deadline plus verifyStopGrace whatever a check does with its
// context. When a check does not stop, the job settles as degraded naming it and
// the abandoned goroutine is left to finish: it only returns a record over a
// buffered channel nobody reads, so it cannot write the verdict afterwards. It
// may still be reading the worktree, which it can only read.
func (r *VerifyRunner) executeBounded(ctx context.Context, record VerifyRecord, item verifyItem, scope verifyScope) VerifyRecord {
	done := make(chan VerifyRecord, 1)
	// The checks get their own copy, passed rather than captured: the
	// abandoned goroutine may still be reading it when the timeout path below
	// writes the record it returns, which the race detector reported
	// (TestZadv_w24vb_ALeaseIsBoundedByTheJobDeadline).
	go func(own VerifyRecord) { done <- r.executeSafely(ctx, own, item, scope) }(record)
	select {
	case settled := <-done:
		return settled
	case <-ctx.Done():
	}
	grace := time.NewTimer(verifyStopGrace)
	defer grace.Stop()
	select {
	case settled := <-done:
		return settled
	case <-grace.C:
	}
	record.State, record.Outcome = verifySettled, VerifyDegraded
	record.FinishedAt = r.deps.Now().UTC().Format(time.RFC3339)
	// Clipped, so the append cannot write into a backing array the
	// abandoned checks' copy shares.
	record.Degraded = append(slices.Clip(record.Degraded), fmt.Sprintf(
		"the critic did not stop within %s of the job ending (%v), so it was abandoned and nothing was concluded; the worktree was released", verifyStopGrace, ctx.Err()))
	return record
}

// executeSafely turns a panic in a check into a degraded record. A job runs on
// its own goroutine, where an escaping panic ends the whole host and every
// managed session it carries, and the verdict for a task whose verification
// crashed is "could not verify", not silence.
func (r *VerifyRunner) executeSafely(ctx context.Context, record VerifyRecord, item verifyItem, scope verifyScope) (settled VerifyRecord) {
	defer func() {
		if panicked := recover(); panicked != nil {
			settled = record
			settled.State, settled.Outcome = verifySettled, VerifyDegraded
			settled.FinishedAt = r.deps.Now().UTC().Format(time.RFC3339)
			settled.Degraded = append(settled.Degraded, fmt.Sprintf("verification crashed (%v), so nothing was concluded", panicked))
		}
	}()
	reserveFaultStack()
	return r.execute(ctx, record, item, scope)
}

// Get returns the newest record for a request, or for an item when no
// request_id is given.
func (r *VerifyRunner) Get(ctx context.Context, raw json.RawMessage) (VerifyResult, error) {
	var params VerifyGetParams
	if err := decodeOptionalWireParams(raw, &params); err != nil {
		return VerifyResult{}, &store.WorkbenchError{Code: "invalid_input", Message: err.Error()}
	}
	if strings.TrimSpace(params.ItemID) == "" || len(params.ItemID) > 128 || len(params.RequestID) > 128 {
		return VerifyResult{}, &store.WorkbenchError{Code: "invalid_input", Message: "item_id is required"}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	record, err := r.lookupLocked(ctx, params.ItemID, params.RequestID)
	if err != nil {
		return VerifyResult{}, err
	}
	if record == nil {
		return VerifyResult{}, &store.WorkbenchError{Code: "not_found", Message: "no verification record for that item and request"}
	}
	return VerifyResult{Record: *record, Replayed: true}, nil
}

// lookupLocked finds the newest stored record for an item, optionally for one
// request. A running record with no live job here is settled as degraded, and
// the critic is not run again, only when ownerEnded says its owner has ended or
// that the claim is past any job's deadline, and the degraded line names which; a
// younger record whose owner is still running in another process is reported as
// running and left alone.
func (r *VerifyRunner) lookupLocked(ctx context.Context, itemID, requestID string) (*VerifyRecord, error) {
	rows, truncated, err := r.deps.Client.EvidenceList(ctx, itemID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Type != verifyEvidenceType {
			continue
		}
		record, owner, err := decodeStoredVerify(row.DataJSON)
		if err != nil {
			continue
		}
		if record.RequestID == "" || (requestID != "" && record.RequestID != requestID) {
			continue
		}
		if record.State == verifyRunning && r.jobs[record.RequestID] == nil {
			basis, ended := r.ownerEnded(owner, record.StartedAt)
			if !ended {
				return &record, nil
			}
			record.State, record.Outcome = verifySettled, VerifyDegraded
			record.FinishedAt = r.deps.Now().UTC().Format(time.RFC3339)
			record.Degraded = append(record.Degraded,
				fmt.Sprintf("the process that was verifying this task ended before it recorded a verdict (%s); nothing was concluded, start a new verification with a new request_id", basis))
			if err := r.persist(ctx, record); err != nil {
				return nil, err
			}
		}
		return &record, nil
	}
	if truncated {
		// Absence cannot be established from a capped listing, and acting on it
		// could re-run a verification that already has a record.
		return nil, &store.WorkbenchError{Code: "unavailable",
			Message: "the item's evidence history is too long to establish whether this request was already verified"}
	}
	return nil, nil
}

// countAutoAttemptsLocked counts distinct auto-verification requests already
// started or settled for itemID (both persisted in evidence rows and active in
// r.jobs). Host-written could_not_run rows are excluded so budget holds do not
// masquerade as completed critic runs.
func (r *VerifyRunner) countAutoAttemptsLocked(ctx context.Context, itemID string) (int, error) {
	rows, truncated, err := r.deps.Client.EvidenceList(ctx, itemID)
	if err != nil {
		return 0, err
	}
	seen := map[string]struct{}{}
	for _, row := range rows {
		if row.Type != verifyEvidenceType {
			continue
		}
		record, _, err := decodeStoredVerify(row.DataJSON)
		if err != nil {
			continue
		}
		if !strings.HasPrefix(record.RequestID, autoVerifyRequestPrefix) {
			continue
		}
		if record.State != verifyRunning && record.State != verifySettled {
			continue
		}
		seen[record.RequestID] = struct{}{}
	}
	for reqID, job := range r.jobs {
		if job.itemID == itemID && strings.HasPrefix(reqID, autoVerifyRequestPrefix) {
			seen[reqID] = struct{}{}
		}
	}
	if truncated && len(seen) < r.deps.MaxAutoPerTask {
		return 0, &store.WorkbenchError{
			Code:    "budget_exceeded",
			Message: fmt.Sprintf("auto-verification history for task %s is too long to verify remaining budget; use manual Verify to run another check", itemID),
		}
	}
	return len(seen), nil
}

// persist records one state of a verification: the run row (an upsert) and then
// the evidence row carrying the record. The evidence row is what a request is
// matched against, so it is written last — a failure between the two leaves a
// run row nothing reads, never a claim that cannot be found.
func (r *VerifyRunner) persist(ctx context.Context, record VerifyRecord) error {
	data, outcome, err := encodeVerifyRecordWithOutcome(record, &r.owner)
	if err != nil {
		return err
	}
	status := outcome
	if record.State == verifyRunning {
		status = verifyRunning
	}
	started := record.StartedAt
	run := store.VerificationRun{
		ID: record.RunID, TaskID: record.ItemID, Sandbox: verifyRunSandbox, Status: status,
		StartedAt: started, FinishedAt: record.FinishedAt,
		CommandsJSON: "[]", EnvironmentJSON: "{}",
	}
	if err := r.deps.Client.RunRecord(ctx, run); err != nil {
		return err
	}
	_, err = r.deps.Client.EvidenceAppend(ctx, verifyEvidenceType, record.ItemID, "", "", data)
	return err
}

// encodeVerifyRecord marshals a record, and the process that wrote it, under
// maxVerifyRecordBytes, shedding the bulkiest detail first and saying so. A
// record too large to store would otherwise fail settlement and leave the
// verification unresolved.
func encodeVerifyRecord(record VerifyRecord, owner *verifyOwner) (json.RawMessage, error) {
	data, _, err := encodeVerifyRecordWithOutcome(record, owner)
	return data, err
}

func encodeVerifyRecordWithOutcome(record VerifyRecord, owner *verifyOwner) (json.RawMessage, string, error) {
	for _, step := range []func(*VerifyRecord){
		func(*VerifyRecord) {},
		func(v *VerifyRecord) { v.CriticSummary = devcouncil.TruncateRunes(v.CriticSummary, 1000) },
		func(v *VerifyRecord) {
			for i := range v.Criteria {
				if len(v.Criteria[i].Findings) > 2 {
					v.Criteria[i].Findings = v.Criteria[i].Findings[:2]
				}
			}
		},
		func(v *VerifyRecord) {
			if v.Tests != nil && len(v.Tests.Candidates) > 20 {
				v.Tests.Candidates = v.Tests.Candidates[:20]
			}
			if len(v.Changes.Paths) > 32 {
				v.Changes.Paths = v.Changes.Paths[:32]
			}
			if v.Rigor != nil && len(v.Rigor.Findings) > 5 {
				v.Rigor.Findings = v.Rigor.Findings[:5]
			}
			v.Degraded = append(v.Degraded, "this record was shortened to fit storage; counts are exact, lists are samples")
			if v.Outcome == VerifyPassed {
				v.Outcome = VerifyDegraded
			}
		},
	} {
		step(&record)
		// Uphold VerifyRecord.Degraded's contract: a passed record never has
		// degraded entries. Failed and running outcomes remain unchanged.
		if record.Outcome == VerifyPassed && len(record.Degraded) > 0 {
			record.Outcome = VerifyDegraded
		}
		data, err := json.Marshal(storedVerifyRecord{VerifyRecord: record, Owner: owner})
		if err != nil {
			return nil, "", err
		}
		if len(data) <= maxVerifyRecordBytes {
			return data, record.Outcome, nil
		}
	}
	return nil, "", errors.New("verification record exceeds the storage bound even when shortened")
}

// item reads the board item whose criteria are to be judged. The criteria come
// from storage, never from the request.
func (r *VerifyRunner) item(ctx context.Context, id string) (verifyItem, error) {
	input, err := json.Marshal(struct {
		ID string `json:"id"`
	}{id})
	if err != nil {
		return verifyItem{}, err
	}
	raw, err := r.deps.Client.Workbench(ctx, "items.get", input)
	if err != nil {
		return verifyItem{}, err
	}
	var result struct {
		Item struct {
			ID                 string   `json:"id"`
			Title              string   `json:"title"`
			AcceptanceCriteria []string `json:"acceptance_criteria"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return verifyItem{}, err
	}
	if result.Item.ID != id {
		return verifyItem{}, &store.WorkbenchError{Code: "not_found", Message: "no such board item"}
	}
	item := verifyItem{Title: result.Item.Title}
	for _, text := range result.Item.AcceptanceCriteria {
		if len(item.Criteria) == maxVerifyCriteria {
			item.CriteriaCapped = true
			break
		}
		item.Criteria = append(item.Criteria, devcouncil.TruncateRunes(strings.TrimSpace(text), maxVerifyCriterionRunes))
	}
	return item, nil
}

type verifyItem struct {
	Title          string
	Criteria       []string
	CriteriaCapped bool
}

// Cancel cancels a running verification job by request_id. It never blocks on
// storage or on the job's goroutine so it is safe to dispatch inline; the job
// settles and releases its worktree lease within verifyStopGrace.
func (r *VerifyRunner) Cancel(raw json.RawMessage) (VerifyCancelResult, error) {
	var params VerifyCancelParams
	if err := decodeOptionalWireParams(raw, &params); err != nil {
		return VerifyCancelResult{}, &store.WorkbenchError{Code: "invalid_input", Message: err.Error()}
	}
	if strings.TrimSpace(params.RequestID) == "" || len(params.RequestID) > 128 || !utf8.ValidString(params.RequestID) || strings.ContainsAny(params.RequestID, "\x00\n\r") {
		return VerifyCancelResult{}, &store.WorkbenchError{Code: "invalid_input", Message: "request_id is required"}
	}
	r.mu.Lock()
	job := r.jobs[params.RequestID]
	r.mu.Unlock()
	if job == nil {
		return VerifyCancelResult{RequestID: params.RequestID, Cancelled: false}, nil
	}
	job.cancel()
	return VerifyCancelResult{RequestID: params.RequestID, Cancelled: true}, nil
}

// ActiveCount is how many verification jobs are currently running.
func (r *VerifyRunner) ActiveCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs)
}

// Close cancels running jobs and waits, bounded, for them to settle. A job
// that ignores cancellation stays a running claim, which a later read by this
// process (or by another once this one has exited) settles as degraded.
func (r *VerifyRunner) Close() error {
	r.mu.Lock()
	r.closed = true
	jobs := make([]*verifyJob, 0, len(r.jobs))
	for _, job := range r.jobs {
		jobs = append(jobs, job)
	}
	r.mu.Unlock()
	for _, job := range jobs {
		job.cancel()
	}
	finished := make(chan struct{})
	go func() { r.wg.Wait(); close(finished) }()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	select {
	case <-finished:
		return nil
	case <-timer.C:
		return errors.New("verification jobs did not settle before shutdown")
	}
}
