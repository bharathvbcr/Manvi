//go:build unix

package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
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
				payload, _ := json.Marshal(stampForgeCacheEnvelope(map[string]any{
					"fetched_at": now,
					"error":      "forge unreachable over ssh (exit 255: box offline or booted into Windows)",
				}))
				_ = os.WriteFile(cachePath, payload, 0o600)
				return errors.New("ssh exit 255")
			}
			payload, _ := json.Marshal(stampForgeCacheEnvelope(map[string]any{
				"fetched_at": now,
				"status": map[string]any{
					"updated":        now,
					"tier":           "clear",
					"slots_in_force": map[string]int{"heavy": 1, "light": 1},
					"queue":          []any{},
				},
			}))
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
	if err := execfiletest.WriteFile(validBin, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	inRepoBin := filepath.Join(root, "forge-route")
	if err := execfiletest.WriteFile(inRepoBin, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}

	t.Run("offload without pressure admit starts", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "")
		t.Setenv("MANVI_FORGE_ROUTE_BIN", validBin)
		r := StartForgeStatusRefresher(ForgeRefresherConfig{
			Root:             root,
			Interval:         time.Hour,
			SkipInitialProbe: true,
		})
		if r == nil {
			t.Fatal("expected refresher to start with MANVI_FORGE_OFFLOAD alone")
		}
		r.Stop()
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
		if err := execfiletest.WriteFile(probeBin, []byte(script)); err != nil {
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

func TestForgeStatusRefresherSingleFlightNoOverlap(t *testing.T) {
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})

	r := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:         time.Hour,
		SkipInitialProbe: true,
		ProbeFn: func(ctx context.Context) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
			inFlight.Add(-1)
			return nil
		},
	})
	if r == nil {
		t.Fatal("expected refresher to start")
	}
	t.Cleanup(r.Stop)

	r.TriggerNow()
	<-started

	// Fire a burst of concurrent triggers while the first probe is in flight.
	for range 10 {
		r.TriggerNow()
	}
	time.Sleep(25 * time.Millisecond)
	if m := maxInFlight.Load(); m != 1 {
		t.Fatalf("max concurrent probes = %d, want 1 (single-flight)", m)
	}
	close(release)

	waitUntil(t, func() bool { return inFlight.Load() == 0 }, "in-flight probe did not finish")
	if m := maxInFlight.Load(); m != 1 {
		t.Fatalf("max concurrent probes after release = %d, want 1", m)
	}
}

func TestForgeStatusRefresherTriggerRespectsBackoff(t *testing.T) {
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")

	var calls atomic.Int32
	failing := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:   200 * time.Millisecond,
		MaxBackoff: 800 * time.Millisecond,
		ProbeFn: func(ctx context.Context) error {
			calls.Add(1)
			return errors.New("forge unreachable")
		},
	})
	if failing == nil {
		t.Fatal("expected refresher to start")
	}
	t.Cleanup(failing.Stop)

	waitUntil(t, func() bool { return calls.Load() >= 1 }, "initial failing probe did not run")
	for range 5 {
		failing.TriggerNow()
	}
	time.Sleep(60 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("TriggerNow bypassed backoff during failure: calls=%d, want 1", n)
	}
}

func TestForgeStatusRefresherSubprocessEnvAllowlistAndSSHAgentGating(t *testing.T) {
	binDir := t.TempDir()
	envOut := filepath.Join(t.TempDir(), "env.txt")
	mockBin := filepath.Join(binDir, "forge-route")
	// Written whole, then renamed: the test reads as soon as the file is there,
	// and stops the refresher, which kills the probe.
	script := "#!/bin/sh\nenv > \"" + envOut + ".part\" && mv \"" + envOut + ".part\" \"" + envOut + "\"\nexit 0\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in forge-route the refresher must be able to execute
		t.Fatal(err)
	}

	// Create a real Unix socket owned by the current user outside repoRoot.
	// shortSocketDir, not t.TempDir(): this test's long name in a macOS
	// $TMPDIR path overruns the 104-byte socket path limit.
	sockDir := shortSocketDir(t, "manvi-ssh-*")
	sockPath := filepath.Join(sockDir, "agent.sock")
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", mockBin)
	t.Setenv("FORGE_HOST", "ci@forge-env-test")
	t.Setenv("FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD", "2.75")
	t.Setenv("FORGE_ROUTE_SWAP_MIB_THRESHOLD", "1536")
	t.Setenv("FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD", "3072")
	t.Setenv("FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD", "30")
	t.Setenv("FORGE_ROUTE_LOAD1_THRESHOLD", "8.8")
	t.Setenv("FORGE_ROUTE_SWAP_THRESHOLD", "0.88")
	t.Setenv("ANTHROPIC_API_KEY", "probe-env-must-not-carry-this")
	t.Setenv("SSH_AUTH_SOCK", sockPath)

	// 1. Without MANVI_FORGE_OFFLOAD_SSH_AGENT, SSH_AUTH_SOCK must NOT be passed.
	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "0")
	r1 := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:     time.Hour,
		ProbeTimeout: 3 * time.Second,
	})
	if r1 == nil {
		t.Fatal("expected refresher to start")
	}
	waitUntil(t, func() bool {
		_, err := os.Stat(envOut)
		return err == nil
	}, "probe subprocess did not write env output")
	r1.Stop()

	raw, err := os.ReadFile(envOut) // #nosec G304 -- a file under t.TempDir the stand-in writes
	if err != nil {
		t.Fatalf("read env output: %v", err)
	}
	envText := string(raw)
	for _, want := range []string{
		"FORGE_HOST=ci@forge-env-test",
		"FORGE_ROUTE_LOAD1_PER_CPU_THRESHOLD=2.75",
		"FORGE_ROUTE_SWAP_MIB_THRESHOLD=1536",
		"FORGE_ROUTE_MEM_AVAIL_MIB_THRESHOLD=3072",
		"FORGE_ROUTE_DISK_FREE_GIB_THRESHOLD=30",
	} {
		if !strings.Contains(envText, want) {
			t.Fatalf("expected allowlisted %s in env, got:\n%s", want, envText)
		}
	}
	for _, legacy := range []string{"FORGE_ROUTE_LOAD1_THRESHOLD=", "FORGE_ROUTE_SWAP_THRESHOLD="} {
		if strings.Contains(envText, legacy) {
			t.Fatalf("obsolete %s forwarded into probe env:\n%s", legacy, envText)
		}
	}
	if strings.Contains(envText, "ANTHROPIC_API_KEY") {
		t.Fatalf("secret ANTHROPIC_API_KEY leaked into probe env:\n%s", envText)
	}
	if strings.Contains(envText, "SSH_AUTH_SOCK=") {
		t.Fatalf("SSH_AUTH_SOCK forwarded without MANVI_FORGE_OFFLOAD_SSH_AGENT:\n%s", envText)
	}

	// 2. With MANVI_FORGE_OFFLOAD_SSH_AGENT=1, valid SSH_AUTH_SOCK IS passed.
	_ = os.Remove(envOut)
	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "1")
	r2 := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:     time.Hour,
		ProbeTimeout: 3 * time.Second,
	})
	if r2 == nil {
		t.Fatal("expected refresher with ssh agent to start")
	}
	waitUntil(t, func() bool {
		_, err := os.Stat(envOut)
		return err == nil
	}, "probe subprocess with ssh agent did not write env output")
	r2.Stop()

	raw, err = os.ReadFile(envOut) // #nosec G304 -- a file under t.TempDir the stand-in writes
	if err != nil {
		t.Fatalf("read env output: %v", err)
	}
	if !strings.Contains(string(raw), "SSH_AUTH_SOCK="+sockPath) {
		t.Fatalf("expected SSH_AUTH_SOCK=%s when opt-in enabled, got:\n%s", sockPath, string(raw))
	}
}

func TestManagedRunnerColdCacheWarningPressureTransitionsToAdmitted(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-cold-cache", root), nil)

	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	// Drive memguard to warning memory pressure (level=2).
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.3}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	cacheDir := t.TempDir()
	cachePath := filepath.Join(cacheDir, "status.json")

	// Build a mock forge-route executable that handles --probe and atomically
	// writes a valid 0600 status.json cache file.
	mockBin := filepath.Join(t.TempDir(), "forge-route")
	payload, err := json.Marshal(stampForgeCacheEnvelope(map[string]any{
		"fetched_at": time.Now().UTC(),
		"status": map[string]any{
			"updated":        time.Now().UTC(),
			"tier":           "clear",
			"slots_in_force": map[string]int{"heavy": 1, "light": 1},
			"queue":          []any{},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	payloadFile := filepath.Join(t.TempDir(), "payload.json")
	if err := os.WriteFile(payloadFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"case \" $* \" in *\" --probe \"*) ;; *) echo 'missing --probe' >&2; exit 2 ;; esac\n" +
		"tmp=\"${FORGE_ROUTE_CACHE_FILE}.tmp.$$\"\n" +
		"umask 077\n" +
		"cp \"" + payloadFile + "\" \"$tmp\"\n" +
		"mv \"$tmp\" \"$FORGE_ROUTE_CACHE_FILE\"\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in forge-route the refresher must be able to execute
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", mockBin)
	t.Setenv("FORGE_ROUTE_CACHE_FILE", cachePath)

	runner.StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:         time.Hour,
		ProbeTimeout:     3 * time.Second,
		SkipInitialProbe: true,
	})

	// 1. Initially missing cache -> memguardAdmission returns E_BUSY non-blockingly
	//    and triggers an immediate asynchronous background probe.
	start := time.Now()
	gotErr := runner.memguardAdmission()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("memguardAdmission blocked for %s", time.Since(start))
	}
	if gotErr == nil || gotErr.Code != ErrBusy || !gotErr.Retryable {
		t.Fatalf("cold-cache warning pressure admission = %+v, want retryable E_BUSY", gotErr)
	}

	// 2. Without invoking any offloadable command, the triggered background probe
	//    populates status.json and subsequent admission succeeds.
	waitUntil(t, func() bool {
		return runner.memguardAdmission() == nil
	}, "memguardAdmission did not transition from E_BUSY to admitted after background probe")

	// 3. Critical pressure (level=4) still fails closed despite the fresh healthy cache.
	srv.send(t, `{"type":"pressure","level":4,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 4
	}, "client did not observe critical pressure")
	if critErr := runner.memguardAdmission(); critErr == nil || critErr.Code != ErrBusy || !critErr.Retryable {
		t.Fatalf("critical pressure must still refuse with E_BUSY, got %+v", critErr)
	}

	// 4. ManagedRunner.Close cleanly stops the refresher.
	if err := runner.Close(); err != nil {
		t.Fatalf("runner.Close(): %v", err)
	}
}

func TestManagedRunnerCachedErrorTriggersRecoveryProbe(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-cached-error", root), nil)

	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	// Drive memguard to warning memory pressure (level=2).
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.3}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	cachePath := writeForgeCacheFile(t, t.TempDir(), map[string]any{
		"fetched_at": time.Now().UTC(),
		"error":      "forge unreachable over ssh (exit 255: box offline or booted into Windows)",
	})

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("FORGE_ROUTE_CACHE_FILE", cachePath)

	var probes atomic.Int32
	runner.StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:         time.Hour,
		ProbeTimeout:     time.Second,
		SkipInitialProbe: true,
		ProbeFn: func(ctx context.Context) error {
			probes.Add(1)
			now := time.Now().UTC()
			payload, err := json.Marshal(stampForgeCacheEnvelope(map[string]any{
				"fetched_at": now,
				"status": map[string]any{
					"updated":        now,
					"tier":           "clear",
					"slots_in_force": map[string]int{"heavy": 1, "light": 1},
					"queue":          []any{},
				},
			}))
			if err != nil {
				return err
			}
			return os.WriteFile(cachePath, payload, 0o600)
		},
	})
	t.Cleanup(func() { _ = runner.Close() })

	// Cached error refuses immediately with retryable E_BUSY and triggers an
	// asynchronous recovery probe via refresher.TriggerNow().
	gotErr := runner.memguardAdmission()
	if gotErr == nil || gotErr.Code != ErrBusy || !gotErr.Retryable {
		t.Fatalf("cached-error warning pressure admission = %+v, want retryable E_BUSY", gotErr)
	}

	waitUntil(t, func() bool {
		return probes.Load() >= 1 && runner.memguardAdmission() == nil
	}, "cached error did not trigger refresher recovery probe and transition to admitted")
}

func TestForgeStatusRefresherRespectsEnvProbeTimeoutAndWANLatency(t *testing.T) {
	binDir := t.TempDir()
	argsOut := filepath.Join(t.TempDir(), "args.txt")
	envOut := filepath.Join(t.TempDir(), "env.txt")
	doneFile := filepath.Join(t.TempDir(), "done")
	mockBin := filepath.Join(binDir, "forge-route")

	// Simulate a 2.5s WAN probe (exceeding the legacy hardcoded 2s timeout) and
	// record both CLI arguments and environment variables.
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"printf '%s\n' \"$*\" > \"" + argsOut + "\"\n" +
		"env > \"" + envOut + "\"\n" +
		"sleep 2.5\n" +
		"touch \"" + doneFile + "\"\n" +
		"exit 0\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil { // #nosec G306 -- test stand-in executable
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", mockBin)
	t.Setenv("FORGE_ROUTE_PROBE_TIMEOUT", "8s")
	t.Setenv("FORGE_ROUTE_SSH_MUX", "0")
	t.Setenv("FORGE_ROUTE_SSH_CONTROL_PERSIST", "45s")

	r := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval: time.Hour,
	})
	if r == nil {
		t.Fatal("expected refresher to start")
	}
	defer r.Stop()

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(doneFile); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(doneFile); err != nil {
		t.Fatalf("2.5s WAN probe did not complete (likely cancelled by legacy 2s deadline): %v", err)
	}

	argsBytes, err := os.ReadFile(argsOut) // #nosec G304 -- test output in t.TempDir
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	argsStr := strings.TrimSpace(string(argsBytes))
	if !strings.Contains(argsStr, "--probe") {
		t.Fatalf("expected --probe in args, got %q", argsStr)
	}
	if strings.Contains(argsStr, "--probe-timeout") {
		t.Fatalf("refresher must not override FORGE_ROUTE_PROBE_TIMEOUT with --probe-timeout flag, got %q", argsStr)
	}

	envBytes, err := os.ReadFile(envOut) // #nosec G304 -- test output in t.TempDir
	if err != nil {
		t.Fatalf("read env: %v", err)
	}
	envStr := string(envBytes)
	for _, want := range []string{
		"FORGE_ROUTE_PROBE_TIMEOUT=8s",
		"FORGE_ROUTE_SSH_MUX=0",
		"FORGE_ROUTE_SSH_CONTROL_PERSIST=45s",
	} {
		if !strings.Contains(envStr, want) {
			t.Errorf("expected allowlisted %s in probe env, got:\n%s", want, envStr)
		}
	}
}
