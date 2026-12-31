package serve

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Dispatch model.
//
// The read loop never runs an operation that can block. Cheap operations —
// hello, the policy checks, chat bookkeeping, stopping a managed run, and
// waking one — are answered inline, in arrival order. Everything else runs on
// a lane: one
// goroutine per operation family, taking its requests in arrival order (assist,
// whose calls are independent, has a few: see laneWidth).
//
// This replaced fully serial dispatch, under which one slow call held every
// other one: a capability.probe allowed ten minutes, or a managed.prepare
// waiting on a provider's handshake, and work.runs.managed.stop — an instant
// cancel — sat unanswered behind it. A host that timed out then tore the whole
// sidecar down, taking every managed session it hosted with it.
//
// Lanes keep the two properties serial dispatch had for free:
//
//   - Order within a family. Two workbench writes a host pipelines still run in
//     the order it sent them, so nothing that relied on serial execution of
//     store operations can observe a reordering.
//   - A bound. The number of goroutines is the number of lanes, fixed at
//     build time, and each lane queues at most laneQueue requests. A request
//     that finds its lane's queue full is answered E_BUSY at once rather than
//     buffered without limit.
//
// Responses are correlated by id, as protocol.go has always stated: a host
// with calls on two lanes can see the later one answered first.
//
// Each lane request runs under its own deadline, derived from the server
// context, so a stuck dependency costs one request rather than its lane
// forever. Work an operation hands to a background job — a managed run, an
// enhancement — runs on its own context and is not bounded by the request's.

// laneQueue is how many requests one lane holds beyond the one it is running.
const laneQueue = 32

// laneFor names the lane op runs on, or "" for inline.
func laneFor(op string) string {
	switch op {
	case OpHello, OpPolicyCheckFile, OpPolicyCheckCommand, OpGovernanceStatus, OpPolicyBundleVerifyAndApply, OpChatPrepare, OpChatSettle, OpChatForget,
		opManagedStop, opManagedWake, opManagedFollow, OpManagedQueue, OpServeStatus, OpServeState, OpServeTakeover,
		OpServeCancel, OpVerifyCancel, OpScanGet, OpScanCancel,
		OpBudgetRegister, OpBudgetStatus, OpBudgetRecord, OpBudgetRelease,
		OpMaviStop, OpMaviInterrupt,
		OpHostResourcesStatus, OpHostResourcesDirectives,
		OpSessionScheduleCreate, OpSessionScheduleList, OpSessionScheduleCancel,
		OpSessionApprovalsList, OpSessionApprovalsDecide:
		// serve.status only reads, serve.takeover on a controlling connection
		// only says it already controls, and cancel/status ops for in-flight
		// work must never queue behind a slow lane.
		return ""
	case OpServeStopAll:
		// It waits, up to a bound, for the jobs it cancelled to end. A lane of its
		// own, so it neither holds the read loop nor queues behind a prepare.
		return "control"
	case OpCapabilityProbe, OpLocalScan:
		return "local"
	}
	switch {
	case op == OpWorkRefine:
		// One model call that outlives the work lane's minute: on its own lane it
		// cannot hold the board reads and writes queued behind it.
		return "refine"
	case op == OpWorkReviewPR:
		// Reviewer model calls that run for minutes: on the work lane, whose
		// width is one, a review held every board read and write behind it.
		return "review"
	case op == OpWorkAssistComplete:
		// A model call of the host's own, independent of the refine and
		// enhancement slots. Its lane runs assistLaneWidth calls at once (see
		// laneWidth), so the second does not wait for the first.
		return "assist"
	case op == opManagedContinue:
		// It waits for the drive loop to write the follow-up, which is bounded by
		// continueSendBudget. Behind a prepare's handshake (up to three minutes) it
		// would not be answered inside its own deadline, so it has its own lane.
		return "managed-continue"
	case strings.HasPrefix(op, "work.scan."):
		// Its own lane: a scan claim checks the index and must not queue
		// behind, or hold up, board reads and writes.
		return "scan"
	case op == OpTasksOrganize || op == OpTasksSuggest:
		// Board-wide read analytics hydrate many items and must not hold up
		// board CRUD writes (such as work.items.put) on the work lane.
		return "work-read"
	case strings.HasPrefix(op, "work.mavi."):
		return "mavi"
	case strings.HasPrefix(op, "work.runs.managed."):
		return "managed"
	case strings.HasPrefix(op, "work."):
		return "work"
	default:
		return "module"
	}
}

// laneOf is laneFor for an op this server serves, and inline for one it does
// not, whose answer is the immediate unknown-op refusal.
func (s *Server) laneOf(op string) string {
	if _, ok := s.router.handlers[op]; !ok {
		return ""
	}
	return laneFor(op)
}

// opManagedStop is answered inline: it is an instant cancel, and the request it
// exists to interrupt may be the one occupying the managed lane.
const opManagedStop = "work.runs.managed.stop"

// opManagedWake is answered inline for the same reason. It only signals a live
// drive loop; queueing it behind prepare would deliver an approval late.
const opManagedWake = "work.runs.managed.wake"

// opManagedFollow is answered inline. It only records a message on a live job,
// or reports whether that message is armed. Queueing it behind prepare would
// miss the moment the turn ends.
const opManagedFollow = "work.runs.managed.follow"

// laneWidth is how many requests a lane runs at once. Every lane but assist is
// one: that is what keeps order within a family. Assist calls are independent
// model calls with no order to keep, and the runner bounds them to
// maxAssistInFlight; the lane is one wider so the call over the bound reaches
// the handler and is refused at once rather than queued behind the others.
func laneWidth(name string) int {
	if name == "assist" {
		return assistLaneWidth
	}
	return 1
}

// deadlineFor bounds one lane request. A variable so a test can shorten it.
var deadlineFor = opDeadline

// opDeadline is each operation's own worst case with headroom, so the deadline
// only ever ends a request that is stuck.
func opDeadline(op string) time.Duration {
	switch {
	case op == OpCapabilityProbe:
		return time.Duration(maxProbeTimeoutMS)*time.Millisecond + 30*time.Second
	case op == OpLocalScan:
		return 45 * time.Second
	case op == "work.runs.managed.prepare":
		// Claim and provider start: two bounded store calls, a version probe
		// and a handshake of up to 30s. The job itself outlives this.
		return 3 * time.Minute
	case op == OpWorkRefine:
		// The model call (enhancementJobTimeout) plus the grounding and board reads around it.
		return enhancementJobTimeout + 30*time.Second
	case op == OpWorkAssistComplete:
		// The model call (enhancementJobTimeout) plus provider resolution around it.
		return enhancementJobTimeout + 30*time.Second
	case op == OpWorkReviewPR:
		// The longest review the module allows (maxPRReviewTimeout), plus the
		// signing and ledger read after its own deadline ends the reviewers.
		return maxPRReviewTimeout + time.Minute
	case op == OpServeStopAll:
		// The longest wait the op accepts (maxStopAllWait) plus the cancels around it.
		return maxStopAllWait + 30*time.Second
	case strings.HasPrefix(op, "work."):
		return time.Minute
	default:
		return 2 * time.Minute
	}
}

type laneCancelEntry struct {
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

type laneJob struct {
	ctx    context.Context
	cancel context.CancelFunc
	req    Request
	entry  *laneCancelEntry
}

// lanes runs lane requests. The zero value is unusable; build with newLanes.
type lanes struct {
	s       *Server
	mu      sync.Mutex
	queues  map[string]chan laneJob
	cancels map[string][]*laneCancelEntry
	closed  bool
	wg      sync.WaitGroup
}

func newLanes(s *Server) *lanes {
	return &lanes{
		s:       s,
		queues:  map[string]chan laneJob{},
		cancels: map[string][]*laneCancelEntry{},
	}
}

// submit queues req on its lane, starting the lane on first use. It reports
// false when the lane is full or the server is draining; the caller answers
// E_BUSY.
func (l *lanes) submit(ctx context.Context, name string, req Request) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	q, ok := l.queues[name]
	if !ok {
		q = make(chan laneJob, laneQueue)
		l.queues[name] = q
		// The lane outlives the request that started it and serves every later
		// job on it; each job carries its own ctx, which run honours.
		for range laneWidth(name) {
			l.wg.Add(1)
			go l.run(q) //nolint:contextcheck // server-lifetime worker; see above
		}
	}
	jobCtx, jobCancel := context.WithCancel(ctx)
	entry := &laneCancelEntry{cancel: jobCancel}
	l.cancels[req.ID] = append(l.cancels[req.ID], entry)
	select {
	case q <- laneJob{ctx: jobCtx, cancel: jobCancel, req: req, entry: entry}:
		return true
	default:
		l.removeCancelLocked(req.ID, entry)
		jobCancel()
		return false
	}
}

// cancel cancels any queued or in-flight lane request with the given wire id.
func (l *lanes) cancel(id string) bool {
	l.mu.Lock()
	entries := append([]*laneCancelEntry(nil), l.cancels[id]...)
	l.mu.Unlock()
	if len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		entry.cancelled.Store(true)
		entry.cancel()
	}
	return true
}

func (l *lanes) removeCancel(id string, target *laneCancelEntry) {
	l.mu.Lock()
	l.removeCancelLocked(id, target)
	l.mu.Unlock()
}

func (l *lanes) removeCancelLocked(id string, target *laneCancelEntry) {
	entries := l.cancels[id]
	for i, entry := range entries {
		if entry == target {
			entries = append(entries[:i], entries[i+1:]...)
			if len(entries) == 0 {
				delete(l.cancels, id)
			} else {
				l.cancels[id] = entries
			}
			return
		}
	}
}

func (l *lanes) run(q chan laneJob) {
	defer l.wg.Done()
	for job := range q {
		l.runJob(job)
	}
}

func (l *lanes) runJob(job laneJob) {
	defer l.removeCancel(job.req.ID, job.entry)
	defer job.cancel()
	// The stream is dead, so this request could not be answered. Running it
	// anyway would let a mutating operation take effect with no one told.
	if l.s.streamFailed() {
		return
	}
	if job.entry.cancelled.Load() {
		l.s.writeResponse(Response{ID: job.req.ID, OK: false, Error: cancelledError()})
		return
	}
	ctx, cancel := context.WithTimeout(job.ctx, deadlineFor(job.req.Op))
	defer cancel()
	l.s.dispatchLane(ctx, job.req, job.entry)
}

func cancelledError() *Error {
	return &Error{
		Code:    ErrCancelled,
		Message: "request cancelled by serve.cancel",
	}
}

// drain stops accepting work and waits for every queued request to be
// answered. A closed stdin means the host has sent everything it will send,
// not that it stopped listening: a pipeline that writes its requests and then
// closes its end still reads every answer.
func (l *lanes) drain() {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		for _, q := range l.queues {
			close(q)
		}
	}
	l.mu.Unlock()
	l.wg.Wait()
}

// busy is the answer to a request its lane cannot take.
func busy(req Request, lane string) Response {
	return Response{ID: req.ID, OK: false, Error: &Error{
		Code:         ErrBusy,
		Message:      fmt.Sprintf("the %s lane already has %d requests waiting; retry when an earlier one is answered", lane, laneQueue),
		Retryable:    true,
		Reason:       ReasonLaneQueueFull,
		RetryAfterMs: retryAfterLaneBusyMs,
	}}
}
