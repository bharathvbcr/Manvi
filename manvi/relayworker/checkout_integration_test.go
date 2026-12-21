package relayworker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgateapp"
	"github.com/bharathvbcr/Manvi/manvi/internal/prreview"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func createBareMirrorFixture(t *testing.T, owner, repo string) (mirrorRoot, baseSHA, headSHA string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	workDir := t.TempDir()
	mirrorRoot = t.TempDir()
	bareDir := filepath.Join(mirrorRoot, owner, repo+".git")
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o755); err != nil {
		t.Fatal(err)
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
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

	runGit(workDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workDir, "add", ".")
	runGit(workDir, "commit", "-m", "base")
	baseSHA = runGit(workDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(workDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b + 1 }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workDir, "add", ".")
	runGit(workDir, "commit", "-m", "head")
	headSHA = runGit(workDir, "rev-parse", "HEAD")

	runGit(workDir, "clone", "--bare", workDir, bareDir)
	return mirrorRoot, baseSHA, headSHA
}

func writeFakeDCRedact(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	fakeRedact := filepath.Join(binDir, "dcredact")
	script := `#!/bin/sh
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
	if err := os.WriteFile(fakeRedact, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeRedact
}

func makeBudgetToken(t *testing.T, now time.Time) ([32]byte, string) {
	t.Helper()
	var budgetKey [32]byte
	for i := range budgetKey {
		budgetKey[i] = byte(i + 7)
	}
	tok, err := serve.SignBudgetEnvelope(serve.BudgetEnvelopeClaims{
		V:              1,
		RootTaskID:     "pr-review-integration",
		USDCeilingNano: 5_000_000_000,
		ExpiresAtMs:    uint64(now.Add(1 * time.Hour).UnixMilli()),
		Issuer:         "gitpulse-relay",
	}, budgetKey)
	if err != nil {
		t.Fatalf("SignBudgetEnvelope: %v", err)
	}
	return budgetKey, tok
}

func TestCheckoutPreparerRejectsPathTraversalAndBadScheme(t *testing.T) {
	if _, err := NewCheckoutPreparer(CheckoutConfig{CloneBaseURL: "http://github.com"}); err == nil {
		t.Fatalf("expected non-loopback http:// clone URL to be rejected")
	}
	if _, err := NewCheckoutPreparer(CheckoutConfig{CloneBaseURL: "https://token@github.com"}); err == nil {
		t.Fatalf("expected clone URL with embedded credentials to be rejected")
	}

	prep, err := NewCheckoutPreparer(CheckoutConfig{MirrorRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
	}
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	for _, tc := range []struct{ owner, repo string }{
		{"../etc", "passwd"},
		{"acme", "../secret"},
		{"acme/sub", "repo"},
	} {
		if _, _, err := prep(context.Background(), ReviewJob{
			Owner:   tc.owner,
			Repo:    tc.repo,
			BaseSHA: baseSHA,
			HeadSHA: headSHA,
		}); err == nil {
			t.Fatalf("expected path traversal %s/%s to be rejected", tc.owner, tc.repo)
		}
	}
}

func TestCheckoutPreparerMirrorAndCleanup(t *testing.T) {
	mirrorRoot, baseSHA, headSHA := createBareMirrorFixture(t, "acme", "calc")
	fakeRedact := writeFakeDCRedact(t)
	now := time.Unix(1760000500, 0)
	budgetKey, envToken := makeBudgetToken(t, now)

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	basePrep, err := NewCheckoutPreparer(CheckoutConfig{MirrorRoot: mirrorRoot})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
	}

	var (
		mu             sync.Mutex
		preparedPaths  []string
	)
	wrappedPrep := func(ctx context.Context, job ReviewJob) (string, func(), error) {
		p, fn, err := basePrep(ctx, job)
		if err == nil {
			mu.Lock()
			preparedPaths = append(preparedPaths, p)
			mu.Unlock()
		}
		return p, fn, err
	}

	provider := &fakeBedrockProvider{}
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewBedrock:   func() llm.Provider { return provider },
			RedactBinary: fakeRedact,
			BudgetKey:    &budgetKey,
			Now:          func() time.Time { return now },
			SigningKeyID: "worker-checkout-test",
			SigningKey:   priv,
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Module:          mod,
		PrepareCheckout: wrappedPrep,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	job := ReviewJob{
		Schema:         "devcouncil.pr_gate.review_dispatch/v1",
		JobID:          "job-checkout-1",
		InstallationID: 101,
		CheckRunID:     202,
		Owner:          "acme",
		Repo:           "calc",
		PullNumber:     7,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		Title:          "Test ephemeral checkout",
		// CheckoutPath intentionally empty — worker must prepare it.
		BudgetEnvelope: BudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			EnvelopeToken:   envToken,
		},
		EgressConsent: EgressConsent{
			Approved: true,
			Provider: serve.PRReviewEndpointAWSBedrock,
		},
	}

	// Success case: checkout prepared, review succeeds, temp dir removed.
	comp := worker.ExecuteJob(context.Background(), job)
	if comp.Error != "" {
		t.Fatalf("expected ExecuteJob success, got error: %s", comp.Error)
	}
	if len(preparedPaths) != 1 {
		t.Fatalf("expected 1 prepared checkout path, got %d", len(preparedPaths))
	}
	if _, statErr := os.Stat(preparedPaths[0]); !os.IsNotExist(statErr) {
		t.Fatalf("expected temporary checkout %q to be deleted after success, stat err=%v", preparedPaths[0], statErr)
	}

	// Failure case (mismatched egress consent): checkout prepared, review fails, temp dir still removed.
	failJob := job
	failJob.JobID = "job-checkout-2"
	failJob.EgressConsent.Provider = serve.PRReviewEndpointAnthropicAPI
	failComp := worker.ExecuteJob(context.Background(), failJob)
	if failComp.Error == "" {
		t.Fatalf("expected ExecuteJob to fail on mismatched egress consent")
	}
	if len(preparedPaths) != 2 {
		t.Fatalf("expected 2 prepared checkout paths, got %d", len(preparedPaths))
	}
	if _, statErr := os.Stat(preparedPaths[1]); !os.IsNotExist(statErr) {
		t.Fatalf("expected temporary checkout %q to be deleted after failure, stat err=%v", preparedPaths[1], statErr)
	}
}

func TestWorkerAnthropicAPIProviderRouting(t *testing.T) {
	mirrorRoot, baseSHA, headSHA := createBareMirrorFixture(t, "acme", "calc")
	fakeRedact := writeFakeDCRedact(t)
	now := time.Unix(1760000500, 0)
	budgetKey, envToken := makeBudgetToken(t, now)

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Mock Anthropic Messages API streaming endpoint.
	var anthropicCalls atomic.Int32
	mockAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		anthropicCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		replyJSON := `{"summary":"Anthropic review clean.","findings":[]}`
		deltaPayload, _ := json.Marshal(map[string]any{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{
				"type": "text_delta",
				"text": replyJSON,
			},
		})
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":100,\"output_tokens\":0}}}\n\n")
		_, _ = fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", deltaPayload)
		_, _ = fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":25}}\n\n")
		_, _ = fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer mockAnthropic.Close()

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-worker-0123456789")
	t.Setenv("ANTHROPIC_BASE_URL", mockAnthropic.URL)

	mod, cleanup, err := prreview.NewModule(prreview.ModuleConfig{
		Getenv: func(k string) string {
			if k == prreview.ProviderEnv {
				return "anthropic"
			}
			return ""
		},
		RedactBinary:          fakeRedact,
		RequireRedactBinary:   true,
		AllowBuiltinRedaction: false,
		AllowVerificationExec: false,
		SigningKeyID:          "worker-anthropic-test",
		SigningKey:            priv,
		BudgetKey:             &budgetKey,
		Now:                   func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("prreview.NewModule: %v", err)
	}
	defer cleanup()

	prep, err := NewCheckoutPreparer(CheckoutConfig{MirrorRoot: mirrorRoot})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
	}

	worker, err := NewWorker(WorkerConfig{
		Module:          mod,
		PrepareCheckout: prep,
		Cleanup:         cleanup,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	defer func() { _ = worker.Close() }()

	job := ReviewJob{
		Schema:         "devcouncil.pr_gate.review_dispatch/v1",
		JobID:          "job-anthropic-1",
		InstallationID: 303,
		CheckRunID:     404,
		Owner:          "acme",
		Repo:           "calc",
		PullNumber:     9,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		Title:          "Anthropic routed PR",
		BudgetEnvelope: BudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000,
			EnvelopeToken:   envToken,
		},
		EgressConsent: EgressConsent{
			Approved: true,
			Provider: serve.PRReviewEndpointAnthropicAPI,
		},
	}

	comp := worker.ExecuteJob(context.Background(), job)
	if comp.Error != "" {
		t.Fatalf("expected anthropic_api job to succeed, got error: %s", comp.Error)
	}
	if calls := anthropicCalls.Load(); calls < 2 {
		t.Fatalf("expected >= 2 Anthropic API calls without Bedrock fallback, got %d", calls)
	}
	if comp.Redaction != "dcredact" {
		t.Fatalf("expected redaction=dcredact, got %q", comp.Redaction)
	}
}

type fakeCallbackGitHubClient struct {
	mu      sync.Mutex
	updated []prgateapp.CheckRunRequest
}

func (f *fakeCallbackGitHubClient) CreateInstallationToken(_ context.Context, _ int64, _ string) (string, error) {
	return "ghs_test_callback_token", nil
}

func (f *fakeCallbackGitHubClient) CreateCheckRun(_ context.Context, _, _, _ string, req prgateapp.CheckRunRequest) (*prgateapp.CheckRunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated = append(f.updated, req)
	return &prgateapp.CheckRunResponse{ID: 9001}, nil
}

func (f *fakeCallbackGitHubClient) UpdateCheckRun(_ context.Context, _, _, _ string, id int64, req prgateapp.CheckRunRequest) (*prgateapp.CheckRunResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated = append(f.updated, req)
	return &prgateapp.CheckRunResponse{ID: id}, nil
}

func (f *fakeCallbackGitHubClient) ListOpenPullRequests(_ context.Context, _, _, _, _ string, _ int) ([]prgateapp.OpenPullRequest, error) {
	return nil, nil
}

func (f *fakeCallbackGitHubClient) ListPullRequestFiles(_ context.Context, _, _, _ string, _, _ int) ([]prgateapp.PullRequestFile, error) {
	return nil, nil
}

func (f *fakeCallbackGitHubClient) QuerySiblingPRs(_ context.Context, _, _, _, _ string, _, _ int) (prgateapp.SiblingDiscoverySnapshot, error) {
	return prgateapp.SiblingDiscoverySnapshot{}, nil
}

func TestWorkerCompletionPassesDevCouncilHandleReviewCallback(t *testing.T) {
	mirrorRoot, baseSHA, headSHA := createBareMirrorFixture(t, "acme", "calc")
	fakeRedact := writeFakeDCRedact(t)
	now := time.Unix(1760000500, 0)
	budgetKey, envToken := makeBudgetToken(t, now)

	const (
		keyID          = "manvi-worker-prod-key"
		callbackSecret = "shared_callback_hmac_secret"
	)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	trustedSigners, err := dc.NewReviewSigners(map[string]ed25519.PublicKey{keyID: pub})
	if err != nil {
		t.Fatalf("NewReviewSigners: %v", err)
	}

	prep, err := NewCheckoutPreparer(CheckoutConfig{MirrorRoot: mirrorRoot})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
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
		Module:          mod,
		PrepareCheckout: prep,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	job := ReviewJob{
		Schema:         "devcouncil.pr_gate.review_dispatch/v1",
		JobID:          "job-cb-e2e-1",
		InstallationID: 777,
		CheckRunID:     888,
		Owner:          "acme",
		Repo:           "calc",
		PullNumber:     42,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
		Title:          "Callback E2E",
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
		t.Fatalf("ExecuteJob error: %s", comp.Error)
	}

	gh := &fakeCallbackGitHubClient{}
	cbServer := prgateapp.NewServer(prgateapp.ServerConfig{
		WebhookSecret:        "whsec_test",
		GitHub:               gh,
		ReviewCallbackSecret: callbackSecret,
		ReviewSigners:        trustedSigners,
		Now:                  func() time.Time { return now },
	})
	defer cbServer.Shutdown(context.Background())

	raw, err := json.Marshal(comp)
	if err != nil {
		t.Fatalf("marshal completion: %v", err)
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	sig := ComputeRelaySignature(callbackSecret, http.MethodPost, prgateapp.DefaultReviewCallbackPath, ts, raw)

	req := httptest.NewRequest(http.MethodPost, prgateapp.DefaultReviewCallbackPath, bytes.NewReader(raw))
	req.Header.Set(HeaderAppTimestamp, ts)
	req.Header.Set(HeaderAppSignature, sig)
	rec := httptest.NewRecorder()
	cbServer.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 from handleReviewCallback, got %d: %s", rec.Code, rec.Body.String())
	}
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if len(gh.updated) != 1 {
		t.Fatalf("expected 1 GitHub Check Run update, got %d", len(gh.updated))
	}
	if gh.updated[0].Status != "completed" {
		t.Fatalf("expected completed check run, got %+v", gh.updated[0])
	}
}
