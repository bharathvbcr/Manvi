package computer

import (
	"context"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
	"testing"
	"time"
)

func waitPhase(t *testing.T, ctx context.Context, r *Run, phase workflow.Phase) workflow.State {
	t.Helper()
	for {
		s := r.Snapshot()
		if s.Phase == phase {
			return s
		}
		if s.Terminal() {
			t.Fatalf("unexpected terminal phase %s: %s", s.Phase, s.Reason)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for phase %s (now %s): %v", phase, s.Phase, context.Cause(ctx))
		case <-time.After(time.Millisecond):
		}
	}
}
func TestAssistedRecoveryIsOptInBoundedAndRecorded(t *testing.T) {
	opts, d := runFixture(t, true)
	opts.Assisted = true
	d.observation.Nodes = append(d.observation.Nodes, Node{ID: "back", Name: "Back", Role: "button", Enabled: true, Actions: []string{"press"}})
	records := make(chan Record, 64)
	opts.OnRecord = func(r Record) error { records <- r; return nil }
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	s = waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	for {
		r := <-records
		if r.Kind == "observation" && r.Stage == "refresh" {
			break
		}
	}
	o := run.Observation()
	a := Action{ActionID: "recovery-1", ObservationID: o.ID, TargetID: "back", Kind: "press", Effect: "read"}
	c := Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: a.ActionID, Action: a}
	if err := run.Send(ctx, c); err != nil {
		t.Fatal(err)
	}
	started, received := false, false
	for {
		select {
		case r := <-records:
			if r.Actor != "model_recovery" {
				continue
			}
			if r.Kind == "action_started" {
				started = true
			}
			if r.Kind == "human_action" {
				received = true
			}
			if r.Kind == "observation" && r.Stage == "human_after" {
				if !started || !received {
					t.Fatal("missing recovery evidence")
				}
				goto finished
			}
		case <-ctx.Done():
			t.Fatal("recovery timed out")
		}
	}
finished:
	if run.Snapshot().Phase != workflow.Paused {
		t.Fatal("recovery resumed automation")
	}
	if err := run.Send(ctx, c); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case r := <-records:
			if r.Kind == "control_refused" && r.Actor == "model_recovery" {
				goto refused
			}
		case <-ctx.Done():
			t.Fatal("second recovery not refused")
		}
	}
refused:
	d.mu.Lock()
	acts := d.acts
	d.mu.Unlock()
	if acts != 1 {
		t.Fatalf("recovery dispatched %d times", acts)
	}
	if err := run.Send(ctx, Control{Kind: "cancel", Epoch: run.Snapshot().Epoch}); err != nil {
		t.Fatal(err)
	}
	if _, err := run.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}
func TestRecoveryRejectsUnboundOrMutatingActions(t *testing.T) {
	o := Observation{ID: "o", Epoch: 2, Nodes: []Node{{ID: "back", Name: "Back", Role: "button", Enabled: true}}}
	base := Control{Kind: "assisted_action", ActionID: "a", ObservationID: "o", Epoch: 2, Action: Action{ActionID: "a", ObservationID: "o", TargetID: "back", Kind: "press", Effect: "read"}}
	if _, err := validateRecovery(base, &o, false, false); err == nil {
		t.Fatal("recovery enabled implicitly")
	}
	if _, err := validateRecovery(base, &o, true, true); err == nil {
		t.Fatal("recovery reused")
	}
	for _, mutate := range []func(*Control){func(c *Control) { c.Epoch++ }, func(c *Control) { c.Action.ObservationID = "old" }, func(c *Control) { c.Action.Effect = "change" }, func(c *Control) { v := "x"; c.Action.Text = &v }, func(c *Control) { c.Action.TargetID = "confirm" }, func(c *Control) { c.Action.Kind = "type_text" }, func(c *Control) { c.ActionID = "other" }} {
		c := base
		mutate(&c)
		if _, err := validateRecovery(c, &o, true, false); err == nil {
			t.Fatal("unsafe recovery admitted")
		}
	}
}

type assistedBehaviorDesktop struct {
	*testDesktop
	onHumanAct func(ctx context.Context, s Session, a Action) (Receipt, error)
	onApprove  func(ctx context.Context, s Session, a Action) (string, error)
}

func (d *assistedBehaviorDesktop) Approve(ctx context.Context, s Session, a Action) (string, error) {
	if d.onApprove != nil {
		return d.onApprove(ctx, s, a)
	}
	return d.testDesktop.Approve(ctx, s, a)
}

func (d *assistedBehaviorDesktop) HumanAct(ctx context.Context, s Session, a Action) (Receipt, error) {
	if d.onHumanAct != nil {
		return d.onHumanAct(ctx, s, a)
	}
	return d.testDesktop.HumanAct(ctx, s, a)
}

func waitRefresh(t *testing.T, ctx context.Context, records <-chan Record) {
	t.Helper()
	for {
		select {
		case r := <-records:
			if r.Kind == "observation" && r.Stage == "refresh" {
				return
			}
		case <-ctx.Done():
			t.Fatal("refresh observation timed out")
		}
	}
}

func TestAssistedActionPreDispatchNotSentPreservesAllowance(t *testing.T) {
	for _, tc := range []string{"approve_error", "broker_not_sent"} {
		t.Run(tc, func(t *testing.T) {
			opts, base := runFixture(t, true)
			opts.Assisted = true
			base.readOnlyTargets = nil
			base.observation.Nodes = append(base.observation.Nodes, Node{ID: "back", Name: "Back", Role: "button", Enabled: true, Actions: []string{"press"}})
			attempts := 0
			d := &assistedBehaviorDesktop{testDesktop: base}
			if tc == "approve_error" {
				d.onApprove = func(ctx context.Context, s Session, a Action) (string, error) {
					attempts++
					if attempts == 1 {
						return "", &BrokerError{Code: "state_changed", Delivery: "not_sent", Message: "state changed before approval"}
					}
					return d.testDesktop.Approve(ctx, s, a)
				}
			} else {
				d.onHumanAct = func(ctx context.Context, s Session, a Action) (Receipt, error) {
					attempts++
					if attempts == 1 {
						return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &BrokerError{Code: "external_interaction", Delivery: "not_sent", Message: "user moved mouse"}
					}
					return d.testDesktop.HumanAct(ctx, s, a)
				}
			}
			opts.Desktop = d
			records := make(chan Record, 64)
			opts.OnRecord = func(r Record) error { records <- r; return nil }
			ctx := safetyContext(t)
			run, err := StartRun(ctx, opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				s := run.Snapshot()
				_ = run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch})
				_, _ = run.Wait(ctx)
			}()
			s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
			if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
				t.Fatal(err)
			}
			s = waitPhase(t, ctx, run, workflow.Paused)
			if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
				t.Fatal(err)
			}
			waitRefresh(t, ctx, records)

			// First attempt fails with delivery: not_sent before dispatch.
			o := run.Observation()
			a1 := Action{ActionID: "recovery-1", ObservationID: o.ID, TargetID: "back", Kind: "press", Effect: "read"}
			if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: a1.ActionID, Action: a1}); err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case r := <-records:
					if r.Kind == "control_refused" && r.Actor == "model_recovery" {
						goto retry
					}
				case <-ctx.Done():
					t.Fatal("first assisted_action refusal missing")
				}
			}
		retry:
			// Refresh and retry: allowance must still be available.
			if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
				t.Fatal(err)
			}
			waitRefresh(t, ctx, records)
			o = run.Observation()
			a2 := Action{ActionID: "recovery-2", ObservationID: o.ID, TargetID: "back", Kind: "press", Effect: "read"}
			if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: a2.ActionID, Action: a2}); err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case r := <-records:
					if r.Kind == "human_action" && r.Actor == "model_recovery" && r.Receipt != nil && r.Receipt.ActionID == a2.ActionID {
						if r.Receipt.Delivery != "sent" {
							t.Fatalf("second assisted_action did not send: %+v", r.Receipt)
						}
						goto waitPost
					}
				case <-ctx.Done():
					t.Fatal("second assisted_action receipt missing")
				}
			}
		waitPost:
			for {
				select {
				case r := <-records:
					if r.Kind == "observation" && r.Stage == "human_after" && r.Actor == "model_recovery" {
						goto verifyConsumed
					}
				case <-ctx.Done():
					t.Fatal("second assisted_action post-observation missing")
				}
			}
		verifyConsumed:
			// Third attempt must be refused because the second attempt consumed assistedUsed.
			o = run.Observation()
			a3 := Action{ActionID: "recovery-3", ObservationID: o.ID, TargetID: "back", Kind: "press", Effect: "read"}
			if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: a3.ActionID, Action: a3}); err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case r := <-records:
					if r.Kind == "control_refused" && r.Actor == "model_recovery" {
						return
					}
				case <-ctx.Done():
					t.Fatal("third assisted_action was not refused")
				}
			}
		})
	}
}

func TestAssistedActionUnknownDeliveryConsumesAllowance(t *testing.T) {
	opts, base := runFixture(t, true)
	opts.Assisted = true
	base.readOnlyTargets = nil
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "dismiss", Name: "Dismiss", Role: "button", Enabled: true, Actions: []string{"press"}})
	d := &assistedBehaviorDesktop{
		testDesktop: base,
		onHumanAct: func(_ context.Context, _ Session, a Action) (Receipt, error) {
			return Receipt{ActionID: a.ActionID, Delivery: "unknown"}, &BrokerError{Code: "cancelled", Delivery: "unknown", Message: "interrupted after dispatch"}
		},
	}
	opts.Desktop = d
	records := make(chan Record, 64)
	opts.OnRecord = func(r Record) error { records <- r; return nil }
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	s = waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	waitRefresh(t, ctx, records)
	o := run.Observation()
	a := Action{ActionID: "recovery-unknown", ObservationID: o.ID, TargetID: "dismiss", Kind: "press", Effect: "read"}
	if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: a.ActionID, Action: a}); err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.State.Phase != workflow.Unknown {
		t.Fatalf("expected outcome_unknown after unknown assisted delivery, got %s", result.State.Phase)
	}
}

func TestAssistedActionConcurrentControlBlockedByPending(t *testing.T) {
	opts, base := runFixture(t, true)
	opts.Assisted = true
	base.readOnlyTargets = nil
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "back", Name: "Back", Role: "button", Enabled: true, Actions: []string{"press"}})
	entered := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	d := &assistedBehaviorDesktop{
		testDesktop: base,
		onHumanAct: func(ctx context.Context, s Session, a Action) (Receipt, error) {
			calls++
			if calls == 1 {
				close(entered)
				<-release
				return Receipt{ActionID: a.ActionID, Delivery: "not_sent"}, &BrokerError{Code: "state_changed", Delivery: "not_sent"}
			}
			return base.HumanAct(ctx, s, a)
		},
	}
	opts.Desktop = d
	records := make(chan Record, 64)
	opts.OnRecord = func(r Record) error { records <- r; return nil }
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		s := run.Snapshot()
		_ = run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch})
		_, _ = run.Wait(ctx)
	}()
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "pause", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	s = waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "refresh", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	waitRefresh(t, ctx, records)
	o := run.Observation()
	a1 := Action{ActionID: "recovery-1", ObservationID: o.ID, TargetID: "back", Kind: "press", Effect: "read"}
	if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: a1.ActionID, Action: a1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first assisted_action did not enter HumanAct")
	}
	// Concurrent assisted_action while pending must be refused.
	aConcurrent := Action{ActionID: "recovery-concurrent", ObservationID: o.ID, TargetID: "back", Kind: "press", Effect: "read"}
	if err := run.Send(ctx, Control{Kind: "assisted_action", Epoch: s.Epoch, ObservationID: o.ID, ActionID: aConcurrent.ActionID, Action: aConcurrent}); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case r := <-records:
			if r.Kind == "control_refused" && r.Reason == "human action requires idle paused run" {
				close(release)
				goto waitFirstRefused
			}
		case <-ctx.Done():
			t.Fatal("concurrent assisted_action was not blocked by pending")
		}
	}
waitFirstRefused:
	for {
		select {
		case r := <-records:
			if r.Kind == "control_refused" && r.Actor == "model_recovery" {
				return
			}
		case <-ctx.Done():
			t.Fatal("first assisted_action not_sent refusal missing")
		}
	}
}
