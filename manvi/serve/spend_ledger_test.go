package serve

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestResolveBudgetKeyDefaultConfigDirAndMeteredFailClosed(t *testing.T) {
	cfgRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfgRoot)
	t.Setenv("HOME", cfgRoot)
	t.Setenv(BudgetKeyPathEnv, "")

	// When no key exists, resolveBudgetKey reports configured=false.
	_, configured, err := resolveBudgetKey(nil)
	if err != nil || configured {
		t.Fatalf("absent key: configured=%v err=%v, want false, nil", configured, err)
	}

	// When metered enforcement is active (CreditAuthorizer != nil) without a key,
	// authorizeBudgetEnvelope MUST fail closed.
	ledger, err := OpenSpendLedger(filepath.Join(t.TempDir(), "spend-ledger.sqlite"))
	if err != nil {
		t.Fatalf("OpenSpendLedger: %v", err)
	}
	runner, err := NewMaviManagedRunner(func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	if err := runner.SetSpendLedger(ledger); err != nil {
		t.Fatal(err)
	}
	runner.SetCreditAuthorizer(&fakeRelayCreditAuthorizer{
		res: RelayCreditAuthResult{Allowed: true, AuthorizedUSDCeilingNano: 1_000_000_000},
	})
	if _, err := runner.authorizeBudgetEnvelope(context.Background(), "req-no-key", "", 100); err == nil {
		t.Fatal("expected metered mode without HMAC key to fail closed")
	}

	// Write a valid 32-byte key to the default config dir (<UserConfigDir>/waylode/budget-envelope.key).
	userCfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	keyDir := filepath.Join(userCfgDir, "waylode")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantKey := budgetTestKey()
	keyPath := filepath.Join(keyDir, BudgetKeyFile)
	if err := os.WriteFile(keyPath, []byte(hex.EncodeToString(wantKey[:])), 0o600); err != nil {
		t.Fatal(err)
	}
	gotKey, configured, err := resolveBudgetKey(nil)
	if err != nil {
		t.Fatalf("resolveBudgetKey default config dir: %v", err)
	}
	if !configured {
		t.Fatal("expected default config-directory key to mark configured=true")
	}
	if gotKey != wantKey {
		t.Fatalf("key mismatch")
	}
}

func TestSpendLedgerSchemaVersionMismatchFailsClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "spend-ledger.sqlite")
	ledger, err := OpenSpendLedger(dbPath)
	if err != nil {
		t.Fatalf("OpenSpendLedger: %v", err)
	}
	// Bump user_version to an unsupported schema version.
	if _, err := ledger.execSQL(context.Background(), "PRAGMA user_version = 99;"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if _, err := OpenSpendLedger(dbPath); err == nil {
		t.Fatal("expected schema version mismatch to fail closed")
	}
}

func TestSpendLedgerConcurrentEnvelopeReservationsNeverExceedCeiling(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "spend-ledger.sqlite")
	// Two independent SpendLedger handles (simulating two manvi serve processes)
	// sharing the same WAL-mode SQLite file.
	l1, err := OpenSpendLedger(dbPath)
	if err != nil {
		t.Fatalf("OpenSpendLedger 1: %v", err)
	}
	l2, err := OpenSpendLedger(dbPath)
	if err != nil {
		t.Fatalf("OpenSpendLedger 2: %v", err)
	}

	const (
		maxSpawns   = 3
		ceilingNano = 1_000_000_000 // $1.00
		perCallNano = 300_000_000   // $0.30 (max 3 calls = $0.90 <= $1.00; 4th would be $1.20)
		workers     = 10
	)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ledger := l1
			if idx%2 == 1 {
				ledger = l2
			}
			_, err := ledger.ReserveEnvelopeConsumption(
				context.Background(),
				"task-concurrent",
				"spawn",
				"req-"+string(rune('a'+idx)),
				maxSpawns,
				perCallNano,
				ceilingNano,
				uint64(time.Now().UnixMilli()),
			)
			if err == nil {
				allowed.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if got := allowed.Load(); got != maxSpawns {
		t.Fatalf("concurrent allowed spawns = %d, want exactly %d", got, maxSpawns)
	}
}

func TestBudgetPoolPersistsAcrossRestarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "spend-ledger.sqlite")
	ledger1, err := OpenSpendLedger(dbPath)
	if err != nil {
		t.Fatalf("OpenSpendLedger: %v", err)
	}
	pool1, err := NewBudgetPoolWithLedger(ledger1)
	if err != nil {
		t.Fatalf("NewBudgetPoolWithLedger: %v", err)
	}

	st, werr := pool1.Register("wave-1", 10.0)
	if werr != nil || st.MaxBudgetUSD != 10.0 {
		t.Fatalf("Register: st=%+v err=%v", st, werr)
	}
	st, tripped, werr := pool1.RecordSpend("wave-1", "run-1", 6.5)
	if werr != nil || tripped || st.SpentUSD != 6.5 {
		t.Fatalf("RecordSpend 1: st=%+v tripped=%v err=%v", st, tripped, werr)
	}

	// Simulate restart: brand-new SpendLedger + BudgetPool reading the same SQLite DB.
	ledger2, err := OpenSpendLedger(dbPath)
	if err != nil {
		t.Fatalf("OpenSpendLedger after restart: %v", err)
	}
	pool2, err := NewBudgetPoolWithLedger(ledger2)
	if err != nil {
		t.Fatalf("NewBudgetPoolWithLedger after restart: %v", err)
	}
	st2, werr := pool2.Status("wave-1")
	if werr != nil {
		t.Fatalf("Status after restart: %v", werr)
	}
	if st2.SpentUSD != 6.5 || st2.MaxBudgetUSD != 10.0 || st2.Exhausted {
		t.Fatalf("Status after restart = %+v, want spent=6.5 max=10 exhausted=false", st2)
	}

	// Spending $3.5 more exhausts the pool and persists exhaustion across another restart.
	st3, tripped, werr := pool2.RecordSpend("wave-1", "run-2", 3.5)
	if werr != nil || !tripped || !st3.Exhausted {
		t.Fatalf("RecordSpend 2: st=%+v tripped=%v err=%v", st3, tripped, werr)
	}
	pool3, err := NewBudgetPoolWithLedger(ledger2)
	if err != nil {
		t.Fatalf("NewBudgetPoolWithLedger 3: %v", err)
	}
	if admErr := pool3.CheckAdmission("wave-1"); admErr == nil || admErr.Code != ErrBudgetExceeded {
		t.Fatalf("expected E_BUDGET_EXCEEDED after restart, got %v", admErr)
	}

	// Release removes the pool from SQLite too.
	if relErr := pool3.Release("wave-1"); relErr != nil {
		t.Fatalf("Release: %v", relErr)
	}
	pool4, err := NewBudgetPoolWithLedger(ledger2)
	if err != nil {
		t.Fatalf("NewBudgetPoolWithLedger 4: %v", err)
	}
	if _, stErr := pool4.Status("wave-1"); stErr == nil {
		t.Fatal("expected released pool to be absent after restart")
	}
}
