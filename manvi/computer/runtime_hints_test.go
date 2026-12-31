package computer

import (
	"context"
	"encoding/json"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"slices"
	"strings"
	"testing"
	"time"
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
		opts.autoTracker = &autoRecoveryTracker{}
		got, err := tryRuntimeAutoRecovery(t.Context(), opts, s, obs, workflow.Command{})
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

func hintRun(t *testing.T, target workflow.Selector, d Desktop, base Observation, change func(*RunOptions)) (workflow.State, []Record) {
	t.Helper()
	raw, err := json.Marshal(workflow.Capability{
		SchemaVersion: 1, ID: "hints.run", Revision: "1", Application: "bank",
		Targets: map[string]workflow.Selector{"status": target},
		Steps:   []workflow.Step{{ID: "check", Kind: "assert", Target: "status", Effect: "read", Predicate: workflow.Predicate{Op: "exists"}}},
		Limits:  workflow.DefaultLimits(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	var records []Record
	opts := RunOptions{
		Program: p, Desktop: d, Session: Session{ID: "s", RunID: "r", Epoch: 1, Surface: base.Surface},
		OnRecord: func(r Record) error { records = append(records, r); return nil },
	}
	change(&opts)
	ctx, cancel := context.WithCancel(safetyContext(t))
	defer cancel()
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	for s := run.Snapshot(); s.Phase != workflow.Paused && !s.Terminal(); s = run.Snapshot() {
		time.Sleep(time.Millisecond)
	}
	s := run.Snapshot()
	cancel()
	_, _ = run.Wait(context.Background())
	return s, records
}

// A learned rule is only as good as the host's allowlist: it cannot make a
// button safe to press, and it presses nothing in a rehearsal.
func TestRuntimeAutoRecoveryStaysInsideTheAllowlist(t *testing.T) {
	hints := &RuntimeHints{AutoRecoveries: []RuntimeRecoveryRule{{ID: "x", ActionKind: "press", Target: Selector{Role: "button", Name: "Dismiss"}}}}
	for name, change := range map[string]func(*RunOptions){
		"not on the allowlist": func(o *RunOptions) { o.ReadOnlyAllowlist = []Selector{{Role: "button", Name: "Continue"}} },
		"dry run":              func(o *RunOptions) { o.Mode, o.Session.Mode = ModeDryRun, ModeDryRun },
	} {
		t.Run(name, func(t *testing.T) {
			base := observationFixture(t)
			d := &autoRecoveryDesktop{baseObs: base}
			s, _ := hintRun(t, workflow.Selector{Role: "text_field", Name: "Status"}, d, base, func(o *RunOptions) {
				o.Hints = hints
				change(o)
			})
			if d.dismissed || s.Phase != workflow.Paused {
				t.Fatalf("pressed = %v, phase = %s", d.dismissed, s.Phase)
			}
		})
	}
}

func TestRuntimeHintFallbackIsRecordedAndReplays(t *testing.T) {
	base := observationFixture(t)
	value := "Ready"
	base.Nodes = []Node{{ID: "n", Role: "text_field", Name: "State", Value: &value, Enabled: true, Handle: OSPathHandle(0, 3)}}
	s, records := hintRun(t, workflow.Selector{Role: "text_field", Name: "Status"}, &testDesktop{observation: base}, base, func(o *RunOptions) {
		o.Hints = &RuntimeHints{FallbackSelectors: map[string][]workflow.Selector{"status": {
			{Role: "text_field", Name: "State"}, // neither a path nor a picture
			{NativePath: []uint32{0, 3}},
		}}}
	})
	if s.Phase != workflow.Completed {
		t.Fatalf("phase = %s (%s)", s.Phase, s.Reason)
	}
	for _, rec := range records {
		if rec.Kind == "event" && rec.Event.Kind == "observed" {
			o := rec.Event.Observation
			if o.StrategyIndex != 1 || o.LadderRung == nil || *o.LadderRung != 2 || o.Fallback == nil || !slices.Equal(o.Fallback.NativePath, []uint32{0, 3}) {
				t.Fatalf("event = %+v", o)
			}
			return
		}
	}
	t.Fatal("no observed event")
}

func TestRecoveryAllowlistReadsTheWholeSelector(t *testing.T) {
	notice, form := "notice", "form"
	o := Observation{Nodes: []Node{
		{ID: "notice", Role: "group", Name: "Notice"}, {ID: "form", Role: "group", Name: "Transfer"},
		{ID: "ok", Role: "button", Name: "OK", Enabled: true, Parent: &notice},
		{ID: "send", Role: "button", Name: "OK", Enabled: true, Parent: &form},
	}}
	allow := []Selector{{Role: "button", Name: "OK", AncestorName: "Notice"}}
	if _, err := recoverySelector(o, "ok", allow); err != nil {
		t.Error(err)
	}
	if _, err := recoverySelector(o, "send", allow); err == nil {
		t.Error("the button of another group was allowed")
	}
}

// The control that only a learned fallback finds is the one the secret is
// written into, so what the application shows in it is hidden like the reviewed
// one's.
func TestSensitiveInputThroughAFallbackIsMasked(t *testing.T) {
	o := observationFixture(t)
	value := "held by the application"
	o.Nodes = []Node{{ID: "card", Role: "edit", Name: "Renamed", Value: &value, Enabled: true, Editable: true, Handle: OSPathHandle(0, 3), Bounds: &Bounds{10, 10, 40, 20}}}
	var records []Record
	ctx := safetyContext(t)
	run, err := StartRun(ctx, RunOptions{
		Program: compileSensitiveEntry(t), Desktop: &testDesktop{observation: o},
		Inputs:   map[string]workflow.Value{"card": {Type: "string", Text: "4111111111111111"}},
		Session:  Session{ID: "session", RunID: "run", Epoch: 1, Surface: o.Surface},
		OnRecord: func(r Record) error { records = append(records, r); return nil },
		Hints:    &RuntimeHints{FallbackSelectors: map[string][]workflow.Selector{"card": {{NativePath: []uint32{0, 3}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed {
		t.Fatalf("%+v %v", result, err)
	}
	frames := 0
	for _, r := range records {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), value) {
			t.Fatalf("record %s/%s shows what the control holds", r.Kind, r.Stage)
		}
		if r.Observation != nil && r.Observation.Screenshot != nil {
			frames++
			if px := maskedPixelRed(t, *r.Observation, 20, 20); px > 10000 {
				t.Fatalf("record %s/%s left the control's pixels unmasked", r.Kind, r.Stage)
			}
		}
	}
	if frames == 0 {
		t.Fatal("no recorded frame to check")
	}
}

// Only a rung the run would try names a sensitive control: a picture has no
// node, and a selector that is no fallback is never used.
func TestSensitiveFallbackTargetsAreTheAcceptedRungs(t *testing.T) {
	hints := &RuntimeHints{FallbackSelectors: map[string][]workflow.Selector{
		"card":  {{Role: "text_field", Name: "Not a fallback"}, {Visual: &workflow.VisualAnchor{}}, {NativePath: []uint32{0, 3}}},
		"other": {{NativePath: []uint32{0, 4}}},
	}}
	compiled := len(sensitiveInputTargets(compileSensitiveEntry(t).Capability()))
	got := EffectivePolicy(compileSensitiveEntry(t), PrivacyPolicy{}, nil, hints).SensitiveTargets
	if len(got) != compiled+1 || !slices.Equal(got[compiled].NativePath, []uint32{0, 3}) {
		t.Fatalf("targets = %+v", got)
	}
}
