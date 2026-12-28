package relayworker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgateapp"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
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
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o750); err != nil {
		t.Fatal(err)
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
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
	if err := os.WriteFile(filepath.Join(workDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(workDir, "add", ".")
	runGit(workDir, "commit", "-m", "base")
	baseSHA = runGit(workDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(workDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b + 1 }\n"), 0o600); err != nil {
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
	if err := execfiletest.WriteFile(fakeRedact, []byte(script)); err != nil {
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
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcredact is a #!/bin/sh script, which Windows cannot start")
	}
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
		mu            sync.Mutex
		preparedPaths []string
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
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcredact is a #!/bin/sh script, which Windows cannot start")
	}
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

func (f *fakeCallbackGitHubClient) CreatePullRequestReview(_ context.Context, _, _, _ string, _ int, _ prgateapp.PullRequestReviewRequest) (*prgateapp.PullRequestReviewResponse, error) {
	return &prgateapp.PullRequestReviewResponse{}, nil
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
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcredact is a #!/bin/sh script, which Windows cannot start")
	}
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

// A worker that prepares its own checkout must ignore a relay-supplied
// checkout_path: the relay could otherwise aim the review at any directory on
// the worker host.
func TestWorkerWithPreparerIgnoresRelayCheckoutPath(t *testing.T) {
	hostDir := t.TempDir()
	var calls atomic.Int32
	var sawDeadline atomic.Bool
	prepare := func(ctx context.Context, _ ReviewJob) (string, func(), error) {
		calls.Add(1)
		_, ok := ctx.Deadline()
		sawDeadline.Store(ok)
		return "", nil, fmt.Errorf("preparer ran")
	}
	w, err := NewWorker(WorkerConfig{
		Module:          &serve.PRReviewModule{Deps: serve.PRReviewDeps{RedactBinary: "/usr/local/bin/dcredact"}},
		PrepareCheckout: prepare,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	job := ReviewJob{
		JobID:          "job-relay-path",
		Owner:          "acme",
		Repo:           "calc",
		PullNumber:     7,
		BaseSHA:        strings.Repeat("a", 40),
		HeadSHA:        strings.Repeat("b", 40),
		CheckoutPath:   hostDir,
		BudgetEnvelope: BudgetEnvelope{MaxSpendNanoUSD: 500_000_000, EnvelopeToken: "gpbe_signed"},
		EgressConsent:  EgressConsent{Approved: true, Provider: serve.PRReviewEndpointAWSBedrock},
	}
	comp := w.ExecuteJob(context.Background(), job)
	if calls.Load() != 1 {
		t.Fatalf("preparer calls = %d, want 1: a relay checkout_path must not bypass it", calls.Load())
	}
	if !strings.Contains(comp.Error, "prepare checkout: preparer ran") {
		t.Fatalf("completion error = %q, want the preparer's failure", comp.Error)
	}
	if !sawDeadline.Load() {
		t.Fatalf("preparer context has no deadline: an untrusted fetch must be bounded")
	}
}

// The git child that fetches an untrusted repository inherits only the shared
// git allowlist: no provider key, cloud credential, token or repository
// steering from the worker's own environment.
func TestSanitizedGitEnvWithholdsCredentialsAndSteering(t *testing.T) {
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "OPENAI_API_KEY",
		"GITHUB_TOKEN", "GH_TOKEN", "DEVCOUNCIL_APP_PRIVATE_KEY_FILE",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
	} {
		t.Setenv(name, "canary-"+strings.ToLower(name))
	}
	t.Setenv("GIT_ASKPASS", "/usr/local/bin/askpass")
	env := sanitizedGitEnv()
	got := map[string]string{}
	for _, entry := range env {
		k, v, _ := strings.Cut(entry, "=")
		if _, dup := got[k]; dup {
			t.Fatalf("%s appears twice in the git environment", k)
		}
		got[k] = v
		if strings.HasPrefix(v, "canary-") {
			t.Fatalf("%s reached the git child", k)
		}
	}
	for k, want := range map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_ASKPASS":         "",
		"SSH_ASKPASS":         "",
	} {
		if got[k] != want {
			t.Fatalf("%s = %q, want %q", k, got[k], want)
		}
	}
}

// A symlink in an untrusted PR is checked out as a plain file holding its
// target, so nothing reading the checkout can follow it off-tree.
func TestCheckoutPreparerChecksOutSymlinksAsPlainFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("canary-outside-the-checkout\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	mirrorRoot := t.TempDir()
	bareDir := filepath.Join(mirrorRoot, "acme", "links.git")
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "README"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA := runGit("rev-parse", "HEAD")
	if err := os.Symlink(outside, filepath.Join(workDir, "leak")); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "head")
	headSHA := runGit("rev-parse", "HEAD")
	runGit("clone", "--bare", workDir, bareDir)

	prep, err := NewCheckoutPreparer(CheckoutConfig{MirrorRoot: mirrorRoot})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
	}
	dir, cleanup, err := prep(context.Background(), ReviewJob{
		Owner: "acme", Repo: "links", PullNumber: 1, BaseSHA: baseSHA, HeadSHA: headSHA,
	})
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer cleanup()
	info, err := os.Lstat(filepath.Join(dir, "leak"))
	if err != nil {
		t.Fatalf("lstat leak: %v", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("leak was checked out as a symlink")
	}
	body, err := os.ReadFile(filepath.Join(dir, "leak"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "canary-outside-the-checkout") {
		t.Fatalf("reading the checkout followed the symlink off-tree")
	}
	// The checkout itself says so too: git run in it later must not call the
	// plain file a change.
	got, err := exec.CommandContext(t.Context(), "git", "-C", dir, "config", "--local", "core.symlinks").Output()
	if err != nil || strings.TrimSpace(string(got)) != "false" {
		t.Fatalf("core.symlinks = %q, %v", got, err)
	}
}

// indexlessDevmap has no index until one is built, and counts the builds.
type indexlessDevmap struct {
	serve.DevmapClient
	builds atomic.Int32
}

func (d *indexlessDevmap) Extended(context.Context, devmapext.Query) (devmap.AdvancedResult, error) {
	return devmap.AdvancedResult{}, errors.New(`devmap query is not ready (schema_relation="missing" reader_ready=false query_ready=false)`)
}

func (d *indexlessDevmap) Build(context.Context, time.Duration) (*devmap.BuildReport, error) {
	d.builds.Add(1)
	return &devmap.BuildReport{}, nil
}

func (d *indexlessDevmap) Seed(context.Context, devmap.SeedOptions) (*devmap.SeedReport, error) {
	return nil, errors.New("no seed")
}

func (d *indexlessDevmap) BuildSeedFrom(context.Context, string, time.Duration) (*devmap.BuildReport, error) {
	return nil, errors.New("no seed")
}

// The index is built in a checkout the worker prepared and nowhere else: a path
// the relay named is somebody's directory, and a build writes into it.
func TestWorkerBuildsAnIndexOnlyInItsOwnCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcredact is a #!/bin/sh script, which Windows cannot start")
	}
	mirrorRoot, baseSHA, headSHA := createBareMirrorFixture(t, "acme", "calc")
	fakeRedact := writeFakeDCRedact(t)
	now := time.Unix(1760000500, 0)
	budgetKey, envToken := makeBudgetToken(t, now)
	prep, err := NewCheckoutPreparer(CheckoutConfig{MirrorRoot: mirrorRoot})
	if err != nil {
		t.Fatal(err)
	}
	relayDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mirrorRoot, "acme", "calc.git"), filepath.Join(relayDir, "origin.git")); err != nil {
		t.Fatal(err)
	}
	clone := exec.CommandContext(t.Context(), "git", "clone", "--quiet", "origin.git", "checkout")
	clone.Dir = relayDir
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	relayPath := filepath.Join(relayDir, "checkout")
	for _, c := range []struct {
		name    string
		prepare CheckoutPreparer
		path    string
		builds  int32
	}{
		{"prepared by the worker", prep, "", 1},
		{"named by the relay", nil, relayPath, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dm := &indexlessDevmap{}
			asked := false
			w, err := NewWorker(WorkerConfig{
				PrepareCheckout: c.prepare,
				Module: &serve.PRReviewModule{Deps: serve.PRReviewDeps{
					NewBedrock:   func() llm.Provider { return &fakeBedrockProvider{} },
					RedactBinary: fakeRedact,
					BudgetKey:    &budgetKey,
					Now:          func() time.Time { return now },
					Devmap:       func(context.Context, string) serve.DevmapClient { asked = true; return dm },
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			w.ExecuteJob(context.Background(), ReviewJob{
				JobID: "job-index", Owner: "acme", Repo: "calc", PullNumber: 7, BaseSHA: baseSHA, HeadSHA: headSHA, CheckoutPath: c.path,
				BudgetEnvelope: BudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, EnvelopeToken: envToken},
				EgressConsent:  EgressConsent{Approved: true, Provider: serve.PRReviewEndpointAWSBedrock},
			})
			if !asked {
				t.Fatal("the review never asked for a DevMap client")
			}
			if got := dm.builds.Load(); got != c.builds {
				t.Fatalf("index builds = %d, want %d", got, c.builds)
			}
		})
	}
}
