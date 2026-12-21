//go:build linux || darwin

package serve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

// severeStateSnapshot is a published snapshot whose memory reading alone is
// severe; every other sensor is calm.
func severeStateSnapshot(at time.Time) hosttelemetry.HostSnapshot {
	return hosttelemetry.HostSnapshot{
		PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureNormal),
		Load1:           hosttelemetry.Float64Ptr(0.5),
		Load1PerCPU:     hosttelemetry.Float64Ptr(0.1),
		CPUs:            4,
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(0),
		PhysBytes:       hosttelemetry.Uint64Ptr(64 << 30),
		MemAvailMiB:     hosttelemetry.Float64Ptr(100),
		DiskFreeGiB:     hosttelemetry.Float64Ptr(500),
		SampledAtUnixMS: at.UnixMilli(),
	}
}

// calmDirect stands in for the kernel sampler: every sensor calm, stamped
// with the steward's clock.
func calmDirect(now func() time.Time) func(context.Context, string) hosttelemetry.HostSnapshot {
	return func(context.Context, string) hosttelemetry.HostSnapshot {
		return hosttelemetry.HostSnapshot{
			PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureNormal),
			Load1:           hosttelemetry.Float64Ptr(0.5),
			Load1PerCPU:     hosttelemetry.Float64Ptr(0.1),
			CPUs:            4,
			SwapUsedBytes:   hosttelemetry.Uint64Ptr(0),
			PhysBytes:       hosttelemetry.Uint64Ptr(64 << 30),
			MemAvailMiB:     hosttelemetry.Float64Ptr(32768),
			DiskFreeGiB:     hosttelemetry.Float64Ptr(500),
			SampledAtUnixMS: now().UnixMilli(),
		}
	}
}

func writeStateFile(t *testing.T, path string, snap hosttelemetry.HostSnapshot, mode os.FileMode) {
	t.Helper()
	raw, err := hosttelemetry.MarshalEnvelope(&snap, hosttelemetry.KindHostSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

type stateStewardClock struct{ now time.Time }

func (c *stateStewardClock) Now() time.Time { return c.now }

func newStateFileSteward(t *testing.T, statePath string, clock *stateStewardClock, disk func(string) (float64, bool)) *HostResourceSteward {
	t.Helper()
	if disk == nil {
		disk = func(string) (float64, bool) { return 500, true }
	}
	return NewHostResourceSteward(HostResourceConfig{
		StateFile:         statePath,
		DiskPath:          t.TempDir(),
		Now:               clock.Now,
		SkipInitialSample: true,
		directSample:      calmDirect(clock.Now),
		diskFreeGiB:       disk,
	})
}

// A snapshot stamped in the future must not read as fresh: it would stay
// "fresh" until the clock caught up with it.
func TestHostResourceStateFileRejectsFutureSampledAt(t *testing.T) {
	clock := &stateStewardClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	statePath := filepath.Join(t.TempDir(), "memguard", "state.json")
	writeStateFile(t, statePath, severeStateSnapshot(clock.now.Add(time.Hour)), 0o600)
	steward := newStateFileSteward(t, statePath, clock, nil)

	st := steward.Tick(context.Background())
	if st.Sample.MemAvailMiB == nil || *st.Sample.MemAvailMiB != 32768 {
		t.Fatalf("future-stamped state file was used: sample=%+v", st.Sample)
	}
	if err := checkHostStateSampledAt(clock.now.Add(time.Millisecond).UnixMilli(), clock.now, time.Minute); !errors.Is(err, errHostStateUntrusted) {
		t.Fatalf("checkHostStateSampledAt(future) = %v, want errHostStateUntrusted", err)
	}
	if err := checkHostStateSampledAt(clock.now.UnixMilli(), clock.now, time.Minute); err != nil {
		t.Fatalf("checkHostStateSampledAt(now) = %v, want nil", err)
	}
}

// A state file any other user could have written is not read.
func TestHostResourceStateFileRefusesGroupOrWorldWritableAndForeignOwner(t *testing.T) {
	clock := &stateStewardClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	for _, mode := range []os.FileMode{0o620, 0o602, 0o666} {
		statePath := filepath.Join(t.TempDir(), "state.json")
		writeStateFile(t, statePath, severeStateSnapshot(clock.now), mode)
		if _, err := readHostStateSnapshot(statePath, clock.now, time.Minute); !errors.Is(err, errHostStateUntrusted) {
			t.Fatalf("mode %v: readHostStateSnapshot = %v, want errHostStateUntrusted", mode, err)
		}
		st := newStateFileSteward(t, statePath, clock, nil).Tick(context.Background())
		if st.Sample.MemAvailMiB == nil || *st.Sample.MemAvailMiB != 32768 {
			t.Fatalf("mode %v: writable state file was used: sample=%+v", mode, st.Sample)
		}
	}

	statePath := filepath.Join(t.TempDir(), "state.json")
	writeStateFile(t, statePath, severeStateSnapshot(clock.now), 0o600)
	if _, err := readHostStateSnapshot(statePath, clock.now, time.Minute); err != nil {
		t.Fatalf("owner-only state file refused: %v", err)
	}
	fi, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := hostStateFileTrusted(fi, os.Geteuid()+1); !errors.Is(err, errHostStateUntrusted) {
		t.Fatalf("hostStateFileTrusted(foreign uid) = %v, want errHostStateUntrusted", err)
	}

	link := filepath.Join(t.TempDir(), "link.json")
	if err := os.Symlink(statePath, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readHostStateSnapshot(link, clock.now, time.Minute); err == nil {
		t.Fatal("symlinked state file was read")
	}
}

// Re-reading one published snapshot must not count toward the 3-sample enter
// run: three ticks over one severe snapshot are one severe observation.
func TestHostResourceStateFileSnapshotIsNotObservedTwice(t *testing.T) {
	clock := &stateStewardClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	statePath := filepath.Join(t.TempDir(), "state.json")
	writeStateFile(t, statePath, severeStateSnapshot(clock.now), 0o600)
	steward := newStateFileSteward(t, statePath, clock, nil)

	for i := 0; i < 3; i++ {
		clock.now = clock.now.Add(time.Second)
		steward.Tick(context.Background())
	}
	if st := steward.Status(); st.Tier == ResourceTierSevere {
		t.Fatalf("one published snapshot re-read three times reached severe: %+v", st)
	}
	if e := steward.CheckAdmission(); e != nil {
		t.Fatalf("one published snapshot re-read three times refused admission: %+v", e)
	}

	// Three distinct severe snapshots still enter severe.
	for i := 0; i < 3; i++ {
		clock.now = clock.now.Add(time.Second)
		writeStateFile(t, statePath, severeStateSnapshot(clock.now), 0o600)
		steward.Tick(context.Background())
	}
	if st := steward.Status(); st.Tier != ResourceTierSevere {
		t.Fatalf("three distinct severe snapshots did not enter severe: %+v", st)
	}
}

// Disk space is always the steward's own statfs of DiskPath, never the
// published snapshot's reading of some other volume.
func TestHostResourceStateFileDiskFreeIsOwnStatfs(t *testing.T) {
	clock := &stateStewardClock{now: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)}
	statePath := filepath.Join(t.TempDir(), "state.json")
	snap := severeStateSnapshot(clock.now)
	snap.MemAvailMiB = hosttelemetry.Float64Ptr(32768)
	snap.DiskFreeGiB = hosttelemetry.Float64Ptr(900)
	writeStateFile(t, statePath, snap, 0o600)

	steward := newStateFileSteward(t, statePath, clock, func(string) (float64, bool) { return 0.5, true })
	st := steward.Tick(context.Background())
	if st.Sample.DiskFreeGiB == nil || *st.Sample.DiskFreeGiB != 0.5 {
		t.Fatalf("disk_free_gib = %v, want the steward's own 0.5", st.Sample.DiskFreeGiB)
	}
	if st.Sample.MemAvailMiB == nil || *st.Sample.MemAvailMiB != 32768 {
		t.Fatalf("state file was not used for the other sensors: %+v", st.Sample)
	}
	if st.RawTier != ResourceTierSevere {
		t.Fatalf("raw tier = %q, want severe from the own disk reading", st.RawTier)
	}

	clock.now = clock.now.Add(time.Second)
	snap.SampledAtUnixMS = clock.now.UnixMilli()
	writeStateFile(t, statePath, snap, 0o600)
	steward = newStateFileSteward(t, statePath, clock, func(string) (float64, bool) { return 0, false })
	st = steward.Tick(context.Background())
	if st.Sample.DiskFreeGiB != nil {
		t.Fatalf("a failed statfs kept the snapshot's disk reading: %v", *st.Sample.DiskFreeGiB)
	}
	found := false
	for _, m := range st.MissingSensors {
		if m == sensorDiskFreeGiB {
			found = true
		}
	}
	if !found {
		t.Fatalf("a failed statfs did not name %s missing: %v", sensorDiskFreeGiB, st.MissingSensors)
	}
}
