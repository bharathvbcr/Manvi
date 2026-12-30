package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func writeTestSigningKey(t *testing.T, dir, keyID string) (string, ed25519.PrivateKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	raw, err := json.Marshal(dc.SigningKey{
		KeyID:      keyID,
		PrivateKey: base64.StdEncoding.EncodeToString(priv),
	})
	if err != nil {
		t.Fatalf("marshal signing key: %v", err)
	}
	path := filepath.Join(dir, keyID+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write signing key: %v", err)
	}
	return path, priv
}

func TestBuildWorkerFromEnvFailClosed(t *testing.T) {
	tmp := t.TempDir()
	fakeRedact := filepath.Join(tmp, "dcredact")
	if err := execfiletest.WriteFile(fakeRedact, []byte("#!/bin/sh\ncat\n")); err != nil {
		t.Fatal(err)
	}
	signingKeyPath, priv := writeTestSigningKey(t, tmp, "manvi-worker-test-key")
	ephemeralKeyPath, _ := writeTestSigningKey(t, tmp, serve.PRReviewEphemeralKeyID)
	lappiSock := shortLappiSocketPath(t)

	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	// Credential isolation: GITHUB_TOKEN must be rejected.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: signingKeyPath,
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
		"GITHUB_TOKEN":              "ghs_forbidden",
	})); err == nil {
		t.Fatalf("expected credential isolation error when GITHUB_TOKEN is set")
	}

	// Missing MANVI_RELAY_WORKER_SECRET must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: signingKeyPath,
	}, envMap(map[string]string{})); err == nil {
		t.Fatalf("expected fail-closed error when MANVI_RELAY_WORKER_SECRET is unset")
	}

	// Missing --dcredact-bin must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		signingKeyFile: signingKeyPath,
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when --dcredact-bin is unset")
	}

	// Missing --signing-key-file (and MANVI_PR_REVIEW_SIGNING_KEY_FILE) must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:    "https://relay.example.com",
		dcredactBin: fakeRedact,
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when --signing-key-file is unset")
	}

	// Unreadable --signing-key-file must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: filepath.Join(tmp, "missing-key.json"),
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when --signing-key-file does not exist")
	}

	// Reserved ephemeral key ID must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: ephemeralKeyPath,
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when --signing-key-file uses reserved ephemeral key ID")
	}

	// Valid config with signing key succeeds and wires checkout preparer and shared review deps.
	worker, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: signingKeyPath,
		mirrorRoot:     tmp,
		devmapBin:      "/usr/local/bin/devmap",
		dcverifyBin:    "/usr/local/bin/dcverify",
		dcgrepBin:      "/usr/local/bin/dcgrep",
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
		"LAPPI_SOCKET":              lappiSock,
	}))
	if err != nil {
		t.Fatalf("expected valid worker config to succeed, got %v", err)
	}
	defer func() { _ = worker.Close() }()

	if !worker.HasCheckoutPreparer() {
		t.Fatalf("expected PrepareCheckout to be wired")
	}
	mod := worker.Module()
	if mod == nil {
		t.Fatalf("expected non-nil PRReviewModule")
	}
	if mod.Deps.NewProvider == nil {
		t.Fatalf("expected NewProvider to be wired")
	}
	if mod.Deps.Devmap == nil {
		t.Fatalf("expected Devmap to be wired via WarmDevmapPool")
	}
	if mod.Deps.LappiTriage == nil {
		t.Fatalf("expected LappiTriage to be wired when LAPPI_SOCKET is configured")
	}
	if mod.Deps.CredentialsScrubber == nil || mod.Deps.RearmCredentials == nil {
		t.Fatalf("expected CredentialsScrubber and RearmCredentials to be wired")
	}
	// A setting is made absolute; on Windows this one still lacks its drive.
	wantGrep, err := filepath.Abs("/usr/local/bin/dcgrep")
	if err != nil {
		t.Fatal(err)
	}
	if mod.Deps.GrepBinary != wantGrep {
		t.Fatalf("expected GrepBinary=%s, got %q", wantGrep, mod.Deps.GrepBinary)
	}
	wantVerify, err := filepath.Abs("/usr/local/bin/dcverify")
	if err != nil {
		t.Fatal(err)
	}
	if mod.Deps.VerifierBinary != wantVerify || !mod.Deps.VerifierChosen || !mod.Deps.GrepChosen {
		t.Fatalf("the gate's program is not wired: %q", mod.Deps.VerifierBinary)
	}
	if mod.Deps.SigningKeyID != "manvi-worker-test-key" || !mod.Deps.SigningKey.Equal(priv) {
		t.Fatalf("expected configured signing key to be wired, got id=%q", mod.Deps.SigningKeyID)
	}
	if !mod.Deps.RequireRedactBinary || mod.Deps.AllowBuiltinRedaction || mod.Deps.AllowVerificationExec {
		t.Fatalf("expected immutable worker security invariants to remain enforced")
	}
	if err := worker.Close(); err != nil {
		t.Fatalf("worker.Close: %v", err)
	}

	// Non-HTTPS non-loopback --repo-cache-url must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: signingKeyPath,
		repoCacheURL:   "http://repocache.example.com",
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET":      "secret",
		"MANVI_REPO_CACHE_WORKER_SECRET": "cache-secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error for non-loopback http:// --repo-cache-url")
	}

	// Embedded credentials in --repo-cache-url must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{ // #nosec G101 -- made-up credentials; the test checks they are refused
		relayURL:       "https://relay.example.com",
		dcredactBin:    fakeRedact,
		signingKeyFile: signingKeyPath,
		repoCacheURL:   "https://user:pass@repocache.example.com",
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET":      "secret",
		"MANVI_REPO_CACHE_WORKER_SECRET": "cache-secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error for credentialed --repo-cache-url")
	}

	// Valid repo-cache HTTPS URL + secret succeeds.
	rcWorker, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:            "https://relay.example.com",
		dcredactBin:         fakeRedact,
		signingKeyFile:      signingKeyPath,
		repoCacheURL:        "https://repocache.example.com",
		repoCacheRedeemPath: "/v1/repo-cache/redeem",
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET":      "secret",
		"MANVI_REPO_CACHE_WORKER_SECRET": "cache-secret",
	}))
	if err != nil {
		t.Fatalf("expected valid repo-cache config to succeed, got %v", err)
	}
	_ = rcWorker.Close()
}

// shortLappiSocketPath returns a socket path under a short directory. A
// t.TempDir() path can exceed macOS's 104-byte Unix socket limit, which
// lappi.NewClient refuses, so POSIX hosts use /tmp; Windows has no /tmp and
// its own temp directory is short enough.
func shortLappiSocketPath(t *testing.T) string {
	t.Helper()
	parent := "/tmp"
	if runtime.GOOS == "windows" {
		parent = ""
	}
	dir, err := os.MkdirTemp(parent, "manvi-lappi-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "lappi.sock")
}

// DevCouncil's gate finds dcverify by its setting alone. The flag has to reach
// it when it is all that was given.
func TestRunHandsTheVerifierFlagToTheGate(t *testing.T) {
	t.Setenv("MANVI_VERIFY_BINARY", "")
	t.Setenv("MANVI_RELAY_WORKER_SECRET", "")
	if code := run([]string{"--dcverify-bin", "/opt/dc/dcverify"}); code != 2 {
		t.Fatalf("run with no relay = %d, want 2", code)
	}
	if got := os.Getenv("MANVI_VERIFY_BINARY"); got != "/opt/dc/dcverify" {
		t.Fatalf("MANVI_VERIFY_BINARY = %q", got)
	}
}
