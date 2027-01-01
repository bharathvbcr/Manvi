package computer

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// recoveringDesktop is an autoRecoveryDesktop whose answer to the recovery's
// input the test decides.
type recoveringDesktop struct {
	autoRecoveryDesktop
	act func(ctx context.Context, a Action) (Receipt, error)
}

func (d *recoveringDesktop) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	if d.act != nil {
		return d.act(ctx, a)
	}
	return d.autoRecoveryDesktop.Act(ctx, s, a)
}

func recoveringRun(t *testing.T, d *recoveringDesktop) *Run {
	t.Helper()
	d.baseObs = observationFixture(t)
	c := oneStep(workflow.Step{ID: "check", Kind: "assert", Target: "status", Effect: "read", Predicate: workflow.Predicate{Op: "exists"}})
	c.Targets = map[string]workflow.Selector{"status": {Role: "text_field", Name: "Status"}}
	rule := func(id string) RuntimeRecoveryRule {
		return RuntimeRecoveryRule{ID: id, BlockingName: "Session notice", ActionKind: "press", Target: Selector{Role: "button", Name: "Dismiss"}, Max: 1}
	}
	run, err := StartRun(safetyContext(t), RunOptions{
		Program: compileV2Program(t, c), Desktop: d,
		Session: Session{ID: "s", RunID: "r", Epoch: 1, Surface: d.baseObs.Surface},
		Hints:   &RuntimeHints{AutoRecoveries: []RuntimeRecoveryRule{rule("first"), rule("second")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// A learned recovery is the run's own input. While it is in flight, or once its
// outcome is lost, stopping is not a clean stop.
func TestALearnedRecoveryInFlightIsUnresolvedInput(t *testing.T) {
	for _, kind := range []string{"cancel", "pause"} {
		entered := make(chan struct{})
		run := recoveringRun(t, &recoveringDesktop{act: func(ctx context.Context, _ Action) (Receipt, error) {
			close(entered)
			<-ctx.Done()
			return Receipt{}, ctx.Err()
		}})
		<-entered
		if err := run.Send(context.Background(), Control{Kind: kind, Epoch: run.Snapshot().Epoch}); err != nil {
			t.Fatal(err)
		}
		if res := finish(t, run); res.State.Phase != workflow.Unknown {
			t.Fatalf("%s: %+v", kind, res.State)
		}
	}
	run := recoveringRun(t, &recoveringDesktop{act: func(_ context.Context, a Action) (Receipt, error) {
		return Receipt{ActionID: a.ActionID, Delivery: "unknown"}, &BrokerError{Code: "helper_exited", Delivery: "unknown"}
	}})
	if res := finish(t, run); res.State.Phase != workflow.Unknown {
		t.Fatalf("lost outcome: %+v", res.State)
	}
}

func TestARefusedRecoveryLeavesTheStepToTheNextOne(t *testing.T) {
	d := &recoveringDesktop{}
	var once sync.Once
	d.act = func(ctx context.Context, a Action) (r Receipt, err error) {
		refused := false
		once.Do(func() { refused = true })
		if refused {
			return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &BrokerError{Code: "policy_denied", Delivery: "not_sent"}
		}
		return d.autoRecoveryDesktop.Act(ctx, Session{}, a)
	}
	if res := finish(t, recoveringRun(t, d)); res.State.Phase != workflow.Completed {
		t.Fatalf("%+v", res.State)
	}
}

// pathDesktop knows its one button by tree position only.
type pathDesktop struct{ *testDesktop }

func (d pathDesktop) Resolve(ctx context.Context, s Session, id string, sel Selector) (Node, error) {
	if slices.Equal(sel.NativePath, []uint32{0, 1}) {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.observation.Nodes[0], nil
	}
	if sel.Name == "Search" {
		return Node{}, &BrokerError{Code: "target_missing", Delivery: "not_sent"}
	}
	return d.testDesktop.Resolve(ctx, s, id, sel)
}

func TestALearnedPathFallbackResolvesInARun(t *testing.T) {
	opts, d := runFixture(t, false)
	d.observation.Nodes[0].Handle = OSPathHandle(0, 1)
	opts.Desktop = pathDesktop{d}
	opts.Hints = &RuntimeHints{FallbackSelectors: map[string][]workflow.Selector{"search": {{NativePath: []uint32{0, 1}}}}}
	run, err := StartRun(safetyContext(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	res := finish(t, run)
	if res.State.Phase != workflow.Completed || d.acts != 1 {
		t.Fatalf("acts=%d %+v", d.acts, res.State)
	}
	if s, err := workflow.Replay(opts.Program, res.Initial, res.Events, nil); err != nil || s.Phase != workflow.Completed {
		t.Fatalf("replay: %s %v", s.Phase, err)
	}
}

func TestStopControlsWorkWhileTheRunSettles(t *testing.T) {
	start := func() *Run {
		opts, _ := runFixture(t, false)
		opts.Hints = &RuntimeHints{StartupSettleMillis: 4_000}
		run, err := StartRun(safetyContext(t), opts)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	began := time.Now()
	run := start()
	if err := run.Send(context.Background(), Control{Kind: "cancel", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	if res := finish(t, run); res.State.Phase != workflow.Cancelled || time.Since(began) > 3*time.Second {
		t.Fatalf("after %s: %+v", time.Since(began), res.State)
	}
	run = start()
	if err := run.Send(context.Background(), Control{Kind: "pause", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	s := awaitPhase(t, run, workflow.Paused)
	if err := run.Send(context.Background(), Control{Kind: "resume", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	if res := finish(t, run); res.State.Phase != workflow.Completed {
		t.Fatalf("resumed: %+v", res.State)
	}
}

// Nothing is uncertain about input that a mode never sends.
func TestStoppingAPreviewIsNotAnUnknownOutcome(t *testing.T) {
	for kind, want := range map[string]workflow.Phase{"pause": workflow.Paused, "cancel": workflow.Cancelled} {
		opts, d := runFixture(t, false)
		d.block, d.entered = true, make(chan struct{}, 1)
		opts.Mode, opts.Session.Mode = ModeDryRun, ModeDryRun
		run, err := StartRun(safetyContext(t), opts)
		if err != nil {
			t.Fatal(err)
		}
		<-d.entered
		if err := run.Send(context.Background(), Control{Kind: kind, Epoch: run.Snapshot().Epoch}); err != nil {
			t.Fatal(err)
		}
		s := awaitPhase(t, run, want)
		if kind == "pause" {
			if err := run.Send(context.Background(), Control{Kind: "cancel", Epoch: s.Epoch}); err != nil {
				t.Fatal(err)
			}
		}
		finish(t, run)
	}
}

func TestABackgroundHumanActionTakesNoFocus(t *testing.T) {
	opts, base := runFixture(t, true)
	base.observation.Nodes[0].Bounds = &Bounds{X: 5, Y: 5, Width: 20, Height: 10}
	d := &humanAdmissionDesktop{testDesktop: base}
	opts.Desktop, opts.Mode, opts.Session.Mode = d, ModeBackground, ModeBackground
	records := make(chan Record, 64)
	opts.OnRecord = func(r Record) error { records <- r; return nil }
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	await := func(want func(Record) bool) Record {
		t.Helper()
		for {
			select {
			case r := <-records:
				if want(r) {
					return r
				}
			case <-ctx.Done():
				t.Fatal(errors.New("record missing"))
			}
		}
	}
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	s = waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	await(func(r Record) bool { return r.Kind == "observation" && r.Stage == "refresh" })
	if err := run.Send(ctx, Control{Kind: "human_act", Epoch: s.Epoch, Action: Action{ActionID: "manual", ObservationID: run.Observation().ID, TargetID: "search", Kind: "press", Effect: "change"}}); err != nil {
		t.Fatal(err)
	}
	r := await(func(r Record) bool { return r.Kind == "human_action" || r.Kind == "control_refused" })
	_ = run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch})
	_, _ = run.Wait(ctx)
	d.mu.Lock()
	defer d.mu.Unlock()
	if r.Kind != "human_action" || d.humanSent != 1 || d.focuses != 0 {
		t.Fatalf("%s %s: sent=%d focuses=%d", r.Kind, r.Reason, d.humanSent, d.focuses)
	}
}

// actionLog records what the broker is told about each action.
type actionLog struct {
	*testDesktop
	sensitive []bool
}

func (d *actionLog) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	d.sensitive = append(d.sensitive, a.Sensitive)
	return d.testDesktop.Act(ctx, s, a)
}

// The step finds its target by name, the policy names it by identifier. Only the
// node it resolved to has both.
func TestAnActOnANodeThePolicyNamesIsSensitive(t *testing.T) {
	opts, base := runFixture(t, false)
	id := "secret-search"
	base.observation.Nodes[0].Identifier = &id
	base.observation.Nodes[0].Bounds = &Bounds{X: 5, Y: 5, Width: 20, Height: 10}
	opts.Privacy.SensitiveTargets = []Selector{{Identifier: id}}
	d := &actionLog{testDesktop: base}
	opts.Desktop = d
	run, err := StartRun(safetyContext(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res := finish(t, run); res.State.Phase != workflow.Completed || !slices.Equal(d.sensitive, []bool{true}) {
		t.Fatalf("sensitive=%v %+v", d.sensitive, res.State)
	}
}

func TestATargetNamedOnlyByItsPathIsProtected(t *testing.T) {
	c := workflow.Capability{
		Targets: map[string]workflow.Selector{"pin": {NativePath: []uint32{0, 3}}},
		Steps: []workflow.Step{{ID: "type", Kind: "type_text", Target: "pin", Effect: "change",
			Input: workflow.Ref{Source: "input", Key: "pin"}}},
		Parameters: []workflow.Parameter{{Name: "pin", Type: "string", Sensitive: true}},
	}
	targets := sensitiveInputTargets(c)
	p := PrivacyPolicy{SensitiveTargets: targets}
	if len(targets) != 1 || !p.sensitive(Node{Role: "text_field", Handle: OSPathHandle(0, 3)}) {
		t.Fatalf("targets %+v", targets)
	}
	for _, handle := range []NodeHandle{OSPathHandle(0, 2), OSPathHandle(0), {}} {
		if p.sensitive(Node{Role: "text_field", Handle: handle}) {
			t.Errorf("%+v is not that control", handle)
		}
	}
}
