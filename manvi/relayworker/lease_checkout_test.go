package relayworker

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/cgi" // #nosec G504 -- loopback test server; httpoxy was fixed in Go 1.6.3
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/repocache"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func startPrivateGitHTTPFixture(t *testing.T, expectedToken string) (cloneURL, baseSHA, headSHA string, authHits *atomic.Int32) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	execPathOut, err := exec.CommandContext(t.Context(), "git", "--exec-path").Output()
	if err != nil {
		t.Fatalf("git --exec-path: %v", err)
	}
	httpBackend := filepath.Join(strings.TrimSpace(string(execPathOut)), "git-http-backend")
	if _, err := os.Stat(httpBackend); err != nil {
		t.Skipf("git-http-backend not available at %s: %v", httpBackend, err)
	}

	workDir := t.TempDir()
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) // #nosec G204 -- fixed git binary, arguments from this test
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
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

	if err := os.WriteFile(filepath.Join(workDir, "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return a + b + 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(workDir, "add", ".")
	runGit(workDir, "commit", "-m", "head")
	headSHA = runGit(workDir, "rev-parse", "HEAD")

	rootDir := t.TempDir()
	bareDir := filepath.Join(rootDir, "private.git")
	runGit(workDir, "clone", "--bare", "--quiet", workDir, bareDir)
	for _, cfg := range [][]string{
		{"config", "http.uploadpack", "true"},
		{"config", "uploadpack.allowAnySHA1InWant", "true"},
		{"config", "uploadpack.allowReachableSHA1InWant", "true"},
	} {
		runGit(bareDir, append([]string{"--git-dir", bareDir}, cfg...)...)
	}

	hits := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "x-access-token" || pass != expectedToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		hits.Add(1)
		h := &cgi.Handler{
			Path: httpBackend,
			Dir:  rootDir,
			Env: []string{
				"GIT_PROJECT_ROOT=" + rootDir,
				"GIT_HTTP_EXPORT_ALL=1",
			},
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/private.git", baseSHA, headSHA, hits
}

func TestClaimJobPreservesCheckoutLeaseFields(t *testing.T) {
	now := time.Unix(1760000100, 0).UTC()
	expiresAt := now.Add(15 * time.Minute).Format(time.RFC3339)
	const wantToken = "lease-token-v1.payload.sig" // #nosec G101 -- made-up token for this test

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema":                    "devcouncil.pr_gate.review_dispatch/v1",
			"job_id":                    "job-lease-claim",
			"installation_id":           77,
			"owner":                     "acme",
			"repo":                      "private-repo",
			"pull_number":               12,
			"base_sha":                  strings.Repeat("a", 40),
			"head_sha":                  strings.Repeat("b", 40),
			"checkout_lease_token":      wantToken,
			"checkout_lease_expires_at": expiresAt,
		})
	}))
	defer srv.Close()

	client := &HTTPRelayClient{
		BaseURL:      srv.URL,
		WorkerSecret: "relay-secret",
		WorkerID:     "worker-1",
		Now:          func() time.Time { return now },
	}
	job, ok, err := client.ClaimJob(context.Background())
	if err != nil || !ok || job == nil {
		t.Fatalf("ClaimJob: ok=%v err=%v", ok, err)
	}
	if job.CheckoutLeaseToken != wantToken {
		t.Fatalf("CheckoutLeaseToken = %q, want %q", job.CheckoutLeaseToken, wantToken)
	}
	if job.CheckoutLeaseExpiresAt != expiresAt {
		t.Fatalf("CheckoutLeaseExpiresAt = %q, want %q", job.CheckoutLeaseExpiresAt, expiresAt)
	}
}

func TestCheckoutPreparerRedeemsLeaseWithoutGitFetch(t *testing.T) {
	const installToken = "ghs_private_repo_token_never_on_worker" // #nosec G101 -- made-up token for this test
	cloneURL, baseSHA, headSHA, _ := startPrivateGitHTTPFixture(t, installToken)

	mirrors, err := repocache.NewRepoCacheManager(repocache.RepoCacheConfig{
		CacheRoot:  t.TempDir(),
		MaxMirrors: 4,
	})
	if err != nil {
		t.Fatalf("NewRepoCacheManager: %v", err)
	}
	snapshots, err := repocache.NewSnapshotCache(t.TempDir(), 64<<20)
	if err != nil {
		t.Fatalf("NewSnapshotCache: %v", err)
	}
	snapSrc := t.TempDir()
	fakeSQLite := append([]byte("SQLite format 3\x00"), bytes.Repeat([]byte("m"), 128)...)
	if err := os.WriteFile(filepath.Join(snapSrc, repocache.SnapshotStoreFileName), fakeSQLite, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := snapshots.Put(repocache.SnapshotKey{
		InstallationID: 77,
		Owner:          "acme",
		Repo:           "private-calc",
		BaseSHA:        baseSHA,
		DevMapVersion:  "devmap 1.0.0",
		SchemaVersion:  30,
	}, snapSrc); err != nil {
		t.Fatalf("SnapshotCache.Put: %v", err)
	}

	now := time.Unix(1760000500, 0).UTC()
	const (
		ingressSecret = "ingress-secret-test"
		workerSecret  = "worker-secret-test"
		leaseSecret   = "lease-secret-test"
	)
	svc, err := repocache.NewService(repocache.ServiceConfig{
		Mirrors:       mirrors,
		Snapshots:     snapshots,
		IngressSecret: ingressSecret,
		WorkerSecret:  workerSecret,
		LeaseSecret:   leaseSecret,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	cacheSrv := httptest.NewServer(svc.Handler())
	defer cacheSrv.Close()

	ingressClient := &repocache.HTTPClient{
		BaseURL:       cacheSrv.URL,
		IngressSecret: ingressSecret,
		Now:           func() time.Time { return now },
	}
	leaseResp, err := ingressClient.SyncAndLease(context.Background(), repocache.SyncAndLeaseRequest{
		JobID:          "job-private-1",
		InstallationID: 77,
		Owner:          "acme",
		Repo:           "private-calc",
		CloneURL:       cloneURL,
		InstallToken:   installToken,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
	})
	if err != nil {
		t.Fatalf("SyncAndLease: %v", err)
	}

	// Poisoned unauthenticated git clone host — must NEVER be contacted.
	var unauthGitHits atomic.Int32
	unauthGitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unauthGitHits.Add(1)
		http.Error(w, "unauthenticated git fetch must not be used", http.StatusForbidden)
	}))
	defer unauthGitSrv.Close()

	prep, err := NewCheckoutPreparer(CheckoutConfig{
		CloneBaseURL:           unauthGitSrv.URL,
		RepoCacheURL:           cacheSrv.URL,
		RepoCacheWorkerSecret:  workerSecret,
		RepoCacheNow:           func() time.Time { return now },
		RepoCacheDevMapVersion: "devmap 1.0.0",
		RepoCacheSchemaVersion: 30,
	})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
	}

	job := ReviewJob{
		Schema:                 "devcouncil.pr_gate.review_dispatch/v1",
		JobID:                  "job-private-1",
		InstallationID:         77,
		CheckRunID:             303,
		Owner:                  "acme",
		Repo:                   "private-calc",
		PullNumber:             9,
		BaseSHA:                baseSHA,
		HeadSHA:                headSHA,
		Title:                  "Private repo lease review",
		CheckoutLeaseToken:     leaseResp.LeaseToken,
		CheckoutLeaseExpiresAt: leaseResp.ExpiresAt,
	}

	// 1. Direct checkout preparation verifies HEAD, BaseSHA, preserved snapshot, and zero unauth git fetches.
	checkoutDir, cleanup, err := prep(context.Background(), job)
	if err != nil {
		t.Fatalf("PrepareCheckout with lease: %v", err)
	}
	if unauthGitHits.Load() != 0 {
		t.Fatalf("expected 0 unauthenticated git fetch attempts, got %d", unauthGitHits.Load())
	}
	gotHead, err := runSafeGit(context.Background(), checkoutDir, "rev-parse", "HEAD")
	if err != nil || gotHead != headSHA {
		t.Fatalf("checkout HEAD = %q (err=%v), want %q", gotHead, err, headSHA)
	}
	gotSnap, err := os.ReadFile(filepath.Join(checkoutDir, ".devcouncil", repocache.SnapshotStoreFileName)) // #nosec G304 -- file in the checkout this test created
	if err != nil {
		t.Fatalf("expected preserved DevMap snapshot: %v", err)
	}
	if !bytes.Equal(gotSnap, fakeSQLite) {
		t.Fatalf("preserved DevMap snapshot content mismatch")
	}
	cleanup()
	if _, statErr := os.Stat(checkoutDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected temp checkout dir to be removed on cleanup")
	}

	// 2. End-to-end Worker.ExecuteJob with lease redemption.
	fakeRedact := writeFakeDCRedact(t)
	budgetKey, envToken := makeBudgetToken(t, now)
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewBedrock:   func() llm.Provider { return &fakeBedrockProvider{} },
			RedactBinary: fakeRedact,
			BudgetKey:    &budgetKey,
			Now:          func() time.Time { return now },
			SigningKeyID: "worker-lease-test",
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
	job.BudgetEnvelope = BudgetEnvelope{
		MaxSpendNanoUSD: 5_000_000_000,
		EnvelopeToken:   envToken,
	}
	job.EgressConsent = EgressConsent{
		Approved: true,
		Provider: serve.PRReviewEndpointAWSBedrock,
	}
	comp := worker.ExecuteJob(context.Background(), job)
	if comp.Error != "" {
		t.Fatalf("expected ExecuteJob success with lease redemption, got %q", comp.Error)
	}
	if unauthGitHits.Load() != 0 {
		t.Fatalf("expected 0 unauthenticated git fetch attempts during ExecuteJob, got %d", unauthGitHits.Load())
	}
}

func TestCheckoutPreparerLeaseFailsClosedWithoutRepoCacheConfig(t *testing.T) {
	mirrorRoot, baseSHA, headSHA := createBareMirrorFixture(t, "acme", "calc")

	cases := []struct {
		name string
		cfg  CheckoutConfig
	}{
		{
			name: "missing_url_and_secret",
			cfg:  CheckoutConfig{MirrorRoot: mirrorRoot},
		},
		{
			name: "missing_secret",
			cfg:  CheckoutConfig{MirrorRoot: mirrorRoot, RepoCacheURL: "https://repocache.internal"},
		},
		{
			name: "missing_url",
			cfg:  CheckoutConfig{MirrorRoot: mirrorRoot, RepoCacheWorkerSecret: "secret"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prep, err := NewCheckoutPreparer(tc.cfg)
			if err != nil {
				t.Fatalf("NewCheckoutPreparer: %v", err)
			}
			_, _, err = prep(context.Background(), ReviewJob{
				InstallationID:     77,
				Owner:              "acme",
				Repo:               "calc",
				BaseSHA:            baseSHA,
				HeadSHA:            headSHA,
				CheckoutLeaseToken: "lease.token.present",
			})
			if err == nil {
				t.Fatalf("expected fail-closed error when checkout_lease_token is set without repo-cache config")
			}
		})
	}
}

func TestCheckoutPreparerLeaseRejectsMismatchedHeadAndMissingBase(t *testing.T) {
	const installToken = "ghs_mismatch_test" // #nosec G101 -- made-up token for this test
	cloneURL, baseSHA, headSHA, _ := startPrivateGitHTTPFixture(t, installToken)

	mirrors, err := repocache.NewRepoCacheManager(repocache.RepoCacheConfig{
		CacheRoot:  t.TempDir(),
		MaxMirrors: 4,
	})
	if err != nil {
		t.Fatalf("NewRepoCacheManager: %v", err)
	}
	if err := mirrors.SyncMirror(context.Background(), repocache.SyncMirrorParams{
		InstallationID: 77,
		Owner:          "acme",
		Repo:           "calc",
		CloneURL:       cloneURL,
		InstallToken:   installToken,
		BaseSHA:        baseSHA,
		HeadSHA:        headSHA,
	}); err != nil {
		t.Fatalf("SyncMirror: %v", err)
	}

	// Build a valid archive checked out at baseSHA (so HEAD == baseSHA != headSHA).
	var wrongHeadArchive bytes.Buffer
	if err := mirrors.ExportCheckoutArchive(context.Background(), &wrongHeadArchive, 77, "acme", "calc", baseSHA, baseSHA, nil, nil); err != nil {
		t.Fatalf("ExportCheckoutArchive: %v", err)
	}

	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(wrongHeadArchive.Bytes())
	}))
	defer mockSrv.Close()

	tempParent := t.TempDir()
	prep, err := NewCheckoutPreparer(CheckoutConfig{
		TempDir:               tempParent,
		RepoCacheURL:          mockSrv.URL,
		RepoCacheWorkerSecret: "worker-secret",
	})
	if err != nil {
		t.Fatalf("NewCheckoutPreparer: %v", err)
	}

	// Mismatched HEAD must fail closed and clean up temp dir.
	if _, _, err := prep(context.Background(), ReviewJob{
		InstallationID:     77,
		Owner:              "acme",
		Repo:               "calc",
		BaseSHA:            baseSHA,
		HeadSHA:            headSHA,
		CheckoutLeaseToken: "lease.token",
	}); err == nil {
		t.Fatalf("expected mismatched HEAD in redeemed archive to be rejected")
	}
	entries, err := os.ReadDir(tempParent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected failed checkout temp dir to be cleaned up, found %d entries", len(entries))
	}

	// Missing base_sha (HEAD matches baseSHA, but job asks for nonexistent BaseSHA) must fail closed.
	missingBase := strings.Repeat("f", 40)
	if _, _, err := prep(context.Background(), ReviewJob{
		InstallationID:     77,
		Owner:              "acme",
		Repo:               "calc",
		BaseSHA:            missingBase,
		HeadSHA:            baseSHA,
		CheckoutLeaseToken: "lease.token",
	}); err == nil {
		t.Fatalf("expected missing base_sha in redeemed archive to be rejected")
	}
}

func TestSanitizedGitEnvAndChildEnvWithholdRepoCacheWorkerSecret(t *testing.T) {
	t.Setenv("MANVI_REPO_CACHE_WORKER_SECRET", "canary-repo-cache-secret")
	t.Setenv("MANVI_RELAY_WORKER_SECRET", "canary-relay-worker-secret")

	for _, entry := range sanitizedGitEnv() {
		if strings.Contains(entry, "canary-repo-cache-secret") || strings.Contains(entry, "canary-relay-worker-secret") {
			t.Fatalf("worker secret leaked into sanitizedGitEnv: %q", entry)
		}
	}
	for _, entry := range childenv.Inherit() {
		if strings.Contains(entry, "canary-repo-cache-secret") || strings.Contains(entry, "canary-relay-worker-secret") {
			t.Fatalf("worker secret leaked into childenv.Inherit(): %q", entry)
		}
	}
}
