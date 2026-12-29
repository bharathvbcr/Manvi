package hosttelemetry

import (
	"strconv"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func calmSnap(now time.Time) HostSnapshot {
	return HostSnapshot{
		PressureLevel:   IntPtr(PressureNormal),
		Load1:           Float64Ptr(1.0),
		Load1PerCPU:     Float64Ptr(0.25),
		CPUs:            4,
		SwapUsedBytes:   Uint64Ptr(0),
		SwapUsedFrac:    Float64Ptr(0),
		PhysBytes:       Uint64Ptr(64 * 1024 * 1024 * 1024),
		MemAvailMiB:     Float64Ptr(16384),
		DiskFreeGiB:     Float64Ptr(100),
		SampledAtUnixMS: now.UnixMilli(),
	}
}

func TestParsersLinuxAndDarwin(t *testing.T) {
	if v, ok := ParseProcLoadavg("1.42 1.15 0.98 2/312 4567\n"); !ok || v != 1.42 {
		t.Fatalf("ParseProcLoadavg = (%v, %v), want (1.42, true)", v, ok)
	}
	if _, ok := ParseProcLoadavg("not-a-number"); ok {
		t.Fatal("expected invalid loadavg to fail")
	}

	meminfo := strings.Join([]string{
		"MemTotal:       16777216 kB",
		"MemAvailable:    4194304 kB",
		"SwapTotal:       2097152 kB",
		"SwapFree:        1048576 kB",
	}, "\n")
	phys, avail, swap, swapTotal := ParseProcMeminfo(meminfo)
	if phys == nil || *phys != 16777216*1024 {
		t.Fatalf("phys = %v, want 16 GiB", phys)
	}
	if avail == nil || *avail != 4096 {
		t.Fatalf("avail = %v, want 4096 MiB", avail)
	}
	if swap == nil || *swap != 1048576*1024 {
		t.Fatalf("swap = %v, want 1 GiB", swap)
	}
	if swapTotal == nil || *swapTotal != 2097152*1024 {
		t.Fatalf("swapTotal = %v, want 2 GiB", swapTotal)
	}

	// Swap disabled (0 kB) must return non-nil pointers to 0.
	_, _, zeroSwap, zeroSwapTotal := ParseProcMeminfo("SwapTotal: 0 kB\nSwapFree: 0 kB\n")
	if zeroSwap == nil || *zeroSwap != 0 || zeroSwapTotal == nil || *zeroSwapTotal != 0 {
		t.Fatalf("expected non-nil 0 for disabled swap, got used=%v total=%v", zeroSwap, zeroSwapTotal)
	}

	// Missing fields must be nil, never 0.
	_, missAvail, missSwap, missSwapTotal := ParseProcMeminfo("MemTotal: 16384000 kB\n")
	if missAvail != nil || missSwap != nil || missSwapTotal != nil {
		t.Fatalf("expected nil for missing meminfo fields, got avail=%v swap=%v swapTotal=%v", missAvail, missSwap, missSwapTotal)
	}

	// HostSnapshot.Clone deep-copies SwapTotalBytes and preserves nil.
	orig := HostSnapshot{
		SwapUsedBytes:  Uint64Ptr(512 * 1024 * 1024),
		SwapTotalBytes: Uint64Ptr(2 * 1024 * 1024 * 1024),
	}
	cloned := orig.Clone()
	if cloned.SwapTotalBytes == nil || *cloned.SwapTotalBytes != *orig.SwapTotalBytes {
		t.Fatalf("cloned.SwapTotalBytes = %v, want %d", cloned.SwapTotalBytes, *orig.SwapTotalBytes)
	}
	*cloned.SwapTotalBytes = 0
	if *orig.SwapTotalBytes != 2*1024*1024*1024 {
		t.Fatalf("mutating cloned.SwapTotalBytes mutated original: got %d", *orig.SwapTotalBytes)
	}
	if (HostSnapshot{}).Clone().SwapTotalBytes != nil {
		t.Fatal("expected nil SwapTotalBytes to stay nil after Clone")
	}

	// Darwin vm.loadavg struct (24 bytes: ldavg[3] uint32 + pad + fscale uint64).
	rawLoad := make([]byte, 24)
	binary.LittleEndian.PutUint32(rawLoad[0:4], 4096)
	binary.LittleEndian.PutUint64(rawLoad[16:24], 2048)
	if v, ok := ParseDarwinLoadavg(rawLoad); !ok || v != 2.0 {
		t.Fatalf("ParseDarwinLoadavg = (%v, %v), want (2.0, true)", v, ok)
	}
	if _, ok := ParseDarwinLoadavg(make([]byte, 8)); ok {
		t.Fatal("short loadavg buffer should fail")
	}

	// Darwin vm.swapusage struct (24 bytes: total, avail, used uint64).
	rawSwap := make([]byte, 24)
	binary.LittleEndian.PutUint64(rawSwap[0:8], 2*1024*1024*1024)
	binary.LittleEndian.PutUint64(rawSwap[8:16], 1024*1024*1024)
	binary.LittleEndian.PutUint64(rawSwap[16:24], 512*1024*1024)
	total, used, ok := ParseDarwinSwapUsage(rawSwap)
	if !ok || total != 2*1024*1024*1024 || used != 512*1024*1024 {
		t.Fatalf("ParseDarwinSwapUsage = (%d, %d, %v), want (2GiB, 512MiB, true)", total, used, ok)
	}

	// Darwin vm_stat output.
	vmStat := strings.Join([]string{
		"Mach Virtual Memory Statistics: (page size of 16384 bytes)",
		"Pages free:                               10240.",
		"Pages active:                             50000.",
		"Pages inactive:                           20480.",
		"Pages purgeable:                           2048.",
	}, "\n")
	if v, ok := ParseDarwinVMStat(vmStat); !ok || v != 512.0 {
		t.Fatalf("ParseDarwinVMStat = (%v, %v), want (512.0, true)", v, ok)
	}
}

func TestLiveSampler(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("live sampler targets linux and darwin, got %s", runtime.GOOS)
	}
	if !SensorsSupported() {
		t.Fatalf("expected SensorsSupported()=true on %s", runtime.GOOS)
	}
	snap := Sample(context.Background(), ".")
	if len(snap.Missing) != 0 {
		t.Fatalf("expected no missing sensors on %s, got %v", runtime.GOOS, snap.Missing)
	}
	if snap.Load1PerCPU == nil || snap.MemAvailMiB == nil || snap.SwapUsedBytes == nil || snap.SwapTotalBytes == nil || snap.DiskFreeGiB == nil {
		t.Fatalf("expected non-nil sensor readings, got %+v", snap)
	}
	if snap.CPUs < 1 || snap.SampledAtUnixMS <= 0 {
		t.Fatalf("expected positive CPUs and timestamp, got %+v", snap)
	}
}

func TestTierPolicyClassifyAndValidate(t *testing.T) {
	pol := DefaultTierPolicy()
	if err := pol.Validate(); err != nil {
		t.Fatalf("DefaultTierPolicy.Validate: %v", err)
	}
	bad := pol
	bad.MemAvailSevereMiB = bad.MemAvailElevatedMiB + 1
	if err := bad.Validate(); err == nil {
		t.Fatal("expected Validate to reject mem_avail_severe_mib > mem_avail_elevated_mib")
	}

	now := time.Unix(1700000000, 0)
	if cls := pol.Classify(calmSnap(now)); cls.Tier != TierClear {
		t.Fatalf("calm snap classified as %q, want clear (reasons=%v)", cls.Tier, cls.Reasons)
	}

	// Pressure warning -> elevated; critical -> severe.
	warn := calmSnap(now)
	warn.PressureLevel = IntPtr(PressureWarning)
	if cls := pol.Classify(warn); cls.Tier != TierElevated {
		t.Fatalf("warning pressure classified as %q, want elevated", cls.Tier)
	}
	crit := calmSnap(now)
	crit.PressureLevel = IntPtr(PressureCritical)
	if cls := pol.Classify(crit); cls.Tier != TierSevere {
		t.Fatalf("critical pressure classified as %q, want severe", cls.Tier)
	}

	// Shed-only metrics cap at elevated.
	shed := calmSnap(now)
	shed.Load1PerCPU = Float64Ptr(12.0)
	shed.SwapUsedBytes = Uint64Ptr(16 * 1024 * 1024 * 1024)
	if cls := pol.Classify(shed); cls.Tier != TierElevated {
		t.Fatalf("shed-only metrics classified as %q, want elevated", cls.Tier)
	}

	// Missing required sensor never classifies clear.
	miss := calmSnap(now)
	miss.MemAvailMiB = nil
	cls := pol.Classify(miss)
	if cls.Tier != TierElevated || !slices.Contains(cls.Missing, SensorMemAvailMiB) {
		t.Fatalf("missing mem_avail_mib classified as tier=%q missing=%v, want elevated", cls.Tier, cls.Missing)
	}
}

func TestGovernorHysteresisAndMissingSensorEscalation(t *testing.T) {
	now := time.Unix(1700000000, 0)
	gov := NewGovernor(DefaultTierPolicy())

	elev := calmSnap(now)
	elev.MemAvailMiB = Float64Ptr(1536)
	sev := calmSnap(now)
	sev.MemAvailMiB = Float64Ptr(512)

	// 3-sample enter hysteresis to elevated.
	for i := range 2 {
		if obs := gov.Observe(elev); obs.Tier != TierClear {
			t.Fatalf("elev sample %d: tier=%q, want clear", i+1, obs.Tier)
		}
	}
	if obs := gov.Observe(elev); obs.Tier != TierElevated {
		t.Fatalf("3rd elev sample: tier=%q, want elevated", obs.Tier)
	}

	// 3-sample enter hysteresis to severe.
	for i := range 2 {
		if obs := gov.Observe(sev); obs.Tier != TierElevated {
			t.Fatalf("sev sample %d: tier=%q, want elevated", i+1, obs.Tier)
		}
	}
	if obs := gov.Observe(sev); obs.Tier != TierSevere {
		t.Fatalf("3rd sev sample: tier=%q, want severe", obs.Tier)
	}

	// 5-sample exit hysteresis back to clear.
	for i := range 4 {
		if obs := gov.Observe(calmSnap(now)); obs.Tier != TierSevere {
			t.Fatalf("calm sample %d: tier=%q, want severe", i+1, obs.Tier)
		}
	}
	if obs := gov.Observe(calmSnap(now)); obs.Tier != TierClear {
		t.Fatalf("5th calm sample: tier=%q, want clear", obs.Tier)
	}

	// Transient missing sensor after calm -> immediate elevated; 3 consecutive -> severe.
	miss := calmSnap(now)
	miss.MemAvailMiB = nil
	if obs := gov.Observe(miss); obs.Tier != TierElevated {
		t.Fatalf("1st miss after calm: tier=%q, want elevated", obs.Tier)
	}
	if obs := gov.Observe(miss); obs.Tier != TierElevated {
		t.Fatalf("2nd miss after calm: tier=%q, want elevated", obs.Tier)
	}
	if obs := gov.Observe(miss); obs.Tier != TierSevere {
		t.Fatalf("3rd consecutive miss: tier=%q, want severe", obs.Tier)
	}

	// Never-read missing sensor escalates immediately to severe.
	freshGov := NewGovernor(DefaultTierPolicy())
	if obs := freshGov.Observe(miss); obs.Tier != TierSevere {
		t.Fatalf("never-read missing sensor: tier=%q, want severe", obs.Tier)
	}
}

func TestGovernorEscalationCause(t *testing.T) {
	now := time.Unix(1700000000, 0)

	t.Run("missing sensor triggers severe with sensor_unavailable cause", func(t *testing.T) {
		gov := NewGovernor(DefaultTierPolicy())
		miss := calmSnap(now)
		miss.MemAvailMiB = nil

		obs := gov.Observe(miss)
		if obs.Tier != TierSevere {
			t.Fatalf("tier=%q, want severe", obs.Tier)
		}
		if obs.Cause != EscalationCauseSensorUnavailable {
			t.Fatalf("cause=%q, want %q", obs.Cause, EscalationCauseSensorUnavailable)
		}

		// Recovery samples keep TierSevere and sensor_unavailable until ExitSamples clear it.
		for i := range 4 {
			rec := gov.Observe(calmSnap(now))
			if rec.Tier != TierSevere || rec.Cause != EscalationCauseSensorUnavailable {
				t.Fatalf("recovery sample %d: tier=%q cause=%q, want severe/%q", i+1, rec.Tier, rec.Cause, EscalationCauseSensorUnavailable)
			}
		}
		cleared := gov.Observe(calmSnap(now))
		if cleared.Tier != TierClear || cleared.Cause != EscalationCauseNone {
			t.Fatalf("5th recovery sample: tier=%q cause=%q, want clear/%q", cleared.Tier, cleared.Cause, EscalationCauseNone)
		}
	})

	t.Run("real thresholds trigger severe with pressure cause", func(t *testing.T) {
		gov := NewGovernor(DefaultTierPolicy())
		sev := calmSnap(now)
		sev.MemAvailMiB = Float64Ptr(512)

		var obs Observation
		for range DefaultEnterSamples {
			obs = gov.Observe(sev)
		}
		if obs.Tier != TierSevere {
			t.Fatalf("tier=%q, want severe", obs.Tier)
		}
		if obs.Cause != EscalationCausePressure {
			t.Fatalf("cause=%q, want %q", obs.Cause, EscalationCausePressure)
		}
	})

	t.Run("both missing sensor and severe threshold trigger mixed cause", func(t *testing.T) {
		gov := NewGovernor(DefaultTierPolicy())
		both := calmSnap(now)
		both.MemAvailMiB = Float64Ptr(512)
		both.DiskFreeGiB = nil

		obs := gov.Observe(both)
		if obs.Tier != TierSevere {
			t.Fatalf("tier=%q, want severe", obs.Tier)
		}
		if obs.Cause != EscalationCauseMixed {
			t.Fatalf("cause=%q, want %q", obs.Cause, EscalationCauseMixed)
		}
	})
}

func TestAtomicStateFileWriteReadStalenessAndSymlinkRejection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "memguard")
	statePath := filepath.Join(dir, "state.json")
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	snap := calmSnap(now)
	snap.PressureLevel = IntPtr(PressureWarning)
	if err := WriteSnapshotAtomic(statePath, snap); err != nil {
		t.Fatalf("WriteSnapshotAtomic: %v", err)
	}

	// Verify 0600 permissions and zero leftover temp files.
	fi, err := os.Lstat(statePath)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file perm = %#o, want 0600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Fatalf("unexpected files in state dir: %v", entries)
	}

	// Fresh read (< 10s).
	got, fresh, err := ReadSnapshotFresh(statePath, now.Add(5*time.Second), DefaultMaxAge)
	if err != nil || !fresh {
		t.Fatalf("ReadSnapshotFresh(5s) = (fresh=%v, err=%v), want fresh", fresh, err)
	}
	if got.PressureLevel == nil || *got.PressureLevel != PressureWarning {
		t.Fatalf("got pressure_level=%v, want %d", got.PressureLevel, PressureWarning)
	}

	// Stale read (> 10s) must return fresh=false.
	_, fresh, err = ReadSnapshotFresh(statePath, now.Add(11*time.Second), DefaultMaxAge)
	if err != nil || fresh {
		t.Fatalf("ReadSnapshotFresh(11s) = (fresh=%v, err=%v), want stale", fresh, err)
	}

	// ReadOrSample uses state-file when fresh, direct when stale or absent.
	s1, src1 := ReadOrSample(context.Background(), statePath, ".", now.Add(2*time.Second), DefaultMaxAge)
	if src1 != "state-file" || s1.PressureLevel == nil || *s1.PressureLevel != PressureWarning {
		t.Fatalf("ReadOrSample(fresh) = (%+v, %q), want state-file", s1, src1)
	}
	_, src2 := ReadOrSample(context.Background(), statePath, ".", now.Add(15*time.Second), DefaultMaxAge)
	if src2 != "direct" {
		t.Fatalf("ReadOrSample(stale) source = %q, want direct", src2)
	}
	_, src3 := ReadOrSample(context.Background(), filepath.Join(dir, "missing.json"), ".", now, DefaultMaxAge)
	if src3 != "direct" {
		t.Fatalf("ReadOrSample(missing) source = %q, want direct", src3)
	}

	// Symlink target rejection.
	targetFile := filepath.Join(t.TempDir(), "real.json")
	_ = os.WriteFile(targetFile, []byte("{}"), 0o600)
	symlinkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(targetFile, symlinkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := WriteSnapshotAtomic(symlinkPath, snap); err == nil {
		t.Fatal("expected WriteSnapshotAtomic to reject symlink target")
	}
	if _, _, err := ReadSnapshotFresh(symlinkPath, now, DefaultMaxAge); err == nil {
		t.Fatal("expected ReadSnapshotFresh to reject symlink target")
	}

	// Symlink directory rejection.
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink dir: %v", err)
	}
	if err := WriteSnapshotAtomic(filepath.Join(linkDir, "state.json"), snap); err == nil {
		t.Fatal("expected WriteSnapshotAtomic to reject symlink directory")
	}
}

func TestVersionedTierContractAndSnapshotRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "memguard")
	statePath := filepath.Join(dir, "state.json")
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	snap := calmSnap(now)
	snap.SchemaVersion = SnapshotSchemaVersion
	snap.Tier = TierElevated
	snap.RawTier = TierElevated
	snap.Reasons = []string{"pressure_level=2 (elevated)"}

	if !snap.HasDaemonTier() {
		t.Fatal("expected HasDaemonTier() == true for v1 snapshot")
	}
	cloned := snap.Clone()
	cloned.Reasons[0] = "mutated"
	if snap.Reasons[0] != "pressure_level=2 (elevated)" {
		t.Fatalf("Clone did not deep-copy Reasons: %v", snap.Reasons)
	}

	if err := WriteSnapshotAtomic(statePath, snap); err != nil {
		t.Fatalf("WriteSnapshotAtomic: %v", err)
	}
	got, fresh, err := ReadSnapshotFresh(statePath, now.Add(time.Second), DefaultMaxAge)
	if err != nil || !fresh {
		t.Fatalf("ReadSnapshotFresh = (fresh=%v, err=%v), want fresh", fresh, err)
	}
	if !got.HasDaemonTier() || got.Tier != TierElevated || got.RawTier != TierElevated || !slices.Equal(got.Reasons, snap.Reasons) {
		t.Fatalf("round-trip mismatch: got=%+v want tier=%q reasons=%v", got, TierElevated, snap.Reasons)
	}

	// Legacy v0 snapshot without tier remains backward-compatible.
	legacy := calmSnap(now)
	if legacy.HasDaemonTier() {
		t.Fatal("expected HasDaemonTier() == false for legacy v0 snapshot")
	}
	if err := ValidateTierContract(0, "", ""); err != nil {
		t.Fatalf("ValidateTierContract(v0) = %v, want nil", err)
	}

	// Unknown future schema version and invalid tier must fail loudly.
	for _, tc := range []struct {
		name    string
		version int
		tier    Tier
		rawTier Tier
	}{
		{"future_version", SnapshotSchemaVersion + 1, TierElevated, TierElevated},
		{"negative_version", -1, TierClear, TierClear},
		{"v1_missing_tier", SnapshotSchemaVersion, "", TierClear},
		{"v1_invalid_tier", SnapshotSchemaVersion, Tier("bogus"), TierClear},
		{"v1_invalid_raw_tier", SnapshotSchemaVersion, TierClear, Tier("bogus")},
	} {
		if err := ValidateTierContract(tc.version, tc.tier, tc.rawTier); err == nil {
			t.Errorf("%s: ValidateTierContract(%d, %q, %q) = nil, want error", tc.name, tc.version, tc.tier, tc.rawTier)
		}
	}

	// WriteSnapshotAtomic and ReadSnapshotFresh both refuse an unknown schema_version loudly.
	future := calmSnap(now)
	future.SchemaVersion = SnapshotSchemaVersion + 1
	future.Tier = TierSevere
	if err := WriteSnapshotAtomic(statePath, future); err == nil {
		t.Fatalf("WriteSnapshotAtomic(future) = nil, want error")
	}
	futureJSON := []byte(`{"schema_version":2,"kind":"host_snapshot","tier":"severe","sampled_at_unix_ms":` + strconv.FormatInt(now.UnixMilli(), 10) + `}`)
	if err := os.WriteFile(statePath, futureJSON, 0o600); err != nil {
		t.Fatalf("WriteFile(future): %v", err)
	}
	if _, fresh, err := ReadSnapshotFresh(statePath, now.Add(time.Second), DefaultMaxAge); err == nil || fresh {
		t.Fatalf("ReadSnapshotFresh(future) = (fresh=%v, err=%v), want error", fresh, err)
	}
}

func TestGovernorSync(t *testing.T) {
	now := time.Unix(1700000000, 0)

	// Nil receiver must not panic.
	var nilGov *Governor
	nilGov.Sync(TierSevere, EscalationCausePressure)

	gov := NewGovernor(DefaultTierPolicy())

	// Seed stale enter history (2 elevated samples), then Sync to severe.
	elev := calmSnap(now)
	elev.MemAvailMiB = Float64Ptr(1536)
	gov.Observe(elev)
	gov.Observe(elev)

	gov.Sync(TierSevere, EscalationCausePressure)
	if got := gov.Current(); got != TierSevere {
		t.Fatalf("Current() after Sync(severe) = %q, want %q", got, TierSevere)
	}

	// Local severe sample stays severe immediately on tick 1 & 2.
	sev := calmSnap(now)
	sev.MemAvailMiB = Float64Ptr(512)
	for i := range 2 {
		obs := gov.Observe(sev)
		if obs.Tier != TierSevere || obs.Cause != EscalationCausePressure {
			t.Fatalf("severe tick %d after Sync: got (tier=%q, cause=%q), want (severe, pressure)", i+1, obs.Tier, obs.Cause)
		}
	}

	// Sync resets stale history so 5 full clear samples are required to exit severe.
	gov.Sync(TierSevere, EscalationCauseNone)
	for i := range 4 {
		obs := gov.Observe(calmSnap(now))
		if obs.Tier != TierSevere || obs.Cause != EscalationCausePressure {
			t.Fatalf("clear tick %d after Sync(severe): got (tier=%q, cause=%q), want (severe, pressure)", i+1, obs.Tier, obs.Cause)
		}
	}
	obs := gov.Observe(calmSnap(now))
	if obs.Tier != TierClear || obs.Cause != EscalationCauseNone {
		t.Fatalf("5th clear tick after Sync(severe): got (tier=%q, cause=%q), want (clear, none)", obs.Tier, obs.Cause)
	}

	// Sync to clear resets tier and cause cleanly.
	gov.Sync(TierSevere, EscalationCauseSensorUnavailable)
	gov.Sync(TierClear, EscalationCausePressure)
	if got := gov.Current(); got != TierClear {
		t.Fatalf("Current() after Sync(clear) = %q, want %q", got, TierClear)
	}
	obs = gov.Observe(calmSnap(now))
	if obs.Tier != TierClear || obs.Cause != EscalationCauseNone {
		t.Fatalf("Observe(calm) after Sync(clear): got (tier=%q, cause=%q), want (clear, none)", obs.Tier, obs.Cause)
	}
}

