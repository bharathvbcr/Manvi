// Package sandbox implements Tier 1 workspace containment (provider-native
// sandbox settings generation and fallback OS sandboxing via macOS Seatbelt or
// Linux bubblewrap) plus the shared isolation policy types.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/safefile"
)

// IsolationPosture names the three ordered isolation tiers.
type IsolationPosture string

const (
	PostureNative    IsolationPosture = "native"
	PostureContained IsolationPosture = "contained"
	PostureContainer IsolationPosture = "container"

	// DefaultIsolationPosture is the global default containment tier matching
	// DevCouncil's protocols/isolation/v1.schema.json.
	DefaultIsolationPosture = PostureContained
)

// Valid reports whether p is a recognized IsolationPosture.
func (p IsolationPosture) Valid() bool {
	switch p {
	case PostureNative, PostureContained, PostureContainer:
		return true
	default:
		return false
	}
}

// SandboxOwner identifies which single component owns process containment.
// Seatbelt or bwrap must never be nested over a provider's own sandbox or a
// container boundary.
type SandboxOwner string

const (
	OwnerNone            SandboxOwner = "none"
	OwnerProviderCodex   SandboxOwner = "provider_codex"
	OwnerProviderClaude  SandboxOwner = "provider_claude"
	OwnerProviderAgy     SandboxOwner = "provider_agy"
	OwnerWaylodeSeatbelt SandboxOwner = "waylode_seatbelt"
	OwnerWaylodeBwrap    SandboxOwner = "waylode_bwrap"
	OwnerOCIContainer    SandboxOwner = "oci_container"
	OwnerAppleMicroVM    SandboxOwner = "apple_microvm"
	OwnerRemoteContainer SandboxOwner = "remote_container"
)

// Valid reports whether o is a recognized SandboxOwner.
func (o SandboxOwner) Valid() bool {
	switch o {
	case OwnerNone,
		OwnerProviderCodex,
		OwnerProviderClaude,
		OwnerProviderAgy,
		OwnerWaylodeSeatbelt,
		OwnerWaylodeBwrap,
		OwnerOCIContainer,
		OwnerAppleMicroVM,
		OwnerRemoteContainer:
		return true
	default:
		return false
	}
}

// ContainerRuntimeKind identifies a Tier 2 container runtime.
type ContainerRuntimeKind string

const (
	RuntimeAuto           ContainerRuntimeKind = "auto"
	RuntimeDocker         ContainerRuntimeKind = "docker"
	RuntimePodman         ContainerRuntimeKind = "podman"
	RuntimeKiri           ContainerRuntimeKind = "kiri"
	RuntimeOrbstack       ContainerRuntimeKind = "orbstack"
	RuntimeColima         ContainerRuntimeKind = "colima"
	RuntimeRancher        ContainerRuntimeKind = "rancher"
	RuntimeAppleContainer ContainerRuntimeKind = "apple_container"
	RuntimeRemoteSSH      ContainerRuntimeKind = "remote_ssh"
)

// Valid reports whether r is a recognized ContainerRuntimeKind.
func (r ContainerRuntimeKind) Valid() bool {
	switch r {
	case RuntimeAuto,
		RuntimeDocker,
		RuntimePodman,
		RuntimeKiri,
		RuntimeOrbstack,
		RuntimeColima,
		RuntimeRancher,
		RuntimeAppleContainer,
		RuntimeRemoteSSH:
		return true
	default:
		return false
	}
}

// EgressMode controls outbound network access for an isolated lane.
type EgressMode string

const (
	EgressOpen      EgressMode = "open"
	EgressAllowlist EgressMode = "allowlist"
	EgressDenyAll   EgressMode = "deny_all"
)

// Valid reports whether m is a recognized EgressMode.
func (m EgressMode) Valid() bool {
	switch m {
	case EgressOpen, EgressAllowlist, EgressDenyAll:
		return true
	default:
		return false
	}
}

// EgressPolicy configures outbound network filtering and credential injection.
//
// DenyRawIPs requires an enforcing egress proxy boundary (such as Waylode's
// egress_proxy.rs, which blocks raw IP targets, private/link-local/RFC1918/ULA
// ranges, and cloud metadata SSRF endpoints) or EgressDenyAll, which blocks all
// network traffic at the OS sandbox boundary. OS sandboxes alone cannot inspect
// hostnames or block raw IP dials without a proxy.
type EgressPolicy struct {
	Mode                    EgressMode `json:"mode"`
	AllowedDomains          []string   `json:"allowed_domains,omitempty"`
	DenyRawIPs              bool       `json:"deny_raw_ips"`
	InjectCredentialOrigins []string   `json:"inject_credential_origins,omitempty"`
	// EnforcedByProxy records that a verified enforcing egress proxy (such as
	// Waylode's egress_proxy.rs) mediates traffic for this policy. Excluded from
	// JSON serialization so the wire schema stays compatible with Waylode's
	// protocols/isolation/v1.schema.json (additionalProperties: false).
	EnforcedByProxy bool `json:"-"`
}

// Validate checks that the egress policy is internally consistent and fails
// closed when DenyRawIPs or EgressAllowlist cannot be enforced.
func (p EgressPolicy) Validate() error {
	if !p.Mode.Valid() {
		return fmt.Errorf("sandbox: invalid egress policy mode %q", p.Mode)
	}
	switch p.Mode {
	case EgressDenyAll:
		// All network egress is blocked at the OS sandbox boundary, which
		// satisfies DenyRawIPs without requiring an egress proxy.
		return nil
	case EgressOpen:
		if p.DenyRawIPs {
			return errors.New("sandbox: DenyRawIPs cannot be enforced in open egress mode; use EgressDenyAll or EgressAllowlist with an enforcing egress proxy")
		}
		return nil
	case EgressAllowlist:
		hasDomain := false
		for _, d := range p.AllowedDomains {
			if strings.TrimSpace(d) != "" {
				hasDomain = true
				break
			}
		}
		if !hasDomain {
			return errors.New("sandbox: allowlist egress policy requires at least one allowed domain")
		}
		if !p.EnforcedByProxy {
			if p.DenyRawIPs {
				return errors.New("sandbox: allowlist egress policy with DenyRawIPs requires an enforcing egress proxy boundary (EnforcedByProxy)")
			}
			return errors.New("sandbox: allowlist egress policy requires an enforcing egress proxy boundary (EnforcedByProxy)")
		}
		return nil
	default:
		return fmt.Errorf("sandbox: invalid egress policy mode %q", p.Mode)
	}
}

// ResourceLimits bounds CPU, memory, and PID usage for container lanes.
type ResourceLimits struct {
	MemoryMiB int64   `json:"memory_mib,omitempty"`
	CPUs      float64 `json:"cpus,omitempty"`
	PidsLimit int64   `json:"pids_limit,omitempty"`
}

// IsolationPolicy is the requested isolation configuration for a lane.
type IsolationPolicy struct {
	Posture                IsolationPosture     `json:"posture"`
	Runtime                ContainerRuntimeKind `json:"runtime,omitempty"`
	Egress                 EgressPolicy         `json:"egress"`
	Limits                 ResourceLimits       `json:"limits,omitzero"`
	DenyRead               []string             `json:"deny_read,omitempty"`
	DenyWrite              []string             `json:"deny_write,omitempty"`
	WritableRoots          []string             `json:"writable_roots,omitempty"`
	AllowDevcontainer      bool                 `json:"allow_devcontainer,omitempty"`
	BreakGlassDevcontainer bool                 `json:"break_glass_devcontainer,omitempty"`
}

// DefaultIsolationPolicy returns the canonical default IsolationPolicy matching
// DevCouncil's protocols/isolation/v1.schema.json (`posture: "contained"`).
func DefaultIsolationPolicy() IsolationPolicy {
	return IsolationPolicy{
		Posture: DefaultIsolationPosture,
		Runtime: RuntimeAuto,
		Egress: EgressPolicy{
			Mode:       EgressOpen,
			DenyRawIPs: true,
		},
	}
}

// EffectiveIsolation describes the resolved containment enforced for a run.
type EffectiveIsolation struct {
	Owner          SandboxOwner         `json:"owner"`
	Posture        IsolationPosture     `json:"posture"`
	Runtime        ContainerRuntimeKind `json:"runtime,omitempty"`
	EgressMode     EgressMode           `json:"egress_mode"`
	Limits         ResourceLimits       `json:"limits,omitzero"`
	DegradedReason string               `json:"degraded_reason,omitempty"`
}

// Degraded reports whether effective isolation fell back from or could not
// enforce the requested posture.
func (e EffectiveIsolation) Degraded() bool {
	return e.DegradedReason != ""
}

const (
	// SandboxExecPath is the fixed macOS sandbox-exec path (never resolved via PATH).
	SandboxExecPath = "/usr/bin/sandbox-exec"
	// BwrapPath is the fixed Linux bubblewrap path (never resolved via PATH).
	BwrapPath = "/usr/bin/bwrap"

	maxContainmentWalk = 2_000_000
	maxProfileBytes    = 256 * 1024
	maxGitConfigBytes  = 1024 * 1024
	subtreeProbe       = ".manvi-containment-probe"
)

var (
	// ErrNestedSandbox is returned when a caller attempts to wrap a provider
	// that already owns its own OS sandbox inside Seatbelt or bwrap.
	ErrNestedSandbox = errors.New("sandbox: refusing to nest OS sandbox over provider-owned sandbox")
	// ErrUnsupportedOS is returned on platforms without local OS workspace sandboxing.
	ErrUnsupportedOS = errors.New("sandbox: local OS containment is unsupported on this OS")
	// ErrUnsupportedLinuxAllowlist is returned by BuildBwrapArgs when allowlist
	// egress is requested on Linux bubblewrap, which cannot enforce single-port
	// allowlists without a network-namespace bridge.
	ErrUnsupportedLinuxAllowlist = errors.New("sandbox: linux bubblewrap cannot enforce single-port allowlists without a network-namespace bridge; use EgressDenyAll or Tier 2 container isolation")
)

// CanSpawnChild enforces monotonic containment: a contained parent cannot spawn
// a native child, and a container parent cannot spawn a contained or native child.
func CanSpawnChild(parent, child IsolationPosture) bool {
	rank := func(p IsolationPosture) int {
		switch p {
		case PostureNative:
			return 1
		case PostureContained:
			return 2
		case PostureContainer:
			return 3
		default:
			return 0
		}
	}
	pr, cr := rank(parent), rank(child)
	if pr == 0 || cr == 0 {
		return false
	}
	return cr >= pr
}

// DefaultProtectedHomeRelPaths returns sensitive $HOME-relative paths that
// sandboxed agent processes must not read. macOS Keychain paths are explicitly
// excluded so outer provider auth continues working.
func DefaultProtectedHomeRelPaths() []string {
	return []string{
		".ssh",
		".aws",
		".gnupg",
		".kube",
		".claude-accounts",
		".anthropic-accounts",
		"Library/Application Support/Waylode",
		"Library/Application Support/GitPulse",
		".config/waylode",
		".config/gitpulse",
		".config/gh",
		".netrc",
		".git-credentials",
		".docker/config.json",
		".npmrc",
		".cargo/credentials.toml",
		".pypirc",
		".codex/auth.json",
		".config/gcloud",
	}
}

// ProtectedGitAdminRelPaths returns the git admin paths protected against
// tampering in contained mode.
func ProtectedGitAdminRelPaths() []string {
	return []string{
		".git/hooks",
		".git/config",
		".git/commondir",
		".git/modules",
		"hooks",
		"config",
		"commondir",
		"modules",
	}
}

// SanitizedSandboxEnv returns environ with socket-forwarding / daemon-control
// variables (SSH_AUTH_SOCK, DOCKER_HOST) removed so sandboxed children cannot
// reach host agent sockets even before OS network deny takes effect.
func SanitizedSandboxEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(name, "SSH_AUTH_SOCK") || strings.EqualFold(name, "DOCKER_HOST") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// ProviderHasNativeSandbox reports whether provider owns its own OS sandbox
// (Codex Seatbelt/Landlock, Claude Code Bash sandbox, Antigravity --sandbox).
func ProviderHasNativeSandbox(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "claude", "agy":
		return true
	default:
		return false
	}
}

// ResolveSandboxOwner picks the single containment owner for a provider and posture.
func ResolveSandboxOwner(provider string, posture IsolationPosture, goos string) (SandboxOwner, error) {
	switch posture {
	case PostureNative:
		return OwnerNone, nil
	case PostureContainer:
		if goos == "darwin" {
			return OwnerAppleMicroVM, nil
		}
		return OwnerOCIContainer, nil
	case PostureContained:
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "codex":
			return OwnerProviderCodex, nil
		case "claude":
			return OwnerProviderClaude, nil
		case "agy":
			return OwnerProviderAgy, nil
		default:
			switch goos {
			case "darwin":
				return OwnerWaylodeSeatbelt, nil
			case "linux":
				return OwnerWaylodeBwrap, nil
			default:
				return OwnerNone, fmt.Errorf("%w (%s); use Tier 2 container isolation", ErrUnsupportedOS, goos)
			}
		}
	default:
		return OwnerNone, fmt.Errorf("sandbox: unknown isolation posture %q", posture)
	}
}

// GitBoundary holds resolved git administrative paths for a checkout or subdir.
type GitBoundary struct {
	RepoRoot     string
	GitDir       string
	GitCommonDir string
	HooksPath    string
	IsWorktree   bool
	PointerFile  bool
}

// WorkspaceSpec configures OS-level workspace containment for sandbox-less
// tools and shells.
type WorkspaceSpec struct {
	// Provider, if set to codex/claude/agy, causes WrapCommand to refuse
	// wrapping so OS sandboxes are never nested over provider sandboxes.
	Provider string
	// WorktreeRoot is the lane's writable directory (checkout root or subdir).
	WorktreeRoot string
	// GitRepoRoot is the git toplevel holding .git (resolved automatically when
	// empty so starting inside a subdirectory still protects <repo>/.git).
	GitRepoRoot string
	// TmpDir is the session temporary directory (defaults to os.TempDir()).
	TmpDir string
	// HomeDir overrides os.UserHomeDir() for sensitive $HOME denial rules.
	HomeDir string
	// RepoSecretFiles and RepoSecretDirs hold resolved secret paths under
	// WorktreeRoot. If empty and AutoDiscoverSecrets is true, PrepareWorkspaceSpec
	// populates them using policy.SecretPathPatterns.
	RepoSecretFiles     []string
	RepoSecretDirs      []string
	AutoDiscoverSecrets bool
	// GitDir, GitCommonDir, HooksPath, and GitPointerFile protect hooks,
	// config, commondir, modules, and .git pointer files in standalone repos
	// and linked worktrees. Resolved automatically when empty.
	GitDir         string
	GitCommonDir   string
	HooksPath      string
	GitPointerFile bool
	// EgressMode configures egress handling explicitly (EgressDenyAll,
	// EgressAllowlist, or EgressOpen). When empty, ProxyPort > 0 implies
	// EgressAllowlist and ProxyPort == 0 fails closed to EgressDenyAll
	// regardless of DenyNetwork. Callers must set EgressOpen explicitly to
	// permit unrestricted networking.
	EgressMode EgressMode
	// DenyNetwork disables outbound networking (on Seatbelt via (deny network*),
	// blocking Unix sockets as well; on Linux bwrap via --unshare-net). Setting
	// DenyNetwork alongside EgressOpen is rejected as a conflicting configuration.
	DenyNetwork bool
	// ProxyPort, when > 0 on Seatbelt, limits outbound TCP to localhost:<ProxyPort>.
	// Valid values are 0..65535; EgressAllowlist requires a port in 1..65535.
	ProxyPort int
	// EgressPolicy, when non-nil, is validated against the resolved egress mode
	// and proxy boundary so DenyRawIPs and allowlist rules fail closed when they
	// cannot be enforced.
	EgressPolicy *EgressPolicy
}

// resolveWorkspaceEgress validates and resolves the effective EgressMode for
// spec. It fails closed: an empty EgressMode with ProxyPort == 0 resolves to
// EgressDenyAll regardless of DenyNetwork.
func resolveWorkspaceEgress(spec WorkspaceSpec) (EgressMode, error) {
	if spec.ProxyPort < 0 || spec.ProxyPort > 65535 {
		return "", fmt.Errorf("sandbox: invalid proxy port %d (must be 0..65535)", spec.ProxyPort)
	}

	requested := spec.EgressMode
	if spec.EgressPolicy != nil && spec.EgressPolicy.Mode != "" {
		if requested != "" && requested != spec.EgressPolicy.Mode {
			return "", fmt.Errorf("sandbox: conflicting egress mode %q and egress policy mode %q", requested, spec.EgressPolicy.Mode)
		}
		if requested == "" {
			requested = spec.EgressPolicy.Mode
		}
	}

	var resolved EgressMode
	switch requested {
	case "":
		if spec.ProxyPort > 0 {
			resolved = EgressAllowlist
		} else {
			resolved = EgressDenyAll
		}
	case EgressDenyAll:
		resolved = EgressDenyAll
	case EgressAllowlist:
		if spec.ProxyPort <= 0 {
			return "", errors.New("sandbox: allowlist egress requires a positive proxy port (1..65535)")
		}
		resolved = EgressAllowlist
	case EgressOpen:
		if spec.DenyNetwork {
			return "", errors.New("sandbox: conflicting egress configuration: DenyNetwork cannot be true with EgressOpen")
		}
		resolved = EgressOpen
	default:
		return "", fmt.Errorf("sandbox: unknown egress mode %q", requested)
	}

	if spec.EgressPolicy != nil {
		ep := *spec.EgressPolicy
		if ep.Mode == "" {
			ep.Mode = resolved
		}
		if err := ep.Validate(); err != nil {
			return "", err
		}
	}

	return resolved, nil
}

// PrepareWorkspaceSpec resolves symlinks, git boundary paths (including
// git toplevel and core.hooksPath), and repository secret paths for spec.
func PrepareWorkspaceSpec(ctx context.Context, spec WorkspaceSpec, m policy.Matcher) (WorkspaceSpec, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return WorkspaceSpec{}, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if strings.TrimSpace(spec.WorktreeRoot) == "" {
		return WorkspaceSpec{}, errors.New("sandbox: worktree root is required")
	}
	egressMode, err := resolveWorkspaceEgress(spec)
	if err != nil {
		return WorkspaceSpec{}, err
	}
	spec.EgressMode = egressMode
	realRoot, err := safefile.ResolvePath(spec.WorktreeRoot)
	if err != nil {
		return WorkspaceSpec{}, fmt.Errorf("sandbox: resolving worktree %s: %w", spec.WorktreeRoot, err)
	}
	spec.WorktreeRoot = realRoot

	if spec.TmpDir == "" {
		spec.TmpDir = os.TempDir()
	}
	if spec.TmpDir != "" {
		if realTmp, tErr := safefile.ResolvePath(spec.TmpDir); tErr == nil {
			spec.TmpDir = realTmp
		} else {
			spec.TmpDir = filepath.Clean(spec.TmpDir)
		}
	}

	if spec.HomeDir == "" {
		if h, hErr := os.UserHomeDir(); hErr == nil {
			spec.HomeDir = h
		}
	}
	if spec.HomeDir != "" {
		if realHome, hErr := safefile.ResolvePath(spec.HomeDir); hErr == nil {
			spec.HomeDir = realHome
		} else {
			spec.HomeDir = filepath.Clean(spec.HomeDir)
		}
	}

	if spec.GitDir == "" && spec.GitCommonDir == "" {
		gb, gErr := ResolveGitBoundary(spec.WorktreeRoot, spec.HomeDir)
		if gErr == nil {
			spec.GitRepoRoot = gb.RepoRoot
			spec.GitDir = gb.GitDir
			spec.GitCommonDir = gb.GitCommonDir
			spec.HooksPath = gb.HooksPath
			spec.GitPointerFile = gb.PointerFile
		}
	}
	if spec.GitRepoRoot == "" {
		spec.GitRepoRoot = spec.WorktreeRoot
	}

	if spec.AutoDiscoverSecrets && len(spec.RepoSecretFiles) == 0 && len(spec.RepoSecretDirs) == 0 {
		files, dirs, sErr := FindSecretPaths(ctx, spec.WorktreeRoot, m)
		if sErr != nil {
			return WorkspaceSpec{}, sErr
		}
		spec.RepoSecretFiles = files
		spec.RepoSecretDirs = dirs
	}

	return spec, nil
}

// WrappedCommand holds a sandboxed command's argv along with any inherited
// file descriptors (such as a Linux bwrap --seccomp filter pipe) that must be
// attached to exec.Cmd.ExtraFiles and closed after command execution.
type WrappedCommand struct {
	Argv       []string
	ExtraFiles []*os.File
}

// Close closes any inherited file descriptors attached to w. It is safe to call
// on a nil receiver or more than once.
func (w *WrappedCommand) Close() error {
	if w == nil {
		return nil
	}
	var firstErr error
	for i, f := range w.ExtraFiles {
		if f == nil {
			continue
		}
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		w.ExtraFiles[i] = nil
	}
	w.ExtraFiles = nil
	return firstErr
}

// WrapCommand wraps argv in the host's fallback OS sandbox for workspace-level
// isolation. It fails closed if the host launcher is missing, if the OS is
// unsupported, or if spec.Provider already owns a native sandbox.
func WrapCommand(ctx context.Context, spec WorkspaceSpec, argv []string) ([]string, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	prepared, err := PrepareWorkspaceSpec(ctx, spec, nil)
	if err != nil {
		return nil, err
	}
	return wrapWorkspace(prepared, argv)
}

// WrapExecCommand wraps argv in the host's fallback OS sandbox and returns a
// WrappedCommand carrying any inherited file descriptors (such as Linux bwrap's
// --seccomp filter pipe). Callers must attach ExtraFiles to exec.Cmd.ExtraFiles
// and call Close once the command finishes.
func WrapExecCommand(ctx context.Context, spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	prepared, err := PrepareWorkspaceSpec(ctx, spec, nil)
	if err != nil {
		return nil, err
	}
	return wrapWorkspaceExec(prepared, argv)
}

// WrapWithSeatbelt builds a Seatbelt profile and prepends the fixed
// /usr/bin/sandbox-exec invocation.
func WrapWithSeatbelt(spec WorkspaceSpec, argv []string, lookup func() (string, error)) ([]string, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return nil, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	launcher, err := lookup()
	if err != nil {
		return nil, err
	}
	profile, err := BuildSeatbeltProfile(spec)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, 3+len(argv))
	out = append(out, launcher, "-p", profile)
	out = append(out, argv...)
	return out, nil
}

// WrapWithBwrap builds bubblewrap arguments and prepends the fixed
// /usr/bin/bwrap invocation.
func WrapWithBwrap(spec WorkspaceSpec, argv []string, lookup func() (string, error)) ([]string, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return nil, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	launcher, err := lookup()
	if err != nil {
		return nil, err
	}
	bwrapArgs, err := BuildBwrapArgs(spec)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, 1+len(bwrapArgs)+1+len(argv))
	out = append(out, launcher)
	out = append(out, bwrapArgs...)
	out = append(out, "--")
	out = append(out, argv...)
	return out, nil
}

// WrapWithBwrapExec builds bubblewrap arguments, prepends the fixed
// /usr/bin/bwrap invocation, and attaches a seccomp-bpf filter pipe on fd 3
// (--seccomp 3) whenever network/egress denial is active so AF_UNIX socket
// creation and host Unix socket connections are blocked.
func WrapWithBwrapExec(spec WorkspaceSpec, argv []string, lookup func() (string, error)) (*WrappedCommand, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return nil, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	launcher, err := lookup()
	if err != nil {
		return nil, err
	}
	seccompFD := -1
	var extraFiles []*os.File
	if bwrapDeniesNetwork(spec) {
		seccompFile, sErr := newDenyUnixSocketSeccompPipe(runtime.GOARCH)
		if sErr != nil {
			return nil, sErr
		}
		seccompFD = bwrapSeccompChildFD
		extraFiles = []*os.File{seccompFile}
	}
	bwrapArgs, err := buildBwrapArgs(spec, seccompFD)
	if err != nil {
		for _, f := range extraFiles {
			_ = f.Close()
		}
		return nil, err
	}
	out := make([]string, 0, 1+len(bwrapArgs)+1+len(argv))
	out = append(out, launcher)
	out = append(out, bwrapArgs...)
	out = append(out, "--")
	out = append(out, argv...)
	return &WrappedCommand{
		Argv:       out,
		ExtraFiles: extraFiles,
	}, nil
}

// BuildSeatbeltProfile renders a macOS SBPL profile that:
//   - Restricts writes to WorktreeRoot + TmpDir (+ /dev/null, /dev/zero, /dev/tty, /dev/fd)
//   - Denies reads of sensitive $HOME paths and repository secrets (without blocking Keychain)
//   - Denies writes, unlinks, links, and clones of .git/hooks|config|commondir|modules,
//     configured core.hooksPath, worktrees/*/config.worktree, and .git pointer files
//   - Optionally restricts network to localhost:<ProxyPort> or denies network completely (incl. Unix sockets)
func BuildSeatbeltProfile(spec WorkspaceSpec) (string, error) {
	if spec.WorktreeRoot == "" {
		return "", errors.New("sandbox: worktree root is required for seatbelt profile")
	}
	egressMode, err := resolveWorkspaceEgress(spec)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")

	// Restrict all filesystem writes, then re-allow worktree + session tmpdir + stdio devices.
	b.WriteString("(deny file-write* (subpath \"/\"))\n")

	writable := []string{spec.WorktreeRoot}
	if spec.TmpDir != "" {
		writable = append(writable, spec.TmpDir)
	}
	writable = dedupeSorted(writable)
	b.WriteString("(allow file-write*\n")
	for _, p := range writable {
		q, err := sbplString(p)
		if err != nil {
			return "", err
		}
		b.WriteString("  (subpath " + q + ")\n")
	}
	for _, devLiteral := range []string{"/dev/null", "/dev/zero", "/dev/tty", "/dev/dtracehelper"} {
		b.WriteString("  (literal " + `"` + devLiteral + `"` + ")\n")
	}
	b.WriteString("  (subpath \"/dev/fd\"))\n")

	// Deny reads on sensitive $HOME paths (Keychain explicitly excluded).
	homeDenyDirs := protectedHomePaths(spec.HomeDir)
	if len(homeDenyDirs) > 0 {
		if err := writeSBPLRule(&b, "file-read* file-write* file-link file-clone", nil, homeDenyDirs); err != nil {
			return "", err
		}
	}

	// Deny reads/writes/links/clones on repo secrets, plus unlink/clone on ancestors.
	if len(spec.RepoSecretFiles)+len(spec.RepoSecretDirs) > 0 {
		if err := writeSBPLRule(&b, "file-read* file-write* file-link file-clone", spec.RepoSecretFiles, spec.RepoSecretDirs); err != nil {
			return "", err
		}
		ancestors := ancestorDirs(spec.RepoSecretFiles, spec.RepoSecretDirs)
		if len(ancestors) > 0 {
			if err := writeSBPLRule(&b, "file-write-unlink file-clone", ancestors, nil); err != nil {
				return "", err
			}
		}
	}

	// Deny writes/unlinks/links/clones on git administrative dirs, config files,
	// core.hooksPath, modules, commondir, and .git pointer files, plus unlink/clone
	// on all ancestor directories.
	gitProtectedDirs, gitProtectedFiles := protectedGitPaths(spec)
	if len(gitProtectedDirs)+len(gitProtectedFiles) > 0 {
		if err := writeSBPLRule(&b, "file-write* file-write-unlink file-link file-clone", gitProtectedFiles, gitProtectedDirs); err != nil {
			return "", err
		}
		gitAncestors := ancestorDirs(gitProtectedFiles, gitProtectedDirs)
		if len(gitAncestors) > 0 {
			if err := writeSBPLRule(&b, "file-write-unlink file-clone", gitAncestors, nil); err != nil {
				return "", err
			}
		}
	}

	// Network restriction: (deny network*) blocks TCP/UDP and Unix domain sockets
	// (e.g. docker.sock, SSH_AUTH_SOCK) under both EgressDenyAll and EgressAllowlist.
	switch egressMode {
	case EgressDenyAll:
		b.WriteString("(deny network*)\n")
	case EgressAllowlist:
		b.WriteString("(deny network*)\n")
		b.WriteString("(allow network-outbound (remote ip " + `"localhost:` + strconv.Itoa(spec.ProxyPort) + `"` + "))\n")
	case EgressOpen:
		// Open egress requested explicitly; leave networking unrestricted.
	default:
		return "", fmt.Errorf("sandbox: unknown egress mode %q", egressMode)
	}

	if b.Len() > maxProfileBytes {
		return "", fmt.Errorf("sandbox: seatbelt profile size %d exceeds %d byte bound", b.Len(), maxProfileBytes)
	}
	return b.String(), nil
}

// isSharedHostTmpDir reports whether tmpDir is empty or refers to the shared
// host temporary directory (/tmp or os.TempDir()), which must be isolated via a
// private --tmpfs /tmp inside bwrap rather than bind-mounted from the host.
func isSharedHostTmpDir(tmpDir string) bool {
	if tmpDir == "" {
		return true
	}
	cleaned := filepath.Clean(tmpDir)
	if cleaned == "/tmp" {
		return true
	}
	if hostTmp := os.TempDir(); hostTmp != "" {
		if cleaned == filepath.Clean(hostTmp) {
			return true
		}
		if realHostTmp, err := filepath.EvalSymlinks(hostTmp); err == nil && cleaned == filepath.Clean(realHostTmp) {
			return true
		}
	}
	return false
}

// bwrapDeniesNetwork reports whether bwrap should isolate the network namespace
// and block AF_UNIX sockets for spec.
// It follows the same fail-closed resolution as buildBwrapArgs, so the seccomp
// filter is attached exactly when --unshare-net is emitted.
func bwrapDeniesNetwork(spec WorkspaceSpec) bool {
	mode, err := resolveWorkspaceEgress(spec)
	return err == nil && mode == EgressDenyAll
}

// BuildBwrapArgs builds Linux bubblewrap argv flags (before "-- <cmd>") for
// workspace containment. Nonexistent paths and symlinked runtime socket
// directories are omitted from --tmpfs / --ro-bind overlays because bwrap
// aborts launch on invalid mount targets.
func BuildBwrapArgs(spec WorkspaceSpec) ([]string, error) {
	return buildBwrapArgs(spec, -1)
}

func buildBwrapArgs(spec WorkspaceSpec, seccompFD int) ([]string, error) {
	if spec.WorktreeRoot == "" {
		return nil, errors.New("sandbox: worktree root is required for bwrap")
	}
	egressMode, err := resolveWorkspaceEgress(spec)
	if err != nil {
		isAllowlistRequested := spec.EgressMode == EgressAllowlist ||
			(spec.EgressMode == "" && spec.EgressPolicy != nil && spec.EgressPolicy.Mode == EgressAllowlist)
		if isAllowlistRequested && spec.ProxyPort == 0 {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedLinuxAllowlist, err)
		}
		return nil, err
	}
	if egressMode == EgressAllowlist {
		return nil, ErrUnsupportedLinuxAllowlist
	}
	args := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--tmpfs", "/tmp",
	}
	// Overlay host runtime socket directories (e.g. /run/docker.sock,
	// /var/run/docker.sock) with empty tmpfs mounts when they exist as real
	// directories (skipping missing paths and symlinks such as /var/run -> /run).
	for _, runDir := range []string{"/run", "/var/run"} {
		if info, err := os.Lstat(runDir); err == nil && info.IsDir() {
			args = append(args, "--tmpfs", runDir)
		}
	}
	args = append(args, "--bind", spec.WorktreeRoot, spec.WorktreeRoot)
	// Only bind-mount TmpDir when the caller supplies a dedicated per-session
	// directory distinct from the shared host /tmp directory.
	if !isSharedHostTmpDir(spec.TmpDir) && spec.TmpDir != spec.WorktreeRoot {
		args = append(args, "--bind", spec.TmpDir, spec.TmpDir)
	}

	// Mask existing sensitive $HOME directories (--tmpfs) and files (--ro-bind /dev/null).
	for _, hpath := range protectedHomePaths(spec.HomeDir) {
		info, err := os.Lstat(hpath)
		if err != nil {
			continue
		}
		if info.IsDir() {
			args = append(args, "--tmpfs", hpath)
		} else {
			args = append(args, "--ro-bind", "/dev/null", hpath)
		}
	}

	// Hide existing repository secret directories and secret files.
	for _, sdir := range dedupeSorted(spec.RepoSecretDirs) {
		if info, err := os.Lstat(sdir); err == nil && info.IsDir() {
			args = append(args, "--tmpfs", sdir, "--remount-ro", sdir)
		}
	}
	for _, sfile := range dedupeSorted(spec.RepoSecretFiles) {
		if info, err := os.Lstat(sfile); err == nil && !info.IsDir() {
			args = append(args, "--ro-bind", "/dev/null", sfile)
		}
	}

	// Overlay existing git hooks, modules, core.hooksPath, config files, and .git pointer file.
	gitProtectedDirs, gitProtectedFiles := protectedGitPaths(spec)
	repoDotGit := ""
	if repoRoot := gitRepoRootOf(spec); repoRoot != "" {
		repoDotGit = filepath.Join(repoRoot, ".git")
	}
	for _, hdir := range gitProtectedDirs {
		if info, err := os.Lstat(hdir); err == nil && info.IsDir() {
			args = append(args, "--tmpfs", hdir, "--remount-ro", hdir)
		}
	}
	for _, cfgFile := range gitProtectedFiles {
		info, err := os.Lstat(cfgFile)
		if err != nil || info.IsDir() {
			continue
		}
		if spec.GitPointerFile && cfgFile == repoDotGit {
			// Preserve readable gitdir: content while making the pointer file read-only.
			args = append(args, "--ro-bind", cfgFile, cfgFile)
		} else {
			args = append(args, "--ro-bind", "/dev/null", cfgFile)
		}
	}

	switch egressMode {
	case EgressDenyAll:
		args = append(args, "--unshare-net")
		if seccompFD >= 0 {
			args = append(args, "--seccomp", strconv.Itoa(seccompFD))
		}
	case EgressOpen:
		// Open egress requested explicitly; share host network namespace.
	default:
		return nil, fmt.Errorf("sandbox: unknown egress mode %q", egressMode)
	}
	args = append(args, "--unshare-pid", "--unshare-ipc", "--new-session", "--die-with-parent")
	return args, nil
}

// FindSecretPaths enumerates repository paths matching policy.SecretPathPatterns.
func FindSecretPaths(ctx context.Context, root string, m policy.Matcher) (files, dirs []string, err error) {
	if m == nil {
		m = policy.GoMatcher
	}
	realRoot, err := safefile.ResolvePath(root)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving %s: %w", root, err)
	}
	rootHandle, err := os.OpenRoot(realRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("opening %s: %w", root, err)
	}
	defer rootHandle.Close()

	fileSet, dirSet := map[string]bool{}, map[string]bool{}
	matches := func(rel string) (bool, error) { return m.MatchAnyFold(policy.SecretPathPatterns, rel) }
	deny := func(realPath string, isDir bool) {
		if isDir {
			dirSet[realPath] = true
		} else {
			fileSet[realPath] = true
		}
	}

	seen := 1 // counts the root directory itself, matching filepath.WalkDir
	if seen > maxContainmentWalk {
		return nil, nil, fmt.Errorf("enumerating secret files under %s: more than %d entries under %s", root, maxContainmentWalk, realRoot)
	}
	var walk func(dir *os.Root, relPrefix, absPrefix string) error
	walk = func(dir *os.Root, relPrefix, absPrefix string) error {
		f, openErr := dir.Open(".")
		if openErr != nil {
			return fmt.Errorf("walking %s: %w", absPrefix, openErr)
		}
		ents, readErr := f.ReadDir(-1)
		_ = f.Close()
		if readErr != nil {
			return fmt.Errorf("walking %s: %w", absPrefix, readErr)
		}
		sort.Slice(ents, func(i, j int) bool {
			return ents[i].Name() < ents[j].Name()
		})
		for _, d := range ents {
			if seen++; seen > maxContainmentWalk {
				return fmt.Errorf("more than %d entries under %s", maxContainmentWalk, realRoot)
			}
			if seen%1024 == 0 {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
			}
			name := d.Name()
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}
			fullPath := filepath.Join(absPrefix, name)
			switch {
			case safefile.IsReparseDirEntry(d):
				fileHit, mErr := matches(rel)
				if mErr != nil {
					return mErr
				}
				dirHit := false
				if !fileHit {
					dirHit, mErr = matches(rel + "/" + subtreeProbe)
					if mErr != nil {
						return mErr
					}
				}
				if !fileHit && !dirHit {
					continue
				}
				target, lErr := safefile.ResolvePath(fullPath)
				if lErr != nil {
					deny(fullPath, false)
					continue // dangling link or unreadable reparse point is denied by name
				}
				info, sErr := os.Stat(target)
				if sErr != nil {
					return sErr
				}
				// A link matched only by the directory probe names a secret
				// directory; a link to a regular file there is not one.
				if !fileHit && !info.IsDir() {
					continue
				}
				deny(target, info.IsDir())
			case d.IsDir():
				if rel == ".git/objects" {
					continue
				}
				hit, mErr := matches(rel + "/" + subtreeProbe)
				if mErr != nil {
					return mErr
				}
				if hit {
					deny(fullPath, true)
					continue
				}
				child, cErr := dir.OpenRoot(name)
				if cErr != nil {
					return fmt.Errorf("walking %s: %w", fullPath, cErr)
				}
				wErr := walk(child, rel, fullPath)
				_ = child.Close()
				if wErr != nil {
					return wErr
				}
			default:
				hit, mErr := matches(rel)
				if mErr != nil {
					return mErr
				}
				if hit {
					deny(fullPath, false)
				}
			}
		}
		return nil
	}
	if walkErr := walk(rootHandle, "", realRoot); walkErr != nil {
		return nil, nil, fmt.Errorf("enumerating secret files under %s: %w", root, walkErr)
	}
	return sortedMapKeys(fileSet), sortedMapKeys(dirSet), nil
}

// ResolveGitBoundary walks upward from startDir to find the git toplevel and
// resolves the git dir, git common dir, pointer-file flag, and core.hooksPath.
func ResolveGitBoundary(startDir, homeDir string) (GitBoundary, error) {
	realStart, err := safefile.ResolvePath(startDir)
	if err != nil {
		return GitBoundary{}, err
	}
	repoRoot, dotGit, info, err := findGitEntryUpward(realStart)
	if err != nil {
		return GitBoundary{}, err
	}
	gb := GitBoundary{RepoRoot: repoRoot}
	if info.IsDir() && !safefile.IsReparsePoint(info) {
		gb.GitDir = dotGit
		gb.GitCommonDir = dotGit
	} else {
		if safefile.IsReparsePoint(info) || !info.Mode().IsRegular() || info.Size() > 4096 {
			return GitBoundary{}, errors.New("sandbox: invalid .git pointer file")
		}
		raw, rErr := readBoundedRegular(dotGit, 4096)
		if rErr != nil {
			return GitBoundary{}, rErr
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
		rawDir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
		if !ok {
			return GitBoundary{}, errors.New("sandbox: .git file missing gitdir prefix")
		}
		gdir := strings.TrimSpace(rawDir)
		if gdir == "" {
			return GitBoundary{}, errors.New("sandbox: empty gitdir in .git file")
		}
		if !filepath.IsAbs(gdir) {
			gdir = filepath.Join(repoRoot, gdir)
		}
		gdir = filepath.Clean(gdir)
		if resolved, sErr := safefile.ResolvePath(gdir); sErr == nil {
			gdir = resolved
		}
		common := gdir
		if cRaw, cErr := readBoundedRegular(filepath.Join(gdir, "commondir"), 4096); cErr == nil {
			if rel := strings.TrimSpace(string(cRaw)); rel != "" {
				if filepath.IsAbs(rel) {
					common = filepath.Clean(rel)
				} else {
					common = filepath.Clean(filepath.Join(gdir, rel))
				}
				if resolved, sErr := safefile.ResolvePath(common); sErr == nil {
					common = resolved
				}
			}
		}
		gb.GitDir = gdir
		gb.GitCommonDir = common
		gb.IsWorktree = true
		gb.PointerFile = true
	}

	gb.HooksPath = resolveCoreHooksPath(gb, homeDir)
	return gb, nil
}

// ResolveGitPaths preserves the compact signature for callers inspecting
// gitDir, gitCommonDir, and isWorktree.
func ResolveGitPaths(worktreeRoot string) (gitDir, gitCommonDir string, isWorktree bool, err error) {
	gb, err := ResolveGitBoundary(worktreeRoot, "")
	if err != nil {
		return "", "", false, err
	}
	return gb.GitDir, gb.GitCommonDir, gb.IsWorktree, nil
}

func findGitEntryUpward(start string) (repoRoot, dotGit string, info os.FileInfo, err error) {
	for dir := filepath.Clean(start); ; {
		candidate := filepath.Join(dir, ".git")
		if st, sErr := os.Lstat(candidate); sErr == nil {
			return dir, candidate, st, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", nil, os.ErrNotExist
		}
		dir = parent
	}
}

func resolveCoreHooksPath(gb GitBoundary, homeDir string) string {
	var candidates []string
	if homeDir != "" {
		candidates = append(candidates, filepath.Join(homeDir, ".gitconfig"))
	}
	if gb.GitCommonDir != "" {
		candidates = append(candidates, filepath.Join(gb.GitCommonDir, "config"))
	}
	if gb.GitDir != "" && gb.GitDir != gb.GitCommonDir {
		candidates = append(candidates,
			filepath.Join(gb.GitDir, "config"),
			filepath.Join(gb.GitDir, "config.worktree"),
		)
	}
	if gb.GitCommonDir != "" {
		candidates = append(candidates, filepath.Join(gb.GitCommonDir, "config.worktree"))
	}

	var hooksVal string
	for _, cfgPath := range candidates {
		if v, ok := parseCoreHooksPathFromConfig(cfgPath); ok {
			hooksVal = v
		}
	}
	if hooksVal == "" {
		return ""
	}
	if hooksVal == "~" && homeDir != "" {
		hooksVal = homeDir
	} else if rest, ok := strings.CutPrefix(hooksVal, "~/"); ok && homeDir != "" {
		hooksVal = filepath.Join(homeDir, rest)
	}
	if !filepath.IsAbs(hooksVal) {
		hooksVal = filepath.Join(gb.RepoRoot, hooksVal)
	}
	hooksVal = filepath.Clean(hooksVal)
	if resolved, err := safefile.ResolvePath(hooksVal); err == nil {
		return resolved
	}
	return hooksVal
}

func parseCoreHooksPathFromConfig(cfgPath string) (string, bool) {
	info, err := os.Lstat(cfgPath)
	if err != nil || safefile.IsReparsePoint(info) || !info.Mode().IsRegular() {
		return "", false
	}
	raw, err := readBoundedRegular(cfgPath, maxGitConfigBytes)
	if err != nil {
		return "", false
	}
	section := ""
	var found string
	var ok bool
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") {
			if end := strings.IndexByte(trimmed, ']'); end > 0 {
				section = strings.ToLower(strings.TrimSpace(trimmed[1:end]))
			}
			continue
		}
		if section != "core" {
			continue
		}
		key, val, hasEq := strings.Cut(trimmed, "=")
		if !hasEq || !strings.EqualFold(strings.TrimSpace(key), "hookspath") {
			continue
		}
		val = stripGitConfigComment(strings.TrimSpace(val))
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if val != "" {
			found = val
			ok = true
		}
	}
	return found, ok
}

func stripGitConfigComment(val string) string {
	inQuote := byte(0)
	escaped := false
	for i := 0; i < len(val); i++ {
		c := val[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		if c == '#' || c == ';' {
			return val[:i]
		}
	}
	return val
}

func readBoundedRegular(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- resolved worktree git metadata path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("file exceeds size bound")
	}
	return raw, nil
}

func protectedHomePaths(home string) []string {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	rels := DefaultProtectedHomeRelPaths()
	out := make([]string, 0, len(rels))
	for _, rel := range rels {
		out = append(out, filepath.Join(home, filepath.FromSlash(rel)))
	}
	return dedupeSorted(out)
}

func gitRepoRootOf(spec WorkspaceSpec) string {
	if spec.GitRepoRoot != "" {
		return spec.GitRepoRoot
	}
	return spec.WorktreeRoot
}

func protectedGitPaths(spec WorkspaceSpec) (dirs, files []string) {
	addGitRoot := func(dir string) {
		if dir == "" {
			return
		}
		dirs = append(dirs,
			filepath.Join(dir, "hooks"),
			filepath.Join(dir, "modules"),
		)
		files = append(files,
			filepath.Join(dir, "config"),
			filepath.Join(dir, "commondir"),
			filepath.Join(dir, "config.worktree"),
		)
		if entries, err := os.ReadDir(filepath.Join(dir, "worktrees")); err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					files = append(files, filepath.Join(dir, "worktrees", ent.Name(), "config.worktree"))
				}
			}
		}
	}
	if repoRoot := gitRepoRootOf(spec); repoRoot != "" {
		dotGit := filepath.Join(repoRoot, ".git")
		if spec.GitPointerFile {
			files = append(files, dotGit)
		} else {
			if st, err := os.Lstat(dotGit); err == nil && !st.IsDir() {
				files = append(files, dotGit)
			}
		}
		addGitRoot(dotGit)
	}
	if spec.GitDir != "" {
		addGitRoot(spec.GitDir)
	}
	if spec.GitCommonDir != "" {
		addGitRoot(spec.GitCommonDir)
	}
	if spec.HooksPath != "" {
		dirs = append(dirs, spec.HooksPath)
	}
	return dedupeSorted(dirs), dedupeSorted(files)
}

func ancestorDirs(files, dirs []string) []string {
	set := map[string]bool{}
	for _, p := range append(slices.Clone(files), dirs...) {
		for dir := filepath.Dir(p); dir != "/" && dir != "." && !set[dir]; dir = filepath.Dir(dir) {
			set[dir] = true
		}
	}
	return sortedMapKeys(set)
}

func writeSBPLRule(b *strings.Builder, operations string, literals, subpaths []string) error {
	if len(literals)+len(subpaths) == 0 {
		return nil
	}
	b.WriteString("(deny " + operations)
	for _, p := range dedupeSorted(literals) {
		q, err := sbplString(p)
		if err != nil {
			return err
		}
		b.WriteString("\n  (literal " + q + ")")
	}
	for _, p := range dedupeSorted(subpaths) {
		q, err := sbplString(p)
		if err != nil {
			return err
		}
		b.WriteString("\n  (subpath " + q + ")")
	}
	b.WriteString(")\n")
	return nil
}

func sbplString(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("sandbox: path %q is not valid UTF-8", s)
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			return "", fmt.Errorf("sandbox: path %q contains control character", s)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	set := make(map[string]bool, len(in))
	for _, item := range in {
		if item != "" {
			set[item] = true
		}
	}
	return sortedMapKeys(set)
}

func sortedMapKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
