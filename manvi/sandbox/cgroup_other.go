//go:build !linux

package sandbox

import (
	"fmt"
	"runtime"
)

// CgroupV2Available reports false on non-Linux hosts.
func CgroupV2Available() bool {
	return false
}

// ApplyCgroupV2Limits returns an honest degraded EffectiveIsolation and error
// on non-Linux hosts without cgroups v2.
func ApplyCgroupV2Limits(_ string, limits ResourceLimits) (EffectiveIsolation, error) {
	pol := DefaultIsolationPolicy()
	pol.Limits = limits
	eff := ResolveEffectiveIsolation(pol, runtime.GOOS, false, "")
	return eff, fmt.Errorf("sandbox: cgroups v2 unavailable on %s (%s)", runtime.GOOS, eff.DegradedReason)
}

// BuildSystemdRunArgs returns an honest degraded EffectiveIsolation and error
// on non-Linux hosts without systemd/cgroups v2.
func BuildSystemdRunArgs(limits ResourceLimits, _ string, _ []string) ([]string, EffectiveIsolation, error) {
	pol := DefaultIsolationPolicy()
	pol.Limits = limits
	eff := ResolveEffectiveIsolation(pol, runtime.GOOS, false, "")
	return nil, eff, fmt.Errorf("sandbox: systemd-run cgroup enforcement unavailable on %s (%s)", runtime.GOOS, eff.DegradedReason)
}
