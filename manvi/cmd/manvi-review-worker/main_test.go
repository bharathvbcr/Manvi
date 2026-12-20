package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildWorkerFromEnvFailClosed(t *testing.T) {
	tmp := t.TempDir()
	fakeRedact := filepath.Join(tmp, "dcredact")
	if err := os.WriteFile(fakeRedact, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	// Credential isolation: GITHUB_TOKEN must be rejected.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:    "https://relay.example.com",
		dcredactBin: fakeRedact,
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
		"GITHUB_TOKEN":              "ghs_forbidden",
	})); err == nil {
		t.Fatalf("expected credential isolation error when GITHUB_TOKEN is set")
	}

	// Missing MANVI_RELAY_WORKER_SECRET must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:    "https://relay.example.com",
		dcredactBin: fakeRedact,
	}, envMap(map[string]string{})); err == nil {
		t.Fatalf("expected fail-closed error when MANVI_RELAY_WORKER_SECRET is unset")
	}

	// Missing --dcredact-bin must fail closed.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL: "https://relay.example.com",
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
	})); err == nil {
		t.Fatalf("expected fail-closed error when --dcredact-bin is unset")
	}

	// Valid config succeeds.
	if _, err := buildWorkerFromEnv(workerCLIConfig{
		relayURL:    "https://relay.example.com",
		dcredactBin: fakeRedact,
	}, envMap(map[string]string{
		"MANVI_RELAY_WORKER_SECRET": "secret",
	})); err != nil {
		t.Fatalf("expected valid worker config to succeed, got %v", err)
	}
}
