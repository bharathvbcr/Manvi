package session

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSchedulePersistAcrossReopenAndClaim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	st1 := NewStore(dir)
	st1.Now = func() time.Time { return now }

	dueSched, err := st1.CreateSchedule(context.Background(), Schedule{
		SessionID: "sess-1",
		Prompt:    "summarize tests",
		RunAt:     now.Add(2 * time.Minute),
		WorkDir:   "/repo",
	})
	if err != nil {
		t.Fatalf("CreateSchedule(due): %v", err)
	}
	if dueSched.ID == "" || dueSched.Status != SchedulePending {
		t.Fatalf("unexpected created schedule: %+v", dueSched)
	}

	laterSched, err := st1.CreateSchedule(context.Background(), Schedule{
		SessionID: "sess-2",
		Prompt:    "continue refactor",
		RunAt:     now.Add(30 * time.Minute),
		WorkDir:   "/repo",
	})
	if err != nil {
		t.Fatalf("CreateSchedule(later): %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("Close store 1: %v", err)
	}

	// Reopen store to verify schedules survive TUI exit and daemon restart.
	st2 := NewStore(dir)
	st2.Now = func() time.Time { return now.Add(3 * time.Minute) }
	defer func() { _ = st2.Close() }()

	list, err := st2.ListSchedules(context.Background(), ScheduleFilter{})
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("got %d schedules, want 2", len(list))
	}
	if list[0].ID != dueSched.ID || list[1].ID != laterSched.ID {
		t.Fatalf("unexpected ordering: %+v", list)
	}

	// Claim at +3m: only dueSched should be claimed.
	claimed, err := st2.ClaimDueSchedules(context.Background(), now.Add(3*time.Minute), 10)
	if err != nil {
		t.Fatalf("ClaimDueSchedules: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != dueSched.ID || claimed[0].Status != ScheduleRunning {
		t.Fatalf("unexpected claimed schedules: %+v", claimed)
	}

	// Second claim at same time returns empty.
	claimed2, err := st2.ClaimDueSchedules(context.Background(), now.Add(3*time.Minute), 10)
	if err != nil {
		t.Fatalf("ClaimDueSchedules second: %v", err)
	}
	if len(claimed2) != 0 {
		t.Fatalf("expected 0 claimed on second pass, got %d", len(claimed2))
	}

	// Transition to approval_waiting and then recover on simulated restart.
	if _, err := st2.UpdateScheduleStatus(context.Background(), dueSched.ID, ScheduleApprovalWaiting, "", "appr-1"); err != nil {
		t.Fatalf("UpdateScheduleStatus: %v", err)
	}
	recovered, err := st2.RecoverInterruptedSchedules(context.Background())
	if err != nil {
		t.Fatalf("RecoverInterruptedSchedules: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("recovered = %d, want 1", recovered)
	}
	got, err := st2.GetSchedule(context.Background(), dueSched.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.Status != ScheduleFailed {
		t.Fatalf("status after recovery = %q, want failed", got.Status)
	}

	// Cancel pending schedule by prefix.
	cancelled, didCancel, err := st2.CancelSchedule(context.Background(), laterSched.ID[:10])
	if err != nil {
		t.Fatalf("CancelSchedule: %v", err)
	}
	if !didCancel || cancelled.Status != ScheduleCancelled {
		t.Fatalf("expected cancelled=true status=cancelled, got %v %q", didCancel, cancelled.Status)
	}

	// Missing schedule returns ErrScheduleNotFound.
	if _, err := st2.GetSchedule(context.Background(), "sched-nonexistent"); !errors.Is(err, ErrScheduleNotFound) {
		t.Fatalf("GetSchedule missing err = %v, want ErrScheduleNotFound", err)
	}
}

// The store pools one connection, so a transaction left open by a cancelled
// call would fail every later write.
func TestScheduleCancelledMidTransactionRollsBack(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	st := NewStore(t.TempDir())
	st.Now = func() time.Time { return now }
	defer func() { _ = st.Close() }()

	sched, err := st.CreateSchedule(context.Background(), Schedule{
		SessionID: "sess-1", Prompt: "p", RunAt: now.Add(time.Minute), WorkDir: "/repo",
	})
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	// UpdateScheduleStatus reads the clock after BEGIN IMMEDIATE.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st.Now = func() time.Time { cancel(); return now }
	if _, err := st.UpdateScheduleStatus(ctx, sched.ID, ScheduleRunning, "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled update: got %v, want context.Canceled", err)
	}

	st.Now = func() time.Time { return now }
	got, err := st.UpdateScheduleStatus(context.Background(), sched.ID, ScheduleRunning, "", "")
	if err != nil {
		t.Fatalf("update after a cancelled one: %v", err)
	}
	if got.Status != ScheduleRunning {
		t.Fatalf("status = %s, want %s", got.Status, ScheduleRunning)
	}
}

func TestSchedulePrunesTerminalRowsAndKeepsActive(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	st := NewStore(t.TempDir())
	st.maxTerminalSchedules = 3
	st.Now = func() time.Time { return now }
	defer func() { _ = st.Close() }()

	ctx := context.Background()
	mustCreate := func(id string) Schedule {
		t.Helper()
		sched, err := st.CreateSchedule(ctx, Schedule{
			ID:        id,
			SessionID: "sess-1",
			Prompt:    "p " + id,
			RunAt:     now.Add(time.Hour),
			WorkDir:   "/repo",
		})
		if err != nil {
			t.Fatalf("CreateSchedule(%s): %v", id, err)
		}
		return sched
	}

	// Create three active schedules in each non-terminal state.
	activePending := mustCreate("sched-active-pending")
	activeRunning := mustCreate("sched-active-running")
	activeApproval := mustCreate("sched-active-approval")
	if _, err := st.UpdateScheduleStatus(ctx, activeRunning.ID, ScheduleRunning, "", ""); err != nil {
		t.Fatalf("set running: %v", err)
	}
	if _, err := st.UpdateScheduleStatus(ctx, activeApproval.ID, ScheduleApprovalWaiting, "", "appr-1"); err != nil {
		t.Fatalf("set approval_waiting: %v", err)
	}

	// Create 4 schedules and finish them via UpdateScheduleStatus; cap is 3.
	termIDs := []string{"sched-term-1", "sched-term-2", "sched-term-3", "sched-term-4"}
	statuses := []ScheduleStatus{ScheduleCompleted, ScheduleFailed, ScheduleCompleted, ScheduleFailed}
	for i, id := range termIDs {
		mustCreate(id)
		now = now.Add(time.Minute)
		if _, err := st.UpdateScheduleStatus(ctx, id, statuses[i], "", ""); err != nil {
			t.Fatalf("UpdateScheduleStatus(%s): %v", id, err)
		}
	}

	idsInStore := func() map[string]ScheduleStatus {
		t.Helper()
		list, err := st.ListSchedules(ctx, ScheduleFilter{})
		if err != nil {
			t.Fatalf("ListSchedules: %v", err)
		}
		out := make(map[string]ScheduleStatus, len(list))
		for _, item := range list {
			out[item.ID] = item.Status
		}
		return out
	}

	got := idsInStore()
	if len(got) != 6 {
		t.Fatalf("after UpdateScheduleStatus: got %d rows (%v), want 6 (3 active + 3 terminal)", len(got), got)
	}
	for _, id := range []string{activePending.ID, activeRunning.ID, activeApproval.ID, "sched-term-2", "sched-term-3", "sched-term-4"} {
		if _, ok := got[id]; !ok {
			t.Fatalf("expected %s to remain, got %v", id, got)
		}
	}
	if _, ok := got["sched-term-1"]; ok {
		t.Fatalf("expected oldest terminal sched-term-1 to be pruned, got %v", got)
	}

	// Cancel a new schedule; CancelSchedule must also prune excess terminal rows.
	cancelSched := mustCreate("sched-term-5")
	now = now.Add(time.Minute)
	if _, didCancel, err := st.CancelSchedule(ctx, cancelSched.ID); err != nil || !didCancel {
		t.Fatalf("CancelSchedule: didCancel=%v err=%v", didCancel, err)
	}
	got = idsInStore()
	if len(got) != 6 {
		t.Fatalf("after CancelSchedule: got %d rows (%v), want 6", len(got), got)
	}
	if _, ok := got["sched-term-2"]; ok {
		t.Fatalf("expected sched-term-2 to be pruned after cancel, got %v", got)
	}
	if got[cancelSched.ID] != ScheduleCancelled {
		t.Fatalf("expected %s cancelled, got %v", cancelSched.ID, got)
	}

	// RecoverInterruptedSchedules turns running + approval_waiting into failed
	// and must prune older terminal rows while keeping pending untouched.
	now = now.Add(time.Minute)
	recovered, err := st.RecoverInterruptedSchedules(ctx)
	if err != nil {
		t.Fatalf("RecoverInterruptedSchedules: %v", err)
	}
	if recovered != 2 {
		t.Fatalf("recovered = %d, want 2", recovered)
	}
	got = idsInStore()
	if len(got) != 4 {
		t.Fatalf("after RecoverInterruptedSchedules: got %d rows (%v), want 4 (1 pending + 3 terminal)", len(got), got)
	}
	if got[activePending.ID] != SchedulePending {
		t.Fatalf("pending schedule was modified or pruned: %v", got)
	}
	for _, id := range []string{activeRunning.ID, activeApproval.ID, cancelSched.ID} {
		if _, ok := got[id]; !ok {
			t.Fatalf("expected newest terminal %s to remain after recovery, got %v", id, got)
		}
	}
}
