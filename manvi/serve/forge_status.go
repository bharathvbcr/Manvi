package serve

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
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
	// maxForgeCacheBytes bounds one read of forge-route's status cache.
	maxForgeCacheBytes = 1 << 20
)

// ForgeRunningSummary summarizes currently running Forge jobs by safe class and
// CI-versus-offload attribution counts, redacting job commands, repositories,
// accounts, holders, and environment variables.
type ForgeRunningSummary struct {
	Total   int            `json:"total"`
	CI      int            `json:"ci"`
	Offload int            `json:"offload"`
	ByClass map[string]int `json:"by_class,omitempty"`
}

// ForgeStatus summarizes Forge availability and structured occupancy derived
// strictly from forge-route's local status cache file without running
// synchronous SSH probes.
type ForgeStatus struct {
	Available      bool                `json:"available"`
	Tier           string              `json:"tier,omitempty"`
	Reason         string              `json:"reason,omitempty"`
	FetchedAt      time.Time           `json:"fetched_at,omitzero"`
	UpdatedAt      time.Time           `json:"updated_at,omitzero"`
	StaleOrMissing bool                `json:"stale_or_missing,omitempty"`
	SchemaError    bool                `json:"schema_error,omitempty"`
	SlotsInForce   map[string]int      `json:"slots_in_force,omitempty"`
	QueueDepth     int                 `json:"queue_depth"`
	Running        ForgeRunningSummary `json:"running"`
}

type forgeCachedProbe struct {
	hosttelemetry.Envelope
	FetchedAt time.Time      `json:"fetched_at"`
	Status    jsontext.Value `json:"status,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// forgeSpoolStatus is forge-route's view of the Forge spool. Updated and
// Slots are pointers/maps so a cache that leaves them out is told apart from
// one that reports them: either missing makes Forge unavailable.
type forgeSpoolStatus struct {
	hosttelemetry.Envelope
	Updated *time.Time       `json:"updated"`
	Tier    string           `json:"tier"`
	Reasons []string         `json:"reasons,omitempty"`
	Slots   map[string]int   `json:"slots_in_force"`
	Running []jsontext.Value `json:"running,omitempty"`
	Queue   []jsontext.Value `json:"queue"`
}

// forgeRunningEntry decodes only the non-sensitive classification fields from
// one entry in forge_status.running. Commands, workdirs, repos, and env values
// are intentionally never decoded or retained.
type forgeRunningEntry struct {
	Class   string `json:"class,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Source  string `json:"source,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Type    string `json:"type,omitempty"`
	Holder  string `json:"holder,omitempty"`
	Account string `json:"account,omitempty"`
	GHA     bool   `json:"gha,omitempty"`
}

func sanitizeForgeClass(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "unknown"
	}
	if len(s) > 32 {
		return "other"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' && c != '-' {
			return "other"
		}
	}
	return s
}

func isForgeCIRunningEntry(e forgeRunningEntry) bool {
	if e.GHA {
		return true
	}
	for _, token := range []string{e.Kind, e.Source, e.Origin, e.Type} {
		v := strings.ToLower(strings.TrimSpace(token))
		if v == "" {
			continue
		}
		if v == "ci" || v == "gha" || v == "github_actions" || v == "forge-ci" ||
			strings.HasPrefix(v, "ci-") || strings.HasPrefix(v, "ci:") ||
			strings.HasPrefix(v, "gha-") || strings.HasPrefix(v, "gha:") ||
			strings.HasPrefix(v, "forge-ci") {
			return true
		}
	}
	holder := strings.ToLower(strings.TrimSpace(e.Holder))
	if holder == "ci" || strings.HasPrefix(holder, "forge-ci") || strings.HasPrefix(holder, "gha") || strings.HasPrefix(holder, "ci:") {
		return true
	}
	account := strings.ToLower(strings.TrimSpace(e.Account))
	if account == "ci" || account == "forge-ci" || strings.HasPrefix(account, "gha-") {
		return true
	}
	return false
}

func summarizeForgeRunning(running []jsontext.Value) ForgeRunningSummary {
	summary := ForgeRunningSummary{Total: len(running)}
	if len(running) == 0 {
		return summary
	}
	byClass := make(map[string]int)
	for _, raw := range running {
		var entry forgeRunningEntry
		_ = json.Unmarshal(raw, &entry)
		if isForgeCIRunningEntry(entry) {
			summary.CI++
		} else {
			summary.Offload++
		}
		cls := sanitizeForgeClass(entry.Class)
		byClass[cls]++
	}
	if len(byClass) > 0 {
		summary.ByClass = byClass
	}
	return summary
}

func cloneForgeSlots(slots map[string]int) map[string]int {
	if slots == nil {
		return nil
	}
	out := make(map[string]int, len(slots))
	for k, v := range slots {
		out[k] = v
	}
	return out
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
		return forgeUnavailable(e, cp.FetchedAt, "")
	}
	rawStatus := strings.TrimSpace(string(cp.Status))
	if rawStatus == "" || rawStatus == "null" {
		return forgeUnavailable("no forge status in cache", cp.FetchedAt, "")
	}
	var st forgeSpoolStatus
	if err := json.Unmarshal(cp.Status, &st); err != nil {
		slog.Warn("serve: rejected forge status payload", "path", path, "err", err)
		return forgeUnavailable(fmt.Sprintf("forge status unreadable: %v", err), cp.FetchedAt, "")
	}
	if st.SchemaVersion != hosttelemetry.SchemaVersion || st.Kind != hosttelemetry.KindForgeStatus {
		slog.Warn("serve: rejected forge status envelope", "path", path, "schema_version", st.SchemaVersion, "kind", st.Kind)
		msg := fmt.Sprintf("forge status invalid envelope (schema_version=%d kind=%q)", st.SchemaVersion, st.Kind)
		isSchemaErr := st.SchemaVersion != hosttelemetry.SchemaVersion
		if isSchemaErr {
			msg = fmt.Sprintf("%v: forge status version %d (supported: %d)", ErrUnsupportedSchemaVersion, st.SchemaVersion, hosttelemetry.SchemaVersion)
		}
		res := forgeUnavailable(msg, cp.FetchedAt, "")
		res.SchemaError = isSchemaErr
		return res
	}
	tier := strings.ToLower(strings.TrimSpace(st.Tier))
	switch {
	case st.Updated == nil || st.Updated.IsZero():
		return forgeUnavailable("forge status has no updated time", cp.FetchedAt, tier)
	case st.Updated.After(now):
		return forgeUnavailable("forge status updated time is in the future", cp.FetchedAt, tier)
	case now.Sub(*st.Updated) > defaultForgeStatusMaxAge:
		res := forgeUnavailable(fmt.Sprintf("forge status is stale (%s old)", now.Sub(*st.Updated).Round(time.Second)), cp.FetchedAt, tier)
		res.StaleOrMissing = true
		return res
	}
	occupancy := ForgeStatus{
		Tier:         tier,
		FetchedAt:    cp.FetchedAt,
		UpdatedAt:    *st.Updated,
		SlotsInForce: cloneForgeSlots(st.Slots),
		QueueDepth:   len(st.Queue),
		Running:      summarizeForgeRunning(st.Running),
	}
	if tier != "clear" && tier != "elevated" {
		reason := fmt.Sprintf("forge tier is %s", tier)
		if tier == "" {
			reason = "forge tier is unknown"
		}
		if len(st.Reasons) > 0 {
			reason += " (" + strings.Join(st.Reasons, "; ") + ")"
		}
		occupancy.Reason = reason
		return occupancy
	}
	if st.Slots == nil {
		occupancy.Reason = "forge status has no slots_in_force"
		return occupancy
	}
	if st.Slots["heavy"] <= 0 && st.Slots["light"] <= 0 {
		occupancy.Reason = fmt.Sprintf("forge has 0 slots available at tier %s", tier)
		return occupancy
	}
	if len(st.Queue) >= defaultForgeMaxQueue {
		occupancy.Reason = fmt.Sprintf("forge queue is full (%d/%d)", len(st.Queue), defaultForgeMaxQueue)
		return occupancy
	}
	occupancy.Available = true
	occupancy.Reason = fmt.Sprintf("forge tier %s available", tier)
	return occupancy
}
