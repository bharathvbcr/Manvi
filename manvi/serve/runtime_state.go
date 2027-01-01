package serve

import (
	"context"
	"slices"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

// RuntimeStateFromCaches answers devcouncil_runtime_state in a CLI process from
// what other processes already published: memguard's host state file and, when
// MANVI_FORGE_OFFLOAD is on, forge-route's status cache. It starts no steward,
// opens no socket and does no network or SSH I/O. What this process cannot see
// (build leases, and the runs and prompts of a manvi serve) is said to be
// unobserved rather than left looking empty. statePath "" is
// hosttelemetry.DefaultStatePath().
func RuntimeStateFromCaches(ctx context.Context, statePath string, now time.Time) (devcouncil.RuntimeStateSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return devcouncil.RuntimeStateSnapshot{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	if statePath == "" {
		statePath = hosttelemetry.DefaultStatePath()
	}
	return devcouncil.RuntimeStateSnapshot{
		SchemaVersion:    devcouncil.RuntimeStateSchemaVersion,
		CapturedAtUnixMS: now.UTC().UnixMilli(),
		HostResources:    runtimeHostPressure(statePath, now),
		Forge:            runtimeForgeState(now),
		Leases: devcouncil.RuntimeLeaseContention{
			Reason: "not observed: this process does not read the Mac lease broker, nor the runs or prompts of a manvi serve",
		},
	}, nil
}

func runtimeHostPressure(path string, now time.Time) devcouncil.RuntimeHostPressure {
	if path == "" {
		return devcouncil.RuntimeHostPressure{Reasons: []string{"no host state file location is known on this platform"}}
	}
	host, err := readHostStateSnapshot(path, now, hosttelemetry.DefaultMaxAge)
	if err != nil {
		// The error can name a path under the person's home directory.
		return devcouncil.RuntimeHostPressure{Reasons: []string{"no fresh, trusted host state is published by memguard"}}
	}
	cls := hosttelemetry.DefaultTierPolicy().Classify(host)
	tier, rawTier, reasons := cls.Tier, cls.Tier, cls.Reasons
	if host.HasDaemonTier() {
		tier, rawTier, reasons = host.Tier, host.RawTier, host.Reasons
		if rawTier == "" {
			rawTier = tier
		}
	}
	cause := deriveEscalationCause(tier, reasons)
	_, codes, _, _ := directivesForTier(tier, cause, reasons, "")
	out := devcouncil.RuntimeHostPressure{
		Active:          true,
		Tier:            string(tier),
		RawTier:         string(rawTier),
		Cause:           string(cause),
		PressureLevel:   host.PressureLevel,
		Load1:           host.Load1,
		Load1PerCPU:     host.Load1PerCPU,
		CPUs:            host.CPUs,
		MemAvailMiB:     host.MemAvailMiB,
		SwapUsedFrac:    host.SwapUsedFrac,
		DiskFreeGiB:     host.DiskFreeGiB,
		Reasons:         sanitizeDirectiveReasons(reasons),
		MissingSensors:  slices.Clone(cls.Missing),
		Directives:      codes,
		SampledAtUnixMS: host.SampledAtUnixMS,
	}
	if host.SwapUsedBytes != nil {
		out.SwapUsedMiB = float64Ptr(float64(*host.SwapUsedBytes) / (1024 * 1024))
	}
	if tier == ResourceTierElevated || tier == ResourceTierSevere {
		out.RecommendedMaxParallel = 1
	}
	return out
}

func runtimeForgeState(now time.Time) devcouncil.RuntimeForgeState {
	if !ForgeOffloadEnabled() {
		return devcouncil.RuntimeForgeState{Reason: "disabled"}
	}
	st := ReadCachedForgeStatus("", now, defaultForgeCacheMaxAge)
	return devcouncil.RuntimeForgeState{
		Enabled:        true,
		Available:      st.Available,
		Tier:           st.Tier,
		Reason:         sanitizeDirectiveLine(st.Reason),
		FetchedAt:      wireTime(st.FetchedAt),
		UpdatedAt:      wireTime(st.UpdatedAt),
		StaleOrMissing: st.StaleOrMissing,
		SchemaError:    st.SchemaError,
		SlotsInForce:   st.SlotsInForce,
		QueueDepth:     st.QueueDepth,
		Running:        devcouncil.RuntimeForgeRunning(st.Running),
	}
}

// wireTime is t as RFC 3339 in UTC, or "" when it is not known.
func wireTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
