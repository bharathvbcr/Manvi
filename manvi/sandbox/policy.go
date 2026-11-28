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
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// IsolationPosture names the three ordered isolation tiers.
type IsolationPosture string

const (
	PostureNative    IsolationPosture = "native"
	PostureContained IsolationPosture = "contained"
	PostureContainer IsolationPosture = "container"
)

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

// EgressMode controls outbound network access for an isolated lane.
type EgressMode string

const (
	EgressOpen      EgressMode = "open"
	EgressAllowlist EgressMode = "allowlist"
	EgressDenyAll   EgressMode = "deny_all"
)

// EgressPolicy configures outbound network filtering and credential injection.
type EgressPolicy struct {
	Mode                    EgressMode `json:"mode"`
	AllowedDomains          []string   `json:"allowed_domains,omitempty"`
	DenyRawIPs              bool       `json:"deny_raw_ips"`
	InjectCredentialOrigins []string   `json:"inject_credential_origins,omitempty"`
}

// ResourceLimits bounds memory, CPU, and PID usage for container lanes.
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
	subtreeProbe       = ".manvi-containment-probe"
)

var (
	// ErrNestedSandbox is returned when a caller attempts to wrap a provider
	// that already owns its own OS sandbox inside Seatbelt or bwrap.
	ErrNestedSandbox = errors.New("sandbox: refusing to nest OS sandbox over provider-owned sandbox")
	// ErrUnsupportedOS is returned on platforms without local OS workspace sandboxing.
	ErrUnsupportedOS = errors.New("sandbox: local OS containment is unsupported on this OS")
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
		".config/waylode",
		".local/share/waylode",
		"Library/Application Support/GitPulse",
		".config/gitpulse",
	}
}

// ProtectedGitAdminRelPaths returns the git admin paths protected against
// tampering in contained mode.
func ProtectedGitAdminRelPaths() []string {
	return []string{
		".git/hooks",
		".git/config",
		"hooks",
		"config",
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

// WorkspaceSpec configures OS-level workspace containment for sandbox-less
// tools and shells.
type WorkspaceSpec struct {
	// Provider, if set to codex/claude/agy, causes WrapCommand to refuse
	// wrapping so OS sandboxes are never nested over provider sandboxes.
	Provider string
	// WorktreeRoot is the lane's writable repository checkout.
	WorktreeRoot string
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
	// GitDir and GitCommonDir protect hooks and config in standalone repos and
	// linked worktrees. Resolved automatically when empty.
	GitDir       string
	GitCommonDir string
	// DenyNetwork disables outbound networking (on Seatbelt, unless ProxyPort > 0;
	// on Linux bwrap, adds --unshare-net).
	DenyNetwork bool
	// ProxyPort, when > 0 on Seatbelt, limits outbound TCP to localhost:<ProxyPort>.
	ProxyPort int
}

// PrepareWorkspaceSpec resolves symlinks, git admin paths, and repository secret
// paths for spec.
func PrepareWorkspaceSpec(ctx context.Context, spec WorkspaceSpec, m policy.Matcher) (WorkspaceSpec, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return WorkspaceSpec{}, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if strings.TrimSpace(spec.WorktreeRoot) == "" {
		return WorkspaceSpec{}, errors.New("sandbox: worktree root is required")
	}
	realRoot, err := filepath.EvalSymlinks(spec.WorktreeRoot)
	if err != nil {
		return WorkspaceSpec{}, fmt.Errorf("sandbox: resolving worktree %s: %w", spec.WorktreeRoot, err)
	}
	spec.WorktreeRoot = realRoot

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
		gitDir, commonDir, _, gErr := ResolveGitPaths(spec.WorktreeRoot)
		if gErr == nil {
			spec.GitDir = gitDir
			spec.GitCommonDir = commonDir
		}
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

// BuildSeatbeltProfile renders a macOS SBPL profile that:
//   - Restricts writes to WorktreeRoot + TmpDir (+ /dev/null, /dev/zero, /dev/tty, /dev/fd)
//   - Denies reads of sensitive $HOME paths and repository secrets (without blocking Keychain)
//   - Denies writes, unlinks, links, and clones of .git/hooks|config and <git-common-dir>/hooks|config
//   - Optionally restricts network to localhost:<ProxyPort> or denies network completely
func BuildSeatbeltProfile(spec WorkspaceSpec) (string, error) {
	if spec.WorktreeRoot == "" {
		return "", errors.New("sandbox: worktree root is required for seatbelt profile")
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

	// Deny writes/unlinks/links/clones on .git/hooks|config and <git-common-dir>/hooks|config.
	gitHookDirs, gitConfigFiles, gitProtectedParents := protectedGitPaths(spec)
	if len(gitHookDirs)+len(gitConfigFiles) > 0 {
		if err := writeSBPLRule(&b, "file-write* file-write-unlink file-link file-clone", gitConfigFiles, gitHookDirs); err != nil {
			return "", err
		}
	}
	if len(gitProtectedParents) > 0 {
		if err := writeSBPLRule(&b, "file-write-unlink file-clone", gitProtectedParents, nil); err != nil {
			return "", err
		}
	}

	// Network restriction.
	if spec.ProxyPort > 0 {
		b.WriteString("(deny network*)\n")
		b.WriteString("(allow network-outbound (remote ip " + `"localhost:` + strconv.Itoa(spec.ProxyPort) + `"` + "))\n")
	} else if spec.DenyNetwork {
		b.WriteString("(deny network*)\n")
	}

	if b.Len() > maxProfileBytes {
		return "", fmt.Errorf("sandbox: seatbelt profile size %d exceeds %d byte bound", b.Len(), maxProfileBytes)
	}
	return b.String(), nil
}

// BuildBwrapArgs builds Linux bubblewrap argv flags (before "-- <cmd>") for
// workspace containment.
func BuildBwrapArgs(spec WorkspaceSpec) ([]string, error) {
	if spec.WorktreeRoot == "" {
		return nil, errors.New("sandbox: worktree root is required for bwrap")
	}
	args := []string{
		"--ro-bind", "/", "/",
		"--dev", "/dev",
		"--proc", "/proc",
		"--bind", spec.WorktreeRoot, spec.WorktreeRoot,
	}
	if spec.TmpDir != "" && spec.TmpDir != spec.WorktreeRoot {
		args = append(args, "--bind", spec.TmpDir, spec.TmpDir)
	}

	// Hide sensitive $HOME directories with empty tmpfs mounts.
	for _, hdir := range protectedHomePaths(spec.HomeDir) {
		args = append(args, "--tmpfs", hdir)
	}

	// Hide repository secret directories with empty tmpfs mounts and secret
	// files with read-only /dev/null overlays.
	for _, sdir := range dedupeSorted(spec.RepoSecretDirs) {
		args = append(args, "--tmpfs", sdir, "--remount-ro", sdir)
	}
	for _, sfile := range dedupeSorted(spec.RepoSecretFiles) {
		args = append(args, "--ro-bind", "/dev/null", sfile)
	}

	// Overlay .git/hooks|config and <git-common-dir>/hooks|config read-only empty.
	gitHookDirs, gitConfigFiles, _ := protectedGitPaths(spec)
	for _, hdir := range gitHookDirs {
		args = append(args, "--tmpfs", hdir, "--remount-ro", hdir)
	}
	for _, cfgFile := range gitConfigFiles {
		args = append(args, "--ro-bind", "/dev/null", cfgFile)
	}

	if spec.DenyNetwork || spec.ProxyPort <= 0 {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--new-session", "--die-with-parent")
	return args, nil
}

// FindSecretPaths enumerates repository paths matching policy.SecretPathPatterns.
func FindSecretPaths(ctx context.Context, root string, m policy.Matcher) (files, dirs []string, err error) {
	if m == nil {
		m = policy.GoMatcher
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving %s: %w", root, err)
	}
	fileSet, dirSet := map[string]bool{}, map[string]bool{}
	matches := func(rel string) (bool, error) { return m.MatchAnyFold(policy.SecretPathPatterns, rel) }
	deny := func(realPath string, isDir bool) {
		if isDir {
			dirSet[realPath] = true
		} else {
			fileSet[realPath] = true
		}
	}

	seen := 0
	walkErr := filepath.WalkDir(realRoot, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return fmt.Errorf("walking %s: %w", path, wErr)
		}
		if seen++; seen > maxContainmentWalk {
			return fmt.Errorf("more than %d entries under %s", maxContainmentWalk, realRoot)
		}
		if seen%1024 == 0 {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
		}
		rel, rErr := filepath.Rel(realRoot, path)
		if rErr != nil || rel == "." {
			return rErr
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			hit, mErr := matches(rel)
			if mErr != nil {
				return mErr
			}
			if !hit {
				return nil
			}
			target, lErr := filepath.EvalSymlinks(path)
			if lErr != nil {
				deny(path, false)
				return nil //nolint:nilerr // dangling link is denied by name
			}
			info, sErr := os.Stat(target)
			if sErr != nil {
				return sErr
			}
			deny(target, info.IsDir())
		case d.IsDir():
			if rel == ".git/objects" {
				return fs.SkipDir
			}
			hit, mErr := matches(rel + "/" + subtreeProbe)
			if mErr != nil {
				return mErr
			}
			if hit {
				deny(path, true)
				return fs.SkipDir
			}
		default:
			hit, mErr := matches(rel)
			if mErr != nil {
				return mErr
			}
			if hit {
				deny(path, false)
			}
		}
		return nil
	})
	if walkErr != nil {
		return nil, nil, fmt.Errorf("enumerating secret files under %s: %w", root, walkErr)
	}
	return sortedMapKeys(fileSet), sortedMapKeys(dirSet), nil
}

// ResolveGitPaths resolves the git directory and git common directory for
// worktreeRoot (handling both regular .git directories and linked worktree .git files).
func ResolveGitPaths(worktreeRoot string) (gitDir, gitCommonDir string, isWorktree bool, err error) {
	realRoot, err := filepath.EvalSymlinks(worktreeRoot)
	if err != nil {
		return "", "", false, err
	}
	dotGit := filepath.Join(realRoot, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return "", "", false, err
	}
	if info.IsDir() {
		return dotGit, dotGit, false, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", "", false, errors.New("sandbox: invalid .git pointer file")
	}
	raw, err := readBoundedRegular(dotGit, 4096)
	if err != nil {
		return "", "", false, err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(raw)), "\n")
	rawDir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return "", "", false, errors.New("sandbox: .git file missing gitdir prefix")
	}
	gdir := strings.TrimSpace(rawDir)
	if gdir == "" {
		return "", "", false, errors.New("sandbox: empty gitdir in .git file")
	}
	if !filepath.IsAbs(gdir) {
		gdir = filepath.Join(realRoot, gdir)
	}
	gdir = filepath.Clean(gdir)
	if resolved, rErr := filepath.EvalSymlinks(gdir); rErr == nil {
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
			if resolved, rErr := filepath.EvalSymlinks(common); rErr == nil {
				common = resolved
			}
		}
	}
	return gdir, common, true, nil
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

func protectedGitPaths(spec WorkspaceSpec) (hookDirs, configFiles, parents []string) {
	addGitRoot := func(dir string) {
		if dir == "" {
			return
		}
		hookDirs = append(hookDirs, filepath.Join(dir, "hooks"))
		configFiles = append(configFiles, filepath.Join(dir, "config"))
		parents = append(parents, dir)
	}
	if spec.WorktreeRoot != "" {
		dotGit := filepath.Join(spec.WorktreeRoot, ".git")
		addGitRoot(dotGit)
	}
	if spec.GitDir != "" {
		addGitRoot(spec.GitDir)
	}
	if spec.GitCommonDir != "" {
		addGitRoot(spec.GitCommonDir)
	}
	return dedupeSorted(hookDirs), dedupeSorted(configFiles), dedupeSorted(parents)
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
