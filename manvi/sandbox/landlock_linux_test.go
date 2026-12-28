//go:build linux

package sandbox

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestProbeKernelLandlockABIDirectSyscallWithoutSecurityFS(t *testing.T) {
	origSyscall := landlockVersionSyscall
	t.Cleanup(func() {
		landlockVersionSyscall = origSyscall
	})

	landlockVersionSyscall = func() (int, syscall.Errno) {
		return 4, 0
	}
	abi, ok := probeKernelLandlockABI()
	if !ok || abi != 4 {
		t.Fatalf("probeKernelLandlockABI() = (%d, %v), want (4, true)", abi, ok)
	}

	landlockVersionSyscall = func() (int, syscall.Errno) {
		return 0, unix.EOPNOTSUPP
	}
	if abi, ok := probeKernelLandlockABI(); ok || abi != 0 {
		t.Fatalf("probeKernelLandlockABI() with EOPNOTSUPP = (%d, %v), want (0, false)", abi, ok)
	}

	landlockVersionSyscall = func() (int, syscall.Errno) {
		return 0, unix.ENOSYS
	}
	if abi, ok := probeKernelLandlockABI(); ok || abi != 0 {
		t.Fatalf("probeKernelLandlockABI() with ENOSYS = (%d, %v), want (0, false)", abi, ok)
	}
}

func TestProbeHostContainmentLinuxStates(t *testing.T) {
	okStub := writeProbeScript(t, `exit 0`)
	failStub := writeProbeScript(t, `echo "bwrap: setting up uid map: Permission denied" >&2; exit 1`)

	origBwrap := bwrapLookup
	origLandlock := landlockABIProbe
	origRoot := runsAsRoot
	t.Cleanup(func() {
		bwrapLookup = origBwrap
		landlockABIProbe = origLandlock
		runsAsRoot = origRoot
	})
	runsAsRoot = func() bool { return false }

	// 1. bwrap ready.
	bwrapLookup = func() (string, error) { return okStub, nil }
	landlockABIProbe = func() (int, bool) { return 0, false }
	probe := ProbeHostContainment(t.Context())
	if probe.Backend != ContainmentBackendBwrap || !probe.Available() || probe.LauncherPath != okStub || probe.Err() != nil {
		t.Fatalf("bwrap ready probe = %+v, want backend=bwrap path=%q err=nil", probe, okStub)
	}

	// 2. bwrap live probe fails, Landlock ABI v3 available.
	bwrapLookup = func() (string, error) { return failStub, nil }
	landlockABIProbe = func() (int, bool) { return 3, true }
	probe = ProbeHostContainment(t.Context())
	if probe.Backend != ContainmentBackendLandlock || !probe.Available() || probe.LandlockABI != 3 || probe.PrimaryErr == nil || probe.Err() != nil {
		t.Fatalf("landlock fallback probe = %+v, want backend=landlock abi=3 primaryErr!=nil err=nil", probe)
	}
	if !strings.Contains(probe.PrimaryErr.Error(), "setting up uid map: Permission denied") {
		t.Fatalf("landlock fallback PrimaryErr = %v, want bwrap stderr detail", probe.PrimaryErr)
	}

	// As root the same host has no fallback, and a working bwrap still wins.
	runsAsRoot = func() bool { return true }
	probe = ProbeHostContainment(t.Context())
	if probe.Backend != ContainmentBackendUnavailable || !errors.Is(probe.Err(), ErrLandlockAsRoot) {
		t.Fatalf("root probe = %+v, want unavailable with ErrLandlockAsRoot", probe)
	}
	bwrapLookup = func() (string, error) { return okStub, nil }
	if probe = ProbeHostContainment(t.Context()); probe.Backend != ContainmentBackendBwrap {
		t.Fatalf("root probe with bwrap = %+v, want backend=bwrap", probe)
	}
	bwrapLookup = func() (string, error) { return failStub, nil }

	// 3. Both bwrap and Landlock unavailable.
	landlockABIProbe = func() (int, bool) { return 0, false }
	probe = ProbeHostContainment(t.Context())
	if probe.Backend != ContainmentBackendUnavailable || probe.Available() {
		t.Fatalf("unavailable probe = %+v, want backend=unavailable", probe)
	}
	err := probe.Err()
	if err == nil {
		t.Fatal("unavailable probe.Err() = nil, want combined error")
	}
	if !errors.Is(err, ErrLandlockUnsupported) || !strings.Contains(err.Error(), "setting up uid map: Permission denied") {
		t.Fatalf("unavailable probe.Err() = %v, want both bwrap failure and ErrLandlockUnsupported", err)
	}
}

func TestWrapCommandAndWrapExecCommandFailClosedWhenBwrapProbeAndLandlockFail(t *testing.T) {
	failStub := writeProbeScript(t, `echo "bwrap: setting up uid map: Permission denied" >&2; exit 1`)

	origBwrap := bwrapLookup
	origLandlock := landlockABIProbe
	origRoot := runsAsRoot
	t.Cleanup(func() {
		bwrapLookup = origBwrap
		landlockABIProbe = origLandlock
		runsAsRoot = origRoot
	})

	bwrapLookup = func() (string, error) { return failStub, nil }
	landlockABIProbe = func() (int, bool) { return 0, false }
	runsAsRoot = func() bool { return false }

	spec := WorkspaceSpec{
		WorktreeRoot: t.TempDir(),
		EgressMode:   EgressDenyAll,
	}
	argv := []string{"/bin/true"}

	if wrapped, err := WrapCommand(t.Context(), spec, argv); err == nil {
		t.Fatalf("WrapCommand succeeded with %v when bwrap live probe and Landlock both failed; want error", wrapped)
	} else if !errors.Is(err, ErrLandlockUnsupported) || !strings.Contains(err.Error(), "setting up uid map: Permission denied") {
		t.Fatalf("WrapCommand error = %v, want both bwrap probe failure and ErrLandlockUnsupported", err)
	}

	if wc, err := WrapExecCommand(t.Context(), spec, argv); err == nil {
		_ = wc.Close()
		t.Fatalf("WrapExecCommand succeeded with %v when bwrap live probe and Landlock both failed; want error", wc.Argv)
	} else if !errors.Is(err, ErrLandlockUnsupported) || !strings.Contains(err.Error(), "setting up uid map: Permission denied") {
		t.Fatalf("WrapExecCommand error = %v, want both bwrap probe failure and ErrLandlockUnsupported", err)
	}
}

func TestProbeLauncherForEgressLandlockFallbackLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only probe test")
	}
	origBwrap := bwrapLookup
	origLandlock := landlockABIProbe
	origRoot := runsAsRoot
	t.Cleanup(func() {
		bwrapLookup = origBwrap
		landlockABIProbe = origLandlock
		runsAsRoot = origRoot
	})

	runsAsRoot = func() bool { return false }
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
