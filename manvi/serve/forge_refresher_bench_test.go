//go:build unix

package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// TestForgeStatusRefresherBenchmarkSuite verifies the 10-trial admission and
// backoff acceptance criteria:
//   - ManagedRunner.memguardAdmission p95 < 5ms with zero SSH calls on admission path
//   - Warning-pressure admission: 0/10 on cold-cache baseline vs 10/10 after warm-up (< 15s)
//   - Exponential backoff caps background probes per minute during repeated SSH failures
func TestForgeStatusRefresherBenchmarkSuite(t *testing.T) {
	const trials = 10
	const maxAdmissionP95 = 5 * time.Millisecond
	const maxWarmupTime = 15 * time.Second

	srv := startMockMemguardServer(t)
	root := t.TempDir()
	runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-bench", root), nil)
	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.3}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	cachePath := filepath.Join(t.TempDir(), "status.json")
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
	t.Setenv("FORGE_ROUTE_CACHE_FILE", cachePath)

	// 1. Baseline (cold cache, no background refresher): 0/10 warning-pressure admissions.
	baselineAdmitted := 0
	for range trials {
		if runner.memguardAdmission() == nil {
			baselineAdmitted++
		}
	}
	if baselineAdmitted != 0 {
		t.Fatalf("cold-cache baseline admitted %d/%d trials, want 0/%d", baselineAdmitted, trials, trials)
	}

	// 2. Patched build with background refresher: measure warm-up time,
	// 10/10 warning-pressure admissions, p50/p95 latency, and zero SSH calls on admission path.
	var bgProbes atomic.Int32
	warmupStart := time.Now()
	runner.StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:     12 * time.Second,
		ProbeTimeout: 2 * time.Second,
		MaxBackoff:   2 * time.Minute,
		ProbeFn: func(ctx context.Context) error {
			bgProbes.Add(1)
			now := time.Now().UTC()
			payload, _ := json.Marshal(stampForgeCacheEnvelope(map[string]any{
				"fetched_at": now,
				"status": map[string]any{
					"updated":        now,
					"tier":           "clear",
					"slots_in_force": map[string]int{"heavy": 1, "light": 1},
					"queue":          []any{},
				},
			}))
			return os.WriteFile(cachePath, payload, 0o600)
		},
	})
	defer func() { _ = runner.Close() }()

	waitUntil(t, func() bool {
		return runner.memguardAdmission() == nil
	}, "refresher failed to warm cache")
	warmupDuration := time.Since(warmupStart)
	if warmupDuration >= maxWarmupTime {
		t.Fatalf("startup warm-up took %v, want < %v", warmupDuration, maxWarmupTime)
	}

	probesBeforeAdmission := bgProbes.Load()
	latencies := make([]time.Duration, 0, trials)
	patchedAdmitted := 0
	for range trials {
		start := time.Now()
		err := runner.memguardAdmission()
		latencies = append(latencies, time.Since(start))
		if err == nil {
			patchedAdmitted++
		}
	}
	probesAfterAdmission := bgProbes.Load()

	if patchedAdmitted != trials {
		t.Fatalf("patched build admitted %d/%d trials, want %d/%d", patchedAdmitted, trials, trials, trials)
	}
	if probesAfterAdmission != probesBeforeAdmission {
		t.Fatalf("admission path triggered %d SSH probes, want 0", probesAfterAdmission-probesBeforeAdmission)
	}

	slices.Sort(latencies)
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95+99)/100-1]
	if p95 >= maxAdmissionP95 {
		t.Fatalf("memguardAdmission p95 = %v (p50 = %v), exceeds %v fail criterion", p95, p50, maxAdmissionP95)
	}

	// 3. Simulate 1 minute of repeated SSH failures using exact backoff schedule
	// and verify probes/minute stays strictly within the backoff cap (<= 3 probes/min).
	simulatedProbesInMinute := 0
	elapsed := time.Duration(0)
	failures := 0
	for elapsed < time.Minute {
		simulatedProbesInMinute++
		failures++
		elapsed += forgeRefresherDelay(defaultForgeRefreshInterval, defaultForgeRefreshMaxBackoff, failures)
	}
	const maxBackoffProbesPerMinute = 3
	if simulatedProbesInMinute > maxBackoffProbesPerMinute {
		t.Fatalf("backoff schedule issued %d probes in 1 minute, exceeds cap %d", simulatedProbesInMinute, maxBackoffProbesPerMinute)
	}

	// Also verify live refresher stops cleanly under repeated failures.
	failRefresher := StartForgeStatusRefresher(ForgeRefresherConfig{
		Interval:     15 * time.Millisecond,
		ProbeTimeout: 50 * time.Millisecond,
		MaxBackoff:   120 * time.Millisecond,
		ProbeFn: func(ctx context.Context) error {
			return errors.New("ssh exit 255")
		},
	})
	failRefresher.Stop()

	t.Logf("BENCHMARK SUMMARY (10 trials): baseline_admitted=%d/10 patched_admitted=%d/10 warmup=%v admission_p50=%v admission_p95=%v admission_ssh_calls=0 backoff_probes_per_min=%d",
		baselineAdmitted, patchedAdmitted, warmupDuration, p50, p95, simulatedProbesInMinute)
}
