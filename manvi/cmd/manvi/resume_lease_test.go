package main

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// A resumed session replays the lease history its log recorded, but a lease
// belongs to the process that checked it out: the resumed registry holds
// nothing. An acquisition the earlier run never released must not leave the
// views naming a task this session does not hold.
func TestResumedLeaseReplaySettlesOnTheLeaseThisSessionHolds(t *testing.T) {
	recorded := func(t *testing.T, entries ...session.LeaseChangedData) []session.Event {
		t.Helper()
		log := session.NewLog()
		for _, d := range entries {
			if _, err := log.Append(session.LeaseChanged, d); err != nil {
				t.Fatal(err)
			}
		}
		return log.Events()
	}
	for _, tc := range []struct {
		name    string
		history []session.LeaseChangedData
		held    string
		want    string
	}{
		{
			name:    "an unreleased acquisition from the earlier run is not shown as held",
			history: []session.LeaseChangedData{{TaskID: "TASK-7", Action: "acquired"}},
			want:    "",
		},
		{
			name: "a released lease stays cleared",
			history: []session.LeaseChangedData{
				{TaskID: "TASK-7", Action: "acquired"},
				{TaskID: "TASK-7", Action: "released"},
			},
			want: "",
		},
		{
			name:    "a lease this session does hold is shown",
			history: []session.LeaseChangedData{{TaskID: "TASK-7", Action: "acquired"}},
			held:    "TASK-7",
			want:    "TASK-7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := tui.NewAgentView("S1", "session S1")
			var leases []ui.Event
			replayResumedLeases(ui.SinkFunc(func(ev ui.Event) {
				if ev.Kind == ui.KindLease {
					leases = append(leases, ev)
				}
				view.Apply(ev)
			}), recorded(t, tc.history...), tc.held)

			if view.Status.TaskID != tc.want {
				t.Fatalf("after replay the view shows task %q, want %q (lease events: %+v)",
					view.Status.TaskID, tc.want, leases)
			}
			if len(leases) == 0 {
				t.Fatal("the recorded lease history was not replayed")
			}
		})
	}
}
