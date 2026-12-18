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
)

func TestForgeStatusRefresherGating(t *testing.T) {
	repoRoot := t.TempDir()
	outsideBin := filepath.Join(t.TempDir(), "forge-route")
	insideBin := filepath.Join(repoRoot, "forge-route")

	cases := []struct {
		name     string
		offload  string
		admit    string
		bin      string
		repoRoot string
		want     bool
	}{
		{"both off", "0", "0", outsideBin, repoRoot, false},
		{"offload off", "0", "1", outsideBin, repoRoot, false},
		{"pressure admit off", "1", "0", outsideBin, repoRoot, false},
		{"empty bin", "1", "1", "", repoRoot, false},
		{"relative bin never resolved from PATH", "1", "1", "forge-route", repoRoot, false},
		{"bin inside repo root rejected", "1", "1", insideBin, repoRoot, false},
		{"both on with valid absolute bin outside root", "1", "1", outsideBin, repoRoot, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MANVI_FORGE_OFFLOAD", tc.offload)
			t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", tc.admit)
			t.Setenv("MANVI_FORGE_ROUTE_BIN", tc.bin)

			var calls atomic.Int32
			r := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
				Interval: 10 * time.Millisecond,
				RepoRoot: tc.repoRoot,
				ProbeFunc: func(ctx context.Context) error {
					calls.Add(1)
					return nil
				},
			})
			t.Cleanup(r.Stop)

			got := r.Start(context.Background())
			if got != tc.want {
				t.Fatalf("Start() = %v, want %v", got, tc.want)
			}
			if !tc.want {
				time.Sleep(30 * time.Millisecond)
				if n := calls.Load(); n != 0 {
					t.Fatalf("disabled refresher invoked probe %d times", n)
				}
			}
		})
	}
}

func TestForgeStatusRefresherScheduledAndCleanShutdown(t *testing.T) {
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", filepath.Join(t.TempDir(), "forge-route"))

	var calls atomic.Int32
	r := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
		Interval: 20 * time.Millisecond,
		ProbeFunc: func(ctx context.Context) error {
			calls.Add(1)
			return nil
		},
	})
	if !r.Start(context.Background()) {
		t.Fatal("expected refresher to start")
	}

	waitUntil(t, func() bool { return calls.Load() >= 3 }, "refresher did not run on schedule")

	r.Stop()
	afterStop := calls.Load()
	time.Sleep(60 * time.Millisecond)
	if calls.Load() != afterStop {
		t.Fatalf("refresher continued probing after Stop(): before=%d after=%d", afterStop, calls.Load())
	}
	// Idempotent Stop.
	r.Stop()
}

func TestForgeStatusRefresherSingleFlightNoOverlap(t *testing.T) {
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", filepath.Join(t.TempDir(), "forge-route"))

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var total atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})

	r := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
		Interval:         time.Hour,
		SkipInitialProbe: true,
		ProbeFunc: func(ctx context.Context) error {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			total.Add(1)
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
	if !r.Start(context.Background()) {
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

func TestForgeStatusRefresherExponentialBackoff(t *testing.T) {
	r := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
		Interval:   10 * time.Second,
		MaxBackoff: 60 * time.Second,
	})
	want := []time.Duration{
		10 * time.Second,
		20 * time.Second,
		40 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	for i, w := range want {
		if got := r.backoffDelay(i + 1); got != w {
			t.Fatalf("backoffDelay(%d) = %s, want %s", i+1, got, w)
		}
	}

	// Verify TriggerNow does not bypass backoff while Forge is failing.
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", filepath.Join(t.TempDir(), "forge-route"))

	var calls atomic.Int32
	failing := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
		Interval:   200 * time.Millisecond,
		MaxBackoff: 800 * time.Millisecond,
		ProbeFunc: func(ctx context.Context) error {
			calls.Add(1)
			return errors.New("forge unreachable")
		},
	})
	if !failing.Start(context.Background()) {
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
	script := "#!/bin/sh\nenv > \"" + envOut + "\"\nexit 0\n"
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// Create a real Unix socket owned by the current user outside repoRoot.
	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "agent.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", mockBin)
	t.Setenv("FORGE_HOST", "ci@forge-env-test")
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret-must-not-leak")
	t.Setenv("SSH_AUTH_SOCK", sockPath)

	// 1. Without MANVI_FORGE_OFFLOAD_SSH_AGENT, SSH_AUTH_SOCK must NOT be passed.
	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "0")
	r := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
		Interval:     time.Hour,
		ProbeTimeout: 3 * time.Second,
	})
	if err := r.probeOnce(context.Background()); err != nil {
		t.Fatalf("probeOnce failed: %v", err)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatalf("read env output: %v", err)
	}
	envText := string(raw)
	if !strings.Contains(envText, "FORGE_HOST=ci@forge-env-test") {
		t.Fatalf("expected allowlisted FORGE_HOST in env, got:\n%s", envText)
	}
	if strings.Contains(envText, "ANTHROPIC_API_KEY") {
		t.Fatalf("secret ANTHROPIC_API_KEY leaked into probe env:\n%s", envText)
	}
	if strings.Contains(envText, "SSH_AUTH_SOCK=") {
		t.Fatalf("SSH_AUTH_SOCK forwarded without MANVI_FORGE_OFFLOAD_SSH_AGENT:\n%s", envText)
	}

	// 2. With MANVI_FORGE_OFFLOAD_SSH_AGENT=1, valid SSH_AUTH_SOCK IS passed.
	t.Setenv("MANVI_FORGE_OFFLOAD_SSH_AGENT", "1")
	if err := r.probeOnce(context.Background()); err != nil {
		t.Fatalf("probeOnce with ssh agent failed: %v", err)
	}
	raw, err = os.ReadFile(envOut)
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
	payload, err := json.Marshal(map[string]any{
		"fetched_at": time.Now().UTC(),
		"status": map[string]any{
			"updated":        time.Now().UTC(),
			"tier":           "clear",
			"slots_in_force": map[string]int{"heavy": 1, "light": 1},
			"queue":          []any{},
		},
	})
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
	if err := os.WriteFile(mockBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("MANVI_FORGE_ROUTE_BIN", mockBin)
	t.Setenv("FORGE_ROUTE_CACHE_FILE", cachePath)

	refresher := NewForgeStatusRefresher(ForgeStatusRefresherConfig{
		Interval:         time.Hour,
		ProbeTimeout:     3 * time.Second,
		SkipInitialProbe: true,
	})
	if !refresher.Start(context.Background()) {
		t.Fatal("expected refresher to start")
	}
	runner.SetForgeStatusRefresher(refresher)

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
