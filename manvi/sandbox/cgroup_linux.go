//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	cgroupV2ControllersPath = "/sys/fs/cgroup/cgroup.controllers"
	cgroupCPUPeriodUS       = 100_000
)

// CgroupV2Available reports whether the Linux host mounts a unified cgroup v2
// hierarchy.
func CgroupV2Available() bool {
	_, err := os.Stat(cgroupV2ControllersPath)
	return err == nil
}

// ApplyCgroupV2Limits writes hard CPU, memory, and PID ceilings into an
// existing cgroup v2 directory.
//
// Memory enforcement deliberately writes memory.max (hard ceiling) and NEVER
// writes memory.high, because memory.high triggers multi-minute kernel reclaim
// stalls instead of clean OOM termination.
//
// DiskScratchMiB is enforced via tmpfs --size in bwrap / container mounts and
// echoed in EffectiveIsolation.
func ApplyCgroupV2Limits(cgroupDir string, limits ResourceLimits) (EffectiveIsolation, error) {
	if strings.TrimSpace(cgroupDir) == "" {
		return EffectiveIsolation{}, errors.New("sandbox: cgroup directory is required")
	}
	if err := limits.Validate(); err != nil {
		return EffectiveIsolation{}, err
	}

	var applied ResourceLimits
	if limits.MemoryMiB > 0 {
		memBytes := limits.MemoryMiB * 1024 * 1024
		// Hard ceiling via memory.max ONLY; never write memory.high.
		if err := os.WriteFile(filepath.Join(cgroupDir, "memory.max"), []byte(strconv.FormatInt(memBytes, 10)+"\n"), 0o600); err != nil {
			return EffectiveIsolation{}, fmt.Errorf("sandbox: write cgroup memory.max: %w", err)
		}
		applied.MemoryMiB = limits.MemoryMiB
	}
	if limits.CPUs > 0 {
		quotaUS := int64(math.Round(limits.CPUs * float64(cgroupCPUPeriodUS)))
		if quotaUS < 1000 {
			quotaUS = 1000
		}
		cpuMax := fmt.Sprintf("%d %d\n", quotaUS, cgroupCPUPeriodUS)
		if err := os.WriteFile(filepath.Join(cgroupDir, "cpu.max"), []byte(cpuMax), 0o600); err != nil {
			return EffectiveIsolation{}, fmt.Errorf("sandbox: write cgroup cpu.max: %w", err)
		}
		applied.CPUs = limits.CPUs
	}
	if limits.PidsLimit > 0 {
		if err := os.WriteFile(filepath.Join(cgroupDir, "pids.max"), []byte(strconv.FormatInt(limits.PidsLimit, 10)+"\n"), 0o600); err != nil {
			return EffectiveIsolation{}, fmt.Errorf("sandbox: write cgroup pids.max: %w", err)
		}
		applied.PidsLimit = limits.PidsLimit
	}
	if limits.DiskScratchMiB > 0 {
		applied.DiskScratchMiB = limits.DiskScratchMiB
	}

	return EffectiveIsolation{
		Owner:   OwnerWaylodeBwrap,
		Posture: PostureContained,
		Limits:  applied,
	}, nil
}

// BuildSystemdRunArgs builds a `systemd-run --user --scope` wrapper enforcing
// hard cgroup v2 ceilings for a Linux lane.
//
// Memory enforcement uses MemoryMax= (hard ceiling) and NEVER MemoryHigh=.
func BuildSystemdRunArgs(limits ResourceLimits, unitName string, argv []string) ([]string, EffectiveIsolation, error) {
	if len(argv) == 0 {
		return nil, EffectiveIsolation{}, errors.New("sandbox: command argv must not be empty")
	}
	if err := limits.Validate(); err != nil {
		return nil, EffectiveIsolation{}, err
	}

	args := []string{"systemd-run", "--user", "--scope", "--quiet"}
	if strings.TrimSpace(unitName) != "" {
		args = append(args, "--unit", unitName)
	}

	var applied ResourceLimits
	if limits.MemoryMiB > 0 {
		// Hard ceiling via MemoryMax ONLY; never emit MemoryHigh.
		args = append(args, "-p", fmt.Sprintf("MemoryMax=%dM", limits.MemoryMiB))
		applied.MemoryMiB = limits.MemoryMiB
	}
	if limits.CPUs > 0 {
		pct := int64(math.Round(limits.CPUs * 100))
		if pct < 1 {
			pct = 1
		}
		args = append(args, "-p", fmt.Sprintf("CPUQuota=%d%%", pct))
		applied.CPUs = limits.CPUs
	}
	if limits.PidsLimit > 0 {
		args = append(args, "-p", fmt.Sprintf("TasksMax=%d", limits.PidsLimit))
		applied.PidsLimit = limits.PidsLimit
	}
	if limits.DiskScratchMiB > 0 {
		applied.DiskScratchMiB = limits.DiskScratchMiB
	}

	args = append(args, "--")
	args = append(args, argv...)

	return args, EffectiveIsolation{
		Owner:   OwnerWaylodeBwrap,
		Posture: PostureContained,
		Limits:  applied,
	}, nil
}
