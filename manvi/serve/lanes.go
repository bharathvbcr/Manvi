package serve

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// Dispatch model: keyed execution scheduler.
//
// Operations are classified explicitly by opMetadata rather than by static
// string prefixes, so a new operation cannot accidentally inherit head-of-line
// blocking from an unrelated family:
//
//   - execInline: instant control and cheap stateless ops answered directly on
//     the read loop (hello, policy.check.command, chat.*, serve.status,
//     serve.takeover, serve.cancel, work.scan.get, work.scan.cancel,
//     work.verify.cancel, work.runs.managed.stop/wake/follow).
//   - execConcurrentRead: bounded worker pools for independent read-only or
//     model-assist calls (policy.check.file, work.tasks.organize,
//     work.tasks.suggest, devmap.*, work.assist.complete).
//   - execKeyedSerial: 1-wide FIFO queues keyed by resource domain so pipelined
//     mutations (all store.WorkbenchMethods() on "work", managed lifecycle on
//     "managed", scan claim on "scan", etc.) never reorder.
//
// Every scheduled request is tracked in the scheduler's per-request
// cancellation registry so serve.cancel aborts both queued and running jobs
// and guarantees every accepted request receives exactly one NDJSON response.

// laneQueue is how many requests one scheduler lane holds waiting beyond the
// ones currently running.
const laneQueue = 32

// concurrentReadWidth bounds concurrent workers on a shared concurrent-read
// pool so a hostile host cannot spawn unbounded goroutines.
const concurrentReadWidth = 8

type execClass int

const (
	execInline execClass = iota
	execConcurrentRead
	execKeyedSerial
)

// opMeta declares an operation's execution class, lane/key name (reported in
// hello.op_limits), concurrency width, and server-side deadline.
type opMeta struct {
	class    execClass
	lane     string
	deadline time.Duration
	width    int
}

var (
	opMetadata = buildOpMetadata()
	// defaultModuleMeta is the fallback for dynamically registered module ops
	// not present in the built-in metadata table.
	defaultModuleMeta = opMeta{
		class:    execKeyedSerial,
		lane:     "module",
		deadline: 2 * time.Minute,
		width:    1,
	}
)

func buildOpMetadata() map[string]opMeta {
	m := map[string]opMeta{
		// Inline operations: instant control, cancel, and cheap stateless ops.
		OpHello:              {class: execInline},
		OpPolicyCheckCommand: {class: execInline},
		OpChatPrepare:        {class: execInline},
		OpChatSettle:         {class: execInline},
		OpChatForget:         {class: execInline},
		opManagedStop:        {class: execInline},
		opManagedWake:        {class: execInline},
		opManagedFollow:      {class: execInline},
		OpServeStatus:        {class: execInline},
		OpServeTakeover:      {class: execInline},
		OpServeCancel:        {class: execInline},
		OpScanGet:            {class: execInline},
		OpScanCancel:         {class: execInline},
		OpVerifyCancel:       {class: execInline},

		// Concurrent read operations: bounded parallel worker pools.
		OpPolicyCheckFile:    {class: execConcurrentRead, lane: "read", deadline: 30 * time.Second, width: concurrentReadWidth},
		OpTasksOrganize:      {class: execConcurrentRead, lane: "read", deadline: time.Minute, width: concurrentReadWidth},
		OpTasksSuggest:       {class: execConcurrentRead, lane: "read", deadline: time.Minute, width: concurrentReadWidth},
		OpWorkAssistComplete: {class: execConcurrentRead, lane: "assist", deadline: enhancementJobTimeout + 30*time.Second, width: assistLaneWidth},

		// Keyed serial operations: strictly FIFO per resource key.
		OpDevmapStatus:                {class: execKeyedSerial, lane: "devmap", deadline: time.Minute, width: 1},
		OpDevmapQuery:                 {class: execKeyedSerial, lane: "devmap", deadline: time.Minute, width: 1},
		OpServeStopAll:                {class: execKeyedSerial, lane: "control", deadline: maxStopAllWait + 30*time.Second, width: 1},
		OpCapabilityProbe:             {class: execKeyedSerial, lane: "local", deadline: time.Duration(maxProbeTimeoutMS)*time.Millisecond + 30*time.Second, width: 1},
		OpLocalScan:                   {class: execKeyedSerial, lane: "local", deadline: 45 * time.Second, width: 1},
		OpWorkRefine:                  {class: execKeyedSerial, lane: "refine", deadline: enhancementJobTimeout + 30*time.Second, width: 1},
		opManagedContinue:             {class: execKeyedSerial, lane: "managed-continue", deadline: time.Minute, width: 1},
		"work.runs.managed.prepare":   {class: execKeyedSerial, lane: "managed", deadline: 3 * time.Minute, width: 1},
		"work.runs.managed.activate":  {class: execKeyedSerial, lane: "managed", deadline: time.Minute, width: 1},
		OpScanGaps:                    {class: execKeyedSerial, lane: "scan", deadline: time.Minute, width: 1},
		OpVerifyTask:                  {class: execKeyedSerial, lane: "work", deadline: time.Minute, width: 1},
		OpVerifyGet:                   {class: execKeyedSerial, lane: "work", deadline: time.Minute, width: 1},
		"work.enhancements.generate":  {class: execKeyedSerial, lane: "work", deadline: time.Minute, width: 1},
		"work.enhancements.wake":      {class: execKeyedSerial, lane: "work", deadline: time.Minute, width: 1},
		"work.enhancements.worker":    {class: execKeyedSerial, lane: "work", deadline: time.Minute, width: 1},
		"work.enhancements.configuration": {class: execKeyedSerial, lane: "work", deadline: time.Minute, width: 1},
		OpHarnessResolve:              {class: execKeyedSerial, lane: "module", deadline: 2 * time.Minute, width: 1},
	}
	// Every workbench store method (all mutating ops and store reads that may
	// follow pipelined mutations) is explicitly classified as keyed serial on
	// the "work" key so pipelined writes never reorder.
	for _, method := range store.WorkbenchMethods() {
		m["work."+method] = opMeta{
			class:    execKeyedSerial,
			lane:     "work",
			deadline: time.Minute,
			width:    1,
		}
	}
	return m
}

// metaFor returns the explicit execution metadata for op, or defaultModuleMeta
// for dynamically registered module operations.
func metaFor(op string) opMeta {
	if meta, ok := opMetadata[op]; ok {
		return meta
	}
	return defaultModuleMeta
}

// laneFor names the lane/key op runs on, or "" for inline.
func laneFor(op string) string {
	meta := metaFor(op)
	if meta.class == execInline {
		return ""
	}
	return meta.lane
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

func laneWidthFor(meta opMeta) int {
	if meta.class == execConcurrentRead {
		if meta.width > 0 {
			return meta.width
		}
		return concurrentReadWidth
	}
	return 1
}

// deadlineFor bounds one scheduled request. A variable so a test can shorten it.
var deadlineFor = opDeadline

// opDeadline returns the operation's configured deadline from opMetadata.
func opDeadline(op string) time.Duration {
	return metaFor(op).deadline
}

const (
	jobQueued int32 = iota
	jobRunning
	jobCancelledQueued
)

type laneJob struct {
	ctx       context.Context
	cancel    context.CancelFunc
	req       Request
	state     atomic.Int32
	cancelled atomic.Bool
}

// lanes is the keyed execution scheduler and per-request cancellation registry.
// The zero value is unusable; build with newLanes.
type lanes struct {
	s        *Server
	mu       sync.Mutex
	queues   map[string]chan *laneJob
	inFlight map[string][]*laneJob
	closed   bool
	wg       sync.WaitGroup
}

func newLanes(s *Server) *lanes {
	return &lanes{
		s:        s,
		queues:   map[string]chan *laneJob{},
		inFlight: map[string][]*laneJob{},
	}
}

// submit queues req on its lane/key, starting its bounded worker(s) on first
// use, and registers it for serve.cancel. It reports false when the lane is
// full or the scheduler is draining; the caller answers E_BUSY.
func (l *lanes) submit(ctx context.Context, meta opMeta, req Request) bool {
	jobCtx, jobCancel := context.WithCancel(ctx)
	job := &laneJob{
		ctx:    jobCtx,
		cancel: jobCancel,
		req:    req,
	}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		jobCancel()
		return false
	}
	q, ok := l.queues[meta.lane]
	if !ok {
		q = make(chan *laneJob, laneQueue)
		l.queues[meta.lane] = q
		// Workers outlive the request that started them and serve every later
		// job on this key/pool; each job carries its own ctx, which run honours.
		for range laneWidthFor(meta) {
			l.wg.Add(1)
			go l.run(q) //nolint:contextcheck // server-lifetime worker; see above
		}
	}
	select {
	case q <- job:
		l.inFlight[req.ID] = append(l.inFlight[req.ID], job)
		l.mu.Unlock()
		return true
	default:
		l.mu.Unlock()
		jobCancel()
		return false
	}
}

// cancel aborts any queued or running scheduled job(s) matching id. Queued jobs
// are answered E_CANCELLED immediately and skipped by their worker; running
// jobs have their context cancelled and return E_CANCELLED when their handler
// unwinds.
func (l *lanes) cancel(id string) bool {
	l.mu.Lock()
	jobs := l.inFlight[id]
	if len(jobs) == 0 {
		l.mu.Unlock()
		return false
	}
	delete(l.inFlight, id)
	l.mu.Unlock()

	for _, job := range jobs {
		job.cancelled.Store(true)
		if job.state.CompareAndSwap(jobQueued, jobCancelledQueued) {
			job.cancel()
			l.s.writeResponse(cancelledResponse(job.req.ID))
			continue
		}
		job.cancel()
	}
	return true
}

func (l *lanes) finishJob(job *laneJob) {
	l.mu.Lock()
	if list := l.inFlight[job.req.ID]; len(list) > 0 {
		kept := list[:0]
		for _, candidate := range list {
			if candidate != job {
				kept = append(kept, candidate)
			}
		}
		if len(kept) == 0 {
			delete(l.inFlight, job.req.ID)
		} else {
			l.inFlight[job.req.ID] = kept
		}
	}
	l.mu.Unlock()
	job.cancel()
}

func (l *lanes) run(q chan *laneJob) {
	defer l.wg.Done()
	for job := range q {
		if !job.state.CompareAndSwap(jobQueued, jobRunning) {
			// Cancelled while queued; E_CANCELLED was already sent.
			l.finishJob(job)
			continue
		}
		ctx, cancelTimeout := context.WithTimeout(job.ctx, deadlineFor(job.req.Op))
		l.s.dispatchJob(ctx, job)
		cancelTimeout()
		l.finishJob(job)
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
		Code:      ErrBusy,
		Message:   fmt.Sprintf("the %s lane already has %d requests waiting; retry when an earlier one is answered", lane, laneQueue),
		Retryable: true,
	}}
}

func cancelledResponse(id string) Response {
	return Response{ID: id, OK: false, Error: &Error{
		Code:    ErrCancelled,
		Message: "request was cancelled",
	}}
}
