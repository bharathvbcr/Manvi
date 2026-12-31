package computer

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestRuntimeHintsReorderLadderAndResolveFirstTriedRung(t *testing.T) {
	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            "hints.ladder",
		Revision:      "1",
		Application:   "bank",
		Description:   "ladder reorder test",
		Targets: map[string]workflow.Selector{
			"search_btn": {
				Strategies: []workflow.Selector{
					{Role: "button", Name: "Search"},
					{Role: "button", Name: "Find member"},
				},
				Rationale: "tenant label shift",
				Stability: "semantic",
			},
			"status": {Role: "text_field", Name: "Status"},
		},
		Steps: []workflow.Step{
			{ID: "click_search", Kind: "press", Target: "search_btn", Effect: "read"},
			{ID: "check_status", Kind: "assert", Target: "status", Effect: "read", Predicate: workflow.Predicate{Op: "exists"}},
		},
		Limits: workflow.DefaultLimits(),
	}
	raw, err := json.Marshal(capDoc)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	statusVal := "Found"
	obs := observationFixture(t)
	obs.Nodes = []Node{
		{ID: "n-find", Role: "button", Name: "Find member", Enabled: true, Actions: []string{"press"}, Handle: OSPathHandle(0, 2, 1)},
		{ID: "n-status", Role: "text_field", Name: "Status", Value: &statusVal, Enabled: true, Handle: OSPathHandle(0, 3)},
	}
	desktop := &testDesktop{observation: obs}
	var records []Record
	opts := RunOptions{
		Program: p,
		Desktop: desktop,
		Session: Session{ID: "s1", RunID: "r1", Epoch: 1, Surface: obs.Surface},
		OnRecord: func(r Record) error {
			records = append(records, r)
			return nil
		},
		Hints: &RuntimeHints{
			MemoryDigest: "deadbeef",
			TargetOrder:  map[string][]int{"search_btn": {1, 0}},
		},
	}
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("expected Completed, got %s (%s)", res.State.Phase, res.State.Reason)
	}
	foundHit := false
	for _, rec := range records {
		if rec.Kind == "observation" && rec.Target == "search_btn" {
			foundHit = true
			if rec.StrategyIndex != 0 {
				t.Fatalf("expected reordered rung to resolve at tried index 0, got %d", rec.StrategyIndex)
			}
			if !slices.Equal(rec.LadderOrder, []int{1, 0}) {
				t.Fatalf("expected ladder order [1 0], got %v", rec.LadderOrder)
			}
			if !slices.Equal(rec.NativePath, []uint32{0, 2, 1}) {
				t.Fatalf("expected native_path [0 2 1], got %v", rec.NativePath)
			}
		}
	}
	if !foundHit {
		t.Fatal("expected observation record for search_btn")
	}
}

func TestBoundedStartupSettleRespectsLimits(t *testing.T) {
	limits := workflow.Limits{ActiveSeconds: 4}
	// 4s / 4 = 1000ms max; requesting 9000ms must be clamped to 1000ms.
	got := boundedStartupSettle(&RuntimeHints{StartupSettleMillis: 9000}, limits)
	if got != time.Second {
		t.Fatalf("expected 1s clamp, got %s", got)
	}
	// Large ActiveSeconds still clamped to 5s cap.
	got = boundedStartupSettle(&RuntimeHints{StartupSettleMillis: 12000}, workflow.Limits{ActiveSeconds: 300})
	if got != 5*time.Second {
		t.Fatalf("expected 5s cap, got %s", got)
	}
}

func TestValidateRecoveryUsesPolicyReadOnlyAllowlist(t *testing.T) {
	o := Observation{
		ID:    "o1",
		Epoch: 2,
		Nodes: []Node{
			{ID: "btn-cont", Role: "button", Name: "Continue", Enabled: true},
			{ID: "btn-mut", Role: "button", Name: "Confirm creation", Enabled: true},
		},
	}
	allowlist := []Selector{{Role: "button", Name: "Continue"}, {Role: "button", Name: "Dismiss"}}

	// Policy-allowed read-only target succeeds even though it is not Back/Dismiss.
	okCtrl := Control{
		Kind: "assisted_action", ActionID: "a1", ObservationID: "o1", Epoch: 2,
		Action: Action{ActionID: "a1", ObservationID: "o1", TargetID: "btn-cont", Kind: "press", Effect: "read"},
	}
	sel, err := validateRecovery(okCtrl, &o, true, false, allowlist...)
	if err != nil {
		t.Fatalf("expected Continue to pass policy allowlist, got %v", err)
	}
	if sel.Name != "Continue" {
		t.Fatalf("unexpected selector %+v", sel)
	}

	// Target outside PolicyDocument.ReadOnlyTargets is rejected.
	badCtrl := Control{
		Kind: "assisted_action", ActionID: "a2", ObservationID: "o1", Epoch: 2,
		Action: Action{ActionID: "a2", ObservationID: "o1", TargetID: "btn-mut", Kind: "press", Effect: "read"},
	}
	if _, err := validateRecovery(badCtrl, &o, true, false, allowlist...); err == nil {
		t.Fatal("expected non-allowlisted target to be rejected")
	}

	// Mutating effect is rejected even on an allowlisted target.
	changeCtrl := okCtrl
	changeCtrl.Action.Effect = "change"
	if _, err := validateRecovery(changeCtrl, &o, true, false, allowlist...); err == nil {
		t.Fatal("expected effect=change to be rejected")
	}
}

type autoRecoveryDesktop struct {
	testDesktop
	baseObs   Observation
	dismissed bool
}

func (d *autoRecoveryDesktop) Observe(ctx context.Context, s Session) (Observation, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	status := "Ready"
	obs := ownedObservation(d.baseObs)
	obs.Epoch = s.Epoch
	obs.Surface = s.Surface
	if !d.dismissed {
		obs.ID = "obs-blocked"
		obs.Nodes = []Node{
			{ID: "notice", Role: "static_text", Name: "Session notice", Enabled: true},
			{ID: "dismiss", Role: "button", Name: "Dismiss", Enabled: true, Actions: []string{"press"}},
		}
		return obs, nil
	}
	obs.ID = "obs-clear"
	obs.Nodes = []Node{
		{ID: "status", Role: "text_field", Name: "Status", Value: &status, Enabled: true},
	}
	return obs, nil
}

func (d *autoRecoveryDesktop) Resolve(_ context.Context, _ Session, obsID string, sel Selector) (Node, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.dismissed && obsID == "obs-blocked" {
		if sel.Name == "Dismiss" {
			return Node{ID: "dismiss", Role: "button", Name: "Dismiss", Enabled: true}, nil
		}
		return Node{}, &BrokerError{Code: "target_missing", Delivery: "not_sent", Message: "missing"}
	}
	if d.dismissed && obsID == "obs-clear" && sel.Name == "Status" {
		status := "Ready"
		return Node{ID: "status", Role: "text_field", Name: "Status", Value: &status, Enabled: true}, nil
	}
	return Node{}, &BrokerError{Code: "target_missing", Delivery: "not_sent", Message: "missing"}
}

func (d *autoRecoveryDesktop) Act(_ context.Context, _ Session, a Action) (Receipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if a.TargetID == "dismiss" && a.Effect == "read" {
		d.dismissed = true
		return Receipt{ActionID: a.ActionID, Delivery: "sent", Verified: true}, nil
	}
	return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &BrokerError{Code: "target_missing", Delivery: "not_sent"}
}

func TestRuntimeAutoRecoveryExecutesWithoutPausing(t *testing.T) {
	capDoc := workflow.Capability{
		SchemaVersion: 1,
		ID:            "hints.autorecover",
		Revision:      "1",
		Application:   "bank",
		Description:   "auto recovery test",
		Targets: map[string]workflow.Selector{
			"status": {Role: "text_field", Name: "Status"},
		},
		Steps: []workflow.Step{
			{ID: "check_status", Kind: "assert", Target: "status", Effect: "read", Predicate: workflow.Predicate{Op: "exists"}},
		},
		Limits: workflow.DefaultLimits(),
	}
	raw, err := json.Marshal(capDoc)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	baseObs := observationFixture(t)
	d := &autoRecoveryDesktop{baseObs: baseObs}
	var recoveryRecorded bool
	opts := RunOptions{
		Program: p,
		Desktop: d,
		Session: Session{ID: "s1", RunID: "r-auto", Epoch: 1, Surface: baseObs.Surface},
		OnRecord: func(r Record) error {
			if r.Kind == "action_started" && r.RecoveryID == "mem-dismiss" && r.Actor == "recovery" {
				recoveryRecorded = true
			}
			return nil
		},
		Hints: &RuntimeHints{
			AutoRecoveries: []RuntimeRecoveryRule{
				{
					ID:           "mem-dismiss",
					BlockingName: "Session notice",
					ActionKind:   "press",
					Target:       Selector{Role: "button", Name: "Dismiss"},
					Max:          2,
				},
			},
		},
	}
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	res, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.State.Phase != workflow.Completed {
		t.Fatalf("expected Completed without pause, got %s (%s)", res.State.Phase, res.State.Reason)
	}
	if !recoveryRecorded {
		t.Fatal("expected runtime auto-recovery action_started record")
	}
}

func TestRuntimeAutoRecoveryNeverRunsWhereTheModePostsNoInput(t *testing.T) {
	obs := observationFixture(t)
	obs.Nodes = []Node{{ID: "dismiss", Role: "button", Name: "Dismiss", Enabled: true}}
	obs.ID = "obs-blocked"
	for _, tc := range []struct {
		mode SessionMode
		kind string
		want bool
	}{
		{ModeDryRun, "press", false}, {ModeGuide, "press", false},
		{ModeBackground, "click", false}, {ModeBackground, "press", true}, {ModeDrive, "click", true},
	} {
		d := &autoRecoveryDesktop{baseObs: obs}
		var stages []string
		opts := RunOptions{Desktop: d, Mode: tc.mode, OnRecord: func(r Record) error { stages = append(stages, r.Kind); return nil },
			Hints: &RuntimeHints{AutoRecoveries: []RuntimeRecoveryRule{{ID: "r", ActionKind: tc.kind, Target: Selector{Name: "Dismiss"}, Max: 1}}}}
		s := Session{ID: "s", RunID: "run", Epoch: 1, Surface: obs.Surface, Mode: tc.mode}
		tracker := &autoRecoveryTracker{}
		got, err := tryRuntimeAutoRecovery(t.Context(), opts, s, obs, workflow.Command{}, tracker)
		if err != nil || got != tc.want || d.dismissed != tc.want {
			t.Errorf("%s %s: recovered=%v dispatched=%v err=%v, want %v", tc.mode, tc.kind, got, d.dismissed, err, tc.want)
		}
		if tc.want && !slices.Equal(stages, []string{"action_started", "receipt"}) {
			t.Errorf("%s %s: records %v", tc.mode, tc.kind, stages)
		}
	}
}

func TestLadderHintsSkipFallbacksTheDesktopCannotJudge(t *testing.T) {
	hints := &RuntimeHints{FallbackSelectors: map[string][]workflow.Selector{"go": {
		{Backend: &workflow.BackendSelector{Kind: "dom", Locator: "#go"}, Name: "Go"},
		{Strategies: []workflow.Selector{{Name: "Go"}}},
	}}}
	target := workflow.Selector{Name: "Go"}
	ladder, _ := orderedLadder("go", target, workflow.Step{Kind: "press", Effect: "read"}, hints)
	if len(ladder) != 1 {
		t.Fatalf("ladder = %+v", ladder)
	}
}
