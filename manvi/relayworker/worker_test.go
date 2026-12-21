package relayworker

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

type fakeLLMStream struct {
	text string
	sent bool
}

func (s *fakeLLMStream) Next() (llm.Chunk, error) {
	if s.sent {
		return llm.Chunk{}, io.EOF
	}
	s.sent = true
	return llm.Chunk{Kind: llm.ChunkText, Text: s.text}, nil
}

func (s *fakeLLMStream) Response() (llm.Response, error) {
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: s.text}},
		},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 120, OutputTokens: 32},
	}, nil
}

func (s *fakeLLMStream) Close() error { return nil }

type fakeBedrockProvider struct {
	mu       sync.Mutex
	calls    int
	requests []llm.Request
	reply    string
}

func (p *fakeBedrockProvider) Name() string { return "bedrock" }

func (p *fakeBedrockProvider) AttemptGateSupported() bool { return true }

func (p *fakeBedrockProvider) Capability(model string) (llm.Capability, bool) {
	if c, ok := bedrock.Capability(model); ok {
		return c, true
	}
	return llm.Capability{
		ContextWindow:   200000,
		MaxOutputTokens: 4096,
	}, true
}

func (p *fakeBedrockProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.calls++
	p.requests = append(p.requests, req)
	reply := p.reply
	p.mu.Unlock()
	if reply == "" {
		reply = `{"summary":"No blocking issues found.","findings":[]}`
	}
	return &fakeLLMStream{text: reply}, nil
}

func (p *fakeBedrockProvider) Calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func TestValidateJobFailClosed(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)

	valid := ReviewJob{
		Owner:          "acme",
		Repo:           "payments",
		PullNumber:     42,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		BudgetEnvelope: BudgetEnvelope{MaxSpendNanoUSD: 500_000_000, EnvelopeToken: "gpbe_signed"},
		EgressConsent:  EgressConsent{Approved: true, Provider: serve.PRReviewEndpointAWSBedrock},
	}
	if err := ValidateJob(valid); err != nil {
		t.Fatalf("expected valid job to pass, got %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*ReviewJob)
	}{
		{"zero_budget", func(j *ReviewJob) { j.BudgetEnvelope.MaxSpendNanoUSD = 0 }},
		{"missing_envelope_token", func(j *ReviewJob) { j.BudgetEnvelope.EnvelopeToken = "" }},
		{"unapproved_egress", func(j *ReviewJob) { j.EgressConsent.Approved = false }},
		{"invalid_provider", func(j *ReviewJob) { j.EgressConsent.Provider = "bedrock-custom" }},
		{"bad_base_sha", func(j *ReviewJob) { j.BaseSHA = "not-a-sha" }},
		{"missing_owner", func(j *ReviewJob) { j.Owner = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := valid
			tc.mutate(&j)
			if err := ValidateJob(j); err == nil {
				t.Fatalf("expected ValidateJob to reject %s", tc.name)
			}
		})
	}
}

func TestMapSliceToDevMapSlices(t *testing.T) {
	job := ReviewJob{
		InternalReviewSlice: &devmap.SlicePRResult{
			Symbols: []devmap.SliceSymbol{
				{
					QualifiedName: "billing/engine.go::CalculateTax",
					FilePath:      "billing/engine.go",
					Body:          "func CalculateTax() int { return 42 }",
				},
			},
			Hunks: []devmap.SliceHunk{
				{
					FilePath: "billing/engine.go",
					Patch:    "@@ -1,1 +1,1 @@\n-old\n+new",
				},
			},
			Callers: []devmap.SliceContextSymbol{
				{
					QualifiedName: "billing/handler.go::Checkout",
					FilePath:      "billing/engine.go",
				},
			},
		},
	}
	slices := MapSliceToDevMapSlices(job)
	if len(slices) != 1 {
		t.Fatalf("expected 1 mapped slice, got %d", len(slices))
	}
	if slices[0].Path != "billing/engine.go" {
		t.Fatalf("unexpected path %q", slices[0].Path)
	}
	if len(slices[0].ImpactedSymbols) != 1 || slices[0].ImpactedSymbols[0] != "billing/engine.go::CalculateTax" {
		t.Fatalf("unexpected impacted symbols: %+v", slices[0].ImpactedSymbols)
	}
	if len(slices[0].Callers) != 1 || slices[0].Callers[0] != "billing/handler.go::Checkout" {
		t.Fatalf("unexpected callers: %+v", slices[0].Callers)
	}
	if !strings.Contains(slices[0].Snippet, "CalculateTax") || !strings.Contains(slices[0].Snippet, "+new") {
		t.Fatalf("expected snippet to contain symbol body and hunk patch, got %q", slices[0].Snippet)
	}
}

func TestCheckCredentialIsolationRejectsGitHubTokens(t *testing.T) {
	cleanEnv := func(string) string { return "" }
	if err := CheckCredentialIsolation(cleanEnv); err != nil {
		t.Fatalf("expected clean env to pass, got %v", err)
	}
	for _, key := range []string{"GITHUB_TOKEN", "GH_TOKEN", "DEVCOUNCIL_APP_PRIVATE_KEY_FILE"} {
		err := CheckCredentialIsolation(func(k string) string {
			if k == key {
				return "secret_value"
			}
			return ""
		})
		if err == nil {
			t.Fatalf("expected CheckCredentialIsolation to reject %s", key)
		}
	}
}

func TestNewWorkerRequiresPinnedDCRedactAndEnforcesSecurityInvariants(t *testing.T) {
	if _, err := NewWorker(WorkerConfig{
		Module: &serve.PRReviewModule{},
	}); err == nil {
		t.Fatalf("expected NewWorker to fail closed without pinned dcredact binary")
	}

	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			RedactBinary:          "/usr/local/bin/dcredact",
			AllowBuiltinRedaction: true,
			AllowVerificationExec: true,
		},
	}
	w, err := NewWorker(WorkerConfig{Module: mod})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if w == nil {
		t.Fatalf("expected non-nil worker")
	}
	if !mod.Deps.RequireRedactBinary || mod.Deps.AllowBuiltinRedaction || mod.Deps.AllowVerificationExec {
		t.Fatalf("expected NewWorker to enforce RequireRedactBinary=true, AllowBuiltinRedaction=false, AllowVerificationExec=false")
	}
	if mod.Deps.Timeout != DefaultReviewTimeout {
		t.Fatalf("expected 20m review timeout, got %v", mod.Deps.Timeout)
	}
}

func TestWorkerProcessOneEndToEndWithSignedRecordAndBudgetEnvelope(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	// Build a minimal git repo with base..head commits.
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b + 0 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")

	// Fake pinned dcredact binary outside repoDir that emits dcredact's JSON envelope.
	binDir := t.TempDir()
	fakeRedact := filepath.Join(binDir, "dcredact")
	fakeRedactScript := `#!/bin/sh
python3 -c '
import sys, json
req = json.loads(sys.stdin.read())
t = req["text"]
print(json.dumps({
    "ok": True,
    "id": "dcredact",
    "component": "dc-redact",
    "schema_version": 1,
    "redaction_ran": True,
    "text": t,
    "redacted_lines": 0,
    "redacted_spans": 0,
    "kinds": [],
    "input_bytes": len(t.encode("utf-8")),
    "output_bytes": len(t.encode("utf-8")),
}))
'
`
	if err := os.WriteFile(fakeRedact, []byte(fakeRedactScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Sign a real budget envelope token and Ed25519 review signing key.
	now := time.Unix(1760000500, 0)
	var budgetKey [32]byte
	for i := range budgetKey {
		budgetKey[i] = byte(i + 1)
	}
	envToken, err := serve.SignBudgetEnvelope(serve.BudgetEnvelopeClaims{
		V:              1,
		RootTaskID:     "pr-review-42",
		USDCeilingNano: 5_000_000_000,
		ExpiresAtMs:    uint64(now.Add(1 * time.Hour).UnixMilli()),
		Issuer:         "gitpulse-relay",
	}, budgetKey)
	if err != nil {
		t.Fatalf("SignBudgetEnvelope: %v", err)
	}

	const keyID = "manvi-worker-test-1"
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signersRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(signersRoot, ".devcouncil"), 0o755); err != nil {
		t.Fatal(err)
	}
	signersJSON := `{"signers":[{"key_id":"` + keyID + `","public_key":"` + base64.StdEncoding.EncodeToString(pub) + `"}]}`
	if err := os.WriteFile(filepath.Join(signersRoot, ".devcouncil", "review_signers.json"), []byte(signersJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	trustedSigners, err := dc.LoadReviewSigners(signersRoot)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}

	const workerSecret = "worker_hmac_secret_test"
	job := ReviewJob{
		Schema:         "devcouncil.pr_gate.review_dispatch/v1",
		JobID:          "job-e2e-42",
		InstallationID: 777,
		CheckRunID:     888,
		Owner:          "acme",
		Repo:           "calc",
		PullNumber:     42,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		Title:          "No-op add",
		CheckoutPath:   repoDir,
		DevMapSlices: []serve.PRDevMapSlice{
			{
				Path:            "calc.go",
				ImpactedSymbols: []string{"calc.go::Add"},
				Snippet:         "func Add(a, b int) int { return a + b + 0 }",
			},
		},
		BudgetEnvelope: BudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			EnvelopeToken:   envToken,
		},
		EgressConsent: EgressConsent{
			Approved: true,
			Provider: serve.PRReviewEndpointAWSBedrock,
		},
	}

	var (
		mu            sync.Mutex
		claimed       bool
		claimSigOK    bool
		completeSigOK bool
		gotCompletion *ReviewCompletion
	)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		ok := VerifyRelaySignature(workerSecret, r.Method, r.URL.Path, r.Header.Get(HeaderAppTimestamp), raw, r.Header.Get(HeaderAppSignature))
		switch r.URL.Path {
		case DefaultClaimPath:
			mu.Lock()
			claimSigOK = ok
			if claimed {
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			claimed = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(job)
		case DefaultCompletePath:
			var comp ReviewCompletion
			_ = json.Unmarshal(raw, &comp)
			mu.Lock()
			completeSigOK = ok
			gotCompletion = &comp
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer relaySrv.Close()

	provider := &fakeBedrockProvider{}
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewBedrock:   func() llm.Provider { return provider },
			RedactBinary: fakeRedact,
			BudgetKey:    &budgetKey,
			Now:          func() time.Time { return now },
			SigningKeyID: keyID,
			SigningKey:   priv,
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Queue: &HTTPRelayClient{
			BaseURL:      relaySrv.URL,
			WorkerSecret: workerSecret,
			WorkerID:     "worker-1",
			HTTPClient:   relaySrv.Client(),
			Now:          func() time.Time { return now },
		},
		Module: mod,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessOne(context.Background())
	if err != nil || !processed {
		t.Fatalf("ProcessOne: processed=%v err=%v", processed, err)
	}
	// Second poll sees 204 No Content.
	processed2, err := worker.ProcessOne(context.Background())
	if err != nil || processed2 {
		t.Fatalf("second ProcessOne: processed=%v err=%v", processed2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !claimSigOK || !completeSigOK {
		t.Fatalf("expected valid HMAC signatures on claim (%v) and complete (%v)", claimSigOK, completeSigOK)
	}
	if gotCompletion == nil {
		t.Fatalf("expected completion to be submitted to relay")
	}
	if gotCompletion.Error != "" {
		t.Fatalf("unexpected completion error: %s", gotCompletion.Error)
	}
	if gotCompletion.Redaction != "dcredact" {
		t.Fatalf("expected redaction=dcredact, got %q", gotCompletion.Redaction)
	}
	if err := gotCompletion.ReviewRecord.Validate(); err != nil {
		t.Fatalf("ReviewRecord.Validate failed: %v", err)
	}
	if err := gotCompletion.ReviewRecord.VerifySignature(trustedSigners); err != nil {
		t.Fatalf("ReviewRecord.VerifySignature failed: %v", err)
	}
	if provider.Calls() < 2 {
		t.Fatalf("expected at least 2 independent reviewer LLM calls, got %d (reviewers=%+v summary=%q)", provider.Calls(), gotCompletion.ReviewRecord.Reviewers, gotCompletion.Summary)
	}

	// Verify untrusted PR safety: BuildPRReviewParams forces RunAffectedTests=false, RequiredChecks=nil, AutoFix=nil.
	params := BuildPRReviewParams(job, repoDir)
	if params.RunAffectedTests == nil || *params.RunAffectedTests {
		t.Fatalf("expected RunAffectedTests to be explicitly false")
	}
	if len(params.RequiredChecks) != 0 || params.AutoFix != nil {
		t.Fatalf("expected RequiredChecks empty and AutoFix nil")
	}
}

func TestWorkerExecuteJobWithRepoCacheLeaseCleanup(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	archiveBytes, baseSHA, headSHA := buildTestGitRepoArchive(t)

	const (
		repoCacheSecret = "repocache_worker_hmac_test"
		leaseToken      = "v1.test-lease-payload.test-sig"
	)
	var redeemCalls int
	repoCacheSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DefaultRepoCacheRedeemPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if !VerifyRelaySignature(repoCacheSecret, r.Method, r.URL.Path, r.Header.Get(HeaderAppTimestamp), raw, r.Header.Get(HeaderAppSignature)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		redeemCalls++
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(archiveBytes)
	}))
	defer repoCacheSrv.Close()

	fakeRedact := filepath.Join(t.TempDir(), "dcredact")
	fakeRedactScript := `#!/bin/sh
python3 -c '
import sys, json
req = json.loads(sys.stdin.read())
t = req["text"]
print(json.dumps({
    "ok": True,
    "id": "dcredact",
    "component": "dc-redact",
    "schema_version": 1,
    "redaction_ran": True,
    "text": t,
    "redacted_lines": 0,
    "redacted_spans": 0,
    "kinds": [],
    "input_bytes": len(t.encode("utf-8")),
    "output_bytes": len(t.encode("utf-8")),
}))
'
`
	if err := os.WriteFile(fakeRedact, []byte(fakeRedactScript), 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1760000500, 0)
	var budgetKey [32]byte
	for i := range budgetKey {
		budgetKey[i] = byte(i + 7)
	}
	envToken, err := serve.SignBudgetEnvelope(serve.BudgetEnvelopeClaims{
		V:              1,
		RootTaskID:     "pr-review-lease-99",
		USDCeilingNano: 5_000_000_000,
		ExpiresAtMs:    uint64(now.Add(1 * time.Hour).UnixMilli()),
		Issuer:         "gitpulse-relay",
	}, budgetKey)
	if err != nil {
		t.Fatalf("SignBudgetEnvelope: %v", err)
	}

	const keyID = "manvi-worker-lease-test"
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}

	ephemeralRoot := t.TempDir()
	cacheClient := &RepoCacheClient{
		BaseURL:      repoCacheSrv.URL,
		WorkerSecret: repoCacheSecret,
		HTTPClient:   repoCacheSrv.Client(),
		WorkDir:      ephemeralRoot,
		Now:          func() time.Time { return now },
	}
	var preparedDir string
	wrappedPreparer := func(ctx context.Context, job ReviewJob) (string, func(), error) {
		dir, cleanup, err := cacheClient.PrepareCheckout(ctx, job)
		preparedDir = dir
		return dir, cleanup, err
	}

	provider := &fakeBedrockProvider{}
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewBedrock:   func() llm.Provider { return provider },
			RedactBinary: fakeRedact,
			BudgetKey:    &budgetKey,
			Now:          func() time.Time { return now },
			SigningKeyID: keyID,
			SigningKey:   priv,
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Queue:           &HTTPRelayClient{BaseURL: "http://127.0.0.1:1", WorkerSecret: "unused"},
		Module:          mod,
		PrepareCheckout: wrappedPreparer,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	job := ReviewJob{
		Schema:                 "devcouncil.pr_gate.review_dispatch/v1",
		JobID:                  "job-lease-99",
		InstallationID:         777,
		CheckRunID:             999,
		Owner:                  "acme",
		Repo:                   "calc",
		PullNumber:             99,
		BaseSHA:                baseSHA,
		HeadSHA:                headSHA,
		Title:                  "Lease checkout review",
		CheckoutLeaseToken:     leaseToken,
		CheckoutLeaseExpiresAt: now.Add(20 * time.Minute).UTC().Format(time.RFC3339),
		BudgetEnvelope: BudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			EnvelopeToken:   envToken,
		},
		EgressConsent: EgressConsent{
			Approved: true,
			Provider: serve.PRReviewEndpointAWSBedrock,
		},
	}

	comp := worker.ExecuteJob(context.Background(), job)
	if comp.Error != "" {
		t.Fatalf("ExecuteJob unexpected error: %s", comp.Error)
	}
	if redeemCalls != 1 {
		t.Fatalf("expected 1 repo-cache redeem call, got %d", redeemCalls)
	}
	if preparedDir == "" {
		t.Fatalf("expected PrepareCheckout to return an ephemeral directory")
	}
	if _, err := os.Stat(preparedDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral checkout directory %s to be deleted after ExecuteJob, stat err=%v", preparedDir, err)
	}
	if err := comp.ReviewRecord.Validate(); err != nil {
		t.Fatalf("ReviewRecord.Validate failed: %v", err)
	}
}
