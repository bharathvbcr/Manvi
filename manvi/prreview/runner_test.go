package prreview

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgateapp"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func encodeEventStreamFrame(payload []byte) []byte {
	totalLen := uint32(12 + len(payload) + 4)
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, totalLen)
	_ = binary.Write(&buf, binary.BigEndian, uint32(0))
	preludeCRC := crc32.ChecksumIEEE(buf.Bytes())
	_ = binary.Write(&buf, binary.BigEndian, preludeCRC)
	_, _ = buf.Write(payload)
	msgCRC := crc32.ChecksumIEEE(buf.Bytes())
	_ = binary.Write(&buf, binary.BigEndian, msgCRC)
	return buf.Bytes()
}

func writeBedrockTextResponse(w http.ResponseWriter, text string, inTok, outTok int) {
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	deltaJSON, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"index": 0,
		"delta": map[string]string{"type": "text_delta", "text": text},
	})
	events := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":` + itoa(inTok) + `,"output_tokens":0}}}`,
		string(deltaJSON),
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":` + itoa(outTok) + `}}`,
		`{"type":"message_stop"}`,
	}
	for _, ev := range events {
		env, _ := json.Marshal(map[string]string{
			"bytes": base64.StdEncoding.EncodeToString([]byte(ev)),
		})
		_, _ = w.Write(encodeEventStreamFrame(env))
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// setupHTTPGitRepo creates a local git repo served over loopback HTTP smart/dumb
// git protocol via `git update-server-info` + http.FileServer so
// prepareIsolatedCheckout can fetch real commits over http://127.0.0.1.
type testGitRepo struct {
	serverURL string
	baseSHA   string
	head1SHA  string
	head2SHA  string
	closeFn   func()
}

func newTestGitRepo(t *testing.T) *testGitRepo {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	bare := filepath.Join(root, "repo.git")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}

	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(AllowlistedSubprocessEnv(root, root),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	git(work, "init", "--quiet")
	// Write a large unchanged file plus a small changed file to prove slicing reduction.
	largeBody := "package app\n\n// " + strings.Repeat("unchanged baseline code line\n// ", 300) + "\nfunc Baseline() int { return 1 }\n"
	if err := os.WriteFile(filepath.Join(work, "large.go"), []byte(largeBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "auth.go"), []byte("package app\n\nfunc Check(tok string) bool {\n\treturn tok != \"\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", ".")
	git(work, "commit", "--quiet", "-m", "base")
	baseSHA := git(work, "rev-parse", "HEAD")

	// Commit 1: modify large.go and auth.go.
	if err := os.WriteFile(filepath.Join(work, "large.go"), []byte(largeBody+"\nfunc Added1() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "auth.go"), []byte("package app\n\nfunc Check(tok string) bool {\n\t// TODO: validate signature\n\treturn len(tok) > 0\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", ".")
	git(work, "commit", "--quiet", "-m", "pr commit 1")
	head1SHA := git(work, "rev-parse", "HEAD")

	// Commit 2 (re-push): tiny 1-line tweak in auth.go only!
	if err := os.WriteFile(filepath.Join(work, "auth.go"), []byte("package app\n\nfunc Check(tok string) bool {\n\t// verify token length\n\treturn len(tok) >= 16\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", ".")
	git(work, "commit", "--quiet", "-m", "pr commit 2 incremental")
	head2SHA := git(work, "rev-parse", "HEAD")

	git(root, "clone", "--bare", "--quiet", work, bare)
	git(bare, "config", "http.uploadpack", "true")
	git(bare, "config", "uploadpack.allowAnySHA1InWant", "true")
	git(bare, "config", "uploadpack.allowReachableSHA1InWant", "true")

	gitExecPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	backendBin := filepath.Join(strings.TrimSpace(string(gitExecPath)), "git-http-backend")
	srv := httptest.NewServer(&cgi.Handler{
		Path: backendBin,
		Dir:  root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + root,
			"GIT_HTTP_EXPORT_ALL=1",
		},
	})
	return &testGitRepo{
		serverURL: srv.URL + "/repo.git",
		baseSHA:   baseSHA,
		head1SHA:  head1SHA,
		head2SHA:  head2SHA,
		closeFn:   srv.Close,
	}
}

type fakeGHClient struct {
	mu               sync.Mutex
	scopedTokenCalls []map[string]string
	commits          []prgateapp.BranchCommitRequest
	commitBranches   []string
}

func (f *fakeGHClient) CreateInstallationToken(_ context.Context, _ int64, _ string) (string, error) {
	return "ghs_read", nil
}
func (f *fakeGHClient) CreateScopedInstallationToken(_ context.Context, _ int64, _ string, perms map[string]string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make(map[string]string, len(perms))
	for k, v := range perms {
		cp[k] = v
	}
	f.scopedTokenCalls = append(f.scopedTokenCalls, cp)
	return "ghs_scoped_write", nil
}
func (f *fakeGHClient) CreateCheckRun(_ context.Context, _, _, _ string, _ prgateapp.CheckRunRequest) (*prgateapp.CheckRunResponse, error) {
	return &prgateapp.CheckRunResponse{ID: 1}, nil
}
func (f *fakeGHClient) UpdateCheckRun(_ context.Context, _, _, _ string, id int64, _ prgateapp.CheckRunRequest) (*prgateapp.CheckRunResponse, error) {
	return &prgateapp.CheckRunResponse{ID: id}, nil
}
func (f *fakeGHClient) CreatePullRequestReview(_ context.Context, _, _, _ string, _ int, _ prgateapp.PullRequestReviewRequest) (*prgateapp.PullRequestReviewResponse, error) {
	return &prgateapp.PullRequestReviewResponse{ID: 2}, nil
}
func (f *fakeGHClient) CreateBranchCommit(_ context.Context, _, _, _, branch string, req prgateapp.BranchCommitRequest) (*prgateapp.BranchCommitResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitBranches = append(f.commitBranches, branch)
	f.commits = append(f.commits, req)
	return &prgateapp.BranchCommitResponse{SHA: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}, nil
}

type fakePatchVerifier struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (v *fakePatchVerifier) VerifyWorktree(_ context.Context, _, _, _ string, _ []string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	return v.err
}

func testSigningKey(t *testing.T) (string, ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	return "manvi-test-key-1", pub, priv
}

func TestAllowlistedSubprocessEnvStripsHostAndBedrockSecrets(t *testing.T) {
	t.Setenv("DEVCOUNCIL_WEBHOOK_SECRET", "whsec_secret")
	t.Setenv("GITPULSE_PR_GATE_APP_SECRET", "relay_secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws_super_secret")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "bedrock_secret")
	t.Setenv("DEVCOUNCIL_APP_PRIVATE_KEY_FILE", "/etc/secrets/app.pem")

	env := AllowlistedSubprocessEnv("/tmp/home", "/tmp/tmp")
	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{
		"DEVCOUNCIL_WEBHOOK_SECRET",
		"GITPULSE_PR_GATE_APP_SECRET",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_BEARER_TOKEN_BEDROCK",
		"DEVCOUNCIL_APP_PRIVATE_KEY_FILE",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("allowlisted subprocess env leaked %s", forbidden)
		}
	}
}

func TestNewRunnerRejectsNonCostTieredBedrockAndSinglePersona(t *testing.T) {
	keyID, _, priv := testSigningKey(t)
	ledgerPath := filepath.Join(t.TempDir(), "ledger.json")

	if _, err := NewRunner(Config{
		BedrockConfig:     bedrock.Config{ServiceTier: "priority"},
		LedgerPath:        ledgerPath,
		SigningKeyID:      keyID,
		SigningPrivateKey: priv,
	}); err == nil {
		t.Fatal("expected priority tier to be rejected")
	}

	if _, err := NewRunner(Config{
		BedrockConfig:     bedrock.Config{ServiceTier: bedrock.TierFlex},
		Personas:          []PersonaSpec{{ID: "only-one", Persona: "solo"}},
		LedgerPath:        ledgerPath,
		SigningKeyID:      keyID,
		SigningPrivateKey: priv,
	}); err == nil {
		t.Fatal("expected single persona to be rejected (< MinIndependentReviewers)")
	}
}

func TestMeteredMultiPersonaBedrockFlexReviewSignsRecordAndSettlesBudget(t *testing.T) {
	repo := newTestGitRepo(t)
	defer repo.closeFn()

	var (
		callCount atomic.Int32
		mu        sync.Mutex
		tiers     []string
		prompts   []string
	)
	bedrockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := callCount.Add(1)
		mu.Lock()
		tiers = append(tiers, r.Header.Get("X-Amzn-Bedrock-Service-Tier"))
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 0 && len(body.Messages[0].Content) > 0 {
			prompts = append(prompts, body.Messages[0].Content[0].Text)
		}
		mu.Unlock()

		if idx == 1 {
			writeBedrockTextResponse(w, `{"summary":"Security review found weak token check.","findings":[{"severity":"blocker","path":"auth.go","line":4,"summary":"Missing HMAC check for token ghp_1234567890abcdefghij123456","comment":"Verify HMAC signature instead of length check."}]}`, 200, 80)
			return
		}
		writeBedrockTextResponse(w, `{"summary":"Correctness review found edge case.","findings":[{"severity":"major","path":"auth.go","line":5,"summary":"Empty whitespace token accepted","comment":"Trim whitespace before checking token."}]}`, 220, 75)
	}))
	defer bedrockSrv.Close()

	keyID, pub, priv := testSigningKey(t)
	ledgerPath := filepath.Join(t.TempDir(), "ledger.json")

	runner, err := NewRunner(Config{
		BedrockConfig: bedrock.Config{
			Region:          "us-east-1",
			Endpoint:        bedrockSrv.URL,
			ServiceTier:     bedrock.TierFlex,
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret-example",
			HTTPClient:      bedrockSrv.Client(),
		},
		LedgerPath:        ledgerPath,
		PerPRLimitNanoUSD: 500_000_000,
		DailyLimitNanoUSD: 5_000_000_000,
		SigningKeyID:      keyID,
		SigningPrivateKey: priv,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// Base (unmetered) request must skip without calling Bedrock.
	baseRes, err := runner.RunReview(context.Background(), prgateapp.ReviewRequest{
		Owner:       "acme",
		Repo:        "widget",
		CloneURL:    repo.serverURL,
		BaseSHA:     repo.baseSHA,
		HeadSHA:     repo.head1SHA,
		PullNumber:  42,
		Entitlement: prgateapp.EntitlementResult{Allowed: true, MeteredReview: false},
	})
	if err != nil || !baseRes.Skipped || callCount.Load() != 0 {
		t.Fatalf("expected unmetered request to skip without Bedrock calls: res=%+v err=%v calls=%d", baseRes, err, callCount.Load())
	}

	// Metered request runs >= 2 independent personas, settles budget, signs record, scrubs output.
	res, err := runner.RunReview(context.Background(), prgateapp.ReviewRequest{
		Owner:        "acme",
		Repo:         "widget",
		CloneURL:     repo.serverURL,
		BaseSHA:      repo.baseSHA,
		HeadSHA:      repo.head1SHA,
		PullNumber:   42,
		Entitlement:  prgateapp.EntitlementResult{Allowed: true, MeteredReview: true, MaxSpendNanoUSD: 400_000_000},
		Stage1Report: prgate.Report{Outcome: prgate.OutcomeSuccess},
	})
	if err != nil {
		t.Fatalf("RunReview metered failed: %v", err)
	}
	if res.Skipped || res.Record == nil {
		t.Fatalf("expected non-skipped ReviewResult with signed record, got %+v", res)
	}
	if callCount.Load() != 2 {
		t.Fatalf("expected 2 independent Bedrock persona calls, got %d", callCount.Load())
	}
	mu.Lock()
	tiersSnap := append([]string(nil), tiers...)
	mu.Unlock()
	for _, tier := range tiersSnap {
		if tier != bedrock.TierFlex {
			t.Fatalf("expected Bedrock flex tier, got %q", tier)
		}
	}
	if res.Record.CompletedReviewers() < dc.MinIndependentReviewers {
		t.Fatalf("expected >= %d completed reviewers, got %d", dc.MinIndependentReviewers, res.Record.CompletedReviewers())
	}
	if res.Record.Isolation.Probe != dc.IsolationPassed {
		t.Fatalf("expected IsolationPassed, got %q", res.Record.Isolation.Probe)
	}

	// Verify Ed25519 signature against trusted signer public key.
	signersDir := t.TempDir()
	signerLine, err := dc.PublicSignerLine(keyID, priv)
	if err != nil {
		t.Fatalf("PublicSignerLine: %v", err)
	}
	_ = pub
	if err := os.MkdirAll(filepath.Join(signersDir, ".devcouncil"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signersDir, dc.ReviewSignersRel), []byte(`{"signers":[`+signerLine+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	trusted, err := dc.LoadReviewSigners(signersDir)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}
	if err := res.Record.VerifySignature(trusted); err != nil {
		t.Fatalf("VerifySignature failed: %v", err)
	}

	// Verify secrets were scrubbed in record findings.
	for _, f := range res.Record.Findings {
		if strings.Contains(f.Summary, "ghp_1234567890") {
			t.Fatalf("expected secret in finding summary to be scrubbed, got %q", f.Summary)
		}
	}

	// Verify spend was settled in budget.Ledger.
	if res.SettledNanoUSD <= 0 {
		t.Fatalf("expected positive SettledNanoUSD, got %d", res.SettledNanoUSD)
	}
	snap, err := budget.Inspect(context.Background(), ledgerPath)
	if err != nil {
		t.Fatalf("budget.Inspect: %v", err)
	}
	if snap.Settled != 2 || snap.SpentNanoUSD != res.SettledNanoUSD {
		t.Fatalf("unexpected ledger snapshot: settled=%d spent=%d res=%d", snap.Settled, snap.SpentNanoUSD, res.SettledNanoUSD)
	}

	// Incremental re-push (head2SHA after head1SHA) should analyze only auth.go (not large.go).
	res2, err := runner.RunReview(context.Background(), prgateapp.ReviewRequest{
		Owner:           "acme",
		Repo:            "widget",
		CloneURL:        repo.serverURL,
		BaseSHA:         repo.baseSHA,
		HeadSHA:         repo.head2SHA,
		PreviousHeadSHA: repo.head1SHA,
		PullNumber:      42,
		Entitlement:     prgateapp.EntitlementResult{Allowed: true, MeteredReview: true},
	})
	if err != nil {
		t.Fatalf("RunReview incremental failed: %v", err)
	}
	if !strings.Contains(res2.Summary, "incremental re-push") {
		t.Fatalf("expected incremental re-push summary, got %q", res2.Summary)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) < 4 {
		t.Fatalf("expected 4 prompts across 2 runs, got %d", len(prompts))
	}
	// Incremental prompt must exclude large.go and be smaller than full PR prompt.
	if strings.Contains(prompts[2], "large.go") {
		t.Fatalf("expected incremental re-push prompt to omit untouched large.go")
	}
}

func TestOptInAutoFixVerifiesBeforePushAndRefusesForks(t *testing.T) {
	repo := newTestGitRepo(t)
	defer repo.closeFn()

	var callCount atomic.Int32
	bedrockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callCount.Add(1)
		if n <= 2 {
			writeBedrockTextResponse(w, `{"summary":"Found weak check","findings":[{"severity":"major","path":"auth.go","line":4,"summary":"Check token length","comment":"Require >= 16 bytes"}]}`, 150, 60)
			return
		}
		// 3rd call is the auto-fix patch generation.
		writeBedrockTextResponse(w, `{"commit_message":"fix: enforce minimum token length","files":[{"path":"auth.go","content":"package app\n\nfunc Check(tok string) bool {\n\treturn len(tok) >= 16\n}\n"}]}`, 180, 90)
	}))
	defer bedrockSrv.Close()

	keyID, _, priv := testSigningKey(t)
	ledgerPath := filepath.Join(t.TempDir(), "ledger.json")
	verifier := &fakePatchVerifier{}
	gh := &fakeGHClient{}

	runner, err := NewRunner(Config{
		BedrockConfig: bedrock.Config{
			Region:          "us-east-1",
			Endpoint:        bedrockSrv.URL,
			ServiceTier:     bedrock.TierBatch,
			AccessKeyID:     "AKIAEXAMPLE",
			SecretAccessKey: "secret-example",
			HTTPClient:      bedrockSrv.Client(),
		},
		LedgerPath:        ledgerPath,
		SigningKeyID:      keyID,
		SigningPrivateKey: priv,
		AutoFixEnabled:    true,
		PatchVerifier:     verifier,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	// 1. Fork PR must NEVER mint contents:write or push a commit.
	forkRes, err := runner.RunReview(context.Background(), prgateapp.ReviewRequest{
		Owner:          "acme",
		Repo:           "widget",
		CloneURL:       repo.serverURL,
		InstallationID: 777,
		BaseSHA:        repo.baseSHA,
		HeadSHA:        repo.head1SHA,
		HeadRef:        "feat/fork-branch",
		PullNumber:     50,
		IsFork:         true,
		Entitlement:    prgateapp.EntitlementResult{Allowed: true, MeteredReview: true, AutoFixAllowed: true},
		GitHub:         gh,
	})
	if err != nil {
		t.Fatalf("fork RunReview: %v", err)
	}
	if forkRes.AutoFixCommitSHA != "" || len(gh.commits) != 0 || len(gh.scopedTokenCalls) != 0 {
		t.Fatalf("fork PR must never push auto-fix or mint contents:write: sha=%q commits=%d tokens=%+v", forkRes.AutoFixCommitSHA, len(gh.commits), gh.scopedTokenCalls)
	}

	// 2. Non-fork PR with failing verification must NOT mint contents:write or push.
	callCount.Store(0)
	verifier.err = errors.New("dcverify found blocking issue")
	failRes, err := runner.RunReview(context.Background(), prgateapp.ReviewRequest{
		Owner:          "acme",
		Repo:           "widget",
		CloneURL:       repo.serverURL,
		InstallationID: 777,
		BaseSHA:        repo.baseSHA,
		HeadSHA:        repo.head1SHA,
		HeadRef:        "feat/non-fork",
		PullNumber:     51,
		IsFork:         false,
		Entitlement:    prgateapp.EntitlementResult{Allowed: true, MeteredReview: true, AutoFixAllowed: true},
		GitHub:         gh,
	})
	if err != nil {
		t.Fatalf("failing-verify RunReview: %v", err)
	}
	if failRes.AutoFixCommitSHA != "" || len(gh.commits) != 0 || len(gh.scopedTokenCalls) != 0 {
		t.Fatalf("unverified patch must never push or mint contents:write: sha=%q commits=%d tokens=%+v", failRes.AutoFixCommitSHA, len(gh.commits), gh.scopedTokenCalls)
	}

	// 3. Non-fork PR with passing verification mints contents:write and pushes 1 commit.
	callCount.Store(0)
	verifier.err = nil
	okRes, err := runner.RunReview(context.Background(), prgateapp.ReviewRequest{
		Owner:          "acme",
		Repo:           "widget",
		CloneURL:       repo.serverURL,
		InstallationID: 777,
		BaseSHA:        repo.baseSHA,
		HeadSHA:        repo.head1SHA,
		HeadRef:        "feat/non-fork",
		PullNumber:     52,
		IsFork:         false,
		Entitlement:    prgateapp.EntitlementResult{Allowed: true, MeteredReview: true, AutoFixAllowed: true},
		GitHub:         gh,
	})
	if err != nil {
		t.Fatalf("passing-verify RunReview: %v", err)
	}
	if okRes.AutoFixCommitSHA != "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" {
		t.Fatalf("expected verified auto-fix commit SHA, got %q", okRes.AutoFixCommitSHA)
	}
	if len(gh.scopedTokenCalls) != 1 || gh.scopedTokenCalls[0]["contents"] != "write" || len(gh.scopedTokenCalls[0]) != 1 {
		t.Fatalf("expected single contents:write scoped token call, got %+v", gh.scopedTokenCalls)
	}
	if len(gh.commits) != 1 || gh.commitBranches[0] != "feat/non-fork" {
		t.Fatalf("expected 1 branch commit to feat/non-fork, got %d (%v)", len(gh.commits), gh.commitBranches)
	}
}

func TestWriteWorktreeFileNoFollowRejectsSymlinkEscape(t *testing.T) {
	outsideDir := t.TempDir()
	hostFile := filepath.Join(outsideDir, "host.txt")
	if err := os.WriteFile(hostFile, []byte("original-host-content"), 0o600); err != nil {
		t.Fatal(err)
	}

	wtDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(wtDir, "linkdir")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(hostFile, filepath.Join(wtDir, "linkfile.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if err := writeWorktreeFileNoFollow(wtDir, "linkdir/host.txt", []byte("pwned")); err == nil {
		t.Fatal("expected symlink directory write to fail")
	}
	if err := writeWorktreeFileNoFollow(wtDir, "linkfile.txt", []byte("pwned")); err == nil {
		t.Fatal("expected symlink file overwrite to fail")
	}
	got, err := os.ReadFile(hostFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "original-host-content" {
		t.Fatalf("host file was modified through symlink: %q", string(got))
	}

	// Normal nested file inside worktree must succeed.
	if err := writeWorktreeFileNoFollow(wtDir, "sub/dir/safe.go", []byte("package safe\n")); err != nil {
		t.Fatalf("expected normal file write to succeed, got %v", err)
	}
}

func TestResolveTrustedBinaryRejectsInsideCheckoutAndMissing(t *testing.T) {
	repoDir := t.TempDir()
	insideBin := filepath.Join(repoDir, "devmap")
	if err := os.WriteFile(insideBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveTrustedBinary(repoDir, insideBin); err == nil {
		t.Fatal("expected binary inside untrusted checkout to be rejected")
	}
	if _, err := resolveTrustedBinary(repoDir, "./nonexistent-relative-bin"); err == nil {
		t.Fatal("expected nonexistent relative binary to fail closed")
	}

	outsideDir := t.TempDir()
	outsideBin := filepath.Join(outsideDir, "devmap")
	if err := os.WriteFile(outsideBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveTrustedBinary(repoDir, outsideBin)
	if err != nil {
		t.Fatalf("expected outside binary to be accepted, got %v", err)
	}
	if !filepath.IsAbs(resolved) {
		t.Fatalf("expected absolute canonical path, got %q", resolved)
	}
}
