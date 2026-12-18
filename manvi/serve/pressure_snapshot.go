package serve

import (
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

// PressureSnapshotFromHostState builds the pressure view a CLI process's
// native tools act on (build-parallelism clamp, forge-route's
// FORGE_ROUTE_STATE_FILE) from memguard's published host state file, read
// under the same trust rules as the serve steward reads it. It starts nothing:
// a CLI process gets no HostResourceSteward and no memguard socket client of
// its own. path "" is hosttelemetry.DefaultStatePath(). A missing, untrusted,
// future or stale file (older than hosttelemetry.DefaultMaxAge) gives ok=false,
// and nothing is clamped or sent.
func PressureSnapshotFromHostState(path string, now time.Time) (devcouncil.PressureSnapshot, bool) {
	if path == "" {
		path = hosttelemetry.DefaultStatePath()
	}
	if path == "" {
		return devcouncil.PressureSnapshot{}, false
	}
	if now.IsZero() {
		now = time.Now()
	}
	host, err := readHostStateSnapshot(path, now, hosttelemetry.DefaultMaxAge)
	if err != nil {
		return devcouncil.PressureSnapshot{}, false
	}
	tier := hosttelemetry.DefaultTierPolicy().Classify(host).Tier
	hostCopy := host.Clone()
	snap := devcouncil.PressureSnapshot{
		Version:       devcouncil.PressureSnapshotSchemaVersion,
		Tier:          string(tier),
		PressureLevel: memguardPressureNormal,
		SampledAt:     time.UnixMilli(host.SampledAtUnixMS).UTC(),
		Source:        "manvi+hoststate",
		HostSnapshot:  &hostCopy,
	}
	if host.PressureLevel != nil {
		snap.PressureLevel = *host.PressureLevel
	}
	if host.Load1 != nil {
		snap.Load1 = *host.Load1
	}
	if host.SwapUsedFrac != nil {
		snap.SwapUsedFrac = *host.SwapUsedFrac
	}
	if tier == ResourceTierElevated || tier == ResourceTierSevere {
		snap.RecommendedMaxParallel = 1
	}
	return snap, true
}
