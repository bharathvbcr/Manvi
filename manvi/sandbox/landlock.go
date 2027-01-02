package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
)

// InternalSandboxExecSubcommand is the hidden internal subcommand used by
// Manvi's native Linux Landlock + seccomp-bpf pre-exec launcher.
const InternalSandboxExecSubcommand = "__sandbox-exec"

var launcherRegistered atomic.Bool

// RegisterLandlockLauncher declares that this program serves
// InternalSandboxExecSubcommand, so WrapWithLandlockExec may re-execute it.
func RegisterLandlockLauncher() { launcherRegistered.Store(true) }

// ErrLandlockUnsupported is returned when the host kernel lacks Landlock LSM support.
var ErrLandlockUnsupported = errors.New("sandbox: linux landlock LSM is unavailable on this kernel")

// ErrLandlockAsRoot is returned when Landlock would have to contain a command
// that runs as root. Landlock restricts neither changing a file's mode nor
// signalling another process, and root owns the host's system files and
// processes.
var ErrLandlockAsRoot = errors.New("sandbox: refusing linux landlock as root: the command could still change the mode of root's files outside the workspace and signal root's processes; run as an ordinary user, or install or allow bubblewrap")

// ErrLandlockSecretOverlap is returned when a requested secret/deny-read path
// lies inside a Landlock-allowed directory and cannot be excluded without a
// mount namespace.
var ErrLandlockSecretOverlap = errors.New("sandbox: landlock cannot exclude denied path inside allowed root")

// ErrLandlockAllowlistUnsupported is returned when EgressAllowlist is requested
// on a Landlock-only host where pasta+bwrap user namespaces are unavailable.
var ErrLandlockAllowlistUnsupported = errors.New("sandbox: linux allowlist egress requires pasta+bwrap with user namespaces or a Tier 2 OCI container runtime; landlock alone cannot isolate TCP egress to the localhost proxy port")

// LandlockPolicy describes the filesystem allowlist and seccomp socket filter
// applied by the Linux Landlock + seccomp-bpf pre-exec launcher.
type LandlockPolicy struct {
	ReadOnlyPaths  []string `json:"read_only_paths"`
	ReadWritePaths []string `json:"read_write_paths"`
	TmpDir         string   `json:"tmp_dir,omitempty"`
	DenyAllSockets bool     `json:"deny_all_sockets"`
	MinABI         int      `json:"min_abi"`
}

// defaultLandlockReadOnlyRoots are standard read-only system trees allowed for
// executing compilers, shells, and dynamic libraries under Landlock. Neither
// `/` nor `$HOME` is ever added here so protected home directories (`~/.ssh`,
// `~/.aws`, etc.) remain denied by default.
var defaultLandlockReadOnlyRoots = []string{
	"/usr",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/etc",
	"/nix",
	"/run/current-system",
	"/opt",
	"/proc",
	"/sys",
	"/dev/null",
	"/dev/zero",
	"/dev/urandom",
	"/dev/random",
	"/dev/tty",
	"/dev/pts",
	"/dev/fd",
}

// BuildLandlockPolicy constructs and strictly validates a Landlock + seccomp-bpf
// containment policy for spec. It never grants write access to the shared host
// `/tmp` directory (callers should use WrapWithLandlockExec or supply a
// dedicated private TmpDir).
//
// For writable git worktrees containing a top-level `.git` directory or pointer
// file, BuildLandlockPolicy carves the worktree by enumerating top-level entries
// into ReadWritePaths while placing `.git` in ReadOnlyPaths. Because
// WorktreeRoot itself is not granted write access under carving, sandboxed
// processes cannot create new sibling files directly at WorktreeRoot unless the
// worktree runs under bwrap or a Tier 2 container.
//
// BuildLandlockPolicy fails closed when:
//   - the provider already owns its own sandbox (never nest),
//   - EgressAllowlist is requested (Landlock cannot isolate TCP egress to a proxy port),
//   - any secret, protected home directory, or DenyRead path lies within an allowed root,
//   - any DenyWrite or BuildGitBoundaryPlan protected git path lies within a writable root.
func BuildLandlockPolicy(spec WorkspaceSpec) (LandlockPolicy, error) {
	if ProviderHasNativeSandbox(spec.Provider) {
		return LandlockPolicy{}, fmt.Errorf("%w: provider %q manages its own sandbox", ErrNestedSandbox, spec.Provider)
	}
	if strings.TrimSpace(spec.WorktreeRoot) == "" {
		return LandlockPolicy{}, errors.New("sandbox: worktree root is required for landlock")
	}
	egressMode, err := resolveWorkspaceEgress(spec)
	if err != nil {
		return LandlockPolicy{}, err
	}
	if egressMode == EgressAllowlist {
		return LandlockPolicy{}, ErrLandlockAllowlistUnsupported
	}

	roSet := make(map[string]struct{})
	rwSet := make(map[string]struct{})
	addUnique := func(dst map[string]struct{}, p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if abs, aErr := filepath.Abs(p); aErr == nil {
			p = abs
		}
		p = filepath.Clean(resolveExistingPrefix(p))
		if p == "/" {
			return
		}
		dst[p] = struct{}{}
	}

	for _, sysPath := range defaultLandlockReadOnlyRoots {
		if _, statErr := os.Stat(sysPath); statErr == nil {
			addUnique(roSet, sysPath)
		}
	}

	rawWorktree := filepath.Clean(spec.WorktreeRoot)
	if abs, aErr := filepath.Abs(rawWorktree); aErr == nil {
		rawWorktree = abs
	}
	worktree := filepath.Clean(resolveExistingPrefix(rawWorktree))
	if worktree == "/" {
		return LandlockPolicy{}, errors.New("sandbox: refusing to allow root directory '/' in landlock")
	}

	homeDir := strings.TrimSpace(spec.HomeDir)
	if homeDir == "" {
		if h, hErr := os.UserHomeDir(); hErr == nil {
			homeDir = h
		}
	}

	// Populate git boundary metadata when called directly without PrepareWorkspaceSpec.
	spec.WorktreeRoot = worktree
	if spec.GitDir == "" && spec.GitCommonDir == "" {
		if gb, gErr := ResolveGitBoundary(worktree, homeDir); gErr == nil {
			spec.GitRepoRoot = gb.RepoRoot
			spec.GitDir = gb.GitDir
			spec.GitCommonDir = gb.GitCommonDir
			spec.HooksPath = gb.HooksPath
			spec.GitPointerFile = gb.PointerFile
		}
	}
	if spec.GitRepoRoot == "" {
		spec.GitRepoRoot = worktree
	}

	dotGitPath := filepath.Join(worktree, ".git")
	dotGitInfo, dotGitErr := os.Lstat(dotGitPath)
	hasTopLevelDotGit := dotGitErr == nil
	carvedWorktree := false

	if spec.ReadOnly {
		addUnique(roSet, worktree)
	} else {
		if hasTopLevelDotGit {
			if dotGitInfo.Mode()&os.ModeSymlink != 0 {
				return LandlockPolicy{}, fmt.Errorf(
					"%w: symlinked .git path %q cannot be safely carved under landlock; use bwrap or a Tier 2 container",
					ErrLandlockSecretOverlap, dotGitPath,
				)
			}
			// Top-level entry carving: enumerate non-.git entries into ReadWritePaths
			// and keep .git read-only. This prevents creating new sibling files directly
			// at WorktreeRoot unless the worktree uses bwrap or a Tier 2 container.
			entries, readErr := os.ReadDir(worktree)
			if readErr != nil {
				return LandlockPolicy{}, fmt.Errorf("sandbox: enumerating worktree %q for landlock carving: %w", worktree, readErr)
			}
			carvedWorktree = true
			for _, ent := range entries {
				entryPath := filepath.Join(worktree, ent.Name())
				if ent.Name() == ".git" {
					addUnique(roSet, entryPath)
					continue
				}
				info, lstatErr := os.Lstat(entryPath)
				if lstatErr != nil {
					return LandlockPolicy{}, fmt.Errorf("sandbox: inspecting worktree entry %q for landlock carving: %w", entryPath, lstatErr)
				}
				if info.Mode()&os.ModeSymlink != 0 {
					target, symErr := resolveSymlinkTarget(entryPath)
					if symErr != nil {
						return LandlockPolicy{}, fmt.Errorf(
							"%w: top-level symlink %q could not be resolved safely under landlock (%w); use bwrap or a Tier 2 container",
							ErrLandlockSecretOverlap, entryPath, symErr,
						)
					}
					if target == "/" ||
						target == worktree ||
						!pathIsWithin(target, worktree) ||
						pathIsWithin(target, dotGitPath) ||
						isSharedHostTmpDir(target) {
						return LandlockPolicy{}, fmt.Errorf(
							"%w: top-level symlink %q resolves to %q which cannot be safely carved under landlock; use bwrap or a Tier 2 container",
							ErrLandlockSecretOverlap, entryPath, target,
						)
					}
					addUnique(rwSet, target)
					continue
				}
				addUnique(rwSet, entryPath)
			}
		} else {
			addUnique(rwSet, worktree)
		}
		for _, extra := range spec.WritableRoots {
			if strings.TrimSpace(extra) == "" {
				continue
			}
			clean := filepath.Clean(extra)
			if abs, aErr := filepath.Abs(clean); aErr == nil {
				clean = abs
			}
			resolvedExtra := filepath.Clean(resolveExistingPrefix(clean))
			if clean == "/" || resolvedExtra == "/" {
				return LandlockPolicy{}, errors.New("sandbox: refusing to allow root directory '/' in writable_roots")
			}
			if carvedWorktree && resolvedExtra == worktree {
				continue
			}
			addUnique(rwSet, resolvedExtra)
		}
	}

	// Never grant write access to the shared host /tmp directory. Only allow an
	// explicit dedicated private TmpDir (such as the per-run 0700 directory
	// provisioned by WrapWithLandlockExec).
	var effectiveTmpDir string
	if rawTmp := strings.TrimSpace(spec.TmpDir); rawTmp != "" && !isSharedHostTmpDir(rawTmp) {
		resolvedTmp := filepath.Clean(resolveExistingPrefix(rawTmp))
		if abs, aErr := filepath.Abs(resolvedTmp); aErr == nil {
			resolvedTmp = filepath.Clean(resolveExistingPrefix(abs))
		}
		if resolvedTmp != "/" && !isSharedHostTmpDir(resolvedTmp) {
			addUnique(rwSet, resolvedTmp)
			effectiveTmpDir = resolvedTmp
		}
	}
	for _, devRW := range []string{"/dev/null", "/dev/tty"} {
		if _, statErr := os.Stat(devRW); statErr == nil {
			addUnique(rwSet, devRW)
		}
	}

	roPaths := make([]string, 0, len(roSet))
	for p := range roSet {
		roPaths = append(roPaths, p)
	}
	slices.Sort(roPaths)

	rwPaths := make([]string, 0, len(rwSet))
	for p := range rwSet {
		rwPaths = append(rwPaths, p)
	}
	slices.Sort(rwPaths)

	allAllowed := make([]string, 0, len(roPaths)+len(rwPaths))
	allAllowed = append(allAllowed, roPaths...)
	allAllowed = append(allAllowed, rwPaths...)
	slices.Sort(allAllowed)

	// Collect all read-denied paths: explicit repo secrets, protected home dirs,
	// and normalized spec.DenyRead entries.
	var readDeniedPaths []string
	readDeniedPaths = append(readDeniedPaths, spec.RepoSecretFiles...)
	readDeniedPaths = append(readDeniedPaths, spec.RepoSecretDirs...)
	if homeDir != "" {
		for _, rel := range DefaultProtectedHomeRelPaths() {
			readDeniedPaths = append(readDeniedPaths, filepath.Join(homeDir, rel))
		}
	}
	if len(spec.DenyRead) > 0 {
		denyReadPaths, dErr := normalizeDenyPaths("deny_read", spec.DenyRead, rawWorktree, homeDir)
		if dErr != nil {
			return LandlockPolicy{}, dErr
		}
		readDeniedPaths = append(readDeniedPaths, denyReadPaths...)
	}

	// Fail closed if ANY read-denied path is equal to or inside ANY allowed root,
	// because Landlock is allowlist-only and cannot mask files inside an allowed directory.
	for _, denied := range readDeniedPaths {
		denied = strings.TrimSpace(denied)
		if denied == "" {
			continue
		}
		for _, allowed := range allAllowed {
			if pathIsWithin(denied, allowed) {
				return LandlockPolicy{}, fmt.Errorf(
					"%w: denied path %q falls within allowed root %q; use bwrap or a Tier 2 container for mount-namespace masking",
					ErrLandlockSecretOverlap, denied, allowed,
				)
			}
		}
	}

	// Collect all write-denied paths: normalized spec.DenyWrite entries and
	// protected git boundary paths.
	var writeDeniedPaths []string
	if len(spec.DenyWrite) > 0 {
		denyWritePaths, dErr := normalizeDenyPaths("deny_write", spec.DenyWrite, rawWorktree, homeDir)
		if dErr != nil {
			return LandlockPolicy{}, dErr
		}
		writeDeniedPaths = append(writeDeniedPaths, denyWritePaths...)
	}

	gitInput := gitBoundaryInputFromWorkspace(spec)
	gitPlan, gErr := BuildGitBoundaryPlan(gitInput, rwPaths)
	if gErr != nil {
		return LandlockPolicy{}, fmt.Errorf(
			"%w: %w; use bwrap or a Tier 2 container for mount-namespace git boundary protection",
			ErrLandlockSecretOverlap, gErr,
		)
	}
	writeDeniedPaths = append(writeDeniedPaths, gitPlan.ReadOnlyDirBinds...)
	writeDeniedPaths = append(writeDeniedPaths, gitPlan.ReadOnlyTmpfsDirs...)
	for _, bind := range gitPlan.ReadOnlyFileBinds {
		writeDeniedPaths = append(writeDeniedPaths, bind.Target)
	}
	hasGitRepo := spec.GitDir != "" || spec.GitCommonDir != "" || spec.GitPointerFile || hasTopLevelDotGit
	if hasGitRepo {
		gitDirs, gitFiles := protectedGitPathsForInput(gitInput)
		writeDeniedPaths = append(writeDeniedPaths, gitDirs...)
		writeDeniedPaths = append(writeDeniedPaths, gitFiles...)
	} else if spec.HooksPath != "" {
		writeDeniedPaths = append(writeDeniedPaths, spec.HooksPath)
	}

	// Fail closed if ANY write-denied or git-protected path falls within ANY
	// writable root after carving.
	for _, denied := range writeDeniedPaths {
		denied = strings.TrimSpace(denied)
		if denied == "" {
			continue
		}
		for _, allowed := range rwPaths {
			if pathIsWithin(denied, allowed) {
				return LandlockPolicy{}, fmt.Errorf(
					"%w: write-protected path %q falls within writable root %q; use bwrap or a Tier 2 container for mount-namespace masking",
					ErrLandlockSecretOverlap, denied, allowed,
				)
			}
		}
	}

	return LandlockPolicy{
		ReadOnlyPaths:  roPaths,
		ReadWritePaths: rwPaths,
		TmpDir:         effectiveTmpDir,
		DenyAllSockets: egressMode == EgressDenyAll,
		MinABI:         1,
	}, nil
}

// resolveSymlinkTarget resolves a symlink to its canonical target path.
// Existing targets are resolved via filepath.EvalSymlinks; dangling targets are
// followed across symlink hops (bounded to prevent loops) and canonicalized via
// resolveExistingPrefix so containment checks see the true destination rather
// than the link's own parent directory.
func resolveSymlinkTarget(path string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved), nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	const maxSymlinkHops = 40
	cur := filepath.Clean(path)
	for range maxSymlinkHops {
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				resolved := filepath.Clean(resolveExistingPrefix(cur))
				if abs, aErr := filepath.Abs(resolved); aErr == nil {
					resolved = filepath.Clean(abs)
				}
				return resolved, nil
			}
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			return filepath.Clean(resolved), nil
		}
		rawTarget, err := os.Readlink(cur)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(rawTarget) {
			rawTarget = filepath.Join(filepath.Dir(cur), rawTarget)
		}
		cur = filepath.Clean(rawTarget)
	}
	return "", fmt.Errorf("too many symbolic links resolving %q", path)
}

// setEnvVar returns a copy of env with key set to value, replacing any existing
// entries for key.
func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	out = append(out, prefix+value)
	return out
}

// WrapWithLandlockExec builds a WrappedCommand that invokes Manvi's internal
// `__sandbox-exec` pre-exec launcher to apply Landlock filesystem rules and
// (under EgressDenyAll) a seccomp-bpf socket filter before execing argv.
//
// When spec.TmpDir is empty or refers to the shared host `/tmp`, WrapWithLandlockExec
// provisions a per-run `0700` private temporary directory, binds it into the
// Landlock policy and child `TMPDIR`, and attaches a cleanup hook removed by
// WrappedCommand.Close() / WrappedCommand.Cleanup().
func WrapWithLandlockExec(spec WorkspaceSpec, argv []string, helperLookup func() (string, error)) (*WrappedCommand, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}

	var cleanup func() error
	needsPrivateTmp := isSharedHostTmpDir(spec.TmpDir)
	if !needsPrivateTmp {
		if rawTmp := strings.TrimSpace(spec.TmpDir); rawTmp != "" && isSharedHostTmpDir(resolveExistingPrefix(rawTmp)) {
			needsPrivateTmp = true
		}
	}
	if needsPrivateTmp {
		privateTmp, err := os.MkdirTemp("", "manvi-landlock-tmp-")
		if err != nil {
			return nil, fmt.Errorf("sandbox: creating private landlock tmpdir: %w", err)
		}
		if err := os.Chmod(privateTmp, 0o700); err != nil {
			_ = os.RemoveAll(privateTmp)
			return nil, fmt.Errorf("sandbox: setting permissions on private landlock tmpdir: %w", err)
		}
		if realTmp, rErr := filepath.EvalSymlinks(privateTmp); rErr == nil {
			privateTmp = realTmp
		}
		spec.TmpDir = privateTmp
		cleanup = func() error { return os.RemoveAll(privateTmp) }
	}
	fail := func(err error) (*WrappedCommand, error) {
		if cleanup != nil {
			_ = cleanup()
		}
		return nil, err
	}

	policy, err := BuildLandlockPolicy(spec)
	if err != nil {
		return fail(err)
	}
	if helperLookup == nil {
		if !launcherRegistered.Load() {
			return fail(fmt.Errorf("sandbox: this program does not serve %s, so it cannot be its own landlock launcher; install bubblewrap", InternalSandboxExecSubcommand))
		}
		helperLookup = os.Executable
	}
	helper, err := helperLookup()
	if err != nil {
		return fail(fmt.Errorf("sandbox: resolving landlock pre-exec helper: %w", err))
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return fail(fmt.Errorf("sandbox: encoding landlock policy: %w", err))
	}
	out := make([]string, 0, 5+len(argv))
	out = append(out, helper, InternalSandboxExecSubcommand, "--policy", string(encoded), "--")
	out = append(out, argv...)
	return &WrappedCommand{
		Argv:    out,
		cleanup: cleanup,
	}, nil
}
