package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestActionLiveUsageUpdatesTokensAndSparklineWithoutDoubleCounting(t *testing.T) {
	a := NewApp(Dark(), nil)
	v := a.AddSession("S1", "session S1")

	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	if !v.Status.Busy {
		t.Fatal("expected session to be busy after ActionTurnStarted")
	}

	// Live updates during a busy turn increment totals and feed the sparkline.
	a.Dispatch(ActionLiveUsage{SessionID: "S1", InputTokens: 100, OutputTokens: 40})
	if v.Status.InputTokens != 100 || v.Status.OutputTokens != 40 {
		t.Fatalf("after first live usage: got %d in / %d out, want 100 / 40", v.Status.InputTokens, v.Status.OutputTokens)
	}
	a.Dispatch(ActionTick{})

	a.Dispatch(ActionLiveUsage{SessionID: "S1", InputTokens: 260, OutputTokens: 120})
	if v.Status.InputTokens != 260 || v.Status.OutputTokens != 120 {
		t.Fatalf("after second live usage: got %d in / %d out, want 260 / 120", v.Status.InputTokens, v.Status.OutputTokens)
	}
	a.Dispatch(ActionTick{})

	// Regressive or negative live usage must never decrease Status.OutputTokens
	// or push negative values into the sparkline series.
	a.Dispatch(ActionLiveUsage{SessionID: "S1", InputTokens: 50, OutputTokens: 10})
	a.Dispatch(ActionLiveUsage{SessionID: "S1", InputTokens: -5, OutputTokens: -10})
	if v.Status.InputTokens != 260 || v.Status.OutputTokens != 120 {
		t.Fatalf("regressive live usage decreased tokens: got %d in / %d out, want 260 / 120", v.Status.InputTokens, v.Status.OutputTokens)
	}

	a.Dispatch(ActionLiveUsage{SessionID: "S1", InputTokens: 400, OutputTokens: 250})
	a.Dispatch(ActionTick{})

	vals := a.series.Values()
	hasPositive := false
	minVal, maxVal := 0.0, 0.0
	for _, x := range vals {
		if x < 0 {
			t.Fatalf("series contains negative value %v: %v", x, vals)
		}
		if x > 0 {
			hasPositive = true
		}
		if x > maxVal {
			maxVal = x
		}
		if x < minVal {
			minVal = x
		}
	}
	if !hasPositive || maxVal <= minVal {
		t.Fatalf("expected non-flat positive sparkline samples, got %v", vals)
	}

	// Status bar renders a non-flat sparkline while Status.Busy is true.
	b := render.NewBuffer(120, 1)
	DrawStatusBar(b, render.Rect{X: 0, Y: 0, W: 120, H: 1}, Dark(), v.Status, 0, vals, true)
	bar := bufferString(b)
	if !strings.ContainsAny(bar, "▂▃▄▅▆▇█") {
		t.Fatalf("status bar missing elevated sparkline glyphs while busy: %q", bar)
	}

	// Authoritative KindUsage commits exact totals without double-counting.
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindUsage, InputTokens: 400, OutputTokens: 250},
	})
	a.Dispatch(ActionTurnEnded{SessionID: "S1"})
	if v.Status.InputTokens != 400 || v.Status.OutputTokens != 250 {
		t.Fatalf("after KindUsage + ActionTurnEnded: got %d in / %d out, want 400 / 250", v.Status.InputTokens, v.Status.OutputTokens)
	}

	// Turn 2: if ActionTurnEnded arrives without KindUsage, remaining live
	// spend is folded into committed totals.
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	a.Dispatch(ActionLiveUsage{SessionID: "S1", InputTokens: 80, OutputTokens: 30})
	if v.Status.InputTokens != 480 || v.Status.OutputTokens != 280 {
		t.Fatalf("during turn 2: got %d in / %d out, want 480 / 280", v.Status.InputTokens, v.Status.OutputTokens)
	}
	a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
	if v.Status.InputTokens != 480 || v.Status.OutputTokens != 280 {
		t.Fatalf("after turn 2 end without KindUsage: got %d in / %d out, want 480 / 280", v.Status.InputTokens, v.Status.OutputTokens)
	}
}

func TestKindLeaseAcquireAndReleaseUpdatesAllFourViews(t *testing.T) {
	th := Dark()
	a := NewApp(th, nil)
	v := a.AddSession("S1", "session S1")
	v.Inspector.Open = true
	v.Inspector.Tab = TabInfo

	renderAllFour := func() (bar, dash, overlay, insp string) {
		b1 := render.NewBuffer(120, 1)
		DrawStatusBar(b1, render.Rect{X: 0, Y: 0, W: 120, H: 1}, th, v.Status, 0, nil, false)
		bar = bufferString(b1)

		b2 := render.NewBuffer(120, 20)
		a.dashboard.Draw(b2, render.Rect{X: 0, Y: 0, W: 120, H: 20}, th, a.views, v.ID, 0, false)
		dash = bufferString(b2)

		ov := SessionsOverlay(a.views, 0)
		b3 := render.NewBuffer(100, 16)
		ov.Draw(b3, render.Rect{X: 0, Y: 0, W: 100, H: 16}, th)
		overlay = bufferString(b3)

		b4 := render.NewBuffer(50, 24)
		v.Inspector.Draw(b4, render.Rect{X: 0, Y: 0, W: 50, H: 24}, th, v, false)
		insp = bufferString(b4)
		return
	}

	dashboardLeaseLine := func(dash string) string {
		for _, line := range strings.Split(dash, "\n") {
			if strings.Contains(line, "session S1") {
				return line
			}
		}
		return ""
	}

	// Acquire lease -> TaskID appears in all four views.
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindLease, TaskID: "TASK-42", Text: "acquired lease on TASK-42"},
	})
	if v.Status.TaskID != "TASK-42" {
		t.Fatalf("Status.TaskID = %q, want TASK-42", v.Status.TaskID)
	}
	bar, dash, overlay, insp := renderAllFour()
	for name, out := range map[string]string{
		"statusbar": bar, "dashboard": dashboardLeaseLine(dash), "overlay": overlay, "inspector": insp,
	} {
		if !strings.Contains(out, "TASK-42") {
			t.Errorf("%s did not render acquired TaskID TASK-42:\n%s", name, out)
		}
	}

	// Release lease -> TaskID clears from all four views.
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindLease, TaskID: "", Text: "released lease on TASK-42"},
	})
	if v.Status.TaskID != "" {
		t.Fatalf("Status.TaskID = %q, want empty after release", v.Status.TaskID)
	}
	bar, dash, overlay, insp = renderAllFour()
	for name, out := range map[string]string{
		"statusbar": bar, "dashboard": dashboardLeaseLine(dash), "overlay": overlay, "inspector": insp,
	} {
		if strings.Contains(out, "TASK-42") {
			t.Errorf("%s still renders released TaskID TASK-42:\n%s", name, out)
		}
	}
}
