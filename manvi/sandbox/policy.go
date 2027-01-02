// Package sandbox implements Tier 1 workspace containment (provider-native
// sandbox settings generation and fallback OS sandboxing via macOS Seatbelt or
// Linux bubblewrap) plus the shared isolation policy types.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/fnmatch"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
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

// SecretDiscoveryMode controls how sandbox entrypoints populate repository
// secret paths. The zero value (SecretDiscoveryMerge) fails closed by running
// automatic secret discovery and merging discovered paths with any explicit
// RepoSecretFiles and RepoSecretDirs entries.
type SecretDiscoveryMode string

const (
	// SecretDiscoveryMerge is the fail-closed default (zero value): run
	// automatic secret discovery and merge discovered paths with any explicit
	// RepoSecretFiles and RepoSecretDirs entries.
	SecretDiscoveryMerge SecretDiscoveryMode = ""
	// SecretDiscoveryExplicitOnly disables automatic filesystem walking and
	// enforces only caller-supplied RepoSecretFiles and RepoSecretDirs.
	SecretDiscoveryExplicitOnly SecretDiscoveryMode = "explicit_only"
)

// Valid reports whether m is a recognized SecretDiscoveryMode.
func (m SecretDiscoveryMode) Valid() bool {
	switch m {
	case SecretDiscoveryMerge, SecretDiscoveryExplicitOnly:
		return true
	default:
		return false
	}
}

// Validate returns an error if m is not a recognized SecretDiscoveryMode.
func (m SecretDiscoveryMode) Validate() error {
	if !m.Valid() {
		return fmt.Errorf("sandbox: invalid secret discovery mode %q", m)
	}
	return nil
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
	// PastaPath is the fixed Linux pasta (passt) path for unprivileged
	// user-space network-namespace proxy forwarding (never resolved via PATH).
	PastaPath = "/usr/bin/pasta"

	maxContainmentWalk = 2_000_000
	maxProfileBytes    = 256 * 1024
	maxGitConfigBytes  = 1024 * 1024
	subtreeProbe       = ".manvi-containment-probe"
	fnmatchMaxUnits    = 16384
)

var (
	// ErrNestedSandbox is returned when a caller attempts to wrap a provider
	// that already owns its own OS sandbox inside Seatbelt or bwrap.
	ErrNestedSandbox = errors.New("sandbox: refusing to nest OS sandbox over provider-owned sandbox")
	// ErrUnsupportedOS is returned on platforms without local OS workspace sandboxing.
	ErrUnsupportedOS = errors.New("sandbox: local OS containment is unsupported on this OS")

	// containmentWalkLimit is the active entry bound for FindSecretPaths.
	// It equals maxContainmentWalk in production and may be overridden in tests.
	containmentWalkLimit = maxContainmentWalk
	// ErrUnsupportedLinuxAllowlist is returned when allowlist egress is
	// requested on Linux bubblewrap without a valid host proxy TCP port.
	ErrUnsupportedLinuxAllowlist = errors.New("sandbox: linux bubblewrap allowlist egress requires a positive proxy port (1..65535); use EgressDenyAll or Tier 2 container isolation")

	// TrustedLinuxSandboxDirs lists the fixed, non-writable directories searched
	// in order for Linux sandbox launcher binaries (bwrap, pasta). Ambient PATH
	// is never consulted.
	TrustedLinuxSandboxDirs = []string{
		"/usr/bin",
		"/bin",
		"/usr/local/bin",
		"/run/current-system/sw/bin",
	}

	// pastaLookup resolves the Linux pasta binary from an explicit operator
	// override or TrustedLinuxSandboxDirs (never ambient PATH). Replaced only in tests.
	pastaLookup = func() (string, error) {
		path, err := ResolveTrustedSandboxBinary("pasta", configuredPastaPath(), TrustedLinuxSandboxDirs)
		if err != nil {
			return "", fmt.Errorf("%w (install the passt package for Linux allowlist egress)", err)
		}
		return path, nil
	}
)

const (
	// BwrapPathEnv is the explicit operator-configured path override for bwrap.
	BwrapPathEnv = "MANVI_BWRAP_PATH"
	// PastaPathEnv is the explicit operator-configured path override for pasta.
	PastaPathEnv = "MANVI_PASTA_PATH"
	// WaylodeBwrapPathEnv is the Waylode-prefixed operator override for bwrap.
	WaylodeBwrapPathEnv = "WAYLODE_BWRAP_PATH"
	// WaylodePastaPathEnv is the Waylode-prefixed operator override for pasta.
	WaylodePastaPathEnv = "WAYLODE_PASTA_PATH"
)

func configuredBwrapPath() string {
	if v := strings.TrimSpace(os.Getenv(BwrapPathEnv)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(WaylodeBwrapPathEnv))
}

func configuredPastaPath() string {
	if v := strings.TrimSpace(os.Getenv(PastaPathEnv)); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(WaylodePastaPathEnv))
}

// validateTrustedBinary verifies that path is an absolute, existing regular
// file that is executable and not writable by group or others.
func validateTrustedBinary(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("sandbox: %s must be an absolute path", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("sandbox: %s is missing: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("sandbox: %s is a directory, not an executable file", path)
	}
	mode := info.Mode().Perm()
	if mode&0o111 == 0 {
		return fmt.Errorf("sandbox: %s is not an executable file", path)
	}
	if mode&0o022 != 0 {
		return fmt.Errorf("sandbox: %s is writable by group or others (mode %04o)", path, mode)
	}
	return nil
}

// ResolveTrustedSandboxBinary locates name by checking configuredPath first
// (failing closed if configuredPath is set but invalid), then searching
// searchDirs in order. Ambient PATH is never consulted.
func ResolveTrustedSandboxBinary(name, configuredPath string, searchDirs []string) (string, error) {
	if configured := strings.TrimSpace(configuredPath); configured != "" {
		if err := validateTrustedBinary(configured); err != nil {
			return "", err
		}
		return configured, nil
	}
	var lastReject error
	for _, dir := range searchDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		err := validateTrustedBinary(candidate)
		if err == nil {
			return candidate, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			lastReject = err
		}
	}
	if lastReject != nil {
		return "", lastReject
	}
	return "", fmt.Errorf("sandbox: %s not found in trusted directories (%s)", name, strings.Join(searchDirs, ", "))
}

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
		".docker",
		".colima",
		".orbstack",
		".rd",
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
// variables (SSH_AUTH_SOCK, DOCKER_HOST) and ephemeral credential broker
// handoff variables (MANVI_CRED_BROKER_*, WAYLODE_CRED_BROKER_*) removed so
// sandboxed children cannot reach host agent or credential broker sockets even
// before OS network deny takes effect.
func SanitizedSandboxEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if isSanitizedSandboxEnvVar(name) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isSanitizedSandboxEnvVar(name string) bool {
	switch {
	case strings.EqualFold(name, "SSH_AUTH_SOCK"),
		strings.EqualFold(name, "DOCKER_HOST"),
		strings.EqualFold(name, "MANVI_CRED_BROKER_SOCKET"),
		strings.EqualFold(name, "MANVI_CRED_BROKER_FD"),
		strings.EqualFold(name, "MANVI_CRED_BROKER_TOKEN"),
		strings.EqualFold(name, "WAYLODE_CRED_BROKER_SOCKET"),
		strings.EqualFold(name, "WAYLODE_CRED_BROKER_FD"),
		strings.EqualFold(name, "WAYLODE_CRED_BROKER_TOKEN"):
		return true
	default:
		return false
	}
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

// PrivateCopyAside is where the i-th Aside directory appears. Its place in the
// checkout is kept, because Node looks for node_modules in every parent.
func (c *PrivateCopy) PrivateCopyAside(i int) string {
	return filepath.Join("/tmp/manvi-aside", filepath.FromSlash(c.Aside[i]))
}

// shownAt is where a path under WorktreeRoot appears inside the sandbox, so that
// a mask lands on what the command can read.
func (c *PrivateCopy) shownAt(worktreeRoot, p string) string {
	if c == nil {
		return p
	}
	for i, rel := range c.Aside {
		if rest, ok := strings.CutPrefix(p, filepath.Join(worktreeRoot, filepath.FromSlash(rel))+string(filepath.Separator)); ok {
			return filepath.Join(c.PrivateCopyAside(i), rest)
		}
	}
	return p
}

// PrivateCopy describes what stands in for WorktreeRoot inside the sandbox.
type PrivateCopy struct {
	// Keep lists slash-separated paths under WorktreeRoot that stay in place,
	// read-only: dependencies and git metadata too large to copy.
	Keep []string
	// Aside lists directories under WorktreeRoot shown read-only at
	// PrivateCopyAside(i) instead, for a tool that must be able to add entries
	// to the directory itself.
	Aside []string
	// Hide lists absolute directories the command must not see at all, such as
	// the place the copied files come from.
	Hide []string
}

// WorkspaceSpec configures OS-level workspace containment for sandbox-less
// tools and shells.
type WorkspaceSpec struct {
	// Provider, if set to codex/claude/agy, causes WrapCommand to refuse
	// wrapping so OS sandboxes are never nested over provider sandboxes.
	Provider string
	// WorktreeRoot is the lane's writable directory (checkout root or subdir).
	WorktreeRoot string
	// ReadOnly, when true, denies writes to WorktreeRoot and WritableRoots
	// (only session TmpDir and stdio devices remain writable).
	ReadOnly bool
	// PrivateCopy, with ReadOnly under bwrap, hides WorktreeRoot behind an empty
	// in-memory directory for the command to fill and write to. The host's
	// WorktreeRoot stays out of reach. Other backends ignore it.
	PrivateCopy *PrivateCopy
	// WritableRoots lists additional directories permitted for writes when
	// ReadOnly is false.
	WritableRoots []string
	// DenyRead lists additional files or directories denied for read (and
	// write/link/clone) access inside the workspace sandbox. Relative paths
	// resolve against WorktreeRoot.
	DenyRead []string
	// DenyWrite lists additional files or directories denied for write (and
	// unlink/link/clone) access inside the workspace sandbox. Relative paths
	// resolve against WorktreeRoot.
	DenyWrite []string
	// GitRepoRoot is the git toplevel holding .git (resolved automatically when
	// empty so starting inside a subdirectory still protects <repo>/.git).
	GitRepoRoot string
	// TmpDir is the session temporary directory (defaults to os.TempDir()).
	TmpDir string
	// HomeDir overrides os.UserHomeDir() for sensitive $HOME denial rules.
	HomeDir string
	// RepoSecretFiles and RepoSecretDirs hold resolved secret paths under
	// WorktreeRoot (or WritableRoots). When SecretDiscoveryMode is
	// SecretDiscoveryMerge (the zero value), PrepareWorkspaceSpec discovers
	// workspace secrets using policy.SecretPathPatterns and merges them with
	// any explicit entries.
	RepoSecretFiles     []string
	RepoSecretDirs      []string
	SecretDiscoveryMode SecretDiscoveryMode
	// SecretWalk optionally configures secret-path discovery when
	// SecretDiscoveryMode is SecretDiscoveryMerge. The zero value preserves
	// default pruning.
	SecretWalk SecretWalkOptions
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
	// ProxyPort, when > 0, limits outbound TCP to localhost:<ProxyPort> (on
	// macOS Seatbelt via SBPL; on Linux bwrap via an unprivileged pasta
	// network-namespace transport forwarding only ProxyPort). Valid values are
	// 0..65535; EgressAllowlist requires a port in 1..65535.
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
	realRoot, err := filepath.EvalSymlinks(spec.WorktreeRoot)
	if err != nil {
		return WorkspaceSpec{}, fmt.Errorf("sandbox: resolving worktree %s: %w", spec.WorktreeRoot, err)
	}
	spec.WorktreeRoot = realRoot

	if len(spec.WritableRoots) > 0 {
		resolvedRoots := make([]string, 0, len(spec.WritableRoots))
		for _, r := range spec.WritableRoots {
			trimmed := strings.TrimSpace(r)
			if trimmed == "" {
				continue
			}
			if realR, rErr := filepath.EvalSymlinks(trimmed); rErr == nil {
				resolvedRoots = append(resolvedRoots, realR)
			} else {
				resolvedRoots = append(resolvedRoots, filepath.Clean(trimmed))
			}
		}
		spec.WritableRoots = dedupeSorted(resolvedRoots)
	}

	if spec.TmpDir == "" {
		spec.TmpDir = os.TempDir()
	}
	if spec.TmpDir != "" {
		if realTmp, tErr := filepath.EvalSymlinks(spec.TmpDir); tErr == nil {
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
		if realHome, hErr := filepath.EvalSymlinks(spec.HomeDir); hErr == nil {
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

	if err := spec.SecretDiscoveryMode.Validate(); err != nil {
		return WorkspaceSpec{}, err
	}
	if spec.SecretDiscoveryMode == SecretDiscoveryMerge {
		files, dirs, sErr := discoverWorkspaceSecrets(ctx, spec.WorktreeRoot, spec.GitRepoRoot, m, spec.SecretWalk)
		if sErr != nil {
			return WorkspaceSpec{}, sErr
		}
		if !spec.ReadOnly && len(spec.WritableRoots) > 0 {
			extraFiles, extraDirs, eErr := discoverExtraWritableRootSecrets(
				ctx,
				[]string{spec.WorktreeRoot, spec.GitRepoRoot},
				spec.WritableRoots,
				m,
				spec.SecretWalk,
			)
			if eErr != nil {
				return WorkspaceSpec{}, eErr
			}
			files = append(files, extraFiles...)
			dirs = append(dirs, extraDirs...)
		}
		spec.RepoSecretFiles = mergeSecretPaths(spec.RepoSecretFiles, files)
		spec.RepoSecretDirs = mergeSecretPaths(spec.RepoSecretDirs, dirs)
	}

	if len(spec.DenyRead) > 0 {
		denyRead, dErr := normalizeDenyPaths("deny_read", spec.DenyRead, spec.WorktreeRoot, spec.HomeDir)
		if dErr != nil {
			return WorkspaceSpec{}, dErr
		}
		spec.DenyRead = denyRead
	}
	if len(spec.DenyWrite) > 0 {
		denyWrite, dErr := normalizeDenyPaths("deny_write", spec.DenyWrite, spec.WorktreeRoot, spec.HomeDir)
		if dErr != nil {
			return WorkspaceSpec{}, dErr
		}
		spec.DenyWrite = denyWrite
	}

	return spec, nil
}

// WrappedCommand holds a sandboxed command's argv along with any inherited
// file descriptors (such as a Linux bwrap --seccomp filter pipe) and cleanup
// hooks (such as ephemeral container --env-file removal) that must be attached
// to exec.Cmd.ExtraFiles and closed after command execution.
type WrappedCommand struct {
	Argv       []string
	ExtraFiles []*os.File
	cleanup    func() error
}

// Close closes any inherited file descriptors and runs any cleanup hooks
// attached to w. It is safe to call on a nil receiver or more than once.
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
	if w.cleanup != nil {
		fn := w.cleanup
		w.cleanup = nil
		if err := fn(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Cleanup closes any inherited file descriptors and runs any cleanup hooks
// attached to w (such as removing a per-run private Landlock temporary
// directory). It is an idempotent alias for Close.
func (w *WrappedCommand) Cleanup() error {
	return w.Close()
}

// WrapCommand wraps argv in the host's fallback OS sandbox for workspace-level
// isolation. It fails closed if the host launcher is missing, if the OS is
// unsupported, or if spec.Provider already owns a native sandbox.
func WrapCommand(ctx context.Context, spec WorkspaceSpec, argv []string) ([]string, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return nil, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	prepared, err := PrepareWorkspaceSpec(ctx, spec, nil)
	if err != nil {
		return nil, err
	}
	return wrapWorkspace(ctx, prepared, argv)
}

// WrapExecCommand wraps argv in the host's fallback OS sandbox and returns a
// WrappedCommand carrying any inherited file descriptors (such as Linux bwrap's
// --seccomp filter pipe). Callers must attach ExtraFiles to exec.Cmd.ExtraFiles
// and call Close once the command finishes.
func WrapExecCommand(ctx context.Context, spec WorkspaceSpec, argv []string) (*WrappedCommand, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return nil, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	prepared, err := PrepareWorkspaceSpec(ctx, spec, nil)
	if err != nil {
		return nil, err
	}
	return wrapWorkspaceExec(ctx, prepared, argv)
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

// buildPastaArgs returns the unprivileged pasta flags that create an isolated
// user+network namespace forwarding only TCP loopback port proxyPort to the
// host egress proxy while leaving the tap interface unconfigured (no default
// route, no direct internet, no UDP/ICMP/DHCP/NDP/RA, no gateway mapping, and
// no other forwarded ports).
func buildPastaArgs(proxyPort int) []string {
	portArg := "none"
	if proxyPort > 0 {
		portArg = strconv.Itoa(proxyPort)
	}
	return []string{
		"--quiet",
		"--foreground",
		"-4",
		"--no-udp",
		"--no-icmp",
		"--no-dhcp",
		"--no-ndp",
		"--no-dhcpv6",
		"--no-ra",
		"--no-map-gw",
		"-t", "none",
		"-u", "none",
		"-U", "none",
		"-T", portArg,
	}
}

// WrapWithBwrap builds bubblewrap arguments and prepends the fixed
// /usr/bin/bwrap invocation (wrapped in /usr/bin/pasta for EgressAllowlist).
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
	egressMode, err := resolveWorkspaceEgress(spec)
	if err != nil {
		return nil, err
	}
	var prefix []string
	if egressMode == EgressAllowlist {
		pastaPath, pErr := pastaLookup()
		if pErr != nil {
			return nil, pErr
		}
		pastaArgs := buildPastaArgs(spec.ProxyPort)
		prefix = make([]string, 0, 1+len(pastaArgs)+1)
		prefix = append(prefix, pastaPath)
		prefix = append(prefix, pastaArgs...)
		prefix = append(prefix, "--")
	}
	out := make([]string, 0, len(prefix)+1+len(bwrapArgs)+1+len(argv))
	out = append(out, prefix...)
	out = append(out, launcher)
	out = append(out, bwrapArgs...)
	out = append(out, "--")
	out = append(out, argv...)
	return out, nil
}

// WrapWithBwrapExec builds bubblewrap arguments, prepends the fixed
// /usr/bin/bwrap invocation (wrapped in /usr/bin/pasta for EgressAllowlist),
// and hands bwrap a seccomp-bpf filter on fd 3 (--seccomp 3) whenever
// restricted egress (EgressDenyAll or EgressAllowlist) is active so AF_UNIX
// socket creation and host Unix socket connections are blocked. Under
// EgressDenyAll the filter is a pipe in ExtraFiles; under EgressAllowlist it
// is a private file that a /bin/sh shim inside pasta opens on fd 3, because
// pasta does not pass inherited descriptors on. Close removes it.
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
	egressMode, err := resolveWorkspaceEgress(spec)
	if err != nil {
		isAllowlistRequested := spec.EgressMode == EgressAllowlist ||
			(spec.EgressMode == "" && spec.EgressPolicy != nil && spec.EgressPolicy.Mode == EgressAllowlist)
		if isAllowlistRequested && spec.ProxyPort == 0 {
			return nil, fmt.Errorf("%w: %w", ErrUnsupportedLinuxAllowlist, err)
		}
		return nil, err
	}
	var prefix []string
	if egressMode == EgressAllowlist {
		pastaPath, pErr := pastaLookup()
		if pErr != nil {
			return nil, pErr
		}
		pastaArgs := buildPastaArgs(spec.ProxyPort)
		prefix = make([]string, 0, 1+len(pastaArgs)+1)
		prefix = append(prefix, pastaPath)
		prefix = append(prefix, pastaArgs...)
		prefix = append(prefix, "--")
	}
	wc := &WrappedCommand{}
	seccompFD := -1
	if bwrapDeniesNetwork(spec) {
		seccompFD = bwrapSeccompChildFD
		if egressMode == EgressAllowlist {
			// pasta closes every descriptor above stderr before it starts its
			// command (passt releases from 2025 on; the 2024 Ubuntu package
			// does not), so a pipe handed over on fd 3 never reaches bwrap and
			// bwrap refuses with "Can't read seccomp data". The filter goes to
			// a file only this process created, and a fixed /bin/sh inside
			// pasta's namespace opens it on fd 3 and execs bwrap.
			filterPath, removeFilter, fErr := writeDenyUnixSocketSeccompFile(runtime.GOARCH, spec)
			if fErr != nil {
				return nil, fErr
			}
			wc.cleanup = removeFilter
			prefix = append(prefix, seccompReopenShell, "-c", seccompReopenScript, seccompReopenArgv0, filterPath)
		} else {
			seccompFile, sErr := newDenyUnixSocketSeccompPipe(runtime.GOARCH)
			if sErr != nil {
				return nil, sErr
			}
			wc.ExtraFiles = []*os.File{seccompFile}
		}
	}
	bwrapArgs, err := buildBwrapArgs(spec, seccompFD)
	if err != nil {
		return nil, errors.Join(err, wc.Close())
	}
	out := make([]string, 0, len(prefix)+1+len(bwrapArgs)+1+len(argv))
	out = append(out, prefix...)
	out = append(out, launcher)
	out = append(out, bwrapArgs...)
	out = append(out, "--")
	out = append(out, argv...)
	wc.Argv = out
	return wc, nil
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

	var writable []string
	if !spec.ReadOnly {
		writable = append(writable, spec.WorktreeRoot)
		writable = append(writable, spec.WritableRoots...)
	}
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

	// Enforce explicit DenyRead and DenyWrite rules after allow rules (last match wins in SBPL).
	if len(spec.DenyRead) > 0 {
		denyReadPaths, dErr := normalizeDenyPaths("deny_read", spec.DenyRead, spec.WorktreeRoot, spec.HomeDir)
		if dErr != nil {
			return "", dErr
		}
		denyReadFiles, denyReadDirs := classifyDenyPathsForSBPL(denyReadPaths)
		if err := writeSBPLRule(&b, "file-read* file-write* file-link file-clone", denyReadFiles, denyReadDirs); err != nil {
			return "", err
		}
		ancestors := ancestorDirs(denyReadFiles, denyReadDirs)
		if len(ancestors) > 0 {
			if err := writeSBPLRule(&b, "file-write-unlink file-clone", ancestors, nil); err != nil {
				return "", err
			}
		}
	}
	if len(spec.DenyWrite) > 0 {
		denyWritePaths, dErr := normalizeDenyPaths("deny_write", spec.DenyWrite, spec.WorktreeRoot, spec.HomeDir)
		if dErr != nil {
			return "", dErr
		}
		denyWriteFiles, denyWriteDirs := classifyDenyPathsForSBPL(denyWritePaths)
		if err := writeSBPLRule(&b, "file-write* file-write-unlink file-link file-clone", denyWriteFiles, denyWriteDirs); err != nil {
			return "", err
		}
		ancestors := ancestorDirs(denyWriteFiles, denyWriteDirs)
		if len(ancestors) > 0 {
			if err := writeSBPLRule(&b, "file-write-unlink file-clone", ancestors, nil); err != nil {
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
		if spec.ProxyPort <= 0 {
			return "", errors.New("sandbox: seatbelt allowlist egress requires a positive proxy port (1..65535)")
		}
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
// host temporary directory (/tmp or os.TempDir(), by either name when it is a
// symlink: macOS's /tmp is /private/tmp), which must be isolated via a
// private --tmpfs /tmp inside bwrap rather than bind-mounted from the host.
func isSharedHostTmpDir(tmpDir string) bool {
	if tmpDir == "" {
		return true
	}
	cleaned := filepath.Clean(tmpDir)
	for _, hostTmp := range []string{"/tmp", os.TempDir()} {
		if hostTmp == "" {
			continue
		}
		if cleaned == filepath.Clean(hostTmp) {
			return true
		}
		if realHostTmp, err := filepath.EvalSymlinks(hostTmp); err == nil && cleaned == filepath.Clean(realHostTmp) {
			return true
		}
	}
	return false
}

// bwrapDeniesNetwork reports whether bwrap should enforce restricted egress
// and attach the AF_UNIX-denying seccomp-bpf filter for spec (both
// EgressDenyAll and EgressAllowlist).
func bwrapDeniesNetwork(spec WorkspaceSpec) bool {
	mode, err := resolveWorkspaceEgress(spec)
	// An invalid configuration is refused by buildBwrapArgs; report no
	// isolation here so no seccomp pipe is opened for a launch that will fail.
	return err == nil && (mode == EgressDenyAll || mode == EgressAllowlist)
}

// BuildBwrapArgs builds Linux bubblewrap argv flags (before "-- <cmd>") for
// workspace containment. Nonexistent paths and symlinked runtime socket
// directories are omitted from --tmpfs / --ro-bind overlays because bwrap
// aborts launch on invalid mount targets. Protected
// git administrative paths under writable mounts (WorktreeRoot or TmpDir) are
// never silently skipped: existing git metadata directories are overlaid
// read-only with --ro-bind, and uncovered absent git admin paths fail closed
// without mutating the host repository.
func BuildBwrapArgs(spec WorkspaceSpec) ([]string, error) {
	return buildBwrapArgs(spec, -1)
}

// bwrapKeptRootCapabilities are what a command sandboxed by root keeps: enough
// to work in a checkout that belongs to another user, and to unpack or copy
// files with their owners. They act on files only, and every mount outside the
// workspace is read-only.
var bwrapKeptRootCapabilities = []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER"}

// bwrapCapabilityArgs drops the sandboxed command's capabilities except keep.
// bwrap leaves them all in place when it is started by root, and CAP_SYS_ADMIN
// is enough to remount the host writable and unmount the secret masks.
//
// keep must be capabilities this process holds: asked for one it lacks, bwrap
// 0.9 drops nothing and does not say so.
func bwrapCapabilityArgs(keep []string) []string {
	args := []string{"--cap-drop", "ALL"}
	for _, name := range keep {
		args = append(args, "--cap-add", name)
	}
	return args
}

// bwrapRootProcArgs makes the host settings in the new /proc read-only for a
// command sandboxed by root. Their files are writable by uid 0 without any
// capability, and some, such as kernel/core_pattern, run a program on the host.
// bwrap leaves /proc/sys alone because the directory itself is not writable.
func bwrapRootProcArgs(uid int) []string {
	if uid != 0 {
		return nil
	}
	var args []string
	for _, dir := range []string{"/proc/sys", "/proc/fs"} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			args = append(args, "--ro-bind", dir, dir)
		}
	}
	return args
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
	if egressMode == EgressAllowlist && spec.ProxyPort <= 0 {
		return nil, ErrUnsupportedLinuxAllowlist
	}
	var writableRoots []string
	args := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
	}
	args = append(args, bwrapRootProcArgs(os.Getuid())...)
	args = append(args, "--tmpfs", "/tmp")
	// Overlay host runtime socket directories (e.g. /run/docker.sock,
	// /var/run/docker.sock) with empty tmpfs mounts when they exist as real
	// directories (skipping missing paths and symlinks such as /var/run -> /run).
	for _, runDir := range []string{"/run", "/var/run"} {
		if info, err := os.Lstat(runDir); err == nil && info.IsDir() {
			args = append(args, "--tmpfs", runDir)
		}
	}
	// A read-only workspace is normally visible through --ro-bind / /, but one
	// under /tmp was just hidden: the command would run without the files it was
	// asked to look at. Mount it back read-only, before the secret, git and deny
	// overlays below so they still apply to it. /tmp itself is shared with the
	// host and stays hidden. So does a workspace under /run, where the host keeps
	// its sockets. A private copy replaces the workspace instead, below, so it is
	// neither shown nor treated as read-only here.
	remountedReadOnly := spec.ReadOnly && spec.PrivateCopy == nil && filepath.Clean(spec.WorktreeRoot) != "/tmp" && isPathWithin(spec.WorktreeRoot, "/tmp")
	if remountedReadOnly {
		args = append(args, "--ro-bind", spec.WorktreeRoot, spec.WorktreeRoot)
	}
	if spec.ReadOnly && spec.PrivateCopy != nil {
		for _, dir := range spec.PrivateCopy.Hide {
			args = append(args, "--tmpfs", dir)
		}
		args = append(args, "--tmpfs", spec.WorktreeRoot)
		for _, rel := range spec.PrivateCopy.Keep {
			kept := filepath.Join(spec.WorktreeRoot, filepath.FromSlash(rel))
			args = append(args, "--ro-bind", kept, kept)
		}
		for i, rel := range spec.PrivateCopy.Aside {
			args = append(args, "--ro-bind", filepath.Join(spec.WorktreeRoot, filepath.FromSlash(rel)), spec.PrivateCopy.PrivateCopyAside(i))
		}
	}
	if !spec.ReadOnly {
		bindRoots := dedupeSorted(append([]string{spec.WorktreeRoot}, spec.WritableRoots...))
		for _, root := range bindRoots {
			args = append(args, "--bind", root, root)
			writableRoots = append(writableRoots, root)
		}
	}
	// Only bind-mount TmpDir when the caller supplies a dedicated per-session
	// directory distinct from the shared host /tmp directory.
	if !isSharedHostTmpDir(spec.TmpDir) && !slices.Contains(writableRoots, spec.TmpDir) {
		args = append(args, "--bind", spec.TmpDir, spec.TmpDir)
		writableRoots = append(writableRoots, spec.TmpDir)
	}

	// Mask host credential-broker Unix sockets (/run/user/<uid>, /run/dbus,
	// /var/run/docker.sock, /run/docker.sock) so sandboxed children cannot reach
	// host D-Bus, keyring, gpg-agent, or Docker sockets even under --ro-bind / /.
	args = append(args, hostBrokerMaskArgs("/", os.Getuid())...)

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

	// Hide existing repository secret directories and secret files. A path
	// under a directory already masked is skipped: the read-only tmpfs over the
	// outer directory hides it, and bwrap could not create its mount point in
	// that read-only tmpfs anyway ("Can't mkdir ...: Read-only file system"),
	// which failed the whole sandbox (manvibench protects bench/ and
	// bench/tasks/ together).
	var maskedSecretDirs []string
	for _, sdir := range dedupeSorted(spec.RepoSecretDirs) {
		if isPathWithinAny(sdir, maskedSecretDirs) {
			continue
		}
		if info, err := os.Lstat(sdir); err == nil && info.IsDir() {
			shown := spec.PrivateCopy.shownAt(spec.WorktreeRoot, sdir)
			args = append(args, "--tmpfs", shown, "--remount-ro", shown)
			maskedSecretDirs = append(maskedSecretDirs, sdir)
		}
	}
	for _, sfile := range dedupeSorted(spec.RepoSecretFiles) {
		if isPathWithinAny(sfile, maskedSecretDirs) {
			continue
		}
		if info, err := os.Lstat(sfile); err == nil && !info.IsDir() {
			args = append(args, "--ro-bind", "/dev/null", spec.PrivateCopy.shownAt(spec.WorktreeRoot, sfile))
		}
	}

	// Overlay git metadata directories, hooks, modules, core.hooksPath, config
	// files, and .git pointer files via the shared git boundary planner.
	gitPlan, err := BuildGitBoundaryPlan(gitBoundaryInputFromWorkspace(spec), writableRoots)
	if err != nil {
		return nil, err
	}
	var roProtected []string
	for _, dir := range gitPlan.ReadOnlyDirBinds {
		args = append(args, "--ro-bind", dir, dir)
		roProtected = append(roProtected, dir)
	}
	for _, dir := range gitPlan.ReadOnlyTmpfsDirs {
		args = append(args, "--tmpfs", dir, "--remount-ro", dir)
		roProtected = append(roProtected, dir)
	}
	for _, bind := range gitPlan.ReadOnlyFileBinds {
		args = append(args, "--ro-bind", bind.Source, bind.Target)
		roProtected = append(roProtected, bind.Target)
	}

	// Enforce explicit DenyRead and DenyWrite rules. Fail closed if a requested
	// deny path cannot be enforced by bwrap overlays.
	var maskedDenyReadDirs []string
	maskedReadFiles := map[string]bool{}
	if len(spec.DenyRead) > 0 {
		denyReadPaths, dErr := normalizeDenyPaths("deny_read", spec.DenyRead, spec.WorktreeRoot, spec.HomeDir)
		if dErr != nil {
			return nil, dErr
		}
		for _, p := range denyReadPaths {
			if p == "/" {
				return nil, fmt.Errorf("sandbox: cannot enforce deny_read path %q under bwrap", p)
			}
			if isPathWithinAny(p, maskedSecretDirs) || isPathWithinAny(p, maskedDenyReadDirs) {
				continue
			}
			info, sErr := os.Lstat(p)
			if sErr != nil {
				return nil, fmt.Errorf("sandbox: cannot enforce absent deny_read path %q under bwrap: %w", p, sErr)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("sandbox: cannot enforce symlinked deny_read path %q under bwrap", p)
			}
			if info.IsDir() {
				args = append(args, "--tmpfs", p, "--remount-ro", p)
				maskedDenyReadDirs = append(maskedDenyReadDirs, p)
				roProtected = append(roProtected, p)
			} else {
				args = append(args, "--ro-bind", "/dev/null", p)
				maskedReadFiles[p] = true
				roProtected = append(roProtected, p)
			}
		}
	}
	if len(spec.DenyWrite) > 0 {
		denyWritePaths, dErr := normalizeDenyPaths("deny_write", spec.DenyWrite, spec.WorktreeRoot, spec.HomeDir)
		if dErr != nil {
			return nil, dErr
		}
		for _, p := range denyWritePaths {
			if maskedReadFiles[p] || isPathWithinAny(p, maskedSecretDirs) || isPathWithinAny(p, maskedDenyReadDirs) || isPathWithinAny(p, roProtected) {
				continue
			}
			if !isPathWithinAny(p, writableRoots) {
				if remountedReadOnly && isPathWithin(p, spec.WorktreeRoot) {
					// Already read-only under the workspace mount.
					continue
				}
				if isPathWithin(p, "/tmp") && isSharedHostTmpDir(spec.TmpDir) {
					return nil, fmt.Errorf("sandbox: cannot enforce deny_write path %q inside private /tmp tmpfs under bwrap", p)
				}
				// Already read-only under --ro-bind / /.
				continue
			}
			info, sErr := os.Lstat(p)
			if sErr != nil {
				return nil, fmt.Errorf("sandbox: cannot enforce absent writable deny_write path %q under bwrap: %w", p, sErr)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("sandbox: cannot enforce symlinked writable deny_write path %q under bwrap", p)
			}
			args = append(args, "--ro-bind", p, p)
			roProtected = append(roProtected, p)
		}
	}

	switch egressMode {
	case EgressDenyAll:
		args = append(args, bwrapCapabilityArgs(heldRootCapabilities(bwrapKeptRootCapabilities))...)
		args = append(args, "--unshare-net")
		if seccompFD >= 0 {
			args = append(args, "--seccomp", strconv.Itoa(seccompFD))
		}
	case EgressAllowlist:
		// WrapWithBwrap / WrapWithBwrapExec runs bwrap inside pasta's isolated
		// user+network namespace forwarding only ProxyPort. Unshare a child
		// user namespace restoring host UID/GID and drop all capabilities so
		// the sandboxed process cannot reconfigure pasta's netns, and attach
		// the AF_UNIX-denying seccomp filter with zero host socket bind mounts.
		uid, gid := os.Getuid(), os.Getgid()
		if uid < 0 {
			uid = 0
		}
		if gid < 0 {
			gid = 0
		}
		args = append(args,
			"--unshare-user",
			"--uid", strconv.Itoa(uid),
			"--gid", strconv.Itoa(gid),
			"--cap-drop", "ALL",
		)
		if seccompFD >= 0 {
			args = append(args, "--seccomp", strconv.Itoa(seccompFD))
		}
	case EgressOpen:
		// Open egress requested explicitly; share host network namespace.
		args = append(args, bwrapCapabilityArgs(heldRootCapabilities(bwrapKeptRootCapabilities))...)
	default:
		return nil, fmt.Errorf("sandbox: unknown egress mode %q", egressMode)
	}
	args = append(args, "--unshare-pid", "--unshare-ipc", "--new-session", "--die-with-parent")
	return args, nil
}

// DefaultPruneDirs returns the well-known dependency and build directory names
// skipped when SecretWalkOptions.PruneDependencyDirs is enabled.
func DefaultPruneDirs() []string {
	return []string{
		"node_modules",
		"vendor",
		"target",
	}
}

// SecretWalkOptions configures optional behavior for FindSecretPathsWithOptions.
// The zero value preserves full security parity with policy.SecretPathPatterns
// (pruning only .git/objects and matched secret directories).
type SecretWalkOptions struct {
	// PruneDependencyDirs, when true, skips well-known dependency and build
	// directories returned by DefaultPruneDirs (node_modules, vendor, target)
	// during traversal. Off by default because secret-named files inside those
	// directories would otherwise not be discovered.
	PruneDependencyDirs bool
	// PruneDirs specifies additional directory names (e.g. "dist") or
	// slash-separated relative paths (e.g. "web/build") to skip during
	// traversal. Empty by default.
	PruneDirs []string
}

type secretPathPrefilter struct {
	exactBasenames   map[string]struct{}
	exactSegments    map[string]struct{}
	basenameSuffixes []string
	segmentPrefixes  []string
	hasFallback      bool
	probeMayMatch    bool
}

type compiledSecretPrefilter struct {
	patterns []string
	filter   *secretPathPrefilter
}

var cachedSecretPrefilter atomic.Pointer[compiledSecretPrefilter]

func getSecretPathPrefilter(patterns []string) *secretPathPrefilter {
	if cached := cachedSecretPrefilter.Load(); cached != nil && slices.Equal(cached.patterns, patterns) {
		return cached.filter
	}
	f := compileSecretPathPrefilter(patterns)
	cachedSecretPrefilter.Store(&compiledSecretPrefilter{
		patterns: slices.Clone(patterns),
		filter:   f,
	})
	return f
}

func compileSecretPathPrefilter(patterns []string) *secretPathPrefilter {
	f := &secretPathPrefilter{
		exactBasenames: make(map[string]struct{}),
		exactSegments:  make(map[string]struct{}),
	}
	suffixSet := make(map[string]struct{})
	prefixSet := make(map[string]struct{})

	for _, raw := range patterns {
		if fnmatch.Oversized(raw) {
			f.hasFallback = true
			continue
		}
		p := fnmatch.Fold(raw)
		if p == "" {
			continue
		}
		switch {
		case !strings.ContainsAny(p, "*?["):
			base := p
			if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
				base = p[idx+1:]
			}
			f.exactBasenames[base] = struct{}{}
		case strings.HasPrefix(p, "**/"):
			rest := p[3:]
			switch {
			case !strings.ContainsAny(rest, "*?["):
				base := rest
				if idx := strings.LastIndexByte(rest, '/'); idx >= 0 {
					base = rest[idx+1:]
				}
				f.exactBasenames[base] = struct{}{}
			case strings.HasSuffix(rest, "/**"):
				mid := rest[:len(rest)-3]
				if mid != "" && !strings.ContainsAny(mid, "/*?[") {
					f.exactSegments[mid] = struct{}{}
				} else {
					f.hasFallback = true
				}
			default:
				pref := strings.TrimRight(rest, "*")
				if len(pref) < len(rest) && pref != "" && !strings.ContainsAny(pref, "/*?[") {
					prefixSet[pref] = struct{}{}
				} else {
					f.hasFallback = true
				}
			}
		case strings.HasSuffix(p, "/**"):
			mid := p[:len(p)-3]
			if mid != "" && !strings.ContainsAny(mid, "/*?[") {
				f.exactSegments[mid] = struct{}{}
			} else {
				f.hasFallback = true
			}
		case strings.HasPrefix(p, "*"):
			suf := strings.TrimLeft(p, "*")
			if suf != "" && !strings.ContainsAny(suf, "/*?[") {
				suffixSet[suf] = struct{}{}
			} else {
				f.hasFallback = true
			}
		case strings.HasSuffix(p, "*"):
			pref := strings.TrimRight(p, "*")
			if pref != "" && !strings.ContainsAny(pref, "/*?[") {
				prefixSet[pref] = struct{}{}
			} else {
				f.hasFallback = true
			}
		default:
			f.hasFallback = true
		}
	}

	for suf := range suffixSet {
		f.basenameSuffixes = append(f.basenameSuffixes, suf)
	}
	sort.Strings(f.basenameSuffixes)
	for pref := range prefixSet {
		f.segmentPrefixes = append(f.segmentPrefixes, pref)
	}
	sort.Strings(f.segmentPrefixes)

	f.probeMayMatch = f.mayMatchFile(subtreeProbe, len(subtreeProbe))
	return f
}

func (f *secretPathPrefilter) mayMatchFile(name string, relLen int) bool {
	if f.hasFallback || relLen > fnmatchMaxUnits {
		return true
	}
	isASCII, hasUpper := scanASCII(name)
	if !isASCII {
		return f.matchFileFolded(fnmatch.Fold(name))
	}
	if !hasUpper {
		return f.matchFileFolded(name)
	}
	if len(name) <= 256 {
		var buf [256]byte
		lowerASCII(buf[:len(name)], name)
		return f.matchFileFoldedBytes(buf[:len(name)])
	}
	return f.matchFileFolded(strings.ToLower(name))
}

func (f *secretPathPrefilter) mayMatchDirSegment(name string, probeRelLen int) bool {
	if f.hasFallback || probeRelLen > fnmatchMaxUnits {
		return true
	}
	isASCII, hasUpper := scanASCII(name)
	if !isASCII {
		return f.matchDirFolded(fnmatch.Fold(name))
	}
	if !hasUpper {
		return f.matchDirFolded(name)
	}
	if len(name) <= 256 {
		var buf [256]byte
		lowerASCII(buf[:len(name)], name)
		return f.matchDirFoldedBytes(buf[:len(name)])
	}
	return f.matchDirFolded(strings.ToLower(name))
}

func (f *secretPathPrefilter) matchFileFolded(folded string) bool {
	if _, ok := f.exactBasenames[folded]; ok {
		return true
	}
	for _, suf := range f.basenameSuffixes {
		if strings.HasSuffix(folded, suf) {
			return true
		}
	}
	for _, pref := range f.segmentPrefixes {
		if strings.HasPrefix(folded, pref) {
			return true
		}
	}
	return false
}

func (f *secretPathPrefilter) matchFileFoldedBytes(folded []byte) bool {
	if _, ok := f.exactBasenames[string(folded)]; ok {
		return true
	}
	for _, suf := range f.basenameSuffixes {
		if bytesHasSuffixString(folded, suf) {
			return true
		}
	}
	for _, pref := range f.segmentPrefixes {
		if bytesHasPrefixString(folded, pref) {
			return true
		}
	}
	return false
}

func (f *secretPathPrefilter) matchDirFolded(folded string) bool {
	if _, ok := f.exactSegments[folded]; ok {
		return true
	}
	for _, pref := range f.segmentPrefixes {
		if strings.HasPrefix(folded, pref) {
			return true
		}
	}
	return false
}

func (f *secretPathPrefilter) matchDirFoldedBytes(folded []byte) bool {
	if _, ok := f.exactSegments[string(folded)]; ok {
		return true
	}
	for _, pref := range f.segmentPrefixes {
		if bytesHasPrefixString(folded, pref) {
			return true
		}
	}
	return false
}

func scanASCII(s string) (isASCII, hasUpper bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= utf8.RuneSelf {
			return false, false
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	return true, hasUpper
}

func lowerASCII(dst []byte, src string) {
	for i := 0; i < len(src); i++ {
		c := src[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		dst[i] = c
	}
}

func bytesHasPrefixString(b []byte, prefix string) bool {
	if len(b) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if b[i] != prefix[i] {
			return false
		}
	}
	return true
}

func bytesHasSuffixString(b []byte, suffix string) bool {
	if len(b) < len(suffix) {
		return false
	}
	off := len(b) - len(suffix)
	for i := 0; i < len(suffix); i++ {
		if b[off+i] != suffix[i] {
			return false
		}
	}
	return true
}

type dirPruner struct {
	names    map[string]struct{}
	relPaths map[string]struct{}
}

func newDirPruner(opts SecretWalkOptions) dirPruner {
	var p dirPruner
	add := func(raw string) {
		cleaned := strings.Trim(filepath.ToSlash(strings.TrimSpace(raw)), "/")
		if cleaned == "" || cleaned == "." {
			return
		}
		if strings.ContainsRune(cleaned, '/') {
			if p.relPaths == nil {
				p.relPaths = make(map[string]struct{})
			}
			p.relPaths[cleaned] = struct{}{}
		} else {
			if p.names == nil {
				p.names = make(map[string]struct{})
			}
			p.names[cleaned] = struct{}{}
		}
	}
	if opts.PruneDependencyDirs {
		for _, d := range DefaultPruneDirs() {
			add(d)
		}
	}
	for _, d := range opts.PruneDirs {
		add(d)
	}
	return p
}

func (p dirPruner) shouldPrune(name, rel string) bool {
	if rel == ".git/objects" {
		return true
	}
	if len(p.names) > 0 {
		if _, ok := p.names[name]; ok {
			return true
		}
	}
	if len(p.relPaths) > 0 {
		if _, ok := p.relPaths[rel]; ok {
			return true
		}
	}
	return false
}

type walkDirTask struct {
	path             string
	rel              string
	ancestorMayMatch bool
}

// hostBrokerMaskArgs returns bwrap mount flags hiding host credential-broker
// Unix sockets under root ("/" in production; a fixture tree in tests):
//   - --tmpfs over /run/user/<uid> and /run/dbus
//   - --ro-bind /dev/null over /var/run/docker.sock and /run/docker.sock
//
// Symlinks (such as /var/run -> ../run) are resolved first so a single socket
// is masked once. Nonexistent paths are skipped because bwrap cannot create
// mount points under --ro-bind / /.
func hostBrokerMaskArgs(root string, uid int) []string {
	dirs := []string{
		filepath.Join(root, "run", "user", strconv.Itoa(uid)),
		filepath.Join(root, "run", "dbus"),
	}
	sockets := []string{
		filepath.Join(root, "var", "run", "docker.sock"),
		filepath.Join(root, "run", "docker.sock"),
	}
	seen := make(map[string]bool, len(dirs)+len(sockets))
	var args []string
	for _, dir := range dirs {
		canon := canonicalizeExistingPath(dir)
		if info, err := os.Stat(canon); err == nil && info.IsDir() && !seen[canon] {
			seen[canon] = true
			args = append(args, "--tmpfs", canon)
		}
	}
	for _, sock := range sockets {
		canon := canonicalizeExistingPath(sock)
		if info, err := os.Stat(canon); err == nil && !info.IsDir() && !seen[canon] {
			seen[canon] = true
			args = append(args, "--ro-bind", "/dev/null", canon)
		}
	}
	return args
}

func canonicalizeExistingPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}

func validateProxySocketPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("sandbox: proxy socket path must not be empty")
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", errors.New("sandbox: proxy socket path contains NUL byte")
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return "", fmt.Errorf("sandbox: proxy socket path %q must be absolute", raw)
	}
	return clean, nil
}

// FindSecretPaths enumerates repository paths matching policy.SecretPathPatterns.
func FindSecretPaths(ctx context.Context, root string, m policy.Matcher) (files, dirs []string, err error) {
	return FindSecretPathsWithOptions(ctx, root, m, SecretWalkOptions{})
}

// FindSecretPathsWithOptions enumerates repository paths matching
// policy.SecretPathPatterns using a bounded concurrent directory walker and a
// compiled pattern pre-filter. Optional directory pruning is controlled by opts.
func FindSecretPathsWithOptions(ctx context.Context, root string, m policy.Matcher, opts SecretWalkOptions) (files, dirs []string, err error) {
	if m == nil {
		m = policy.GoMatcher
	}
	if cErr := ctx.Err(); cErr != nil {
		return nil, nil, fmt.Errorf("enumerating secret files under %s: %w", root, cErr)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving %s: %w", root, err)
	}
	rootInfo, statErr := os.Stat(realRoot)
	if statErr != nil {
		return nil, nil, fmt.Errorf("enumerating secret files under %s: walking %s: %w", root, realRoot, statErr)
	}
	if !rootInfo.IsDir() {
		return nil, nil, nil
	}

	patterns := policy.SecretPathPatterns
	prefilter := getSecretPathPrefilter(patterns)
	pruner := newDirPruner(opts)
	maxEntries := int64(containmentWalkLimit)

	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		queue   = []walkDirTask{{path: realRoot, rel: "", ancestorMayMatch: false}}
		active  int
		walkErr error
		fileSet = map[string]bool{}
		dirSet  = map[string]bool{}

		seen atomic.Int64
		stop atomic.Bool
	)
	seen.Store(1) // root entry, matching filepath.WalkDir accounting

	fail := func(e error) {
		stop.Store(true)
		mu.Lock()
		if walkErr == nil {
			walkErr = e
		}
		cond.Broadcast()
		mu.Unlock()
	}

	processDir := func(task walkDirTask) {
		if stop.Load() {
			return
		}
		if cErr := ctx.Err(); cErr != nil {
			fail(cErr)
			return
		}
		entries, rErr := os.ReadDir(task.path)
		if rErr != nil {
			fail(fmt.Errorf("walking %s: %w", task.path, rErr))
			return
		}
		if total := seen.Add(int64(len(entries))); total > maxEntries {
			fail(fmt.Errorf("more than %d entries under %s", maxEntries, realRoot))
			return
		}

		var (
			localFiles []string
			localDirs  []string
			subdirs    []walkDirTask
		)
		baseRelLen := len(task.rel)
		if baseRelLen > 0 {
			baseRelLen++ // for "/"
		}

		for i, d := range entries {
			if i&1023 == 1023 {
				if stop.Load() {
					return
				}
				if cErr := ctx.Err(); cErr != nil {
					fail(cErr)
					return
				}
			}
			name := d.Name()
			normName := winpath.StripADSAndTrailing(name)
			switch {
			case d.Type()&fs.ModeSymlink != 0:
				childRel := name
				if task.rel != "" {
					childRel = task.rel + "/" + name
				}
				// A link is denied when its own name matches as a file, or when
				// it names a secret directory subtree and resolves to a directory.
				mayFile := task.ancestorMayMatch ||
					prefilter.mayMatchFile(name, baseRelLen+len(name)) ||
					(normName != name && prefilter.mayMatchFile(normName, baseRelLen+len(name)))
				probeLen := len(childRel) + 1 + len(subtreeProbe)
				mayDir := task.ancestorMayMatch || prefilter.probeMayMatch ||
					prefilter.mayMatchDirSegment(name, probeLen) ||
					(normName != name && prefilter.mayMatchDirSegment(normName, probeLen))
				if !mayFile && !mayDir {
					continue
				}
				childPath := filepath.Join(task.path, name)
				linkMatch, matched, _, mErr := classifySecretSymlink(m, patterns, childRel, childPath)
				if mErr != nil {
					fail(mErr)
					return
				}
				if !matched {
					continue
				}
				resolved, isDir, ok, rErr := resolveSecretSymlink(linkMatch)
				if rErr != nil {
					fail(rErr)
					return
				}
				if !ok {
					continue
				}
				if isDir {
					localDirs = append(localDirs, resolved)
				} else {
					localFiles = append(localFiles, resolved)
				}
			case d.IsDir():
				childRel := name
				if task.rel != "" {
					childRel = task.rel + "/" + name
				}
				if pruner.shouldPrune(name, childRel) {
					continue
				}
				childPath := filepath.Join(task.path, name)
				probeLen := len(childRel) + 1 + len(subtreeProbe)
				nameMayMatch := prefilter.mayMatchDirSegment(name, probeLen) ||
					(normName != name && prefilter.mayMatchDirSegment(normName, probeLen))
				if task.ancestorMayMatch || nameMayMatch || prefilter.probeMayMatch {
					hit, _, mErr := matchSecretPathAnyFold(m, patterns, childRel+"/"+subtreeProbe)
					if mErr != nil {
						fail(mErr)
						return
					}
					if hit {
						localDirs = append(localDirs, childPath)
						continue
					}
				}
				subdirs = append(subdirs, walkDirTask{
					path:             childPath,
					rel:              childRel,
					ancestorMayMatch: task.ancestorMayMatch || nameMayMatch,
				})
			default:
				if !task.ancestorMayMatch &&
					!prefilter.mayMatchFile(name, baseRelLen+len(name)) &&
					(normName == name || !prefilter.mayMatchFile(normName, baseRelLen+len(name))) {
					continue
				}
				childRel := name
				if task.rel != "" {
					childRel = task.rel + "/" + name
				}
				hit, _, mErr := matchSecretPathAnyFold(m, patterns, childRel)
				if mErr != nil {
					fail(mErr)
					return
				}
				if hit {
					localFiles = append(localFiles, filepath.Join(task.path, name))
				}
			}
		}

		if len(localFiles) > 0 || len(localDirs) > 0 || len(subdirs) > 0 {
			mu.Lock()
			for _, f := range localFiles {
				fileSet[f] = true
			}
			for _, d := range localDirs {
				dirSet[d] = true
			}
			if walkErr == nil && len(subdirs) > 0 {
				queue = append(queue, subdirs...)
				cond.Broadcast()
			}
			mu.Unlock()
		}
	}

	numWorkers := max(1, min(runtime.GOMAXPROCS(0), 8))
	var wg sync.WaitGroup
	wg.Add(numWorkers)
	for range numWorkers {
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for walkErr == nil && len(queue) == 0 && active > 0 {
					cond.Wait()
				}
				if walkErr != nil || len(queue) == 0 {
					mu.Unlock()
					return
				}
				last := len(queue) - 1
				task := queue[last]
				queue = queue[:last]
				active++
				mu.Unlock()

				processDir(task)

				mu.Lock()
				active--
				if walkErr != nil || (active == 0 && len(queue) == 0) {
					cond.Broadcast()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if walkErr == nil {
		walkErr = ctx.Err()
	}
	if walkErr != nil {
		return nil, nil, fmt.Errorf("enumerating secret files under %s: %w", root, walkErr)
	}
	return sortedMapKeys(fileSet), sortedMapKeys(dirSet), nil
}

// ResolveGitBoundary walks upward from startDir to find the git toplevel and
// resolves the git dir, git common dir, pointer-file flag, and core.hooksPath.
func ResolveGitBoundary(startDir, homeDir string) (GitBoundary, error) {
	realStart, err := filepath.EvalSymlinks(startDir)
	if err != nil {
		return GitBoundary{}, err
	}
	repoRoot, dotGit, info, err := findGitEntryUpward(realStart)
	if err != nil {
		return GitBoundary{}, err
	}
	gb := GitBoundary{RepoRoot: repoRoot}
	if info.IsDir() {
		gb.GitDir = dotGit
		gb.GitCommonDir = dotGit
	} else {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 4096 {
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
		if resolved, sErr := filepath.EvalSymlinks(gdir); sErr == nil {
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
				if resolved, sErr := filepath.EvalSymlinks(common); sErr == nil {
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
	if resolved, err := filepath.EvalSymlinks(hooksVal); err == nil {
		return resolved
	}
	return hooksVal
}

func parseCoreHooksPathFromConfig(cfgPath string) (string, bool) {
	info, err := os.Lstat(cfgPath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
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

// GitBoundaryInput specifies the repository and worktree git metadata paths
// used to compute a runtime-agnostic GitBoundaryPlan.
type GitBoundaryInput struct {
	WorktreeRoot   string
	GitRepoRoot    string
	GitDir         string
	GitCommonDir   string
	HooksPath      string
	GitPointerFile bool
}

// GitBoundaryBind describes a read-only file bind mount from Source to Target.
type GitBoundaryBind struct {
	Source string
	Target string
}

// GitBoundaryPlan is the runtime-agnostic set of read-only overlays required to
// protect git metadata directories, hooks, modules, core.hooksPath, config
// files, and .git pointer files across Tier 1 (bubblewrap) and Tier 2 (OCI
// container) sandboxes.
type GitBoundaryPlan struct {
	ReadOnlyFileBinds []GitBoundaryBind
	ReadOnlyDirBinds  []string
	ReadOnlyTmpfsDirs []string
}

func gitBoundaryInputFromWorkspace(spec WorkspaceSpec) GitBoundaryInput {
	return GitBoundaryInput{
		WorktreeRoot:   spec.WorktreeRoot,
		GitRepoRoot:    spec.GitRepoRoot,
		GitDir:         spec.GitDir,
		GitCommonDir:   spec.GitCommonDir,
		HooksPath:      spec.HooksPath,
		GitPointerFile: spec.GitPointerFile,
	}
}

func gitRepoRootOfInput(spec GitBoundaryInput) string {
	if spec.GitRepoRoot != "" {
		return spec.GitRepoRoot
	}
	return spec.WorktreeRoot
}

func gitRepoRootOf(spec WorkspaceSpec) string {
	return gitRepoRootOfInput(gitBoundaryInputFromWorkspace(spec))
}

// secretSymlinkMatch records a symlink entry that matched secret path patterns
// directly as a file/path match (fileHit == true) or as a secret directory
// subtree via subtreeProbe (fileHit == false).
type secretSymlinkMatch struct {
	path    string
	fileHit bool
}

// matchSecretPathAnyFold tests rel and, if different, its winpath-normalized
// form against patterns using m.MatchAnyFold, returning the match result and
// the exact number of matcher invocations performed.
func matchSecretPathAnyFold(m policy.Matcher, patterns []string, rel string) (hit bool, calls uint64, err error) {
	if m == nil {
		m = policy.GoMatcher
	}
	calls = 1
	hit, err = m.MatchAnyFold(patterns, rel)
	if err != nil || hit {
		return hit, calls, err
	}
	if norm := winpath.NormalizeSecretMatchPath(rel); norm != rel {
		calls++
		hit, err = m.MatchAnyFold(patterns, norm)
		if err != nil {
			return false, calls, err
		}
	}
	return hit, calls, nil
}

// matchSecretSymlink tests whether childRel (or its winpath-normalized form)
// matches patterns directly (fileHit) or as a secret directory subtree via
// childRel + "/" + subtreeProbe (dirHit).
func matchSecretSymlink(m policy.Matcher, patterns []string, childRel string) (fileHit, dirHit bool, calls uint64, err error) {
	fileHit, fileCalls, err := matchSecretPathAnyFold(m, patterns, childRel)
	if err != nil || fileHit {
		return fileHit, false, fileCalls, err
	}
	dirHit, dirCalls, err := matchSecretPathAnyFold(m, patterns, childRel+"/"+subtreeProbe)
	if err != nil {
		return false, false, fileCalls + dirCalls, err
	}
	return false, dirHit, fileCalls + dirCalls, nil
}

// classifySecretSymlink classifies a symlink entry at childRel/childPath using
// matchSecretSymlink. It returns matched=true when either fileHit or dirHit
// matched, along with the number of matcher invocations performed.
func classifySecretSymlink(m policy.Matcher, patterns []string, childRel, childPath string) (match secretSymlinkMatch, matched bool, calls uint64, err error) {
	fileHit, dirHit, calls, err := matchSecretSymlink(m, patterns, childRel)
	if err != nil {
		return secretSymlinkMatch{}, false, calls, err
	}
	if fileHit {
		return secretSymlinkMatch{path: childPath, fileHit: true}, true, calls, nil
	}
	if dirHit {
		return secretSymlinkMatch{path: childPath, fileHit: false}, true, calls, nil
	}
	return secretSymlinkMatch{}, false, calls, nil
}

// resolveSecretSymlink resolves a matched secret symlink into a denied file or
// directory path. Dangling symlinks are denied by their link path as files.
// A symlink that only matched via subtreeProbe (fileHit == false) is skipped
// when its target is not a directory.
func resolveSecretSymlink(link secretSymlinkMatch) (resolved string, isDir, ok bool, err error) {
	target, lErr := filepath.EvalSymlinks(link.path)
	if lErr != nil {
		return link.path, false, true, nil //nolint:nilerr // a link that does not resolve (dangling, a loop, an unreadable step) has no target to deny, so the link itself is the path refused
	}
	info, sErr := os.Stat(target)
	if sErr != nil {
		return "", false, false, sErr
	}
	if !link.fileHit && !info.IsDir() {
		return "", false, false, nil
	}
	return target, info.IsDir(), true, nil
}

// discoverWorkspaceSecrets resolves the effective secret scan root (preferring
// gitRepoRoot over worktreeRoot when present) and discovers secret files and
// directories beneath it.
func discoverWorkspaceSecrets(
	ctx context.Context,
	worktreeRoot, gitRepoRoot string,
	m policy.Matcher,
	opts SecretWalkOptions,
) (files, dirs []string, err error) {
	scanRoot := strings.TrimSpace(gitRepoRoot)
	if scanRoot == "" {
		scanRoot = worktreeRoot
	}
	return FindSecretPathsWithOptions(ctx, scanRoot, m, opts)
}

// discoverExtraWritableRootSecrets scans extra writable roots that lie outside
// skipRoots and returns discovered secret files and directories.
func discoverExtraWritableRootSecrets(
	ctx context.Context,
	skipRoots []string,
	writableRoots []string,
	m policy.Matcher,
	opts SecretWalkOptions,
) (files, dirs []string, err error) {
	for _, extra := range dedupeSorted(writableRoots) {
		if extra == "" || isPathWithinAny(extra, skipRoots) {
			continue
		}
		if info, statErr := os.Stat(extra); statErr == nil && info.IsDir() {
			extraFiles, extraDirs, eErr := FindSecretPathsWithOptions(ctx, extra, m, opts)
			if eErr != nil {
				return nil, nil, eErr
			}
			files = append(files, extraFiles...)
			dirs = append(dirs, extraDirs...)
		}
	}
	return files, dirs, nil
}

// mergeSecretPaths combines explicit and discovered secret path slices into a
// deterministic, deduplicated, sorted slice without mutating either input.
func mergeSecretPaths(explicit, discovered []string) []string {
	if len(explicit) == 0 && len(discovered) == 0 {
		return nil
	}
	combined := make([]string, 0, len(explicit)+len(discovered))
	combined = append(combined, explicit...)
	combined = append(combined, discovered...)
	return dedupeSorted(combined)
}

func protectedGitPaths(spec WorkspaceSpec) (dirs, files []string) {
	return protectedGitPathsForInput(gitBoundaryInputFromWorkspace(spec))
}

func protectedGitPathsForInput(spec GitBoundaryInput) (dirs, files []string) {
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
	if repoRoot := gitRepoRootOfInput(spec); repoRoot != "" {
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

// BuildGitBoundaryPlan computes the read-only overlays required to protect git
// metadata directories, hooks, modules, core.hooksPath, config files, and .git
// pointer files. It is pure with respect to the host filesystem (never creating
// files or directories) and fails closed on any absent or symlinked writable
// git path outside a read-only parent overlay.
func BuildGitBoundaryPlan(spec GitBoundaryInput, writableRoots []string) (GitBoundaryPlan, error) {
	gitProtectedDirs, gitProtectedFiles := protectedGitPathsForInput(spec)
	repoDotGit := ""
	if repoRoot := gitRepoRootOfInput(spec); repoRoot != "" {
		repoDotGit = filepath.Join(repoRoot, ".git")
	}
	hasGitRepo := spec.GitDir != "" || spec.GitCommonDir != "" || spec.GitPointerFile
	if !hasGitRepo && repoDotGit != "" {
		if _, err := os.Lstat(repoDotGit); err == nil {
			hasGitRepo = true
		}
	}

	var plan GitBoundaryPlan
	var roProtected []string
	mountedFiles := map[string]bool{}

	// First, if repoDotGit is an existing non-symlink file (e.g. linked worktree
	// pointer file), bind-mount it read-only before inspecting children under it.
	if repoDotGit != "" {
		if info, err := os.Lstat(repoDotGit); err == nil && !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			if spec.GitPointerFile {
				// Preserve readable gitdir: content while making the pointer file read-only.
				plan.ReadOnlyFileBinds = append(plan.ReadOnlyFileBinds, GitBoundaryBind{
					Source: repoDotGit,
					Target: repoDotGit,
				})
			} else {
				plan.ReadOnlyFileBinds = append(plan.ReadOnlyFileBinds, GitBoundaryBind{
					Source: "/dev/null",
					Target: repoDotGit,
				})
			}
			roProtected = append(roProtected, repoDotGit)
			mountedFiles[repoDotGit] = true
		}
	}

	// Overlay existing git metadata directories that lie inside writable mounts
	// read-only so absent children (hooks, modules, config.worktree, commondir,
	// etc.) cannot be created without mutating the host repository.
	for _, metaDir := range dedupeSorted([]string{repoDotGit, spec.GitDir, spec.GitCommonDir}) {
		if !isPathWithinAny(metaDir, writableRoots) || isPathWithinAny(metaDir, roProtected) {
			continue
		}
		if info, err := os.Lstat(metaDir); err == nil && info.IsDir() {
			plan.ReadOnlyDirBinds = append(plan.ReadOnlyDirBinds, metaDir)
			roProtected = append(roProtected, metaDir)
		}
	}

	isSyntheticNonGitPath := func(p string) bool {
		return !hasGitRepo && repoDotGit != "" && isPathWithin(p, repoDotGit)
	}

	for _, hdir := range gitProtectedDirs {
		info, err := os.Lstat(hdir)
		if err == nil {
			switch {
			case info.IsDir():
				plan.ReadOnlyTmpfsDirs = append(plan.ReadOnlyTmpfsDirs, hdir)
				roProtected = append(roProtected, hdir)
				continue
			case info.Mode()&os.ModeSymlink == 0:
				plan.ReadOnlyFileBinds = append(plan.ReadOnlyFileBinds, GitBoundaryBind{
					Source: "/dev/null",
					Target: hdir,
				})
				roProtected = append(roProtected, hdir)
				continue
			}
		}
		if isPathWithinAny(hdir, roProtected) || !isPathWithinAny(hdir, writableRoots) || isSyntheticNonGitPath(hdir) {
			continue
		}
		if err != nil {
			return GitBoundaryPlan{}, fmt.Errorf("sandbox: cannot protect absent writable git path %q without mutating host workspace: %w", hdir, err)
		}
		return GitBoundaryPlan{}, fmt.Errorf("sandbox: cannot protect symlinked writable git path %q", hdir)
	}

	for _, cfgFile := range gitProtectedFiles {
		if mountedFiles[cfgFile] {
			continue
		}
		info, err := os.Lstat(cfgFile)
		if err == nil {
			switch {
			case !info.IsDir() && info.Mode()&os.ModeSymlink == 0:
				plan.ReadOnlyFileBinds = append(plan.ReadOnlyFileBinds, GitBoundaryBind{
					Source: "/dev/null",
					Target: cfgFile,
				})
				roProtected = append(roProtected, cfgFile)
				continue
			case info.IsDir():
				plan.ReadOnlyTmpfsDirs = append(plan.ReadOnlyTmpfsDirs, cfgFile)
				roProtected = append(roProtected, cfgFile)
				continue
			}
		}
		if isPathWithinAny(cfgFile, roProtected) || !isPathWithinAny(cfgFile, writableRoots) || isSyntheticNonGitPath(cfgFile) {
			continue
		}
		if err != nil {
			return GitBoundaryPlan{}, fmt.Errorf("sandbox: cannot protect absent writable git path %q without mutating host workspace: %w", cfgFile, err)
		}
		return GitBoundaryPlan{}, fmt.Errorf("sandbox: cannot protect symlinked writable git path %q", cfgFile)
	}

	return plan, nil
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

func isPathWithinAny(path string, roots []string) bool {
	if path == "" {
		return false
	}
	for _, root := range roots {
		if isPathWithin(path, root) {
			return true
		}
	}
	return false
}

func isPathWithin(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	if isCleanedPathWithin(filepath.Clean(path), filepath.Clean(root)) {
		return true
	}
	return isCleanedPathWithin(resolveExistingPrefix(path), resolveExistingPrefix(root))
}

func isCleanedPathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func relPathWithin(target, root string) (string, error) {
	if target == "" || root == "" {
		return "", errors.New("sandbox: empty path")
	}
	cleanTarget := filepath.Clean(target)
	cleanRoot := filepath.Clean(root)
	if isCleanedPathWithin(cleanTarget, cleanRoot) {
		return filepath.Rel(cleanRoot, cleanTarget)
	}
	resTarget := resolveExistingPrefix(target)
	resRoot := resolveExistingPrefix(root)
	if isCleanedPathWithin(resTarget, resRoot) {
		return filepath.Rel(resRoot, resTarget)
	}
	return "", fmt.Errorf("sandbox: path %q is not within %q", target, root)
}

// resolveExistingPrefix resolves symlinks on the longest existing ancestor of
// path and re-attaches any nonexistent trailing components so containment checks
// remain accurate when an absent path traverses a symlinked parent directory.
func resolveExistingPrefix(path string) string {
	cur := filepath.Clean(path)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(path)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// normalizeDenyPaths validates and canonicalizes custom DenyRead/DenyWrite
// path entries against worktreeRoot and homeDir. It rejects empty entries,
// invalid UTF-8, NUL or control characters, unsupported glob syntax, relative
// traversals escaping worktreeRoot, symlink targets, and symlink escapes.
func normalizeDenyPaths(kind string, rawPaths []string, worktreeRoot, homeDir string) ([]string, error) {
	if len(rawPaths) == 0 {
		return nil, nil
	}
	cleanWorktree := filepath.Clean(worktreeRoot)
	canonWorktree := resolveExistingPrefix(cleanWorktree)

	out := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		if !utf8.ValidString(raw) {
			return nil, fmt.Errorf("sandbox: %s path %q is not valid UTF-8", kind, raw)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("sandbox: %s path must not be empty", kind)
		}
		for _, r := range trimmed {
			if r == 0 || r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("sandbox: %s path %q contains NUL or control character", kind, raw)
			}
		}
		if strings.ContainsAny(trimmed, "*?[]") {
			return nil, fmt.Errorf("sandbox: %s path %q contains unsupported glob syntax", kind, raw)
		}

		candidate := trimmed
		if candidate == "~" || strings.HasPrefix(candidate, "~/") || strings.HasPrefix(candidate, "~\\") {
			if strings.TrimSpace(homeDir) == "" {
				return nil, fmt.Errorf("sandbox: %s path %q cannot expand '~' without a home directory", kind, raw)
			}
			if candidate == "~" {
				candidate = homeDir
			} else {
				candidate = filepath.Join(homeDir, candidate[2:])
			}
		}

		var full string
		if filepath.IsAbs(candidate) {
			full = filepath.Clean(candidate)
		} else {
			cleanedRel := filepath.Clean(candidate)
			if cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("sandbox: relative %s path %q escapes worktree root", kind, raw)
			}
			full = filepath.Join(canonWorktree, cleanedRel)
		}

		// If full uses the uncanonicalized worktreeRoot prefix (e.g. /var -> /private/var),
		// normalize the worktree prefix so intermediate-component symlink checks apply
		// strictly inside the worktree.
		inWorktree := false
		if isCleanedPathWithin(full, canonWorktree) {
			inWorktree = true
		} else if cleanWorktree != canonWorktree && isCleanedPathWithin(full, cleanWorktree) {
			if rel, err := filepath.Rel(cleanWorktree, full); err == nil {
				full = filepath.Join(canonWorktree, rel)
				inWorktree = true
			}
		}

		// Reject symlinked target directly.
		if info, err := os.Lstat(full); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("sandbox: %s path %q must not be a symlink", kind, raw)
		}

		if inWorktree {
			// Walk every path component under canonWorktree to reject any symlink
			// traversal or symlink escape inside the workspace.
			rel, err := filepath.Rel(canonWorktree, full)
			if err != nil {
				return nil, fmt.Errorf("sandbox: resolving %s path %q: %w", kind, raw, err)
			}
			if rel != "." {
				cur := canonWorktree
				for _, seg := range strings.Split(rel, string(filepath.Separator)) {
					cur = filepath.Join(cur, seg)
					if info, lErr := os.Lstat(cur); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
						return nil, fmt.Errorf("sandbox: %s path %q traverses symlink %q", kind, raw, cur)
					}
				}
			}
		}

		canon := resolveExistingPrefix(full)
		if inWorktree && !isCleanedPathWithin(canon, canonWorktree) {
			return nil, fmt.Errorf("sandbox: %s path %q escapes worktree via symlink to %q", kind, raw, canon)
		}
		out = append(out, canon)
	}
	return dedupeSorted(out), nil
}

// classifyDenyPathsForSBPL splits validated canonical deny paths into existing
// non-directory files (matched with SBPL literal) and directories or absent
// paths (matched with SBPL subpath so future creation is also blocked).
func classifyDenyPathsForSBPL(paths []string) (files, dirs []string) {
	for _, p := range paths {
		if info, err := os.Lstat(p); err == nil && !info.IsDir() {
			files = append(files, p)
		} else {
			dirs = append(dirs, p)
		}
	}
	return files, dirs
}
