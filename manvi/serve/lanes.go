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

// policyLaneWidth is how many policy.check.file requests the policy lane runs
// concurrently so a slow code_graph.json load on one root does not stall
// file checks for other roots.
const policyLaneWidth = 4

// policyFileDeadline bounds one policy.check.file request on the policy lane.
const policyFileDeadline = 10 * time.Second

// laneFor names the lane op runs on, or "" for inline.
func laneFor(op string) string {
	switch op {
	case OpHello, OpPolicyCheckCommand, OpGovernanceStatus, OpPolicyBundleLoad, OpPolicyBundleStatus,
		OpChatPrepare, OpChatSettle, OpChatForget,
		opManagedStop, opManagedWake, opManagedFollow, OpServeStatus, OpServeTakeover,
		OpServeCancel, OpVerifyCancel, OpScanGet, OpScanCancel:
		// Inline ops perform only in-memory reads/writes or instant cancels:
		// none may queue behind a slow lane.
		return ""
	case OpPolicyCheckFile:
		// File policy checks touch the filesystem (stat/load code_graph.json);
		// running them on a bounded multi-worker lane keeps the read loop free.
		return "policy"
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
	case op == OpTasksOrganize || op == OpTasksSuggest:
		// Read-only board analytics hydrate cards and evidence; on their own lane
		// they do not block board CRUD writes on the work lane.
		return "work-analysis"
	case strings.HasPrefix(op, "devmap."):
		return "devmap"
	case strings.HasPrefix(op, "work.scan."):
		// Its own lane: a scan claim checks the index and must not queue
		// behind, or hold up, board reads and writes.
		return "scan"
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

// laneWidth is how many requests a lane runs at once. Most lanes are one: that
// is what keeps order within a family. Assist calls are independent model calls
// with no order to keep (bounded by maxAssistInFlight), and policy file checks
// are independent read-only evaluations bounded by policyLaneWidth.
func laneWidth(name string) int {
	switch name {
	case "assist":
		return assistLaneWidth
	case "policy":
		return policyLaneWidth
	default:
		return 1
	}
}

// deadlineFor bounds one lane request. A variable so a test can shorten it.
var deadlineFor = opDeadline

// opDeadline is each operation's own worst case with headroom, so the deadline
// only ever ends a request that is stuck.
func opDeadline(op string) time.Duration {
	switch {
	case op == OpPolicyCheckFile:
		return policyFileDeadline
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
	case op == OpServeStopAll:
		// The longest wait the op accepts (maxStopAllWait) plus the cancels around it.
		return maxStopAllWait + 30*time.Second
	case strings.HasPrefix(op, "devmap."), strings.HasPrefix(op, "work."):
		return time.Minute
	default:
		return 2 * time.Minute
	}
}

type laneEntry struct {
	id        string
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

type laneJob struct {
	ctx   context.Context
	req   Request
	entry *laneEntry
}

// lanes runs lane requests. The zero value is unusable; build with newLanes.
type lanes struct {
	s      *Server
	mu     sync.Mutex
	queues map[string]chan laneJob
	active map[string][]*laneEntry
	closed bool
	wg     sync.WaitGroup
}

func newLanes(s *Server) *lanes {
	return &lanes{
		s:      s,
		queues: map[string]chan laneJob{},
		active: map[string][]*laneEntry{},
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
	entry := &laneEntry{id: req.ID, cancel: jobCancel}
	select {
	case q <- laneJob{ctx: jobCtx, req: req, entry: entry}:
		l.active[req.ID] = append(l.active[req.ID], entry)
		return true
	default:
		jobCancel()
		return false
	}
}

// cancel cancels every queued or running lane request with requestID. It is
// idempotent and returns whether at least one matching entry was cancelled.
func (l *lanes) cancel(requestID string) bool {
	l.mu.Lock()
	entries := append([]*laneEntry(nil), l.active[requestID]...)
	l.mu.Unlock()
	if len(entries) == 0 {
		return false
	}
	cancelled := false
	for _, entry := range entries {
		if !entry.cancelled.Swap(true) {
			cancelled = true
		}
		entry.cancel()
	}
	return cancelled
}

func (l *lanes) removeEntry(entry *laneEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries := l.active[entry.id]
	for i, e := range entries {
		if e == entry {
			if len(entries) == 1 {
				delete(l.active, entry.id)
			} else {
				entries[i] = entries[len(entries)-1]
				entries[len(entries)-1] = nil
				l.active[entry.id] = entries[:len(entries)-1]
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
	defer func() {
		l.removeEntry(job.entry)
		job.entry.cancel()
	}()
	if job.entry.cancelled.Load() {
		l.s.writeResponse(Response{
			ID: job.req.ID,
			OK: false,
			Error: &Error{
				Code:    ErrCancelled,
				Message: "request was cancelled before execution",
			},
		})
		return
	}
	// The session context was cancelled (output write failure, stall, or
	// shutdown) after this job was queued: its response could never reach
	// the client, so skip it rather than run a mutation blind.
	if job.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(job.ctx, deadlineFor(job.req.Op))
	defer cancel()
	l.s.dispatchLane(ctx, job.req, job.entry)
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
		Code:      ErrBusy,
		Message:   fmt.Sprintf("the %s lane already has %d requests waiting; retry when an earlier one is answered", lane, laneQueue),
		Retryable: true,
	}}
}
