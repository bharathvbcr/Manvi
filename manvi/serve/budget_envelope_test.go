package serve

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

func budgetTestKey() [32]byte {
	return [32]byte{
		0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
		0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10,
		0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88,
		0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00,
	}
}

func TestBudgetEnvelopeSignVerifyAndAttenuate(t *testing.T) {
	key := budgetTestKey()
	claims := BudgetEnvelopeClaims{
		V:                      1,
		RootTaskID:             "task-golden-1",
		RemainingDepth:         2,
		RemainingSpawns:        8,
		RemainingVerifications: 6,
		USDCeilingNano:         25_000_000_000,
		ExpiresAtMs:            2_000_000_000_000,
		Issuer:                 "desktop",
	}
	token, err := SignBudgetEnvelope(claims, key)
	if err != nil {
		t.Fatalf("SignBudgetEnvelope: %v", err)
	}
	if !strings.HasPrefix(token, BudgetEnvelopePrefix) {
		t.Fatalf("expected prefix %q, got %q", BudgetEnvelopePrefix, token)
	}

	got, err := VerifyBudgetEnvelopeAt(token, key, 1_900_000_000_000)
	if err != nil {
		t.Fatalf("VerifyBudgetEnvelopeAt: %v", err)
	}
	if got != claims {
		t.Fatalf("claims mismatch: got %+v want %+v", got, claims)
	}

	// Wrong key (forged) must fail.
	var otherKey [32]byte
	for i := range otherKey {
		otherKey[i] = 0x42
	}
	if _, err := VerifyBudgetEnvelopeAt(token, otherKey, 1_900_000_000_000); err == nil {
		t.Fatal("expected wrong key to fail verification")
	}

	// Tampered signature must fail.
	badSig := token[:len(token)-1]
	if token[len(token)-1] == 'a' {
		badSig += "b"
	} else {
		badSig += "a"
	}
	if _, err := VerifyBudgetEnvelopeAt(badSig, key, 1_900_000_000_000); err == nil {
		t.Fatal("expected tampered signature to fail verification")
	}

	// Expired must fail.
	if _, err := VerifyBudgetEnvelopeAt(token, key, 2_000_000_000_001); err == nil {
		t.Fatal("expected expired envelope to fail verification")
	}

	// Attenuate twice: depth 2 -> 1 -> 0, then 3rd hop must fail.
	child, childTok, err := AttenuateBudgetEnvelopeAt(token, 1, key, 1_900_000_000_000)
	if err != nil {
		t.Fatalf("first attenuate: %v", err)
	}
	if child.RemainingDepth != 1 || child.RemainingSpawns != 7 || child.RootTaskID != "task-golden-1" {
		t.Fatalf("unexpected child claims: %+v", child)
	}
	grand, grandTok, err := AttenuateBudgetEnvelopeAt(childTok, 1, key, 1_900_000_000_000)
	if err != nil {
		t.Fatalf("second attenuate: %v", err)
	}
	if grand.RemainingDepth != 0 || grand.RemainingSpawns != 6 {
		t.Fatalf("unexpected grandchild claims: %+v", grand)
	}
	if _, _, err := AttenuateBudgetEnvelopeAt(grandTok, 1, key, 1_900_000_000_000); err == nil {
		t.Fatal("expected depth-exhausted attenuation to fail")
	}
}

func TestScrubBudgetEnvelopes(t *testing.T) {
	key := budgetTestKey()
	tok, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V:                      1,
		RootTaskID:             "task-scrub",
		RemainingDepth:         2,
		RemainingSpawns:        4,
		RemainingVerifications: 4,
		USDCeilingNano:         1_000_000_000,
		ExpiresAtMs:            2_000_000_000_000,
		Issuer:                 "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	scrubbed := ScrubBudgetEnvelopes("WAYLODE_BUDGET_ENVELOPE=" + tok + " done")
	if strings.Contains(scrubbed, BudgetEnvelopePrefix) || strings.Contains(scrubbed, tok) {
		t.Fatalf("token leaked after scrub: %q", scrubbed)
	}
	if !strings.Contains(scrubbed, "<redacted>") || !strings.HasSuffix(scrubbed, " done") {
		t.Fatalf("unexpected scrubbed string: %q", scrubbed)
	}
}

func TestManagedRunnerEnforcesBudgetAndPropagatesAttenuatedEnv(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	root1 := t.TempDir()
	common := fixtureGitDir(t, root1)
	root2 := t.TempDir()
	common2 := fixtureGitDir(t, root2)
	enhancementCall(t, client, "repositories.put", `{"id":"r","request_id":"r","expected_revision":0,"name":"Repo","identity_key":`+jsonString("local:"+common)+`}`)
	enhancementCall(t, client, "items.put", `{"id":"t","request_id":"t","expected_revision":0,"title":"Inspect fixture","repository_ids":["r"],"primary_repository_id":"r"}`)
	prepareRun := func(runID, prepReqID, cwd, gitDir string) {
		raw, err := json.Marshal(map[string]any{
			"id":                  runID,
			"request_id":          prepReqID,
			"expected_revision":   0,
			"kind":                "managed",
			"task_id":             "t",
			"source_revision":     1,
			"repository_id":       "r",
			"repository_revision": 1,
			"provider":            "codex",
			"permission_mode":     "ask",
			"cwd":                 cwd,
			"git_dir":             gitDir,
			"git_common_dir":      common,
			"head_oid":            nil,
		})
		if err != nil {
			t.Fatal(err)
		}
		enhancementCall(t, client, "runs.prepare", string(raw))
	}
	prepareRun("run-1", "prep-1", root1, common)
	prepareRun("run-2", "prep-2", root2, common2)

	key := budgetTestKey()
	var capturedEnv []string
	runner, err := NewManagedRunner(t.Context(), client, func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
		capturedEnv = append([]string(nil), opts.ExtraEnv...)
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	runner.now = func() time.Time { return time.UnixMilli(1_900_000_000_000) }
	runner.SetBudgetKey(key)
	t.Cleanup(func() { _ = runner.Close() })

	baseParams := func(runID, reqID, env string) json.RawMessage {
		raw, err := json.Marshal(ManagedPrepareParams{
			ID:               runID,
			RequestID:        reqID,
			ExpectedRevision: 1,
			BudgetEnvelope:   env,
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// Missing envelope must be rejected.
	if _, err := runner.Prepare(context.Background(), baseParams("run-1", "req-missing", "")); err == nil {
		t.Fatal("expected missing budget envelope to be rejected")
	}

	// Forged envelope must be rejected.
	var wrongKey [32]byte
	wrongKey[0] = 0x99
	forged, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V: 1, RootTaskID: "task-m1", RemainingDepth: 2, RemainingSpawns: 3, RemainingVerifications: 2,
		USDCeilingNano: 10_000_000_000, ExpiresAtMs: 2_000_000_000_000, Issuer: "desktop",
	}, wrongKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Prepare(context.Background(), baseParams("run-1", "req-forged", forged)); err == nil {
		t.Fatal("expected forged budget envelope to be rejected")
	}

	// Valid envelope with remaining_depth=2, remaining_spawns=1 succeeds and propagates attenuated env (depth=1, spawns=0).
	valid, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V: 1, RootTaskID: "task-m1", RemainingDepth: 2, RemainingSpawns: 1, RemainingVerifications: 2,
		USDCeilingNano: 10_000_000_000, ExpiresAtMs: 2_000_000_000_000, Issuer: "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Prepare(context.Background(), baseParams("run-1", "req-ok-1", valid)); err != nil {
		t.Fatalf("expected valid budget envelope to be accepted, got: %v", err)
	}

	// Verify the spawned provider received the attenuated WAYLODE_BUDGET_ENVELOPE.
	var childToken string
	for _, kv := range capturedEnv {
		if strings.HasPrefix(kv, BudgetEnvelopeEnv+"=") {
			childToken = strings.TrimPrefix(kv, BudgetEnvelopeEnv+"=")
		}
	}
	if childToken == "" {
		t.Fatalf("expected %s in provider ExtraEnv, got %v", BudgetEnvelopeEnv, capturedEnv)
	}
	childClaims, err := VerifyBudgetEnvelopeAt(childToken, key, 1_900_000_000_000)
	if err != nil {
		t.Fatalf("child token verification failed: %v", err)
	}
	if childClaims.RemainingDepth != 1 || childClaims.RemainingSpawns != 0 || childClaims.RootTaskID != "task-m1" {
		t.Fatalf("unexpected attenuated child claims: %+v", childClaims)
	}

	// Second distinct request with the same parent envelope (remaining_spawns=1) must be rejected
	// because dc-store already recorded 1 spawn for task-m1.
	if _, err := runner.Prepare(context.Background(), baseParams("run-2", "req-ok-2", valid)); err == nil {
		t.Fatal("expected second spawn exceeding durable ceiling to be rejected")
	}
}

func TestVerifyRunnerEnforcesBudgetCeilingAcrossRestarts(t *testing.T) {
	key := budgetTestKey()
	fixedNow := time.UnixMilli(1_900_000_000_000)

	h := newVerifyHarness(t, []string{"pkg/a.go compiles"}, func(deps *VerifyDeps) {
		deps.BudgetKey = &key
		deps.RequireBudgetEnvelope = true
		deps.Now = func() time.Time { return fixedNow }
	})

	startWith := func(runner *VerifyRunner, reqID, env string) error {
		raw, err := json.Marshal(VerifyTaskParams{
			RequestID:      reqID,
			ItemID:         "t",
			Worktree:       h.repo,
			Base:           h.base,
			Head:           h.base,
			BudgetEnvelope: env,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = runner.Start(context.Background(), raw)
		return err
	}

	// Missing envelope must be rejected with budget_refused.
	if err := startWith(h.runner, "v-missing", ""); err == nil {
		t.Fatal("expected missing budget envelope to be rejected")
	} else {
		var wbErr *store.WorkbenchError
		if !errors.As(err, &wbErr) || wbErr.Code != "budget_refused" {
			t.Fatalf("expected budget_refused WorkbenchError, got %v", err)
		}
	}

	// Wrong item_id must be rejected.
	wrongTask, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V: 1, RootTaskID: "other-task", RemainingDepth: 1, RemainingSpawns: 1, RemainingVerifications: 2,
		USDCeilingNano: 10_000_000_000, ExpiresAtMs: 2_000_000_000_000, Issuer: "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := startWith(h.runner, "v-wrong-task", wrongTask); err == nil {
		t.Fatal("expected mismatched root_task_id to be rejected")
	}

	// Valid envelope with remaining_verifications = 1.
	env, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V: 1, RootTaskID: "t", RemainingDepth: 1, RemainingSpawns: 1, RemainingVerifications: 1,
		USDCeilingNano: 10_000_000_000, ExpiresAtMs: 2_000_000_000_000, Issuer: "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := startWith(h.runner, "v-1", env); err != nil {
		t.Fatalf("expected first verification to succeed, got: %v", err)
	}

	// Simulate a Manvi sidecar restart: open a brand-new VerifyRunner backed by the same dc-store SQLite file.
	restartedClient := storeguard.NewClient(t, testsupport.DCStore(t), h.db)
	t.Cleanup(restartedClient.Close)
	restarted, err := NewVerifyRunner(VerifyDeps{
		Client:                restartedClient,
		Critic:                h.critic,
		Devmap:                func(context.Context, string) DevmapClient { return h.devmap },
		NewVerifier:           func(string, string, string) (devcouncil.PathChecker, error) { return passingChecker(), nil },
		VerifierBinary:        h.runner.deps.VerifierBinary,
		BudgetKey:             &key,
		RequireBudgetEnvelope: true,
		Now:                   func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })

	// A second verification for task "t" must be refused even after restart because 1 of 1 was already consumed.
	if err := startWith(restarted, "v-2", env); err == nil {
		t.Fatal("expected verification ceiling to persist across restart")
	} else {
		var wbErr *store.WorkbenchError
		if !errors.As(err, &wbErr) || wbErr.Code != "budget_refused" {
			t.Fatalf("expected budget_refused after restart, got %v", err)
		}
	}
}

type fakeRelayCreditAuthorizer struct {
	calls []RelayCreditAuthRequest
	res   RelayCreditAuthResult
	err   error
}

func (f *fakeRelayCreditAuthorizer) AuthorizeSpend(_ context.Context, req RelayCreditAuthRequest) (RelayCreditAuthResult, error) {
	f.calls = append(f.calls, req)
	return f.res, f.err
}

func TestBudgetEnvelopeUSDCeilingAttenuationAndRelayAuthorizer(t *testing.T) {
	key := budgetTestKey()
	claims := BudgetEnvelopeClaims{
		V:                      1,
		RootTaskID:             "task-usd-cap",
		RemainingDepth:         3,
		RemainingSpawns:        5,
		RemainingVerifications: 5,
		USDCeilingNano:         1_000_000_000, // $1.00
		ExpiresAtMs:            2_000_000_000_000,
		Issuer:                 "desktop",
	}
	tok, err := SignBudgetEnvelope(claims, key)
	if err != nil {
		t.Fatal(err)
	}

	// Attenuating spend decrements USDCeilingNano.
	child, _, err := AttenuateBudgetEnvelopeWithSpendAt(tok, 1, 400_000_000, key, 1_900_000_000_000)
	if err != nil {
		t.Fatalf("AttenuateBudgetEnvelopeWithSpendAt: %v", err)
	}
	if child.USDCeilingNano != 600_000_000 {
		t.Fatalf("child USDCeilingNano = %d, want 600000000", child.USDCeilingNano)
	}

	// Exceeding USDCeilingNano during attenuation fails closed.
	if _, _, err := AttenuateBudgetEnvelopeWithSpendAt(tok, 1, 1_000_000_001, key, 1_900_000_000_000); err == nil {
		t.Fatal("expected attenuation exceeding USDCeilingNano to fail")
	}

	// Verify authorizeBudgetEnvelope enforces SpendNano + EstimatedCostNano <= USDCeilingNano
	// and consults RelayCreditAuthorizer fail-closed.
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)

	runner, err := NewManagedRunner(t.Context(), client, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		return &managedTestSession{}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	runner.now = func() time.Time { return time.UnixMilli(1_900_000_000_000) }
	runner.SetBudgetKey(key)
	t.Cleanup(func() { _ = runner.Close() })

	auth := &fakeRelayCreditAuthorizer{
		res: RelayCreditAuthResult{Allowed: true, AuthorizedUSDCeilingNano: 1_000_000_000},
	}
	runner.SetCreditAuthorizer(auth)

	// First spawn of 600M nano succeeds and persists SpendNano in dc-store.
	childTok, err := runner.authorizeBudgetEnvelope(context.Background(), "spawn-1", tok, 600_000_000)
	if err != nil {
		t.Fatalf("first spawn within USD ceiling failed: %v", err)
	}
	childClaims, err := VerifyBudgetEnvelopeAt(childTok, key, 1_900_000_000_000)
	if err != nil {
		t.Fatalf("verify child token: %v", err)
	}
	if childClaims.USDCeilingNano != 400_000_000 {
		t.Fatalf("expected attenuated child USDCeilingNano=400000000, got %d", childClaims.USDCeilingNano)
	}
	consumed, err := ReadConsumedBudget(context.Background(), client, "task-usd-cap")
	if err != nil {
		t.Fatalf("ReadConsumedBudget: %v", err)
	}
	if consumed.SpendNano != 600_000_000 {
		t.Fatalf("durable SpendNano = %d, want 600000000", consumed.SpendNano)
	}

	// Second spawn requesting 500M nano (600M + 500M > 1000M) must be rejected.
	if _, err := runner.authorizeBudgetEnvelope(context.Background(), "spawn-2", tok, 500_000_000); err == nil {
		t.Fatal("expected spawn exceeding USDCeilingNano to be rejected")
	}

	// Relay authorizer error must fail closed even when within envelope ceiling.
	auth.err = errors.New("relay unavailable")
	if _, err := runner.authorizeBudgetEnvelope(context.Background(), "spawn-3", tok, 100_000_000); err == nil {
		t.Fatal("expected relay authorizer error to fail closed")
	}
}

func TestVerifyRunnerEnforcesUSDCeilingAndRelayAuthorizer(t *testing.T) {
	key := budgetTestKey()
	fixedNow := time.UnixMilli(1_900_000_000_000)
	auth := &fakeRelayCreditAuthorizer{
		res: RelayCreditAuthResult{Allowed: true, AuthorizedUSDCeilingNano: 1_000_000_000},
	}

	h := newVerifyHarness(t, []string{"pkg/a.go compiles"}, func(deps *VerifyDeps) {
		deps.BudgetKey = &key
		deps.RequireBudgetEnvelope = true
		deps.CreditAuthorizer = auth
		deps.Now = func() time.Time { return fixedNow }
	})

	env, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
		V: 1, RootTaskID: "t", RemainingDepth: 1, RemainingSpawns: 2, RemainingVerifications: 5,
		USDCeilingNano: 1_000_000_000, ExpiresAtMs: 2_000_000_000_000, Issuer: "desktop",
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	// First verification consuming 700M nano succeeds.
	if err := h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
		RequestID:         "v-usd-1",
		ItemID:            "t",
		BudgetEnvelope:    env,
		EstimatedCostNano: 700_000_000,
	}); err != nil {
		t.Fatalf("first verify within USD ceiling failed: %v", err)
	}

	// Second verification requesting 400M nano (700M + 400M > 1000M) must fail closed.
	err = h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
		RequestID:         "v-usd-2",
		ItemID:            "t",
		BudgetEnvelope:    env,
		EstimatedCostNano: 400_000_000,
	})
	var wbErr *store.WorkbenchError
	if !errors.As(err, &wbErr) || wbErr.Code != "budget_refused" {
		t.Fatalf("expected budget_refused when verify exceeds USDCeilingNano, got %v", err)
	}

	// Relay denial must fail closed even within remaining ceiling.
	auth.res = RelayCreditAuthResult{Allowed: false, ReasonCode: "insufficient_credits", Message: "no balance"}
	err = h.runner.authorizeVerifyBudget(context.Background(), VerifyTaskParams{
		RequestID:         "v-usd-3",
		ItemID:            "t",
		BudgetEnvelope:    env,
		EstimatedCostNano: 100_000_000,
	})
	if !errors.As(err, &wbErr) || wbErr.Code != "budget_refused" {
		t.Fatalf("expected budget_refused on relay credit denial, got %v", err)
	}
}
