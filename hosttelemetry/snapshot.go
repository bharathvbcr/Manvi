// Package hosttelemetry provides canonical host resource telemetry snapshots,
// native Darwin and Linux kernel samplers, atomic state-file publishing and
// reading, and a unified TierPolicy classifier with hysteresis.
//
// It has zero external dependencies beyond the Go standard library and
// golang.org/x/sys/unix.
package hosttelemetry

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

// SnapshotSchemaVersion is the current wire/file contract version for
// daemon-computed tier fields embedded in HostSnapshot and memguard IPC
// events. Version 0 denotes legacy pre-tier payloads for backward-compatible
// rollout; any version other than 0 or SnapshotSchemaVersion is refused loudly.
const SnapshotSchemaVersion = 1

// ErrUnsupportedSchemaVersion is returned when a consumer encounters a
// HostSnapshot or IPC event carrying an unknown schema_version or invalid tier.
var ErrUnsupportedSchemaVersion = errors.New("hosttelemetry: unsupported schema version")

// Canonical sensor names reported in HostSnapshot.Missing and Reading.Name.
const (
	SensorPressureLevel = "pressure_level"
	SensorLoad1PerCPU   = "load1_per_cpu"
	SensorMemAvailMiB   = "mem_avail_mib"
	SensorSwapUsedMiB   = "swap_used_mib"
	SensorDiskFreeGiB   = "disk_free_gib"
)

// macOS kern.memorystatus_vm_pressure_level constants.
const (
	PressureNormal   = 1
	PressureWarning  = 2
	PressureCritical = 4
)

const (
	bytesPerMiB = 1024.0 * 1024.0
	bytesPerGiB = 1024.0 * 1024.0 * 1024.0
)

// ValidTier reports whether t is one of the canonical Tier values.
func ValidTier(t Tier) bool {
	return t == TierClear || t == TierElevated || t == TierSevere
}

// ValidateTierContract checks the schema_version and tier fields carried by a
// HostSnapshot or memguard IPC event.
//
// Version 0 is accepted as a legacy pre-tier payload (backward-compatible
// rollout) provided no invalid tier string is supplied. Version
// SnapshotSchemaVersion requires a valid Tier (and valid RawTier if non-empty).
// Any other version is refused loudly with ErrUnsupportedSchemaVersion.
func ValidateTierContract(version int, tier, rawTier Tier) error {
	switch version {
	case 0:
		if tier != "" && !ValidTier(tier) {
			return fmt.Errorf("%w: invalid tier %q", ErrUnsupportedSchemaVersion, tier)
		}
		if rawTier != "" && !ValidTier(rawTier) {
			return fmt.Errorf("%w: invalid raw_tier %q", ErrUnsupportedSchemaVersion, rawTier)
		}
		return nil
	case SnapshotSchemaVersion:
		if !ValidTier(tier) {
			return fmt.Errorf("%w: schema_version %d requires valid tier, got %q", ErrUnsupportedSchemaVersion, version, tier)
		}
		if rawTier != "" && !ValidTier(rawTier) {
			return fmt.Errorf("%w: schema_version %d has invalid raw_tier %q", ErrUnsupportedSchemaVersion, version, rawTier)
		}
		return nil
	default:
		return fmt.Errorf("%w: got %d, supported [0, %d]", ErrUnsupportedSchemaVersion, version, SnapshotSchemaVersion)
	}
}

// HostSnapshot is the canonical host telemetry reading shared across memguard,
// Manvi, and forge-route. Any sensor that could not be read is left nil (never
// zero) and named in Missing so callers never confuse an unreadable sensor with
// a clear reading.
type HostSnapshot struct {
	SchemaVersion   int      `json:"schema_version,omitempty"`
	Tier            Tier     `json:"tier,omitempty"`
	RawTier         Tier     `json:"raw_tier,omitempty"`
	Reasons         []string `json:"reasons,omitempty"`
	PressureLevel   *int     `json:"pressure_level,omitempty"`
	Load1           *float64 `json:"load1,omitempty"`
	Load1PerCPU     *float64 `json:"load1_per_cpu,omitempty"`
	CPUs            int      `json:"cpus,omitempty"`
	SwapUsedBytes   *uint64  `json:"swap_used_bytes,omitempty"`
	SwapTotalBytes  *uint64  `json:"swap_total_bytes,omitempty"`
	SwapUsedFrac    *float64 `json:"swap_used_frac,omitempty"`
	PhysBytes       *uint64  `json:"phys_bytes,omitempty"`
	MemAvailMiB     *float64 `json:"mem_avail_mib,omitempty"`
	DiskFreeGiB     *float64 `json:"disk_free_gib,omitempty"`
	Missing         []string `json:"missing,omitempty"`
	SampledAtUnixMS int64    `json:"sampled_at_unix_ms,omitempty"`
}

// HasDaemonTier reports whether s carries a valid daemon-computed tier under
// SnapshotSchemaVersion.
func (s HostSnapshot) HasDaemonTier() bool {
	return s.SchemaVersion == SnapshotSchemaVersion && ValidTier(s.Tier)
}

// SwapUsedMiB returns swap usage in MiB derived from SwapUsedBytes, or nil if
// SwapUsedBytes is nil.
func (s HostSnapshot) SwapUsedMiB() *float64 {
	if s.SwapUsedBytes == nil {
		return nil
	}
	v := float64(*s.SwapUsedBytes) / bytesPerMiB
	return &v
}

// Clone returns a deep copy of the snapshot.
func (s HostSnapshot) Clone() HostSnapshot {
	return HostSnapshot{
		SchemaVersion:   s.SchemaVersion,
		Tier:            s.Tier,
		RawTier:         s.RawTier,
		Reasons:         slices.Clone(s.Reasons),
		PressureLevel:   cloneIntPtr(s.PressureLevel),
		Load1:           cloneFloat64Ptr(s.Load1),
		Load1PerCPU:     cloneFloat64Ptr(s.Load1PerCPU),
		CPUs:            s.CPUs,
		SwapUsedBytes:   cloneUint64Ptr(s.SwapUsedBytes),
		SwapTotalBytes:  cloneUint64Ptr(s.SwapTotalBytes),
		SwapUsedFrac:    cloneFloat64Ptr(s.SwapUsedFrac),
		PhysBytes:       cloneUint64Ptr(s.PhysBytes),
		MemAvailMiB:     cloneFloat64Ptr(s.MemAvailMiB),
		DiskFreeGiB:     cloneFloat64Ptr(s.DiskFreeGiB),
		Missing:         slices.Clone(s.Missing),
		SampledAtUnixMS: s.SampledAtUnixMS,
	}
}

// IntPtr returns a pointer to v.
func IntPtr(v int) *int { return &v }

// Float64Ptr returns a pointer to v.
func Float64Ptr(v float64) *float64 { return &v }

// Uint64Ptr returns a pointer to v.
func Uint64Ptr(v uint64) *uint64 { return &v }

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneUint64Ptr(p *uint64) *uint64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func roundFrac(num, denom uint64) float64 {
	if denom == 0 {
		return 0
	}
	return math.Round(1000*float64(num)/float64(denom)) / 1000
}
