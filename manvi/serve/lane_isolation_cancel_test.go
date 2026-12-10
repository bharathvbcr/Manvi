package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestServeCancelAbortsInFlightCapabilityProbe(t *testing.T) {
	started := make(chan struct{}, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer ts.Close()

	s := startSession(t, t.Context(), Options{})
	defer func() { _ = s.in.Close() }()

	params, _ := json.Marshal(ProbeParams{BaseURL: ts.URL, Model: "llama3"})
	s.send("probe-1", OpCapabilityProbe, string(params))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("capability.probe did not reach the mock server")
	}

	s.send("cancel-1", OpServeCancel, `{"request_id":"probe-1"}`)
	cancelResp := s.await("cancel-1", 2*time.Second)
	if !cancelResp.OK {
		t.Fatalf("serve.cancel failed: %+v", cancelResp.Error)
	}
	var cancelRes ServeCancelResult
	if err := json.Unmarshal(cancelResp.Result, &cancelRes); err != nil {
		t.Fatal(err)
	}
	if cancelRes.RequestID != "probe-1" || !cancelRes.Cancelled {
		t.Fatalf("serve.cancel result = %+v, want request_id=probe-1 cancelled=true", cancelRes)
	}

	probeResp := s.await("probe-1", 5*time.Second)
	if probeResp.OK || probeResp.Error == nil || probeResp.Error.Code != ErrCancelled {
		t.Fatalf("cancelled capability.probe = %+v, want %s", probeResp, ErrCancelled)
	}

	// The session stays open and continues serving requests.
	s.send("after", OpHello, `{"protocol":1}`)
	if r := s.await("after", 2*time.Second); !r.OK {
		t.Fatalf("hello after cancel failed: %+v", r.Error)
	}
}

type blockingDevmap struct {
	fakeDevmap
	started chan struct{}
}

func (b *blockingDevmap) Advanced(ctx context.Context, _ mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return mapclient.AdvancedResult{}, ctx.Err()
}

func TestServeCancelAbortsInFlightDevmapQuery(t *testing.T) {
	dm := &blockingDevmap{started: make(chan struct{}, 1)}
	repo := scanRepo(t, map[string]string{"main.go": "package main\n"})
	s := startSession(t, t.Context(), Options{
		Modules: []Module{DevmapModule{ForRoot: func(string) DevmapClient { return dm }}},
	})
	defer func() { _ = s.in.Close() }()

	params, _ := json.Marshal(devmapQueryParams{Root: repo, Kind: mapclient.QueryImpact, Query: "foo", Depth: 1})
	s.send("q-1", OpDevmapQuery, string(params))
	select {
	case <-dm.started:
	case <-time.After(5 * time.Second):
		t.Fatal("devmap.query did not start")
	}

	s.send("c-1", OpServeCancel, `{"request_id":"q-1"}`)
	cancelResp := s.await("c-1", 2*time.Second)
	if !cancelResp.OK {
		t.Fatalf("serve.cancel failed: %+v", cancelResp.Error)
	}
	qResp := s.await("q-1", 5*time.Second)
	if qResp.OK || qResp.Error == nil || qResp.Error.Code != ErrCancelled {
		t.Fatalf("cancelled devmap.query = %+v, want %s", qResp, ErrCancelled)
	}

	s.send("after", OpHello, `{"protocol":1}`)
	if r := s.await("after", 2*time.Second); !r.OK {
		t.Fatalf("hello after cancel failed: %+v", r.Error)
	}
}

func TestServeCancelSkipsQueuedRequestAndIsIdempotent(t *testing.T) {
	m := newBlockingModule()
	s := startSession(t, t.Context(), Options{Modules: []Module{m}})
	defer func() { _ = s.in.Close() }()

	s.send("r1", "test.block", `{"tag":"r1"}`)
	<-m.started
	s.send("r2", "test.block", `{"tag":"r2"}`)

	// Cancel queued r2 before r1 finishes.
	s.send("c-r2", OpServeCancel, `{"request_id":"r2"}`)
	cResp := s.await("c-r2", 2*time.Second)
	if !cResp.OK {
		t.Fatalf("serve.cancel r2 failed: %+v", cResp.Error)
	}
	var cRes ServeCancelResult
	if err := json.Unmarshal(cResp.Result, &cRes); err != nil {
		t.Fatal(err)
	}
	if !cRes.Cancelled {
		t.Fatalf("first serve.cancel r2 = %+v, want cancelled=true", cRes)
	}

	// Repeat cancel and unknown id are both clean, idempotent, non-fatal answers.
	for _, target := range []string{"r2", "does-not-exist"} {
		s.send("idem-"+target, OpServeCancel, `{"request_id":"`+target+`"}`)
		r := s.await("idem-"+target, 2*time.Second)
		if !r.OK {
			t.Fatalf("idempotent cancel %q failed: %+v", target, r.Error)
		}
		var res ServeCancelResult
		if err := json.Unmarshal(r.Result, &res); err != nil {
			t.Fatal(err)
		}
		if res.Cancelled {
			t.Fatalf("idempotent cancel %q returned cancelled=true, want false", target)
		}
	}

	close(m.release)
	r1 := s.await("r1", 2*time.Second)
	if !r1.OK {
		t.Fatalf("r1 failed: %+v", r1.Error)
	}
	r2 := s.await("r2", 2*time.Second)
	if r2.OK || r2.Error == nil || r2.Error.Code != ErrCancelled {
		t.Fatalf("queued cancelled r2 = %+v, want %s", r2, ErrCancelled)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.order) != 1 || m.order[0] != "r1" {
		t.Fatalf("executed order = %v, want only [r1] (r2 should have been skipped)", m.order)
	}
}

func TestWorkVerifyCancelSettlesDegradedAndReleasesLease(t *testing.T) {
	t.Run("responsive critic", func(t *testing.T) {
		m := runnerWith()
		started, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		h := newVerifyHarness(t, []string{"adds A"}, leasedVerify(m))
		h.critic.answer = blockingCritic(started, release)
		h.change()

		s := startSession(t, t.Context(), Options{
			Modules: []Module{WorkbenchModule{Client: h.client, Verify: h.runner}},
		})
		defer func() { _ = s.in.Close() }()

		s.send("start", OpVerifyTask, string(h.params("t", "req-cancel")))
		if r := s.await("start", 10*time.Second); !r.OK {
			t.Fatalf("work.verify.task failed: %+v", r.Error)
		}
		awaitSignal(t, started, "critic to start")

		if err := harnessCanTake(m, h.repo); busyCode(err) != ErrHarnessBusy {
			t.Fatalf("expected worktree lease to be held during verification, got %v", err)
		}

		begin := time.Now()
		s.send("cancel", OpVerifyCancel, `{"request_id":"req-cancel"}`)
		cResp := s.await("cancel", 2*time.Second)
		if !cResp.OK {
			t.Fatalf("work.verify.cancel failed: %+v", cResp.Error)
		}
		if elapsed := time.Since(begin); elapsed > 250*time.Millisecond {
			t.Fatalf("inline work.verify.cancel took %v", elapsed)
		}
		var cRes VerifyCancelResult
		if err := json.Unmarshal(cResp.Result, &cRes); err != nil {
			t.Fatal(err)
		}
		if cRes.RequestID != "req-cancel" || !cRes.Cancelled {
			t.Fatalf("cancel result = %+v, want request_id=req-cancel cancelled=true", cRes)
		}

		record := h.wait("t", "req-cancel")
		if record.State != verifySettled || record.Outcome != VerifyDegraded {
			t.Fatalf("cancelled verification settled as state=%q outcome=%q, want settled/degraded", record.State, record.Outcome)
		}
		if err := harnessCanTake(m, h.repo); err != nil {
			t.Fatalf("worktree lease was not released after work.verify.cancel: %v", err)
		}

		// Idempotent cancel after settlement returns cancelled=false.
		s.send("cancel-again", OpVerifyCancel, `{"request_id":"req-cancel"}`)
		again := s.await("cancel-again", 2*time.Second)
		if !again.OK {
			t.Fatalf("repeat work.verify.cancel failed: %+v", again.Error)
		}
		var againRes VerifyCancelResult
		if err := json.Unmarshal(again.Result, &againRes); err != nil {
			t.Fatal(err)
		}
		if againRes.Cancelled {
			t.Fatalf("repeat cancel returned cancelled=true, want false")
		}
	})

	t.Run("stuck critic abandoned within verifyStopGrace", func(t *testing.T) {
		oldGrace := verifyStopGrace
		verifyStopGrace = 150 * time.Millisecond
		defer func() { verifyStopGrace = oldGrace }()

		m := runnerWith()
		started := make(chan struct{})
		unblock := make(chan struct{})
		defer close(unblock)

		h := newVerifyHarness(t, []string{"adds A"}, leasedVerify(m))
		var once sync.Once
		h.critic.answer = func(context.Context, string, int) (string, error) {
			once.Do(func() { close(started) })
			<-unblock
			return "", errors.New("abandoned")
		}
		h.change()

		s := startSession(t, t.Context(), Options{
			Modules: []Module{WorkbenchModule{Client: h.client, Verify: h.runner}},
		})
		defer func() { _ = s.in.Close() }()

		s.send("start", OpVerifyTask, string(h.params("t", "req-stuck")))
		if r := s.await("start", 10*time.Second); !r.OK {
			t.Fatalf("work.verify.task failed: %+v", r.Error)
		}
		awaitSignal(t, started, "stuck critic to start")

		cancelAt := time.Now()
		s.send("cancel", OpVerifyCancel, `{"request_id":"req-stuck"}`)
		if r := s.await("cancel", 2*time.Second); !r.OK {
			t.Fatalf("work.verify.cancel failed: %+v", r.Error)
		}

		record := h.wait("t", "req-stuck")
		if elapsed := time.Since(cancelAt); elapsed > verifyStopGrace+5*time.Second {
			t.Fatalf("stuck verification took %v to settle past grace %v", elapsed, verifyStopGrace)
		}
		if record.State != verifySettled || record.Outcome != VerifyDegraded {
			t.Fatalf("stuck verification settled as state=%q outcome=%q, want settled/degraded", record.State, record.Outcome)
		}
		if err := harnessCanTake(m, h.repo); err != nil {
			t.Fatalf("worktree lease was not released after grace timeout: %v", err)
		}
	})
}

type blockingScanDevmap struct {
	scanFakeDevmap
	started chan struct{}
	release chan struct{}
}

func (b *blockingScanDevmap) Status(ctx context.Context) (*mapclient.Status, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return b.scanFakeDevmap.Status(ctx)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestWorkScanGetAndCancelBypassBlockedScanLane(t *testing.T) {
	dm := &blockingScanDevmap{started: make(chan struct{}, 1), release: make(chan struct{})}
	defer close(dm.release)
	repo := scanRepo(t, map[string]string{"main.go": "package main\n"})
	runner, err := NewScanRunner(ScanDeps{
		Devmap: func(string) ScanDevmap { return dm },
		Text:   func(string) ScanText { return &scanFakeText{} },
		Board:  &scanFakeBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Close() }()

	mod := scanOnlyModule{runner: runner}
	s := startSession(t, t.Context(), Options{Modules: []Module{mod}})
	defer func() { _ = s.in.Close() }()

	params, _ := json.Marshal(GapScanParams{RepoRoot: repo})
	s.send("gaps", OpScanGaps, string(params))
	select {
	case <-dm.started:
	case <-time.After(5 * time.Second):
		t.Fatal("work.scan.gaps did not reach dm.Status")
	}

	start := time.Now()
	s.send("get", OpScanGet, `{"scan_id":"missing"}`)
	s.send("cancel", OpScanCancel, `{"scan_id":"missing"}`)
	gResp := s.await("get", time.Second)
	cResp := s.await("cancel", time.Second)
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("inline scan get/cancel waited %v behind blocked scan lane", elapsed)
	}
	if gResp.OK || gResp.Error == nil || gResp.Error.Code != ErrBadRequest {
		t.Fatalf("work.scan.get = %+v, want E_BAD_REQUEST for unknown scan_id", gResp)
	}
	if cResp.OK || cResp.Error == nil || cResp.Error.Code != ErrBadRequest {
		t.Fatalf("work.scan.cancel = %+v, want E_BAD_REQUEST for unknown scan_id", cResp)
	}
}

type scanOnlyModule struct {
	runner *ScanRunner
}

func (m scanOnlyModule) Configure(r *Router) error {
	if err := r.Register(OpScanGaps, m.runner.Start); err != nil {
		return err
	}
	if err := r.Register(OpScanGet, func(_ context.Context, raw json.RawMessage) (any, *Error) { return m.runner.Get(raw) }); err != nil {
		return err
	}
	return r.Register(OpScanCancel, func(_ context.Context, raw json.RawMessage) (any, *Error) { return m.runner.Cancel(raw) })
}

type workAnalysisIsolationModule struct {
	started chan struct{}
	release chan struct{}
}

func (m *workAnalysisIsolationModule) Configure(r *Router) error {
	if err := r.Register(OpTasksOrganize, func(ctx context.Context, _ json.RawMessage) (any, *Error) {
		select {
		case m.started <- struct{}{}:
		default:
		}
		select {
		case <-m.release:
			return map[string]bool{"ok": true}, nil
		case <-ctx.Done():
			return nil, &Error{Code: ErrDependency, Message: ctx.Err().Error()}
		}
	}); err != nil {
		return err
	}
	return r.Register("work.items.put", func(context.Context, json.RawMessage) (any, *Error) {
		return map[string]bool{"saved": true}, nil
	})
}

func TestWorkItemsPutDoesNotWaitForWorkTasksOrganize(t *testing.T) {
	m := &workAnalysisIsolationModule{started: make(chan struct{}, 1), release: make(chan struct{})}
	defer close(m.release)
	s := startSession(t, t.Context(), Options{Modules: []Module{m}})
	defer func() { _ = s.in.Close() }()

	s.send("org", OpTasksOrganize, `{}`)
	select {
	case <-m.started:
	case <-time.After(5 * time.Second):
		t.Fatal("work.tasks.organize did not start")
	}

	start := time.Now()
	s.send("put", "work.items.put", `{}`)
	putResp := s.await("put", time.Second)
	if !putResp.OK {
		t.Fatalf("work.items.put failed: %+v", putResp.Error)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("work.items.put waited %v behind work.tasks.organize", elapsed)
	}
}

func TestSlowPolicyCheckFileDoesNotBlockReadLoop(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)

	opts := Options{
		Subsystems: func(string) policy.SubsystemMap {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return nil
		},
		Modules: []Module{ControlModule{Control: noServerControl{}}},
	}
	s := startSession(t, t.Context(), opts)
	defer func() { _ = s.in.Close() }()

	params, _ := json.Marshal(FileCheckParams{Root: "/tmp", Path: "a.go", Op: "modify"})
	s.send("pf-1", OpPolicyCheckFile, string(params))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("policy.check.file did not enter Subsystems")
	}

	start := time.Now()
	s.send("h", OpHello, `{"protocol":1}`)
	s.send("st", OpServeStatus, `{}`)
	s.send("c", OpServeCancel, `{"request_id":"unknown"}`)
	hResp := s.await("h", time.Second)
	stResp := s.await("st", time.Second)
	cResp := s.await("c", time.Second)
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("inline ops waited %v behind slow policy.check.file", elapsed)
	}
	if !hResp.OK || !stResp.OK || !cResp.OK {
		t.Fatalf("inline ops failed: hello=%+v status=%+v cancel=%+v", hResp.Error, stResp.Error, cResp.Error)
	}

	var hello HelloResult
	if err := json.Unmarshal(hResp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	gotLimit := hello.OpLimits[OpPolicyCheckFile]
	if gotLimit.Lane != "policy" || gotLimit.DeadlineMS != policyFileDeadline.Milliseconds() {
		t.Fatalf("hello op_limits[%s] = %+v, want lane=policy deadline_ms=%d", OpPolicyCheckFile, gotLimit, policyFileDeadline.Milliseconds())
	}
}

func TestStdioWriteStallCancelsServerInsteadOfDeadlocking(t *testing.T) {
	m := newBlockingModule()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer func() {
		_ = outR.Close()
		_ = outW.Close()
		_ = inW.Close()
	}()

	srv := New(outW, Options{
		WriteStallTimeout: 120 * time.Millisecond,
		Modules:           []Module{m},
	})
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(t.Context(), inR)
	}()

	writeReq := func(id, op, params string) {
		req := Request{ID: id, Op: op}
		if params != "" {
			req.Params = json.RawMessage(params)
		}
		line, _ := json.Marshal(req)
		_, _ = inW.Write(append(line, '\n'))
	}

	// Start a blocking lane request and fill the bounded response queue while
	// nobody reads from outR.
	writeReq("hold", "test.block", `{"tag":"hold"}`)
	<-m.started
	go func() {
		for i := range responseQueueSize + 16 {
			req := Request{ID: "h" + string(rune('a'+(i%26))), Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)}
			line, _ := json.Marshal(req)
			if _, err := inW.Write(append(line, '\n')); err != nil {
				return
			}
		}
	}()

	select {
	case err := <-done:
		if !errors.Is(err, errWriteStall) {
			t.Fatalf("Serve error = %v, want %v", err, errWriteStall)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve deadlocked on stalled stdout instead of exiting after WriteStallTimeout")
	}
}
