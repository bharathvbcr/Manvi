//go:build linux

package sandbox

import (
	"context"
	"errors"
	"runtime"
	"testing"
)

func TestProbeLauncherForEgressLandlockFallbackLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only probe test")
	}
	origBwrap := bwrapLookup
	origLandlock := landlockABIProbe
	t.Cleanup(func() {
		bwrapLookup = origBwrap
		landlockABIProbe = origLandlock
	})

	// Simulate Ubuntu 24.04 AppArmor userns refusal (bwrap fails) + Landlock ABI v3 available.
	bwrapLookup = func() (string, error) {
		return "", errors.New("bwrap: setting up uid map: Permission denied")
	}
	landlockABIProbe = func() (int, bool) {
		return 3, true
	}

	if err := ProbeLauncherForEgress(context.Background(), EgressOpen); err != nil {
		t.Fatalf("ProbeLauncherForEgress(Open) with Landlock fallback failed: %v", err)
	}
	if err := ProbeLauncherForEgress(context.Background(), EgressDenyAll); err != nil {
		t.Fatalf("ProbeLauncherForEgress(DenyAll) with Landlock fallback failed: %v", err)
	}
	if err := ProbeLauncherForEgress(context.Background(), EgressAllowlist); !errors.Is(err, ErrLandlockAllowlistUnsupported) {
		t.Fatalf("ProbeLauncherForEgress(Allowlist) without bwrap/pasta = %v, want ErrLandlockAllowlistUnsupported", err)
	}

	// Without Landlock ABI either, Open and DenyAll must fail closed.
	landlockABIProbe = func() (int, bool) {
		return 0, false
	}
	if err := ProbeLauncherForEgress(context.Background(), EgressDenyAll); err == nil {
		t.Fatalf("expected fail-closed error when both bwrap and Landlock are unavailable")
	}
}
