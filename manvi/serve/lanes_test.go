package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockingModule registers ops that hold their lane until released, and an
// instant stand-in for work.runs.managed.stop.
type blockingModule struct {
	release chan struct{}
	started chan string
	mu      sync.Mutex
	order   []string
}

func newBlockingModule() *blockingModule {
	return &blockingModule{release: make(chan struct{}), started: make(chan string, 1024)}
}

func (m *blockingModule) Configure(r *Router) error {
	block := func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		var p struct {
			Tag string `json:"tag"`
		}
		_ = json.Unmarshal(raw, &p)
		m.mu.Lock()
		m.order = append(m.order, p.Tag)
		m.mu.Unlock()
		m.started <- p.Tag
		select {
		case <-m.release:
			return map[string]string{"tag": p.Tag}, nil
		case <-ctx.Done():
			return nil, &Error{Code: ErrDependency, Message: ctx.Err().Error(), Retryable: true}
		}
	}
	for _, op := range []string{"work.runs.managed.prepare", "work.items.update", "test.block"} {
		if err := r.Register(op, block); err != nil {
			return err
		}
	}
	return r.Register(opManagedStop, func(context.Context, json.RawMessage) (any, *Error) {
		return map[string]bool{"stopped": true}, nil
	})
}

// session drives a server over a pipe the test writes to, and collects its
// responses as they arrive.
type session struct {
	t   *testing.T
	in  *io.PipeWriter
	got chan Response
	// early holds responses read while waiting for a different id, in arrival
	// order per id, so awaiting ids in an order other than the one they were
	// answered in loses none, and a reused id loses neither answer.
	early map[string][]Response
	done  chan error
	srvMu sync.Mutex
}

func startSession(t *testing.T, ctx context.Context, opts Options) *session {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &session{t: t, in: inW, got: make(chan Response, 4096), done: make(chan error, 1)}
	srv := New(outW, opts)
	go func() {
		err := srv.Serve(ctx, inR)
		_ = outW.Close()
		s.done <- err
	}()
	go func() {
		dec := json.NewDecoder(outR)
		for {
			var r Response
			if err := dec.Decode(&r); err != nil {
				close(s.got)
				return
			}
			s.got <- r
		}
	}()
	s.send("__start_hello__", OpHello, `{"protocol":1,"host":"test"}`)
	if r := s.await("__start_hello__", 5*time.Second); !r.OK {
		t.Fatalf("startSession hello failed: %+v", r.Error)
	}
	return s
}

func (s *session) send(id, op string, params string) {
	s.t.Helper()
	req := Request{ID: id, Op: op}
	if params != "" {
		req.Params = json.RawMessage(params)
	}
	line, err := json.Marshal(req)
	if err != nil {
		s.t.Fatal(err)
	}
	if _, err := s.in.Write(append(line, '\n')); err != nil {
		s.t.Fatal(err)
	}
}

func (s *session) await(id string, within time.Duration) Response {
	s.t.Helper()
	if held := s.early[id]; len(held) > 0 {
		if len(held) == 1 {
			delete(s.early, id)
		} else {
			s.early[id] = held[1:]
		}
		return held[0]
	}
	deadline := time.After(within)
	for {
		select {
		case r, ok := <-s.got:
			if !ok {
				s.t.Fatalf("stream ended before %q was answered", id)
			}
			if r.ID == id {
				return r
			}
			if s.early == nil {
				s.early = map[string][]Response{}
			}
			s.early[r.ID] = append(s.early[r.ID], r)
		case <-deadline:
			s.t.Fatalf("%q was not answered within %v", id, within)
		}
	}
}

// awaitAll returns the answer to every id in ids, whichever order they arrive in,
// all within one shared budget. It is await per id: await keeps every answer it
// reads past for a later await, so the order the ids are awaited in does not
// matter and no other id's answer is lost.
func (s *session) awaitAll(within time.Duration, ids ...string) map[string]Response {
	s.t.Helper()
	deadline := time.Now().Add(within)
	got := make(map[string]Response, len(ids))
	for _, id := range ids {
		got[id] = s.await(id, time.Until(deadline))
	}
	return got
}

// The defect lanes exist for: an instant cancel waited behind a slow call.
// Under serial dispatch this stop was answered only after prepare returned.
func TestStopIsAnsweredWhilePrepareHoldsItsLane(t *testing.T) {
	m := newBlockingModule()
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	defer close(m.release)
	s.send("prep", "work.runs.managed.prepare", `{"tag":"prep"}`)
	<-m.started
	start := time.Now()
	s.send("stop", opManagedStop, "")
	if r := s.await("stop", time.Second); !r.OK {
		t.Fatalf("stop failed: %+v", r.Error)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("stop answered after %v while prepare held the managed lane", elapsed)
	}
	for _, tc := range []struct {
		op     string
		params string
	}{
		{OpHello, `{"protocol":1}`},
		{OpPolicyCheckCommand, `{"command":"true","root":"/tmp"}`},
	} {
		s.send(tc.op, tc.op, tc.params)
		if r := s.await(tc.op, time.Second); !r.OK && tc.op == OpHello {
			t.Fatalf("%s failed: %+v", tc.op, r.Error)
		}
	}
}

// Different families do not wait on each other.
func TestASlowLaneDoesNotHoldAnotherLane(t *testing.T) {
	m := newBlockingModule()
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	s.send("prep", "work.runs.managed.prepare", `{"tag":"prep"}`)
	<-m.started
	s.send("item", "work.items.update", `{"tag":"item"}`)
	select {
	case tag := <-m.started:
		if tag != "item" {
			t.Fatalf("started %q, want item", tag)
		}
	case <-time.After(time.Second):
		t.Fatal("a work op waited behind a managed prepare")
	}
	close(m.release)
	// Two lanes answer in whichever order they finish, so read both ids from
	// one stream rather than awaiting them in a fixed order.
	for pending := 2; pending > 0; pending-- {
		select {
		case r := <-s.got:
			if r.ID != "prep" && r.ID != "item" {
				t.Fatalf("unexpected response %q", r.ID)
			}
		case <-time.After(time.Second):
			t.Fatalf("%d of prep and item were not answered", pending)
		}
	}
}

// Within one family, requests keep the order they arrived in, as they did
// under serial dispatch.
func TestALaneRunsItsRequestsInArrivalOrder(t *testing.T) {
	m := newBlockingModule()
	close(m.release)
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	// No more than the lane can hold waiting. Past laneQueue the outcome is
	// scheduling, not ordering: an overflow is answered E_BUSY on the read loop,
	// ahead of the lane's own replies. TestAFullLaneIsBusyAndBounded owns the
	// overflow.
	const n = laneQueue
	for i := range n {
		tag := "t" + strings.Repeat("x", i)
		s.send(tag, "work.items.update", `{"tag":"`+tag+`"}`)
	}
	for i := range n {
		s.await("t"+strings.Repeat("x", i), 5*time.Second)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, tag := range m.order {
		if want := "t" + strings.Repeat("x", i); tag != want {
			t.Fatalf("lane ran %q at position %d, want %q", tag, i, want)
		}
	}
}

// A full lane answers E_BUSY at once, retryably, instead of queueing without
// limit; and the number of goroutines does not grow with the flood.
func TestAFullLaneIsBusyAndBounded(t *testing.T) {
	m := newBlockingModule()
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	s.send("first", "test.block", `{"tag":"first"}`)
	<-m.started
	before := runtime.NumGoroutine()
	const flood = 2000
	for i := range flood {
		s.send("f"+strconv.Itoa(i), "test.block", `{}`)
	}
	busyCount := 0
	for i := range flood - laneQueue {
		r := s.await("f"+strconv.Itoa(laneQueue+i), 5*time.Second)
		if r.OK || r.Error == nil || r.Error.Code != ErrBusy || !r.Error.Retryable {
			t.Fatalf("request past the queue: %+v, want a retryable E_BUSY", r)
		}
		busyCount++
	}
	if grown := runtime.NumGoroutine() - before; grown > 5 {
		t.Fatalf("%d goroutines appeared for a flood of %d requests", grown, flood)
	}
	close(m.release)
	if busyCount != flood-laneQueue {
		t.Fatalf("busy = %d, want %d", busyCount, flood-laneQueue)
	}
	s.await("first", 5*time.Second)
	for i := range laneQueue {
		if r := s.await("f"+strconv.Itoa(i), 5*time.Second); !r.OK {
			t.Fatalf("queued request %d failed: %+v", i, r.Error)
		}
	}
}

// A stuck request ends at its deadline and its lane carries on.
func TestALaneRequestEndsAtItsDeadline(t *testing.T) {
	old := deadlineFor
	deadlineFor = func(string) time.Duration { return 50 * time.Millisecond }
	defer func() { deadlineFor = old }()
	m := newBlockingModule()
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	s.send("stuck", "test.block", `{"tag":"stuck"}`)
	r := s.await("stuck", 2*time.Second)
	if r.OK || r.Error == nil || !strings.Contains(r.Error.Message, "deadline") {
		t.Fatalf("stuck request: %+v, want it ended by its deadline", r)
	}
	close(m.release)
	s.send("next", "test.block", `{"tag":"next"}`)
	if r := s.await("next", 2*time.Second); !r.OK {
		t.Fatalf("the lane did not recover: %+v", r.Error)
	}
}

// Cancelling the server ends the work in flight on every lane, and Serve
// returns once each accepted request has been answered.
func TestCancellingTheServerEndsLaneWork(t *testing.T) {
	m := newBlockingModule()
	ctx, cancel := context.WithCancel(context.Background())
	s := startSession(t, ctx, Options{Modules: []Module{m}})
	s.send("a", "test.block", `{"tag":"a"}`)
	s.send("b", "work.runs.managed.prepare", `{"tag":"b"}`)
	<-m.started
	<-m.started
	cancel()
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return after cancellation")
	}
}

// A host that writes its requests and closes stdin still reads every answer:
// end of input drains the lanes rather than abandoning them.
func TestEndOfInputDrainsEveryLane(t *testing.T) {
	m := newBlockingModule()
	close(m.release)
	var in strings.Builder
	ids := []string{}
	for i, op := range []string{OpHello, "test.block", "work.items.update", "work.runs.managed.prepare", OpHello, "test.block"} {
		id := "r" + strconv.Itoa(i)
		ids = append(ids, id)
		params := json.RawMessage(`{"tag":"` + id + `"}`)
		if op == OpHello {
			params = json.RawMessage(`{"protocol":1,"tag":"` + id + `"}`)
		}
		line, _ := json.Marshal(Request{ID: id, Op: op, Params: params})
		in.Write(append(line, '\n'))
	}
	responses := runLines(t, Options{Modules: []Module{m}}, in.String())
	for _, r := range byID(t, responses, ids...) {
		if !r.OK {
			t.Fatalf("%s: %+v", r.ID, r.Error)
		}
	}
}

// An unknown op is refused on the read loop. Queued on a lane it waited behind
// whatever held that lane, and could be answered after a request sent later.
func TestAnUnknownOpIsRefusedWithoutWaitingOnALane(t *testing.T) {
	m := newBlockingModule()
	defer close(m.release)
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	s.send("hold", "test.block", `{"tag":"hold"}`)
	<-m.started
	start := time.Now()
	s.send("nope", "no.such.op", "")
	r := s.await("nope", time.Second)
	if r.OK || r.Error == nil || r.Error.Code != ErrBadRequest {
		t.Fatalf("unknown op: %+v, want E_BAD_REQUEST", r)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("an unknown op waited %v behind a busy lane", elapsed)
	}
}

// hello tells a host how long each op may take and on which lane, read from the
// same functions that enforce them, so a host's client timeout cannot drift
// from the server's deadline.
func TestHelloAdvertisesEachOpsLaneAndDeadline(t *testing.T) {
	m := newBlockingModule()
	resp := roundTrip(t, Options{Modules: []Module{m}}, Request{ID: "h", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	var hello HelloResult
	if err := json.Unmarshal(resp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	if len(hello.OpLimits) != len(hello.Ops) {
		t.Fatalf("op_limits covers %d of %d ops", len(hello.OpLimits), len(hello.Ops))
	}
	for _, op := range hello.Ops {
		got, ok := hello.OpLimits[op]
		if !ok {
			t.Fatalf("op_limits omits %s", op)
		}
		lane := laneFor(op)
		switch {
		case lane == "" && (got.Lane != "inline" || got.DeadlineMS != 0):
			t.Errorf("%s is inline but advertised %+v", op, got)
		case lane != "" && (got.Lane != lane || got.DeadlineMS != opDeadline(op).Milliseconds()):
			t.Errorf("%s advertised %+v, enforced lane %q deadline %v", op, got, lane, opDeadline(op))
		}
	}
	if got := hello.OpLimits["work.runs.managed.prepare"]; got.Lane != "managed" || got.DeadlineMS != 180000 {
		t.Fatalf("prepare = %+v", got)
	}
	if laneFor(opManagedWake) != "" {
		t.Fatal("wake must be inline so a decision is not queued behind prepare")
	}
	if laneFor(opManagedFollow) != "" {
		t.Fatal("follow must be inline so a queued message is not parked behind the turn")
	}
}

// Awaiting ids in a different order than they were answered must not lose the
// earlier answers: the assist wire test awaits "one" and "two" while either may
// finish first.
func TestSessionAwaitKeepsResponsesForLaterAwaits(t *testing.T) {
	s := startSession(t, t.Context(), Options{})
	s.send("a", OpHello, `{"protocol":1}`)
	s.send("b", OpHello, `{"protocol":1}`)
	// Hello is answered inline, in arrival order, so "a" is read first here.
	if r := s.await("b", 5*time.Second); r.ID != "b" || !r.OK {
		t.Fatalf("b = %+v", r)
	}
	if r := s.await("a", 5*time.Second); r.ID != "a" || !r.OK {
		t.Fatalf("a = %+v", r)
	}
	// A reused id keeps both answers: neither overwrites the other while held.
	s.send("c", OpHello, `{"protocol":1}`)
	s.send("c", OpHello, `{"protocol":1}`)
	s.send("d", OpHello, `{"protocol":1}`)
	if r := s.await("d", 5*time.Second); r.ID != "d" || !r.OK {
		t.Fatalf("d = %+v", r)
	}
	for i := range 2 {
		if r := s.await("c", 5*time.Second); r.ID != "c" || !r.OK {
			t.Fatalf("c #%d = %+v", i+1, r)
		}
	}
}

// serve.cancel runs inline, cancels both running and queued lane requests, and
// normalizes their terminal responses to E_CANCELLED without dropping the
// connection or wedging the lane.
func TestServeCancelCancelsRunningAndQueuedLaneRequests(t *testing.T) {
	m := newBlockingModule()
	s := startSession(t, t.Context(), Options{Modules: []Module{m}})
	defer close(m.release)

	s.send("slow", "test.block", `{"tag":"slow"}`)
	if tag := <-m.started; tag != "slow" {
		t.Fatalf("started %q, want slow", tag)
	}
	// Queue a second request behind "slow" on the same lane.
	s.send("queued", "test.block", `{"tag":"queued"}`)

	// Cancel the queued request first, then the running one.
	s.send("c-queued", OpServeCancel, `{"id":"queued"}`)
	cq := s.await("c-queued", time.Second)
	if !cq.OK {
		t.Fatalf("cancel queued failed: %+v", cq.Error)
	}
	var cqRes ServeCancelResult
	if err := json.Unmarshal(cq.Result, &cqRes); err != nil {
		t.Fatal(err)
	}
	if cqRes.ID != "queued" || !cqRes.Cancelled {
		t.Fatalf("cancel queued result = %+v, want {ID:queued Cancelled:true}", cqRes)
	}

	start := time.Now()
	s.send("c-slow", OpServeCancel, `{"id":"slow"}`)
	cs := s.await("c-slow", time.Second)
	if !cs.OK {
		t.Fatalf("cancel slow failed: %+v", cs.Error)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("serve.cancel waited %v behind a blocked lane", elapsed)
	}
	var csRes ServeCancelResult
	if err := json.Unmarshal(cs.Result, &csRes); err != nil {
		t.Fatal(err)
	}
	if csRes.ID != "slow" || !csRes.Cancelled {
		t.Fatalf("cancel slow result = %+v, want {ID:slow Cancelled:true}", csRes)
	}

	got := s.awaitAll(2*time.Second, "slow", "queued")
	for _, id := range []string{"slow", "queued"} {
		r := got[id]
		if r.OK || r.Error == nil || r.Error.Code != ErrCancelled {
			t.Fatalf("%s response = %+v, want %s", id, r, ErrCancelled)
		}
	}

	// The queued request was cancelled before it started, so it never ran.
	m.mu.Lock()
	order := append([]string(nil), m.order...)
	m.mu.Unlock()
	if len(order) != 1 || order[0] != "slow" {
		t.Fatalf("handler ran %v, want only [slow]", order)
	}

	// Cancelling an unknown id is a non-error no-op.
	s.send("c-none", OpServeCancel, `{"id":"no-such-id"}`)
	cn := s.await("c-none", time.Second)
	if !cn.OK {
		t.Fatalf("cancel unknown failed: %+v", cn.Error)
	}
	var cnRes ServeCancelResult
	if err := json.Unmarshal(cn.Result, &cnRes); err != nil {
		t.Fatal(err)
	}
	if cnRes.Cancelled {
		t.Fatalf("cancel unknown reported cancelled=true: %+v", cnRes)
	}

	// Empty id is refused.
	s.send("c-empty", OpServeCancel, `{}`)
	ce := s.await("c-empty", time.Second)
	if ce.OK || ce.Error == nil || ce.Error.Code != ErrBadRequest {
		t.Fatalf("cancel empty = %+v, want %s", ce, ErrBadRequest)
	}
}

type laneSplitModule struct {
	release chan struct{}
	started chan string
}

func (m *laneSplitModule) Configure(r *Router) error {
	block := func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		var p struct {
			Tag string `json:"tag"`
		}
		_ = json.Unmarshal(raw, &p)
		m.started <- p.Tag
		select {
		case <-m.release:
			return map[string]string{"tag": p.Tag}, nil
		case <-ctx.Done():
			return nil, &Error{Code: ErrDependency, Message: ctx.Err().Error(), Retryable: true}
		}
	}
	fast := func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return map[string]bool{"ok": true}, nil
	}
	for _, op := range []string{OpScanGaps, OpTasksOrganize, OpTasksSuggest} {
		if err := r.Register(op, block); err != nil {
			return err
		}
	}
	for _, op := range []string{OpScanGet, OpScanCancel, "work.items.put"} {
		if err := r.Register(op, fast); err != nil {
			return err
		}
	}
	return nil
}

// work.scan.cancel, work.scan.get, and work.items.put complete without waiting
// behind work.scan.gaps or work.tasks.organize.
func TestScanControlsAndBoardCRUDDoNotQueueBehindScansOrAnalytics(t *testing.T) {
	if laneFor(OpScanGet) != "" || laneFor(OpScanCancel) != "" {
		t.Fatalf("scan controls lanes = get:%q cancel:%q, want inline", laneFor(OpScanGet), laneFor(OpScanCancel))
	}
	if laneFor(OpTasksOrganize) != "work-read" || laneFor(OpTasksSuggest) != "work-read" {
		t.Fatalf("analytics lanes = organize:%q suggest:%q, want work-read", laneFor(OpTasksOrganize), laneFor(OpTasksSuggest))
	}
	if laneFor("work.items.put") != "work" {
		t.Fatalf("work.items.put lane = %q, want work", laneFor("work.items.put"))
	}
	if laneFor(OpServeCancel) != "" || laneFor(OpVerifyCancel) != "" {
		t.Fatalf("cancel ops lanes = serve:%q verify:%q, want inline", laneFor(OpServeCancel), laneFor(OpVerifyCancel))
	}

	m := &laneSplitModule{release: make(chan struct{}), started: make(chan string, 16)}
	s := startSession(t, t.Context(), Options{Modules: []Module{m}})
	defer close(m.release)

	// Hold both the scan lane and the work-read lane.
	s.send("scan-run", OpScanGaps, `{"tag":"scan"}`)
	s.send("org-run", OpTasksOrganize, `{"tag":"organize"}`)
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case tag := <-m.started:
			seen[tag] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for scan and organize to start; saw %v", seen)
		}
	}

	start := time.Now()
	s.send("scan-get", OpScanGet, `{}`)
	s.send("scan-cancel", OpScanCancel, `{}`)
	s.send("item-put", "work.items.put", `{}`)
	got := s.awaitAll(time.Second, "scan-get", "scan-cancel", "item-put")
	for _, id := range []string{"scan-get", "scan-cancel", "item-put"} {
		if !got[id].OK {
			t.Fatalf("%s failed: %+v", id, got[id].Error)
		}
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("scan controls and board CRUD waited %v behind blocked scan/organize", elapsed)
	}
}

type failOnceWriter struct {
	mu     sync.Mutex
	err    error
	failOn int
	writes int
	failed chan struct{}
	buf    bytes.Buffer
}

func (w *failOnceWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes++
	target := w.failOn
	if target <= 0 {
		target = 1
	}
	if w.writes == target {
		close(w.failed)
		return 0, w.err
	}
	return w.buf.Write(p)
}

func (w *failOnceWriter) writeCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

type pausableWriter struct {
	mu      sync.Mutex
	started chan struct{}
	once    sync.Once
	unblock chan struct{}
	aborted atomic.Bool
	buf     bytes.Buffer
}

func newPausableWriter() *pausableWriter {
	return &pausableWriter{
		started: make(chan struct{}),
		unblock: make(chan struct{}),
	}
}

func (w *pausableWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.unblock
	if w.aborted.Load() {
		return 0, io.ErrClosedPipe
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *pausableWriter) release() {
	select {
	case <-w.unblock:
	default:
		close(w.unblock)
	}
}

func (w *pausableWriter) abort() {
	w.aborted.Store(true)
	w.release()
}

func (w *pausableWriter) output() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type slowWriter struct {
	delay time.Duration
	mu    sync.Mutex
	buf   bytes.Buffer
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *slowWriter) output() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type funcModule struct {
	handlers map[string]Handler
}

func (m *funcModule) Configure(r *Router) error {
	for op, h := range m.handlers {
		if err := r.Register(op, h); err != nil {
			return err
		}
	}
	return nil
}

// A single transient lane write error must abort Serve, return the error, and
// stop follow-up mutating lane operations from executing.
func TestTransientLaneWriteErrorAbortsServeAndSkipsMutations(t *testing.T) {
	wantErr := errors.New("transient lane write error")
	fw := &failOnceWriter{err: wantErr, failOn: 2, failed: make(chan struct{})}

	holdStarted := make(chan struct{})
	var postErrorMutations atomic.Int32
	mod := &funcModule{handlers: map[string]Handler{
		"work.runs.managed.prepare": func(_ context.Context, _ json.RawMessage) (any, *Error) {
			return map[string]bool{"prepared": true}, nil
		},
		"work.items.update": func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			var p struct {
				Hold bool `json:"hold"`
			}
			_ = json.Unmarshal(raw, &p)
			if p.Hold {
				close(holdStarted)
				<-ctx.Done()
				return nil, &Error{Code: ErrDependency, Message: ctx.Err().Error(), Retryable: true}
			}
			postErrorMutations.Add(1)
			return map[string]bool{"updated": true}, nil
		},
	}}

	inR, inW := io.Pipe()
	srv := New(fw, Options{Modules: []Module{mod}})
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(context.Background(), inR)
	}()

	writeReq := func(id, op, params string) {
		t.Helper()
		req := Request{ID: id, Op: op}
		if params != "" {
			req.Params = json.RawMessage(params)
		}
		line, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	// Complete the mandatory hello handshake first (write #1).
	writeReq("h0", OpHello, `{"protocol":1}`)

	// Occupy the work lane with a held request and queue follow-up mutations behind it.
	writeReq("hold", "work.items.update", `{"hold":true}`)
	select {
	case <-holdStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("held work op did not start")
	}
	for i := range 5 {
		writeReq("mut-"+strconv.Itoa(i), "work.items.update", `{}`)
	}

	// Trigger a response on another lane that hits the transient write error.
	writeReq("prep", "work.runs.managed.prepare", `{}`)
	select {
	case <-fw.failed:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not hit the transient error")
	}

	select {
	case err := <-serveDone:
		if !errors.Is(err, wantErr) {
			t.Fatalf("Serve returned %v, want %v", err, wantErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not abort after transient lane write error")
	}
	_ = inW.Close()

	if got := postErrorMutations.Load(); got != 0 {
		t.Fatalf("%d follow-up mutating lane operations ran after write error, want 0", got)
	}
	if got := fw.writeCount(); got != 2 {
		t.Fatalf("writer attempted %d writes after error, want 2 (hello + failed lane frame)", got)
	}
}

// Pausing the output writer below socketWriteStall must not block inline
// work.runs.managed.stop while the bounded response queue absorbs lane frames.
func TestInlineStopRespondsWhileWriterPaused(t *testing.T) {
	pw := newPausableWriter()
	stopRan := make(chan struct{})
	laneDone := make(chan struct{}, 8)
	mod := &funcModule{handlers: map[string]Handler{
		"work.items.update": func(_ context.Context, raw json.RawMessage) (any, *Error) {
			laneDone <- struct{}{}
			return map[string]bool{"ok": true}, nil
		},
		opManagedStop: func(_ context.Context, _ json.RawMessage) (any, *Error) {
			close(stopRan)
			return map[string]bool{"stopped": true}, nil
		},
	}}

	inR, inW := io.Pipe()
	srv := New(pw, Options{Modules: []Module{mod}})
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(context.Background(), inR)
	}()

	writeReq := func(id, op string) {
		t.Helper()
		line, err := json.Marshal(Request{ID: id, Op: op})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	// Complete the mandatory hello handshake first, then send a burst of lane requests.
	helloLine, err := json.Marshal(Request{ID: "h0", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.Write(append(helloLine, '\n')); err != nil {
		t.Fatal(err)
	}
	const burst = 4
	for i := range burst {
		writeReq("u"+strconv.Itoa(i), "work.items.update")
	}
	select {
	case <-pw.started:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not pause on first lane frame")
	}
	for range burst {
		select {
		case <-laneDone:
		case <-time.After(2 * time.Second):
			t.Fatal("lane burst did not complete into bounded queue")
		}
	}

	// While the writer is still paused, inline work.runs.managed.stop must run
	// and enqueue its response without waiting for the writer.
	start := time.Now()
	writeReq("stop", opManagedStop)
	select {
	case <-stopRan:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("inline work.runs.managed.stop blocked behind paused writer")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("inline stop took %v while writer was paused", elapsed)
	}

	// Resume the writer and close stdin cleanly; all frames must flush.
	pw.release()
	_ = inW.Close()

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not finish after writer resumed")
	}

	var responses []Response
	for _, line := range strings.Split(strings.TrimSpace(pw.output()), "\n") {
		if line == "" {
			continue
		}
		var r Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		responses = append(responses, r)
	}
	wantIDs := []string{"h0", "u0", "u1", "u2", "u3", "stop"}
	for _, r := range byID(t, responses, wantIDs...) {
		if !r.OK {
			t.Fatalf("%s failed: %+v", r.ID, r.Error)
		}
	}
}

// Saturating the bounded response queue (by count or by byte cap) must abort
// the session cleanly without deadlocking lane workers or leaking goroutines.
func TestResponseQueueBackpressureAbortsCleanly(t *testing.T) {
	cases := []struct {
		name     string
		maxCount int
		maxBytes int
		payload  string
	}{
		{name: "count_cap", maxCount: 2, maxBytes: 8 << 20, payload: "ok"},
		{name: "byte_cap", maxCount: 64, maxBytes: 256, payload: strings.Repeat("x", 200)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setForTest(t, &responseQueueCap, tc.maxCount)
			setForTest(t, &responseQueueBytes, tc.maxBytes)
			setForTest(t, &responseEnqueueTimeout, 50*time.Millisecond)

			pw := newPausableWriter()
			var abortCalled atomic.Bool
			mod := &funcModule{handlers: map[string]Handler{
				"work.items.update": func(_ context.Context, _ json.RawMessage) (any, *Error) {
					return map[string]string{"data": tc.payload}, nil
				},
			}}

			before := runtime.NumGoroutine()
			inR, inW := io.Pipe()
			srv := New(pw, Options{Modules: []Module{mod}})
			serveDone := make(chan error, 1)
			go func() {
				serveDone <- srv.attach(context.Background(), inR, pw, func() {
					abortCalled.Store(true)
					pw.abort()
					_ = inR.Close()
				})
			}()

			// Feed hello and enough requests to pause the writer and overflow the bounded queue.
			go func() {
				helloLine, _ := json.Marshal(Request{ID: "h0", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})
				if _, err := inW.Write(append(helloLine, '\n')); err != nil {
					return
				}
				for i := range 16 {
					line, _ := json.Marshal(Request{ID: "r" + strconv.Itoa(i), Op: "work.items.update"})
					if _, err := inW.Write(append(line, '\n')); err != nil {
						return
					}
				}
			}()

			select {
			case err := <-serveDone:
				if !errors.Is(err, errResponseBackpressure) {
					t.Fatalf("Serve returned %v, want %v", err, errResponseBackpressure)
				}
			case <-time.After(3 * time.Second):
				pw.abort()
				t.Fatal("Serve deadlocked on response queue saturation")
			}
			_ = inW.Close()

			if !abortCalled.Load() {
				t.Fatal("onAbort hook was not invoked on backpressure abort")
			}

			// Verify writer and lane goroutines exited cleanly without leaking.
			deadline := time.Now().Add(time.Second)
			for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
				runtime.Gosched()
				time.Sleep(10 * time.Millisecond)
			}
			if grown := runtime.NumGoroutine() - before; grown > 2 {
				t.Fatalf("goroutines grew by %d after backpressure abort (before=%d, now=%d)", grown, before, runtime.NumGoroutine())
			}
		})
	}
}

// On clean io.EOF with queued lane responses still pending flush, Serve must
// drain lanes and flush every response before returning nil.
func TestCleanEOFFlushesAllQueuedLaneResponses(t *testing.T) {
	sw := &slowWriter{delay: 2 * time.Millisecond}
	mod := &funcModule{handlers: map[string]Handler{
		"work.items.update": func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return map[string]bool{"updated": true}, nil
		},
		"test.block": func(_ context.Context, _ json.RawMessage) (any, *Error) {
			return map[string]bool{"done": true}, nil
		},
	}}

	var in strings.Builder
	var ids []string
	ids = append(ids, "h0")
	helloLine, _ := json.Marshal(Request{ID: "h0", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})
	in.Write(append(helloLine, '\n'))
	for i := range 20 {
		id := "w" + strconv.Itoa(i)
		ids = append(ids, id)
		line, _ := json.Marshal(Request{ID: id, Op: "work.items.update"})
		in.Write(append(line, '\n'))
	}
	for i := range 10 {
		id := "b" + strconv.Itoa(i)
		ids = append(ids, id)
		line, _ := json.Marshal(Request{ID: id, Op: "test.block"})
		in.Write(append(line, '\n'))
	}

	srv := New(sw, Options{Modules: []Module{mod}})
	if err := srv.Serve(context.Background(), strings.NewReader(in.String())); err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}

	var responses []Response
	for _, line := range strings.Split(strings.TrimSpace(sw.output()), "\n") {
		if line == "" {
			continue
		}
		var r Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		responses = append(responses, r)
	}
	for _, r := range byID(t, responses, ids...) {
		if !r.OK {
			t.Fatalf("%s failed: %+v", r.ID, r.Error)
		}
	}
}
