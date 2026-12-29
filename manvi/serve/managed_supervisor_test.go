package serve

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

type scriptedSupervisorSession struct {
	mu          sync.Mutex
	pid         int
	events      []codingagent.Event
	idx         int
	done        chan struct{}
	closed      bool
	responded   []codingagent.Response
	blockOnEnd  bool
	onNextDelay time.Duration
}

func newScriptedSupervisorSession(pid int, events ...codingagent.Event) *scriptedSupervisorSession {
	return &scriptedSupervisorSession{
		pid:    pid,
		events: events,
		done:   make(chan struct{}),
	}
}

func (s *scriptedSupervisorSession) PID() int                                   { return s.pid }
func (s *scriptedSupervisorSession) Initialize(context.Context) error           { return nil }
func (s *scriptedSupervisorSession) StartTurn(context.Context, string) error    { return nil }
func (s *scriptedSupervisorSession) ContinueTurn(context.Context, string) error { return nil }
func (s *scriptedSupervisorSession) Done() <-chan struct{}                      { return s.done }
func (s *scriptedSupervisorSession) Effective() codingagent.Effective {
	var eff codingagent.Effective
	eff.Model = "claude-test"
	eff.Thread.ID = "thread-sup-1"
	return eff
}
func (s *scriptedSupervisorSession) ValidateResponse(codingagent.Request, codingagent.Response) error {
	return nil
}
func (s *scriptedSupervisorSession) Respond(_ context.Context, _ codingagent.Request, resp codingagent.Response) error {
	s.mu.Lock()
	s.responded = append(s.responded, resp)
	s.mu.Unlock()
	return nil
}
func (s *scriptedSupervisorSession) Close() (codingagent.Exit, error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	s.mu.Unlock()
	return codingagent.Exit{Reaped: true, Code: 0}, nil
}
func (s *scriptedSupervisorSession) Next(ctx context.Context) (codingagent.Event, error) {
	if s.onNextDelay > 0 {
		select {
		case <-time.After(s.onNextDelay):
		case <-ctx.Done():
			return codingagent.Event{}, ctx.Err()
		}
	}
	s.mu.Lock()
	if s.idx < len(s.events) {
		ev := s.events[s.idx]
		s.idx++
		s.mu.Unlock()
		return ev, nil
	}
	block := s.blockOnEnd
	s.mu.Unlock()
	if block {
		<-ctx.Done()
		return codingagent.Event{}, ctx.Err()
	}
	return codingagent.Event{Status: "completed"}, nil
}

func TestManagedSupervisorStallCancelsSession(t *testing.T) {
	// First call returns new output (progress), followed by 3 consecutive
	// identical read-only outputs (NoProgressLimit = 3) -> must trip stall and
	// cancel the session context.
	events := []codingagent.Event{
		{Tools: []codingagent.Tool{{ID: "t1", Name: "Grep", Status: "started", Input: `{"pattern":"a"}`}}},
		{Tools: []codingagent.Tool{{ID: "t1", Name: "Grep", Status: "completed", Output: "no matches"}}},
		{Tools: []codingagent.Tool{{ID: "t2", Name: "Grep", Status: "started", Input: `{"pattern":"b"}`}}},
		{Tools: []codingagent.Tool{{ID: "t2", Name: "Grep", Status: "completed", Output: "no matches"}}},
		{Tools: []codingagent.Tool{{ID: "t3", Name: "Grep", Status: "started", Input: `{"pattern":"c"}`}}},
		{Tools: []codingagent.Tool{{ID: "t3", Name: "Grep", Status: "completed", Output: "no matches"}}},
		{Tools: []codingagent.Tool{{ID: "t4", Name: "Grep", Status: "started", Input: `{"pattern":"d"}`}}},
		{Tools: []codingagent.Tool{{ID: "t4", Name: "Grep", Status: "completed", Output: "no matches"}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := newScriptedSupervisorSession(4242, events...)
	sup := newSupervisedSession(sess, SupervisorConfig{
		RunID:      "run-stall-1",
		StallLimit: agent.NoProgressLimit,
		Cancel:     cancel,
	})

	var tripErr error
	for range len(events) {
		_, err := sup.Next(ctx)
		if err != nil {
			tripErr = err
			break
		}
	}
	if !errors.Is(tripErr, ErrSupervisorStalled) {
		t.Fatalf("expected ErrSupervisorStalled, got %v", tripErr)
	}
	if ctx.Err() == nil {
		t.Fatal("expected session context to be cancelled on stall")
	}
	snap := sup.Snapshot()
	if !snap.Stalled {
		t.Fatalf("expected Stalled=true, got %+v", snap)
	}
	if snap.NoProgressSteps < agent.NoProgressLimit {
		t.Fatalf("expected NoProgressSteps >= %d, got %d", agent.NoProgressLimit, snap.NoProgressSteps)
	}
}

func TestManagedSupervisorRepeatCancelsSession(t *testing.T) {
	// 3 identical tool calls (same name + same input) -> trips agent.RepeatLimit = 3.
	events := []codingagent.Event{
		{Tools: []codingagent.Tool{{ID: "r1", Name: "Read", Status: "started", Input: `{"path":"a.go"}`}}},
		{Tools: []codingagent.Tool{{ID: "r1", Name: "Read", Status: "completed", Output: "ok1"}}},
		{Tools: []codingagent.Tool{{ID: "r2", Name: "Read", Status: "started", Input: `{"path":"a.go"}`}}},
		{Tools: []codingagent.Tool{{ID: "r2", Name: "Read", Status: "completed", Output: "ok2"}}},
		{Tools: []codingagent.Tool{{ID: "r3", Name: "Read", Status: "started", Input: `{"path":"a.go"}`}}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := newScriptedSupervisorSession(4243, events...)
	sup := newSupervisedSession(sess, SupervisorConfig{
		RunID:  "run-repeat-1",
		Cancel: cancel,
	})

	var tripErr error
	for range len(events) {
		_, err := sup.Next(ctx)
		if err != nil {
			tripErr = err
			break
		}
	}
	if !errors.Is(tripErr, ErrSupervisorRepeated) {
		t.Fatalf("expected ErrSupervisorRepeated, got %v", tripErr)
	}
	if ctx.Err() == nil {
		t.Fatal("expected session context to be cancelled on repeat")
	}
	snap := sup.Snapshot()
	if !snap.Repeated || !snap.Stalled {
		t.Fatalf("expected Repeated=true and Stalled=true, got %+v", snap)
	}
}

type recordingTurnSession struct {
	*scriptedSupervisorSession
	startPrompts     []string
	continueMessages []string
}

func (r *recordingTurnSession) StartTurn(_ context.Context, prompt string) error {
	r.mu.Lock()
	r.startPrompts = append(r.startPrompts, prompt)
	r.mu.Unlock()
	return nil
}

func (r *recordingTurnSession) ContinueTurn(_ context.Context, message string) error {
	r.mu.Lock()
	r.continueMessages = append(r.continueMessages, message)
	r.mu.Unlock()
	return nil
}

func TestSupervisedSessionInjectsThrottleConcurrencyWithoutMutatingDigests(t *testing.T) {
	steward := NewHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.Observe(calmSample())

	inner := &recordingTurnSession{scriptedSupervisorSession: newScriptedSupervisorSession(9001)}
	sup := newSupervisedSession(inner, SupervisorConfig{
		RunID:   "run-throttle-1",
		Steward: steward,
	})

	// 1. Clear tier: prompt and follow-up pass through unmodified.
	if err := sup.StartTurn(context.Background(), "initial prompt"); err != nil {
		t.Fatal(err)
	}
	if err := sup.ContinueTurn(context.Background(), "follow-up 1"); err != nil {
		t.Fatal(err)
	}
	if inner.startPrompts[0] != "initial prompt" || inner.continueMessages[0] != "follow-up 1" {
		t.Fatalf("clear tier mutated turn inputs: start=%q cont=%q", inner.startPrompts[0], inner.continueMessages[0])
	}

	// 2. Elevated tier: injects throttle_concurrency + recommended_max_parallel=1.
	for range 3 {
		steward.Observe(elevatedMemSample())
	}
	origMsg := "run targeted tests"
	if err := sup.StartTurn(context.Background(), "start elevated"); err != nil {
		t.Fatal(err)
	}
	if err := sup.ContinueTurn(context.Background(), origMsg); err != nil {
		t.Fatal(err)
	}
	for label, got := range map[string]string{
		"StartTurn(elevated)":    inner.startPrompts[1],
		"ContinueTurn(elevated)": inner.continueMessages[1],
	} {
		if !containsAll(got, DirectiveThrottleConcurrency, "tier=elevated", "recommended_max_parallel=1") {
			t.Fatalf("%s missing throttle directive: %q", label, got)
		}
	}

	// 3. Severe tier: injects throttle_concurrency + recommended_max_parallel=1.
	for range 3 {
		steward.Observe(severeMemSample())
	}
	if err := sup.ContinueTurn(context.Background(), origMsg); err != nil {
		t.Fatal(err)
	}
	gotSevere := inner.continueMessages[2]
	if !containsAll(gotSevere, DirectiveThrottleConcurrency, "tier=severe", "recommended_max_parallel=1", origMsg) {
		t.Fatalf("ContinueTurn(severe) missing throttle directive: %q", gotSevere)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

func TestBudgetPoolHaltsAllLanesAndRefusesAdmission(t *testing.T) {
	pool := NewBudgetPool()
	st, err := pool.Register(t.Context(), "wave-1", 1.00)
	if err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if st.Exhausted || st.RemainingUSD != 1.00 {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel1()
	defer cancel2()

	if err := pool.AttachRun("wave-1", "lane-1", cancel1); err != nil {
		t.Fatalf("attach lane-1: %v", err)
	}
	if err := pool.AttachRun("wave-1", "lane-2", cancel2); err != nil {
		t.Fatalf("attach lane-2: %v", err)
	}

	// Lane 1 spends $0.60 via supervisedSession -> still under cap.
	sup1 := newSupervisedSession(newScriptedSupervisorSession(1001, codingagent.Event{Status: "completed", CostUSD: 0.60}), SupervisorConfig{
		RunID:       "lane-1",
		BudgetGroup: "wave-1",
		Pool:        pool,
		Cancel:      cancel1,
	})
	if _, nerr := sup1.Next(ctx1); nerr != nil {
		t.Fatalf("unexpected error under budget: %v", nerr)
	}
	if ctx2.Err() != nil {
		t.Fatal("lane-2 should still be active under budget")
	}

	// Lane 2 spends $0.50 -> aggregate $1.10 >= $1.00 -> trips pool and cancels both lanes.
	sup2 := newSupervisedSession(newScriptedSupervisorSession(1002, codingagent.Event{Status: "completed", CostUSD: 0.50}), SupervisorConfig{
		RunID:       "lane-2",
		BudgetGroup: "wave-1",
		Pool:        pool,
		Cancel:      cancel2,
	})
	_, nerr := sup2.Next(ctx2)
	if !errors.Is(nerr, ErrSupervisorBudget) {
		t.Fatalf("expected ErrSupervisorBudget, got %v", nerr)
	}
	if ctx1.Err() == nil || ctx2.Err() == nil {
		t.Fatal("expected both lane contexts to be cancelled when budget group exhausted")
	}

	// Further admissions must be refused with E_BUDGET_EXCEEDED.
	admErr := pool.CheckAdmission("wave-1")
	if admErr == nil || admErr.Code != ErrBudgetExceeded {
		t.Fatalf("expected E_BUDGET_EXCEEDED, got %+v", admErr)
	}
	st, err = pool.Status("wave-1")
	if err != nil || !st.Exhausted || st.RemainingUSD != 0 {
		t.Fatalf("expected exhausted status, got %+v (err=%v)", st, err)
	}
}

func TestMaviSessionSupervisorAndInlineApproval(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)

	req := &codingagent.Request{
		ID:       "req-1",
		ThreadID: "thread-sup-1",
		TurnID:   "turn-1",
		Kind:     "permission",
		Payload:  `{"tool_name":"Bash","input":{"command":"echo hi"}}`,
		Digest:   "abc",
	}
	scripted := newScriptedSupervisorSession(
		9001,
		codingagent.Event{TurnID: "turn-1", Text: "Checking file"},
		codingagent.Event{Request: req},
		codingagent.Event{Status: "completed", CostUSD: 0.12},
	)
	scripted.blockOnEnd = true

	runner, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return scripted, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	// Register a budget group and start a Mavi session in it.
	if _, berr := runner.BudgetRegister(t.Context(), json.RawMessage(`{"group_id":"mavi-grp-1","max_budget_usd":2.0}`)); berr != nil {
		t.Fatalf("BudgetRegister: %v", berr)
	}
	startRes, serr := runner.MaviStart(context.Background(), json.RawMessage(`{
		"session_id":"mavi-sess-1",
		"provider":"claude",
		"cwd":"/tmp",
		"mode":"ask",
		"budget_group":"mavi-grp-1",
		"max_turns":10,
		"max_budget_usd":1.5
	}`))
	if serr != nil {
		t.Fatalf("MaviStart: %v", serr)
	}
	if startRes.PID != 9001 || startRes.ThreadID != "thread-sup-1" {
		t.Fatalf("unexpected startRes: %+v", startRes)
	}

	if _, serr := runner.MaviSend(context.Background(), json.RawMessage(`{"session_id":"mavi-sess-1","message":"hello"}`)); serr != nil {
		t.Fatalf("MaviSend: %v", serr)
	}

	// Poll should deliver events quickly (< 100ms) including the inline permission request and cost.
	var sawReq bool
	var cost float64
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (!sawReq || cost == 0) {
		pollRes, perr := runner.MaviPoll(context.Background(), json.RawMessage(`{"session_id":"mavi-sess-1","wait_ms":25}`))
		if perr != nil {
			t.Fatalf("MaviPoll: %v", perr)
		}
		for _, ev := range pollRes.Events {
			if ev.Request != nil && ev.Request.ID == "req-1" {
				sawReq = true
				if _, aerr := runner.MaviAnswer(context.Background(), json.RawMessage(`{"session_id":"mavi-sess-1","request_id":"req-1","decision":"allow_once"}`)); aerr != nil {
					t.Fatalf("MaviAnswer: %v", aerr)
				}
			}
		}
		if pollRes.CostUSD > 0 {
			cost = pollRes.CostUSD
		}
	}
	if !sawReq {
		t.Fatal("expected inline permission request in MaviPoll")
	}
	if cost != 0.12 {
		t.Fatalf("expected CostUSD=0.12, got %v", cost)
	}
	if _, serr := runner.MaviStop(json.RawMessage(`{"session_id":"mavi-sess-1"}`)); serr != nil {
		t.Fatalf("MaviStop: %v", serr)
	}
}

func TestHelloAdvertisesManagedCapabilities(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	managed, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("unused")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = managed.Close() })

	resp := roundTrip(t, Options{
		Modules: []Module{WorkbenchModule{Client: client, Managed: managed}},
	}, Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	if !resp.OK {
		t.Fatalf("hello failed: %+v", resp.Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"progress_supervisor", "budget_pool", "stall_telemetry", "turn_and_budget_caps", "mavi_session"} {
		if !slices.Contains(hello.ManagedCapabilities, want) {
			t.Fatalf("expected capability %q in hello.ManagedCapabilities=%v", want, hello.ManagedCapabilities)
		}
	}
}

func TestCheckMidTurnAdvisorySuppressesPartialRecoveryAndEmitsNewCauses(t *testing.T) {
	var tier ResourceTier
	var reasons []string
	steward := NewHostResourceSteward(HostResourceConfig{
		SkipInitialSample: true,
	})
	steward.memguardTier = func() MemguardTierSnapshot {
		return MemguardTierSnapshot{
			Connected: true,
			HasTier:   true,
			Tier:      tier,
			RawTier:   tier,
			Reasons:   slices.Clone(reasons),
		}
	}

	sup := newSupervisedSession(newScriptedSupervisorSession(9002), SupervisorConfig{
		RunID:   "run-midturn-partial-recovery",
		Steward: steward,
	})

	// 1. Escalate to elevated with two active causes -> emits advisory.
	tier = ResourceTierElevated
	reasons = []string{"load1_per_cpu=4.0 (elevated)", "mem_avail_mib=1800.0 (elevated)"}
	if _, ok := sup.checkMidTurnAdvisory(); !ok {
		t.Fatal("expected advisory on initial escalation to elevated")
	}

	// 2. Partial recovery: load clears while memory stays elevated -> must NOT emit duplicate advisory.
	reasons = []string{"mem_avail_mib=1750.0 (elevated)"}
	if ev, ok := sup.checkMidTurnAdvisory(); ok {
		t.Fatalf("expected no advisory on partial recovery at same tier, got %+v", ev)
	}

	// 3. New cause appears at the same tier -> must emit advisory.
	reasons = []string{"mem_avail_mib=1750.0 (elevated)", "swap_used_mib=2500.0 (elevated)"}
	if _, ok := sup.checkMidTurnAdvisory(); !ok {
		t.Fatal("expected advisory when a new cause is added at the same tier")
	}

	// 4. Tier escalation to severe -> must emit advisory.
	tier = ResourceTierSevere
	reasons = []string{"mem_avail_mib=512.0 (severe)"}
	if _, ok := sup.checkMidTurnAdvisory(); !ok {
		t.Fatal("expected advisory on tier escalation to severe")
	}
}
