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
