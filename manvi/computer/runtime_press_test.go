package computer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// pressDesktop hides "Status" behind a notice that a hint can dismiss, always
// shows "Heading", and gives every frame an ID of its own.
type pressDesktop struct {
	autoRecoveryDesktop
	act        func(ctx context.Context, a Action) (Receipt, error) // nil: the press is delivered
	afterErr   func() error                                         // fails a capture taken after the press
	captures   int
	afterPress int
}

func (d *pressDesktop) Observe(ctx context.Context, s Session) (Observation, error) {
	d.mu.Lock()
	dismissed, afterErr := d.dismissed, d.afterErr
	d.mu.Unlock()
	if dismissed && afterErr != nil {
		if err := afterErr(); err != nil {
			return Observation{}, err
		}
	}
	o, err := d.autoRecoveryDesktop.Observe(ctx, s)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.captures++
	if dismissed {
		d.afterPress++
	}
	o.ID = fmt.Sprintf("frame-%d", d.captures)
	o.Nodes = append(o.Nodes, Node{ID: "heading", Role: "static_text", Name: "Heading", Enabled: true})
	return o, err
}

func (d *pressDesktop) Resolve(ctx context.Context, s Session, _ string, sel Selector) (Node, error) {
	if sel.Name == "Heading" {
		return Node{ID: "heading", Role: "static_text", Name: "Heading", Enabled: true}, nil
	}
	d.mu.Lock()
	id := "obs-blocked"
	if d.dismissed {
		id = "obs-clear"
	}
	d.mu.Unlock()
	return d.autoRecoveryDesktop.Resolve(ctx, s, id, sel)
}

func (d *pressDesktop) Act(ctx context.Context, s Session, a Action) (Receipt, error) {
	if d.act != nil {
		return d.act(ctx, a)
	}
	return d.autoRecoveryDesktop.Act(ctx, s, a)
}

// pressRun asserts each of targets in turn, with a hint that dismisses the notice.
func pressRun(t *testing.T, d *pressDesktop, change func(*RunOptions), targets ...string) *Run {
	t.Helper()
	d.baseObs = observationFixture(t)
	c := workflow.Capability{
		SchemaVersion: 1, ID: "hints.press", Revision: "1", Application: "bank",
		Targets: map[string]workflow.Selector{
			"status": {Role: "text_field", Name: "Status"}, "heading": {Role: "static_text", Name: "Heading"},
		},
		Limits: workflow.DefaultLimits(),
	}
	for i, target := range targets {
		c.Steps = append(c.Steps, workflow.Step{ID: fmt.Sprintf("step%d", i), Kind: "assert", Target: target, Effect: "read", Predicate: workflow.Predicate{Op: "exists"}})
	}
	used := map[string]bool{}
	for _, target := range targets {
		used[target] = true
	}
	for name := range c.Targets {
		if !used[name] {
			delete(c.Targets, name)
		}
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	p, err := workflow.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	opts := RunOptions{
		Program: p, Desktop: d, Session: Session{ID: "s", RunID: "r", Epoch: 1, Surface: d.baseObs.Surface},
		OnRecord: func(Record) error { return nil },
		Hints: &RuntimeHints{AutoRecoveries: []RuntimeRecoveryRule{{
			ID: "dismiss", BlockingName: "Session notice", ActionKind: "press", Target: Selector{Role: "button", Name: "Dismiss"},
		}}},
	}
	if change != nil {
		change(&opts)
	}
	run, err := StartRun(safetyContext(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func wantPress(t *testing.T, res RunResult, phase workflow.Phase, delivery string) {
	t.Helper()
	if res.State.Phase != phase {
		t.Errorf("phase = %s (%s), want %s", res.State.Phase, res.State.Reason, phase)
	}
	if len(res.Receipts) != 1 || res.LastReceipt == nil || res.LastReceipt.Delivery != delivery || res.LastReceipt.ActionID == "" {
		t.Errorf("receipts = %+v, want one %s", res.Receipts, delivery)
	}
}

// The first frame after a press may show a half-painted window: the step the
// press was made for may use it, a later one may not.
func TestRuntimePressFrameDoesNotDecideTheNextStep(t *testing.T) {
	d := &pressDesktop{}
	res, err := pressRun(t, d, nil, "heading", "status", "heading").Wait(safetyContext(t))
	if err != nil {
		t.Fatal(err)
	}
	wantPress(t, res, workflow.Completed, "sent")
	if d.afterPress != 2 {
		t.Errorf("%d captures after the press, want 2: one for the step it unblocked and a fresh one for the next", d.afterPress)
	}
}

// A capture that fails after the press must not leave the earlier frames counted.
func TestRuntimePressResetsReuseWhenItsCaptureFails(t *testing.T) {
	failed := false
	d := &pressDesktop{afterErr: func() error {
		if failed {
			return nil
		}
		failed = true
		return &BrokerError{Code: "state_changed", Delivery: "not_sent"}
	}}
	res, err := pressRun(t, d, nil, "heading", "status", "heading").Wait(safetyContext(t))
	if err != nil {
		t.Fatal(err)
	}
	wantPress(t, res, workflow.Completed, "sent")
	if d.afterPress != 2 {
		t.Errorf("%d usable captures after the press, want 2", d.afterPress)
	}
}

func TestRuntimePressWithUncertainDeliveryEndsUnknown(t *testing.T) {
	for name, act := range map[string]func(context.Context, Action) (Receipt, error){
		"helper timeout": func(context.Context, Action) (Receipt, error) {
			return Receipt{}, &BrokerError{Code: "helper_timeout", Delivery: "unknown", Message: "timed out"}
		},
		"unknown receipt without an error": func(_ context.Context, a Action) (Receipt, error) {
			return Receipt{ActionID: a.ActionID, Delivery: "unknown"}, nil
		},
		"error that names no delivery": func(context.Context, Action) (Receipt, error) {
			return Receipt{}, errors.New("broken pipe")
		},
		"unknown receipt with a retryable refusal": func(_ context.Context, a Action) (Receipt, error) {
			return Receipt{ActionID: a.ActionID, Delivery: "unknown"}, &BrokerError{Code: "state_changed", Delivery: "not_sent"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			res, _ := pressRun(t, &pressDesktop{act: act}, nil, "status").Wait(safetyContext(t))
			wantPress(t, res, workflow.Unknown, "unknown")
		})
	}
}

// As after any other act: a delivered press followed by a capture that cannot be
// retried leaves an outcome nobody has seen.
func TestRuntimePressThenFailedCaptureEndsUnknown(t *testing.T) {
	d := &pressDesktop{afterErr: func() error { return errors.New("capture broke") }}
	res, _ := pressRun(t, d, nil, "status").Wait(safetyContext(t))
	wantPress(t, res, workflow.Unknown, "sent")
}

func TestRuntimePressThenFailedJournalEndsUnknown(t *testing.T) {
	full := false
	res, _ := pressRun(t, &pressDesktop{}, func(o *RunOptions) {
		o.OnRecord = func(r Record) error {
			// Nothing can be written from here on, the run's own error included.
			if full = full || r.Kind == "receipt"; full {
				return errors.New("disk full")
			}
			return nil
		}
	}, "status").Wait(safetyContext(t))
	wantPress(t, res, workflow.Unknown, "sent")
}

func TestRuntimePressInterruptedInFlightEndsUnknown(t *testing.T) {
	for name, interrupt := range map[string]func(*Run) error{
		"cancel": func(r *Run) error {
			return r.Send(context.Background(), Control{Kind: "cancel", Epoch: r.Snapshot().Epoch})
		},
		"pause": func(r *Run) error {
			return r.Send(context.Background(), Control{Kind: "pause", Epoch: r.Snapshot().Epoch})
		},
		"active deadline": func(*Run) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			entered := make(chan struct{})
			d := &pressDesktop{act: func(ctx context.Context, _ Action) (Receipt, error) {
				close(entered)
				<-ctx.Done()
				return Receipt{}, ctx.Err()
			}}
			run := pressRun(t, d, func(o *RunOptions) {
				if name == "active deadline" {
					c := o.Program.Capability()
					c.Limits.ActiveSeconds = 1
					raw, err := json.Marshal(c)
					if err != nil {
						t.Fatal(err)
					}
					if o.Program, err = workflow.Compile(raw); err != nil {
						t.Fatal(err)
					}
				}
			}, "status")
			ctx := safetyContext(t)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("the press was never made")
			}
			if err := interrupt(run); err != nil {
				t.Fatal(err)
			}
			for s := run.Snapshot(); !s.Terminal() && s.Phase != workflow.Paused; s = run.Snapshot() {
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				time.Sleep(time.Millisecond)
			}
			if s := run.Snapshot(); s.Phase != workflow.Unknown {
				t.Fatalf("phase = %s (%s), want unknown", s.Phase, s.Reason)
			}
		})
	}
}

// Once the loop has stopped waiting for the work, the work may press nothing.
func TestRuntimePressIsRefusedAfterAnInterruption(t *testing.T) {
	p := &runtimePress{}
	if p.interrupt() {
		t.Error("nothing was pressed, but the delivery is unresolved")
	}
	if p.begin() {
		t.Error("a press began after the interruption")
	}
	if touched, _ := p.state(); touched {
		t.Error("the refused press counts as an input")
	}
}
