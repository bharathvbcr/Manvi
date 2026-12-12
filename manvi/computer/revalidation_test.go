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
	captures         int
	focuses          int
	resumes          int
	grants           []Action
	delivered        []Action
	changeOnFocus    bool
	changeEveryFocus bool
	changesRemaining int
	changeSeq        int

	fenceMu       sync.Mutex
	runReady      chan struct{}
	run           *Run
	duringFence   []workflow.State
	pauseFences   int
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
	d.focuses++
	d.observation.Window.Foreground = true
	d.observation.Window.Bounds.X++
	for i := range d.observation.Nodes {
		if d.observation.Nodes[i].Bounds != nil {
			b := *d.observation.Nodes[i].Bounds
			b.X++
			d.observation.Nodes[i].Bounds = &b
		}
	}
	if d.changeEveryFocus {
		d.changeSeq++
		changed := fmt.Sprintf("new private value %d", d.changeSeq)
		d.observation.Nodes[len(d.observation.Nodes)-1].Value = &changed
	} else if d.changesRemaining > 0 {
		d.changesRemaining--
		d.changeSeq++
		changed := fmt.Sprintf("new private value %d", d.changeSeq)
		d.observation.Nodes[len(d.observation.Nodes)-1].Value = &changed
	} else if d.changeOnFocus {
		changed := "new private value"
		d.observation.Nodes[len(d.observation.Nodes)-1].Value = &changed
	}
	return s, nil
}
func (d *revalidationDesktop) Control(ctx context.Context, s Session, op string) (Session, error) {
	if op == "pause" && d.runReady != nil {
		select {
		case <-d.runReady:
		case <-ctx.Done():
			return s, ctx.Err()
		}
		d.fenceMu.Lock()
		d.pauseFences++
		d.duringFence = append(d.duringFence, d.run.Snapshot())
		d.fenceMu.Unlock()
	}
	return d.testDesktop.Control(ctx, s, op)
}
func (d *revalidationDesktop) Resume(ctx context.Context, s Session, id string) (Session, error) {
	d.mu.Lock()
	d.resumes++
	d.mu.Unlock()
	return d.testDesktop.Resume(ctx, s, id)
}
func (d *revalidationDesktop) Approve(_ context.Context, _ Session, a Action) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.grants = append(d.grants, ownedAction(a))
	return "approval", nil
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

func waitNextApproval(t *testing.T, ctx context.Context, run *Run, afterSeq uint64) workflow.State {
	t.Helper()
	for {
		s := run.Snapshot()
		if s.Terminal() {
			t.Fatalf("run became terminal while waiting for approval: %+v", s)
		}
		if s.Phase == workflow.AwaitingApproval && s.Sequence > afterSeq {
			return s
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for next approval (last=%+v)", s)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestApprovalRevalidationTransientDriftRecoversAndCompletes(t *testing.T) {
	opts, base := runFixture(t, true)
	old := "old private value"
	bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &old, Bounds: &bounds})
	opts.Privacy.SensitiveTargets = []Selector{{Name: "Member ID"}}
	d := &revalidationDesktop{testDesktop: base, changesRemaining: 1}
	opts.Desktop = d
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}

	first := waitNextApproval(t, ctx, run, 0)
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: first.Epoch, ActionID: first.ActionID(opts.Program), ObservationID: first.Observation.ID}); err != nil {
		t.Fatal(err)
	}

	second := waitNextApproval(t, ctx, run, first.Sequence)
	if second.ActionAttempt != 1 {
		t.Fatalf("ActionAttempt = %d, want 1", second.ActionAttempt)
	}
	if !strings.Contains(second.ActionID(opts.Program), ":attempt:2") {
		t.Fatalf("second ActionID = %q, want :attempt:2", second.ActionID(opts.Program))
	}
	if second.Observation.ID == first.Observation.ID {
		t.Fatalf("revalidation reused observation ID %q", second.Observation.ID)
	}
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: second.Epoch, ActionID: second.ActionID(opts.Program), ObservationID: second.Observation.ID}); err != nil {
		t.Fatal(err)
	}

	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed {
		t.Fatalf("transient drift did not complete: phase=%s snap=%+v err=%v", result.State.Phase, run.Snapshot(), err)
	}
	d.mu.Lock()
	grants, delivered := len(d.grants), len(d.delivered)
	d.mu.Unlock()
	if grants != 1 || delivered != 1 {
		t.Fatalf("grants=%d delivered=%d, want 1 and 1", grants, delivered)
	}
	initial, err := workflow.NewState(opts.Program, "run", "session", 1)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := workflow.Replay(opts.Program, initial, result.Events, nil)
	if err != nil || replayed.Phase != result.State.Phase || replayed.Sequence != result.State.Sequence {
		t.Fatalf("replay mismatch: replayed=%+v err=%v", replayed, err)
	}
}

func TestApprovalRevalidationPersistentDriftPausesFencesAndBlocksResume(t *testing.T) {
	opts, base := runFixture(t, true)
	old := "old private value"
	bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &old, Bounds: &bounds})
	opts.Privacy.SensitiveTargets = []Selector{{Name: "Member ID"}}
	d := &revalidationDesktop{testDesktop: base, changeEveryFocus: true, runReady: make(chan struct{})}
	opts.Desktop = d

	refused := make(chan struct{}, 1)
	opts.OnRecord = func(r Record) error {
		if r.Kind == "control_refused" {
			select {
			case refused <- struct{}{}:
			default:
			}
		}
		return nil
	}

	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	close(d.runReady)

	limits := opts.Program.Capability().Limits
	var lastSeq uint64
	for attempt := 0; attempt < limits.ObservationAttempts; attempt++ {
		s := waitNextApproval(t, ctx, run, lastSeq)
		lastSeq = s.Sequence
		if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
			t.Fatal(err)
		}
	}

	var paused workflow.State
	for {
		paused = run.Snapshot()
		if paused.Phase == workflow.Paused {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("persistent drift did not pause: %+v", paused)
		case <-time.After(time.Millisecond):
		}
	}

	if paused.Epoch <= opts.Session.Epoch {
		t.Fatalf("published Paused with pre-fence epoch %d (started at %d): %+v", paused.Epoch, opts.Session.Epoch, paused)
	}
	if paused.ActionAttempt != limits.ObservationAttempts {
		t.Fatalf("ActionAttempt = %d, want %d", paused.ActionAttempt, limits.ObservationAttempts)
	}
	if paused.ResumePhase != workflow.Observing {
		t.Fatalf("ResumePhase = %s, want %s", paused.ResumePhase, workflow.Observing)
	}
	if paused.Cause != workflow.FailureStateChanged {
		t.Fatalf("Cause = %q, want %q", paused.Cause, workflow.FailureStateChanged)
	}
	if got := StuckReasonCode(paused); got != ReasonObservationBudget {
		t.Fatalf("StuckReasonCode = %q, want %q", got, ReasonObservationBudget)
	}

	d.fenceMu.Lock()
	pauseFences := d.pauseFences
	duringFence := append([]workflow.State(nil), d.duringFence...)
	d.fenceMu.Unlock()
	if pauseFences == 0 {
		t.Fatal("exhaustion pause never fenced the desktop")
	}
	for _, snap := range duringFence {
		if snap.Phase == workflow.Paused {
			t.Fatalf("Paused was published before fence completed (epoch %d): %+v", snap.Epoch, snap)
		}
	}

	if err := run.Send(ctx, Control{Kind: "resume", Epoch: paused.Epoch}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-refused:
	case <-ctx.Done():
		t.Fatal("resume after approval_changed exhaustion was not refused")
	}

	d.mu.Lock()
	grants, delivered, resumes := len(d.grants), len(d.delivered), d.resumes
	d.mu.Unlock()
	if grants != 0 || delivered != 0 || resumes != 0 {
		t.Fatalf("grants=%d delivered=%d resumes=%d, want all 0", grants, delivered, resumes)
	}

	if err := run.Send(ctx, Control{Kind: "cancel", Epoch: paused.Epoch}); err != nil {
		t.Fatal(err)
	}
	if _, err := run.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalRevalidationEnforcesMaxActionsLimit(t *testing.T) {
	opts, base := runFixture(t, true)
	spec := opts.Program.Capability()
	spec.Limits.MaxActions = 1
	spec.Limits.ObservationAttempts = 3
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	opts.Program, err = workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}

	old := "old private value"
	bounds := Bounds{X: 10, Y: 10, Width: 20, Height: 10}
	base.observation.Nodes = append(base.observation.Nodes, Node{ID: "member", Role: "text_field", Name: "Member ID", Value: &old, Bounds: &bounds})
	opts.Privacy.SensitiveTargets = []Selector{{Name: "Member ID"}}
	d := &revalidationDesktop{testDesktop: base, changeOnFocus: true}
	opts.Desktop = d

	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitNextApproval(t, ctx, run, 0)
	if err := run.Send(ctx, Control{Kind: "approve", Epoch: s.Epoch, ActionID: s.ActionID(opts.Program), ObservationID: s.Observation.ID}); err != nil {
		t.Fatal(err)
	}

	result, err := run.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait err: %v", err)
	}
	if result.State.Phase != workflow.Failed || result.State.Cause != workflow.FailureActionLimit {
		t.Fatalf("got phase=%s cause=%q, want failed/%s", result.State.Phase, result.State.Cause, workflow.FailureActionLimit)
	}
	if result.Result.Kind != workflow.ResultHardFailure || result.Result.Failure == nil || result.Result.Failure.Code != workflow.FailureActionLimit {
		t.Fatalf("Result = %+v, want %s/%s", result.Result, workflow.ResultHardFailure, workflow.FailureActionLimit)
	}
	d.mu.Lock()
	grants, delivered := len(d.grants), len(d.delivered)
	d.mu.Unlock()
	if grants != 0 || delivered != 0 {
		t.Fatalf("grants=%d delivered=%d, want 0 and 0", grants, delivered)
	}
}

