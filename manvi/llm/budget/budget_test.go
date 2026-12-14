package budget

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func testLedger(t *testing.T, limit int64) *Ledger {
	t.Helper()
	l, err := Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), limit)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func snapshot(t *testing.T, l *Ledger) Snapshot {
	t.Helper()
	s, err := l.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func accepted(t *testing.T, l *Ledger, amount int64) uint64 {
	t.Helper()
	id, err := l.reserve(context.Background(), "m", amount)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptAccepted}, false); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestUnknownAndRejectedRetainReservations(t *testing.T) {
	l := testLedger(t, 400)
	ctx := context.Background()
	first, err := l.reserve(ctx, "m", 200)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.transportResult(context.Background(), first, transport.AttemptResult{State: transport.AttemptUnknown}, false); err != nil {
		t.Fatal(err)
	}
	second, err := l.reserve(ctx, "m", 200)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.transportResult(context.Background(), second, transport.AttemptResult{State: transport.AttemptRejected, Status: 503}, false); err != nil {
		t.Fatal(err)
	}
	if _, err = l.reserve(ctx, "m", 1); !errors.Is(err, ErrExhausted) {
		t.Fatalf("unknown charges must exhaust conservative reservations, got %v", err)
	}
	s := snapshot(t, l)
	if s.RetainedNanoUSD != 400 || s.RetainedAttempts != 2 || len(s.InFlight) != 0 {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestProvenNoSendRefundsAndUsageSettles(t *testing.T) {
	l := testLedger(t, 400)
	id, err := l.reserve(context.Background(), "m", 200)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptNotSent}, false); err != nil {
		t.Fatal(err)
	}
	if s := snapshot(t, l); s.CommittedNanoUSD() != 0 || len(s.InFlight) != 0 {
		t.Fatalf("not-sent attempt kept its reservation: %+v", s)
	}
	id = accepted(t, l, 200)
	if err = l.settle(context.Background(), id, 24); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if s.SpentNanoUSD != 24 || s.Settled != 1 || s.CommittedNanoUSD() != 24 || s.Overruns != 0 {
		t.Fatalf("wrong charges %+v", s)
	}
}

func TestOverrunIsRecordedInFull(t *testing.T) {
	l := testLedger(t, 400)
	id := accepted(t, l, 10)
	if err := l.settle(context.Background(), id, 50); err != nil {
		t.Fatal(err)
	}
	if s := snapshot(t, l); s.SpentNanoUSD != 50 || s.Overruns != 1 {
		t.Fatalf("an overrun must be charged in full and counted: %+v", s)
	}
}

func TestCancelledReserveRecordsNothing(t *testing.T) {
	l := testLedger(t, 400)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.reserve(ctx, "m", 1); err == nil {
		t.Fatal("cancelled attempt admitted")
	}
	if s := snapshot(t, l); len(s.InFlight) != 0 || s.NextID != 1 {
		t.Fatalf("cancelled attempt recorded: %+v", s)
	}
}

// The reads a caller makes — opening the ledger, reporting it, reading the
// headroom, reconciling it — wait on the same lock as a reservation, and they
// are the caller's to cancel. Before they took a context they waited out the
// whole lockWait, thirty seconds, whatever the caller had given up on.
func TestACancelledCallerStopsWaitingForTheLedgerLock(t *testing.T) {
	l := testLedger(t, 400)
	unlock, err := lockFile(context.Background(), l.path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for name, read := range map[string]func(context.Context) error{
		"open":      func(ctx context.Context) error { _, err := Open(ctx, l.path, 400); return err },
		"snapshot":  func(ctx context.Context) error { _, err := l.Snapshot(ctx); return err },
		"inspect":   func(ctx context.Context) error { _, err := Inspect(ctx, l.path); return err },
		"headroom":  func(ctx context.Context) error { _, err := l.Headroom(ctx); return err },
		"reconcile": func(ctx context.Context) error { _, err := ReconcileAt(ctx, l.path); return err },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := read(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want the caller's deadline", err)
			}
			if waited := time.Since(start); waited > 5*time.Second {
				t.Fatalf("waited %s for a caller that gave up after 50ms", waited)
			}
		})
	}
}

func TestCancellationWhileWaitingForTheLockDoesNotReserve(t *testing.T) {
	l := testLedger(t, 400)
	unlock, err := lockFile(context.Background(), l.path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() { _, err := l.reserve(ctx, "m", 1); returned <- err }()
	cancel()
	err = <-returned
	unlock()
	if err == nil {
		t.Fatal("cancelled waiter reserved an attempt")
	}
	if s := snapshot(t, l); len(s.InFlight) != 0 {
		t.Fatalf("cancelled waiter changed the ledger: %+v", s)
	}
}

func TestReservationsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	l, err := Open(context.Background(), path, 200)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = l.reserve(context.Background(), "m", 200); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(context.Background(), path, 200)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.reserve(context.Background(), "m", 1); !errors.Is(err, ErrExhausted) {
		t.Fatalf("restart erased an unresolved reservation: %v", err)
	}
}

func TestHandlesSharingOneFileCannotOverspend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	var handles []*Ledger
	for range 4 {
		l, err := Open(context.Background(), path, 100)
		if err != nil {
			t.Fatal(err)
		}
		handles = append(handles, l)
	}
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := handles[i%len(handles)].reserve(context.Background(), "m", 5); err == nil {
				admitted.Add(1)
			} else if !errors.Is(err, ErrExhausted) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if admitted.Load() != 20 {
		t.Fatalf("admitted %d reservations of 5 under a limit of 100, want exactly 20", admitted.Load())
	}
}

// TestProcessesSharingOneFileCannotOverspend runs the same race across real
// processes, which is the case the per-operation file lock exists for.
func TestProcessesSharingOneFileCannotOverspend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	const workers, each = 4, 15
	var cmds []*exec.Cmd
	for range workers {
		// #nosec G204 G702 -- re-execs this test binary as the ledger helper; the environment selects the role.
		cmd := exec.CommandContext(t.Context(), os.Args[0])
		cmd.Env = append(os.Environ(), "BUDGET_HELPER_LEDGER="+path, "BUDGET_HELPER_COUNT="+strconv.Itoa(each))
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, cmd)
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Inspect(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	// A worker that finishes first has exited by the time a later one reserves,
	// so some of its attempts are reclaimed from in flight into retained. Either
	// way they are committed against the limit, which is the invariant here.
	if got, attempts := s.CommittedNanoUSD(), int64(len(s.InFlight))+s.RetainedAttempts; got != 50 || attempts != 50 || s.SpentNanoUSD != 0 {
		t.Fatalf("%d processes committed %d nano-USD over %d attempts under a limit of 50: %+v", workers, got, attempts, s)
	}
}

// TestMain doubles as the worker for TestProcessesSharingOneFileCannotOverspend:
// started with BUDGET_HELPER_LEDGER set, the test binary reserves and exits
// instead of running the suite.
func TestMain(m *testing.M) {
	if path := os.Getenv("BUDGET_HELPER_LEDGER"); path != "" {
		os.Exit(reserveWorker(path))
	}
	os.Exit(m.Run())
}

func reserveWorker(path string) int {
	count, err := strconv.Atoi(os.Getenv("BUDGET_HELPER_COUNT"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	l, err := Open(context.Background(), path, 50)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	for range count {
		if _, err := l.reserve(context.Background(), "m", 1); err != nil && !errors.Is(err, ErrExhausted) {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	// HOLD keeps the worker alive, owning its reservations, until its stdin
	// closes, so a test can tell a live owner from an exited one.
	if os.Getenv("BUDGET_HELPER_HOLD") != "" {
		fmt.Println("held")
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	return 0
}

func TestFileStaysBoundedAsSpendAccumulates(t *testing.T) {
	l := testLedger(t, 1_000_000)
	cycle := func() {
		if err := l.settle(context.Background(), accepted(t, l, 10), 3); err != nil {
			t.Fatal(err)
		}
	}
	cycle()
	info, err := os.Stat(l.path)
	if err != nil {
		t.Fatal(err)
	}
	for range 300 {
		cycle()
	}
	after, err := os.Stat(l.path)
	if err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if s.Settled != 301 || s.SpentNanoUSD != 903 {
		t.Fatalf("snapshot = %+v", s)
	}
	// Lifetime, daily, and per-run counters each grow by a few decimal digits
	// from 1 to 301 settlements, while the file stays O(1) rather than O(N).
	if after.Size() > info.Size()+24 {
		t.Fatalf("ledger grew from %d to %d bytes; settled attempts must fold into totals", info.Size(), after.Size())
	}
}

func TestFailedPersistenceKeepsTheReservation(t *testing.T) {
	l := testLedger(t, 400)
	id := accepted(t, l, 200)
	// The save is made to fail where a read-only directory would fail it, at
	// creating the replacement file. Making the directory read-only did that
	// only for an unprivileged user; run as root, the save succeeded and the
	// test reported a broken ledger instead of a broken setup.
	defer func(saved func(string, string) (*os.File, error)) { createTemp = saved }(createTemp)
	createTemp = func(string, string) (*os.File, error) { return nil, os.ErrPermission }
	err := l.settle(context.Background(), id, 1)
	if err == nil {
		t.Fatal("failed save returned success")
	}
	s := snapshot(t, l)
	if len(s.InFlight) != 1 || s.InFlight[0].State != stateAccepted || s.InFlight[0].ReservedNanoUSD != 200 || s.SpentNanoUSD != 0 {
		t.Fatalf("failed persistence released a reservation: %+v", s)
	}
}

func TestSettlementRequiresAcceptedSingleUseAttempt(t *testing.T) {
	l := testLedger(t, 400)
	id, err := l.reserve(context.Background(), "m", 200)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.settle(context.Background(), id, 1); err == nil {
		t.Fatal("unaccepted request settled")
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptNotSent}, false); err != nil {
		t.Fatal(err)
	}
	if err := l.settle(context.Background(), id, 1); err == nil {
		t.Fatal("unsent request settled")
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptAccepted}, false); err == nil {
		t.Fatal("transport result rewritten")
	}
	if err := l.transportResult(context.Background(), 99, transport.AttemptResult{State: transport.AttemptAccepted}, false); err == nil {
		t.Fatal("unknown attempt accepted")
	}
	settled := accepted(t, l, 10)
	if err := l.settle(context.Background(), settled, 1); err != nil {
		t.Fatal(err)
	}
	if err := l.settle(context.Background(), settled, 1); err == nil {
		t.Fatal("attempt settled twice")
	}
}

func TestRetainIsIdempotent(t *testing.T) {
	l := testLedger(t, 400)
	id := accepted(t, l, 30)
	for range 3 {
		if err := l.retain(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if s := snapshot(t, l); s.RetainedNanoUSD != 30 || s.RetainedAttempts != 1 {
		t.Fatalf("retain counted more than once: %+v", s)
	}
}

func TestOpenRejectsIncoherentLedgers(t *testing.T) {
	inflight := func(id uint64, state string, amount int64) string {
		return fmt.Sprintf(`{"id":%d,"model":"m","state":%q,"reserved_nano_usd":%d,"pid":1,"started_unix":1}`, id, state, amount)
	}
	ledger := func(spent int64, next uint64, attempts string) string {
		return fmt.Sprintf(`{"schema_version":2,"spent_nano_usd":%d,"retained_nano_usd":0,"settled":0,"retained_attempts":0,"overruns":0,"next_id":%d,"in_flight":[%s]}`, spent, next, attempts)
	}
	for name, raw := range map[string]string{
		"campaign_v1":      `{"schema_version":1,"limit_nano_usd":400,"prices":{},"attempts":[]}`,
		"id_not_issued":    ledger(0, 2, inflight(2, stateReserved, 5)),
		"duplicate_id":     ledger(0, 3, inflight(1, stateReserved, 5)+","+inflight(1, stateReserved, 5)),
		"invented_state":   ledger(0, 2, inflight(1, "settled", 5)),
		"zero_reservation": ledger(0, 2, inflight(1, stateAccepted, 0)),
		"negative_spend":   ledger(-1, 1, ""),
		"overflow":         ledger(9223372036854775807, 2, inflight(1, stateReserved, 1)),
		"unknown_field":    `{"schema_version":2,"next_id":1,"in_flight":[],"forged":true}`,
		"trailing_data":    ledger(0, 1, "") + `{}`,
		"truncated":        `{"schema_version":2,"next_id":1,`,
		"model_unnamed":    ledger(0, 2, `{"id":1,"model":"","state":"reserved","reserved_nano_usd":5,"pid":1,"started_unix":1}`),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.json")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(context.Background(), path, 400); err == nil {
				t.Fatal("invalid saved ledger accepted")
			}
			// #nosec G304 -- a path under this test's own t.TempDir.
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != raw {
				t.Fatal("a refused ledger must be left as found, not reset")
			}
		})
	}
}

func TestOpenRefusesRelativePathAndBadLimit(t *testing.T) {
	if _, err := Open(context.Background(), "ledger.json", 1); err == nil {
		t.Fatal("relative path accepted")
	}
	for _, limit := range []int64{0, -1} {
		if _, err := Open(context.Background(), filepath.Join(t.TempDir(), "l.json"), limit); err == nil {
			t.Fatalf("limit %d accepted", limit)
		}
	}
}

func TestUSD(t *testing.T) {
	for nano, want := range map[int64]string{
		0: "$0.00", 4_999_999: "$0.00", 5_000_000: "$0.01", 200_000_000_000: "$200.00", 1_234_567_890: "$1.23", -10_000_000: "-$0.01",
	} {
		if got := USD(nano); got != want {
			t.Errorf("USD(%d) = %s, want %s", nano, got, want)
		}
	}
}

func TestAnUnbilledRejectionReleasesItsReservation(t *testing.T) {
	l := testLedger(t, 400)
	id, err := l.reserve(context.Background(), "m", 200)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptRejected, Status: 429}, true); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if s.CommittedNanoUSD() != 0 || s.RefusedAttempts != 1 || s.RetainedAttempts != 0 {
		t.Fatalf("an unbilled rejection kept its reservation: %+v", s)
	}
	// The refund applies to rejections only: an unknown outcome is never
	// released on the provider's say-so.
	id, err = l.reserve(context.Background(), "m", 200)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptUnknown}, true); err != nil {
		t.Fatal(err)
	}
	if s := snapshot(t, l); s.RetainedNanoUSD != 200 {
		t.Fatalf("an unknown outcome was refunded: %+v", s)
	}
}

func TestRetainAtRecordsTheTighterBound(t *testing.T) {
	l := testLedger(t, 400)
	if err := l.retainAt(context.Background(), accepted(t, l, 200), 30); err != nil {
		t.Fatal(err)
	}
	if err := l.retainAt(context.Background(), accepted(t, l, 10), 25); err != nil {
		t.Fatal(err)
	}
	if s := snapshot(t, l); s.RetainedNanoUSD != 55 || s.RetainedAttempts != 2 {
		t.Fatalf("retained %+v, want the two bounds (30 + 25), not the reservations", s)
	}
}

func TestAWedgedLockHolderCannotHangAnOperation(t *testing.T) {
	l := testLedger(t, 400)
	unlock, err := lockFile(context.Background(), l.path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	saved := lockWait
	lockWait = 50 * time.Millisecond
	defer func() { lockWait = saved }()
	if _, err := l.reserve(context.Background(), "m", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the bounded wait to expire", err)
	}
}

func TestSchemaV2MigratesCleanlyToV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anthropic.json")
	v2 := `{
  "schema_version": 2,
  "spent_nano_usd": 123456,
  "retained_nano_usd": 7890,
  "settled": 4,
  "retained_attempts": 1,
  "refused_attempts": 2,
  "overruns": 1,
  "next_id": 6,
  "in_flight": [
    {
      "id": 5,
      "model": "claude-sonnet-5-5",
      "state": "accepted",
      "reserved_nano_usd": 5000,
      "pid": 1,
      "started_unix": 1700000000
    }
  ]
}`
	if err := os.WriteFile(path, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Inspect(context.Background(), path)
	if err != nil {
		t.Fatalf("Inspect v2 ledger: %v", err)
	}
	if s.SchemaVersion != 3 {
		t.Fatalf("SchemaVersion = %d, want 3", s.SchemaVersion)
	}
	if s.SpentNanoUSD != 123456 || s.RetainedNanoUSD != 7890 || s.Settled != 4 ||
		s.RetainedAttempts != 1 || s.RefusedAttempts != 2 || s.Overruns != 1 ||
		s.NextID != 6 || len(s.InFlight) != 1 || s.InFlight[0].ID != 5 {
		t.Fatalf("v2 fields were not preserved: %+v", s)
	}
}

func TestDailyCapEnforcedAndRollsOverAtUTCMidnight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	now := time.Date(2026, 12, 10, 23, 59, 50, 0, time.UTC)
	l, err := OpenWithLimits(context.Background(), path, Limits{
		DailyNanoUSD: 500,
		RunID:        "run-midnight",
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := l.reserveFor(context.Background(), "gemini", "gemini-4-hydrogen", 400)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptAccepted}, false); err != nil {
		t.Fatal(err)
	}
	if err := l.settle(context.Background(), id, 400); err != nil {
		t.Fatal(err)
	}
	if _, err := l.reserveFor(context.Background(), "gemini", "gemini-4-hydrogen", 200); !errors.Is(err, ErrExhausted) {
		t.Fatalf("same-day over-cap reservation = %v, want ErrExhausted", err)
	}

	// Advance past UTC midnight; a fresh daily bucket opens automatically.
	now = time.Date(2026, 12, 11, 0, 0, 1, 0, time.UTC)
	id2, err := l.reserveFor(context.Background(), "xai", "grok-4.6", 200)
	if err != nil {
		t.Fatalf("post-midnight reservation failed: %v", err)
	}
	if err := l.transportResult(context.Background(), id2, transport.AttemptResult{State: transport.AttemptAccepted}, false); err != nil {
		t.Fatal(err)
	}
	if err := l.settle(context.Background(), id2, 150); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if s.Daily["2026-12-10"].SpentNanoUSD != 400 || s.Daily["2026-12-11"].SpentNanoUSD != 150 {
		t.Fatalf("daily buckets = %+v", s.Daily)
	}
	if s.Providers["gemini"].SpentNanoUSD != 400 || s.Providers["xai"].SpentNanoUSD != 150 {
		t.Fatalf("provider buckets = %+v", s.Providers)
	}
}

func TestPerRunCapEnforcedAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	runA, err := OpenWithLimits(context.Background(), path, Limits{
		DailyNanoUSD: 1000,
		RunNanoUSD:   300,
		RunID:        "run-a",
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := runA.reserveFor(context.Background(), "anthropic", "claude-sonnet-5-5", 250)
	if err != nil {
		t.Fatal(err)
	}
	if err := runA.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptAccepted}, false); err != nil {
		t.Fatal(err)
	}
	if err := runA.settle(context.Background(), id, 250); err != nil {
		t.Fatal(err)
	}
	if _, err := runA.reserveFor(context.Background(), "anthropic", "claude-sonnet-5-5", 100); !errors.Is(err, ErrExhausted) {
		t.Fatalf("run-a over-cap reservation = %v, want ErrExhausted", err)
	}
	headroom, err := runA.Headroom(context.Background())
	if err != nil || headroom != 50 {
		t.Fatalf("run-a headroom = %d, %v; want 50", headroom, err)
	}

	// A separate run sharing the same ledger still has daily headroom.
	runB, err := OpenWithLimits(context.Background(), path, Limits{
		DailyNanoUSD: 1000,
		RunNanoUSD:   300,
		RunID:        "run-b",
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runB.reserveFor(context.Background(), "gemini", "gemini-4-hydrogen", 100); err != nil {
		t.Fatalf("run-b reservation failed: %v", err)
	}
}

func TestLedgerV2UpgradeCreatesBackupAndPersistsV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	v2 := `{
  "schema_version": 2,
  "spent_nano_usd": 500,
  "retained_nano_usd": 0,
  "settled": 1,
  "retained_attempts": 0,
  "refused_attempts": 0,
  "overruns": 0,
  "next_id": 2,
  "in_flight": []
}`
	if err := os.WriteFile(path, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}

	l, err := OpenWithLimits(context.Background(), path, Limits{LifetimeNanoUSD: 10000})
	if err != nil {
		t.Fatalf("OpenWithLimits on v2 ledger: %v", err)
	}
	backupPath := path + ".pre-schema-3.bak"
	gotBackup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("expected %s to exist after v2 upgrade: %v", backupPath, err)
	}
	if string(gotBackup) != v2 {
		t.Fatalf("backup content mismatch:\ngot:  %s\nwant: %s", string(gotBackup), v2)
	}

	// A write persists schema_version 3 while leaving the original backup intact.
	id, err := l.reserveFor(context.Background(), "anthropic", "claude-sonnet-5-5", 100)
	if err != nil {
		t.Fatalf("reserveFor after v2 upgrade: %v", err)
	}
	if err := l.transportResult(context.Background(), id, transport.AttemptResult{State: transport.AttemptAccepted}, false); err != nil {
		t.Fatalf("transportResult after v2 upgrade: %v", err)
	}
	if err := l.settle(context.Background(), id, 100); err != nil {
		t.Fatalf("settle after v2 upgrade: %v", err)
	}
	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(persisted), `"schema_version": 3`) {
		t.Fatalf("expected upgraded ledger on disk to record schema_version 3, got:\n%s", string(persisted))
	}
	gotBackupAfter, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBackupAfter) != v2 {
		t.Fatalf("backup file was altered after persistence")
	}
}

func TestLedgerRejectsSchemaVersionsAboveCurrent(t *testing.T) {
	for _, version := range []int{4, 99} {
		t.Run(fmt.Sprintf("schema_%d", version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.json")
			raw := fmt.Sprintf(`{"schema_version": %d, "next_id": 1, "in_flight": []}`, version)
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Inspect(context.Background(), path)
			if err == nil {
				t.Fatalf("Inspect accepted schema_version %d, want error", version)
			}
			wantDiag := fmt.Sprintf("ledger schema %d, want %d", version, SchemaVersion)
			if !strings.Contains(err.Error(), wantDiag) {
				t.Fatalf("error = %q, want substring %q", err.Error(), wantDiag)
			}
			if _, statErr := os.Stat(path + ".pre-schema-3.bak"); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("unexpected backup created for rejected schema_version %d", version)
			}
		})
	}
}

func TestLedgerRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.json")
	raw := `{"schema_version": 3, "next_id": 1, "in_flight": [], "unexpected_field": true}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Inspect(context.Background(), path)
	if err == nil {
		t.Fatal("Inspect accepted unknown field, want error")
	}
	if !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("error = %q, want unknown field diagnostic", err.Error())
	}
}
