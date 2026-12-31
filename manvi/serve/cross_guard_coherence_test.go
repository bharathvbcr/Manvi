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

	// Expire state.json past StateMaxAge and verify local Governor stays Severe
	// immediately on tick 1 and tick 2 after disconnect (zero fail-open ticks),
	// then recovers to Clear after 5 consecutive local clear ticks.
	clock.now = clock.now.Add(hosttelemetry.DefaultMaxAge + 2*time.Second)
	localMu.Lock()
	localSevere = true
	localMu.Unlock()
	for i := 0; i < 2; i++ {
		clock.now = clock.now.Add(5 * time.Second)
		steward.Tick(context.Background())
		if got := steward.Status().Tier; got != ResourceTierSevere {
			t.Fatalf("S3 tick %d: local fallback dropped out of TierSevere after disconnect: tier=%q", i+1, got)
		}
		if err := steward.CheckAdmissionFor(AdmissionOpLaunch); err == nil || err.Code != ErrBusy {
			t.Fatalf("S3 tick %d: local fallback CheckAdmissionFor = %+v, want E_BUSY", i+1, err)
		}
	}

	localMu.Lock()
	localSevere = false
	localMu.Unlock()
	for i := 0; i < 4; i++ {
		clock.now = clock.now.Add(5 * time.Second)
		steward.Tick(context.Background())
		if got := steward.Status().Tier; got != ResourceTierSevere {
			t.Fatalf("S3 clear tick %d: local fallback exited TierSevere before 5 clear samples: tier=%q", i+1, got)
		}
	}
	clock.now = clock.now.Add(5 * time.Second)
	steward.Tick(context.Background())
	if got := steward.Status().Tier; got != ResourceTierClear {
		t.Fatalf("S3: local fallback did not recover to TierClear after 5 local clear ticks: tier=%q", got)
	}
	if err := steward.CheckAdmission(); err != nil {
		t.Fatalf("S3: local fallback CheckAdmission after recovery = %+v, want nil", err)
	}
}

func TestCrossGuardDaemonDiskCompositionGovernorSyncAndRetryMetadata(t *testing.T) {
	t.Run("case1_local_disk_low_and_unreadable_override_clear_daemon", func(t *testing.T) {
		srv := startMockMemguardServer(t)
		statePath := filepath.Join(t.TempDir(), "memguard", "state.json")
		clock := &stateStewardClock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}

		var (
			diskMu  sync.Mutex
			diskGiB = 1.0
			diskOK  = true
		)
		diskFn := func(string) (float64, bool) {
			diskMu.Lock()
			defer diskMu.Unlock()
			return diskGiB, diskOK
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
			directSample:      calmDirect(clock.Now),
			diskFreeGiB:       diskFn,
		})
		steward.SetMemguardStatusSource(client.Status)
		steward.SetMemguardTierSource(client.TierState)
		steward.SetMemguardSnapshotSource(client.LatestSnapshot)

		publishClearDaemon := func() {
			clock.now = clock.now.Add(2 * time.Second)
			snap := hosttelemetry.HostSnapshot{
				SchemaVersion:   hosttelemetry.SnapshotSchemaVersion,
				Tier:            hosttelemetry.TierClear,
				RawTier:         hosttelemetry.TierClear,
				PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureNormal),
				Load1:           hosttelemetry.Float64Ptr(0.5),
				Load1PerCPU:     hosttelemetry.Float64Ptr(0.1),
				CPUs:            4,
				SwapUsedBytes:   hosttelemetry.Uint64Ptr(0),
				PhysBytes:       hosttelemetry.Uint64Ptr(64 << 30),
				MemAvailMiB:     hosttelemetry.Float64Ptr(32768),
				DiskFreeGiB:     hosttelemetry.Float64Ptr(500),
				SampledAtUnixMS: clock.Now().UnixMilli(),
			}
			if err := hosttelemetry.WriteSnapshotAtomic(statePath, snap); err != nil {
				t.Fatalf("WriteSnapshotAtomic: %v", err)
			}
			evBytes, err := json.Marshal(map[string]any{
				"type":           "pressure",
				"schema_version": hosttelemetry.SnapshotSchemaVersion,
				"tier":           hosttelemetry.TierClear,
				"raw_tier":       hosttelemetry.TierClear,
				"level":          hosttelemetry.PressureNormal,
			})
			if err != nil {
				t.Fatalf("marshal pressure event: %v", err)
			}
			srv.send(t, string(evBytes))
			snapBytes, err := json.Marshal(memguardEvent{Type: "snapshot", Snapshot: &snap})
			if err != nil {
				t.Fatalf("marshal snapshot event: %v", err)
			}
			srv.send(t, string(snapBytes))
			waitUntil(t, func() bool {
				ts := client.TierState()
				gotSnap, ok := client.LatestSnapshot()
				return ts.Connected && ts.HasTier && ts.Tier == hosttelemetry.TierClear && ok && gotSnap.SampledAtUnixMS == snap.SampledAtUnixMS
			}, "client did not observe clear daemon tier and snapshot")
		}

		// Subcase 1a: DiskPath < 2 GiB while memguard reports clear.
		publishClearDaemon()
		st := steward.Tick(context.Background())
		if st.Tier != ResourceTierSevere {
			t.Fatalf("low disk Tick().Tier = %q, want %q", st.Tier, ResourceTierSevere)
		}
		if got := steward.Status().Tier; got != ResourceTierSevere {
			t.Fatalf("low disk Status().Tier = %q, want %q", got, ResourceTierSevere)
		}
		if dirs := steward.Directives(); !dirs.PauseNewLaunches || dirs.Tier != ResourceTierSevere {
			t.Fatalf("low disk Directives() = %+v, want Tier=severe and PauseNewLaunches=true", dirs)
		}
		if err := steward.CheckAdmissionFor(AdmissionOpLaunch); err == nil || err.Code != ErrBusy || err.Reason != ReasonHostPressureSevere || err.RetryAfterMs <= 0 {
			t.Fatalf("low disk CheckAdmissionFor = %+v, want E_BUSY with ReasonHostPressureSevere and RetryAfterMs > 0", err)
		}

		// Subcase 1b: DiskPath unreadable (statfs fails) while memguard reports clear.
		diskMu.Lock()
		diskOK = false
		diskMu.Unlock()
		publishClearDaemon()
		st = steward.Tick(context.Background())
		if st.Tier != ResourceTierSevere || st.Cause != EscalationCauseSensorUnavailable {
			t.Fatalf("unreadable disk Tick() = (tier=%q, cause=%q), want (severe, sensor_unavailable)", st.Tier, st.Cause)
		}
		if st := steward.Status(); st.Tier != ResourceTierSevere || st.Cause != EscalationCauseSensorUnavailable {
			t.Fatalf("unreadable disk Status() = (tier=%q, cause=%q), want (severe, sensor_unavailable)", st.Tier, st.Cause)
		}
		if dirs := steward.Directives(); !dirs.PauseNewLaunches || dirs.Tier != ResourceTierSevere || dirs.Cause != EscalationCauseSensorUnavailable {
			t.Fatalf("unreadable disk Directives() = %+v, want Tier=severe Cause=sensor_unavailable PauseNewLaunches=true", dirs)
		}
		if err := steward.CheckAdmissionFor(AdmissionOpLaunch); err == nil || err.Code != ErrBusy || err.Reason != ReasonHostSensorUnavailable || err.RetryAfterMs <= 0 {
			t.Fatalf("unreadable disk CheckAdmissionFor = %+v, want E_BUSY with ReasonHostSensorUnavailable and RetryAfterMs > 0", err)
		}
	})

	t.Run("case2_disconnect_from_severe_preserves_severe_then_recovers_after_5_clear_ticks", func(t *testing.T) {
		srv := startMockMemguardServer(t)
		statePath := filepath.Join(t.TempDir(), "memguard", "state.json")
		clock := &stateStewardClock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}

		var (
			localMu     sync.Mutex
			localSevere = true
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
		steward.SetMemguardTierSource(client.TierState)
		steward.SetMemguardSnapshotSource(client.LatestSnapshot)

		// Daemon reports severe over IPC + snapshot; steward observes it.
		clock.now = clock.now.Add(2 * time.Second)
		sevSnap := hosttelemetry.HostSnapshot{
			SchemaVersion:   hosttelemetry.SnapshotSchemaVersion,
			Tier:            hosttelemetry.TierSevere,
			RawTier:         hosttelemetry.TierSevere,
			Reasons:         []string{"pressure_level=4 (severe)"},
			PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureCritical),
			Load1:           hosttelemetry.Float64Ptr(0.5),
			Load1PerCPU:     hosttelemetry.Float64Ptr(0.1),
			CPUs:            4,
			SwapUsedBytes:   hosttelemetry.Uint64Ptr(0),
			PhysBytes:       hosttelemetry.Uint64Ptr(64 << 30),
			MemAvailMiB:     hosttelemetry.Float64Ptr(256),
			DiskFreeGiB:     hosttelemetry.Float64Ptr(500),
			SampledAtUnixMS: clock.Now().UnixMilli(),
		}
		evBytes, err := json.Marshal(map[string]any{
			"type":           "pressure",
			"schema_version": hosttelemetry.SnapshotSchemaVersion,
			"tier":           hosttelemetry.TierSevere,
			"raw_tier":       hosttelemetry.TierSevere,
			"reasons":        sevSnap.Reasons,
			"level":          hosttelemetry.PressureCritical,
		})
		if err != nil {
			t.Fatal(err)
		}
		srv.send(t, string(evBytes))
		snapBytes, err := json.Marshal(memguardEvent{Type: "snapshot", Snapshot: &sevSnap})
		if err != nil {
			t.Fatal(err)
		}
		srv.send(t, string(snapBytes))
		waitUntil(t, func() bool {
			ts := client.TierState()
			_, ok := client.LatestSnapshot()
			return ts.Connected && ts.HasTier && ts.Tier == hosttelemetry.TierSevere && ok
		}, "client did not observe severe daemon tier")

		steward.Tick(context.Background())
		if got := steward.Status().Tier; got != ResourceTierSevere {
			t.Fatalf("connected severe tier = %q, want severe", got)
		}

		// Disconnect memguard and expire state.json.
		_ = srv.ln.Close()
		srv.mu.Lock()
		if srv.conn != nil {
			_ = srv.conn.Close()
		}
		srv.mu.Unlock()
		waitUntil(t, func() bool { return !client.Connected() }, "client did not disconnect")
		clock.now = clock.now.Add(hosttelemetry.DefaultMaxAge + 2*time.Second)

		// Tick 1 and Tick 2 must remain severe and reject launches with ErrBusy.
		for i := 0; i < 2; i++ {
			clock.now = clock.now.Add(5 * time.Second)
			steward.Tick(context.Background())
			if got := steward.Status().Tier; got != ResourceTierSevere {
				t.Fatalf("disconnect tick %d: Status().Tier = %q, want severe", i+1, got)
			}
			if err := steward.CheckAdmissionFor(AdmissionOpLaunch); err == nil || err.Code != ErrBusy {
				t.Fatalf("disconnect tick %d: CheckAdmissionFor = %+v, want E_BUSY", i+1, err)
			}
		}

		// 5 consecutive local clear ticks recover to clear.
		localMu.Lock()
		localSevere = false
		localMu.Unlock()
		for i := 0; i < 4; i++ {
			clock.now = clock.now.Add(5 * time.Second)
			steward.Tick(context.Background())
			if got := steward.Status().Tier; got != ResourceTierSevere {
				t.Fatalf("clear tick %d: Status().Tier = %q, want severe before 5th clear tick", i+1, got)
			}
		}
		clock.now = clock.now.Add(5 * time.Second)
		steward.Tick(context.Background())
		if got := steward.Status().Tier; got != ResourceTierClear {
			t.Fatalf("5th clear tick: Status().Tier = %q, want clear", got)
		}
		if err := steward.CheckAdmissionFor(AdmissionOpLaunch); err != nil {
			t.Fatalf("5th clear tick: CheckAdmissionFor = %+v, want nil", err)
		}
	})

	t.Run("case3_connected_liveMemguardTier_populates_reason_retry_after_and_op_subject", func(t *testing.T) {
		srv := startMockMemguardServer(t)
		var logBuf syncBuffer
		client := NewMemguardClient(srv.path, &logBuf)
		t.Cleanup(func() { _ = client.Close() })
		waitUntil(t, client.Connected, "memguard client did not connect")

		steward := NewHostResourceSteward(HostResourceConfig{
			DisableStateFile:  true,
			DiskPath:          t.TempDir(),
			SkipInitialSample: true,
			diskFreeGiB:       func(string) (float64, bool) { return 500, true },
		})
		steward.SetMemguardTierSource(client.TierState)

		evBytes, err := json.Marshal(map[string]any{
			"type":           "pressure",
			"schema_version": hosttelemetry.SnapshotSchemaVersion,
			"tier":           hosttelemetry.TierSevere,
			"raw_tier":       hosttelemetry.TierSevere,
			"reasons":        []string{"pressure_level=4 (severe)"},
			"level":          hosttelemetry.PressureCritical,
		})
		if err != nil {
			t.Fatal(err)
		}
		srv.send(t, string(evBytes))
		waitUntil(t, func() bool {
			ts := client.TierState()
			return ts.Connected && ts.HasTier && ts.Tier == hosttelemetry.TierSevere
		}, "client did not observe severe tier")

		for _, op := range []AdmissionOperation{AdmissionOpLaunch, AdmissionOpContinue, AdmissionOpMavi} {
			got := steward.CheckAdmissionFor(op)
			if got == nil {
				t.Fatalf("op=%q: CheckAdmissionFor = nil, want E_BUSY", op)
			}
			if got.Code != ErrBusy || !got.Retryable {
				t.Fatalf("op=%q: got code=%q retryable=%v, want retryable E_BUSY", op, got.Code, got.Retryable)
			}
			if got.Reason != ReasonHostPressureSevere {
				t.Fatalf("op=%q: Reason = %q, want %q", op, got.Reason, ReasonHostPressureSevere)
			}
			if got.RetryAfterMs != retryAfterPressureMs {
				t.Fatalf("op=%q: RetryAfterMs = %d, want %d", op, got.RetryAfterMs, retryAfterPressureMs)
			}
			wantSubject := admissionOpSubject(op)
			if !strings.Contains(got.Message, wantSubject) {
				t.Fatalf("op=%q: Message = %q, want substring %q", op, got.Message, wantSubject)
			}
		}

		// Schema mismatch over IPC must keep distinct contract error wording and
		// admissionOpSubject(op), and is not retryable: only a version change fixes it.
		srv.send(t, `{"type":"pressure","schema_version":99,"tier":"clear","raw_tier":"clear","level":1}`)
		waitUntil(t, func() bool {
			return client.TierState().SchemaErr != ""
		}, "client did not observe schema error")
		for _, op := range []AdmissionOperation{AdmissionOpLaunch, AdmissionOpContinue, AdmissionOpMavi} {
			got := steward.CheckAdmissionFor(op)
			if got == nil || got.Code != ErrDependency || got.Retryable || got.Reason != ReasonMemguardSchemaMismatch {
				t.Fatalf("schema err op=%q: got %+v, want non-retryable E_DEPENDENCY", op, got)
			}
			if !strings.Contains(got.Message, "memguard IPC contract error") {
				t.Fatalf("schema err op=%q: Message = %q, want distinct IPC contract error wording", op, got.Message)
			}
			if !strings.Contains(got.Message, admissionOpSubject(op)) {
				t.Fatalf("schema err op=%q: Message = %q, want op subject %q", op, got.Message, admissionOpSubject(op))
			}
			if got.RetryAfterMs != 0 {
				t.Fatalf("schema err op=%q: RetryAfterMs = %d, want none", op, got.RetryAfterMs)
			}
		}
	})
}
