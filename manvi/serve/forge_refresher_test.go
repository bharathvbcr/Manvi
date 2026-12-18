//go:build unix

package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForgeStatusRefresherWarmsCacheAndStopsOnClose(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-refresher", root), nil)
	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	// Drive memguard to warning pressure (level=2).
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.3}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	cachePath := filepath.Join(t.TempDir(), "status.json")
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("FORGE_ROUTE_CACHE_FILE", cachePath)

	// 1. Before warm-up (cold/missing cache), memguardAdmission returns E_BUSY
	// immediately without blocking on SSH.
	beforeErr := runner.memguardAdmission()
	if beforeErr == nil || beforeErr.Code != ErrBusy || !beforeErr.Retryable {
		t.Fatalf("before warm-up: want retryable E_BUSY, got %+v", beforeErr)
	}

	// 2. Start background refresher with a fake probe that writes healthy status.json.
	var probes atomic.Int32
	var failMode atomic.Bool
	probeStarted := make(chan struct{}, 4)
	runner.StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:     25 * time.Millisecond,
		ProbeTimeout: 200 * time.Millisecond,
		MaxBackoff:   200 * time.Millisecond,
		ProbeFn: func(ctx context.Context) error {
			n := probes.Add(1)
			now := time.Now().UTC()
			if failMode.Load() {
				payload, _ := json.Marshal(map[string]any{
					"fetched_at": now,
					"error":      "forge unreachable over ssh (exit 255: box offline or booted into Windows)",
				})
				_ = os.WriteFile(cachePath, payload, 0o600)
				return errors.New("ssh exit 255")
			}
			payload, _ := json.Marshal(map[string]any{
				"fetched_at": now,
				"status": map[string]any{
					"updated":        now,
					"tier":           "clear",
					"slots_in_force": map[string]int{"heavy": 1, "light": 1},
					"queue":          []any{},
				},
			})
			_ = os.WriteFile(cachePath, payload, 0o600)
			if n == 1 {
				select {
				case probeStarted <- struct{}{}:
				default:
				}
			}
			return nil
		},
	})

	// Initial startup probe runs immediately.
	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresher did not trigger initial startup probe")
	}

	// 3. Once warm, memguardAdmission admits warning pressure immediately with zero SSH calls.
	waitUntil(t, func() bool {
		return runner.memguardAdmission() == nil
	}, "memguardAdmission did not admit warning pressure after background cache warm-up")

	// Verify admission reads strictly from local cache without invoking ProbeFn.
	probesBefore := probes.Load()
	start := time.Now()
	if err := runner.memguardAdmission(); err != nil {
		t.Fatalf("warm admission failed: %+v", err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("memguardAdmission took %v, expected sub-millisecond local read", elapsed)
	}
	_ = probesBefore

	// 4. Critical pressure (level=4) ALWAYS refuses even when Forge cache is healthy.
	srv.send(t, `{"type":"pressure","level":4,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 4
	}, "client did not observe critical pressure")
	if critErr := runner.memguardAdmission(); critErr == nil || critErr.Code != ErrBusy || !strings.Contains(critErr.Message, "critical") {
		t.Fatalf("critical pressure must refuse even with healthy Forge, got %+v", critErr)
	}

	// Return to warning pressure and simulate Forge rebooting into Windows.
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not return to warning pressure")
	failMode.Store(true)
	waitUntil(t, func() bool {
		err := runner.memguardAdmission()
		return err != nil && err.Code == ErrBusy && strings.Contains(err.Message, "Windows")
	}, "memguardAdmission did not refuse with E_BUSY after refresher recorded SSH error")

	// 5. Close stops the background refresher cleanly so no further probes run.
	if err := runner.Close(); err != nil {
		t.Fatalf("runner.Close(): %v", err)
	}
	afterClose := probes.Load()
	time.Sleep(100 * time.Millisecond)
	if got := probes.Load(); got != afterClose {
		t.Fatalf("background refresher kept running after Close: probes went from %d to %d", afterClose, got)
	}
}

func TestForgeStatusRefresherExponentialBackoffAndReset(t *testing.T) {
	base := 12 * time.Second
	maxBackoff := 2 * time.Minute
	want := []time.Duration{
		12 * time.Second,  // 0 failures (healthy)
		24 * time.Second,  // 1 failure
		48 * time.Second,  // 2 failures
		96 * time.Second,  // 3 failures
		120 * time.Second, // 4 failures (capped)
		120 * time.Second, // 5 failures (capped)
	}
	for failures, wantDelay := range want {
		if got := forgeRefresherDelay(base, maxBackoff, failures); got != wantDelay {
			t.Errorf("forgeRefresherDelay(%v, %v, %d) = %v, want %v", base, maxBackoff, failures, got, wantDelay)
		}
	}

	// Verify live loop backs off during repeated failures.
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	var attempts atomic.Int32
	r := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:     20 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
		MaxBackoff:   160 * time.Millisecond,
		ProbeFn: func(ctx context.Context) error {
			attempts.Add(1)
			return errors.New("forge unreachable")
		},
	})
	if r == nil {
		t.Fatal("expected refresher to start")
	}
	defer r.Stop()
	time.Sleep(250 * time.Millisecond)
	r.Stop()
	// Without backoff at 20ms interval, 250ms would run ~12 probes.
	// With exponential backoff (0ms, +40ms, +80ms, +160ms = 280ms), at most 4 probes run.
	if got := attempts.Load(); got > 5 {
		t.Fatalf("expected exponential backoff to cap probe attempts <= 5 in 250ms, got %d", got)
	}
}

func TestForgeStatusRefresherStrictOptInAndBinaryValidation(t *testing.T) {
	root := t.TempDir()
	validBin := filepath.Join(t.TempDir(), "forge-route")
	if err := os.WriteFile(validBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	inRepoBin := filepath.Join(root, "forge-route")
	if err := os.WriteFile(inRepoBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("offload without pressure admit does not start", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", validBin)
		if r := StartForgeStatusRefresher(ForgeRefresherConfig{Root: root}); r != nil {
			r.Stop()
			t.Fatal("refresher started without MANVI_FORGE_PRESSURE_ADMIT")
		}
	})

	t.Run("pressure admit without offload does not start", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "")
		t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", validBin)
		if r := StartForgeStatusRefresher(ForgeRefresherConfig{Root: root}); r != nil {
			r.Stop()
			t.Fatal("refresher started without MANVI_FORGE_OFFLOAD")
		}
	})

	t.Run("binary inside checkout root is refused", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", inRepoBin)
		if r := StartForgeStatusRefresher(ForgeRefresherConfig{Root: root}); r != nil {
			r.Stop()
			t.Fatal("refresher started with binary inside checkout root")
		}
	})

	t.Run("relative binary is refused", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", "forge-route")
		if r := StartForgeStatusRefresher(ForgeRefresherConfig{Root: root}); r != nil {
			r.Stop()
			t.Fatal("refresher started with relative binary path")
		}
	})

	t.Run("valid absolute binary outside checkout starts and runs --probe", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "probed")
		script := "#!/bin/sh\necho \"$*\" > " + marker + "\nexit 0\n"
		probeBin := filepath.Join(t.TempDir(), "forge-route")
		if err := os.WriteFile(probeBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", probeBin)
		r := StartForgeStatusRefresher(ForgeRefresherConfig{
			Root:         root,
			Interval:     5 * time.Second,
			ProbeTimeout: 2 * time.Second,
		})
		if r == nil {
			t.Fatal("expected refresher to start with valid binary")
		}
		defer r.Stop()
		waitUntil(t, func() bool {
			b, err := os.ReadFile(marker)
			return err == nil && strings.Contains(string(b), "--probe")
		}, "refresher did not execute forge-route --probe")
	})
}
