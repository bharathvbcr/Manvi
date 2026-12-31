//go:build linux || darwin

package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

// TestCrossGuardCoherenceScenarios verifies end-to-end coherence across
// memguard's hosttelemetry.Governor, IPC + atomic state.json publishing,
// MemguardClient, and HostResourceSteward:
//
//   - S1a: Warning pressure -> daemon emits tier=elevated; both MemguardClient
//     and HostResourceSteward admit launches (zero conflict) while directives
//     emit throttle_concurrency.
//   - S1b: Swap alignment (>= 2048 MiB) -> daemon emits tier=elevated with
//     swap_used_mib reason; both guards admit launches.
//   - S2: Sustained Critical pressure (3 x 2s = 6s) -> daemon transitions to
//     tier=severe on tick 3 and broadcasts over IPC + state.json; both
//     MemguardClient and HostResourceSteward immediately return retryable E_BUSY.
//   - S3: Disconnected memguard + stale state.json -> MemguardClient reports
//     disconnected and HostResourceSteward falls back cleanly to its local
//     hosttelemetry.Governor without panics or stale locks.
//   - Schema versioning: unknown schema_version is refused loudly over IPC and
//     state.json.
func TestCrossGuardCoherenceScenarios(t *testing.T) {
	srv := startMockMemguardServer(t)
	statePath := filepath.Join(t.TempDir(), "memguard", "state.json")
	clock := &stateStewardClock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}

	var (
		localMu     sync.Mutex
		localSevere bool
	)
	directSampler := func(context.Context, string) hosttelemetry.HostSnapshot {
		localMu.Lock()
		sev := localSevere
		localMu.Unlock()
		memAvail := 32768.0
		pressure := hosttelemetry.PressureNormal
		if sev {
			memAvail = 256.0
			pressure = hosttelemetry.PressureCritical
		}
		return hosttelemetry.HostSnapshot{
			PressureLevel:   hosttelemetry.IntPtr(pressure),
			Load1:           hosttelemetry.Float64Ptr(0.5),
			Load1PerCPU:     hosttelemetry.Float64Ptr(0.1),
			CPUs:            4,
			SwapUsedBytes:   hosttelemetry.Uint64Ptr(0),
			PhysBytes:       hosttelemetry.Uint64Ptr(64 << 30),
			MemAvailMiB:     hosttelemetry.Float64Ptr(memAvail),
			DiskFreeGiB:     hosttelemetry.Float64Ptr(500),
			SampledAtUnixMS: clock.Now().UnixMilli(),
		}
	}

	var logBuf syncBuffer
	client := NewMemguardClient(srv.path, &logBuf)
	t.Cleanup(func() { _ = client.Close() })
	waitUntil(t, client.Connected, "memguard client did not connect")

	steward := NewHostResourceSteward(HostResourceConfig{
		StateFile:         statePath,
		StateMaxAge:       hosttelemetry.DefaultMaxAge,
		DiskPath:          t.TempDir(),
		Now:               clock.Now,
		SkipInitialSample: true,
		directSample:      directSampler,
		diskFreeGiB:       func(string) (float64, bool) { return 500, true },
	})
	steward.SetMemguardStatusSource(client.Status)
	steward.SetMemguardTierSource(client.TierState)

	// Simulate memguard's 2s tick governor publishing canonical versioned tier
	// over both IPC and state.json.
	daemonGov := hosttelemetry.NewGovernor(hosttelemetry.DefaultTierPolicy())
	daemonTick := func(pressure int, swapBytes uint64) hosttelemetry.Observation {
		clock.now = clock.now.Add(2 * time.Second)
		snap := hosttelemetry.HostSnapshot{
			PressureLevel:   hosttelemetry.IntPtr(pressure),
			Load1:           hosttelemetry.Float64Ptr(0.5),
			Load1PerCPU:     hosttelemetry.Float64Ptr(0.1),
			CPUs:            4,
			SwapUsedBytes:   hosttelemetry.Uint64Ptr(swapBytes),
			PhysBytes:       hosttelemetry.Uint64Ptr(64 << 30),
			MemAvailMiB:     hosttelemetry.Float64Ptr(16384),
			DiskFreeGiB:     hosttelemetry.Float64Ptr(500),
			SampledAtUnixMS: clock.Now().UnixMilli(),
		}
		obs := daemonGov.Observe(snap)
		snap.SchemaVersion = hosttelemetry.SnapshotSchemaVersion
		snap.Tier = obs.Tier
		snap.RawTier = obs.RawTier
		snap.Reasons = obs.Reasons
		if err := hosttelemetry.WriteSnapshotAtomic(statePath, snap); err != nil {
			t.Fatalf("WriteSnapshotAtomic: %v", err)
		}
		evBytes, err := json.Marshal(map[string]any{
			"type":           "pressure",
			"schema_version": hosttelemetry.SnapshotSchemaVersion,
			"tier":           obs.Tier,
			"raw_tier":       obs.RawTier,
			"reasons":        obs.Reasons,
			"level":          pressure,
			"swap_hot":       swapBytes >= 2*1024*1024*1024,
		})
		if err != nil {
			t.Fatalf("marshal IPC event: %v", err)
		}
		srv.send(t, string(evBytes))
		waitUntil(t, func() bool {
			ts := client.TierState()
			return ts.Connected && ts.HasTier && ts.Tier == obs.Tier && ts.RawTier == obs.RawTier
		}, "client did not observe daemon tier "+string(obs.Tier))
		return obs
	}

	// S1a: Warning pressure (3 x 2s ticks -> tier=elevated).
	// Both MemguardClient and HostResourceSteward must ADMIT (no E_BUSY) and agree on TierElevated.
	for i := 0; i < 3; i++ {
		daemonTick(hosttelemetry.PressureWarning, 0)
	}
	if err := client.AdmissionError(); err != nil {
		t.Fatalf("S1a: MemguardClient refused Warning (tier=elevated): %+v", err)
	}
	if err := steward.CheckAdmission(); err != nil {
		t.Fatalf("S1a: HostResourceSteward refused Warning (tier=elevated): %+v", err)
	}
	if got := steward.Status().Tier; got != ResourceTierElevated {
		t.Fatalf("S1a: HostResourceSteward tier = %q, want %q", got, ResourceTierElevated)
	}
	if dirs := steward.Directives(); dirs.PauseNewLaunches || len(dirs.Codes) == 0 || dirs.Codes[0] != DirectiveThrottleConcurrency {
		t.Fatalf("S1a: unexpected directives under Warning: %+v", dirs)
	}

	// Recover to clear (5 x 2s ticks).
	for i := 0; i < 5; i++ {
		daemonTick(hosttelemetry.PressureNormal, 0)
	}
	if got := steward.Status().Tier; got != ResourceTierClear {
		t.Fatalf("recovery: tier = %q, want clear", got)
	}

	// S1b: Swap alignment (3 GiB >= 2048 MiB for 3 x 2s ticks -> tier=elevated).
	// Both guards must ADMIT and agree on TierElevated.
	for i := 0; i < 3; i++ {
		daemonTick(hosttelemetry.PressureNormal, 3<<30)
	}
	if err := client.AdmissionError(); err != nil {
		t.Fatalf("S1b: MemguardClient refused elevated swap (tier=elevated): %+v", err)
	}
	if err := steward.CheckAdmission(); err != nil {
		t.Fatalf("S1b: HostResourceSteward refused elevated swap (tier=elevated): %+v", err)
	}
	if got := steward.Status().Tier; got != ResourceTierElevated {
		t.Fatalf("S1b: HostResourceSteward tier = %q, want %q", got, ResourceTierElevated)
	}

	// S2: Sustained Critical pressure (3 x 2s = 6s).
	// Ticks 1 & 2 stay elevated (admitted); Tick 3 transitions to severe and
	// BOTH MemguardClient and HostResourceSteward return retryable E_BUSY immediately
	// (without waiting for HostResourceSteward's 5s poll loop).
	for i := 0; i < 2; i++ {
		daemonTick(hosttelemetry.PressureCritical, 0)
		if err := client.AdmissionError(); err != nil {
			t.Fatalf("S2 tick %d: MemguardClient refused before 3rd critical sample: %+v", i+1, err)
		}
		if err := steward.CheckAdmission(); err != nil {
			t.Fatalf("S2 tick %d: HostResourceSteward refused before 3rd critical sample: %+v", i+1, err)
		}
	}
	daemonTick(hosttelemetry.PressureCritical, 0)
	mgErr := client.AdmissionError()
	stErr := steward.CheckAdmission()
	if mgErr == nil || mgErr.Code != ErrBusy || !mgErr.Retryable {
		t.Fatalf("S2 tick 3: MemguardClient = %+v, want retryable E_BUSY", mgErr)
	}
	if stErr == nil || stErr.Code != ErrBusy || !stErr.Retryable {
		t.Fatalf("S2 tick 3: HostResourceSteward = %+v, want retryable E_BUSY", stErr)
	}
	if got := steward.Status().Tier; got != ResourceTierSevere {
		t.Fatalf("S2 tick 3: HostResourceSteward tier = %q, want %q", got, ResourceTierSevere)
	}

	// Also verify state.json-only consumption (when IPC is not attached) adopts
	// the fresh daemon tier in a single Tick without a second 3-sample hysteresis.
	stateOnlySteward := NewHostResourceSteward(HostResourceConfig{
		StateFile:         statePath,
		StateMaxAge:       hosttelemetry.DefaultMaxAge,
		DiskPath:          t.TempDir(),
		Now:               clock.Now,
		SkipInitialSample: true,
		directSample:      directSampler,
		diskFreeGiB:       func(string) (float64, bool) { return 500, true },
	})
	stSnap := stateOnlySteward.Tick(context.Background())
	if stSnap.Tier != ResourceTierSevere {
		t.Fatalf("state.json-only steward Tick tier = %q, want %q in 1 tick", stSnap.Tier, ResourceTierSevere)
	}
	if err := stateOnlySteward.CheckAdmission(); err == nil || err.Code != ErrBusy {
		t.Fatalf("state.json-only steward CheckAdmission = %+v, want E_BUSY", err)
	}

	// Unknown schema_version over IPC must be refused loudly and fail closed.
	srv.send(t, `{"type":"pressure","schema_version":99,"tier":"clear","raw_tier":"clear","level":1}`)
	waitUntil(t, func() bool {
		return client.TierState().SchemaErr != ""
	}, "client did not record unsupported schema version error")
	if !strings.Contains(logBuf.String(), "refusing unsupported memguard event schema") {
		t.Fatalf("expected loud log on unknown schema version, got %q", logBuf.String())
	}
	if err := client.AdmissionError(); err == nil || err.Code != ErrDependency || err.Retryable || err.Reason != ReasonMemguardSchemaMismatch || err.RetryAfterMs != 0 {
		t.Fatalf("unknown IPC schema_version should fail closed with non-retryable E_DEPENDENCY (%q), got %+v", ReasonMemguardSchemaMismatch, err)
	}
	if err := steward.CheckAdmission(); err == nil || err.Code != ErrDependency || err.Retryable || err.Reason != ReasonMemguardSchemaMismatch || err.RetryAfterMs != 0 {
		t.Fatalf("steward under unknown IPC schema_version should fail closed with non-retryable E_DEPENDENCY (%q), got %+v", ReasonMemguardSchemaMismatch, err)
	}

	// Unknown schema_version in state.json must be rejected loudly by readHostStateSnapshot.
	// hosttelemetry.MarshalEnvelope refuses to write a version it does not
	// own, so the future file is written as a v1 envelope with its version
	// field rewritten, the way a newer memguard would publish it.
	futureSnap := severeStateSnapshot(clock.Now())
	futureSnap.Tier = hosttelemetry.TierSevere
	writeStateFile(t, statePath, futureSnap, 0o600)
	var futureDoc map[string]any
	if raw, err := os.ReadFile(statePath); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(raw, &futureDoc); err != nil {
		t.Fatal(err)
	}
	futureDoc["schema_version"] = hosttelemetry.SnapshotSchemaVersion + 1
	futureRaw, err := json.Marshal(futureDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, futureRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readHostStateSnapshot(statePath, clock.Now(), hosttelemetry.DefaultMaxAge); !errors.Is(err, errHostStateUntrusted) {
		t.Fatalf("readHostStateSnapshot(future schema_version) = %v, want errHostStateUntrusted", err)
	}

	// S3: memguard disconnects and state.json exceeds StateMaxAge ->
	// MemguardClient reports disconnected and HostResourceSteward falls back cleanly
	// to its local hosttelemetry.Governor.
	_ = srv.ln.Close()
	srv.mu.Lock()
	if srv.conn != nil {
		_ = srv.conn.Close()
	}
	srv.mu.Unlock()
	waitUntil(t, func() bool { return !client.Connected() }, "client did not disconnect")
	if err := client.AdmissionError(); err != nil {
		t.Fatalf("S3: disconnected MemguardClient should return nil, got %+v", err)
	}

	// Expire state.json past StateMaxAge and drive local Governor to Severe (3 ticks) then Clear (5 ticks).
	clock.now = clock.now.Add(hosttelemetry.DefaultMaxAge + 2*time.Second)
	localMu.Lock()
	localSevere = true
	localMu.Unlock()
	for i := 0; i < 3; i++ {
		clock.now = clock.now.Add(5 * time.Second)
		steward.Tick(context.Background())
	}
	if got := steward.Status().Tier; got != ResourceTierSevere {
		t.Fatalf("S3: local fallback did not reach TierSevere after 3 local severe ticks: tier=%q", got)
	}
	if err := steward.CheckAdmission(); err == nil || err.Code != ErrBusy {
		t.Fatalf("S3: local fallback CheckAdmission = %+v, want E_BUSY", err)
	}

	localMu.Lock()
	localSevere = false
	localMu.Unlock()
	for i := 0; i < 5; i++ {
		clock.now = clock.now.Add(5 * time.Second)
		steward.Tick(context.Background())
	}
	if got := steward.Status().Tier; got != ResourceTierClear {
		t.Fatalf("S3: local fallback did not recover to TierClear after 5 local clear ticks: tier=%q", got)
	}
	if err := steward.CheckAdmission(); err != nil {
		t.Fatalf("S3: local fallback CheckAdmission after recovery = %+v, want nil", err)
	}
}
