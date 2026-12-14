//go:build darwin

package serve

import (
	"context"
	"os/exec"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

// hostResourceSensorsSupported reports whether this platform has a sensor
// implementation; without one the steward runs inactive.
const hostResourceSensorsSupported = true

func samplePlatformHostResources(ctx context.Context, diskPath string) HostResourceSample {
	var sample HostResourceSample

	if raw, err := unix.SysctlRaw("vm.loadavg"); err == nil {
		if load1, ok := parseDarwinLoadavg(raw); ok {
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

	if raw, err := unix.SysctlRaw("vm.swapusage"); err == nil {
		if swapUsedMiB, ok := parseDarwinSwapUsage(raw); ok {
			sample.SwapUsedMiB = float64Ptr(swapUsedMiB)
		}
	}
	if sample.SwapUsedMiB == nil {
		sample.Missing = append(sample.Missing, sensorSwapUsedMiB)
	}

	vmCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	cmd := exec.CommandContext(vmCtx, "/usr/bin/vm_stat")
	// vm_stat needs nothing from this process's environment, and a child must
	// never inherit the provider keys it holds. LC_ALL=C keeps the output in the
	// form parseDarwinVMStat reads.
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	cancel()
	if err == nil {
		if availMiB, ok := parseDarwinVMStat(string(out)); ok {
			sample.MemAvailMiB = float64Ptr(availMiB)
		}
	}
	if sample.MemAvailMiB == nil {
		sample.Missing = append(sample.Missing, sensorMemAvailMiB)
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
