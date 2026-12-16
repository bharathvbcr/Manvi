package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/internal/rpcworker"
)

// TestRigorWorkerCrashRecovery verifies that if the persistent dcverify worker
// crashes mid-session, the supervisor restarts it automatically so subsequent
// checks succeed without leaving the verifier wedged.
func TestRigorWorkerCrashRecovery(t *testing.T) {
	ctx := context.Background()
	spawnLog := filepath.Join(t.TempDir(), "dcverify-crash.log")
	bin := installStandin(t, "dcverify", standinSpec{
		Mode: "dcverify-rpc",
		RPC: &standinRPC{
			SpawnLog:   spawnLog,
			CrashAfter: 2, // 1st check succeeds, 2nd check crashes worker
		},
	})
	t.Cleanup(func() { closeRigorWorker(bin, "") })

	client := rigorClient{Binary: bin, Timeout: 5 * time.Second}
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"

	// 1st check succeeds on worker #1.
	if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err != nil {
		t.Fatalf("1st check failed: %v", err)
	}
	// 2nd check triggers crash on worker #1.
	if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err == nil {
		t.Fatalf("expected 2nd check to fail when worker crashed")
	}
	// 3rd check must auto-restart worker #2 and succeed cleanly.
	if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err != nil {
		t.Fatalf("3rd check after crash recovery failed: %v", err)
	}
	if spawns := countStandinSpawns(spawnLog); spawns != 2 {
		t.Fatalf("expected exactly 2 dcverify worker spawns (initial + 1 restart), got %d", spawns)
	}
}

// TestRigorWorkerLeanTimeoutKillsAndRestarts verifies that a Lean-bounded
// timeout over the persistent dcverify worker returns leanBoundError, tears
// down the wedged worker process group, and recovers cleanly on the next check.
func TestRigorWorkerLeanTimeoutKillsAndRestarts(t *testing.T) {
	ctx := context.Background()
	t.Setenv("DC_VERIFY_LEAN_KERNEL", "require")
	t.Setenv("DC_LEAN_KERNEL_TIMEOUT_MS", "50")

	origCap := leanRigorCap
	leanRigorCap = 250 * time.Millisecond
	t.Cleanup(func() { leanRigorCap = origCap })

	spawnLog := filepath.Join(t.TempDir(), "dcverify-lean-timeout.log")
	bin := installStandin(t, "dcverify", standinSpec{
		Mode: "dcverify-rpc",
		RPC: &standinRPC{
			SpawnLog:   spawnLog,
			HangOnDiff: "HANG_LEAN_NOW",
		},
	})
	t.Cleanup(func() { closeRigorWorker(bin, "") })

	client := rigorClient{Binary: bin}
	leanHangDiff := "diff --git a/Proof.lean b/Proof.lean\n--- a/Proof.lean\n+++ b/Proof.lean\n@@ -1 +1 @@\n-old\n+HANG_LEAN_NOW\n"
	_, err := client.run(ctx, leanHangDiff, []string{"Proof.lean"}, "")
	if err == nil {
		t.Fatalf("expected Lean timeout error, got nil")
	}
	var lbe *leanBoundError
	if !errors.As(err, &lbe) {
		t.Fatalf("expected *leanBoundError, got %T: %v", err, err)
	}

	// Next check on a normal diff must restart the worker cleanly and succeed.
	normalDiff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+ok\n"
	if _, err := client.run(ctx, normalDiff, []string{"a.go"}, ""); err != nil {
		t.Fatalf("check after Lean timeout teardown failed: %v", err)
	}
	if spawns := countStandinSpawns(spawnLog); spawns != 2 {
		t.Fatalf("expected 2 worker spawns (initial + post-timeout restart), got %d", spawns)
	}
}

// TestDevmapWorkerCrashRecovery verifies that a crashed persistent devmap
// worker restarts automatically and serves subsequent devmapext.Run calls.
func TestDevmapWorkerCrashRecovery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	spawnLog := filepath.Join(t.TempDir(), "devmap-crash.log")
	bin := installStandin(t, "devmap", standinSpec{
		Mode: "devmap-rpc",
		RPC: &standinRPC{
			SpawnLog:   spawnLog,
			CrashAfter: 3, // status(1) + blast(2) succeed; next call(3) crashes
		},
	})
	t.Cleanup(func() { devmapext.CloseWorker(bin, root) })

	mc := devmap.New(bin, root)
	devmapext.EnableWorker(mc)
	if _, err := devmapext.Run(ctx, mc, devmapext.Query{Kind: devmapext.QueryBlast, Since: "HEAD~1"}); err != nil {
		t.Fatalf("1st devmapext.Run failed: %v", err)
	}
	if _, err := devmapext.Run(ctx, mc, devmapext.Query{Kind: devmapext.QueryBlast, Since: "HEAD~1"}); err == nil {
		t.Fatalf("expected 2nd devmapext.Run to fail on simulated crash")
	}
	if _, err := devmapext.Run(ctx, mc, devmapext.Query{Kind: devmapext.QueryBlast, Since: "HEAD~1"}); err != nil {
		t.Fatalf("3rd devmapext.Run after auto-restart failed: %v", err)
	}
	if spawns := countStandinSpawns(spawnLog); spawns != 2 {
		t.Fatalf("expected 2 devmap worker spawns (initial + restart), got %d", spawns)
	}
}

// TestRPCWorkerIdleShutdownAndRestart verifies that an idle supervisor shuts
// down its child process after IdleTimeout and transparently respawns on the
// next Call.
func TestRPCWorkerIdleShutdownAndRestart(t *testing.T) {
	ctx := context.Background()
	spawnLog := filepath.Join(t.TempDir(), "idle.log")
	bin := installStandin(t, "dcverify", standinSpec{
		Mode: "dcverify-rpc",
		RPC:  &standinRPC{SpawnLog: spawnLog},
	})

	sup := rpcworker.New(rpcworker.Config{
		Binary:      bin,
		Args:        []string{"serve"},
		IdleTimeout: 80 * time.Millisecond,
		Handshake: func(ctx context.Context, call rpcworker.CallFunc, _ rpcworker.NotifyFunc) error {
			_, err := call(ctx, "initialize", map[string]any{})
			return err
		},
	})
	defer sup.Close()

	raw, err := sup.Call(ctx, "health", map[string]any{})
	if err != nil || !json.Valid(raw) {
		t.Fatalf("1st health call failed: err=%v raw=%s", err, raw)
	}
	if spawns := countStandinSpawns(spawnLog); spawns != 1 {
		t.Fatalf("expected 1 spawn, got %d", spawns)
	}

	// Wait past IdleTimeout so the worker shuts down.
	time.Sleep(180 * time.Millisecond)

	raw, err = sup.Call(ctx, "health", map[string]any{})
	if err != nil || !json.Valid(raw) {
		t.Fatalf("post-idle health call failed: err=%v raw=%s", err, raw)
	}
	if spawns := countStandinSpawns(spawnLog); spawns != 2 {
		t.Fatalf("expected 2 spawns after idle shutdown + restart, got %d", spawns)
	}
}
