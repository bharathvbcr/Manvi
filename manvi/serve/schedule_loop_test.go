package serve

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	sessstore "github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func startCountedScheduler(t *testing.T, store *sessstore.Store, now time.Time) (*atomic.Int64, chan string) {
	t.Helper()
	var ticks atomic.Int64
	ran := make(chan string, 1)
	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: store,
		Now: func() time.Time {
			ticks.Add(1)
			return now
		},
		Exec: func(_ context.Context, sc sessstore.Schedule, _ ui.Approver) error {
			ran <- sc.ID
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return &ticks, ran
}

// A whole-second run_at sorted after a fractional "now" of the same second, so
// the claim missed a schedule the timer saw as due and the loop spun.
func TestSchedulerClaimsAWholeSecondWithinThatSecond(t *testing.T) {
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	created, err := store.CreateSchedule(t.Context(), sessstore.Schedule{SessionID: "s", Prompt: "p", RunAt: at})
	if err != nil {
		t.Fatal(err)
	}
	ticks, ran := startCountedScheduler(t, store, at.Add(500*time.Millisecond))
	select {
	case got := <-ran:
		if got != created.ID {
			t.Fatalf("ran %q, want %q", got, created.ID)
		}
	case <-time.After(2 * time.Second):
		t.Errorf("a due schedule was never claimed")
	}
	time.Sleep(200 * time.Millisecond)
	if n := ticks.Load(); n > 10 {
		t.Errorf("the dispatch loop read the clock %d times; it is spinning", n)
	}
}

// Whatever makes a due row unclaimable, the loop must wait between attempts.
func TestSchedulerBacksOffFromADueScheduleItCannotClaim(t *testing.T) {
	dir := t.TempDir()
	store := sessstore.NewStore(dir)
	t.Cleanup(func() { _ = store.Close() })
	created, err := store.CreateSchedule(t.Context(), sessstore.Schedule{SessionID: "s", Prompt: "p", RunAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "sessions.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// Unparsable reads as "due"; sorting after every digit keeps it unclaimable.
	if _, err := db.Exec("UPDATE schedules SET run_at = 'not-a-time' WHERE id = ?", created.ID); err != nil {
		t.Fatal(err)
	}
	ticks, _ := startCountedScheduler(t, store, time.Now())
	time.Sleep(300 * time.Millisecond)
	if n := ticks.Load(); n > 10 {
		t.Errorf("the dispatch loop read the clock %d times in 300ms; it is spinning", n)
	}
}
