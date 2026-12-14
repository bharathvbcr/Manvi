//go:build linux

package serve

import (
	"context"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// hostResourceSensorsSupported reports whether this platform has a sensor
// implementation; without one the steward runs inactive.
const hostResourceSensorsSupported = true

func samplePlatformHostResources(_ context.Context, diskPath string) HostResourceSample {
	var sample HostResourceSample

	if data, err := os.ReadFile("/proc/loadavg"); err == nil {
		if load1, ok := parseProcLoadavg(string(data)); ok {
			cpus := runtime.NumCPU()
			if cpus < 1 {
				cpus = 1
			}
			sample.Load1 = float64Ptr(load1)
			sample.Load1PerCPU = float64Ptr(load1 / float64(cpus))
		}
	}
	if sample.Load1PerCPU == nil {
		sample.Missing = append(sample.Missing, sensorLoad1PerCPU)
	}

	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		memAvail, swapUsed := parseProcMeminfo(string(data))
		sample.MemAvailMiB = memAvail
		sample.SwapUsedMiB = swapUsed
	}
	if sample.MemAvailMiB == nil {
		sample.Missing = append(sample.Missing, sensorMemAvailMiB)
	}
	if sample.SwapUsedMiB == nil {
		sample.Missing = append(sample.Missing, sensorSwapUsedMiB)
	}

	var st unix.Statfs_t
	if err := unix.Statfs(diskPath, &st); err == nil && st.Bsize > 0 {
		freeBytes := float64(st.Bavail) * float64(st.Bsize)
		sample.DiskFreeGiB = float64Ptr(freeBytes / (1024.0 * 1024.0 * 1024.0))
	} else {
		sample.Missing = append(sample.Missing, sensorDiskFreeGiB)
	}

	return sample
}
