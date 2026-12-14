package sandbox

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
)

func TestResourceLimitsJSONAndValidation(t *testing.T) {
	lim := ResourceLimits{
		MemoryMiB:      2048,
		CPUs:           2.5,
		PidsLimit:      256,
		DiskScratchMiB: 1024,
	}
	if lim.IsZero() {
		t.Fatal("non-zero ResourceLimits reported IsZero")
	}
	if err := lim.Validate(); err != nil {
		t.Fatalf("valid limits failed validation: %v", err)
	}
	raw, err := json.Marshal(lim)
	if err != nil {
		t.Fatalf("marshal ResourceLimits: %v", err)
	}
	if !strings.Contains(string(raw), `"disk_scratch_mib":1024`) {
		t.Fatalf("expected disk_scratch_mib in JSON, got %s", raw)
	}
	var decoded ResourceLimits
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ResourceLimits: %v", err)
	}
	if decoded != lim {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, lim)
	}

	for _, bad := range []ResourceLimits{
		{MemoryMiB: -1},
		{CPUs: -0.5},
		{CPUs: math.NaN()},
		{CPUs: math.Inf(1)},
		{PidsLimit: -10},
		{DiskScratchMiB: -5},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("expected validation error for %+v", bad)
		}
	}
}

func TestComputeDynamicLimitsScalesWithTier(t *testing.T) {
	calm := ComputeDynamicLimits(16384, 40960, 8, "calm")
	elevated := ComputeDynamicLimits(16384, 40960, 8, "elevated")
	severe := ComputeDynamicLimits(16384, 40960, 8, "severe")

	if !(calm.MemoryMiB > elevated.MemoryMiB && elevated.MemoryMiB > severe.MemoryMiB) {
		t.Fatalf("expected memory limits calm > elevated > severe, got %+v / %+v / %+v", calm, elevated, severe)
	}
	if !(calm.CPUs > elevated.CPUs && elevated.CPUs > severe.CPUs) {
		t.Fatalf("expected CPU limits calm > elevated > severe, got %+v / %+v / %+v", calm, elevated, severe)
	}
	if !(calm.PidsLimit > elevated.PidsLimit && elevated.PidsLimit > severe.PidsLimit) {
		t.Fatalf("expected PID limits calm > elevated > severe, got %+v / %+v / %+v", calm, elevated, severe)
	}
	if !(calm.DiskScratchMiB > elevated.DiskScratchMiB && elevated.DiskScratchMiB > severe.DiskScratchMiB) {
		t.Fatalf("expected disk scratch limits calm > elevated > severe, got %+v / %+v / %+v", calm, elevated, severe)
	}
}

func TestBuildContainerResourceArgsEnforcesAllFourLimits(t *testing.T) {
	lim := ResourceLimits{
		MemoryMiB:      1536,
		CPUs:           1.5,
		PidsLimit:      200,
		DiskScratchMiB: 512,
	}
	args, eff, err := BuildContainerResourceArgs(RuntimeDocker, lim, "/tmp/scratch")
	if err != nil {
		t.Fatalf("BuildContainerResourceArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--memory 1536m",
		"--memory-swap 1536m",
		"--cpus 1.5",
		"--pids-limit 200",
		"--tmpfs /tmp/scratch:rw,noexec,nosuid,size=512m",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("container args %q missing %q", joined, want)
		}
	}
	if eff.Limits != lim {
		t.Fatalf("EffectiveIsolation.Limits = %+v, want %+v", eff.Limits, lim)
	}
	if eff.Owner != OwnerOCIContainer || eff.Posture != PostureContainer || eff.Runtime != RuntimeDocker {
		t.Fatalf("unexpected EffectiveIsolation metadata: %+v", eff)
	}
	if eff.Degraded() {
		t.Fatalf("container lane should not report degraded, got %q", eff.DegradedReason)
	}
}

func TestResolveEffectiveIsolationMacOSReportsDegradedReasonHonestly(t *testing.T) {
	pol := DefaultIsolationPolicy()
	pol.Limits = ResourceLimits{
		MemoryMiB:      1024,
		CPUs:           2,
		PidsLimit:      256,
		DiskScratchMiB: 512,
	}

	mac := ResolveEffectiveIsolation(pol, "darwin", false, "")
	if !mac.Degraded() {
		t.Fatal("macOS without cgroups must report DegradedReason honestly")
	}
	if mac.DegradedReason != DegradedReasonMacOSNoCgroups {
		t.Fatalf("macOS DegradedReason = %q, want %q", mac.DegradedReason, DegradedReasonMacOSNoCgroups)
	}
	if mac.Owner != OwnerWaylodeSeatbelt || mac.Limits != pol.Limits {
		t.Fatalf("unexpected macOS EffectiveIsolation: %+v", mac)
	}

	linuxCgroup := ResolveEffectiveIsolation(pol, "linux", true, "")
	if linuxCgroup.Degraded() {
		t.Fatalf("Linux with cgroups v2 should not be degraded, got %q", linuxCgroup.DegradedReason)
	}
	if linuxCgroup.Limits != pol.Limits {
		t.Fatalf("Linux EffectiveIsolation.Limits = %+v, want %+v", linuxCgroup.Limits, pol.Limits)
	}

	linuxNoCgroup := ResolveEffectiveIsolation(pol, "linux", false, "")
	if !linuxNoCgroup.Degraded() {
		t.Fatal("Linux without cgroups v2 must report DegradedReason")
	}
}

func TestBwrapArgsIncludeDiskScratchSize(t *testing.T) {
	worktree := t.TempDir()
	spec := WorkspaceSpec{
		WorktreeRoot: worktree,
		EgressMode:   EgressDenyAll,
		Limits: ResourceLimits{
			DiskScratchMiB: 256,
		},
	}
	args, err := BuildBwrapArgs(spec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs: %v", err)
	}
	idx := slices.Index(args, "--size")
	if idx < 0 || idx+3 >= len(args) {
		t.Fatalf("expected --size <bytes> --tmpfs /tmp in bwrap args, got %v", args)
	}
	if args[idx+1] != "268435456" || args[idx+2] != "--tmpfs" || args[idx+3] != "/tmp" {
		t.Fatalf("unexpected tmpfs size sequence: %v", args[idx:idx+4])
	}
}
