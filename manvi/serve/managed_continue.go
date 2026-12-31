package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// work.runs.managed.continue: another turn for a managed run.
//
// A run prepared with max_continuations > 0 does not end when a turn completes.
// Its drive loop checkpoints the run as still running, settles the turn's open
// callbacks, and parks, with the provider process kept alive. The host then
// sends the next message here; the drive loop writes a durable claim, delivers
// it with ManagedSession.ContinueTurn, and carries on reading the new turn
// exactly as it read the first. A run that was not prepared for it behaves as
// it always did: one turn, then it ends.
//
// What the store makes of this, because it decides the shape:
//
//   - The run stays `running` while it is parked. dc-store never lets a
//     provider_state leave `completed`, so a parked run must not be recorded as
//     completed; it is checkpointed `running` and the terminal state is written
//     once, when the run really ends. A host learns "parked" from this op's
//     status read (no message), not from the store.
//   - `provider_turn_id` is immutable once set, so the store keeps the FIRST
//     turn's id for the whole run. A later turn's id lives in the adapter and in
//     the decision rows its approvals create (decisions.create does not compare
//     it with the run's). Each approval still binds payload digest, run attempt,
//     owner and session, and the provider request id, and the adapter binds it
//     to the turn that raised it.
//   - Nothing in the store can record a follow-up. The durable claim is the
//     run's saved output: a line naming the follow-up's request id, size and
//     digest is written to it, and the checkpoint carrying it is acknowledged,
//     before the message is sent. A claim with no later evidence that the turn
//     began reads as unresolved.
//
// The rules a follow-up keeps (see codingagent/continue.go for the provider
// side): bounded in size, in turns per run, and in rate; refused while a turn
// is in flight; refused once the run ended; and never resent on uncertainty. An
// ambiguous delivery is reported as E_CONTINUE_UNRESOLVED, the run is recorded
// with provider_state unresolved, and the same request id returns the same
// answer instead of sending again.

// opManagedContinue is work.runs.managed.continue. It waits on the drive loop,
// which is the only caller of the provider, so it is not answered inline; and it
// has a lane of its own so it does not queue behind a prepare's handshake.
const opManagedContinue = "work.runs.managed.continue"

// OpManagedQueue is work.runs.managed.queue. It mutates pending queued
// follow-ups (edit, delete, reorder, clear) in memory without touching the
// provider, so it is answered inline.
const OpManagedQueue = "work.runs.managed.queue"

// Error codes of work.runs.managed.continue. A host may meet a code it does not
// know and handles it as a generic failure.
const (
	// ErrContinueUnsupported means the provider, or this run's preparation,
	// cannot take a follow-up turn. Not retryable.
	ErrContinueUnsupported = "E_CONTINUE_UNSUPPORTED"
	// ErrTurnInFlight means a turn is running, or the run is not between turns.
	// Retryable once the status read says parked.
	ErrTurnInFlight = "E_TURN_IN_FLIGHT"
	// ErrContinueLimit means the run took all the turns it was prepared for, or
	// its saved output has no room left for the claim. Not retryable.
	ErrContinueLimit = "E_CONTINUE_LIMIT"
	// ErrContinueRate means follow-ups came faster than one per
	// continueMinInterval. Retryable.
	ErrContinueRate = "E_CONTINUE_RATE"
	// ErrContinueUnresolved means a follow-up's delivery cannot be told from a
	// lost one. It is never resent and the run ends unresolved. Not retryable,
	// and the same request id answers the same way.
	ErrContinueUnresolved = "E_CONTINUE_UNRESOLVED"
	// ErrContinuePending means the wait for the delivery's outcome ran out before
	// it was known. Retrying with the same request id returns it.
	ErrContinuePending = "E_CONTINUE_PENDING"
	// ErrRunEnded means the run no longer takes follow-ups: it ended, was stopped,
	// or this host does not own it.
	ErrRunEnded = "E_RUN_ENDED"
)

var (
	// managedIdleBudget is how long a parked run waits for its next message
	// before it ends as completed. A variable so a test can shorten it.
	managedIdleBudget = 10 * time.Minute
	// managedPressureHoldBudget is the strict upper bound on how long a queued
	// follow-up may remain held by host memory or resource pressure before
	// expiring with an explicit refusal rather than silently consuming
	// managedIdleBudget. A variable so a test can shorten it.
	managedPressureHoldBudget = 5 * time.Minute
	// managedPressureRecheck is how often a queued follow-up held back by host
	// pressure asks admission again. A variable so a test can shorten it.
	managedPressureRecheck = 5 * time.Second
	// continueMinInterval is the least time between two follow-ups of one run.
	continueMinInterval = 2 * time.Second
	// continueSendBudget bounds a delivery: the claim's checkpoint and the
	// provider write. It is under the op's own deadline, so a slow delivery is
	// answered by this budget and not by the lane.
	continueSendBudget = 30 * time.Second
)

// maxContinueBody bounds a request: a message of MaxContinueMessageBytes escapes
// to at most six bytes a byte in JSON, plus the other members.
const maxContinueBody = 6*codingagent.MaxContinueMessageBytes + 2048

// ManagedContinueParams is work.runs.managed.continue's request.
type ManagedContinueParams struct {
	// ID is the managed run.
	ID string `json:"id"`
	// RequestID identifies this follow-up. Required with a message. A retry of an
	// answered request id returns the first answer and sends nothing.
	RequestID string `json:"request_id,omitempty"`
	// Message is the follow-up: nonblank, at most
	// codingagent.MaxContinueMessageBytes. Absent makes the call a status read.
	Message *string `json:"message,omitempty"`
	// QueueIfBusy, when true, queues the follow-up while a turn is in flight
	// instead of refusing with E_TURN_IN_FLIGHT, and delivers it automatically
	// as soon as the in-flight turn completes.
	QueueIfBusy bool `json:"queue_if_busy,omitempty"`
	// QueueAction controls a paused or pending follow-up queue when message is
	// absent: "resume" clears a pause and wakes delivery, and "clear" cancels all
	// queued follow-ups.
	QueueAction string `json:"queue_action,omitempty"`
}

// ManagedQueueParams is work.runs.managed.queue's request.
type ManagedQueueParams struct {
	// ID is the managed run.
	ID string `json:"id"`
	// Action is one of "edit", "delete", "reorder", or "clear".
	Action string `json:"action"`
	// RequestID identifies the queued follow-up for "edit" or "delete".
	RequestID string `json:"request_id,omitempty"`
	// Message is the replacement follow-up text for "edit": nonblank, at most
	// codingagent.MaxContinueMessageBytes.
	Message *string `json:"message,omitempty"`
	// RequestIDs is the exact desired FIFO order of all currently queued
	// request_ids for "reorder".
	RequestIDs []string `json:"request_ids,omitempty"`
}

// ContinueRefusal summarizes a refused queued follow-up that paused queue delivery.
type ContinueRefusal struct {
	RequestID string `json:"request_id"`
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// ManagedContinueResult is work.runs.managed.continue's answer.
type ManagedContinueResult struct {
	// State is one of:
	//   delivered   the message was written to the provider; this does not say
	//               the new turn has begun, which the state read shows
	//   queued      accepted while a turn is in flight (queue_if_busy: true);
	//               will be delivered automatically as soon as the turn completes
	//   parked      between turns, ready for a message
	//   running     a turn is in flight; also reported before the first turn
	//               begins (turn 0) and while a finished turn is being settled,
	//               before it parks
	//   unresolved  an earlier delivery was ambiguous; no more are sent
	//   ended       the run takes no more follow-ups
	State     string `json:"state"`
	RequestID string `json:"request_id,omitempty"`
	// Turn is how many turns the run has started, the first included.
	Turn int `json:"turn"`
	// MaxTurns is how many it may start: the first plus max_continuations.
	MaxTurns int `json:"max_turns"`
	// IdleDeadline is when a parked run ends if nothing arrives, in Unix seconds.
	IdleDeadline int64 `json:"idle_deadline,omitempty"`
	// Stalled reports that Manvi's progress-aware supervisor halted the session
	// after consecutive no-progress steps or repeated identical calls.
	Stalled bool `json:"stalled,omitempty"`
	// NoProgressSteps is the number of tool-running steps that produced no
	// observable progress during the run.
	NoProgressSteps int `json:"no_progress_steps,omitempty"`
	// Repeated reports that Manvi's repeat tracker tripped on identical calls.
	Repeated bool `json:"repeated,omitempty"`
	// TruncatedBySteps reports that the run hit its configured max_turns ceiling.
	TruncatedBySteps bool `json:"truncated_by_steps,omitempty"`
	// CostUSD is the cumulative provider-reported dollar spend for this run.
	CostUSD float64 `json:"cost_usd,omitempty"`
	// BudgetExceeded reports that the run or its shared budget group reached
	// its configured max_budget_usd ceiling.
	BudgetExceeded bool `json:"budget_exceeded,omitempty"`
	// ResourceTier is the embedded host resource steward's current tier
	// ("clear", "elevated", or "severe") when active.
	ResourceTier ResourceTier `json:"resource_tier,omitempty"`
	// ResourceDirectives lists active steward directive codes (for example,
	// "throttle_concurrency" or "pause_new_launches").
	ResourceDirectives []string `json:"resource_directives,omitempty"`
	// ResourceHint carries advisory guidance for active agents to lower
	// concurrency during elevated or severe pressure without terminating turns.
	ResourceHint string `json:"resource_hint,omitempty"`
	// ResourceReasons lists the active steward threshold or missing-sensor
	// causes behind the current resource tier.
	ResourceReasons []string `json:"resource_reasons,omitempty"`
	// ResourceRecommendedFlags lists concrete build/test parallelism flags
	// recommended while host pressure is elevated or severe.
	ResourceRecommendedFlags []string `json:"resource_recommended_flags,omitempty"`
	// ForgeOffloadStatus summarizes Forge offload availability ("disabled",
	// "available ...", or "unavailable: ...").
	ForgeOffloadStatus string `json:"forge_offload_status,omitempty"`
	// QueuedCount is how many follow-ups are currently queued waiting for delivery.
	QueuedCount int `json:"queued_count,omitempty"`
	// QueuedRequestIDs lists the request_ids of queued follow-ups in FIFO order.
	QueuedRequestIDs []string `json:"queued_request_ids,omitempty"`
	// QueuePaused reports that automatic queue delivery is paused after a refusal.
	QueuePaused bool `json:"queue_paused,omitempty"`
	// PressureHeld reports that queued follow-up delivery is currently held back
	// by host memory or resource pressure admission gating.
	PressureHeld bool `json:"pressure_held,omitempty"`
	// HoldReason explains why queued follow-up delivery is currently held.
	HoldReason string `json:"hold_reason,omitempty"`
	// HoldDeadline is when the bounded pressure-hold budget expires, in Unix
	// seconds, while PressureHeld is true.
	HoldDeadline int64 `json:"hold_deadline,omitempty"`
	// LastRefusal summarizes the refused queued follow-up that paused delivery.
	LastRefusal *ContinueRefusal `json:"last_refusal,omitempty"`
}

func continueUnsupported(format string, args ...any) *Error {
	return &Error{Code: ErrContinueUnsupported, Message: fmt.Sprintf(format, args...)}
}

func runEnded(format string, args ...any) *Error {
	return &Error{Code: ErrRunEnded, Message: fmt.Sprintf(format, args...)}
}

// continuationBudget decodes the optional max_continuations of a preparation.
func continuationBudget(raw json.RawMessage) (int, *Error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return 0, nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, badRequest("max_continuations is a whole number")
	}
	if n < 0 || n > codingagent.MaxContinuations {
		return 0, badRequest("max_continuations is between 0 and %d, not %d", codingagent.MaxContinuations, n)
	}
	return n, nil
}

// continueClaimReserve is the per-remaining-turn output headroom reserved by
// drive when a run can still take continuation turns, so an earlier turn cannot
// fill maxManagedOutput and leave no room for durable follow-up claim lines.
const continueClaimReserve = 512

type outputSpan struct {
	start, end int
}

// continuation is a run's follow-up state. Guarded by the job's mu.
type continuation struct {
	max int
	// turns is how many turns have begun, the first included. A claim counts at
	// once, so two requests cannot both be admitted for one slot.
	turns      int
	parked     bool
	unresolved bool
	ended      bool
	last       time.Time
	idleUntil  time.Time
	// receipts is the answer to every request id the run has accepted and not
	// rolled back. At most max entries: each holds a turn.
	receipts map[string]*continueReceipt
	// queued holds follow-ups admitted with queue_if_busy=true while a turn is
	// in flight, delivered FIFO as soon as the current turn completes.
	queued []*continueRequest
	// queuePaused halts automatic draining of queued follow-ups after a queued
	// follow-up is refused, until the host sends queue_action "resume" or "clear".
	queuePaused          bool
	pressureHeld         bool
	holdReason           string
	holdUntil            time.Time
	lastRefusal          *Error
	lastRefusalRequestID string
	// queueWake signals a parked awaitContinuation loop when queue_action "resume"
	// clears queuePaused so it can pop queued[0].
	queueWake chan struct{}
	// requests carries the one request the parked drive loop is handed. Its
	// capacity is one because a claim leaves parked false until the loop is done.
	requests chan *continueRequest
	// claimSpans records the byte ranges of durable follow-up claim lines in
	// job.output so compaction preserves prior claims. Owned by the drive loop.
	claimSpans []outputSpan
}

func newContinuation(max int) *continuation {
	if max <= 0 {
		return nil
	}
	return &continuation{
		max:       max,
		receipts:  make(map[string]*continueReceipt),
		queueWake: make(chan struct{}, 1),
		requests:  make(chan *continueRequest, 1),
	}
}

type continueReceipt struct {
	digest string
	turn   int
	queued bool
	done   chan struct{}
	err    *Error
}

// finish records the outcome once. A nil error is a delivery.
func (rc *continueReceipt) finish(err *Error) {
	select {
	case <-rc.done:
		return
	default:
	}
	rc.err = err
	close(rc.done)
}

type continueRequest struct {
	id, message string
	// fromQueue is true when this request was admitted with queue_if_busy=true
	// while a turn was in flight.
	fromQueue bool
	// prevLast is the run's rate mark before this claim moved it, given back if
	// the follow-up is refused having written nothing.
	prevLast time.Time
	receipt  *continueReceipt
}

func (j *managedJob) startedFirstTurn() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.cont != nil {
		j.cont.turns = 1
	}
}

// canContinue reports whether the run may park after a completed turn.
func (j *managedJob) canContinue() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	c := j.cont
	return c != nil && !c.unresolved && !c.ended && c.turns < 1+c.max
}

// outputLimit returns the byte cap drive applies to turn text. Runs that still
// have continuation turns remaining reserve headroom for future durable claim
// lines; single-turn runs and final turns may use the full maxManagedOutput.
func (j *managedJob) outputLimit() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	c := j.cont
	if c == nil || c.unresolved || c.ended || c.turns >= 1+c.max {
		return maxManagedOutput
	}
	reserve := ((1 + c.max) - c.turns) * continueClaimReserve
	if reserve >= maxManagedOutput {
		return 0
	}
	return maxManagedOutput - reserve
}

func (c *continuation) clearPressureHold() {
	c.pressureHeld = false
	c.holdReason = ""
	c.holdUntil = time.Time{}
}

// endContinuation closes the run to follow-ups for good and answers a request
// that was claimed in the same instant. Called as the drive loop leaves.
func (j *managedJob) endContinuation() {
	j.mu.Lock()
	defer j.mu.Unlock()
	c := j.cont
	if c == nil {
		return
	}
	c.ended, c.parked, c.queuePaused = true, false, false
	c.clearPressureHold()
	select {
	case req := <-c.requests:
		req.receipt.finish(runEnded("the managed run ended before the follow-up was sent; nothing was sent"))
	default:
	}
	for _, req := range c.queued {
		req.receipt.queued = false
		req.receipt.finish(runEnded("the managed run ended before the queued follow-up was sent; nothing was sent"))
	}
	c.queued = nil
}

// Continue is work.runs.managed.continue. With a message it delivers one
// follow-up to a parked run; without one it reports the run's state.
func (r *ManagedRunner) Continue(ctx context.Context, raw json.RawMessage) (ManagedContinueResult, error) {
	if len(raw) > maxContinueBody || !utf8.Valid(raw) {
		return ManagedContinueResult{}, badRequest("managed continue params exceed their byte limit or contain invalid Unicode")
	}
	var in ManagedContinueParams
	if e := decodeParams(raw, opManagedContinue, &in); e != nil {
		return ManagedContinueResult{}, e
	}
	if !managedID(in.ID) {
		return ManagedContinueResult{}, badRequest("managed continue requires a managed run identity")
	}
	now := r.nowTime()
	r.mu.Lock()
	closed := r.closed
	job := r.jobs[in.ID]
	var hist *runHistoryEntry
	if !closed && job == nil {
		hist = r.lookupHistoryLocked(in.ID, now)
	}
	r.mu.Unlock()
	if closed {
		return ManagedContinueResult{}, runEnded("the managed runner is closed")
	}
	if job == nil && hist == nil {
		return ManagedContinueResult{}, runEnded("this host does not own that managed run")
	}
	if in.QueueAction != "" {
		if in.Message != nil {
			return ManagedContinueResult{}, badRequest("queue_action cannot be combined with message")
		}
		if in.QueueAction != "resume" && in.QueueAction != "clear" {
			return ManagedContinueResult{}, badRequest("queue_action must be \"resume\" or \"clear\"")
		}
		if job == nil {
			return hist.applyQueueAction()
		}
		return job.applyQueueAction(in.QueueAction)
	}
	if in.Message == nil {
		if job != nil {
			return job.continueStatus()
		}
		return hist.continueStatus()
	}
	message := *in.Message
	switch {
	case !managedID(in.RequestID):
		return ManagedContinueResult{}, badRequest("a follow-up names its request_id")
	case strings.TrimSpace(message) == "" || len(message) > codingagent.MaxContinueMessageBytes || strings.ContainsRune(message, 0):
		return ManagedContinueResult{}, badRequest("a follow-up is one nonblank message of at most %d bytes", codingagent.MaxContinueMessageBytes)
	}
	digest := sha256.Sum256([]byte(message))
	digestHex := hex.EncodeToString(digest[:])
	if job == nil {
		return hist.continueSend(in.RequestID, digestHex)
	}
	return r.claimContinuation(ctx, job, in.RequestID, message, digestHex, in.QueueIfBusy)
}

func (j *managedJob) applyTelemetry(res *ManagedContinueResult) {
	if j == nil || j.supervisor == nil || res == nil {
		return
	}
	snap := j.supervisor.Snapshot()
	res.Stalled = snap.Stalled
	res.NoProgressSteps = snap.NoProgressSteps
	res.Repeated = snap.Repeated
	res.TruncatedBySteps = snap.TruncatedBySteps
	res.CostUSD = snap.CostUSD
	res.BudgetExceeded = snap.BudgetExceeded
	res.ResourceTier = snap.ResourceTier
	res.ResourceDirectives = snap.ResourceDirectives
	res.ResourceHint = snap.ResourceHint
	res.ResourceReasons = snap.ResourceReasons
	res.ResourceRecommendedFlags = snap.ResourceRecommendedFlags
	res.ForgeOffloadStatus = snap.ForgeOffloadStatus
}

func (j *managedJob) continueStatus() (ManagedContinueResult, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	c := j.cont
	if c == nil {
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	res := ManagedContinueResult{Turn: c.turns, MaxTurns: 1 + c.max}
	select {
	case <-j.done:
		c.ended = true
	default:
	}
	switch {
	case c.unresolved:
		res.State = "unresolved"
	case c.ended:
		res.State = "ended"
	case c.parked:
		res.State = "parked"
		if !c.idleUntil.IsZero() {
			res.IdleDeadline = c.idleUntil.Unix()
		}
	default:
		res.State = "running"
	}
	if len(c.queued) > 0 {
		res.QueuedCount = len(c.queued)
		res.QueuedRequestIDs = make([]string, len(c.queued))
		for i, req := range c.queued {
			res.QueuedRequestIDs[i] = req.id
		}
	}
	res.QueuePaused = c.queuePaused
	if c.pressureHeld {
		res.PressureHeld = true
		res.HoldReason = c.holdReason
		if !c.holdUntil.IsZero() {
			res.HoldDeadline = c.holdUntil.Unix()
		}
	}
	if c.lastRefusal != nil {
		res.LastRefusal = &ContinueRefusal{
			RequestID: c.lastRefusalRequestID,
			Code:      c.lastRefusal.Code,
			Message:   c.lastRefusal.Message,
			Retryable: c.lastRefusal.Retryable,
		}
	}
	j.applyTelemetry(&res)
	return res, nil
}

func (j *managedJob) applyQueueAction(action string) (ManagedContinueResult, error) {
	j.mu.Lock()
	c := j.cont
	if c == nil {
		j.mu.Unlock()
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	select {
	case <-j.done:
		c.ended = true
	default:
	}
	if c.unresolved {
		j.mu.Unlock()
		return ManagedContinueResult{}, &Error{Code: ErrContinueUnresolved, Message: "an earlier follow-up's delivery is unresolved, so no further follow-up is sent"}
	}
	if c.ended {
		j.mu.Unlock()
		return ManagedContinueResult{}, runEnded("the managed run no longer takes follow-ups")
	}
	c.queuePaused = false
	c.lastRefusal = nil
	c.lastRefusalRequestID = ""
	switch action {
	case "resume":
		select {
		case c.queueWake <- struct{}{}:
		default:
		}
	case "clear":
		c.clearPressureHold()
		for _, req := range c.queued {
			req.receipt.queued = false
			req.receipt.finish(&Error{Code: ErrCancelled, Message: "the queued follow-up was cleared before it was sent; nothing was sent"})
		}
		c.queued = nil
		select {
		case c.queueWake <- struct{}{}:
		default:
		}
	}
	j.mu.Unlock()
	return j.continueStatus()
}

// Queue is work.runs.managed.queue. It edits, deletes, reorders, or clears
// queued follow-ups for a live managed run without overloading
// work.runs.managed.continue.
func (r *ManagedRunner) Queue(raw json.RawMessage) (ManagedContinueResult, error) {
	if len(raw) > maxContinueBody || !utf8.Valid(raw) {
		return ManagedContinueResult{}, badRequest("managed queue params exceed their byte limit or contain invalid Unicode")
	}
	var in ManagedQueueParams
	if e := decodeParams(raw, OpManagedQueue, &in); e != nil {
		return ManagedContinueResult{}, e
	}
	if !managedID(in.ID) {
		return ManagedContinueResult{}, badRequest("managed queue requires a managed run identity")
	}
	switch in.Action {
	case "edit":
		if !managedID(in.RequestID) {
			return ManagedContinueResult{}, badRequest("queue edit requires a valid request_id")
		}
		if in.Message == nil {
			return ManagedContinueResult{}, badRequest("queue edit requires a replacement message")
		}
		if len(in.RequestIDs) > 0 {
			return ManagedContinueResult{}, badRequest("request_ids is only valid for reorder")
		}
		msg := *in.Message
		if strings.TrimSpace(msg) == "" || len(msg) > codingagent.MaxContinueMessageBytes || strings.ContainsRune(msg, 0) {
			return ManagedContinueResult{}, badRequest("a follow-up is one nonblank message of at most %d bytes", codingagent.MaxContinueMessageBytes)
		}
	case "delete":
		if !managedID(in.RequestID) {
			return ManagedContinueResult{}, badRequest("queue delete requires a valid request_id")
		}
		if in.Message != nil {
			return ManagedContinueResult{}, badRequest("message is only valid for edit")
		}
		if len(in.RequestIDs) > 0 {
			return ManagedContinueResult{}, badRequest("request_ids is only valid for reorder")
		}
	case "reorder":
		if in.RequestID != "" || in.Message != nil {
			return ManagedContinueResult{}, badRequest("queue reorder only accepts request_ids")
		}
		seen := make(map[string]struct{}, len(in.RequestIDs))
		for _, id := range in.RequestIDs {
			if !managedID(id) {
				return ManagedContinueResult{}, badRequest("reorder request_ids contains an invalid request_id")
			}
			if _, dup := seen[id]; dup {
				return ManagedContinueResult{}, badRequest("reorder request_ids contains duplicate request_id %q", id)
			}
			seen[id] = struct{}{}
		}
	case "clear":
		if in.RequestID != "" || in.Message != nil || len(in.RequestIDs) > 0 {
			return ManagedContinueResult{}, badRequest("queue clear does not accept request_id, message, or request_ids")
		}
	default:
		return ManagedContinueResult{}, badRequest("action must be \"edit\", \"delete\", \"reorder\", or \"clear\"")
	}
	now := r.nowTime()
	r.mu.Lock()
	closed := r.closed
	job := r.jobs[in.ID]
	var hist *runHistoryEntry
	if !closed && job == nil {
		hist = r.lookupHistoryLocked(in.ID, now)
	}
	r.mu.Unlock()
	if closed {
		return ManagedContinueResult{}, runEnded("the managed runner is closed")
	}
	if job == nil && hist == nil {
		return ManagedContinueResult{}, runEnded("this host does not own that managed run")
	}
	if job == nil {
		return hist.applyQueueAction()
	}
	return job.mutateQueue(in)
}

func (j *managedJob) mutateQueue(in ManagedQueueParams) (ManagedContinueResult, error) {
	j.mu.Lock()
	c := j.cont
	if c == nil {
		j.mu.Unlock()
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	select {
	case <-j.done:
		c.ended = true
	default:
	}
	if c.unresolved {
		j.mu.Unlock()
		return ManagedContinueResult{}, &Error{Code: ErrContinueUnresolved, Message: "an earlier follow-up's delivery is unresolved, so no further follow-up is sent"}
	}
	if c.ended {
		j.mu.Unlock()
		return ManagedContinueResult{}, runEnded("the managed run no longer takes follow-ups")
	}
	effectiveTurns := c.turns
	if effectiveTurns < 1 {
		effectiveTurns = 1
	}
	recomputePlannedTurns := func() {
		for i, req := range c.queued {
			req.receipt.turn = effectiveTurns + i + 1
		}
	}
	switch in.Action {
	case "edit":
		var target *continueRequest
		for _, req := range c.queued {
			if req.id == in.RequestID {
				target = req
				break
			}
		}
		if target == nil {
			_, existed := c.receipts[in.RequestID]
			j.mu.Unlock()
			if existed {
				return ManagedContinueResult{}, &Error{Code: ErrRequestConflict, Message: fmt.Sprintf("request_id %q is no longer queued", in.RequestID)}
			}
			return ManagedContinueResult{}, &Error{Code: ErrNotFound, Message: fmt.Sprintf("queued request_id %q not found", in.RequestID)}
		}
		msg := *in.Message
		digest := sha256.Sum256([]byte(msg))
		target.message = msg
		target.receipt.digest = hex.EncodeToString(digest[:])
	case "delete":
		idx := -1
		for i, req := range c.queued {
			if req.id == in.RequestID {
				idx = i
				break
			}
		}
		if idx < 0 {
			_, existed := c.receipts[in.RequestID]
			j.mu.Unlock()
			if existed {
				return ManagedContinueResult{}, &Error{Code: ErrRequestConflict, Message: fmt.Sprintf("request_id %q is no longer queued", in.RequestID)}
			}
			return ManagedContinueResult{}, &Error{Code: ErrNotFound, Message: fmt.Sprintf("queued request_id %q not found", in.RequestID)}
		}
		removed := c.queued[idx]
		c.queued = append(c.queued[:idx], c.queued[idx+1:]...)
		removed.receipt.queued = false
		removed.receipt.finish(&Error{Code: ErrCancelled, Message: "the queued follow-up was deleted before it was sent; nothing was sent"})
		recomputePlannedTurns()
		if len(c.queued) == 0 {
			// Emptied one item at a time, the queue ends as "clear" leaves it:
			// a pause with nothing behind it would only refuse the next follow-up.
			c.queuePaused = false
			c.lastRefusal = nil
			c.lastRefusalRequestID = ""
			c.clearPressureHold()
			select {
			case c.queueWake <- struct{}{}:
			default:
			}
		}
	case "reorder":
		if len(in.RequestIDs) != len(c.queued) {
			n := len(c.queued)
			j.mu.Unlock()
			return ManagedContinueResult{}, badRequest("reorder request_ids must contain every currently queued request_id exactly once (got %d, want %d)", len(in.RequestIDs), n)
		}
		byID := make(map[string]*continueRequest, len(c.queued))
		for _, req := range c.queued {
			byID[req.id] = req
		}
		reordered := make([]*continueRequest, 0, len(c.queued))
		for _, id := range in.RequestIDs {
			req, ok := byID[id]
			if !ok {
				_, existed := c.receipts[id]
				j.mu.Unlock()
				if existed {
					return ManagedContinueResult{}, &Error{Code: ErrRequestConflict, Message: fmt.Sprintf("request_id %q is no longer queued", id)}
				}
				return ManagedContinueResult{}, &Error{Code: ErrNotFound, Message: fmt.Sprintf("queued request_id %q not found", id)}
			}
			reordered = append(reordered, req)
		}
		c.queued = reordered
		recomputePlannedTurns()
	case "clear":
		c.queuePaused = false
		c.lastRefusal = nil
		c.lastRefusalRequestID = ""
		c.clearPressureHold()
		for _, req := range c.queued {
			req.receipt.queued = false
			req.receipt.finish(&Error{Code: ErrCancelled, Message: "the queued follow-up was cleared before it was sent; nothing was sent"})
		}
		c.queued = nil
		select {
		case c.queueWake <- struct{}{}:
		default:
		}
	}
	j.mu.Unlock()
	return j.continueStatus()
}

// claimContinuation admits one request and hands it to the parked drive loop,
// or queues it when queueIfBusy is true and a turn is in flight.
// Everything that can refuse a follow-up without sending anything is decided
// here, under the job's lock, in one step with taking the slot.
func (r *ManagedRunner) claimContinuation(ctx context.Context, job *managedJob, requestID, message, digest string, queueIfBusy bool) (ManagedContinueResult, error) {
	// Evaluate pressure admission before taking job.mu to preserve r.mu -> job.mu
	// lock ordering and avoid blocking under the job lock.
	pressureErr := r.checkPressureAdmissionFor(AdmissionOpContinue)
	job.mu.Lock()
	c := job.cont
	if c == nil {
		job.mu.Unlock()
		return ManagedContinueResult{}, continueUnsupported("this run was prepared without max_continuations")
	}
	if rc := c.receipts[requestID]; rc != nil {
		isQueued := rc.queued
		turn := rc.turn
		maxTurns := 1 + c.max
		job.mu.Unlock()
		if rc.digest != digest {
			return ManagedContinueResult{}, badRequest("request_id %q already carried a different follow-up", requestID)
		}
		if isQueued {
			select {
			case <-rc.done:
			default:
				return ManagedContinueResult{State: "queued", RequestID: requestID, Turn: turn, MaxTurns: maxTurns}, nil
			}
		}
		return job.awaitReceipt(ctx, requestID, rc)
	}
	select {
	case <-job.done:
		c.ended = true
	default:
	}
	now := time.Now()
	effectiveTurns := c.turns
	if effectiveTurns < 1 {
		effectiveTurns = 1
	}
	var refusal *Error
	if job.budgetGroup != "" {
		if berr := r.budgetPool().CheckAdmission(job.budgetGroup); berr != nil {
			refusal = berr
		}
	}
	if refusal == nil && job.supervisor != nil && job.supervisor.Snapshot().BudgetExceeded {
		refusal = budgetExceeded("the managed run exceeded its configured dollar budget")
	}
	if refusal == nil {
		switch {
		case c.unresolved:
			refusal = &Error{Code: ErrContinueUnresolved, Message: "an earlier follow-up's delivery is unresolved, so no further follow-up is sent"}
		case c.ended:
			refusal = runEnded("the managed run no longer takes follow-ups")
		case pressureErr != nil:
			refusal = pressureErr
		case c.queuePaused:
			refusal = &Error{
				Code:      ErrBusy,
				Message:   "the follow-up queue is paused after a refusal; send queue_action \"resume\" or \"clear\" first",
				Retryable: false,
				Reason:    ReasonQueuePaused,
			}
		case effectiveTurns+len(c.queued) >= 1+c.max:
			// Before the in-flight check: a run on its last turn (or whose queued
			// follow-ups already fill every remaining slot) has no turn left.
			refusal = &Error{Code: ErrContinueLimit, Message: fmt.Sprintf("the run took all %d turns it was prepared for and ends when the last one completes", 1+c.max)}
		case (!c.parked || len(c.queued) > 0) && !queueIfBusy:
			refusal = &Error{Code: ErrTurnInFlight, Message: "a turn is still in flight; read the run's state and send the follow-up when it is parked", Retryable: true}
		case c.parked && !c.last.IsZero() && now.Sub(c.last) < continueMinInterval:
			refusal = &Error{Code: ErrContinueRate, Message: fmt.Sprintf("follow-ups of one run are at least %s apart", continueMinInterval), Retryable: true}
		}
	}
	if refusal != nil {
		job.mu.Unlock()
		return ManagedContinueResult{}, refusal
	}
	if !c.parked || len(c.queued) > 0 {
		plannedTurn := effectiveTurns + len(c.queued) + 1
		rc := &continueReceipt{digest: digest, turn: plannedTurn, queued: true, done: make(chan struct{})}
		c.receipts[requestID] = rc
		c.queued = append(c.queued, &continueRequest{id: requestID, message: message, fromQueue: true, receipt: rc})
		maxTurns := 1 + c.max
		job.mu.Unlock()
		return ManagedContinueResult{State: "queued", RequestID: requestID, Turn: plannedTurn, MaxTurns: maxTurns}, nil
	}
	rc := &continueReceipt{digest: digest, turn: c.turns + 1, done: make(chan struct{})}
	prevLast := c.last
	c.parked, c.last = false, now
	c.turns++
	c.receipts[requestID] = rc
	// Never blocks: parked was true, so the channel is empty, and it stays
	// false until the loop has finished with this request.
	c.requests <- &continueRequest{id: requestID, message: message, receipt: rc, prevLast: prevLast}
	job.mu.Unlock()
	return job.awaitReceipt(ctx, requestID, rc)
}

func (j *managedJob) awaitReceipt(ctx context.Context, requestID string, rc *continueReceipt) (ManagedContinueResult, error) {
	select {
	case <-rc.done:
		if rc.err != nil {
			return ManagedContinueResult{}, rc.err
		}
		j.mu.Lock()
		defer j.mu.Unlock()
		res := ManagedContinueResult{State: "delivered", RequestID: requestID, Turn: rc.turn, MaxTurns: 1 + j.cont.max}
		j.applyTelemetry(&res)
		return res, nil
	case <-ctx.Done():
		return ManagedContinueResult{}, &Error{Code: ErrContinuePending, Retryable: true,
			Message: fmt.Sprintf("the outcome of follow-up %q is not known yet; ask again with the same request_id, which never sends it twice", requestID)}
	}
}

// turnContext is a follow-up turn's own active-time budget, derived from the
// job so Stop and Close still end it. A function, so that the drive loop's
// single deferred cancel covers whichever turn is current.
func turnContext(job *managedJob) (context.Context, context.CancelFunc) {
	return context.WithTimeout(job.ctx, managedTurnBudget)
}

type continueOutcome int

const (
	continueDelivered  continueOutcome = iota // resume reading the new turn
	continueRefused                           // nothing sent; stay parked
	continueEnded                             // nothing sent; the run is over
	continueUnresolved                        // ambiguous; the run is over
)

// awaitContinuation parks a run whose turn just completed. It returns resumed
// when a follow-up was delivered and a new turn is running; with neither
// resumed nor an error the run ends as completed (idle budget spent, stopped,
// or its session closed); unresolved says the error is an ambiguous delivery.
// A provider process that exits while the run is parked is an error: the run
// ends as failed the moment the session reports it, not when the idle budget
// would have.
//
// Only the drive loop calls it, so the provider keeps a single caller.
func (r *ManagedRunner) awaitContinuation(job *managedJob, thread string, turn *string) (resumed, unresolved bool, err error) {
	c := job.cont
	if job.ctx.Err() != nil {
		return false, false, nil
	}
	// The finished turn's callbacks are settled and its text is checkpointed
	// before anything can be sent: a follow-up starts from a record that already
	// says what the last turn left.
	storeCtx, stop := context.WithTimeout(job.ctx, continueSendBudget)
	err = r.settleCallbacks(storeCtx, job, "The turn ended before this request was answered")
	if err == nil {
		err = r.protocol(storeCtx, job, "running", thread, turn)
	}
	stop()
	if err != nil {
		if job.ctx.Err() != nil {
			return false, false, nil
		}
		return false, false, err
	}
	idleRemaining := managedIdleBudget
	var idle *time.Timer
	var idleC <-chan time.Time
	var idleDeadline time.Time
	stopIdle := func(now time.Time) {
		if idle != nil {
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle = nil
			idleC = nil
			if rem := idleDeadline.Sub(now); rem > 0 {
				idleRemaining = rem
			} else {
				idleRemaining = 0
			}
		}
	}
	defer func() {
		if idle != nil {
			idle.Stop()
		}
	}()
	holdRemaining := managedPressureHoldBudget
	var hold *time.Timer
	var holdC <-chan time.Time
	var holdDeadline time.Time
	var holdStartedAt time.Time
	var lastHoldReason string
	stopHold := func(now time.Time) {
		if hold != nil {
			if !hold.Stop() {
				select {
				case <-hold.C:
				default:
				}
			}
			hold = nil
			holdC = nil
			if !holdStartedAt.IsZero() {
				if elapsed := now.Sub(holdStartedAt); elapsed > 0 {
					holdRemaining -= elapsed
				}
				if holdRemaining < 0 {
					holdRemaining = 0
				}
				holdStartedAt = time.Time{}
			}
		}
	}
	defer func() {
		if hold != nil {
			hold.Stop()
		}
	}()
	// Nothing reads the provider while the run waits for a message, so its exit is
	// seen here and nowhere else. A nil channel (a session with no process of its
	// own) never fires.
	exited := job.provider.Done()
	// recheck fires while a queued follow-up is held back by host pressure, so
	// admission is asked again and the queue drains once pressure clears.
	var recheck *time.Timer
	defer func() {
		if recheck != nil {
			recheck.Stop()
		}
	}()
	for {
		if job.ctx.Err() != nil {
			return false, false, nil
		}
		// Check pressure admission outside job.mu before dequeuing any queued
		// follow-up so lock ordering remains r.mu -> job.mu.
		pressureErr := r.checkPressureAdmissionFor(AdmissionOpContinue)
		now := time.Now()
		var req *continueRequest
		held := false
		job.mu.Lock()
		if len(c.queued) > 0 && !c.queuePaused && !c.unresolved && !c.ended && c.turns < 1+c.max {
			if pressureErr != nil {
				// Held, not paused: queuePaused is cleared only by an explicit
				// queue_action, so pausing here would strand the queue after a
				// transient spike. While held, pause managedIdleBudget and track
				// hold time against the strict bounded managedPressureHoldBudget.
				held = true
				stopIdle(now)
				lastHoldReason = pressureErr.Message
				if hold == nil {
					holdStartedAt = now
					holdDeadline = now.Add(holdRemaining)
					hold = time.NewTimer(holdRemaining)
					holdC = hold.C
				}
				c.parked = true
				c.idleUntil = time.Time{}
				c.pressureHeld = true
				c.holdReason = pressureErr.Message
				c.holdUntil = holdDeadline
			} else {
				stopHold(now)
				c.clearPressureHold()
				req = c.queued[0]
				c.queued = c.queued[1:]
				c.turns++
				req.receipt.turn = c.turns
				req.receipt.queued = false
				req.prevLast = c.last
				c.last = now
				c.parked = false
				select {
				case <-c.queueWake:
				default:
				}
			}
		} else {
			stopHold(now)
			c.clearPressureHold()
			if idle == nil {
				idleDeadline = now.Add(idleRemaining)
				idle = time.NewTimer(idleRemaining)
				idleC = idle.C
			}
			c.parked, c.idleUntil = true, idleDeadline
		}
		job.mu.Unlock()
		var recheckC <-chan time.Time
		if held {
			if recheck == nil {
				recheck = time.NewTimer(managedPressureRecheck)
			} else {
				recheck.Reset(managedPressureRecheck)
			}
			recheckC = recheck.C
		} else if recheck != nil {
			if !recheck.Stop() {
				select {
				case <-recheck.C:
				default:
				}
			}
		}
		if req == nil {
			var woke bool
			var holdExpired bool
			select {
			case req = <-c.requests:
			case <-c.queueWake:
				woke = true
			case <-recheckC:
				woke = true
			case <-holdC:
				holdExpired = true
			case <-idleC:
			case <-exited:
				if job.ctx.Err() == nil {
					return false, false, r.providerExitedWhileParked(job, c)
				}
			case <-job.ctx.Done():
			}
			if holdExpired {
				stopHold(time.Now())
				if r.expirePressureHold(job, c, lastHoldReason) {
					return false, false, nil
				}
				continue
			}
			if woke {
				continue
			}
			if req == nil {
				job.mu.Lock()
				if c.parked {
					c.parked, c.ended = false, true
					c.clearPressureHold()
					job.mu.Unlock()
					return false, false, nil
				}
				// A claim landed beside the deadline; it was queued under this lock.
				select {
				case req = <-c.requests:
				default:
				}
				job.mu.Unlock()
				if req == nil {
					return false, false, nil
				}
			}
		}
		outcome, deliverErr := r.deliver(job, c, req, thread, turn)
		switch outcome {
		case continueDelivered:
			return true, false, nil
		case continueUnresolved:
			return false, true, deliverErr
		case continueEnded:
			return false, false, nil
		}
	}
}

// expirePressureHold terminates queued continuations with a non-retryable
// E_CLOSED expiration reason once managedPressureHoldBudget is exhausted, and
// ends the parked run so the provider process is not kept alive indefinitely
// under sustained host memory pressure.
func (r *ManagedRunner) expirePressureHold(job *managedJob, c *continuation, holdReason string) bool {
	job.mu.Lock()
	c.clearPressureHold()
	if len(c.queued) == 0 || c.ended || c.unresolved {
		job.mu.Unlock()
		return false
	}
	msg := fmt.Sprintf("queued follow-up expired after bounded pressure hold (%s)", managedPressureHoldBudget)
	if trimmed := strings.TrimSpace(holdReason); trimmed != "" {
		msg += ": " + trimmed
	}
	expErr := &Error{
		Code:      ErrClosed,
		Message:   msg,
		Retryable: false,
		Reason:    ReasonPressureHoldExpired,
	}
	c.lastRefusal = expErr
	c.lastRefusalRequestID = c.queued[0].id
	c.parked, c.ended, c.queuePaused = false, true, false
	queued := c.queued
	c.queued = nil
	job.mu.Unlock()
	for _, req := range queued {
		req.receipt.queued = false
		req.receipt.finish(expErr)
	}
	appendNote(job, fmt.Sprintf("\n[queued follow-up expired: %s]\n", expErr.Message))
	return true
}

// providerExitedWhileParked ends a parked run whose provider process is gone.
// The last turn did complete, but the run cannot take another and nobody asked
// for it to end, so it is recorded as failed with the cause, not as the clean
// completion an idle budget or a stop gives. A follow-up claimed in the same
// instant is answered, and later ones are refused as ended, before the drive
// loop goes on to close the session and write the final record.
func (r *ManagedRunner) providerExitedWhileParked(job *managedJob, c *continuation) error {
	appendNote(job, "\n[the provider process exited while the run was parked between turns; no further follow-up can be taken]\n")
	job.mu.Lock()
	c.parked, c.ended, c.queuePaused = false, true, false
	c.clearPressureHold()
	select {
	case req := <-c.requests:
		req.receipt.finish(runEnded("the provider process exited before the follow-up was sent; nothing was sent"))
	default:
	}
	for _, req := range c.queued {
		req.receipt.queued = false
		req.receipt.finish(runEnded("the provider process exited before the queued follow-up was sent; nothing was sent"))
	}
	c.queued = nil
	job.mu.Unlock()
	return errors.New("the provider process exited while the run was parked between turns")
}

// deliver sends one claimed follow-up: durable claim first, then the write.
func (r *ManagedRunner) deliver(job *managedJob, c *continuation, req *continueRequest, thread string, turn *string) (continueOutcome, error) {
	n := req.receipt.turn - 1
	ctx, stop := context.WithTimeout(job.ctx, continueSendBudget)
	defer stop()
	claim := fmt.Sprintf("\n[follow-up %d claimed: request %q, %d bytes, sha256 %s]\n", n, req.id, len(req.message), req.receipt.digest)
	if !compactOutputForClaim(job, c, len(claim)) {
		return r.refuseFollowUp(job, c, req, n, Error{Code: ErrContinueLimit, Message: "the run's saved output has no room for the claim, so nothing was sent"}, false), nil
	}
	claimStart := job.output.Len()
	job.output.WriteString(claim)
	c.claimSpans = append(c.claimSpans, outputSpan{start: claimStart, end: job.output.Len()})
	// The claim is durable once this checkpoint is acknowledged. If it is not,
	// the store may or may not hold the line, but nothing was sent either way,
	// and the note below says so.
	if err := r.protocol(ctx, job, "running", thread, turn); err != nil {
		e := *dependencyError("the managed run store", err)
		e.Message += " (the follow-up's claim could not be recorded, so nothing was sent)"
		return r.refuseFollowUp(job, c, req, n, e, job.ctx.Err() != nil), nil
	}
	err := job.provider.ContinueTurn(ctx, req.message)
	switch {
	case err == nil:
		req.receipt.finish(nil)
		return continueDelivered, nil
	case codingagent.ContinueRefused(err):
		e, ends := continueRefusalError(err)
		return r.refuseFollowUp(job, c, req, n, e, ends || job.ctx.Err() != nil), nil
	}
	// A frame may have reached the provider. It is not sent again: the claim
	// stands in the record, the run ends unresolved, and the request id answers
	// the same way from now on.
	appendNote(job, fmt.Sprintf("\n[follow-up %d delivery unresolved: it may or may not have reached the provider and is not sent again]\n", n))
	job.mu.Lock()
	c.unresolved, c.parked = true, false
	job.mu.Unlock()
	req.receipt.finish(&Error{Code: ErrContinueUnresolved, Message: fmt.Sprintf("follow-up %q may or may not have been delivered and will not be sent again; the run ends unresolved", req.id)})
	return continueUnresolved, fmt.Errorf("follow-up %d delivery is unresolved: %w", n, err)
}

// refuseFollowUp gives the slot back after a follow-up that wrote nothing, so
// the host may offer it again, or ends the run when it cannot take another.
//
// The refusal is a value, not a pointer, so that every caller hands over a
// refusal that cannot be nil.
func (r *ManagedRunner) refuseFollowUp(job *managedJob, c *continuation, req *continueRequest, n int, e Error, ends bool) continueOutcome {
	appendNote(job, fmt.Sprintf("\n[follow-up %d not sent: %s]\n", n, e.Message))
	job.mu.Lock()
	c.turns--
	// Nothing was written, but only a refusal the host may usefully offer again
	// gives the rate window back. A refusal that cannot succeed (an unsupported
	// provider, a rejected follow-up, a cause this host does not know) keeps the
	// window, so a host looping on it is rate-limited, and turned away before the
	// provider and the saved output, instead of adding a note per attempt.
	if e.Retryable {
		c.last = req.prevLast
	}
	if !req.fromQueue {
		delete(c.receipts, req.id)
	} else {
		errCopy := e
		c.lastRefusal = &errCopy
		c.lastRefusalRequestID = req.id
	}
	if ends {
		c.parked, c.ended, c.queuePaused = false, true, false
	} else {
		c.parked = true
		if req.fromQueue {
			c.queuePaused = true
		}
	}
	job.mu.Unlock()
	req.receipt.finish(&e)
	if ends {
		return continueEnded
	}
	return continueRefused
}

// continueRefusalError maps an adapter refusal to the wire error, and reports
// whether the run can take no further follow-up after it.
//
// Only the causes this names are retryable, and the fallback is not: it does not
// know why the adapter refused, so it must not say a retry would help.
func continueRefusalError(err error) (Error, bool) {
	switch {
	case errors.Is(err, codingagent.ErrSessionClosed):
		return *runEnded("the managed session is closed; nothing was sent"), true
	case errors.Is(err, codingagent.ErrContinuationHalted):
		return Error{Code: ErrContinueUnresolved, Message: "an earlier follow-up's delivery is unresolved; nothing was sent"}, true
	case errors.Is(err, codingagent.ErrContinueUnsupported):
		return *continueUnsupported("this provider cannot take a follow-up turn; nothing was sent"), false
	case errors.Is(err, codingagent.ErrNoCompletedTurn):
		return *continueUnsupported("the session has no completed turn to follow; nothing was sent"), false
	case errors.Is(err, codingagent.ErrContinueLimit):
		return Error{Code: ErrContinueLimit, Message: "the session took all the turns it may; nothing was sent"}, false
	case errors.Is(err, codingagent.ErrContinueMessage):
		return *badRequest("the provider refused the follow-up as blank or oversized; nothing was sent"), false
	case errors.Is(err, codingagent.ErrTurnInFlight):
		return Error{Code: ErrTurnInFlight, Message: "the provider still has a turn, or events of the last one, in flight; nothing was sent", Retryable: true}, false
	case errors.Is(err, codingagent.ErrProviderRejected):
		// An answer, not a transient fault: the provider said it started nothing.
		return Error{Code: ErrDependency, Message: "the provider rejected the follow-up and started no turn; nothing was sent"}, false
	case errors.Is(err, context.DeadlineExceeded):
		return Error{Code: ErrContinuePending, Message: "the delivery budget ran out before anything was sent", Retryable: true}, false
	case errors.Is(err, context.Canceled):
		// The job's context ended: the run is being stopped or closed.
		return *runEnded("the run is stopping; nothing was sent"), true
	}
	return Error{Code: ErrDependency, Message: "the provider refused the follow-up for a reason this host does not know; nothing was sent"}, false
}

// compactOutputForClaim ensures job.output has room for claimLen bytes within
// maxManagedOutput. When compaction is needed, prior durable claim lines are
// preserved verbatim and only non-claim turn text is cut at safe neutralised
// boundaries via codingagent.CutNeutralised.
func compactOutputForClaim(job *managedJob, c *continuation, claimLen int) bool {
	if job.output.Len()+claimLen <= maxManagedOutput {
		return true
	}
	target := maxManagedOutput - claimLen
	if target < 0 {
		return false
	}
	existing := job.output.String()
	claimsTotal := 0
	for _, s := range c.claimSpans {
		if s.start >= 0 && s.end <= len(existing) && s.start <= s.end {
			claimsTotal += s.end - s.start
		}
	}
	if claimsTotal > target {
		return false
	}
	remText := target - claimsTotal
	var buf strings.Builder
	buf.Grow(target)
	newSpans := make([]outputSpan, 0, len(c.claimSpans))
	pos := 0
	for _, s := range c.claimSpans {
		if s.start < pos || s.end > len(existing) || s.start > s.end {
			continue
		}
		if s.start > pos && remText > 0 {
			kept := codingagent.CutNeutralised(existing[pos:s.start], remText)
			buf.WriteString(kept)
			remText -= len(kept)
		}
		spanStart := buf.Len()
		buf.WriteString(existing[s.start:s.end])
		newSpans = append(newSpans, outputSpan{start: spanStart, end: buf.Len()})
		pos = s.end
	}
	if pos < len(existing) && remText > 0 {
		kept := codingagent.CutNeutralised(existing[pos:], remText)
		buf.WriteString(kept)
	}
	job.output.Reset()
	job.output.WriteString(buf.String())
	c.claimSpans = newSpans
	job.truncated = true
	return true
}

// appendNote adds a line to the run's saved output when it fits. The claim line
// is the one that must fit; these are the record of what became of it.
func appendNote(job *managedJob, note string) {
	if job.output.Len()+len(note) <= maxManagedOutput {
		job.output.WriteString(note)
		return
	}
	job.truncated = true
}

// settleCallbacks resolves every callback the run still holds: a decision that
// was written to the provider is recorded as delivered, any other as cancelled
// for the given reason. The map is emptied so a parked run holds none.
func (r *ManagedRunner) settleCallbacks(ctx context.Context, job *managedJob, cancelled string) error {
	job.mu.Lock()
	snapshot := make(map[string]*managedCallback, len(job.callbacks))
	for id, callback := range job.callbacks {
		snapshot[id] = callback
	}
	job.mu.Unlock()
	var err error
	for id, callback := range snapshot {
		state, reason := "cancelled", cancelled
		if callback.delivered {
			// Retries the receipt written at delivery, which is a no-op once the
			// row is resolved.
			state, reason = "resolved", deliveredReason
		}
		if resolveErr := r.resolve(ctx, job, callback, state, reason); resolveErr != nil {
			err = errors.Join(err, resolveErr)
			continue
		}
		job.mu.Lock()
		delete(job.callbacks, id)
		job.mu.Unlock()
	}
	return err
}
