package serve

import (
	"encoding/json"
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

type forgeSpoolStatus struct {
	Updated time.Time         `json:"updated"`
	Tier    string            `json:"tier"`
	Reasons []string          `json:"reasons,omitempty"`
	Slots   map[string]int    `json:"slots_in_force"`
	Queue   []json.RawMessage `json:"queue"`
}

// ForgeOffloadEnabled reports whether the operator enabled forge-route offload
// via MANVI_FORGE_OFFLOAD.
func ForgeOffloadEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MANVI_FORGE_OFFLOAD"))) {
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

// ReadCachedForgeStatus reads forge-route's cached status JSON file and
// evaluates whether Forge currently has available capacity. It never performs
// network or SSH I/O, and treats missing, corrupt, or stale caches as
// unavailable.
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
	b, err := os.ReadFile(path)
	if err != nil {
		return ForgeStatus{Available: false, Reason: "forge status cache unavailable"}
	}
	var cp forgeCachedProbe
	if err := json.Unmarshal(b, &cp); err != nil {
		return ForgeStatus{Available: false, Reason: "forge status cache unreadable"}
	}
	if cp.FetchedAt.IsZero() {
		return ForgeStatus{Available: false, Reason: "forge status cache missing fetched_at"}
	}
	age := now.Sub(cp.FetchedAt)
	if age > maxAge || -age > maxAge {
		return ForgeStatus{
			Available: false,
			Reason:    fmt.Sprintf("forge status cache is stale (%s old)", age.Round(time.Second)),
			FetchedAt: cp.FetchedAt,
		}
	}
	if strings.TrimSpace(cp.Error) != "" {
		return ForgeStatus{
			Available: false,
			Reason:    strings.TrimSpace(cp.Error),
			FetchedAt: cp.FetchedAt,
		}
	}
	if cp.Status == nil {
		return ForgeStatus{
			Available: false,
			Reason:    "no forge status in cache",
			FetchedAt: cp.FetchedAt,
		}
	}
	st := cp.Status
	if !st.Updated.IsZero() {
		stAge := now.Sub(st.Updated)
		if stAge > defaultForgeStatusMaxAge || -stAge > defaultForgeStatusMaxAge {
			return ForgeStatus{
				Available: false,
				Tier:      strings.ToLower(strings.TrimSpace(st.Tier)),
				Reason:    fmt.Sprintf("forge status is stale (%s old)", stAge.Round(time.Second)),
				FetchedAt: cp.FetchedAt,
			}
		}
	}
	tier := strings.ToLower(strings.TrimSpace(st.Tier))
	if tier != "clear" && tier != "elevated" {
		reason := fmt.Sprintf("forge tier is %s", tier)
		if tier == "" {
			reason = "forge tier is unknown"
		}
		if len(st.Reasons) > 0 {
			reason += " (" + strings.Join(st.Reasons, "; ") + ")"
		}
		return ForgeStatus{
			Available: false,
			Tier:      tier,
			Reason:    reason,
			FetchedAt: cp.FetchedAt,
		}
	}
	if len(st.Slots) > 0 && st.Slots["heavy"] <= 0 && st.Slots["light"] <= 0 {
		return ForgeStatus{
			Available: false,
			Tier:      tier,
			Reason:    fmt.Sprintf("forge has 0 slots available at tier %s", tier),
			FetchedAt: cp.FetchedAt,
		}
	}
	if len(st.Queue) >= defaultForgeMaxQueue {
		return ForgeStatus{
			Available: false,
			Tier:      tier,
			Reason:    fmt.Sprintf("forge queue is full (%d/%d)", len(st.Queue), defaultForgeMaxQueue),
			FetchedAt: cp.FetchedAt,
		}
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
