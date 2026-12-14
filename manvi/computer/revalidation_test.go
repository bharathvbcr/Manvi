package computer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type revalidationDesktop struct {
	*testDesktop
	captures      int
	grants        []Action
	delivered     []Action
	changeOnFocus bool
}

func (d *revalidationDesktop) Observe(ctx context.Context, s Session) (Observation, error) {
	o, err := d.testDesktop.Observe(ctx, s)
	if err != nil {
		return o, err
	}
	d.mu.Lock()
	d.captures++
	o.ID = fmt.Sprintf("capture-%d", d.captures)
	d.mu.Unlock()
	return o, nil
}
func (d *revalidationDesktop) Focus(_ context.Context, s Session) (Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.observation.Window.Foreground = true
	d.observation.Window.Bounds.X++
	if d.changeOnFocus {
		changed := "new private value"
		d.observation.Nodes[len(d.observation.Nodes)-1].Value = &changed
	}
	return s, nil
}
func (d *revalidationDesktop) Approve(ctx context.Context, s Session, a Action) (string, error) {
	d.mu.Lock()
	d.grants = append(d.grants, ownedAction(a))
	d.mu.Unlock()
	return d.testDesktop.Approve(ctx, s, a)
}
func (d *revalidationDesktop) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	d.mu.Lock()
	d.delivered = append(d.delivered, ownedAction(a))
	d.mu.Unlock()
	return d.testDesktop.Act(ctx, s, a)
}
func TestApprovalRevalidatesEquivalentFormAgainstFreshObservation(t *testing.T) {
	opts, base := runFixture(t, true)
	d := &revalidationDesktop{testDesktop: base}
	opts.Desktop = d
	records := make(chan Record, 64)
	opts.OnRecord = func(r Record) error { records <- r; return nil }
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed {
		t.Fatal("equivalent approval failed", err, result.State)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.grants) != 1 || len(d.delivered) != 1 || d.grants[0].ObservationID == s.Observation.ID || d.grants[0].ObservationID != d.delivered[0].ObservationID {
		t.Fatalf("approval not bound to fresh observation: grants=%+v delivered=%+v", d.grants, d.delivered)
	}
	revalidated := 0
	for len(records) > 0 {
		r := <-records
		if r.Stage == "approval_revalidation" {
			revalidated++
		}
		if r.Kind == "event" && r.Event.Kind == "receipt" && revalidated != 1 {
			t.Fatal("receipt precedes unique revalidation record")
		}
	}
}
func TestApprovalDetectsChangedPrivateValueBehindRedaction(t *testing.T) {
	opts, base := runFixture(t, true)
	old := "old private value"
	bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &old, Bounds: &bounds})
	opts.Privacy.SensitiveTargets = []Selector{{Name: "Member ID"}}
	d := &revalidationDesktop{testDesktop: base, changeOnFocus: true}
	opts.Desktop = d
	changed := make(chan struct{}, 1)
	opts.OnRecord = func(r Record) error {
		if r.Event != nil && r.Event.Kind == "approval_changed" {
			changed <- struct{}{}
		}
		return nil
	}
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("private semantic change was not detected")
	}
	s = waitPhase(t, ctx, run, workflow.AwaitingApproval)
	d.mu.Lock()
	n := len(d.grants) + len(d.delivered)
	d.mu.Unlock()
	if n != 0 {
		t.Fatal("changed private form was approved or dispatched")
	}
	if err := run.Send(ctx, Control{Kind: "cancel", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	if _, err := run.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

// driftingApprovalDesktop wraps revalidationDesktop to mutate the form value on
// every Focus while changeOnFocus is true, and records the run's published
// snapshot during Control("pause") to verify Paused is never published before
// the broker fence advances the epoch.
type driftingApprovalDesktop struct {
	*revalidationDesktop
	driftCount int
	runReady   chan struct{}
	run        *Run
	fenceMu    sync.Mutex
	during     []workflow.State
}

func (d *driftingApprovalDesktop) Focus(ctx context.Context, s Session) (Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.observation.Window.Foreground = true
	d.observation.Window.Bounds.X++
	if d.changeOnFocus {
		d.driftCount++
		changed := fmt.Sprintf("drifted-%d", d.driftCount)
		d.observation.Nodes[len(d.observation.Nodes)-1].Value = &changed
	}
	return s, nil
}

func (d *driftingApprovalDesktop) Control(ctx context.Context, s Session, op string) (Session, error) {
	if op == "pause" && d.runReady != nil {
		select {
		case <-d.runReady:
		case <-ctx.Done():
			return s, ctx.Err()
		}
		d.fenceMu.Lock()
		d.during = append(d.during, d.run.Snapshot())
		d.fenceMu.Unlock()
	}
	return d.testDesktop.Control(ctx, s, op)
}

func (d *driftingApprovalDesktop) duringFence() []workflow.State {
	d.fenceMu.Lock()
	defer d.fenceMu.Unlock()
	return append([]workflow.State(nil), d.during...)
}

func compileWithLimits(t *testing.T, opts RunOptions, limits workflow.Limits) *workflow.Program {
	t.Helper()
	spec := opts.Program.Capability()
	spec.Limits = limits
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestApprovalDriftPausesWithFenceAllowsResumeAndFailsAtMaxActions(t *testing.T) {
	t.Run("reconcile_and_resume_completes", func(t *testing.T) {
		opts, base := runFixture(t, true)
		val := "initial"
		bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
		base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &val, Bounds: &bounds})
		limits := workflow.DefaultLimits()
		limits.MaxApprovalRetries = 2
		limits.MaxActions = 10
		opts.Program = compileWithLimits(t, opts, limits)

		d := &driftingApprovalDesktop{
			revalidationDesktop: &revalidationDesktop{testDesktop: base, changeOnFocus: true},
			runReady:            make(chan struct{}),
		}
		opts.Desktop = d
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		d.run = run
		close(d.runReady)

		// Approve twice while form keeps drifting -> hits MaxApprovalRetries=2 and pauses with fence.
		for i := 0; i < 2; i++ {
			var s workflow.State
			for {
				s = waitPhase(t, ctx, run, workflow.AwaitingApproval)
				if s.ApprovalAttempts == i {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
				t.Fatalf("approve %d: %v", i, err)
			}
		}

		paused := waitPhase(t, ctx, run, workflow.Paused)
		if paused.Epoch <= opts.Session.Epoch {
			t.Fatalf("Paused published with pre-fence epoch: %+v", paused)
		}
		if paused.Cause != workflow.FailureStateChanged || paused.ApprovalAttempts != 2 || paused.ActionAttempt != 0 {
			t.Fatalf("unexpected paused state: %+v", paused)
		}
		during := d.duringFence()
		if len(during) == 0 {
			t.Fatal("approval-drift pause never fenced the broker")
		}
		for _, snap := range during {
			if snap.Phase == workflow.Paused {
				t.Fatalf("Paused was published before broker fence completed: %+v", snap)
			}
		}
		d.mu.Lock()
		if len(d.grants) != 0 || len(d.delivered) != 0 {
			t.Fatalf("drifted approval called Approve or Act: grants=%d delivered=%d", len(d.grants), len(d.delivered))
		}
		// Operator stops background drift and resumes.
		d.changeOnFocus = false
		d.mu.Unlock()

		if err := run.Send(ctx, Control{Kind: "resume", Epoch: paused.Epoch}); err != nil {
			t.Fatalf("resume after approval-drift pause failed: %v", err)
		}
		s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if s.ApprovalAttempts != 0 {
			t.Fatalf("expected ApprovalAttempts reset on resume, got %+v", s)
		}
		if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
			t.Fatal(err)
		}
		result, err := run.Wait(ctx)
		if err != nil || result.State.Phase != workflow.Completed {
			t.Fatalf("resumed run did not complete: %+v %v", result.State, err)
		}
	})

	t.Run("continued_drift_across_resumes_fails_at_max_actions", func(t *testing.T) {
		opts, base := runFixture(t, true)
		val := "initial"
		bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
		base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &val, Bounds: &bounds})
		limits := workflow.DefaultLimits()
		limits.MaxApprovalRetries = 1
		limits.MaxActions = 2 // start=1, drift1=2 (pauses), resume, drift2=3 (>2 -> fails)
		opts.Program = compileWithLimits(t, opts, limits)

		d := &driftingApprovalDesktop{
			revalidationDesktop: &revalidationDesktop{testDesktop: base, changeOnFocus: true},
		}
		opts.Desktop = d
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}

		// Drift 1 -> pauses at MaxApprovalRetries=1 with Actions=2.
		s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
			t.Fatal(err)
		}
		paused := waitPhase(t, ctx, run, workflow.Paused)
		if err := run.Send(ctx, Control{Kind: "resume", Epoch: paused.Epoch}); err != nil {
			t.Fatal(err)
		}

		// Drift 2 -> Actions=3 > MaxActions=2 -> fails with FailureActionLimit.
		s = waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
			t.Fatal(err)
		}
		result, err := run.Wait(ctx)
		if err != nil || result.State.Phase != workflow.Failed || result.State.Cause != workflow.FailureActionLimit {
			t.Fatalf("expected Failed(FailureActionLimit), got state=%+v err=%v", result.State, err)
		}
	})
}

func TestCumulativeInterventionDeadlineAcrossApprovalDriftCycles(t *testing.T) {
	opts, base := runFixture(t, true)
	val := "initial"
	bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &val, Bounds: &bounds})
	limits := workflow.DefaultLimits()
	limits.InterventionSeconds = 1
	limits.MaxApprovalRetries = 5
	opts.Program = compileWithLimits(t, opts, limits)

	d := &driftingApprovalDesktop{
		revalidationDesktop: &revalidationDesktop{testDesktop: base, changeOnFocus: true},
	}
	opts.Desktop = d
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}

	// Cycle 1: wait 600ms (< 1s InterventionSeconds), then approve and trigger drift.
	s := waitPhase(t, ctx, run, workflow.AwaitingApproval)
	time.Sleep(600 * time.Millisecond)
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
		t.Fatal(err)
	}

	// Cycle 2: re-enter AwaitingApproval on the same step; cumulative wait should
	// exceed 1s well before another full second elapses.
	for {
		cur := waitPhase(t, ctx, run, workflow.AwaitingApproval)
		if cur.ApprovalAttempts == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cycle2Start := time.Now()
	result, err := run.Wait(ctx)
	cycle2Elapsed := time.Since(cycle2Start)
	if err == nil || !strings.Contains(err.Error(), "intervention deadline") {
		t.Fatalf("expected intervention deadline error, got state=%+v err=%v", result.State, err)
	}
	if result.State.Phase != workflow.Cancelled {
		t.Fatalf("expected Cancelled phase on intervention deadline, got %+v", result.State)
	}
	if cycle2Elapsed >= 950*time.Millisecond {
		t.Fatalf("cycle 2 waited %v before intervention deadline; accumulator may have reset", cycle2Elapsed)
	}
}
