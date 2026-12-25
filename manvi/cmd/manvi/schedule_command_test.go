package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestScheduleListSaysWhyAWakeUpFailed(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	sc := rig.schedule(t, "nightly")
	if _, err := rig.store.UpdateScheduleStatus(t.Context(), sc.ID, session.ScheduleFailed, "scheduled wake-up not run: set MANVI_BUDGET_DAILY_USD", ""); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: rig.host, sessionID: "S1", out: &out}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "MANVI_BUDGET_DAILY_USD") {
		t.Errorf("no failure reason:\n%s", out.String())
	}
}

func TestScheduleInAFreshSessionCanWake(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	var out bytes.Buffer
	_, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: rig.host, sessionID: "S1", out: &out}, []string{"10m", "run", "tests"})
	if err != nil {
		return // an up-front refusal is also acceptable
	}
	all, _ := rig.store.ListSchedules(t.Context(), session.ScheduleFilter{})
	for _, sc := range all {
		if err := rig.wake(t, sc); err != nil {
			t.Errorf("/schedule said %q, but the wake-up fails: %v", strings.SplitN(out.String(), " (", 2)[0], err)
		}
	}
}

func TestScheduleListSaysAPendingOneWillNotFireWithNoDaemon(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone) // its daemon socket is absent
	sc := rig.schedule(t, "nightly")
	if _, err := rig.store.CreateSchedule(t.Context(), session.Schedule{SessionID: sc.SessionID, Prompt: "missed one", RunAt: time.Now().Add(-9 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: rig.host, sessionID: "S1", out: &out}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not running") {
		t.Errorf("daemon is down and an overdue wake-up is listed as plain pending:\n%s", out.String())
	}
}

func TestScheduleAcceptsOrdinaryTimes(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	rig.schedule(t, "seed")
	for _, line := range []string{"2099-01-02 09:00 run tests", "1d run tests", "5pm run tests", "in 10m run tests"} {
		var out bytes.Buffer
		if _, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: rig.host, sessionID: "S1", out: &out}, strings.Fields(line)); err != nil {
			t.Errorf("/schedule %s: %v", line, err)
		} else if !strings.Contains(out.String(), "prompt:  run tests\n") {
			t.Errorf("/schedule %s: %s", line, out.String())
		}
	}
}

// A wake-up adds to the stored session, and the open tab still has the old log.
// Scheduling again must take the new turn in rather than refuse over it.
func TestScheduleAgainAfterAWakeUp(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	if err := rig.wake(t, rig.schedule(t, "first")); err != nil {
		t.Fatal(err)
	}
	if err := rig.wake(t, rig.schedule(t, "second")); err != nil {
		t.Fatal(err)
	}
}

// A save that fails leaves nothing for the wake-up to load, so nothing is
// scheduled.
func TestScheduleFailsWhenTheSessionCannotBeSaved(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	rig.schedule(t, "seed")
	rig.host.saveSession = func(*session.Store, string, *session.Log) (session.SaveReport, error) {
		return session.SaveReport{}, errors.New("disk full")
	}
	var out bytes.Buffer
	_, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: rig.host, sessionID: "S1", out: &out}, []string{"10m", "lost"})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("err = %v, output %q", err, out.String())
	}
	all, err := rig.store.ListSchedules(t.Context(), session.ScheduleFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 {
		t.Errorf("%d schedules stored, want only the seed", len(all))
	}
}

func TestScheduleHelpAndRefusals(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	rig.schedule(t, "seed")
	run := func(line string) (string, error) {
		var out bytes.Buffer
		_, err := handleScheduleSlashCommand(t.Context(), commandEnv{host: rig.host, sessionID: "S1", out: &out}, strings.Fields(line))
		return out.String(), err
	}
	if out, err := run("help"); err != nil || !strings.Contains(out, "usage: /schedule") {
		t.Errorf("/schedule help = %q, %v", out, err)
	}
	for _, line := range []string{"in", "at", "0d run", "-1d run", "99999999d run", "2099-01-02 run tests", "2001-01-02 09:00 run", "in the morning"} {
		if out, err := run(line); err == nil {
			t.Errorf("/schedule %s was accepted: %s", line, out)
		}
	}
}

// A clock time or a date in the hour the clocks skip is just past the jump, not
// the hour before it and not a day late.
func TestScheduleTimeInTheSkippedHourMovesPastIt(t *testing.T) {
	at := func(zone string, y int, mo time.Month, d, h, m int) time.Time {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		return time.Date(y, mo, d, h, m, 0, 0, loc)
	}
	const ny, santiago = "America/New_York", "America/Santiago"
	for _, tc := range []struct {
		when      string
		now, want time.Time
	}{
		{"02:30", at(ny, 2026, 3, 8, 1, 45), at(ny, 2026, 3, 8, 3, 30)},
		{"2:30am", at(ny, 2026, 3, 8, 1, 45), at(ny, 2026, 3, 8, 3, 30)},
		{"2026-03-08 02:30", at(ny, 2026, 3, 8, 1, 45), at(ny, 2026, 3, 8, 3, 30)},
		{"02:30", at(ny, 2026, 3, 7, 12, 0), at(ny, 2026, 3, 8, 3, 30)},
		{"02:30", at(ny, 2026, 3, 8, 3, 45), at(ny, 2026, 3, 9, 2, 30)},
		// Clocks that jump at midnight skip into the next day.
		{"00:30", at(santiago, 2026, 9, 5, 12, 0), at(santiago, 2026, 9, 6, 1, 30)},
		{"14:30", at(ny, 2026, 3, 8, 15, 0), at(ny, 2026, 3, 9, 14, 30)},
		{"14:30", at(ny, 2026, 12, 31, 15, 0), at(ny, 2027, 1, 1, 14, 30)},
	} {
		got, err := parseScheduleWhen(tc.when, tc.now)
		if err != nil || !got.Equal(tc.want) {
			t.Errorf("%s at %v = %v, %v; want %v", tc.when, tc.now, got, err, tc.want)
		}
	}
}
