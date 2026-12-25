package tui

import (
	"strings"
	"testing"
	"time"
)

func TestAFailedWakeUpIsAnnouncedWithItsReason(t *testing.T) {
	app := NewApp(Dark(), nil)
	app.Dispatch(ActionResize{W: 120, H: 40})
	app.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})
	const why = "set MANVI_BUDGET_DAILY_USD"
	for _, st := range []string{"pending", "running", "failed"} {
		d := DaemonSessionSummary{ScheduleID: "sched-1", SessionID: "store-1", ViewID: "S1", Prompt: "nightly", Status: st, RunAt: time.Now()}
		if st == "failed" {
			d.LastError = why
		}
		app.Dispatch(ActionDaemonSync{Sessions: []DaemonSessionSummary{d}})
	}
	if !strings.Contains(app.notice, why) {
		t.Errorf("notice = %q, transcript entries = %d", app.notice, len(app.Current().Scroll.entries))
	}
	if d := SessionsOverlayWithDaemon(app.views, 0, app.daemonSessions).items[0].Detail; !strings.Contains(d, "failed") {
		t.Errorf("/sessions row = %q", d)
	}
}

// An old failure is not news at every start, and a cancellation is the
// operator's own act: neither is announced. A finished wake-up is.
func TestOnlyAWatchedEndIsAnnounced(t *testing.T) {
	sync := func(app *App, status string) {
		app.Dispatch(ActionDaemonSync{Sessions: []DaemonSessionSummary{{
			ScheduleID: "sched-1", SessionID: "store-1", ViewID: "S1", Prompt: "nightly", Status: status, LastError: "boom",
		}}})
	}
	for _, tc := range []struct {
		name   string
		states []string
		want   string
	}{
		{"failed before this run", []string{"failed", "failed"}, ""},
		{"cancelled", []string{"pending", "cancelled"}, ""},
		{"finished", []string{"running", "completed"}, "finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := NewApp(Dark(), nil)
			app.Dispatch(ActionResize{W: 120, H: 40})
			app.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})
			for _, st := range tc.states {
				sync(app, st)
			}
			if tc.want == "" && app.notice != "" || !strings.Contains(app.notice, tc.want) {
				t.Errorf("notice = %q, want %q", app.notice, tc.want)
			}
		})
	}
}

// With no daemon there is no countdown to show: nothing is going to fire.
func TestADaemonThatIsDownShowsNoCountdown(t *testing.T) {
	app := NewApp(Dark(), nil)
	app.Dispatch(ActionResize{W: 120, H: 40})
	app.Dispatch(ActionSessionAdded{ID: "S1", Title: "session S1"})
	app.Dispatch(ActionDaemonSync{DaemonDown: true, Sessions: []DaemonSessionSummary{
		{ScheduleID: "sched-1", SessionID: "store-1", ViewID: "S1", Status: "pending", RunAt: time.Now().Add(3 * time.Minute)},
		{ScheduleID: "sched-2", SessionID: "store-2", Status: "pending", RunAt: time.Now().Add(3 * time.Minute)},
	}})
	v := app.Current()
	if v == nil {
		t.Fatal("no view")
	}
	if got := formatScheduleStatus(v.Status); got != "sched: daemon off" {
		t.Errorf("status = %q", got)
	}
	for i, it := range SessionsOverlayWithDaemon(app.views, 0, app.daemonSessions).items {
		if !strings.Contains(it.Detail, "daemon off") {
			t.Errorf("/sessions row %d = %q", i, it.Detail)
		}
	}
}

// The prompt and error of a wake-up come out of the store and quote providers
// and commands, so they are cleaned like every other text that is drawn.
func TestDaemonSyncTextIsCleaned(t *testing.T) {
	const secret = "sk-ant-schedule-secret-0123456789" //nolint:gosec // a fake key; the test asserts it is not drawn
	in := ActionDaemonSync{Sessions: []DaemonSessionSummary{{Prompt: "p " + secret, LastError: "e " + secret}}}
	out, ok := cleanAction(in, func(s string) string { return strings.ReplaceAll(s, secret, "***") }).(ActionDaemonSync)
	if !ok || len(out.Sessions) != 1 {
		t.Fatalf("cleanAction returned %#v", out)
	}
	if s := out.Sessions[0]; s.Prompt != "p ***" || s.LastError != "e ***" {
		t.Errorf("drawn text still carries the credential: %+v", s)
	}
}
