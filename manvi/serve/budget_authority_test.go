package serve

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

func TestHostRelayCreditAuthorizerReverseRPC(t *testing.T) {
	// Disconnected / nil HostRPC fails closed with ErrHostUnavailable.
	nilAuth := NewHostRelayCreditAuthorizer(nil, 200*time.Millisecond)
	if _, err := nilAuth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{RootTaskID: "t1"}); !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("nil HostRPC: got %v, want ErrHostUnavailable", err)
	}
	unboundRPC := NewHostRPC(true)
	unboundAuth := NewHostRelayCreditAuthorizer(unboundRPC, 200*time.Millisecond)
	if _, err := unboundAuth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{RootTaskID: "t1"}); !errors.Is(err, ErrHostUnavailable) {
		t.Fatalf("unbound HostRPC: got %v, want ErrHostUnavailable", err)
	}

	// Wire a live Server over pipes to test allowed, denied, RPC error, and timeout.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	hostRPC := NewHostRPC(true)
	srv := New(outW, Options{
		Posture: PostureHost,
		HostRPC: hostRPC,
	})
	hostRPC.Bind(srv)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.Serve(context.Background(), inR)
	}()
	// A reverse RPC is written on the attached session's response stream, and
	// before Serve attaches there is none (writeHostRequest fails closed with
	// errStreamClosed). Wait for the attachment rather than racing it.
	attachDeadline := time.Now().Add(5 * time.Second)
	for {
		srv.mu.Lock()
		attached := srv.writer != nil
		srv.mu.Unlock()
		if attached {
			break
		}
		if time.Now().After(attachDeadline) {
			t.Fatal("server did not attach its response stream within 5s")
		}
		time.Sleep(time.Millisecond)
	}

	// Mock host responder reading reverse RPC requests from outR and writing
	// correlated Response frames back to inW.
	var mode atomic.Int32 // 0=allow, 1=deny, 2=rpc_err, 3=timeout
	var lastReqMu sync.Mutex
	var lastReq BudgetAuthorizeCreditParams
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		scanner := bufio.NewScanner(outR)
		for scanner.Scan() {
			var req Request
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				continue
			}
			if req.Op != OpHostBudgetAuthorizeCredit {
				continue
			}
			var p BudgetAuthorizeCreditParams
			_ = json.Unmarshal(req.Params, &p)
			lastReqMu.Lock()
			lastReq = p
			lastReqMu.Unlock()

			var resp Response
			switch mode.Load() {
			case 0:
				raw, _ := json.Marshal(BudgetAuthorizeCreditResult{
					Allowed:                  true,
					AuthorizedUSDCeilingNano: 2_000_000_000,
					ReasonCode:               "ok",
				})
				resp = Response{ID: req.ID, OK: true, Result: raw}
			case 1:
				raw, _ := json.Marshal(BudgetAuthorizeCreditResult{
					Allowed:    false,
					ReasonCode: "insufficient_credits",
					Message:    "Labs grant exhausted",
				})
				resp = Response{ID: req.ID, OK: true, Result: raw}
			case 2:
				resp = Response{ID: req.ID, OK: false, Error: &Error{Code: ErrInternal, Message: "relay unreachable"}}
			case 3:
				// Intentionally stall beyond authorizer timeout.
				time.Sleep(400 * time.Millisecond)
				continue
			}
			encoded, _ := json.Marshal(resp)
			_, _ = inW.Write(append(encoded, '\n'))
		}
	}()

	auth := NewHostRelayCreditAuthorizer(hostRPC, 150*time.Millisecond)

	// 1. Allowed response decodes fields accurately.
	res, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID:        "task-rpc-1",
		Kind:              "spawn",
		RequestID:         "req-1",
		ConsumedSpendNano: 100_000_000,
		EstimatedCostNano: 250_000_000,
		USDCeilingNano:    2_000_000_000,
	})
	if err != nil {
		t.Fatalf("allowed AuthorizeSpend: %v", err)
	}
	if !res.Allowed || res.AuthorizedUSDCeilingNano != 2_000_000_000 {
		t.Fatalf("unexpected allowed result: %+v", res)
	}
	lastReqMu.Lock()
	gotParams := lastReq
	lastReqMu.Unlock()
	if gotParams.RootTaskID != "task-rpc-1" || gotParams.Kind != "spawn" || gotParams.EstimatedCostNano != 250_000_000 {
		t.Fatalf("unexpected wire params sent to host: %+v", gotParams)
	}

	// 2. Denied response returns Allowed=false with reason and message.
	mode.Store(1)
	res, err = auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-rpc-1",
		Kind:       "verification",
		RequestID:  "req-2",
	})
	if err != nil {
		t.Fatalf("denied AuthorizeSpend unexpected transport err: %v", err)
	}
	if res.Allowed || res.ReasonCode != "insufficient_credits" {
		t.Fatalf("expected denied result, got %+v", res)
	}

	// 3. RPC error fails closed.
	mode.Store(2)
	if _, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-rpc-1",
		Kind:       "spawn",
		RequestID:  "req-3",
	}); err == nil {
		t.Fatal("expected RPC error to fail closed")
	}

	// 4. Timeout fails closed with context.DeadlineExceeded.
	mode.Store(3)
	if _, err := auth.AuthorizeSpend(context.Background(), RelayCreditAuthRequest{
		RootTaskID: "task-rpc-1",
		Kind:       "spawn",
		RequestID:  "req-4",
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on timeout, got %v", err)
	}

	_ = inW.Close()
	_ = outW.Close()
	<-serveDone
	_ = outR.Close()
	<-hostDone
}

// isolateUserConfigDir points os.UserConfigDir at a fresh temporary directory
// on every platform and returns it: XDG_CONFIG_HOME on Linux, HOME on macOS
// (HOME/Library/Application Support) and APPDATA on Windows. Setting only HOME
// and XDG_CONFIG_HOME leaves Windows resolving the real %AppData%, so a budget
// key a test writes there outlives the test: every later managed run and
// verification in the process then finds a configured key and refuses to start
// without a signed envelope. It fails the test rather than run unisolated.
//
// Moving HOME also moves where rustup and cargo look for their state
// (~/.rustup, ~/.cargo) unless RUSTUP_HOME and CARGO_HOME say otherwise, and a
// test that builds dcstore after isolating (testsupport.DCStore) then finds no
// default toolchain. pinRustToolchainHomes fixes both to the real homes first.
func isolateUserConfigDir(t *testing.T) string {
	t.Helper()
	pinRustToolchainHomes(t)
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("APPDATA", dir)
	got, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	}
	rel, err := filepath.Rel(dir, got)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		t.Fatalf("os.UserConfigDir() = %q is outside the isolated directory %q", got, dir)
	}
	return dir
}

// pinRustToolchainHomes sets RUSTUP_HOME and CARGO_HOME, for the rest of the
// test, to the directories rustup and cargo use now: the variable's own value
// when it is set, else the default under the real home directory when that
// exists. A home that does not exist is left unset, as it was.
func pinRustToolchainHomes(t *testing.T) {
	t.Helper()
	home, homeErr := os.UserHomeDir()
	for _, pin := range []struct{ env, dir string }{{"RUSTUP_HOME", ".rustup"}, {"CARGO_HOME", ".cargo"}} {
		if v := os.Getenv(pin.env); v != "" {
			t.Setenv(pin.env, v)
			continue
		}
		if homeErr != nil || home == "" {
			continue
		}
		p := filepath.Join(home, pin.dir)
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			t.Setenv(pin.env, p)
		}
	}
}

// TestIsolateUserConfigDirKeepsTheRustToolchain pins that isolating the user
// config directory leaves cargo runnable: tests isolate and then build
// dcstore, which failed with "rustup could not choose a version of cargo to
// run" once HOME pointed at a temporary directory.
func TestIsolateUserConfigDirKeepsTheRustToolchain(t *testing.T) {
	cargoVersion := func() ([]byte, error) {
		// #nosec G204 -- the binary is the literal "cargo"; the argument is fixed.
		cmd := exec.CommandContext(t.Context(), "cargo", "--version")
		cmd.Env = os.Environ()
		return cmd.CombinedOutput()
	}
	if out, err := cargoVersion(); err != nil {
		t.Skipf("cargo does not run on this host before isolation, so there is nothing to keep: %v\n%s", err, out)
	}
	isolateUserConfigDir(t)
	if out, err := cargoVersion(); err != nil {
		t.Fatalf("cargo stopped running once the user config directory was isolated: %v\n%s", err, out)
	}
}

func TestResolveBudgetKeyConfigDirAndMeteredFailClosed(t *testing.T) {
	// Isolate os.UserConfigDir: the key this test writes must not reach any
	// other test, or the machine's own Waylode config.
	t.Setenv(BudgetKeyPathEnv, "")
	isolateUserConfigDir(t)

	// 1. When no key exists anywhere, metered mode (CreditAuthorizer != nil) must fail closed.
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)

	managed, err := NewManagedRunner(t.Context(), client, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = managed.Close() })
	managed.SetCreditAuthorizer(&fakeRelayCreditAuthorizer{
		res: RelayCreditAuthResult{Allowed: true, AuthorizedUSDCeilingNano: 1_000_000_000},
	})

	if _, err := managed.authorizeBudgetEnvelope(context.Background(), "req-no-key", "", 0); err == nil {
		t.Fatal("expected authorizeBudgetEnvelope to fail closed in metered mode when no budget key exists")
	}

	h := newVerifyHarness(t, []string{"pkg/a.go compiles"}, func(deps *VerifyDeps) {
		deps.CreditAuthorizer = &fakeRelayCreditAuthorizer{
			res: RelayCreditAuthResult{Allowed: true, AuthorizedUSDCeilingNano: 1_000_000_000},
		}
	})
	err = h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
		RequestID: "v-no-key",
		ItemID:    "t",
	})
	var wbErr *store.WorkbenchError
	if !errors.As(err, &wbErr) || wbErr.Code != "budget_refused" {
		t.Fatalf("expected budget_refused from authorizeVerifyBudget when no budget key exists in metered mode, got %v", err)
	}

	// 2. Writing the default config-directory key makes resolveBudgetKey return configured=true.
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	}
	keyDir := filepath.Join(cfgDir, "waylode")
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantKey := budgetTestKey()
	if err := os.WriteFile(filepath.Join(keyDir, BudgetKeyFile), []byte(hex.EncodeToString(wantKey[:])), 0o600); err != nil {
		t.Fatal(err)
	}
	gotKey, configured, keyErr := resolveBudgetKey(nil)
	if keyErr != nil {
		t.Fatalf("resolveBudgetKey: %v", keyErr)
	}
	if !configured {
		t.Fatal("expected configured=true when default config-directory key is loaded")
	}
	if gotKey != wantKey {
		t.Fatalf("loaded key mismatch")
	}
}

func TestConcurrentManagedAndVerifyBudgetSerialization(t *testing.T) {
	key := budgetTestKey()
	fixedNow := time.UnixMilli(1_900_000_000_000)

	// Shared dc-store SQLite database for both ManagedRunner and VerifyRunner.
	h := newVerifyHarness(t, []string{"pkg/a.go compiles"}, func(deps *VerifyDeps) {
		deps.BudgetKey = &key
		deps.RequireBudgetEnvelope = true
		deps.Now = func() time.Time { return fixedNow }
	})

	managed, err := NewManagedRunner(t.Context(), h.client, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	managed.now = func() time.Time { return fixedNow }
	managed.SetBudgetKey(key)
	t.Cleanup(func() { _ = managed.Close() })

	// Envelope allows at most 3 spawns, 3 verifications, and $1.00 total across both
	// (each request costs $0.25 -> at most 4 total operations can ever succeed).
	env, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V:                      1,
		RootTaskID:             "t",
		RemainingDepth:         2,
		RemainingSpawns:        3,
		RemainingVerifications: 3,
		USDCeilingNano:         1_000_000_000, // $1.00
		ExpiresAtMs:            2_000_000_000_000,
		Issuer:                 "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	const parallelSpawns = 8
	const parallelVerifies = 8
	const costPerOp = 250_000_000 // $0.25

	var spawnOK atomic.Int32
	var verifyOK atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := range parallelSpawns {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			reqID := fmt.Sprintf("conc-spawn-%d", idx)
			if _, err := managed.authorizeBudgetEnvelope(context.Background(), reqID, env, costPerOp); err == nil {
				spawnOK.Add(1)
			}
		}(i)
	}
	for i := range parallelVerifies {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			reqID := fmt.Sprintf("conc-verify-%d", idx)
			if err := h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
				RequestID:         reqID,
				ItemID:            "t",
				BudgetEnvelope:    env,
				EstimatedCostNano: costPerOp,
			}); err == nil {
				verifyOK.Add(1)
			}
		}(i)
	}

	close(start)
	wg.Wait()

	sOK := spawnOK.Load()
	vOK := verifyOK.Load()
	if sOK > 3 {
		t.Fatalf("concurrent spawns exceeded RemainingSpawns=3: got %d", sOK)
	}
	if vOK > 3 {
		t.Fatalf("concurrent verifications exceeded RemainingVerifications=3: got %d", vOK)
	}
	if sOK+vOK != 4 {
		t.Fatalf("expected exactly 4 total operations within $1.00 ceiling ($0.25 each), got spawns=%d verifies=%d", sOK, vOK)
	}

	consumed, err := ReadConsumedBudget(context.Background(), h.client, "t")
	if err != nil {
		t.Fatalf("ReadConsumedBudget: %v", err)
	}
	if consumed.SpendNano > 1_000_000_000 {
		t.Fatalf("durable SpendNano exceeded ceiling: got %d > 1000000000", consumed.SpendNano)
	}
	if consumed.Spawns != uint32(sOK) || consumed.Verifications != uint32(vOK) {
		t.Fatalf("durable counts (%d spawns, %d verifies) != admitted (%d, %d)", consumed.Spawns, consumed.Verifications, sOK, vOK)
	}
}

func TestBudgetPoolPersistsAndHydratesAcrossRestarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "profile.sqlite")
	dcstoreBin := testsupport.DCStore(t)

	// First process lifecycle: register two groups, exhaust one, partially spend the other, release a third.
	client1 := storeguard.NewClient(t, dcstoreBin, dbPath)
	runner1, err := NewManagedRunner(t.Context(), client1, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}

	if _, berr := runner1.budgetPool().Register(t.Context(), "grp-exhausted", 2.00); berr != nil {
		t.Fatalf("Register grp-exhausted: %v", berr)
	}
	if _, _, berr := runner1.budgetPool().RecordSpend(t.Context(), "grp-exhausted", "run-1", 1.25); berr != nil {
		t.Fatalf("RecordSpend 1: %v", berr)
	}
	if st, tripped, berr := runner1.budgetPool().RecordSpend(t.Context(), "grp-exhausted", "run-2", 0.80); berr != nil || !tripped || !st.Exhausted {
		t.Fatalf("RecordSpend 2: st=%+v tripped=%v err=%v", st, tripped, berr)
	}

	if _, berr := runner1.budgetPool().Register(t.Context(), "grp-active", 5.00); berr != nil {
		t.Fatalf("Register grp-active: %v", berr)
	}
	if _, _, berr := runner1.budgetPool().RecordSpend(t.Context(), "grp-active", "run-3", 1.50); berr != nil {
		t.Fatalf("RecordSpend grp-active: %v", berr)
	}

	if _, berr := runner1.budgetPool().Register(t.Context(), "grp-released", 3.00); berr != nil {
		t.Fatalf("Register grp-released: %v", berr)
	}
	if berr := runner1.budgetPool().Release(t.Context(), "grp-released"); berr != nil {
		t.Fatalf("Release grp-released: %v", berr)
	}

	_ = runner1.Close()
	client1.Close()

	// Simulated restart: brand-new store client + ManagedRunner against the same SQLite DB.
	client2 := storeguard.NewClient(t, dcstoreBin, dbPath)
	t.Cleanup(client2.Close)
	runner2, err := NewManagedRunner(t.Context(), client2, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatalf("NewManagedRunner after restart: %v", err)
	}
	t.Cleanup(func() { _ = runner2.Close() })

	// 1. Exhausted group is restored as exhausted and rejects new admission with E_BUDGET_EXCEEDED.
	stEx, berr := runner2.budgetPool().Status("grp-exhausted")
	if berr != nil {
		t.Fatalf("Status grp-exhausted after restart: %v", berr)
	}
	if !stEx.Exhausted || stEx.SpentUSD < 2.04 || stEx.MaxBudgetUSD != 2.00 {
		t.Fatalf("unexpected hydrated exhausted group status: %+v", stEx)
	}
	admErr := runner2.budgetPool().CheckAdmission("grp-exhausted")
	if admErr == nil || admErr.Code != ErrBudgetExceeded {
		t.Fatalf("expected E_BUDGET_EXCEEDED after restart, got %v", admErr)
	}

	// 2. Active group retains its exact spentUSD and admits new work until cap is reached.
	stAct, berr := runner2.budgetPool().Status("grp-active")
	if berr != nil {
		t.Fatalf("Status grp-active after restart: %v", berr)
	}
	if stAct.Exhausted || stAct.SpentUSD != 1.50 || stAct.MaxBudgetUSD != 5.00 {
		t.Fatalf("unexpected hydrated active group status: %+v", stAct)
	}
	if admErr := runner2.budgetPool().CheckAdmission("grp-active"); admErr != nil {
		t.Fatalf("expected grp-active admission to succeed, got %v", admErr)
	}

	// 3. Released group remains absent after restart.
	if _, berr := runner2.budgetPool().Status("grp-released"); berr == nil {
		t.Fatal("expected released group to stay absent after restart")
	}

	// Keep devcouncil import referenced when needed in future tests.
	_ = devcouncil.PathChecker(nil)
}

// budgetTruncatedEvidenceStore answers every evidence list as dc-store does when a
// task holds more rows than one list returns: the newest rows, flagged
// truncated. The rows it drops are the oldest, which for a budget ledger are
// spend records and group registrations.
type budgetTruncatedEvidenceStore struct{}

func (budgetTruncatedEvidenceStore) EvidenceList(context.Context, string) ([]store.EvidenceRow, bool, error) {
	return nil, true, nil
}

func (budgetTruncatedEvidenceStore) EvidenceAppend(context.Context, string, string, string, string, json.RawMessage) (int64, error) {
	return 1, nil
}

func TestBudgetLedgerReadsRefuseATruncatedEvidenceList(t *testing.T) {
	if _, err := ReadConsumedBudget(context.Background(), budgetTruncatedEvidenceStore{}, "t"); err == nil {
		t.Error("ReadConsumedBudget accepted a truncated evidence list: consumption would be undercounted and the ceiling checked against a partial total")
	}
	if _, err := NewBudgetPoolWithStore(context.Background(), budgetTruncatedEvidenceStore{}); err == nil {
		t.Error("NewBudgetPoolWithStore hydrated from a truncated evidence list: exhausted groups and spend could be lost on restart")
	}
}
