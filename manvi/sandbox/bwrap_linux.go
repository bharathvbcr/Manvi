package sandbox

import (
	"context"
	"fmt"
)

// bwrapLookup resolves the Linux bwrap binary from an explicit operator
// override or TrustedLinuxSandboxDirs (never ambient PATH). Replaced only in tests.
var bwrapLookup = func() (string, error) {
	return ResolveTrustedSandboxBinary("bwrap", configuredBwrapPath(), TrustedLinuxSandboxDirs)
}

// ProbeLauncher checks /usr/bin/bwrap metadata and runs a bounded live probe
// confirming that unprivileged user namespaces and bwrap execution work on
// this host.
func ProbeLauncher(ctx context.Context) error {
	path, err := bwrapLookup()
	if err != nil {
		return err
	}
	return runLauncherProbe(ctx, path, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true")
}

// ProbeAllowlistTransport checks /usr/bin/pasta metadata and runs a bounded
// live probe confirming that unprivileged network-namespace proxy forwarding
// works on this host.
func ProbeAllowlistTransport(ctx context.Context) error {
	path, err := pastaLookup()
	if err != nil {
		return err
	}
	probeArgs := append(buildPastaArgs(0), "--", "true")
	return runLauncherProbe(ctx, path, probeArgs...)
}

// ProbeLauncherForEgress verifies that the host containment launcher is ready
// for mode. When bwrap works, EgressAllowlist additionally probes pasta. When
// bwrap is unavailable or blocked by AppArmor/container userns restrictions,
// EgressOpen and EgressDenyAll fall back to native Linux Landlock + seccomp-bpf
// if supported by the kernel, while EgressAllowlist fails closed.
func ProbeLauncherForEgress(ctx context.Context, mode EgressMode) error {
	bwrapErr := ProbeLauncher(ctx)
	if bwrapErr == nil {
		if mode == EgressAllowlist {
			return ProbeAllowlistTransport(ctx)
		}
		return nil
	}
	if mode == EgressAllowlist {
		return fmt.Errorf("%w (bwrap probe failed: %w)", ErrLandlockAllowlistUnsupported, bwrapErr)
	}
	if abi, ok := ProbeLandlockABI(); ok && abi >= 1 {
		return nil
	}
	return fmt.Errorf("%w (landlock fallback unavailable: %w)", bwrapErr, ErrLandlockUnsupported)
}

func wrapWorkspace(spec WorkspaceSpec, argv []string) ([]string, error) {
	if ProbeLauncher(context.Background()) == nil {
		return WrapWithBwrap(spec, argv, bwrapLookup)
	}
	if abi, ok := ProbeLandlockABI(); ok && abi >= 1 {
		wc, err := WrapWithLandlockExec(spec, argv, nil)
		if err != nil {
			return nil, err
		}
		return wc.Argv, nil
	}
	return WrapWithBwrap(spec, argv, bwrapLookup)
}

func wrapWorkspaceExec(spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	if ProbeLauncher(context.Background()) == nil {
		return WrapWithBwrapExec(spec, argv, bwrapLookup)
	}
	if abi, ok := ProbeLandlockABI(); ok && abi >= 1 {
		return WrapWithLandlockExec(spec, argv, nil)
	}
	return WrapWithBwrapExec(spec, argv, bwrapLookup)
}
