package serve

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	sessstore "github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// A turn that waits for its session gives its slot to other sessions, and takes
// one again before it goes on.
func TestScheduleRunnerTurnWaitingForItsSessionGivesUpItsSlot(t *testing.T) {
	t.Parallel()
	st := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = st.Close() })
	waiting, free, done := make(chan struct{}), make(chan struct{}), make(chan string, 2)
	runner, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: st, MaxWorkers: 1,
		Exec: func(ctx context.Context, sched sessstore.Schedule, _ ui.Approver) error {
			if sched.SessionID == "held" {
				slot := TurnSlotFrom(ctx)
				slot.Yield()
				close(waiting)
				<-free
				if err := slot.Resume(ctx); err != nil {
					return err
				}
			}
			done <- sched.SessionID
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	create := func(session string) {
		t.Helper()
		if _, werr := runner.Create(t.Context(), SessionScheduleCreateParams{SessionID: session, DelayMS: 1}); werr != nil {
			t.Fatal(werr)
		}
	}
	next := func(want string) {
		t.Helper()
		select {
		case got := <-done:
			if got != want {
				t.Fatalf("finished %q, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("session %q did not run", want)
		}
	}
	create("held")
	<-waiting
	create("idle")
	next("idle")
	close(free)
	next("held")
	runner.runWG.Wait()
	if n := len(runner.slots); n != 0 {
		t.Fatalf("%d slots still taken after every turn ended", n)
	}
}

// Outside a ScheduleRunner there is no slot, and nothing to do.
func TestTurnSlotOutsideARunnerDoesNothing(t *testing.T) {
	slot := TurnSlotFrom(t.Context())
	slot.Yield()
	if err := slot.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A queued run that stop_all could not cancel in the store is written later: no
// goroutine of its own would do it.
func TestStopAllReconcilesAQueuedRunItCouldNotCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := sessstore.NewStore(dir)
	t.Cleanup(func() { _ = st.Close() })
	started := make(chan string, 2)
	runner, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: st, MaxWorkers: 2,
		Exec: func(ctx context.Context, sched sessstore.Schedule, _ ui.Approver) error {
			started <- sched.ID
			<-ctx.Done()
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner.reconcileInterval = 20 * time.Millisecond
	if err := runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	ids := map[string]bool{}
	for range 2 {
		s, werr := runner.Create(t.Context(), SessionScheduleCreateParams{SessionID: "same", DelayMS: 1})
		if werr != nil {
			t.Fatal(werr)
		}
		ids[s.ID] = true
	}
	delete(ids, <-started)
	var queued string
	for id := range ids {
		queued = id
	}
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out: " + what)
			}
		}
	}
	wait("second run queued", func() bool {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		return runner.active[queued] != nil && runner.active[queued].queued
	})
	db := installFailCancelTrigger(t, dir)
	runner.StopAll(t.Context(), 5*time.Second)
	if _, err := db.ExecContext(t.Context(), `DROP TRIGGER fail_cancel`); err != nil {
		t.Fatal(err)
	}
	wait("queued run recorded as cancelled", func() bool {
		s, err := st.GetSchedule(t.Context(), queued)
		return err == nil && s.Status == sessstore.ScheduleCancelled
	})
}

func installFailCancelTrigger(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "sessions.sqlite")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER fail_cancel BEFORE UPDATE ON schedules
		WHEN NEW.status = 'cancelled' BEGIN SELECT RAISE(ABORT, 'simulated disk full'); END;`); err != nil {
		t.Fatal(err)
	}
	return db
}
