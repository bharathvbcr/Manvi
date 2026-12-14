package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func bufferLines(b *render.Buffer) string {
	r := b.Bounds()
	var out strings.Builder
	for y := range r.H {
		if y > 0 {
			out.WriteByte('\n')
		}
		for x := range r.W {
			out.WriteRune(b.Cell(x, y).R)
		}
	}
	return out.String()
}

func TestStepUsageReconcilesWithTurnUsageWithoutDoubleCounting(t *testing.T) {
	v := NewAgentView("S1", "session S1")
	v.Apply(ui.Event{Kind: ui.KindTurnStart, Text: "do work"})

	// Two parent steps complete live during the turn.
	v.Apply(ui.Event{Kind: ui.KindStepUsage, InputTokens: 100, OutputTokens: 20})
	if v.Status.InputTokens != 100 || v.Status.OutputTokens != 20 {
		t.Fatalf("after step 1 = %d/%d, want 100/20", v.Status.InputTokens, v.Status.OutputTokens)
	}
	v.Apply(ui.Event{Kind: ui.KindStepUsage, InputTokens: 200, OutputTokens: 30})
	if v.Status.InputTokens != 300 || v.Status.OutputTokens != 50 {
		t.Fatalf("after step 2 = %d/%d, want 300/50", v.Status.InputTokens, v.Status.OutputTokens)
	}

	// Sub-agent and no-response step.usage events must be ignored.
	v.Apply(ui.Event{Kind: ui.KindStepUsage, Agent: "child-1", InputTokens: 999, OutputTokens: 999})
	v.Apply(ui.Event{Kind: ui.KindStepUsage, NoResponse: true, InputTokens: 500, OutputTokens: 500})
	if v.Status.InputTokens != 300 || v.Status.OutputTokens != 50 {
		t.Fatalf("ignored step.usage mutated totals: got %d/%d, want 300/50", v.Status.InputTokens, v.Status.OutputTokens)
	}

	// KindTurnEnd is projected by loop.Run before harnessHost.Submit emits KindUsage;
	// it must not reset turnStepIn/turnStepOut prematurely.
	v.Apply(ui.Event{Kind: ui.KindTurnEnd})

	// Closing KindUsage includes 50 in / 10 out of delegated sub-agent spend.
	v.Apply(ui.Event{Kind: ui.KindUsage, InputTokens: 350, OutputTokens: 60})
	if v.Status.InputTokens != 350 || v.Status.OutputTokens != 60 {
		t.Fatalf("after turn.usage = %d/%d, want 350/60", v.Status.InputTokens, v.Status.OutputTokens)
	}
	// Only KindTurnStart and KindUsage should be in scrollback (zero rows for KindStepUsage).
	if v.Scroll.Len() != 2 {
		t.Fatalf("scrollback len = %d, want 2 (turn.start + turn.usage)", v.Scroll.Len())
	}
}

func TestInterruptedTurnWithoutKindUsageKeepsStepTotalsCleanly(t *testing.T) {
	v := NewAgentView("S1", "session S1")
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindTurnStart, Text: "first turn"})
	v.Apply(ui.Event{Kind: ui.KindStepUsage, InputTokens: 120, OutputTokens: 25})
	// Turn ends without emitting KindUsage (e.g., hard interruption).
	v.SetBusy(false, "")
	if v.Status.InputTokens != 120 || v.Status.OutputTokens != 25 {
		t.Fatalf("after interrupted turn = %d/%d, want 120/25", v.Status.InputTokens, v.Status.OutputTokens)
	}

	// Next turn emits KindUsage directly; it must add its full spend rather than
	// subtracting the prior interrupted turn's step tokens.
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindTurnStart, Text: "second turn"})
	v.Apply(ui.Event{Kind: ui.KindUsage, InputTokens: 80, OutputTokens: 15})
	if v.Status.InputTokens != 200 || v.Status.OutputTokens != 40 {
		t.Fatalf("after second turn = %d/%d, want 200/40", v.Status.InputTokens, v.Status.OutputTokens)
	}
}

func TestStepUsageDrivesLiveSparklineInStatusBar(t *testing.T) {
	th := Dark()
	th.Unicode = true
	a := NewApp(th, &stubHost{})
	a.Dispatch(ActionResize{W: 120, H: 40})
	v := a.AddSession("S1", "session S1")
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})

	// Tick 1: baseline 0.
	a.Dispatch(ActionTick{})
	// Step 1 produces output tokens.
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindStepUsage, InputTokens: 100, OutputTokens: 40},
	})
	a.Dispatch(ActionTick{})
	// Step 2 produces more output tokens.
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindStepUsage, InputTokens: 150, OutputTokens: 120},
	})
	a.Dispatch(ActionTick{})

	vals := a.series.Values()
	var positive int
	for _, sample := range vals {
		if sample < 0 {
			t.Fatalf("negative sparkline sample %v in %v", sample, vals)
		}
		if sample > 0 {
			positive++
		}
	}
	if positive < 2 {
		t.Fatalf("expected at least 2 positive sparkline samples, got %v", vals)
	}

	buf := render.NewBuffer(120, 1)
	DrawStatusBar(buf, buf.Bounds(), th, v.Status, 0, vals, false)
	bar := bufferLines(buf)
	// A non-flat sparkline with positive samples contains higher block elements (▂..█).
	if !strings.ContainsAny(bar, "▂▃▄▅▆▇█") {
		t.Errorf("status bar sparkline looks flat or missing: %q", bar)
	}
}

func TestKindLeaseSetsAndClearsTaskIDAcrossAllViews(t *testing.T) {
	th := Dark()
	a := NewApp(th, &stubHost{})
	a.Dispatch(ActionResize{W: 120, H: 40})
	v := a.AddSession("S1", "session S1")
	v.Inspector.Open = true
	v.Inspector.Tab = TabInfo

	// Acquire lease.
	v.Apply(ui.Event{Kind: ui.KindLease, TaskID: "TASK-42", Text: "checked out TASK-42"})
	if v.Status.TaskID != "TASK-42" {
		t.Fatalf("Status.TaskID = %q, want TASK-42", v.Status.TaskID)
	}

	renderAll := func() (statusBar, dashboard, switcher, inspector string) {
		sb := render.NewBuffer(120, 1)
		DrawStatusBar(sb, sb.Bounds(), th, v.Status, 0, nil, false)
		statusBar = bufferLines(sb)

		a.mode = ModeDashboard
		db := render.NewBuffer(120, 30)
		a.Draw(db)
		dashboard = bufferLines(db)
		a.mode = ModeSession

		ov := SessionsOverlay(a.views, 0)
		sw := render.NewBuffer(100, 15)
		ov.Draw(sw, sw.Bounds(), th)
		switcher = bufferLines(sw)

		ins := render.NewBuffer(50, 30)
		v.Inspector.Draw(ins, ins.Bounds(), th, v, false)
		inspector = bufferLines(ins)
		return
	}

	sb, db, sw, ins := renderAll()
	for name, out := range map[string]string{
		"status bar": sb, "dashboard": db, "switcher": sw, "inspector": ins,
	} {
		if !strings.Contains(out, "TASK-42") {
			t.Errorf("%s did not render TASK-42 after acquire:\n%s", name, out)
		}
	}

	// Release lease with empty TaskID.
	v.Apply(ui.Event{Kind: ui.KindLease, TaskID: "", Text: "released TASK-42"})
	if v.Status.TaskID != "" {
		t.Fatalf("Status.TaskID = %q after release, want empty", v.Status.TaskID)
	}

	sb, db, sw, ins = renderAll()
	// Strip the dashboard's Recent Transcript preview, which intentionally retains
	// the historical "# checked out TASK-42" / "# released TASK-42" transcript rows.
	dbHeader, _, _ := strings.Cut(db, "Recent Transcript")
	for name, out := range map[string]string{
		"status bar": sb, "dashboard header": dbHeader, "switcher": sw, "inspector": ins,
	} {
		if strings.Contains(out, "TASK-42") {
			t.Errorf("%s still rendered TASK-42 after release:\n%s", name, out)
		}
	}
}
