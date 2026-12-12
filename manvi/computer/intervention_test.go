package computer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func TestInterventionEmittedOnPause(t *testing.T) {
	opts, d := runFixture(t, false)
	d.observation.Nodes = []Node{} // force resolve failure → pause
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	waitPhase(t, ctx, run, workflow.Paused)
	list := run.Interventions()
	if len(list) == 0 {
		t.Fatal("expected InterventionRequest")
	}
	req := list[0]
	if req.Run != "run" || req.Status != InterventionRequested || req.ReasonCode == "" {
		t.Fatalf("%+v", req)
	}
	if req.Controller != ControllerAutomation {
		t.Fatalf("controller=%s", req.Controller)
	}
	if StuckReasonCode(workflow.State{Phase: workflow.Paused, Cause: workflow.FailureAmbiguousTarget, Reason: "target resolves to 0 elements"}) != ReasonLadderExhausted {
		t.Fatal("stuck reason mapping")
	}
	if StuckReasonCode(workflow.State{Phase: workflow.AwaitingApproval}) != ReasonApprovalPending {
		t.Fatal("approval reason mapping")
	}
}

func TestTakeoverSetsHumanController(t *testing.T) {
	opts, d := runFixture(t, false)
	d.observation.Nodes = []Node{}
	// One bound for the whole test. The takeover is applied by the run's own
	// loop after Send returns, so the wait for it shares this deadline rather
	// than a separate one-second window that a loaded machine overran.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	waitPhase(t, ctx, run, workflow.Paused)
	s := run.Snapshot()
	if err := run.Send(ctx, Control{Kind: "takeover", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	for run.Controller() != ControllerHuman {
		select {
		case <-ctx.Done():
			t.Fatalf("controller=%s interventions=%+v: %v", run.Controller(), run.Interventions(), ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if len(run.Interventions()) == 0 || run.Interventions()[0].Status != InterventionRequested {
		t.Fatalf("interventions=%+v", run.Interventions())
	}
}

// The reason code comes from the cause the reducer recorded, so native text
// that mentions another cause cannot change it.
func TestStuckReasonCodeComesFromTheCauseNotTheText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state workflow.State
		want  string
	}{
		{"deadline", workflow.State{Phase: workflow.Paused, Cause: workflow.FailureDeadline}, ReasonDeadlineNear},
		{"native text mentioning a deadline", workflow.State{Phase: workflow.Paused, Cause: workflow.FailureIncompleteObserve, Reason: "incomplete observation: deadline banner visible"}, ReasonObservationBudget},
		{"native text mentioning recovery or a ladder", workflow.State{Phase: workflow.Paused, Reason: "recovery ladder dialog"}, ReasonObservationBudget},
		{"not actionable", workflow.State{Phase: workflow.Paused, Cause: workflow.FailureNotActionable}, ReasonNotActionable},
		{"ambiguous target", workflow.State{Phase: workflow.Paused, Cause: workflow.FailureAmbiguousTarget}, ReasonLadderExhausted},
		{"external interaction", workflow.State{Phase: workflow.Paused, Cause: workflow.FailureExternalInteraction, Reason: "external interaction requires human reconciliation: system dialog"}, ReasonExternalInteraction},
		{"human takeover", workflow.State{Phase: workflow.Paused, Cause: workflow.FailureHumanTakeover, Reason: "human takeover"}, ReasonHumanTakeover},
		{"approval wins over any cause", workflow.State{Phase: workflow.AwaitingApproval, Cause: workflow.FailureDeadline}, ReasonApprovalPending},
		{"no cause recorded", workflow.State{Phase: workflow.Paused, Reason: "anything"}, ReasonObservationBudget},
	} {
		if got := StuckReasonCode(tc.state); got != tc.want {
			t.Errorf("%s: StuckReasonCode = %q, want %q", tc.name, got, tc.want)
		}
	}
}

type interventionResumeDesktop struct {
	*testDesktop

	gateMu           sync.Mutex
	blockNextObserve bool
	ignoreCancel     bool
	resumeErr        error
	resumeCalls      int
	observeEntered   chan struct{}
	releaseObserve   chan struct{}
	observeReturned  chan struct{}
}

func (d *interventionResumeDesktop) Observe(ctx context.Context, s Session) (Observation, error) {
	d.gateMu.Lock()
	block := d.blockNextObserve
	ignoreCancel := d.ignoreCancel
	if block {
		d.blockNextObserve = false
	}
	d.gateMu.Unlock()
	if block {
		select {
		case d.observeEntered <- struct{}{}:
		default:
		}
		if ignoreCancel {
			<-d.releaseObserve
			obs, err := d.testDesktop.Observe(context.Background(), s)
			select {
			case d.observeReturned <- struct{}{}:
			default:
			}
			return obs, err
		}
		select {
		case <-d.releaseObserve:
		case <-ctx.Done():
			return Observation{}, ctx.Err()
		}
	}
	return d.testDesktop.Observe(ctx, s)
}

func (d *interventionResumeDesktop) Resume(ctx context.Context, s Session, obsID string) (Session, error) {
	d.gateMu.Lock()
	d.resumeCalls++
	err := d.resumeErr
	d.gateMu.Unlock()
	if err != nil {
		return s, err
	}
	return d.testDesktop.Resume(ctx, s, obsID)
}

// Even if a superseded resume's Observe ignores cancellation and returns a
// valid observation, takeover must retain ControllerHuman and keep the
// intervention open instead of returning ownership from the worker goroutine.
func TestTakeoverDuringResumeObserveRetainsHumanController(t *testing.T) {
	opts, base := runFixture(t, false)
	savedNodes := append([]Node(nil), base.observation.Nodes...)
	base.observation.Nodes = []Node{} // force resolve failure -> pause
	d := &interventionResumeDesktop{
		testDesktop:     base,
		observeEntered:  make(chan struct{}, 1),
		releaseObserve:  make(chan struct{}),
		observeReturned: make(chan struct{}, 1),
	}
	opts.Desktop = d
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "takeover", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	for run.Controller() != ControllerHuman {
		select {
		case <-ctx.Done():
			t.Fatalf("controller=%s: %v", run.Controller(), ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}

	base.mu.Lock()
	base.observation.Nodes = savedNodes
	base.mu.Unlock()
	d.gateMu.Lock()
	d.blockNextObserve = true
	d.ignoreCancel = true
	d.gateMu.Unlock()

	if err := run.Send(ctx, Control{Kind: "handback", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.observeEntered:
	case <-ctx.Done():
		t.Fatalf("handback Observe did not start: %v", ctx.Err())
	}

	if err := run.Send(ctx, Control{Kind: "takeover", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	var fenced workflow.State
	for {
		fenced = run.Snapshot()
		if fenced.Epoch > s.Epoch {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("takeover did not advance epoch past %d: %+v", s.Epoch, fenced)
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Let the superseded Observe finish with a nil error; it must not flip
	// ControllerHuman back to ControllerAutomation or finish the intervention.
	close(d.releaseObserve)
	select {
	case <-d.observeReturned:
	case <-ctx.Done():
		t.Fatalf("Observe did not return: %v", ctx.Err())
	}
	// Send a second takeover at the fenced epoch to synchronize with the main
	// loop after the stale worker result has been queued/processed.
	if err := run.Send(ctx, Control{Kind: "takeover", Epoch: fenced.Epoch}); err != nil {
		t.Fatal(err)
	}

	if got := run.Controller(); got != ControllerHuman {
		t.Fatalf("controller=%s after superseded Observe returned, want %s", got, ControllerHuman)
	}
	interventions := run.Interventions()
	if len(interventions) == 0 || interventions[len(interventions)-1].Status != InterventionRequested || interventions[len(interventions)-1].Controller != ControllerHuman {
		t.Fatalf("interventions=%+v, want active InterventionRequested with ControllerHuman", interventions)
	}
	d.gateMu.Lock()
	resumeCalls := d.resumeCalls
	d.gateMu.Unlock()
	if resumeCalls != 0 {
		t.Fatalf("superseded handback called Desktop.Resume %d times", resumeCalls)
	}

	// A fresh resume at the current epoch should now commit and return control.
	if err := run.Send(ctx, Control{Kind: "resume", Epoch: fenced.Epoch}); err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if err != nil || result.State.Phase != workflow.Completed {
		t.Fatalf("%+v %v", result.State, err)
	}
	if got := run.Controller(); got != ControllerAutomation {
		t.Fatalf("controller=%s after resume commit, want %s", got, ControllerAutomation)
	}
	interventions = run.Interventions()
	if len(interventions) == 0 || interventions[len(interventions)-1].Status != InterventionReturned {
		t.Fatalf("interventions=%+v, want InterventionReturned", interventions)
	}
}

// If Observe succeeds during resume/handback but Desktop.Resume fails, the run
// must retain ControllerHuman and abandon the intervention instead of marking
// it returned.
func TestFailedResumeRetainsHumanControllerAndAbandonsIntervention(t *testing.T) {
	opts, base := runFixture(t, false)
	base.observation.Nodes = []Node{} // force resolve failure -> pause
	resumeErr := errors.New("broker resume failed")
	d := &interventionResumeDesktop{
		testDesktop: base,
		resumeErr:   resumeErr,
	}
	opts.Desktop = d
	ctx := safetyContext(t)
	run, err := StartRun(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	s := waitPhase(t, ctx, run, workflow.Paused)
	if err := run.Send(ctx, Control{Kind: "takeover", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	for run.Controller() != ControllerHuman {
		select {
		case <-ctx.Done():
			t.Fatalf("controller=%s: %v", run.Controller(), ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}

	if err := run.Send(ctx, Control{Kind: "resume", Epoch: s.Epoch}); err != nil {
		t.Fatal(err)
	}
	result, err := run.Wait(ctx)
	if !errors.Is(err, resumeErr) {
		t.Fatalf("Wait error = %v, want %v (state=%+v)", err, resumeErr, result.State)
	}
	if result.State.Phase != workflow.Failed {
		t.Fatalf("phase=%s, want Failed", result.State.Phase)
	}
	if got := run.Controller(); got != ControllerHuman {
		t.Fatalf("controller=%s after failed Desktop.Resume, want %s", got, ControllerHuman)
	}
	interventions := run.Interventions()
	if len(interventions) != 1 {
		t.Fatalf("interventions=%+v, want 1 intervention", interventions)
	}
	if interventions[0].Status != InterventionAbandoned {
		t.Fatalf("intervention status=%s, want %s", interventions[0].Status, InterventionAbandoned)
	}
	if interventions[0].Controller != ControllerHuman {
		t.Fatalf("intervention controller=%s, want %s", interventions[0].Controller, ControllerHuman)
	}
}
