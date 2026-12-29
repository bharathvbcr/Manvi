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

// Refused MANVI_MAP_BINARY and MANVI_GREP_BINARY settings (off or bare name)
// must fail buildWorkerFromEnv with the hostprogram refusal reason instead of
// forwarding synthetic /manvi-... paths into prreview.NewModule.
func TestWorkerRefusesMapAndGrepOverrides(t *testing.T) {
	tmp := t.TempDir()
	fakeRedact := filepath.Join(tmp, "dcredact")
	if err := os.WriteFile(fakeRedact, []byte("#!/bin/sh\ncat\n"), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	signingKeyPath, _ := writeTestSigningKey(t, tmp, "manvi-worker-refusal-key")

	cases := []struct {
		name    string
		cfg     workerCLIConfig
		env     map[string]string
		wantErr string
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
			wantErr: "devmap: MANVI_MAP_BINARY is not a path",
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
			wantErr: "devmap: turned off by MANVI_MAP_BINARY",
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
			wantErr: "dcgrep: MANVI_GREP_BINARY is not a path",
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
			wantErr: "dcgrep: turned off by MANVI_GREP_BINARY",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, err := buildWorkerFromEnv(tc.cfg, func(k string) string { return tc.env[k] })
			if w != nil {
				_ = w.Close()
			}
			if err == nil {
				t.Fatalf("expected refusal error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.wantErr)
			}
			if strings.Contains(err.Error(), "/manvi-") {
				t.Errorf("err leaked synthetic path: %q", err.Error())
			}
		})
	}
}
