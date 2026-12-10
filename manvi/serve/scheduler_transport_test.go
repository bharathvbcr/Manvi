package serve

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

func TestOpMetadataExplicitClassification(t *testing.T) {
	for _, op := range []string{OpScanGet, OpScanCancel, OpServeCancel, OpVerifyCancel} {
		meta, ok := opMetadata[op]
		if !ok {
			t.Fatalf("%s missing from opMetadata", op)
		}
		if meta.class != execInline || laneFor(op) != "" {
			t.Fatalf("%s classified as %+v, want execInline", op, meta)
		}
	}
	for _, op := range []string{OpPolicyCheckFile, OpTasksOrganize, OpTasksSuggest} {
		meta, ok := opMetadata[op]
		if !ok {
			t.Fatalf("%s missing from opMetadata", op)
		}
		if meta.class != execConcurrentRead || meta.lane != "read" {
			t.Fatalf("%s classified as %+v, want execConcurrentRead on read", op, meta)
		}
	}
	for _, method := range store.WorkbenchMethods() {
		op := "work." + method
		meta, ok := opMetadata[op]
		if !ok {
			t.Fatalf("store workbench method %s missing from opMetadata", op)
		}
		if meta.class != execKeyedSerial || meta.lane != "work" {
			t.Fatalf("%s classified as %+v, want execKeyedSerial on work", op, meta)
		}
	}
}

type workTestModule struct {
	mu          sync.Mutex
	order       []string
	putStarted  chan string
	putRelease  chan struct{}
	readStarted chan string
	readRelease chan struct{}
	readRunning atomic.Int32
	readMax     atomic.Int32
}

func newWorkTestModule() *workTestModule {
	return &workTestModule{
		putStarted:  make(chan string, 64),
		putRelease:  make(chan struct{}),
		readStarted: make(chan string, 64),
		readRelease: make(chan struct{}),
	}
}

func (m *workTestModule) Configure(r *Router) error {
	putHandler := func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		var p struct {
			Tag string `json:"tag"`
		}
		_ = json.Unmarshal(raw, &p)
		m.mu.Lock()
		m.order = append(m.order, p.Tag)
		m.mu.Unlock()
		m.putStarted <- p.Tag
		select {
		case <-m.putRelease:
			return map[string]string{"tag": p.Tag}, nil
		case <-ctx.Done():
			return nil, &Error{Code: ErrDependency, Message: ctx.Err().Error(), Retryable: true}
		}
	}
	readHandler := func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		var p struct {
			Tag string `json:"tag"`
		}
		_ = json.Unmarshal(raw, &p)
		cur := m.readRunning.Add(1)
		for {
			prev := m.readMax.Load()
			if cur <= prev || m.readMax.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer m.readRunning.Add(-1)
		m.readStarted <- p.Tag
		select {
		case <-m.readRelease:
			return map[string]string{"tag": p.Tag}, nil
		case <-ctx.Done():
			return nil, &Error{Code: ErrDependency, Message: ctx.Err().Error(), Retryable: true}
		}
	}
	if err := r.Register("work.items.put", putHandler); err != nil {
		return err
	}
	if err := r.Register(OpTasksOrganize, readHandler); err != nil {
		return err
	}
	return r.Register(OpTasksSuggest, readHandler)
}

func TestServeCancelAbortsRunningAndQueuedRequests(t *testing.T) {
	m := newWorkTestModule()
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	defer func() {
		_ = s.in.Close()
		<-s.done
	}()

	// Start a blocking request on the "work" key and queue a second one behind it.
	s.send("req-run", "work.items.put", `{"tag":"run"}`)
	if got := <-m.putStarted; got != "run" {
		t.Fatalf("started = %q, want run", got)
	}
	s.send("req-queued", "work.items.put", `{"tag":"queued"}`)
	// Give the read loop a moment to enqueue req-queued onto the "work" lane.
	s.send("sync", OpHello, "")
	if r := s.await("sync", time.Second); !r.OK {
		t.Fatalf("sync hello failed: %+v", r.Error)
	}

	// Cancel the queued request while req-run is still holding the "work" key.
	s.send("c-queued", OpServeCancel, `{"id":"req-queued"}`)
	cResp := s.await("c-queued", time.Second)
	if !cResp.OK {
		t.Fatalf("serve.cancel(req-queued) failed: %+v", cResp.Error)
	}
	var cRes ServeCancelResult
	if err := json.Unmarshal(cResp.Result, &cRes); err != nil {
		t.Fatal(err)
	}
	if !cRes.Cancelled || cRes.ID != "req-queued" {
		t.Fatalf("cancel queued result = %+v, want cancelled=true", cRes)
	}

	// The queued request must receive E_CANCELLED immediately without waiting for req-run.
	qResp := s.await("req-queued", time.Second)
	if qResp.OK || qResp.Error == nil || qResp.Error.Code != ErrCancelled {
		t.Fatalf("queued request response = %+v, want E_CANCELLED", qResp)
	}

	// Now cancel the running request.
	s.send("c-run", OpServeCancel, `{"id":"req-run"}`)
	cRunResp := s.await("c-run", time.Second)
	if !cRunResp.OK {
		t.Fatalf("serve.cancel(req-run) failed: %+v", cRunResp.Error)
	}
	var cRunRes ServeCancelResult
	if err := json.Unmarshal(cRunResp.Result, &cRunRes); err != nil {
		t.Fatal(err)
	}
	if !cRunRes.Cancelled {
		t.Fatalf("cancel running result = %+v, want cancelled=true", cRunRes)
	}
	rResp := s.await("req-run", time.Second)
	if rResp.OK || rResp.Error == nil || rResp.Error.Code != ErrCancelled {
		t.Fatalf("running request response = %+v, want E_CANCELLED", rResp)
	}

	// Unknown ID returns cancelled=false; empty ID returns E_BAD_REQUEST.
	s.send("c-miss", OpServeCancel, `{"id":"does-not-exist"}`)
	missResp := s.await("c-miss", time.Second)
	if !missResp.OK {
		t.Fatalf("cancel unknown failed: %+v", missResp.Error)
	}
	var missRes ServeCancelResult
	if err := json.Unmarshal(missResp.Result, &missRes); err != nil {
		t.Fatal(err)
	}
	if missRes.Cancelled {
		t.Fatalf("unknown id reported cancelled=true")
	}
	s.send("c-bad", OpServeCancel, `{}`)
	badResp := s.await("c-bad", time.Second)
	if badResp.OK || badResp.Error == nil || badResp.Error.Code != ErrBadRequest {
		t.Fatalf("empty id = %+v, want E_BAD_REQUEST", badResp)
	}

	// Confirm the queued handler never executed.
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.order) != 1 || m.order[0] != "run" {
		t.Fatalf("executed order = %v, want [run] only", m.order)
	}
}

func TestConcurrentReadsAndWritesDoNotHeadOfLineBlock(t *testing.T) {
	m := newWorkTestModule()
	policyStarted := make(chan struct{}, 1)
	policyRelease := make(chan struct{})
	opts := Options{
		HardRules: true,
		Posture:   PostureHost,
		Modules:   []Module{m},
		Subsystems: func(string) policy.SubsystemMap {
			select {
			case policyStarted <- struct{}{}:
			default:
			}
			<-policyRelease
			return nil
		},
	}
	s := startSession(t, context.Background(), opts)
	defer func() {
		_ = s.in.Close()
		<-s.done
	}()

	// Hold the serial "work" key with work.items.put.
	s.send("put-1", "work.items.put", `{"tag":"put-1"}`)
	<-m.putStarted

	// Dispatch policy.check.file, work.tasks.organize, and work.tasks.suggest concurrently.
	root := t.TempDir()
	s.send("pol-1", OpPolicyCheckFile, `{"root":`+strconv.Quote(root)+`,"path":"src/main.go"}`)
	s.send("org-1", OpTasksOrganize, `{"tag":"org-1"}`)
	s.send("sug-1", OpTasksSuggest, `{"tag":"sug-1"}`)

	// All three read-only operations must start while work.items.put is still blocked.
	select {
	case <-policyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("policy.check.file did not start while work.items.put held the work key")
	}
	seenReads := map[string]bool{}
	for range 2 {
		select {
		case tag := <-m.readStarted:
			seenReads[tag] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("concurrent read ops blocked behind work.items.put; started=%v", seenReads)
		}
	}
	if !seenReads["org-1"] || !seenReads["sug-1"] {
		t.Fatalf("unexpected read starts: %v", seenReads)
	}

	// Verify inline hello is still answered immediately while all four ops are running.
	s.send("hi", OpHello, "")
	if r := s.await("hi", time.Second); !r.OK {
		t.Fatalf("inline hello blocked: %+v", r.Error)
	}

	// Release the reads while work.items.put is STILL blocked; all three reads must finish.
	close(policyRelease)
	close(m.readRelease)
	gotReads := s.awaitAll(2*time.Second, "pol-1", "org-1", "sug-1")
	for id, r := range gotReads {
		if !r.OK {
			t.Fatalf("%s failed: %+v", id, r.Error)
		}
	}

	// Finally release work.items.put.
	close(m.putRelease)
	if r := s.await("put-1", 2*time.Second); !r.OK {
		t.Fatalf("put-1 failed: %+v", r.Error)
	}
}

func TestPipelinedWorkItemsPutExecuteInStrictArrivalOrderStress(t *testing.T) {
	m := newWorkTestModule()
	close(m.putRelease)
	s := startSession(t, context.Background(), Options{Modules: []Module{m}})
	defer func() {
		_ = s.in.Close()
		<-s.done
	}()

	const batches = 6
	const perBatch = laneQueue
	total := 0
	for b := range batches {
		ids := make([]string, 0, perBatch)
		for i := range perBatch {
			tag := strconv.Itoa(b*perBatch + i)
			id := "put-" + tag
			ids = append(ids, id)
			s.send(id, "work.items.put", `{"tag":"`+tag+`"}`)
			total++
		}
		// Drain started channel concurrently with awaiting responses so putStarted never fills.
		for range perBatch {
			<-m.putStarted
		}
		for _, id := range ids {
			if r := s.await(id, 5*time.Second); !r.OK {
				t.Fatalf("%s failed: %+v", id, r.Error)
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.order) != total {
		t.Fatalf("executed %d writes, want %d", len(m.order), total)
	}
	for i, got := range m.order {
		want := strconv.Itoa(i)
		if got != want {
			t.Fatalf("write position %d executed %q, want %q (reordered!)", i, got, want)
		}
	}
}

func TestVerifyCancelTerminatesJobAndReleasesLeaseWithinGrace(t *testing.T) {
	setForTest(t, &verifyStopGrace, 100*time.Millisecond)

	var leaseHeld atomic.Bool
	leaseReleased := make(chan struct{}, 1)
	lease := func(string) (func(), *Error) {
		if !leaseHeld.CompareAndSwap(false, true) {
			return nil, &Error{Code: ErrBusy, Message: "worktree already leased", Retryable: true}
		}
		return func() {
			if leaseHeld.CompareAndSwap(true, false) {
				select {
				case leaseReleased <- struct{}{}:
				default:
				}
			}
		}, nil
	}

	h := newVerifyHarness(t, []string{"adds A"}, nil)
	// Replace runner with one carrying our tracked CheckoutLease and a stuck critic
	// that ignores ctx.Done() to prove verifyStopGrace bounds lease release.
	criticStarted := make(chan struct{}, 1)
	criticUnblock := make(chan struct{})
	defer close(criticUnblock)
	h.critic.answer = func(context.Context, string, int) (string, error) {
		select {
		case criticStarted <- struct{}{}:
		default:
		}
		<-criticUnblock
		return "", context.Canceled
	}
	runner, err := NewVerifyRunner(VerifyDeps{
		Client: h.client,
		Critic: h.critic,
		Devmap: func(string) DevmapClient { return h.devmap },
		Lease:  lease,
		NewVerifier: func(string, string, string) (devcouncil.PathChecker, error) {
			return &fakeChecker{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed, Examined: []string{"a.go"}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	h.runner = runner
	h.change()

	s := startSession(t, context.Background(), Options{
		Modules: []Module{WorkbenchModule{Client: h.client, Verify: runner}},
	})
	defer func() {
		_ = s.in.Close()
		<-s.done
	}()

	s.send("start", OpVerifyTask, string(h.params("t", "req-cancel-1")))
	startResp := s.await("start", 5*time.Second)
	if !startResp.OK {
		t.Fatalf("work.verify.task failed: %+v", startResp.Error)
	}
	select {
	case <-criticStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("critic never started")
	}
	if !leaseHeld.Load() {
		t.Fatal("expected CheckoutLease to be held while verification is running")
	}

	cancelAt := time.Now()
	s.send("cancel", OpVerifyCancel, `{"request_id":"req-cancel-1","item_id":"t"}`)
	cancelResp := s.await("cancel", time.Second)
	if !cancelResp.OK {
		t.Fatalf("work.verify.cancel failed: %+v", cancelResp.Error)
	}
	var cancelRes VerifyCancelResult
	if err := json.Unmarshal(cancelResp.Result, &cancelRes); err != nil {
		t.Fatal(err)
	}
	if !cancelRes.Cancelled {
		t.Fatalf("verify cancel result = %+v, want cancelled=true", cancelRes)
	}

	select {
	case <-leaseReleased:
	case <-time.After(verifyStopGrace + time.Second):
		t.Fatalf("CheckoutLease was not released within verifyStopGrace (%s)", verifyStopGrace)
	}
	if elapsed := time.Since(cancelAt); elapsed > verifyStopGrace+500*time.Millisecond {
		t.Fatalf("CheckoutLease release took %s, expected near verifyStopGrace (%s)", elapsed, verifyStopGrace)
	}
	if leaseHeld.Load() {
		t.Fatal("CheckoutLease still marked held after release")
	}
}

func TestStdioStalledReaderExitsWithinWriteStallTimeout(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outR.Close()
		_ = outW.Close()
	}()

	const stall = 120 * time.Millisecond
	beforeGoroutines := runtime.NumGoroutine()
	srv := New(nil, Options{
		Transport: NewTransport(outW, stall),
	})
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background(), inR)
	}()

	// Write enough oversized/hello responses to fill the OS pipe buffer while
	// outR is never read, triggering the write-stall timeout.
	reqLine, _ := json.Marshal(Request{ID: "h", Op: OpHello})
	reqLine = append(reqLine, '\n')
	go func() {
		for range 4000 {
			if _, err := inW.Write(reqLine); err != nil {
				return
			}
		}
	}()

	select {
	case serveErr := <-done:
		if serveErr == nil {
			t.Fatal("expected Serve to return a write-stall error on stalled stdio pipe")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stdio Serve hung on stalled reader instead of exiting within write-stall timeout")
	}
	_ = inW.Close()
	_ = outR.Close()

	// Verify goroutines unwind without leaking.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= beforeGoroutines+4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if leaked := runtime.NumGoroutine() - beforeGoroutines; leaked > 4 {
		t.Fatalf("goroutine count grew by %d after stdio write-stall exit", leaked)
	}
}

func TestSocketStalledReaderExitsWithinWriteStallTimeout(t *testing.T) {
	setForTest(t, &socketWriteStall, 150*time.Millisecond)
	setForTest(t, &disconnectGrace, 50*time.Millisecond)
	h := startSocketServer(t, SocketConfig{Options: hostOpts()})

	// Connect a controlling client that floods hello requests without reading
	// any responses so the unix socket buffer fills and writes stall.
	stalledConn, err := net.DialTimeout("unix", h.srv.Path(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stalledConn.Close() }()

	reqLine, _ := json.Marshal(Request{ID: "flood", Op: OpHello})
	reqLine = append(reqLine, '\n')
	payload := strings.Repeat(string(reqLine), 500)
	go func() {
		for range 200 {
			if _, werr := stalledConn.Write([]byte(payload)); werr != nil {
				return
			}
		}
	}()

	// Once the stalled controller hits socketWriteStall, Serve exits and frees
	// the controller slot so a fresh client can become controller cleanly.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c := h.dial()
		status := socketResult[ServeStatusResult](t, c.call(OpServeStatus, nil))
		_ = c.conn.Close()
		if status.Controller {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("stalled socket controller did not exit within write-stall timeout to free the controller slot")
}
