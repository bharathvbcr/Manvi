package devcouncil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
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

// containArgv wraps argv so it runs under a seatbelt profile that denies
// reading the repository's secret files, or says why it cannot. It never
// returns an uncontained argv alongside a nil error: a caller that gets an
// error must not run the command.
func containArgv(ctx context.Context, root string, m policy.Matcher, argv []string) ([]string, error) {
	launcher, err := containmentLookup()
	if err != nil {
		return nil, err
	}
	denials, err := findSecretDenials(ctx, root, m)
	if err != nil {
		return nil, err
	}
	profile, err := seatbeltProfile(denials)
	if err != nil {
		return nil, err
	}
	return append([]string{launcher, "-p", profile}, argv...), nil
}

// findSecretDenials enumerates, under root, what policy.SecretPathPatterns
// names, delegating the tree walk to sandbox.FindSecretPaths so secret path
// discovery has one owner across containment modes.
func findSecretDenials(ctx context.Context, root string, m policy.Matcher) (secretDenials, error) {
	files, dirs, err := sandbox.FindSecretPaths(ctx, root, m)
	if err != nil {
		return secretDenials{}, err
	}
	return secretDenials{literals: files, subpaths: dirs}, nil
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

var workspaceWrapCommand = sandbox.WrapCommand

// secretPaths returns the repository's secret files and directories from the
// registry's lazily started WatchedSecretCache. If the registry has already
// been closed, it falls back directly to sandbox.FindSecretPaths without
// starting a new watcher.
func (r *Registry) secretPaths(ctx context.Context) (files, dirs []string, version uint64, err error) {
	m := r.matcher()
	root := r.deps.Root

	r.secretCacheMu.Lock()
	if r.secretCacheClosed {
		r.secretCacheMu.Unlock()
		files, dirs, err = sandbox.FindSecretPaths(ctx, root, m)
		return files, dirs, 0, err
	}
	var stale *sandbox.WatchedSecretCache
	if r.secretCache == nil || r.secretCacheRoot != root || r.secretCacheMatcher != m {
		stale = r.secretCache
		r.secretCache = sandbox.NewWatchedSecretCache(root, m)
		r.secretCacheRoot = root
		r.secretCacheMatcher = m
	}
	cache := r.secretCache
	r.secretCacheMu.Unlock()

	if stale != nil {
		_ = stale.Close()
		r.seatbeltMu.Lock()
		r.seatbeltVersion = 0
		r.seatbeltProfile = ""
		r.seatbeltMu.Unlock()
	}

	return cache.SecretPaths(ctx)
}

// syncSecretCache drains pending OS watcher events after a contained shell
// command finishes so any newly created or renamed secret files are recorded
// before the next command launches.
func (r *Registry) syncSecretCache() {
	r.secretCacheMu.Lock()
	cache := r.secretCache
	r.secretCacheMu.Unlock()
	if cache != nil {
		cache.Sync()
	}
}

func (r *Registry) containArgv(ctx context.Context, argv []string) ([]string, error) {
	launcher, err := containmentLookup()
	if err != nil {
		return nil, err
	}
	files, dirs, version, err := r.secretPaths(ctx)
	if err != nil {
		return nil, err
	}
	profile, err := r.cachedSeatbeltProfile(files, dirs, version)
	if err != nil {
		return nil, err
	}
	return append([]string{launcher, "-p", profile}, argv...), nil
}

func (r *Registry) cachedSeatbeltProfile(files, dirs []string, version uint64) (string, error) {
	if version != 0 {
		r.seatbeltMu.Lock()
		if r.seatbeltVersion == version && r.seatbeltProfile != "" {
			profile := r.seatbeltProfile
			r.seatbeltMu.Unlock()
			return profile, nil
		}
		r.seatbeltMu.Unlock()
	}

	profile, err := seatbeltProfile(secretDenials{literals: files, subpaths: dirs})
	if err != nil {
		return "", err
	}

	if version != 0 {
		r.seatbeltMu.Lock()
		r.seatbeltVersion = version
		r.seatbeltProfile = profile
		r.seatbeltMu.Unlock()
	}
	return profile, nil
}

func (r *Registry) workspaceContainArgv(ctx context.Context, argv []string) ([]string, error) {
	files, dirs, _, err := r.secretPaths(ctx)
	if err != nil {
		return nil, err
	}
	return workspaceWrapCommand(ctx, sandbox.WorkspaceSpec{
		Provider:        "shell",
		WorktreeRoot:    r.deps.Root,
		RepoSecretFiles: files,
		RepoSecretDirs:  dirs,
		DenyNetwork:     true,
	}, argv)
}

// containedShellArgv is the argv exec_command runs for command under mode.
// Anything other than off, secrets, or workspace is refused, as is a host that
// cannot contain: the command is not run, and the message says containment was
// unavailable.
func (r *Registry) containedShellArgv(ctx context.Context, command string) ([]string, error) {
	argv := []string{"sh", "-c", command}
	switch r.deps.ExecContainment {
	case "", ContainmentOff:
		return argv, nil
	case ContainmentSecrets:
		wrapped, err := r.containArgv(ctx, argv)
		if err != nil {
			return nil, fmt.Errorf("secret-file containment is on (harness.exec_containment=secrets) but unavailable: %w; "+
				"the command was not run", err)
		}
		return wrapped, nil
	case ContainmentWorkspace:
		wrapped, err := r.workspaceContainArgv(ctx, argv)
		if err != nil {
			return nil, fmt.Errorf("workspace containment is on (harness.exec_containment=workspace) but unavailable: %w; "+
				"the command was not run", err)
		}
		return wrapped, nil
	}
	return nil, errors.New("harness.exec_containment has an unknown value " + r.deps.ExecContainment + "; the command was not run")
}
