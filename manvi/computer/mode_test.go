package computer

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

type focusCountingDesktop struct {
	*testDesktop
	focusCalls atomic.Int32
}

func (d *focusCountingDesktop) Focus(ctx context.Context, s Session) (Session, error) {
	d.focusCalls.Add(1)
	return d.testDesktop.Focus(ctx, s)
}

func TestParseExecutionMode(t *testing.T) {
	cases := map[string]ExecutionMode{
		"":           ModeDryRun,
		"dry-run":    ModeDryRun,
		"DRY-RUN":    ModeDryRun,
		"background": ModeBackground,
		"drive":      ModeDrive,
		"guide":      ModeGuide,
	}
	for raw, want := range cases {
		got, err := ParseExecutionMode(raw)
		if err != nil {
			t.Fatalf("ParseExecutionMode(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Fatalf("ParseExecutionMode(%q) = %q, want %q", raw, got, want)
		}
	}
	if _, err := ParseExecutionMode("invalid"); err == nil {
		t.Fatal("expected error for unsupported mode")
	}
}

func TestAttachBackgroundReadySendsFocusFalse(t *testing.T) {
	c, p := attachmentClient(
		nativeAttachmentFailure("window_missing", "not_sent"),
		pendingResult{response: response{OK: true, Result: json.RawMessage(`{"session_id":"bg-1","epoch":1,"window":{"pid":77}}`)}},
	)
	s, admission, err := c.AttachBackgroundReady(context.Background(), "run-bg", 77, []Selector{{Role: "button", Name: "Search"}})
	if err != nil || s.ID != "bg-1" || admission.Attempts != 2 || admission.LastTransientCode != "window_missing" {
		t.Fatalf("AttachBackgroundReady failed: %+v %+v %v", s, admission, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) != 2 {
		t.Fatalf("got %d attach requests, want 2", len(p.requests))
	}
	for _, r := range p.requests {
		var payload struct {
			PID   uint32 `json:"pid"`
			Focus bool   `json:"focus"`
		}
		if err := json.Unmarshal(r.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.PID != 77 || payload.Focus {
			t.Fatalf("AttachBackgroundReady sent focus=%v pid=%d, want focus=false pid=77", payload.Focus, payload.PID)
		}
	}
}

func TestRunnerDryRunAndGuideDispatchZeroOSInput(t *testing.T) {
	for _, mode := range []ExecutionMode{ModeDryRun, ModeGuide} {
		t.Run(string(mode), func(t *testing.T) {
			opts, base := runFixture(t, false)
			d := &focusCountingDesktop{testDesktop: base}
			opts.Desktop = d
			opts.Mode = mode
			var planned int
			opts.OnRecord = func(r Record) error {
				if r.Kind == "planned_action" && r.Stage == string(mode) {
					planned++
				}
				return nil
			}
			run, err := StartRun(safetyContext(t), opts)
			if err != nil {
				t.Fatal(err)
			}
			res, err := run.Wait(safetyContext(t))
			if err != nil {
				t.Fatalf("unexpected wait error: %v", err)
			}
			if base.acts != 0 {
				t.Fatalf("mode %s dispatched %d OS actions, want 0", mode, base.acts)
			}
			if d.focusCalls.Load() != 0 {
				t.Fatalf("mode %s called Focus %d times, want 0", mode, d.focusCalls.Load())
			}
			if planned == 0 {
				t.Fatalf("mode %s emitted 0 planned_action records, want >= 1", mode)
			}
			if res.State.Phase == workflow.Completed {
				t.Fatalf("mode %s should not complete action step without dispatching", mode)
			}
		})
	}
}

func TestRunnerBackgroundModeSkipsFocusForChangeActionsAndBlocksPhysicalInput(t *testing.T) {
	t.Run("change_press_skips_focus", func(t *testing.T) {
		opts, base := runFixture(t, true)
		d := &focusCountingDesktop{testDesktop: base}
		opts.Desktop = d
		opts.Mode = ModeBackground
		ctx := safetyContext(t)
		run, err := StartRun(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			st := run.Snapshot()
			if st.Phase == workflow.AwaitingApproval {
				if err := run.Send(ctx, Control{
					Kind:          "approve",
					ActionID:      st.ActionID(opts.Program),
					ObservationID: st.Observation.ID,
					Epoch:         st.Epoch,
				}); err != nil {
					t.Fatalf("approve failed: %v", err)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		res, err := run.Wait(ctx)
		if err != nil {
			t.Fatalf("wait failed: %v", err)
		}
		if res.State.Phase != workflow.Completed {
			t.Fatalf("got phase %s (%s), want completed", res.State.Phase, res.State.Reason)
		}
		if base.acts != 1 {
			t.Fatalf("got %d acts, want 1", base.acts)
		}
		if d.focusCalls.Load() != 0 {
			t.Fatalf("background mode called Focus %d times, want 0", d.focusCalls.Load())
		}
	})

	t.Run("physical_click_refused", func(t *testing.T) {
		o := observationFixture(t)
		balance := "$1,250.00"
		o.Nodes = []Node{
			{ID: "search", Role: "button", Name: "Search", Enabled: true, Actions: []string{"press"}},
			{ID: "balance", Role: "text_field", Name: "Balance", Value: &balance, Enabled: true},
		}
		spec := workflow.Capability{
			SchemaVersion: 1,
			ID:            "bank-click",
			Revision:      "1",
			Application:   "bank",
			Targets:       map[string]workflow.Selector{"search": {Name: "Search"}, "balance": {Name: "Balance"}},
			Limits:        workflow.DefaultLimits(),
			Steps: []workflow.Step{
				{ID: "search", Kind: "click", Target: "search", Effect: "read"},
				{ID: "read", Kind: "extract", Target: "balance", Effect: "read", Output: "balance", OutputType: "money", Currency: "USD"},
			},
		}
		raw, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		p, err := workflow.Compile(raw)
		if err != nil {
			t.Fatal(err)
		}
		base := &testDesktop{observation: o}
		d := &focusCountingDesktop{testDesktop: base}
		run, err := StartRun(safetyContext(t), RunOptions{
			Mode:    ModeBackground,
			Program: p,
			Desktop: d,
			Session: Session{ID: "session", RunID: "run", Epoch: 1, Window: o.Window},
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := run.Wait(safetyContext(t))
		if err != nil {
			t.Fatalf("wait error: %v", err)
		}
		if base.acts != 0 {
			t.Fatalf("background mode dispatched physical click (%d acts), want 0", base.acts)
		}
		if d.focusCalls.Load() != 0 {
			t.Fatalf("background mode called Focus %d times, want 0", d.focusCalls.Load())
		}
		if res.State.Phase != workflow.Failed {
			t.Fatalf("got phase %s, want failed for unsupported physical click in background mode", res.State.Phase)
		}
	})
}

func TestRunnerRejectsInvalidMode(t *testing.T) {
	opts, _ := runFixture(t, false)
	opts.Mode = ExecutionMode("telepathy")
	if _, err := StartRun(safetyContext(t), opts); err == nil {
		t.Fatal("expected StartRun to reject invalid mode")
	}
}
