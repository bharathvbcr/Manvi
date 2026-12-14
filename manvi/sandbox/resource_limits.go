package sandbox

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	// DefaultScratchMountPath is the in-container scratch tmpfs mount path
	// bounded by ResourceLimits.DiskScratchMiB when callers do not supply one.
	DefaultScratchMountPath = "/tmp"

	// DegradedReasonMacOSNoCgroups is reported honestly in EffectiveIsolation
	// when a macOS host runs without cgroups or a container boundary.
	DegradedReasonMacOSNoCgroups = "macos host lacks cgroups v2; CPU, memory, PID, and disk scratch limits are advisory directives only"
	// DegradedReasonNoCgroups is reported honestly in EffectiveIsolation when
	// a non-container lane runs without Linux cgroups v2 support.
	DegradedReasonNoCgroups = "host lacks cgroups v2; resource limits are advisory directives only"
)

// ComputeDynamicLimits derives enforceable CPU, memory, PID, and disk scratch
// caps from live host headroom and the active host pressure tier
// ("calm", "elevated", or "severe").
func ComputeDynamicLimits(availMemMiB, diskFreeMiB int64, numCPU int, tier string) ResourceLimits {
	if numCPU < 1 {
		numCPU = 1
	}
	if availMemMiB < 0 {
		availMemMiB = 0
	}
	if diskFreeMiB < 0 {
		diskFreeMiB = 0
	}

	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "severe":
		return ResourceLimits{
			MemoryMiB:      clampInt64(availMemMiB/10, 256, 512),
			CPUs:           0.5,
			PidsLimit:      128,
			DiskScratchMiB: clampInt64(diskFreeMiB/20, 128, 256),
		}
	case "elevated":
		return ResourceLimits{
			MemoryMiB:      clampInt64((availMemMiB*15)/100, 256, 2048),
			CPUs:           roundQuarter(clampFloat64(float64(numCPU)*0.25, 0.5, 2.0)),
			PidsLimit:      256,
			DiskScratchMiB: clampInt64((diskFreeMiB*5)/100, 256, 2048),
		}
	default: // "calm"
		return ResourceLimits{
			MemoryMiB:      clampInt64((availMemMiB*25)/100, 512, 8192),
			CPUs:           roundQuarter(clampFloat64(float64(numCPU)*0.50, 1.0, 4.0)),
			PidsLimit:      512,
			DiskScratchMiB: clampInt64((diskFreeMiB*10)/100, 512, 8192),
		}
	}
}

// BuildContainerResourceArgs translates ResourceLimits into CLI flags for a
// Tier 2 container runtime (Docker, Podman, OrbStack, Colima, Rancher,
// Apple Container, etc.) and returns the matching EffectiveIsolation echoing
// every applied cap.
//
// Memory limits use hard ceilings (--memory + --memory-swap equal to --memory)
// to prevent silent swap thrashing or reclaim stalls.
func BuildContainerResourceArgs(runtimeKind ContainerRuntimeKind, limits ResourceLimits, scratchPath string) ([]string, EffectiveIsolation, error) {
	if runtimeKind == "" {
		runtimeKind = RuntimeAuto
	}
	if !runtimeKind.Valid() {
		return nil, EffectiveIsolation{}, fmt.Errorf("sandbox: invalid container runtime %q", runtimeKind)
	}
	if err := limits.Validate(); err != nil {
		return nil, EffectiveIsolation{}, err
	}
	if scratchPath == "" {
		scratchPath = DefaultScratchMountPath
	}
	if !strings.HasPrefix(scratchPath, "/") || strings.ContainsAny(scratchPath, ",:\x00\n\r") {
		return nil, EffectiveIsolation{}, fmt.Errorf("sandbox: invalid container scratch mount path %q", scratchPath)
	}

	var args []string
	var applied ResourceLimits

	if limits.MemoryMiB > 0 {
		memFlag := fmt.Sprintf("%dm", limits.MemoryMiB)
		args = append(args, "--memory", memFlag, "--memory-swap", memFlag)
		applied.MemoryMiB = limits.MemoryMiB
	}
	if limits.CPUs > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(limits.CPUs, 'f', -1, 64))
		applied.CPUs = limits.CPUs
	}
	if limits.PidsLimit > 0 {
		args = append(args, "--pids-limit", strconv.FormatInt(limits.PidsLimit, 10))
		applied.PidsLimit = limits.PidsLimit
	}
	if limits.DiskScratchMiB > 0 {
		args = append(args, "--tmpfs", fmt.Sprintf("%s:rw,noexec,nosuid,size=%dm", scratchPath, limits.DiskScratchMiB))
		applied.DiskScratchMiB = limits.DiskScratchMiB
	}

	owner := OwnerOCIContainer
	if runtimeKind == RuntimeAppleContainer {
		owner = OwnerAppleMicroVM
	} else if runtimeKind == RuntimeRemoteSSH {
		owner = OwnerRemoteContainer
	}

	eff := EffectiveIsolation{
		Owner:   owner,
		Posture: PostureContainer,
		Runtime: runtimeKind,
		Limits:  applied,
	}
	return args, eff, nil
}

// ResolveEffectiveIsolation computes the honest EffectiveIsolation for a lane
// given the requested IsolationPolicy, target GOOS, cgroup v2 availability,
// and active container runtime.
//
// On macOS hosts without cgroups (and outside a container boundary),
// EffectiveIsolation reports DegradedReason honestly and falls back to
// advisory directives rather than claiming kernel enforcement.
func ResolveEffectiveIsolation(pol IsolationPolicy, goos string, cgroupAvailable bool, runtimeKind ContainerRuntimeKind) EffectiveIsolation {
	posture := pol.Posture
	if !posture.Valid() {
		posture = DefaultIsolationPosture
	}
	egress := pol.Egress.Mode
	if !egress.Valid() {
		egress = EgressOpen
	}

	eff := EffectiveIsolation{
		Posture:    posture,
		Runtime:    runtimeKind,
		EgressMode: egress,
		Limits:     pol.Limits,
	}

	if posture == PostureContainer {
		if runtimeKind == "" {
			runtimeKind = pol.Runtime
		}
		if runtimeKind == "" {
			runtimeKind = RuntimeAuto
		}
		eff.Runtime = runtimeKind
		switch runtimeKind {
		case RuntimeAppleContainer:
			eff.Owner = OwnerAppleMicroVM
		case RuntimeRemoteSSH:
			eff.Owner = OwnerRemoteContainer
		default:
			eff.Owner = OwnerOCIContainer
		}
		return eff
	}

	switch goos {
	case "linux":
		eff.Owner = OwnerWaylodeBwrap
		if !cgroupAvailable && !pol.Limits.IsZero() {
			eff.DegradedReason = DegradedReasonNoCgroups
		}
	case "darwin":
		eff.Owner = OwnerWaylodeSeatbelt
		if !pol.Limits.IsZero() {
			eff.DegradedReason = DegradedReasonMacOSNoCgroups
		}
	default:
		eff.Owner = OwnerNone
		if !pol.Limits.IsZero() {
			eff.DegradedReason = fmt.Sprintf("host OS %q lacks cgroups v2; resource limits are advisory directives only", goos)
		}
	}
	return eff
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampFloat64(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func roundQuarter(v float64) float64 {
	return math.Round(v*4) / 4
}
