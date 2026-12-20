package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// InternalSandboxExecSubcommand is the hidden internal subcommand used by
// Manvi's native Linux Landlock + seccomp-bpf pre-exec launcher.
const InternalSandboxExecSubcommand = "__sandbox-exec"

// ErrLandlockUnsupported is returned when the host kernel lacks Landlock LSM support.
var ErrLandlockUnsupported = errors.New("sandbox: linux landlock LSM is unavailable on this kernel")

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
// containment policy for spec. It fails closed when:
//   - the provider already owns its own sandbox (never nest),
//   - EgressAllowlist is requested (Landlock cannot isolate TCP egress to a proxy port),
//   - any secret or protected deny-read path lies within an allowed read/write root.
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
		if real, rErr := filepath.EvalSymlinks(p); rErr == nil {
			p = real
		}
		p = filepath.Clean(p)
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

	worktree := filepath.Clean(spec.WorktreeRoot)
	if abs, aErr := filepath.Abs(worktree); aErr == nil {
		worktree = abs
	}
	if worktree == "/" {
		return LandlockPolicy{}, errors.New("sandbox: refusing to allow root directory '/' in landlock")
	}
	if spec.ReadOnly {
		addUnique(roSet, worktree)
	} else {
		addUnique(rwSet, worktree)
		for _, extra := range spec.WritableRoots {
			if strings.TrimSpace(extra) == "" {
				continue
			}
			clean := filepath.Clean(extra)
			if clean == "/" {
				return LandlockPolicy{}, errors.New("sandbox: refusing to allow root directory '/' in writable_roots")
			}
			addUnique(rwSet, clean)
		}
	}

	tmpDir := strings.TrimSpace(spec.TmpDir)
	if tmpDir == "" {
		tmpDir = os.TempDir()
	}
	if tmpDir != "" && filepath.Clean(tmpDir) != "/" {
		addUnique(rwSet, tmpDir)
	}
	for _, devRW := range []string{"/dev/null", "/dev/tty"} {
		if _, statErr := os.Stat(devRW); statErr == nil {
			addUnique(rwSet, devRW)
		}
	}

	// Collect all denied secret paths (explicit repo secrets + protected home dirs).
	var deniedPaths []string
	deniedPaths = append(deniedPaths, spec.RepoSecretFiles...)
	deniedPaths = append(deniedPaths, spec.RepoSecretDirs...)
	homeDir := strings.TrimSpace(spec.HomeDir)
	if homeDir == "" {
		if h, hErr := os.UserHomeDir(); hErr == nil {
			homeDir = h
		}
	}
	if homeDir != "" {
		for _, rel := range DefaultProtectedHomeRelPaths() {
			deniedPaths = append(deniedPaths, filepath.Join(homeDir, rel))
		}
	}

	// Fail closed if ANY denied path is equal to or inside ANY allowed root,
	// because Landlock is allowlist-only and cannot mask files inside an allowed directory.
	allAllowed := make([]string, 0, len(roSet)+len(rwSet))
	for p := range roSet {
		allAllowed = append(allAllowed, p)
	}
	for p := range rwSet {
		allAllowed = append(allAllowed, p)
	}
	slices.Sort(allAllowed)

	for _, denied := range deniedPaths {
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

	return LandlockPolicy{
		ReadOnlyPaths:  roPaths,
		ReadWritePaths: rwPaths,
		DenyAllSockets: egressMode == EgressDenyAll,
		MinABI:         1,
	}, nil
}

// WrapWithLandlockExec builds a WrappedCommand that invokes Manvi's internal
// `__sandbox-exec` pre-exec launcher to apply Landlock filesystem rules and
// (under EgressDenyAll) a seccomp-bpf socket filter before execing argv.
func WrapWithLandlockExec(spec WorkspaceSpec, argv []string, helperLookup func() (string, error)) (*WrappedCommand, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: command argv must not be empty")
	}
	policy, err := BuildLandlockPolicy(spec)
	if err != nil {
		return nil, err
	}
	if helperLookup == nil {
		helperLookup = os.Executable
	}
	helper, err := helperLookup()
	if err != nil {
		return nil, fmt.Errorf("sandbox: resolving landlock pre-exec helper: %w", err)
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return nil, fmt.Errorf("sandbox: encoding landlock policy: %w", err)
	}
	out := make([]string, 0, 5+len(argv))
	out = append(out, helper, InternalSandboxExecSubcommand, "--policy", string(encoded), "--")
	out = append(out, argv...)
	return &WrappedCommand{Argv: out}, nil
}
