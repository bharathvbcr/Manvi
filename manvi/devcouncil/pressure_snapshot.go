package devcouncil

import (
	"encoding/json/v2"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

// pressureStateEnv is the legacy variable forge-route used to read Manvi's
// host pressure reading from.
//
// Deprecated: Manvi and forge-route now share host telemetry through
// FORGE_ROUTE_STATE_FILE pointing to an atomic hosttelemetry.HostSnapshot JSON
// file.
const pressureStateEnv = "FORGE_ROUTE_PRESSURE_STATE"

// forgeRouteStateFileEnv is the canonical environment variable pointing to an
// atomic hosttelemetry.HostSnapshot JSON file shared by memguard, Manvi, and
// forge-route.
const forgeRouteStateFileEnv = "FORGE_ROUTE_STATE_FILE"

// PressureSnapshotSchemaVersion is the version of the legacy
// FORGE_ROUTE_PRESSURE_STATE document, pinned by
// testdata/forge_route_pressure_state.golden.json.
//
// Deprecated: Use hosttelemetry.HostSnapshot via FORGE_ROUTE_STATE_FILE.
const PressureSnapshotSchemaVersion = 1

// PressureSnapshot is Manvi's reading of host pressure: used by localExecEnv
// to cap build parallelism and converted to a canonical
// hosttelemetry.HostSnapshot file for FORGE_ROUTE_STATE_FILE when invoking
// forge-route. pressure_level, load1, swap_used_frac, swap_hot and sampled_at
// are always written by envValue, since zero is a real reading for each; tier
// and source are left out when unknown, and recommended_max_parallel when there
// is no recommendation.
type PressureSnapshot struct {
	Version                int                         `json:"version"`
	Tier                   string                      `json:"tier,omitempty"`
	PressureLevel          int                         `json:"pressure_level"`
	Load1                  float64                     `json:"load1"`
	SwapUsedFrac           float64                     `json:"swap_used_frac"`
	SwapHot                bool                        `json:"swap_hot"`
	RecommendedMaxParallel int                         `json:"recommended_max_parallel,omitzero"`
	Source                 string                      `json:"source,omitempty"`
	SampledAt              time.Time                   `json:"sampled_at"`
	HostSnapshot           *hosttelemetry.HostSnapshot `json:"-"`
}

// ToHostSnapshot converts s into a canonical hosttelemetry.HostSnapshot
// suitable for atomic publishing to FORGE_ROUTE_STATE_FILE. When s already
// carries a full HostSnapshot from memguard or the steward, that snapshot is
// preserved verbatim (with SampledAtUnixMS filled if missing).
func (s PressureSnapshot) ToHostSnapshot(now time.Time) hosttelemetry.HostSnapshot {
	sampledAt := s.SampledAt
	if sampledAt.IsZero() {
		sampledAt = now
	}
	if sampledAt.IsZero() {
		sampledAt = time.Now()
	}
	if s.HostSnapshot != nil {
		cp := s.HostSnapshot.Clone()
		if cp.SampledAtUnixMS <= 0 {
			cp.SampledAtUnixMS = sampledAt.UTC().UnixMilli()
		}
		return cp
	}
	cpus := runtime.NumCPU()
	if cpus <= 0 {
		cpus = 1
	}
	load1PerCPU := s.Load1 / float64(cpus)
	swapBytes := uint64(0)
	if s.SwapHot {
		swapBytes = 4 * 1024 * 1024 * 1024 // 4 GiB (>= 2048 MiB elevated threshold)
	}
	memAvailMiB := 8192.0
	tier := strings.ToLower(strings.TrimSpace(s.Tier))
	switch tier {
	case string(hosttelemetry.TierSevere):
		if s.PressureLevel < hosttelemetry.PressureCritical {
			memAvailMiB = 512.0
		}
	case string(hosttelemetry.TierElevated):
		if s.PressureLevel < hosttelemetry.PressureWarning && !s.SwapHot && load1PerCPU < hosttelemetry.DefaultTierPolicy().Load1PerCPUElevated {
			memAvailMiB = 1536.0
		}
	}
	hs := hosttelemetry.HostSnapshot{
		Load1:           hosttelemetry.Float64Ptr(s.Load1),
		Load1PerCPU:     hosttelemetry.Float64Ptr(load1PerCPU),
		CPUs:            cpus,
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(swapBytes),
		SwapUsedFrac:    hosttelemetry.Float64Ptr(s.SwapUsedFrac),
		MemAvailMiB:     hosttelemetry.Float64Ptr(memAvailMiB),
		DiskFreeGiB:     hosttelemetry.Float64Ptr(100.0),
		SampledAtUnixMS: sampledAt.UTC().UnixMilli(),
	}
	if s.PressureLevel > 0 {
		hs.PressureLevel = hosttelemetry.IntPtr(s.PressureLevel)
	}
	return hs
}

// envValue is the FORGE_ROUTE_PRESSURE_STATE value for s: the version filled
// in when unset, a missing sample time taken as now, in UTC. ok is false when
// the snapshot cannot be encoded, and then nothing is sent.
func (s PressureSnapshot) envValue(now time.Time) (string, bool) {
	if s.Version == 0 {
		s.Version = PressureSnapshotSchemaVersion
	}
	if s.SampledAt.IsZero() {
		s.SampledAt = now
	}
	s.SampledAt = s.SampledAt.UTC()
	b, err := json.Marshal(s)
	if err != nil {
		return "", false
	}
	return string(b), true
}
