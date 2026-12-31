package serve

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

const (
	defaultForgeCacheMaxAge  = 30 * time.Second
	defaultForgeStatusMaxAge = 20 * time.Second
	defaultForgeMaxQueue     = 6
	defaultForgeMaxHeavyETA  = 5 * time.Minute
	// maxForgeCacheBytes bounds one read of forge-route's status cache.
	maxForgeCacheBytes = 1 << 20
)

// ForgeStatus summarizes Forge availability derived strictly from forge-route's
// local status cache file without running synchronous SSH probes.
type ForgeStatus struct {
	Available      bool
	Tier           string
	Reason         string
	FetchedAt      time.Time
	StaleOrMissing bool
	CachedError    bool
	SchemaError    bool
}

type forgeCachedProbe struct {
	hosttelemetry.Envelope
	FetchedAt time.Time      `json:"fetched_at"`
	Status    jsontext.Value `json:"status,omitempty"`
	Error     string         `json:"error,omitempty"`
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

// forgeMaxHeavyETA returns the configured maximum Forge heavy-queue wait ETA
// allowed for pressure-admission relaxation (MANVI_FORGE_MAX_WAIT_ETA, default 5m).
func forgeMaxHeavyETA() time.Duration {
	raw := strings.TrimSpace(os.Getenv("MANVI_FORGE_MAX_WAIT_ETA"))
	if raw == "" {
		return defaultForgeMaxHeavyETA
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return defaultForgeMaxHeavyETA
	}
	return d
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

func sanitizeForgeCacheReadError(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "forge status cache missing"
	case errors.Is(err, os.ErrPermission):
		return "forge status cache permission denied"
	case errors.Is(err, errHostStateTooLarge):
		return "forge status cache exceeds size limit"
	case errors.Is(err, errHostStateUntrusted), errors.Is(err, syscall.ELOOP):
		return "forge status cache untrusted"
	default:
		return "forge status cache unreadable"
	}
}

// ReadCachedForgeStatus reads forge-route's cached status JSON file and
// evaluates whether Forge currently has available capacity. It never performs
// network or SSH I/O. Because a healthy answer relaxes the memguard gate, the
// file is trusted only under the rules the host state file is: opened without
// following a symlink, a regular file owned by this user and writable by no one
// else, at most 1 MiB. A missing, untrusted, corrupt or stale cache, a
// fetched_at in the future, an updated time more than
// hosttelemetry.MaxCrossHostClockSkew in the future, and a status without
// updated or without slots_in_force all read as unavailable.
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
		st := forgeUnavailable(sanitizeForgeCacheReadError(err), time.Time{}, "")
		st.StaleOrMissing = true
		return st
	}
	var cp forgeCachedProbe
	if err := hosttelemetry.DecodeEnvelope(b, hosttelemetry.KindForgeProbeCache, &cp); err != nil {
		slog.Warn("serve: rejected forge status cache envelope", "path", path, "err", err)
		msg := fmt.Sprintf("forge status cache invalid envelope: %v", err)
		isSchemaErr := errors.Is(err, hosttelemetry.ErrUnsupportedVersion)
		if isSchemaErr {
			msg = fmt.Sprintf("%v: %v", ErrUnsupportedSchemaVersion, err)
		}
		st := forgeUnavailable(msg, time.Time{}, "")
		st.SchemaError = isSchemaErr
		return st
	}
	if cp.FetchedAt.IsZero() {
		return forgeUnavailable("forge status cache missing fetched_at", time.Time{}, "")
	}
	if cp.FetchedAt.After(now) {
		return forgeUnavailable("forge status cache fetched_at is in the future", cp.FetchedAt, "")
	}
	if age := now.Sub(cp.FetchedAt); age > maxAge {
		st := forgeUnavailable(fmt.Sprintf("forge status cache is stale (%s old)", age.Round(time.Second)), cp.FetchedAt, "")
		st.StaleOrMissing = true
		return st
	}
	if e := strings.TrimSpace(cp.Error); e != "" {
		st := forgeUnavailable(e, cp.FetchedAt, "")
		st.CachedError = true
		return st
	}
	rawStatus := strings.TrimSpace(string(cp.Status))
	if rawStatus == "" || rawStatus == "null" {
		return forgeUnavailable("no forge status in cache", cp.FetchedAt, "")
	}
	gate, err := hosttelemetry.ParseForgeStatusGate(cp.Status)
	if err != nil {
		if errors.Is(err, hosttelemetry.ErrUnsupportedVersion) {
			slog.Warn("serve: rejected forge status envelope", "path", path, "err", err)
			res := forgeUnavailable(fmt.Sprintf("%v: %v", ErrUnsupportedSchemaVersion, err), cp.FetchedAt, "")
			res.SchemaError = true
			return res
		}
		if errors.Is(err, hosttelemetry.ErrUnexpectedKind) {
			slog.Warn("serve: rejected forge status envelope", "path", path, "err", err)
			return forgeUnavailable(fmt.Sprintf("forge status invalid envelope: %v", err), cp.FetchedAt, "")
		}
		slog.Warn("serve: rejected forge status payload", "path", path, "err", err)
		return forgeUnavailable(fmt.Sprintf("forge status unreadable: %v", err), cp.FetchedAt, "")
	}
	avail := hosttelemetry.EvaluateForgeAvailability(gate, hosttelemetry.ForgeAvailabilityOptions{
		Now:          now,
		MaxAge:       defaultForgeStatusMaxAge,
		MaxClockSkew: hosttelemetry.MaxCrossHostClockSkew,
		// Only heavy work is ever admitted on Forge's account.
		Class:       "heavy",
		MaxClassETA: forgeMaxHeavyETA(),
		MaxQueue:    defaultForgeMaxQueue,
	})
	if !avail.Available {
		res := forgeUnavailable(avail.Reason, cp.FetchedAt, avail.Tier)
		res.StaleOrMissing = avail.Stale
		return res
	}
	return ForgeStatus{
		Available: true,
		Tier:      avail.Tier,
		Reason:    avail.Reason,
		FetchedAt: cp.FetchedAt,
	}
}
