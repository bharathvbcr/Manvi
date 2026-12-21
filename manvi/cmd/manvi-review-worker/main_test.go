package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeTestSigningKeyFile(t *testing.T, dir string) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	payload, err := json.Marshal(map[string]string{
		"key_id":      "manvi-worker-test-1",
		"private_key": base64.StdEncoding.EncodeToString(priv),
	})
	if err != nil {
		t.Fatalf("marshal signing key: %v", err)
	}
	p := filepath.Join(dir, "signing-key.json")
	if err := os.WriteFile(p, payload, 0o600); err != nil {
		t.Fatalf("write signing key: %v", err)
	}
	return p
}

func TestBuildWorkerFromEnvFailClosed(t *testing.T) {
	tmp := t.TempDir()
	fakeRedact := filepath.Join(tmp, "dcredact")
	if err := os.WriteFile(fakeRedact, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	signingKeyFile := writeTestSigningKeyFile(t, tmp)

	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	validEnv := map[string]string{
		"MANVI_RELAY_WORKER_SECRET":     "relay-secret",
		"MANVI_REPOCACHE_WORKER_SECRET": "repocache-secret",
	}
	validCfg := workerCLIConfig{
		relayURL:       "https://relay.example.com",
		repoCacheURL:   "https://repocache.internal",
		dcredactBin:    fakeRedact,
		signingKeyFile: signingKeyFile,
	}

	// Credential isolation: GITHUB_TOKEN must be rejected.
	if _, err := buildWorkerFromEnv(validCfg, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET":     "relay-secret",
		"MANVI_REPOCACHE_WORKER_SECRET": "repocache-secret",
		"GITHUB_TOKEN":                  "ghs_forbidden",
	})); err == nil {
		t.Fatalf("expected credential isolation error when GITHUB_TOKEN is set")
	}

	// Missing MANVI_RELAY_WORKER_SECRET must fail closed.
	if _, err := buildWorkerFromEnv(validCfg, envMap(map[string]string{
		"MANVI_REPOCACHE_WORKER_SECRET": "repocache-secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when MANVI_RELAY_WORKER_SECRET is unset")
	}

	// Missing --repo-cache-url must fail closed.
	noRepoCache := validCfg
	noRepoCache.repoCacheURL = ""
	if _, err := buildWorkerFromEnv(noRepoCache, envMap(validEnv)); err == nil {
		t.Fatalf("expected fail-closed error when --repo-cache-url is unset")
	}

	// Missing MANVI_REPOCACHE_WORKER_SECRET must fail closed.
	if _, err := buildWorkerFromEnv(validCfg, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "relay-secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when MANVI_REPOCACHE_WORKER_SECRET is unset")
	}

	// Missing --dcredact-bin must fail closed.
	noRedact := validCfg
	noRedact.dcredactBin = ""
	if _, err := buildWorkerFromEnv(noRedact, envMap(validEnv)); err == nil {
		t.Fatalf("expected fail-closed error when --dcredact-bin is unset")
	}

	// Missing --signing-key-file must fail closed (never fall back to ephemeral Ed25519 keys).
	noKey := validCfg
	noKey.signingKeyFile = ""
	if _, err := buildWorkerFromEnv(noKey, envMap(validEnv)); err == nil {
		t.Fatalf("expected fail-closed error when --signing-key-file is unset")
	}

	// Invalid --signing-key-file must fail closed.
	badKeyPath := filepath.Join(tmp, "bad-key.json")
	if err := os.WriteFile(badKeyPath, []byte(`{"key_id":"bad","private_key":"not-valid"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	badKeyCfg := validCfg
	badKeyCfg.signingKeyFile = badKeyPath
	if _, err := buildWorkerFromEnv(badKeyCfg, envMap(validEnv)); err == nil {
		t.Fatalf("expected fail-closed error when --signing-key-file is invalid")
	}

	// Valid config succeeds and wires PrepareCheckout, NewProvider, Devmap, CredentialsScrubber, GrepBinary, and SigningKey.
	worker, err := buildWorkerFromEnv(validCfg, envMap(validEnv))
	if err != nil {
		t.Fatalf("expected valid worker config to succeed, got %v", err)
	}
	defer worker.Close()

	if !worker.HasCheckoutPreparer() {
		t.Fatalf("expected PrepareCheckout to be wired on worker")
	}
	mod := worker.Module()
	if mod == nil {
		t.Fatalf("expected non-nil PRReviewModule")
	}
	if mod.Deps.NewProvider == nil {
		t.Fatalf("expected NewProvider to be wired")
	}
	if mod.Deps.Devmap == nil {
		t.Fatalf("expected Devmap to be wired")
	}
	if mod.Deps.CredentialsScrubber == nil || mod.Deps.RearmCredentials == nil {
		t.Fatalf("expected CredentialsScrubber and RearmCredentials to be wired")
	}
	if mod.Deps.GrepBinary == "" {
		t.Fatalf("expected GrepBinary to be wired")
	}
	if len(mod.Deps.SigningKey) != ed25519.PrivateKeySize || mod.Deps.SigningKeyID != "manvi-worker-test-1" {
		t.Fatalf("expected persistent Ed25519 signing key to be loaded, got keyID=%q len=%d", mod.Deps.SigningKeyID, len(mod.Deps.SigningKey))
	}
	if mod.Deps.AllowVerificationExec || !mod.Deps.RequireRedactBinary || mod.Deps.AllowBuiltinRedaction {
		t.Fatalf("expected strict read-only and fail-closed redaction invariants on PRReviewModule")
	}
}
