package devcouncil

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// Values of Deps.ExecContainment, which is the operator's
// harness.exec_containment. The empty string is off.
const (
	ContainmentOff       = "off"
	ContainmentSecrets   = "secrets"
	ContainmentWorkspace = "workspace"
)

// sandboxExecPath is where macOS ships sandbox-exec. It is a fixed absolute
// path, never looked up on PATH: the child environment's PATH is the
// repository's to influence, and a PATH hit would be a binary the agent can
// write standing in for the thing that is supposed to contain it.
const sandboxExecPath = "/usr/bin/sandbox-exec"

// containmentLookup reports the sandbox launcher this host has, or why it has
// none. It is a variable so a test can stand in for a host without one; the
// production answer is only ever the macOS one.
var containmentLookup = func() (string, error) {
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("sandbox-exec exists only on macOS and this host is %s", runtime.GOOS)
	}
	info, err := os.Stat(sandboxExecPath)
	if err != nil {
		return "", fmt.Errorf("%s is missing: %w", sandboxExecPath, err)
	}
	if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable file", sandboxExecPath)
	}
	return sandboxExecPath, nil
}

// maxProfileBytes keeps the profile, which travels as one argv element, well
// inside macOS's 1 MiB ARG_MAX.
const maxProfileBytes = 256 * 1024

// secretDenials are the real paths a contained command may not read.
type secretDenials struct {
	literals, subpaths []string
}

// seatbeltProfileCache caches the rendered Seatbelt SBPL profile keyed by the
// SecretPathCache revision so repeated commands with an unchanged secret set
// skip re-rendering the profile string.
type seatbeltProfileCache struct {
	mu      sync.Mutex
	rev     uint64
	profile string
	builds  atomic.Uint64
}

func (p *seatbeltProfileCache) render(rev uint64, denials secretDenials) (string, error) {
	if p == nil || rev == 0 {
		return seatbeltProfile(denials)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rev == rev && p.profile != "" {
		return p.profile, nil
	}
	rendered, err := seatbeltProfile(denials)
	if err != nil {
		return "", err
	}
	p.rev = rev
	p.profile = rendered
	p.builds.Add(1)
	return rendered, nil
}

// containArgv wraps argv so it runs under a seatbelt profile that denies
// reading the repository's secret files, or says why it cannot. It never
// returns an uncontained argv alongside a nil error: a caller that gets an
// error must not run the command.
func containArgv(ctx context.Context, root string, m policy.Matcher, allowPaths, argv []string) ([]string, error) {
	return containArgvWithCache(ctx, root, m, allowPaths, argv, nil, nil)
}

func containArgvWithCache(
	ctx context.Context,
	root string,
	m policy.Matcher,
	allowPaths []string,
	argv []string,
	cache *sandbox.SecretPathCache,
	profCache *seatbeltProfileCache,
) ([]string, error) {
	launcher, err := containmentLookup()
	if err != nil {
		return nil, err
	}
	files, dirs, rev, err := discoverSecrets(ctx, root, m, allowPaths, cache)
	if err != nil {
		return nil, err
	}
	profile, err := profCache.render(rev, secretDenials{literals: files, subpaths: dirs})
	if err != nil {
		return nil, err
	}
	return append([]string{launcher, "-p", profile}, argv...), nil
}

// findSecretDenials enumerates, under root, what policy.SecretPathPatterns
// names, delegating the tree walk to sandbox.FindSecretPaths so secret path
// discovery has one owner across containment modes, then excluding any
// operator-allowlisted repo-relative paths.
func findSecretDenials(ctx context.Context, root string, m policy.Matcher, allowPaths []string) (secretDenials, error) {
	files, dirs, _, err := discoverSecrets(ctx, root, m, allowPaths, nil)
	if err != nil {
		return secretDenials{}, err
	}
	return secretDenials{literals: files, subpaths: dirs}, nil
}

// discoverSecrets enumerates the secret files and directories under root,
// through cache when one is supplied, and removes operator-allowlisted paths.
// The returned revision keys seatbeltProfileCache; it is zero (never cached)
// when no cache is in use or an allowlist expanded secret directories, because
// that expansion reads the tree outside the cache's change tracking.
func discoverSecrets(ctx context.Context, root string, m policy.Matcher, allowPaths []string, cache *sandbox.SecretPathCache) (files, dirs []string, rev uint64, err error) {
	resolvedAllow, err := resolveContainmentAllowPaths(root, allowPaths)
	if err != nil {
		return nil, nil, 0, err
	}
	if cache != nil {
		files, dirs, rev, err = cache.FindSecretPathsWithRevision(ctx, root, m)
	} else {
		files, dirs, err = sandbox.FindSecretPaths(ctx, root, m)
	}
	if err != nil {
		return nil, nil, 0, err
	}
	gitConfigs, err := discoverGitConfigPaths(root)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(gitConfigs) > 0 {
		fileSet := make(map[string]bool, len(files)+len(gitConfigs))
		for _, f := range files {
			fileSet[f] = true
		}
		for _, f := range gitConfigs {
			fileSet[f] = true
		}
		files = sortedPaths(fileSet)
		if rev != 0 {
			rev = mixPathsRevision(rev, gitConfigs)
		}
	}
	if len(resolvedAllow) > 0 {
		rev = 0
	}
	files, dirs, err = filterAllowedSecrets(files, dirs, resolvedAllow)
	if err != nil {
		return nil, nil, 0, err
	}
	return files, dirs, rev, nil
}

// mixPathsRevision folds extra discovered paths into a non-zero cache revision
// so seatbeltProfileCache still hits when the set is unchanged and invalidates
// if any git config path appears, disappears, or changes.
func mixPathsRevision(rev uint64, paths []string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	for i := range 8 {
		buf[i] = byte(rev >> (8 * i))
	}
	_, _ = h.Write(buf[:])
	for _, p := range paths {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(p))
	}
	out := h.Sum64()
	if out == 0 {
		return 1
	}
	return out
}

// discoverGitConfigPaths returns canonical paths to existing git configuration
// files for root: .git/config, .git/config.worktree, .git/worktrees/*/config,
// .git/modules/**/config, and when .git is a gitdir pointer file (worktree or
// submodule), the resolved gitdir and common-dir config files.
func discoverGitConfigPaths(root string) ([]string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolving containment root %s: %w", root, err)
	}
	gitEntry := filepath.Join(realRoot, ".git")
	info, err := os.Lstat(gitEntry)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat %s: %w", gitEntry, err)
	}

	found := map[string]bool{}
	var gitDirs []string

	switch {
	case info.IsDir():
		if resolved, rErr := filepath.EvalSymlinks(gitEntry); rErr == nil {
			gitDirs = append(gitDirs, resolved)
		} else {
			gitDirs = append(gitDirs, gitEntry)
		}
	case info.Mode().IsRegular():
		if gitDir, ok := readGitDirPointer(realRoot, gitEntry); ok {
			gitDirs = append(gitDirs, gitDir)
			if commonDir, ok := readGitCommonDir(gitDir); ok && commonDir != gitDir {
				gitDirs = append(gitDirs, commonDir)
			}
		}
	case info.Mode()&fs.ModeSymlink != 0:
		if resolved, rErr := filepath.EvalSymlinks(gitEntry); rErr == nil {
			if st, sErr := os.Stat(resolved); sErr == nil && st.IsDir() {
				gitDirs = append(gitDirs, resolved)
			}
		}
	}

	for _, dir := range gitDirs {
		collectGitDirConfigFiles(dir, found)
	}
	if len(found) == 0 {
		return nil, nil
	}
	return sortedPaths(found), nil
}

func readGitDirPointer(baseDir, dotGitFile string) (string, bool) {
	raw, err := os.ReadFile(dotGitFile) // #nosec G304 -- .git pointer inside repository root
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "gitdir:"); ok {
			target := strings.TrimSpace(rest)
			if target == "" {
				return "", false
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(baseDir, target)
			}
			if resolved, rErr := filepath.EvalSymlinks(target); rErr == nil {
				return resolved, true
			}
			return filepath.Clean(target), true
		}
	}
	return "", false
}

func readGitCommonDir(gitDir string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(gitDir, "commondir")) // #nosec G304 -- git commondir pointer
	if err != nil {
		return "", false
	}
	target := strings.TrimSpace(string(raw))
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(gitDir, target)
	}
	if resolved, rErr := filepath.EvalSymlinks(target); rErr == nil {
		return resolved, true
	}
	return filepath.Clean(target), true
}

func collectGitDirConfigFiles(gitDir string, found map[string]bool) {
	addIfFile := func(p string) {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return
		}
		if resolved, rErr := filepath.EvalSymlinks(p); rErr == nil {
			found[resolved] = true
			return
		}
		found[filepath.Clean(p)] = true
	}

	addIfFile(filepath.Join(gitDir, "config"))
	addIfFile(filepath.Join(gitDir, "config.worktree"))

	// .git/worktrees/<name>/config(.worktree)
	worktreesDir := filepath.Join(gitDir, "worktrees")
	if entries, err := os.ReadDir(worktreesDir); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			wtDir := filepath.Join(worktreesDir, entry.Name())
			addIfFile(filepath.Join(wtDir, "config"))
			addIfFile(filepath.Join(wtDir, "config.worktree"))
		}
	}

	// .git/modules/<...>/config(.worktree)
	modulesDir := filepath.Join(gitDir, "modules")
	if st, err := os.Stat(modulesDir); err == nil && st.IsDir() {
		const maxModuleEntries = 4096
		visited := 0
		_ = filepath.WalkDir(modulesDir, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return nil //nolint:nilerr // best-effort module config walk
			}
			visited++
			if visited > maxModuleEntries {
				return fs.SkipAll
			}
			if d.IsDir() {
				return nil
			}
			name := strings.ToLower(d.Name())
			if name == "config" || name == "config.worktree" {
				addIfFile(p)
			}
			return nil
		})
	}
}

// resolveContainmentAllowPaths normalizes operator-supplied repo-relative
// allowlist entries against root and rejects any path that escapes root or
// names root itself.
func resolveContainmentAllowPaths(root string, allowPaths []string) ([]string, error) {
	if len(allowPaths) == 0 {
		return nil, nil
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("resolving containment root %s: %w", root, err)
	}
	set := map[string]bool{}
	for _, raw := range allowPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		normalized, ok := normalizeContainedRepoPath(root, trimmed)
		if !ok || normalized == "" {
			return nil, fmt.Errorf("containment allowlist path %q is outside repository root", raw)
		}
		if normalized == "." {
			return nil, fmt.Errorf("containment allowlist path %q must name a path inside the repository root, not the root itself", raw)
		}
		full := filepath.Join(realRoot, filepath.FromSlash(normalized))
		if resolved, err := filepath.EvalSymlinks(full); err == nil {
			if !isPathEqualOrUnder(resolved, realRoot) || resolved == realRoot {
				return nil, fmt.Errorf("containment allowlist path %q resolves outside repository root", raw)
			}
			full = resolved
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("resolving containment allowlist path %q: %w", raw, err)
		}
		set[full] = true
	}
	return sortedPaths(set), nil
}

func isPathEqualOrUnder(path, prefix string) bool {
	if path == prefix {
		return true
	}
	return strings.HasPrefix(path, prefix+string(filepath.Separator))
}

func isPathAllowed(path string, allowed []string) bool {
	for _, a := range allowed {
		if isPathEqualOrUnder(path, a) {
			return true
		}
	}
	return false
}

func hasAllowedDescendant(dir string, allowed []string) bool {
	prefix := dir + string(filepath.Separator)
	for _, a := range allowed {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

// filterAllowedSecrets removes operator-allowlisted paths from the secret
// denial sets. When an allowlisted path lies inside a denied secret directory,
// that directory is expanded into denials on its non-allowlisted siblings so
// only the allowlisted path is exposed.
func filterAllowedSecrets(files, dirs, allowed []string) ([]string, []string, error) {
	if len(allowed) == 0 {
		return files, dirs, nil
	}
	fileSet := map[string]bool{}
	dirSet := map[string]bool{}
	for _, f := range files {
		if !isPathAllowed(f, allowed) {
			fileSet[f] = true
		}
	}
	for _, d := range dirs {
		if isPathAllowed(d, allowed) {
			continue
		}
		if !hasAllowedDescendant(d, allowed) {
			dirSet[d] = true
			continue
		}
		if err := expandAllowedSecretDir(d, allowed, fileSet, dirSet); err != nil {
			return nil, nil, err
		}
	}
	return sortedPaths(fileSet), sortedPaths(dirSet), nil
}

func expandAllowedSecretDir(sdir string, allowed []string, fileSet, dirSet map[string]bool) error {
	return filepath.WalkDir(sdir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return fmt.Errorf("expanding secret directory %s: %w", path, wErr)
		}
		if path == sdir {
			return nil
		}
		if isPathAllowed(path, allowed) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, lErr := filepath.EvalSymlinks(path)
			if lErr != nil {
				fileSet[path] = true
				return nil //nolint:nilerr // dangling link is denied by name
			}
			if isPathAllowed(target, allowed) {
				return nil
			}
			info, sErr := os.Stat(target)
			if sErr != nil {
				return sErr
			}
			if info.IsDir() {
				dirSet[target] = true
			} else {
				fileSet[target] = true
			}
		case d.IsDir():
			if hasAllowedDescendant(path, allowed) {
				return nil
			}
			dirSet[path] = true
			return fs.SkipDir
		default:
			fileSet[path] = true
		}
		return nil
	})
}

func sortedPaths(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ancestorDirs are the directories above every denied path, up to but not
// including "/". Renaming a directory needs unlink on its own name, so a command
// that may not touch .env can still move it by moving cfg/ or the repository
// itself, or copy it by cloning either with clonefile; denying unlink and
// file-clone on each ancestor closes both.
func (d secretDenials) ancestorDirs() []string {
	set := map[string]bool{}
	for _, p := range append(append([]string{}, d.literals...), d.subpaths...) {
		for dir := filepath.Dir(p); dir != "/" && dir != "." && !set[dir]; dir = filepath.Dir(dir) {
			set[dir] = true
		}
	}
	return sortedPaths(set)
}

// seatbeltProfile renders denials as an SBPL profile: everything allowed,
// reading the named paths denied, and writing, linking or cloning them too,
// with unlink and clone also denied on every directory above them so neither
// the file nor a parent can be renamed or cloned away from the deny: clonefile
// of a directory copies the secret to a name no rule matches. Without a rule list the profile is
// just the allow, since an empty deny form does not parse.
func seatbeltProfile(d secretDenials) (string, error) {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	render := func(operations string, groups ...struct {
		filter string
		paths  []string
	}) error {
		b.WriteString("(deny " + operations)
		for _, group := range groups {
			for _, p := range group.paths {
				quoted, err := sbplString(p)
				if err != nil {
					return err
				}
				b.WriteString("\n  (" + group.filter + " " + quoted + ")")
			}
		}
		b.WriteString(")\n")
		return nil
	}
	type group = struct {
		filter string
		paths  []string
	}
	if len(d.literals)+len(d.subpaths) > 0 {
		secrets := []group{{"literal", d.literals}, {"subpath", d.subpaths}}
		for _, operations := range []string{"file-read*", "file-write*", "file-link", "file-clone"} {
			if err := render(operations, secrets...); err != nil {
				return "", err
			}
		}
		for _, operations := range []string{"file-write-unlink", "file-clone"} {
			if err := render(operations, group{"literal", d.ancestorDirs()}); err != nil {
				return "", err
			}
		}
	}
	if b.Len() > maxProfileBytes {
		return "", fmt.Errorf("the containment profile is %d bytes for %d secret paths, over the %d byte bound",
			b.Len(), len(d.literals)+len(d.subpaths), maxProfileBytes)
	}
	return b.String(), nil
}

// sbplString renders s as an SBPL string literal. Quote and backslash are
// escaped, and newline, return and tab take their named escapes. A path that
// is not valid UTF-8, or holds another control character, has no safe literal
// and is an error: guessing would deny a different file than the one named.
func sbplString(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("path %q is not valid UTF-8, so it cannot be written into a containment profile", s)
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
			return "", fmt.Errorf("path %q holds a control character, so it cannot be written into a containment profile", s)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

var workspaceWrapCommand = sandbox.WrapExecCommand

func workspaceContainArgv(ctx context.Context, root string, m policy.Matcher, allowPaths, argv []string) (*sandbox.WrappedCommand, error) {
	return workspaceContainArgvWithCache(ctx, root, m, allowPaths, nil, "", argv, nil)
}

func workspaceContainArgvWithCache(
	ctx context.Context,
	root string,
	m policy.Matcher,
	allowPaths []string,
	denyPaths []string,
	tmpDir string,
	argv []string,
	cache *sandbox.SecretPathCache,
) (*sandbox.WrappedCommand, error) {
	files, dirs, _, err := discoverSecrets(ctx, root, m, allowPaths, cache)
	if err != nil {
		return nil, err
	}
	files, dirs = mergeContainmentDenyPaths(files, dirs, denyPaths)
	// Leave TmpDir empty when caller did not supply a dedicated private dir so
	// Linux bwrap mounts a private --tmpfs /tmp instead of bind-mounting the
	// shared host /tmp directory.
	return workspaceWrapCommand(ctx, sandbox.WorkspaceSpec{
		Provider:            "shell",
		WorktreeRoot:        root,
		TmpDir:              strings.TrimSpace(tmpDir),
		RepoSecretFiles:     files,
		RepoSecretDirs:      dirs,
		SecretDiscoveryMode: sandbox.SecretDiscoveryExplicitOnly,
		DenyNetwork:         true,
	}, argv)
}

// mergeContainmentDenyPaths folds caller-supplied extra deny paths (files or
// directories) into the secret file/dir denial sets used by WorkspaceSpec.
func mergeContainmentDenyPaths(files, dirs, extra []string) ([]string, []string) {
	if len(extra) == 0 {
		return files, dirs
	}
	fileSet := map[string]bool{}
	for _, f := range files {
		fileSet[f] = true
	}
	dirSet := map[string]bool{}
	for _, d := range dirs {
		dirSet[d] = true
	}
	for _, raw := range extra {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			p = resolved
		} else if abs, aErr := filepath.Abs(p); aErr == nil {
			p = abs
		}
		info, err := os.Stat(p)
		if err != nil {
			// Nonexistent paths are still denied as subpaths/files when Seatbelt
			// renders them; bwrap skips nonexistent entries cleanly.
			dirSet[p] = true
			continue
		}
		if info.IsDir() {
			dirSet[p] = true
		} else {
			fileSet[p] = true
		}
	}
	return sortedPaths(fileSet), sortedPaths(dirSet)
}

// containedShellArgv is the argv (and any sandbox extra file descriptors) that
// exec_command and runVerifyCommand run for command under mode. Anything other than off, secrets,
// or workspace is refused, as is a host that cannot contain: the command is not
// run, and the message says containment was unavailable.
func (r *Registry) containedShellArgv(ctx context.Context, command string) (*sandbox.WrappedCommand, error) {
	argv := []string{"sh", "-c", command}
	switch r.deps.ExecContainment {
	case "", ContainmentOff:
		return &sandbox.WrappedCommand{Argv: argv}, nil
	case ContainmentSecrets:
		wrapped, err := containArgvWithCache(ctx, r.deps.Root, r.matcher(), r.deps.ExecContainmentAllowPaths, argv, &r.secretCache, &r.seatbeltCache)
		if err != nil {
			return nil, fmt.Errorf("secret-file containment is on (harness.exec_containment=secrets) but unavailable: %w; "+
				"the command was not run", err)
		}
		return &sandbox.WrappedCommand{Argv: wrapped}, nil
	case ContainmentWorkspace:
		wrapped, err := workspaceContainArgvWithCache(ctx, r.deps.Root, r.matcher(), r.deps.ExecContainmentAllowPaths, r.deps.ExecContainmentDenyPaths, r.deps.ExecContainmentTmpDir, argv, &r.secretCache)
		if err != nil {
			return nil, fmt.Errorf("workspace containment is on (harness.exec_containment=workspace) but unavailable: %w; "+
				"the command was not run", err)
		}
		return wrapped, nil
	}
	return nil, errors.New("harness.exec_containment has an unknown value " + r.deps.ExecContainment + "; the command was not run")
}
