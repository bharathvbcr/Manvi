//go:build darwin

package hosttelemetry

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SensorsSupported reports whether this platform has native host telemetry
// sensors.
func SensorsSupported() bool { return true }

// Sample reads a live HostSnapshot from macOS kernel sysctls, vm_stat, and
// statfs. Any unreadable sensor is left nil and named in Missing.
func Sample(ctx context.Context, diskPath string) HostSnapshot {
	if ctx == nil {
		ctx = context.Background()
	}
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

	if v, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); err == nil {
		snap.PressureLevel = IntPtr(int(v))
	} else {
		snap.Missing = append(snap.Missing, SensorPressureLevel)
	}

	if mem, err := unix.SysctlUint64("hw.memsize"); err == nil && mem > 0 {
		snap.PhysBytes = Uint64Ptr(mem)
	}

	if raw, err := unix.SysctlRaw("vm.loadavg"); err == nil {
		if load1, ok := ParseDarwinLoadavg(raw); ok {
			snap.Load1 = Float64Ptr(load1)
			snap.Load1PerCPU = Float64Ptr(load1 / float64(cpus))
		}
	}
	if snap.Load1PerCPU == nil {
		snap.Missing = append(snap.Missing, SensorLoad1PerCPU)
	}

	if raw, err := unix.SysctlRaw("vm.swapusage"); err == nil {
		if totalBytes, usedBytes, ok := ParseDarwinSwapUsage(raw); ok {
			snap.SwapTotalBytes = Uint64Ptr(totalBytes)
			snap.SwapUsedBytes = Uint64Ptr(usedBytes)
			if snap.PhysBytes != nil && *snap.PhysBytes > 0 {
				snap.SwapUsedFrac = Float64Ptr(roundFrac(usedBytes, *snap.PhysBytes))
			}
		}
	}
	if snap.SwapUsedBytes == nil {
		snap.Missing = append(snap.Missing, SensorSwapUsedMiB)
	}

	vmCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	cmd := exec.CommandContext(vmCtx, "/usr/bin/vm_stat")
	cmd.Env = []string{"LC_ALL=C"}
	out, err := cmd.Output()
	cancel()
	if err == nil {
		if availMiB, ok := ParseDarwinVMStat(string(out)); ok {
			snap.MemAvailMiB = Float64Ptr(availMiB)
		}
	}
	if snap.MemAvailMiB == nil {
		snap.Missing = append(snap.Missing, SensorMemAvailMiB)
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
