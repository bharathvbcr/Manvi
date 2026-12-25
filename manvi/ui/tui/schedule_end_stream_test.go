package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// streamingWakeUp is an app whose one tab is part way through a reply when a
// wake-up of another session finishes.
func streamingWakeUp(t *testing.T, kind ui.Kind, first string) *App {
	t.Helper()
	app := NewApp(Dark(), nil)
	app.Dispatch(ActionResize{W: 100, H: 40})
	app.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})
	sync := func(status string) {
		app.Dispatch(ActionDaemonSync{Sessions: []DaemonSessionSummary{{ScheduleID: "x", SessionID: "other", Prompt: "nightly", Status: status, RunAt: time.Now()}}})
	}
	app.Dispatch(ActionTurnStarted{SessionID: "S1"})
	app.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, At: time.Now(), Text: "go"}})
	sync("running")
	app.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: kind, At: time.Now(), Text: first}})
	sync("completed")
	if !strings.Contains(app.notice, "nightly") {
		t.Errorf("the end of the wake-up is not said at once: %q", app.notice)
	}
	return app
}

func wakeUpNotices(v *AgentView) int {
	if v == nil {
		return -1
	}
	n := 0
	for _, e := range v.Scroll.Entries() {
		if e.Event.Kind == ui.KindNotice && strings.Contains(e.text(), "nightly") {
			n++
		}
	}
	return n
}

func TestAWakeUpEndDoesNotCutAStreamingReply(t *testing.T) {
	for _, kind := range []ui.Kind{ui.KindText, ui.KindReasoning} {
		app := streamingWakeUp(t, kind, "Run this:\n\n```sh\nset -e\ncd build\n")
		app.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: kind, At: time.Now(), Text: "make\n```\n\nDone."}})
		v := app.Current()
		if v == nil {
			t.Fatal("no tab")
		}
		if n := wakeUpNotices(v); n != 0 {
			t.Errorf("%s: %d notices in the middle of the turn", kind, n)
		}
		app.Dispatch(ActionTurnEnded{SessionID: "S1"})
		const want = "Run this:\n\n```sh\nset -e\ncd build\nmake\n```\n\nDone."
		pieces := 0
		for _, e := range v.Scroll.Entries() {
			if e.Event.Kind == kind {
				pieces++
				if got := e.text(); got != want {
					t.Errorf("%s: entry = %q, want the whole of it", kind, got)
				}
			}
		}
		if pieces != 1 || wakeUpNotices(v) != 1 {
			t.Errorf("%s: %d pieces and %d notices after the turn, want one of each", kind, pieces, wakeUpNotices(v))
		}
	}
}

func TestAHeldWakeUpNoticeSurvivesAForceStopAndAClosedTab(t *testing.T) {
	app := streamingWakeUp(t, ui.KindText, "half a ")
	app.cancel()
	app.cancel()
	if n := wakeUpNotices(app.Current()); n != 1 {
		t.Errorf("%d notices after a force-stop", n)
	}

	app = streamingWakeUp(t, ui.KindText, "half a ")
	app.Dispatch(ActionSessionAdded{ID: "S2", Title: "session S2"})
	app.RemoveSession("S1")
	if v := app.Current(); v == nil || v.ID != "S2" || wakeUpNotices(v) != 1 {
		t.Error("closing the tab the notice was held on lost it")
	}
}
