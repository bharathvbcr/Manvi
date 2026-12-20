package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const sandboxUsage = `Usage:
  manvi sandbox [FLAGS] -- <command> [args...]

Run a command or stdio MCP server inside Manvi's Tier 1 OS sandbox or Tier 2 OCI container.

Flags:
  --posture <contained|container>          Isolation tier (default: contained)
  --profile <workspace-write|read-only>    Filesystem permission profile (default: workspace-write)
  --writable-root <path>                   Additional writable directory (repeatable; workspace-write only)
  --egress <deny_all|allowlist|open>       Outbound network egress mode (default: deny_all)
  --allow-domain <domain>                  Allowed domain for allowlist egress (repeatable or comma-separated)
  --runtime <auto|docker|podman|colima|orbstack|rancher|apple_container>
                                           Container runtime for posture=container (default: auto)
  --image <image>                          OCI image for posture=container: required unless a
                                           devcontainer names one; must be digest-pinned
                                           (NAME@sha256:...) or already present locally
  --devcontainer                           Read .devcontainer/devcontainer.json when posture=container
  --break-glass-devcontainer               Allow non-hard-blocked devcontainer fields (requires --devcontainer)
  --workdir, --cwd <dir>                   Workspace root / working directory (default: current directory)
  --memory-mib <int>                       Container memory limit in MiB
  --cpus <float>                           Container CPU quota
  --pids-limit <int>                       Container PID limit
  -h, --help                               Show this help
`

// sandboxExitError carries a wrapped child's non-zero exit code through run()
// so answerStatus can return it directly without printing a manvi: error line.
type sandboxExitError struct {
	code int
}

func (e *sandboxExitError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

type sandboxCLIOptions struct {
	posture                sandbox.IsolationPosture
	profile                string
	writableRoots          []string
	egressMode             sandbox.EgressMode
	allowedDomains         []string
	runtimeKind            sandbox.ContainerRuntimeKind
	image                  string
	allowDevcontainer      bool
	breakGlassDevcontainer bool
	workDir                string
	limits                 sandbox.ResourceLimits
	command                []string
	showHelp               bool
}

// Testable seams for cmd/manvi sandbox tests.
var (
	cliWrapSandboxExec             = sandbox.WrapExecCommand
	cliWrapSandboxContainer        = sandbox.WrapContainerCommand
	cliStartSandboxEgressProxy     = sandbox.StartEgressProxy
	cliDetectSandboxOuterContainer = sandbox.DetectOuterContainer
	cliCurrentSandboxPosture       = sandbox.CurrentIsolationPosture
)

func parseSandboxCLIArgs(args []string) (sandboxCLIOptions, error) {
	opts := sandboxCLIOptions{
		posture:     sandbox.PostureContained,
		profile:     "workspace-write",
		egressMode:  sandbox.EgressDenyAll,
		runtimeKind: sandbox.RuntimeAuto,
	}

	var (
		postureSeen bool
		egressSeen  bool
		profileSeen bool
	)

	nextVal := func(i int, flagName, inlineVal string, hasInline bool) (string, int, error) {
		if hasInline {
			return inlineVal, i, nil
		}
		if i+1 >= len(args) {
			return "", i, fmt.Errorf("sandbox: flag %s requires a value", flagName)
		}
		return args[i+1], i + 1, nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			opts.command = append([]string(nil), args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			opts.command = append([]string(nil), args[i:]...)
			break
		}

		name, inlineVal, hasInline := strings.Cut(arg, "=")
		switch name {
		case "-h", "--help":
			opts.showHelp = true
			return opts, nil
		case "--posture":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			p := sandbox.IsolationPosture(strings.TrimSpace(val))
			if postureSeen && p != opts.posture {
				return opts, fmt.Errorf("sandbox: conflicting --posture values %q and %q", opts.posture, p)
			}
			opts.posture = p
			postureSeen = true
		case "--profile", "--permission-profile":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			v := strings.TrimSpace(val)
			if profileSeen && v != opts.profile {
				return opts, fmt.Errorf("sandbox: conflicting --profile values %q and %q", opts.profile, v)
			}
			opts.profile = v
			profileSeen = true
		case "--writable-root":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			if trimmed := strings.TrimSpace(val); trimmed != "" {
				opts.writableRoots = append(opts.writableRoots, trimmed)
			} else {
				return opts, errors.New("sandbox: --writable-root must not be empty")
			}
		case "--egress":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			m := sandbox.EgressMode(strings.TrimSpace(val))
			if egressSeen && m != opts.egressMode {
				return opts, fmt.Errorf("sandbox: conflicting --egress modes %q and %q", opts.egressMode, m)
			}
			opts.egressMode = m
			egressSeen = true
		case "--allow-domain":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			for _, part := range strings.Split(val, ",") {
				if d := strings.TrimSpace(part); d != "" {
					opts.allowedDomains = append(opts.allowedDomains, d)
				}
			}
		case "--runtime":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			opts.runtimeKind = sandbox.ContainerRuntimeKind(strings.TrimSpace(val))
		case "--image":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			opts.image = strings.TrimSpace(val)
		case "--devcontainer":
			if hasInline {
				b, err := strconv.ParseBool(inlineVal)
				if err != nil {
					return opts, fmt.Errorf("sandbox: invalid --devcontainer value %q", inlineVal)
				}
				opts.allowDevcontainer = b
			} else {
				opts.allowDevcontainer = true
			}
		case "--break-glass-devcontainer":
			if hasInline {
				b, err := strconv.ParseBool(inlineVal)
				if err != nil {
					return opts, fmt.Errorf("sandbox: invalid --break-glass-devcontainer value %q", inlineVal)
				}
				opts.breakGlassDevcontainer = b
			} else {
				opts.breakGlassDevcontainer = true
			}
		case "--workdir", "--cwd":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			opts.workDir = strings.TrimSpace(val)
		case "--memory-mib":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
			if err != nil || n < 0 {
				return opts, fmt.Errorf("sandbox: invalid --memory-mib %q", val)
			}
			opts.limits.MemoryMiB = n
		case "--cpus":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			f, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
			if err != nil || f < 0 {
				return opts, fmt.Errorf("sandbox: invalid --cpus %q", val)
			}
			opts.limits.CPUs = f
		case "--pids-limit":
			val, next, err := nextVal(i, name, inlineVal, hasInline)
			if err != nil {
				return opts, err
			}
			i = next
			n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
			if err != nil || n < 0 {
				return opts, fmt.Errorf("sandbox: invalid --pids-limit %q", val)
			}
			opts.limits.PidsLimit = n
		default:
			return opts, fmt.Errorf("sandbox: unknown flag %q", name)
		}
	}

	if err := validateSandboxCLIOptions(opts); err != nil {
		return opts, err
	}
	return opts, nil
}

func validateSandboxCLIOptions(opts sandboxCLIOptions) error {
	if len(opts.command) == 0 {
		return errors.New("sandbox: command is required (usage: manvi sandbox [FLAGS] -- <command> [args...])")
	}
	switch opts.posture {
	case sandbox.PostureContained, sandbox.PostureContainer:
	default:
		return fmt.Errorf("sandbox: invalid --posture %q (must be 'contained' or 'container')", opts.posture)
	}
	switch opts.profile {
	case "workspace-write", "read-only":
	default:
		return fmt.Errorf("sandbox: invalid --profile %q (must be 'workspace-write' or 'read-only')", opts.profile)
	}
	if opts.profile == "read-only" && len(opts.writableRoots) > 0 {
		return errors.New("sandbox: conflicting flags: --writable-root cannot be combined with --profile read-only")
	}
	if !opts.egressMode.Valid() {
		return fmt.Errorf("sandbox: invalid --egress %q (must be 'deny_all', 'allowlist', or 'open')", opts.egressMode)
	}
	if opts.egressMode == sandbox.EgressAllowlist && len(opts.allowedDomains) == 0 {
		return errors.New("sandbox: --egress allowlist requires at least one --allow-domain")
	}
	if opts.egressMode != sandbox.EgressAllowlist && len(opts.allowedDomains) > 0 {
		return fmt.Errorf("sandbox: conflicting flags: --allow-domain cannot be used with --egress %s", opts.egressMode)
	}
	if !opts.runtimeKind.Valid() {
		return fmt.Errorf("sandbox: invalid --runtime %q", opts.runtimeKind)
	}
	if opts.breakGlassDevcontainer && !opts.allowDevcontainer {
		return errors.New("sandbox: --break-glass-devcontainer requires --devcontainer")
	}
	if opts.allowDevcontainer && opts.posture != sandbox.PostureContainer {
		return errors.New("sandbox: --devcontainer requires --posture container")
	}
	return nil
}

func sandboxCommandWithEnv(env *dispatchEnv, stdin io.Reader, args []string) error {
	opts, err := parseSandboxCLIArgs(args)
	if err != nil {
		return err
	}
	if opts.showHelp {
		_, _ = fmt.Fprint(env.out, sandboxUsage)
		return nil
	}
	if _, err := env.LoadRegistry(); err != nil {
		return err
	}
	return sandboxCommandOpts(env.ctx, stdin, env.out, env.notes, opts)
}

func sandboxCommand(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args []string) error {
	opts, err := parseSandboxCLIArgs(args)
	if err != nil {
		return err
	}
	if opts.showHelp {
		_, _ = fmt.Fprint(stdout, sandboxUsage)
		return nil
	}
	return sandboxCommandOpts(ctx, stdin, stdout, stderr, opts)
}

func sandboxCommandOpts(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, opts sandboxCLIOptions) error {

	_, inOuterContainer := cliDetectSandboxOuterContainer()
	parentPosture := cliCurrentSandboxPosture()
	if !sandbox.CanSpawnChild(parentPosture, opts.posture) {
		return fmt.Errorf("sandbox: monotonic containment refusal: parent posture %q cannot spawn child with posture %q",
			parentPosture, opts.posture)
	}

	workDir := opts.workDir
	if workDir == "" {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return fmt.Errorf("sandbox: resolving working directory: %w", wdErr)
		}
		workDir = wd
	} else if abs, absErr := filepath.Abs(workDir); absErr == nil {
		workDir = abs
	}

	childEnv := sandbox.SanitizedSandboxEnv(childenv.Inherit())

	var (
		cmd         *exec.Cmd
		wrapped     *sandbox.WrappedCommand
		egressProxy *sandbox.EgressProxy
	)
	defer func() {
		if wrapped != nil {
			_ = wrapped.Close()
		}
		if egressProxy != nil {
			_ = egressProxy.Close()
		}
	}()

	if !inOuterContainer {
		egressPolicy := sandbox.EgressPolicy{
			Mode:           opts.egressMode,
			AllowedDomains: opts.allowedDomains,
			DenyRawIPs:     opts.egressMode != sandbox.EgressOpen,
		}
		if egressPolicy.Mode == sandbox.EgressAllowlist {
			proxy, pErr := cliStartSandboxEgressProxy(ctx, egressPolicy)
			if pErr != nil {
				return fmt.Errorf("sandbox: starting egress proxy: %w", pErr)
			}
			egressProxy = proxy
			egressPolicy.EnforcedByProxy = true
		}

		readOnly := opts.profile == "read-only"
		switch opts.posture {
		case sandbox.PostureContained:
			wsSpec := sandbox.WorkspaceSpec{
				WorktreeRoot:        workDir,
				ReadOnly:            readOnly,
				WritableRoots:       opts.writableRoots,
				AutoDiscoverSecrets: true,
				EgressMode:          egressPolicy.Mode,
				EgressPolicy:        &egressPolicy,
			}
			if egressProxy != nil {
				wsSpec.ProxyPort = egressProxy.Port()
				childEnv = egressProxy.Env(childEnv)
			}
			w, wErr := cliWrapSandboxExec(ctx, wsSpec, opts.command)
			if wErr != nil {
				return wErr
			}
			wrapped = w

		case sandbox.PostureContainer:
			cSpec := sandbox.ContainerSpec{
				WorktreeRoot:           workDir,
				ReadOnly:               readOnly,
				WritableRoots:          opts.writableRoots,
				AutoDiscoverSecrets:    true,
				Runtime:                opts.runtimeKind,
				Image:                  opts.image,
				Limits:                 opts.limits,
				Egress:                 egressPolicy,
				Env:                    childEnv,
				AllowDevcontainer:      opts.allowDevcontainer,
				BreakGlassDevcontainer: opts.breakGlassDevcontainer,
			}
			if egressProxy != nil {
				cSpec.ProxyAddr = egressProxy.Addr()
				cSpec.ProxySocketPath = egressProxy.UnixSocketPath()
			}
			w, wErr := cliWrapSandboxContainer(ctx, cSpec, opts.command)
			if wErr != nil {
				return wErr
			}
			wrapped = w
		}

		if len(wrapped.Argv) == 0 {
			return errors.New("sandbox: wrapper produced empty argv")
		}
		cmd = exec.CommandContext(ctx, wrapped.Argv[0], wrapped.Argv[1:]...)
		if len(wrapped.ExtraFiles) > 0 {
			cmd.ExtraFiles = append(cmd.ExtraFiles, wrapped.ExtraFiles...)
		}
	} else {
		cmd = exec.CommandContext(ctx, opts.command[0], opts.command[1:]...)
	}

	cmd.Dir = workDir
	cmd.Env = childEnv
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return &sandboxExitError{code: exitErr.ExitCode()}
		}
		return err
	}
	return nil
}
