package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestTabDoesNotSayThinkingAfterRetryOrCancel(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindReasoning, At: time.Now(), Text: "partial"})
	v.Apply(ui.Event{Kind: ui.KindNotice, At: time.Now(), Text: "stream interrupted; retrying (1 of 3)", DiscardsPartial: true})
	if got := a.TermStatus().Title; !strings.Contains(got, phaseWorking) {
		t.Errorf("after retry: working row %q, tab %q", v.activity(), got)
	}
	v.Apply(ui.Event{Kind: ui.KindReasoning, At: time.Now(), Text: "again"})
	a.cancel()
	if got := a.TermStatus().Title; !strings.Contains(got, "cancelling") {
		t.Errorf("while cancelling: working row %q, tab %q", v.activity(), got)
	}
	v.lastActivity = time.Now().Add(-time.Minute)
	if got := a.TermStatus().Title; !strings.Contains(got, "no response") {
		t.Errorf("a cancel that stalled says %q on the tab", got)
	}
}

// A label may hold an argument, which does not belong on a tab.
func TestTabShowsNoOtherHostLabel(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.SetBusy(true, "running /secret/path")
	if got := a.TermStatus().Title; strings.Contains(got, "secret") {
		t.Errorf("the tab shows a host label: %q", got)
	}
}

func TestLateThoughtAfterForceStopIsNotLive(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindReasoning, At: time.Now(), Text: "partial"})
	a.cancel()
	a.cancel()
	stopped := len(v.Scroll.Entries())
	for _, piece := range []string{" late", " and", " later"} {
		v.Apply(ui.Event{Kind: ui.KindReasoning, At: time.Now(), Text: piece})
		if _, frame := renderAppText(a, 100, 24); v.Status.Busy || strings.Contains(frame, "Thinking…") || strings.Contains(frame, "Thinking...") {
			t.Fatalf("idle session shows a live thought:\n%s", frame)
		}
	}
	entries := v.Scroll.Entries()
	if len(entries) != stopped+1 || entries[stopped].text() != " late and later" {
		t.Errorf("%d entries after the stop, want the late pieces in one", len(entries)-stopped)
	}
	v.SetBusy(true, "working")
	v.Apply(ui.Event{Kind: ui.KindReasoning, At: time.Now(), Text: "the next turn"})
	if last := v.Scroll.Entries()[stopped+1]; !last.live {
		t.Error("a thought of the next turn is not live")
	}
}
