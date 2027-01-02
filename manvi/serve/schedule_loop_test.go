package serve

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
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

func TestSchedulerWakesOnExternalSQLiteWriteWhileIdle(t *testing.T) {
	t.Parallel()
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	ran := make(chan string, 1)
	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: store,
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

	// Give the idle dispatch loop time to settle with zero pending schedules.
	time.Sleep(100 * time.Millisecond)

	// Simulate an external TUI fallback write directly to sessions.sqlite without RPC.
	created, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
		SessionID: "sess-external",
		Prompt:    "run from sqlite fallback",
		RunAt:     time.Now().UTC().Add(-time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-ran:
		if got != created.ID {
			t.Fatalf("ran %q, want %q", got, created.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("idle ScheduleRunner did not wake within 2s after external SQLite write")
	}
}

func TestSchedulerBoundsOverdueBurstToWorkerPool(t *testing.T) {
	t.Parallel()
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	const total = 10
	const expectedCap = 4
	past := time.Now().UTC().Add(-time.Minute)
	for i := range total {
		if _, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
			SessionID: fmt.Sprintf("sess-burst-%d", i),
			Prompt:    "overdue work",
			RunAt:     past.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatal(err)
		}
	}

	var active atomic.Int32
	var peak atomic.Int32
	var finished atomic.Int32
	allDone := make(chan struct{})

	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: store,
		Exec: func(_ context.Context, _ sessstore.Schedule, _ ui.Approver) error {
			cur := active.Add(1)
			for {
				prev := peak.Load()
				if cur <= prev || peak.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(60 * time.Millisecond)
			active.Add(-1)
			if finished.Add(1) == total {
				close(allDone)
			}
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

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d overdue schedules (finished=%d)", total, finished.Load())
	}
	if got := peak.Load(); got > expectedCap {
		t.Fatalf("peak concurrent executing turns = %d, want <= %d", got, expectedCap)
	}
}

func TestSchedulerReleasesSlotWhileParkedOnApprovalAndReacquiresOnResume(t *testing.T) {
	t.Parallel()
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	const workerCap = 4
	past := time.Now().UTC().Add(-time.Minute)

	// 4 schedules that park on approval (filling all worker slots).
	for i := range workerCap {
		if _, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
			SessionID: fmt.Sprintf("sess-park-%d", i),
			Prompt:    "park",
			RunAt:     past.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatal(err)
		}
	}

	var active atomic.Int32
	var peak atomic.Int32
	recordActive := func() {
		cur := active.Add(1)
		for {
			prev := peak.Load()
			if cur <= prev || peak.CompareAndSwap(prev, cur) {
				break
			}
		}
	}

	blockersStarted := make(chan struct{}, workerCap)
	releaseBlockers := make(chan struct{})
	resumed := make(chan string, workerCap)
	var doneWG sync.WaitGroup
	doneWG.Add(workerCap * 2)

	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store: store,
		Exec: func(ctx context.Context, sc sessstore.Schedule, approver ui.Approver) error {
			defer doneWG.Done()
			recordActive()
			defer active.Add(-1)

			switch sc.Prompt {
			case "park":
				active.Add(-1)
				dec, askErr := approver.Approve(ctx, ui.Request{
					ID:     "appr-" + sc.SessionID,
					Rule:   "command.shell",
					Reason: "needs operator",
				})
				recordActive()
				if askErr != nil {
					return askErr
				}
				if !dec.Allow {
					return fmt.Errorf("unexpected deny: %s", dec.Reason)
				}
				resumed <- sc.SessionID
				time.Sleep(30 * time.Millisecond)
				return nil
			case "block":
				blockersStarted <- struct{}{}
				select {
				case <-releaseBlockers:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			default:
				return nil
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })

	// Wait for all 4 approval-gated turns to park.
	deadline := time.Now().Add(3 * time.Second)
	for len(r.ListApprovals("")) < workerCap {
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d approvals parked", len(r.ListApprovals("")), workerCap)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Now enqueue 4 blocking turns via Create: they must claim and run while
	// all 4 approvals are parked (proving parked approvals released their slots).
	for i := range workerCap {
		if _, werr := r.Create(t.Context(), SessionScheduleCreateParams{
			SessionID: fmt.Sprintf("sess-block-%d", i),
			Prompt:    "block",
			RunAt:     past.Add(time.Duration(workerCap+i) * time.Millisecond).Format(time.RFC3339Nano),
		}); werr != nil {
			t.Fatalf("Create blocker %d: %v", i, werr)
		}
	}
	for i := range workerCap {
		select {
		case <-blockersStarted:
		case <-time.After(2 * time.Second):
			t.Fatalf("blocker %d did not start while %d approvals were parked", i, workerCap)
		}
	}

	// Decide all 4 parked approvals while all 4 execution slots are occupied by blockers.
	// Resumed approvals must wait to reacquire a slot rather than exceeding workerCap.
	for i := range workerCap {
		if _, derr := r.DecideApproval(SessionApprovalsDecideParams{
			ApprovalID: fmt.Sprintf("appr-sess-park-%d", i),
			Allow:      true,
		}); derr != nil {
			t.Fatalf("DecideApproval %d: %v", i, derr)
		}
	}

	select {
	case sid := <-resumed:
		t.Fatalf("resumed approval %q bypassed worker pool cap while all %d slots were busy", sid, workerCap)
	case <-time.After(150 * time.Millisecond):
	}

	// Release blockers so resumed approvals can reacquire slots and finish.
	close(releaseBlockers)

	doneCh := make(chan struct{})
	go func() {
		doneWG.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for resumed approvals to complete")
	}

	if got := peak.Load(); got > workerCap {
		t.Fatalf("peak concurrent executing turns = %d, want <= %d", got, workerCap)
	}
}

func TestSchedulerSerializesSameSession(t *testing.T) {
	t.Parallel()
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	const sameCount = 5
	past := time.Now().UTC().Add(-time.Minute)
	for i := range sameCount {
		if _, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
			SessionID: "sess-shared",
			Prompt:    fmt.Sprintf("turn-%d", i),
			RunAt:     past.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
		SessionID: "sess-other",
		Prompt:    "other",
		RunAt:     past.Add(10 * time.Millisecond),
	}); err != nil {
		t.Fatal(err)
	}

	var sharedActive atomic.Int32
	var sharedPeak atomic.Int32
	var sharedDone atomic.Int32
	otherRan := make(chan struct{}, 1)
	allSharedDone := make(chan struct{})

	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store:      store,
		MaxWorkers: 4,
		Exec: func(_ context.Context, sc sessstore.Schedule, _ ui.Approver) error {
			if sc.SessionID == "sess-other" {
				otherRan <- struct{}{}
				return nil
			}
			cur := sharedActive.Add(1)
			for {
				prev := sharedPeak.Load()
				if cur <= prev || sharedPeak.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond)
			sharedActive.Add(-1)
			if sharedDone.Add(1) == sameCount {
				close(allSharedDone)
			}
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

	select {
	case <-otherRan:
	case <-time.After(2 * time.Second):
		t.Fatal("other session was starved by serialized same-session schedules")
	}
	select {
	case <-allSharedDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for serialized session runs (done=%d)", sharedDone.Load())
	}
	if got := sharedPeak.Load(); got != 1 {
		t.Fatalf("peak concurrent runs for same session_id = %d, want 1", got)
	}
}

func TestSchedulerCloseUnblocksWaitingApprovalReacquire(t *testing.T) {
	t.Parallel()
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	past := time.Now().UTC().Add(-time.Minute)
	if _, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
		SessionID: "sess-park",
		Prompt:    "park",
		RunAt:     past,
	}); err != nil {
		t.Fatal(err)
	}

	blockerRunning := make(chan struct{}, 1)
	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store:      store,
		MaxWorkers: 1,
		Exec: func(ctx context.Context, sc sessstore.Schedule, approver ui.Approver) error {
			if sc.Prompt == "park" {
				_, _ = approver.Approve(ctx, ui.Request{
					ID:   "appr-close-test",
					Rule: "command.shell",
				})
				return ctx.Err()
			}
			blockerRunning <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for len(r.ListApprovals("")) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("approval never parked")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Occupy the single worker slot with a blocking turn.
	if _, werr := r.Create(t.Context(), SessionScheduleCreateParams{
		SessionID: "sess-blocker",
		Prompt:    "block",
		RunAt:     past.Add(time.Millisecond).Format(time.RFC3339Nano),
	}); werr != nil {
		t.Fatalf("Create blocker: %v", werr)
	}
	select {
	case <-blockerRunning:
	case <-time.After(2 * time.Second):
		t.Fatal("blocker never started")
	}

	// Decide the parked approval so it blocks in acquireSlot waiting for the single slot.
	if _, derr := r.DecideApproval(SessionApprovalsDecideParams{
		ApprovalID: "appr-close-test",
		Allow:      true,
	}); derr != nil {
		t.Fatalf("DecideApproval: %v", derr)
	}
	time.Sleep(30 * time.Millisecond)

	// Close must unblock the waiting approval reacquire and return promptly.
	closed := make(chan struct{})
	go func() {
		_ = r.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() hung while a turn was waiting to reacquire an execution slot")
	}
}

func TestSchedulerCapsParkedApprovalsFailClosed(t *testing.T) {
	t.Parallel()
	store := sessstore.NewStore(t.TempDir())
	t.Cleanup(func() { _ = store.Close() })

	past := time.Now().UTC().Add(-time.Minute)
	for i := range 3 {
		if _, err := store.CreateSchedule(t.Context(), sessstore.Schedule{
			SessionID: fmt.Sprintf("sess-cap-%d", i),
			Prompt:    "park",
			RunAt:     past.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatal(err)
		}
	}

	denied := make(chan ui.Decision, 3)
	r, err := NewScheduleRunner(ScheduleRunnerConfig{
		Store:              store,
		MaxWorkers:         2,
		MaxParkedApprovals: 2,
		Exec: func(ctx context.Context, sc sessstore.Schedule, approver ui.Approver) error {
			dec, askErr := approver.Approve(ctx, ui.Request{
				ID:   "appr-" + sc.SessionID,
				Rule: "command.shell",
			})
			if askErr != nil {
				return askErr
			}
			if !dec.Allow {
				denied <- dec
			}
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

	select {
	case dec := <-denied:
		if dec.Allow {
			t.Fatalf("expected fail-closed denial over parked approval cap, got %+v", dec)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("3rd approval did not fail closed when MaxParkedApprovals=2 was reached")
	}
	if got := len(r.ListApprovals("")); got != 2 {
		t.Fatalf("parked approvals = %d, want 2", got)
	}
}
