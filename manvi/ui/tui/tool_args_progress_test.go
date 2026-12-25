package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestWritingToolArgumentsIsNotAStalledThought(t *testing.T) {
	for _, before := range []ui.Kind{ui.KindReasoning, ui.KindText} {
		t.Run(string(before), func(t *testing.T) {
			now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
			a, _ := newTestApp()
			v := currentView(t, a)
			a.now = func() time.Time { return now }
			v.now = a.now
			v.SetBusy(true, "working")
			v.Apply(ui.Event{Kind: before, At: now, Text: "I will write the file now."})
			rows := len(v.Scroll.Entries())
			for range 46 {
				a.Dispatch(ActionToolArguments{SessionID: "S1", At: now, Tool: "write_file"})
				now = now.Add(time.Second)
			}
			a.Dispatch(ActionTick{})
			_, frame := renderAppText(a, 100, 24)
			title := a.TermStatus().Title
			for _, stale := range []string{"no response", "waiting on provider", "Thinking"} {
				if strings.Contains(frame, stale) {
					t.Errorf("the frame says %q while a call's arguments stream:\n%s", stale, frame)
				}
			}
			if !strings.Contains(frame, "Preparing write_file") || !strings.Contains(title, "preparing write_file") {
				t.Errorf("activity %q and title %q do not say what is arriving", v.activity(), title)
			}
			if got := len(v.Scroll.Entries()); got != rows {
				t.Errorf("%d transcript entries, want %d: the call is drawn when it is logged", got, rows)
			}
			v.Apply(ui.Event{Kind: ui.KindToolStart, At: now, Tool: "write_file"})
			if strings.Contains(v.activity(), "Preparing") || v.phase != "running write_file" {
				t.Errorf("once it runs: activity %q, phase %q", v.activity(), v.phase)
			}
			// It stopped arriving, and that is still said.
			a.Dispatch(ActionToolArguments{SessionID: "S1", At: now, Tool: "write_file"})
			now = now.Add(stallWarnSecs * time.Second)
			if got := a.TermStatus().Title; !strings.Contains(got, "no response") {
				t.Errorf("a stalled call says %q on the tab", got)
			}
		})
	}
}

func TestLateToolArgumentsLeaveAnIdleSessionAlone(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	a.Dispatch(ActionToolArguments{SessionID: "S1", At: time.Now(), Tool: "write_file"})
	a.Dispatch(ActionToolArguments{SessionID: "gone", At: time.Now(), Tool: "write_file"})
	if v.phase != "" || !v.lastActivity.IsZero() {
		t.Errorf("idle session took phase %q", v.phase)
	}
}

func TestToolArgumentsNameIsCleaned(t *testing.T) {
	act, ok := cleanAction(ActionToolArguments{Tool: "x\x1b[31m"}, func(s string) string { return ui.CleanText(nil, s) }).(ActionToolArguments)
	if !ok || strings.Contains(act.Tool, "\x1b") {
		t.Errorf("a tool name reached the tab with %q", act.Tool)
	}
}
