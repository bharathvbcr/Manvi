// Package hosttelemetry provides canonical host resource telemetry snapshots,
// native Darwin and Linux kernel samplers, atomic state-file publishing and
// reading, and a unified TierPolicy classifier with hysteresis.
//
// It has zero external dependencies beyond the Go standard library and
// golang.org/x/sys/unix.
package hosttelemetry

import (
	"math"
	"slices"
)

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

// HostSnapshot is the canonical host telemetry reading shared across memguard,
// Manvi, and forge-route. Any sensor that could not be read is left nil (never
// zero) and named in Missing so callers never confuse an unreadable sensor with
// a clear reading.
type HostSnapshot struct {
	Envelope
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
		Envelope:        s.Envelope,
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
