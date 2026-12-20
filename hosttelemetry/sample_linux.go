//go:build linux

package hosttelemetry

import (
	"context"
	"os"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SensorsSupported reports whether this platform has native host telemetry
// sensors.
func SensorsSupported() bool { return true }

// Sample reads a live HostSnapshot from Linux /proc and statfs. Any unreadable
// sensor is left nil and named in Missing.
func Sample(_ context.Context, diskPath string) HostSnapshot {
	diskPath = strings.TrimSpace(diskPath)
	if diskPath == "" {
		diskPath = "."
	}
	cpus := runtime.NumCPU()
	if cpus < 1 {
		cpus = 1
	}
	snap := HostSnapshot{
		Envelope: Envelope{
			SchemaVersion: SchemaVersion,
			Kind:          KindHostSnapshot,
		},
		CPUs:            cpus,
		SampledAtUnixMS: time.Now().UnixMilli(),
	}

	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		if load1, ok := ParseProcLoadavg(string(data)); ok {
			snap.Load1 = Float64Ptr(load1)
			snap.Load1PerCPU = Float64Ptr(load1 / float64(cpus))
		}
	}
	if snap.Load1PerCPU == nil {
		snap.Missing = append(snap.Missing, SensorLoad1PerCPU)
	}

	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		physBytes, memAvail, swapUsed, swapTotal := ParseProcMeminfo(string(data))
		snap.PhysBytes = physBytes
		snap.MemAvailMiB = memAvail
		snap.SwapUsedBytes = swapUsed
		snap.SwapTotalBytes = swapTotal
		if swapUsed != nil && physBytes != nil && *physBytes > 0 {
			snap.SwapUsedFrac = Float64Ptr(roundFrac(*swapUsed, *physBytes))
		}
	}
	if snap.MemAvailMiB == nil {
		snap.Missing = append(snap.Missing, SensorMemAvailMiB)
	}
	if snap.SwapUsedBytes == nil {
		snap.Missing = append(snap.Missing, SensorSwapUsedMiB)
	}

	var st unix.Statfs_t
	if err := unix.Statfs(diskPath, &st); err == nil && st.Bsize > 0 {
		freeBytes := float64(st.Bavail) * float64(st.Bsize)
		snap.DiskFreeGiB = Float64Ptr(freeBytes / bytesPerGiB)
	} else {
		snap.Missing = append(snap.Missing, SensorDiskFreeGiB)
	}

	return snap
}
