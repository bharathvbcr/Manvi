//go:build linux

package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCgroupV2EnforcesHardMemoryMaxNeverMemoryHigh(t *testing.T) {
	dir := t.TempDir()
	lim := ResourceLimits{
		MemoryMiB:      1024,
		CPUs:           1.5,
		PidsLimit:      128,
		DiskScratchMiB: 512,
	}
	eff, err := ApplyCgroupV2Limits(dir, lim)
	if err != nil {
		t.Fatalf("ApplyCgroupV2Limits: %v", err)
	}
	if eff.Limits != lim {
		t.Fatalf("EffectiveIsolation.Limits = %+v, want %+v", eff.Limits, lim)
	}

	memMax, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		t.Fatalf("read memory.max: %v", err)
	}
	if strings.TrimSpace(string(memMax)) != "1073741824" {
		t.Fatalf("memory.max = %q, want 1073741824", strings.TrimSpace(string(memMax)))
	}
	if _, err := os.Stat(filepath.Join(dir, "memory.high")); !os.IsNotExist(err) {
		t.Fatalf("memory.high must NEVER be written (causes reclaim stalls), stat err=%v", err)
	}

	cpuMax, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
	if err != nil {
		t.Fatalf("read cpu.max: %v", err)
	}
	if strings.TrimSpace(string(cpuMax)) != "150000 100000" {
		t.Fatalf("cpu.max = %q, want 150000 100000", strings.TrimSpace(string(cpuMax)))
	}

	pidsMax, err := os.ReadFile(filepath.Join(dir, "pids.max"))
	if err != nil {
		t.Fatalf("read pids.max: %v", err)
	}
	if strings.TrimSpace(string(pidsMax)) != "128" {
		t.Fatalf("pids.max = %q, want 128", strings.TrimSpace(string(pidsMax)))
	}

	sysArgs, sysEff, err := BuildSystemdRunArgs(lim, "manvi-test-unit", []string{"/bin/true"})
	if err != nil {
		t.Fatalf("BuildSystemdRunArgs: %v", err)
	}
	joined := strings.Join(sysArgs, " ")
	if !strings.Contains(joined, "MemoryMax=1024M") {
		t.Fatalf("systemd-run args missing MemoryMax=1024M: %s", joined)
	}
	if strings.Contains(joined, "MemoryHigh") {
		t.Fatalf("systemd-run args must NEVER contain MemoryHigh: %s", joined)
	}
	if !strings.Contains(joined, "CPUQuota=150%") || !strings.Contains(joined, "TasksMax=128") {
		t.Fatalf("systemd-run args missing CPUQuota or TasksMax: %s", joined)
	}
	if sysEff.Limits != lim {
		t.Fatalf("systemd-run EffectiveIsolation.Limits = %+v, want %+v", sysEff.Limits, lim)
	}
}
