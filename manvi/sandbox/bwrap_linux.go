package sandbox

import (
	"context"
	"errors"
	"fmt"
)

// bwrapLookup resolves the Linux bwrap binary from an explicit operator
// override or TrustedLinuxSandboxDirs (never ambient PATH). Replaced only in tests.
var bwrapLookup = func() (string, error) {
	return ResolveTrustedSandboxBinary("bwrap", configuredBwrapPath(), TrustedLinuxSandboxDirs)
}

func probeBwrapLauncher(ctx context.Context) (string, error) {
	path, err := bwrapLookup()
	if err != nil {
		return "", err
	}
	if err := runLauncherProbe(ctx, path, "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true"); err != nil {
		return "", err
	}
	return path, nil
}

// ProbeLauncher checks /usr/bin/bwrap metadata and runs a bounded live probe
// confirming that unprivileged user namespaces and bwrap execution work on
// this host.
func ProbeLauncher(ctx context.Context) error {
	_, err := probeBwrapLauncher(ctx)
	return err
}

// ProbeHostContainment probes Linux containment backends in priority order:
// bwrap (preferred, supports mount namespaces and pasta allowlist egress),
// falling back to native Landlock + seccomp-bpf when bwrap is unavailable and
// this process is not root.
func ProbeHostContainment(ctx context.Context) HostContainmentProbe {
	path, bwrapErr := probeBwrapLauncher(ctx)
	if bwrapErr == nil {
		return HostContainmentProbe{
			Backend:      ContainmentBackendBwrap,
			LauncherPath: path,
		}
	}
	fallbackErr := ErrLandlockUnsupported
	if abi, ok := ProbeLandlockABI(); ok && abi >= 1 {
		if !runsAsRoot() {
			return HostContainmentProbe{
				Backend:     ContainmentBackendLandlock,
				LandlockABI: abi,
				PrimaryErr:  bwrapErr,
			}
		}
		fallbackErr = ErrLandlockAsRoot
	}
	return HostContainmentProbe{
		Backend:     ContainmentBackendUnavailable,
		PrimaryErr:  bwrapErr,
		FallbackErr: fallbackErr,
	}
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
// if supported by the kernel and not running as root, while EgressAllowlist fails closed.
func ProbeLauncherForEgress(ctx context.Context, mode EgressMode) error {
	probe := ProbeHostContainment(ctx)
	switch probe.Backend {
	case ContainmentBackendBwrap:
		if mode == EgressAllowlist {
			return ProbeAllowlistTransport(ctx)
		}
		return nil
	case ContainmentBackendLandlock:
		if mode == EgressAllowlist {
			return fmt.Errorf("%w (bwrap probe failed: %w)", ErrLandlockAllowlistUnsupported, probe.PrimaryErr)
		}
		return nil
	default:
		if mode == EgressAllowlist {
			return fmt.Errorf("%w (bwrap probe failed: %w)", ErrLandlockAllowlistUnsupported, probe.PrimaryErr)
		}
		return probe.Err()
	}
}

func wrapWorkspace(ctx context.Context, spec WorkspaceSpec, argv []string) ([]string, error) {
	probe := ProbeHostContainment(ctx)
	switch probe.Backend {
	case ContainmentBackendBwrap:
		return WrapWithBwrap(spec, argv, bwrapLookup)
	case ContainmentBackendLandlock:
		wc, err := WrapWithLandlockExec(spec, argv, nil)
		if err != nil {
			if errors.Is(err, ErrLandlockAllowlistUnsupported) && probe.PrimaryErr != nil {
				return nil, fmt.Errorf("%w (bwrap probe failed: %w)", err, probe.PrimaryErr)
			}
			return nil, err
		}
		return wc.Argv, nil
	default:
		return nil, probe.Err()
	}
}

func wrapWorkspaceExec(ctx context.Context, spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	probe := ProbeHostContainment(ctx)
	switch probe.Backend {
	case ContainmentBackendBwrap:
		return WrapWithBwrapExec(spec, argv, bwrapLookup)
	case ContainmentBackendLandlock:
		wc, err := WrapWithLandlockExec(spec, argv, nil)
		if err != nil {
			if errors.Is(err, ErrLandlockAllowlistUnsupported) && probe.PrimaryErr != nil {
				return nil, fmt.Errorf("%w (bwrap probe failed: %w)", err, probe.PrimaryErr)
			}
			return nil, err
		}
		return wc, nil
	default:
		return nil, probe.Err()
	}
}
