package serve

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

const (
	defaultForgeCacheMaxAge  = 30 * time.Second
	defaultForgeStatusMaxAge = 20 * time.Second
	defaultForgeMaxQueue     = 6
	// maxForgeCacheBytes bounds one read of forge-route's status cache.
	maxForgeCacheBytes = 1 << 20
)

// ForgeStatus summarizes Forge availability derived strictly from forge-route's
// local status cache file without running synchronous SSH probes.
type ForgeStatus struct {
	Available bool
	Tier      string
	Reason    string
	FetchedAt time.Time
}

type forgeCachedProbe struct {
	FetchedAt time.Time         `json:"fetched_at"`
	Status    *forgeSpoolStatus `json:"status,omitempty"`
	Error     string            `json:"error,omitempty"`
}

// forgeSpoolStatus is forge-route's view of the Forge spool. Updated and
// Slots are pointers/maps so a cache that leaves them out is told apart from
// one that reports them: either missing makes Forge unavailable.
type forgeSpoolStatus struct {
	Updated *time.Time       `json:"updated"`
	Tier    string           `json:"tier"`
	Reasons []string         `json:"reasons,omitempty"`
	Slots   map[string]int   `json:"slots_in_force"`
	Queue   []jsontext.Value `json:"queue"`
}

// ForgeOffloadEnabled reports whether the operator enabled forge-route offload
// via MANVI_FORGE_OFFLOAD.
func ForgeOffloadEnabled() bool {
	return envSwitchOn("MANVI_FORGE_OFFLOAD")
}

// ForgePressureAdmitEnabled reports the second, separate opt-in
// MANVI_FORGE_PRESSURE_ADMIT. Only with both it and MANVI_FORGE_OFFLOAD on
// does a healthy Forge let warning memory pressure or hot swap admit new work;
// with offload alone the memguard gate is exactly what it is without Forge.
func ForgePressureAdmitEnabled() bool {
	return envSwitchOn("MANVI_FORGE_PRESSURE_ADMIT")
}

func envSwitchOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// defaultForgeCacheFile mirrors forge-route's status cache location:
// FORGE_ROUTE_CACHE_FILE, else ~/.cache/forge-route/status.json.
func defaultForgeCacheFile() string {
	if v := strings.TrimSpace(os.Getenv("FORGE_ROUTE_CACHE_FILE")); v != "" {
		return v
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cache", "forge-route", "status.json")
	}
	return filepath.Join(os.TempDir(), "forge-route-status.json")
}

func forgeUnavailable(reason string, fetched time.Time, tier string) ForgeStatus {
	return ForgeStatus{Available: false, Reason: reason, FetchedAt: fetched, Tier: tier}
}

// ReadCachedForgeStatus reads forge-route's cached status JSON file and
// evaluates whether Forge currently has available capacity. It never performs
// network or SSH I/O. Because a healthy answer relaxes the memguard gate, the
// file is trusted only under the rules the host state file is: opened without
// following a symlink, a regular file owned by this user and writable by no one
// else, at most 1 MiB. A missing, untrusted, corrupt or stale cache, a
// fetched_at or updated in the future, and a status without updated or without
// slots_in_force all read as unavailable.
func ReadCachedForgeStatus(path string, now time.Time, maxAge time.Duration) ForgeStatus {
	if strings.TrimSpace(path) == "" {
		path = defaultForgeCacheFile()
	}
	if maxAge <= 0 {
		maxAge = defaultForgeCacheMaxAge
	}
	if now.IsZero() {
		now = time.Now()
	}
	b, err := readTrustedLocalFile(path, maxForgeCacheBytes)
	if err != nil {
		return forgeUnavailable(fmt.Sprintf("forge status cache unavailable: %v", err), time.Time{}, "")
	}
	var cp forgeCachedProbe
	if err := json.Unmarshal(b, &cp); err != nil {
		return forgeUnavailable("forge status cache unreadable", time.Time{}, "")
	}
	if cp.FetchedAt.IsZero() {
		return forgeUnavailable("forge status cache missing fetched_at", time.Time{}, "")
	}
	if cp.FetchedAt.After(now) {
		return forgeUnavailable("forge status cache fetched_at is in the future", cp.FetchedAt, "")
	}
	if age := now.Sub(cp.FetchedAt); age > maxAge {
		return forgeUnavailable(fmt.Sprintf("forge status cache is stale (%s old)", age.Round(time.Second)), cp.FetchedAt, "")
	}
	if e := strings.TrimSpace(cp.Error); e != "" {
		return forgeUnavailable(e, cp.FetchedAt, "")
	}
	if cp.Status == nil {
		return forgeUnavailable("no forge status in cache", cp.FetchedAt, "")
	}
	st := cp.Status
	tier := strings.ToLower(strings.TrimSpace(st.Tier))
	switch {
	case st.Updated == nil || st.Updated.IsZero():
		return forgeUnavailable("forge status has no updated time", cp.FetchedAt, tier)
	case st.Updated.After(now):
		return forgeUnavailable("forge status updated time is in the future", cp.FetchedAt, tier)
	case now.Sub(*st.Updated) > defaultForgeStatusMaxAge:
		return forgeUnavailable(fmt.Sprintf("forge status is stale (%s old)", now.Sub(*st.Updated).Round(time.Second)), cp.FetchedAt, tier)
	}
	if tier != "clear" && tier != "elevated" {
		reason := fmt.Sprintf("forge tier is %s", tier)
		if tier == "" {
			reason = "forge tier is unknown"
		}
		if len(st.Reasons) > 0 {
			reason += " (" + strings.Join(st.Reasons, "; ") + ")"
		}
		return forgeUnavailable(reason, cp.FetchedAt, tier)
	}
	if st.Slots == nil {
		return forgeUnavailable("forge status has no slots_in_force", cp.FetchedAt, tier)
	}
	if st.Slots["heavy"] <= 0 && st.Slots["light"] <= 0 {
		return forgeUnavailable(fmt.Sprintf("forge has 0 slots available at tier %s", tier), cp.FetchedAt, tier)
	}
	if len(st.Queue) >= defaultForgeMaxQueue {
		return forgeUnavailable(fmt.Sprintf("forge queue is full (%d/%d)", len(st.Queue), defaultForgeMaxQueue), cp.FetchedAt, tier)
	}
	return ForgeStatus{
		Available: true,
		Tier:      tier,
		Reason:    fmt.Sprintf("forge tier %s available", tier),
		FetchedAt: cp.FetchedAt,
	}
}

// BuildPressureSnapshot synthesizes a versioned devcouncil.PressureSnapshot
// from Manvi's HostResourceSteward and optional MemguardClient so forge-route
// and local execution share one authoritative pressure view.
func BuildPressureSnapshot(steward *HostResourceSteward, mg *MemguardClient, now time.Time) (devcouncil.PressureSnapshot, bool) {
	if steward == nil && mg == nil {
		return devcouncil.PressureSnapshot{}, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	snap := devcouncil.PressureSnapshot{
		Version:       devcouncil.PressureSnapshotSchemaVersion,
		Tier:          string(ResourceTierClear),
		PressureLevel: memguardPressureNormal,
		SampledAt:     now.UTC(),
	}
	var sources []string
	if steward != nil {
		st := steward.Status()
		if st.Active {
			sources = append(sources, "steward")
			snap.Tier = string(st.Tier)
			if st.Sample.Load1 != nil {
				snap.Load1 = *st.Sample.Load1
			}
			for _, d := range st.Directives {
				if d.Code == DirectiveThrottleConcurrency && d.RecommendedMaxParallel > 0 {
					snap.RecommendedMaxParallel = d.RecommendedMaxParallel
				}
			}
			if st.Sample.SampledAtUnixMS > 0 {
				ts := time.UnixMilli(st.Sample.SampledAtUnixMS).UTC()
				if now.Sub(ts) <= 30*time.Second && ts.Sub(now) <= 30*time.Second {
					snap.SampledAt = ts
				}
			}
		}
	}
	if mg != nil {
		level, swapFrac, _, swapHot, connected := mg.PressureDetails()
		if connected {
			sources = append(sources, "memguard")
			snap.PressureLevel = level
			snap.SwapUsedFrac = swapFrac
			snap.SwapHot = swapHot
			if level >= memguardPressureCritical {
				snap.Tier = string(ResourceTierSevere)
			} else if (level >= memguardPressureWarning || swapHot) && snap.Tier == string(ResourceTierClear) {
				snap.Tier = string(ResourceTierElevated)
			}
		}
	}
	if len(sources) == 0 {
		return devcouncil.PressureSnapshot{}, false
	}
	if snap.RecommendedMaxParallel == 0 && (snap.Tier == string(ResourceTierElevated) || snap.Tier == string(ResourceTierSevere)) {
		snap.RecommendedMaxParallel = 1
	}
	snap.Source = "manvi+" + strings.Join(sources, "+")
	return snap, true
}
