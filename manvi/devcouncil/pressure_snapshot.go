package devcouncil

import (
	"encoding/json/v2"
	"time"
)

// pressureStateEnv is the variable forge-route reads Manvi's host pressure
// reading from.
const pressureStateEnv = "FORGE_ROUTE_PRESSURE_STATE"

// PressureSnapshotSchemaVersion is the version of the FORGE_ROUTE_PRESSURE_STATE
// document. forge-route has not yet published its side of this contract
// (forge-sched #29 is open); the shape here is the one Manvi sends, pinned by
// testdata/forge_route_pressure_state.golden.json.
const PressureSnapshotSchemaVersion = 1

// PressureSnapshot is Manvi's reading of host pressure: sent to forge-route as
// FORGE_ROUTE_PRESSURE_STATE and used by localExecEnv to cap build
// parallelism. pressure_level, load1, swap_used_frac, swap_hot and sampled_at
// are always written, since zero is a real reading for each; tier and source
// are left out when unknown, and recommended_max_parallel when there is no
// recommendation.
type PressureSnapshot struct {
	Version                int       `json:"version"`
	Tier                   string    `json:"tier,omitempty"`
	PressureLevel          int       `json:"pressure_level"`
	Load1                  float64   `json:"load1"`
	SwapUsedFrac           float64   `json:"swap_used_frac"`
	SwapHot                bool      `json:"swap_hot"`
	RecommendedMaxParallel int       `json:"recommended_max_parallel,omitzero"`
	Source                 string    `json:"source,omitempty"`
	SampledAt              time.Time `json:"sampled_at"`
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
