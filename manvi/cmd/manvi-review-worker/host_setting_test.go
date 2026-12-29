package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A dcredact named without a separator is refused, not read from the folder the
// worker was started in.
func TestWorkerSettingIsAPathOnlyWithASeparator(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "dcredact-here"), []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	env := map[string]string{"MANVI_RELAY_WORKER_SECRET": "test"}
	_, err := buildWorkerFromEnv(workerCLIConfig{relayURL: "http://127.0.0.1:1", dcredactBin: "dcredact-here", reviewTimeout: time.Minute},
		func(key string) string { return env[key] })
	if err == nil || !strings.Contains(err.Error(), "is not a path") {
		t.Errorf("err = %v", err)
	}
}

// Refused MANVI_MAP_BINARY, MANVI_VERIFY_BINARY, and MANVI_GREP_BINARY settings
// (off or bare name) must be propagated onto PRReviewModule so reviews report
// the exact hostprogram refusal reason instead of synthetic /manvi-... paths.
func TestWorkerPropagatesRefusedCodebaseProgramOverrides(t *testing.T) {
	tmp := t.TempDir()
	fakeRedact := filepath.Join(tmp, "dcredact")
	if err := os.WriteFile(fakeRedact, []byte("#!/bin/sh\ncat\n"), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	signingKeyPath, _ := writeTestSigningKey(t, tmp, "manvi-worker-refusal-key")

	cases := []struct {
		name           string
		cfg            workerCLIConfig
		env            map[string]string
		wantMapErr     string
		wantVerifyRef  string
		wantGrepRef    string
	}{
		{
			name: "map bare name via env",
			cfg: workerCLIConfig{
				relayURL:       "https://relay.example.com",
				dcredactBin:    fakeRedact,
				signingKeyFile: signingKeyPath,
			},
			env: map[string]string{
				"MANVI_RELAY_WORKER_SECRET": "secret",
				"MANVI_MAP_BINARY":          "devmap",
			},
			wantMapErr: "devmap: MANVI_MAP_BINARY is not a path",
		},
		{
			name: "map off via flag",
			cfg: workerCLIConfig{
				relayURL:       "https://relay.example.com",
				dcredactBin:    fakeRedact,
				signingKeyFile: signingKeyPath,
				devmapBin:      "off",
			},
			env: map[string]string{
				"MANVI_RELAY_WORKER_SECRET": "secret",
			},
			wantMapErr: "devmap: turned off by MANVI_MAP_BINARY",
		},
		{
			name: "verify bare name via flag",
			cfg: workerCLIConfig{
				relayURL:       "https://relay.example.com",
				dcredactBin:    fakeRedact,
				signingKeyFile: signingKeyPath,
				dcverifyBin:    "dcverify",
			},
			env: map[string]string{
				"MANVI_RELAY_WORKER_SECRET": "secret",
			},
			wantVerifyRef: "dcverify: MANVI_VERIFY_BINARY is not a path",
		},
		{
			name: "grep bare name via flag",
			cfg: workerCLIConfig{
				relayURL:       "https://relay.example.com",
				dcredactBin:    fakeRedact,
				signingKeyFile: signingKeyPath,
				dcgrepBin:      "dcgrep",
			},
			env: map[string]string{
				"MANVI_RELAY_WORKER_SECRET": "secret",
			},
			wantGrepRef: "dcgrep: MANVI_GREP_BINARY is not a path",
		},
		{
			name: "grep off via env",
			cfg: workerCLIConfig{
				relayURL:       "https://relay.example.com",
				dcredactBin:    fakeRedact,
				signingKeyFile: signingKeyPath,
			},
			env: map[string]string{
				"MANVI_RELAY_WORKER_SECRET": "secret",
				"MANVI_GREP_BINARY":         "none",
			},
			wantGrepRef: "dcgrep: turned off by MANVI_GREP_BINARY",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := buildWorkerFromEnv(tc.cfg, func(k string) string { return tc.env[k] })
			if err != nil {
				t.Fatalf("buildWorkerFromEnv failed unexpectedly: %v", err)
			}
			defer func() { _ = w.Close() }()

			mod := w.Module()
			if tc.wantMapErr != "" {
				_, mapErr := mod.Deps.Devmap(t.Context(), tmp).Status(t.Context())
				if mapErr == nil || !strings.Contains(mapErr.Error(), tc.wantMapErr) {
					t.Errorf("Devmap.Status err = %v, want substring %q", mapErr, tc.wantMapErr)
				}
				if mapErr != nil && strings.Contains(mapErr.Error(), "/manvi-") {
					t.Errorf("Devmap.Status err leaked synthetic path: %q", mapErr.Error())
				}
			}
			if tc.wantVerifyRef != "" {
				if !strings.Contains(mod.Deps.VerifierRefused, tc.wantVerifyRef) {
					t.Errorf("VerifierRefused = %q, want substring %q", mod.Deps.VerifierRefused, tc.wantVerifyRef)
				}
			}
			if tc.wantGrepRef != "" {
				if !strings.Contains(mod.Deps.GrepRefused, tc.wantGrepRef) {
					t.Errorf("GrepRefused = %q, want substring %q", mod.Deps.GrepRefused, tc.wantGrepRef)
				}
			}
		})
	}
}
