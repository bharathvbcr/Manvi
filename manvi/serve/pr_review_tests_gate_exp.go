package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/testplan"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// affectedTestsGateEnv turns on the prototype of
// docs/research/affected-tests-gate.md. Off by default. With it on:
//
//   - a changed Rust or Go file selects its whole crate or package and every one
//     that depends on it, read from the manifests and imports, beside whatever
//     the DevMap blast reached;
//   - an empty Python or TypeScript selection, or one over the path cap, runs the
//     project's whole suite instead of nothing;
//   - the sandboxed command gets a private in-memory copy of the checkout, at the
//     checkout's own path, and build caches in the sandbox's private /tmp. An
//     auto-fix's files are shown at the path of the reviewed checkout, where the
//     dependencies are installed. Nothing it writes reaches the host. Only
//     bubblewrap can do this; elsewhere the tests are reported as not run;
//   - an auto-fix is verified only when a test command ran and passed.
const affectedTestsGateEnv = "MANVI_EXP_AFFECTED_TESTS_GATE"

func affectedTestsGateOn() bool { return os.Getenv(affectedTestsGateEnv) == "1" }

// affectedTestsGateScratch is inside the sandbox's own /tmp, never the host's.
const affectedTestsGateScratch = "/tmp/manvi-affected-tests"

// affectedTestsGateBuildEnv points build tools at the sandbox's private
// temporary directory. The checkout and the user's caches stay read-only.
func affectedTestsGateBuildEnv() []string {
	name := "manvi"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return []string{
		"USER=" + name, // HOME already says as much, and tests ask for it
		"XDG_RUNTIME_DIR=" + affectedTestsGateScratch + "/run",
		"GOCACHE=" + affectedTestsGateScratch + "/go-build",
		"CARGO_TARGET_DIR=" + affectedTestsGateScratch + "/target",
		"CARGO_INCREMENTAL=0",
		"CARGO_PROFILE_DEV_DEBUG=0", // the directory is memory-backed
	}
}

// affectedTestsGateCopyScript fills the private copy and runs the command in it.
// $1 tar, $2 source, $3 checkout, $4 directory under it, $5 how many pairs
// follow, then that many "directory, where its content is" pairs, then the
// command. The names to copy arrive NUL-separated on standard input.
//
// A node_modules directory is rebuilt as links to its entries, because Vite
// writes beside them. Its caches are left out; a link that was there, and a scope, is rebuilt as itself.
const affectedTestsGateCopyScript = `tar=$1 from=$2 to=$3 dir=$4 n=$5; shift 5
mirror() {
  mkdir -p "$2" || return 1
  for e in "$1"/* "$1"/.[!.]*; do
    case ${e##*/} in .vite|.vite-temp|.cache) continue ;; esac
    if [ -L "$e" ]; then cp -P "$e" "$2/" || return 1
    elif [ -d "$e" ] && [ "${e##*/@}" != "$e" ]; then ( mirror "$e" "$2/${e##*/}" ) || return 1
    elif [ -e "$e" ]; then ln -s "$e" "$2/" || return 1
    fi
  done
}
{ "$tar" -C "$from" --null --no-recursion --verbatim-files-from -T - -cf /tmp/manvi-copy.tar &&
  "$tar" -C "$to" --no-same-owner -xf /tmp/manvi-copy.tar && rm /tmp/manvi-copy.tar &&
  mkdir -p "$XDG_RUNTIME_DIR" && chmod 700 "$XDG_RUNTIME_DIR"; } || exit 97
while [ "$n" -gt 0 ]; do mirror "$2" "$1" || exit 97; shift 2; n=$((n-1)); done
cd "$to/$dir" || exit 97
exec "$@" </dev/null`

// affectedTestsGateLocalBin runs an installed Node program by path. npx would run
// the same file, but refuses when the project asks for another Node or npm.
const affectedTestsGateLocalBin = `d=$PWD
while [ ! -x "$d/node_modules/.bin/$0" ]; do [ "$d" = / ] && { echo "$0 is not installed"; exit 97; }; d=$(dirname "$d"); done
exec "$d/node_modules/.bin/$0" "$@"`

const (
	affectedTestsGateCopyFailed = 97 // the scripts' own exit status: no test ran
	affectedTestsGateMaxKept    = 256
)

// affectedTestsGateRunner runs a command on root's files, shown at the path at,
// in Manvi's sandbox: no network, no host path writable, secrets masked in both
// places. at differs from root when an auto-fix worktree stands in for the
// reviewed checkout.
func affectedTestsGateRunner(root, at string) PRVerifyCmdRunner {
	return func(ctx context.Context, dir string, argv []string, timeout time.Duration) PRVerifyCmdResult {
		notRun := func(err error) PRVerifyCmdResult { return PRVerifyCmdResult{ExitCode: -1, Err: err} }
		if len(argv) == 0 {
			return notRun(errors.New("empty command"))
		}
		if backend := sandbox.ProbeHostContainment(ctx).Backend; backend != sandbox.ContainmentBackendBwrap {
			return notRun(fmt.Errorf("the affected-tests prototype needs bubblewrap; this host has %q", backend))
		}
		root, err := filepath.EvalSymlinks(root)
		if err != nil {
			return notRun(err)
		}
		at, err := filepath.EvalSymlinks(at)
		if err != nil {
			return notRun(err)
		}
		dir, err = filepath.EvalSymlinks(dir)
		if err != nil {
			return notRun(err)
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil || !filepath.IsLocal(rel) {
			return notRun(fmt.Errorf("%s is outside the checkout", dir))
		}
		var bins []string
		for _, name := range []string{"/bin/sh", "tar", argv[0]} {
			bin, err := resolveExternalVerifyBinary(at, name)
			if err == nil {
				_, err = resolveExternalVerifyBinary(root, name)
			}
			if err != nil {
				return notRun(err)
			}
			bins = append(bins, bin)
		}
		// rustup picks the tool from the name it is run as, so a cargo that
		// links to it must keep its own name. The checks above held for the
		// file it resolves to.
		if named, err := exec.LookPath(argv[0]); err == nil && filepath.IsAbs(named) && !insideEither(named, root, at) {
			bins[2] = named
		}
		names, private, err := planPrivateCopy(ctx, root, at)
		if err != nil {
			return notRun(fmt.Errorf("plan the private copy: %w", err))
		}

		var asides []string
		for i, d := range private.Aside {
			asides = append(asides, filepath.Join(at, filepath.FromSlash(d)), private.PrivateCopyAside(i))
		}

		runCtx, cancel := context.WithTimeout(ctx, min(max(timeout, time.Second), maxPRVerifyCheckTimeout))
		defer cancel()
		full := append([]string{bins[0], "-c", affectedTestsGateCopyScript, "sh", bins[1], sandbox.PrivateCopySource, at, filepath.ToSlash(rel), strconv.Itoa(len(private.Aside))}, asides...)
		full = append(append(full, bins[2]), argv[1:]...)
		wrapped, err := prVerifyWrapExec(runCtx, sandbox.WorkspaceSpec{
			WorktreeRoot: at, ReadOnly: true, PrivateCopy: private,
			EgressMode: sandbox.EgressDenyAll, EgressPolicy: &sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
		}, full)
		if err != nil {
			return notRun(fmt.Errorf("OS containment unavailable for verification command: %w", err))
		}
		defer func() { _ = wrapped.Close() }()
		if len(wrapped.Argv) == 0 {
			return notRun(errors.New("OS containment wrapper produced empty argv"))
		}

		start := time.Now()
		cmd := exec.CommandContext(runCtx, wrapped.Argv[0], wrapped.Argv[1:]...) //nolint:gosec // OS-contained verification command with validated external argv[0]
		cmd.ExtraFiles = append(cmd.ExtraFiles, wrapped.ExtraFiles...)
		proc.ConfigureGroup(cmd)
		cmd.Dir = at
		cmd.Env = append(sandbox.SanitizedSandboxEnv(prVerifyAllowlistedEnv()), affectedTestsGateBuildEnv()...)
		cmd.Stdin = strings.NewReader(names)
		var buf bytes.Buffer
		cmd.Stdout, cmd.Stderr = &buf, &buf
		err, timedOut := proc.RunBounded(runCtx, cmd.Run)
		res := PRVerifyCmdResult{Output: truncateReviewText(buf.String(), maxPRVerifyOutputExcerpt), DurationMS: time.Since(start).Milliseconds(), TimedOut: timedOut, Err: err}
		if err != nil {
			res.ExitCode = -1
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				res.ExitCode = exitErr.ExitCode()
			}
			if res.ExitCode == affectedTestsGateCopyFailed {
				res.ExitCode, res.Err = -1, fmt.Errorf("the tests could not be started: %s", res.Output)
			}
		}
		return res
	}
}

func insideEither(p string, roots ...string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		within, err := pathWithin(root, p)
		return err != nil || within
	})
}

// planPrivateCopy lists the files of root to copy, NUL-separated, and what is
// shown in place from at: its git metadata and whatever git ignores there, which
// is where dependencies are installed. Links are never bound, since one could
// point at something the sandbox masks.
func planPrivateCopy(ctx context.Context, root, at string) (string, *sandbox.PrivateCopy, error) {
	files, err := scanGit(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return "", nil, err
	}
	ignored, err := scanGit(ctx, at, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return "", nil, err
	}
	secretFiles, secretDirs, err := sandbox.FindSecretPaths(ctx, root, nil)
	if err != nil {
		return "", nil, err
	}
	out := &sandbox.PrivateCopy{From: root}
	under := func(paths []string) (rels []string) {
		for _, p := range paths {
			if rel, err := filepath.Rel(root, p); err == nil && filepath.IsLocal(rel) && rel != "." {
				rels = append(rels, filepath.ToSlash(rel))
			}
		}
		return rels
	}
	out.HideFiles, out.HideDirs = under(secretFiles), under(secretDirs)
	hidden := func(rel string) bool {
		return slices.Contains(out.HideFiles, rel) || slices.ContainsFunc(out.HideDirs, func(d string) bool { return rel == d || strings.HasPrefix(rel, d+"/") })
	}

	var names strings.Builder
	seen := map[string]bool{}
	for rel := range strings.SplitSeq(string(files), "\x00") {
		rel = strings.TrimSuffix(rel, "/")
		if rel == "" || seen[rel] || hidden(rel) || strings.HasPrefix(rel, ".devmap/") {
			continue
		}
		seen[rel] = true
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
			names.WriteString(rel + "\x00")
		}
	}
	for rel := range strings.SplitSeq(".git\x00"+string(ignored), "\x00") {
		rel = strings.TrimSuffix(rel, "/")
		switch path.Base(rel) {
		case ".", ".devmap", "target", "coverage", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache":
			continue // empty, or a cache the command makes for itself
		}
		info, err := os.Lstat(filepath.Join(at, filepath.FromSlash(rel)))
		if err != nil || !(info.IsDir() || info.Mode().IsRegular()) || seen[rel] {
			continue
		}
		if path.Base(rel) == "node_modules" && info.IsDir() {
			out.Aside = append(out.Aside, rel)
		} else {
			out.Keep = append(out.Keep, rel)
		}
		if len(out.Keep)+len(out.Aside) > affectedTestsGateMaxKept {
			return "", nil, fmt.Errorf("more than %d ignored paths", affectedTestsGateMaxKept)
		}
	}
	return names.String(), out, nil
}

const affectedTestsGateMaxFiles = 50_000

// planAffectedTestsGate turns the changed files and the tests DevMap reached into
// commands. It reads files and runs nothing. A changed file it cannot place in a
// project is returned in unplaced, for the caller to report as not run.
func planAffectedTestsGate(root string, changed, reached []string) (groups []testplan.Group, unplaced []string) {
	crates := map[string]map[string]bool{}   // workspace dir -> crates; nil means all of them
	packages := map[string]map[string]bool{} // module dir -> package dirs; nil means all of them
	suites := map[string]testplan.Group{}    // project dir -> its whole suite
	placed := map[string]bool{}              // project dir that has a selected test
	add := func(m map[string]map[string]bool, dir string, names []string) {
		if have, ok := m[dir]; ok && have == nil {
			return
		}
		if names == nil {
			m[dir] = nil
			return
		}
		if m[dir] == nil {
			m[dir] = map[string]bool{}
		}
		for _, n := range names {
			m[dir][n] = true
		}
	}

	workspaces := map[string]*cargoWorkspace{}
	modules := map[string]*goModule{}
	for _, file := range changed {
		file = path.Clean(filepath.ToSlash(file))
		switch testplan.DetectLanguage(file) {
		case testplan.LangGo:
			dir, ok := nearestFile(root, path.Dir(file), "go.mod")
			if !ok {
				unplaced = append(unplaced, file)
				continue
			}
			if modules[dir] == nil {
				modules[dir] = readGoModule(root, dir)
			}
			add(packages, dir, modules[dir].dependents(relDir(dir, path.Dir(file))))
		case testplan.LangRust:
			dir, ok := cargoWorkspaceOf(root, file)
			if !ok {
				unplaced = append(unplaced, file)
				continue
			}
			if workspaces[dir] == nil {
				workspaces[dir] = readCargoWorkspace(root, dir)
			}
			add(crates, dir, workspaces[dir].dependents(file))
		case testplan.LangPython, testplan.LangTypeScript, testplan.LangSwift:
			suite, ok := wholeSuite(root, file)
			if !ok {
				unplaced = append(unplaced, file)
				continue
			}
			suites[suite.Kind+"\x00"+suite.WorkDir] = suite
		default:
			// Not source: a manifest, a fixture, a document. The build system
			// may read it, so every project around it runs in full.
			if dir, ok := nearestFile(root, path.Dir(file), "go.mod"); ok {
				add(packages, dir, nil)
			}
			if dir, ok := cargoWorkspaceOf(root, file); ok {
				add(crates, dir, nil)
			}
		}
	}

	defer func() {
		for i, g := range groups {
			if len(g.Argv) > 3 && g.Argv[0] == "npx" && g.Argv[1] == "--no-install" {
				groups[i].Argv = append([]string{"sh", "-c", affectedTestsGateLocalBin}, g.Argv[2:]...)
			}
		}
	}()
	for _, g := range testplan.PlanTests(root, collectable(reached), testplan.Options{}).Groups {
		switch g.Kind {
		case testplan.LangGo:
			names := make([]string, 0, len(g.Targets))
			for _, t := range g.Targets {
				names = append(names, path.Clean(t))
			}
			add(packages, g.WorkDir, names)
		case testplan.LangRust:
			dir, ok := cargoWorkspaceOf(root, path.Join(g.WorkDir, "Cargo.toml"))
			if !ok {
				unplaced = append(unplaced, g.Files...)
				continue
			}
			add(crates, dir, g.Targets)
		default:
			key := g.Kind + "\x00" + g.WorkDir
			if suite, ok := suites[key]; ok && len(g.Files) > maxPRAffectedTestPaths {
				g = suite
			}
			placed[key] = true
			groups = append(groups, g)
		}
	}
	for _, dir := range sortedNames(packages) {
		argv := []string{"go", "test", "-count=1"}
		if packages[dir] == nil {
			argv = append(argv, "./...")
		}
		for _, p := range sortedNames(packages[dir]) {
			argv = append(argv, "./"+p)
		}
		groups = append(groups, testplan.Group{Kind: testplan.LangGo, Runner: testplan.RunnerGo, WorkDir: dir, Targets: argv[3:], Argv: argv})
	}
	for _, dir := range sortedNames(crates) {
		argv, targets := []string{"cargo", "test", "--locked"}, sortedNames(crates[dir])
		if crates[dir] == nil {
			argv, targets = append(argv, "--workspace"), []string{"--workspace"}
		}
		for _, c := range sortedNames(crates[dir]) {
			argv = append(argv, "-p", c)
		}
		groups = append(groups, testplan.Group{Kind: testplan.LangRust, Runner: testplan.RunnerCargo, WorkDir: dir, Targets: targets, Argv: argv})
	}
	for _, key := range sortedNames(suites) {
		if !placed[key] {
			groups = append(groups, suites[key])
		}
	}
	return groups, unplaced
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// collectable drops the Python files pytest would not collect by itself: DevMap
// calls every file under tests/ a test, and importing a helper or a typing
// sample as one can fail on healthy code.
func collectable(paths []string) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(p string) bool {
		base := path.Base(p)
		return strings.HasSuffix(base, ".py") && base != "conftest.py" && !strings.HasPrefix(base, "test_") && !strings.HasSuffix(base, "_test.py")
	})
}

// wholeSuite is the command that runs every test of the project file is in.
func wholeSuite(root, file string) (testplan.Group, bool) {
	probe := path.Join(path.Dir(file), "test_manvi_probe.py")
	if testplan.DetectLanguage(file) == testplan.LangTypeScript {
		probe = path.Join(path.Dir(file), "manvi-probe.test.ts")
	}
	groups := testplan.PlanTests(root, []string{probe}, testplan.Options{}).Groups
	if len(groups) != 1 || testplan.DetectLanguage(file) == testplan.LangSwift {
		return testplan.Group{}, false
	}
	g := groups[0]
	g.Argv = slices.DeleteFunc(slices.Clone(g.Argv), func(a string) bool { return slices.Contains(g.Targets, a) || a == "--runTestsByPath" })
	g.Targets, g.Files = []string{"."}, nil
	return g, true
}

func nearestFile(root, dir, name string) (string, bool) {
	for {
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), name)); err == nil && info.Mode().IsRegular() {
			return dir, true
		}
		if dir == "." || dir == "/" {
			return "", false
		}
		dir = path.Dir(dir)
	}
}

func relDir(base, dir string) string {
	if base == "." {
		return dir
	}
	if dir == base {
		return "."
	}
	return strings.TrimPrefix(dir, base+"/")
}

// goModule is which package directories of a module import which.
type goModule struct {
	users    map[string][]string // package dir -> dirs whose non-test code imports it
	testers  map[string][]string // package dir -> dirs whose tests import it
	hasTests map[string]bool
	complete bool
}

func readGoModule(root, dir string) *goModule {
	m := &goModule{users: map[string][]string{}, testers: map[string][]string{}, hasTests: map[string]bool{}}
	base := filepath.Join(root, filepath.FromSlash(dir))
	mod, err := os.ReadFile(filepath.Join(base, "go.mod")) //nolint:gosec // inside the reviewed checkout
	if err != nil {
		return m
	}
	name := regexp.MustCompile(`(?m)^module\s+"?([^\s"]+)`).FindSubmatch(mod)
	if name == nil {
		return m
	}
	files := 0
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if p == base {
				return nil
			}
			if n == "testdata" || n == "vendor" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") {
				return filepath.SkipDir
			}
			if _, statErr := os.Stat(filepath.Join(p, "go.mod")); statErr == nil {
				return filepath.SkipDir // another module
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || !d.Type().IsRegular() {
			return nil
		}
		if files++; files > affectedTestsGateMaxFiles {
			return errors.New("too many files")
		}
		rel, err := filepath.Rel(base, filepath.Dir(p))
		if err != nil {
			return err
		}
		pkg, test := filepath.ToSlash(rel), strings.HasSuffix(p, "_test.go")
		m.hasTests[pkg] = m.hasTests[pkg] || test
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			used, _ := strconv.Unquote(imp.Path.Value)
			if used != string(name[1]) && !strings.HasPrefix(used, string(name[1])+"/") {
				continue
			}
			used = strings.TrimPrefix(strings.TrimPrefix(used, string(name[1])), "/")
			if used == "" {
				used = "."
			}
			if test {
				m.testers[used] = append(m.testers[used], pkg)
			} else {
				m.users[used] = append(m.users[used], pkg)
			}
		}
		return nil
	})
	m.complete = err == nil
	return m
}

// dependents is pkg and every package whose tests build it, or nil for all of
// them when the module could not be read in full or none of those has tests.
func (m *goModule) dependents(pkg string) []string {
	if !m.complete {
		return nil
	}
	seen, todo := map[string]bool{pkg: true}, []string{pkg}
	for len(todo) > 0 {
		p := todo[0]
		todo = todo[1:]
		for _, u := range m.users[p] {
			if !seen[u] {
				seen[u] = true
				todo = append(todo, u)
			}
		}
	}
	for _, p := range sortedNames(seen) {
		for _, t := range m.testers[p] {
			seen[t] = true
		}
	}
	out := slices.DeleteFunc(sortedNames(seen), func(p string) bool { return !m.hasTests[p] })
	if len(out) == 0 {
		return nil
	}
	return out
}

// cargoWorkspace is which crates of a workspace depend on which.
type cargoWorkspace struct {
	dirs     map[string]string   // crate -> directory
	users    map[string][]string // crate -> crates that name it as a dependency
	complete bool
}

var (
	cargoTable    = regexp.MustCompile(`^\s*\[+\s*([^\]]+?)\s*\]+`)
	cargoKey      = regexp.MustCompile(`^\s*"?([A-Za-z0-9_-]+)"?\s*(?:\.[A-Za-z0-9_.-]+\s*)?=`)
	cargoRename   = regexp.MustCompile(`\bpackage\s*=\s*"([^"]+)"`)
	cargoPathDep  = regexp.MustCompile(`\bpath\s*=\s*"([^"]+)"`)
	cargoQuoted   = regexp.MustCompile(`"([^"]*)"`)
	cargoComments = regexp.MustCompile(`(?m)^\s*#.*$`)
)

func readManifest(root, dir string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dir), "Cargo.toml")) //nolint:gosec // inside the reviewed checkout
	return cargoComments.ReplaceAllString(string(raw), ""), err == nil
}

// tables calls fn for every line of a manifest with the table it is in.
func tables(manifest string, fn func(table, line string)) {
	table := ""
	for line := range strings.Lines(manifest) {
		if m := cargoTable.FindStringSubmatch(line); m != nil && !strings.Contains(strings.SplitN(line, "]", 2)[0], "=") {
			table = strings.ReplaceAll(m[1], `"`, "")
			fn(table, "")
			continue
		}
		fn(table, line)
	}
}

func hasTable(manifest, want string) bool {
	found := false
	tables(manifest, func(table, _ string) { found = found || table == want })
	return found
}

// cargoWorkspaceOf is the directory cargo runs in for file: the nearest manifest
// above it that declares a workspace, else the nearest one.
func cargoWorkspaceOf(root, file string) (string, bool) {
	first, ok := nearestFile(root, path.Dir(file), "Cargo.toml")
	if !ok {
		return "", false
	}
	for dir := first; ; dir = path.Dir(dir) {
		if text, readable := readManifest(root, dir); readable && hasTable(text, "workspace") {
			return dir, true
		}
		if dir == "." || dir == "/" {
			return first, true
		}
	}
}

func readCargoWorkspace(root, dir string) *cargoWorkspace {
	w := &cargoWorkspace{dirs: map[string]string{}, users: map[string][]string{}, complete: true}
	top, ok := readManifest(root, dir)
	if !ok {
		w.complete = false
		return w
	}
	lists := map[string][]string{}
	renamed := map[string]string{} // a workspace dependency's key -> the crate it names
	open := ""
	tables(top, func(table, line string) {
		switch {
		case table == "workspace":
			if m := cargoKey.FindStringSubmatch(line); m != nil {
				open = m[1]
			}
			for _, q := range cargoQuoted.FindAllStringSubmatch(line, -1) {
				lists[open] = append(lists[open], q[1])
			}
		case table == "workspace.dependencies":
			if m, r := cargoKey.FindStringSubmatch(line), cargoRename.FindStringSubmatch(line); m != nil && r != nil {
				renamed[m[1]] = r[1]
			}
		case strings.HasPrefix(table, "workspace.dependencies."):
			if r := cargoRename.FindStringSubmatch(line); r != nil {
				renamed[strings.TrimPrefix(table, "workspace.dependencies.")] = r[1]
			}
		}
	})

	todo := []string{dir}
	for _, member := range lists["members"] {
		hits, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(dir), filepath.FromSlash(member)))
		if err != nil {
			w.complete = false
		}
		for _, h := range hits {
			if rel, err := filepath.Rel(root, h); err == nil {
				todo = append(todo, filepath.ToSlash(rel))
			}
		}
	}
	excluded := func(d string) bool {
		return slices.ContainsFunc(lists["exclude"], func(x string) bool {
			x = path.Join(dir, x)
			return d == x || strings.HasPrefix(d, x+"/")
		})
	}
	needs, seen := map[string]map[string]bool{}, map[string]bool{}
	for len(todo) > 0 {
		d := path.Clean(todo[0])
		todo = todo[1:]
		if seen[d] || d == ".." || strings.HasPrefix(d, "../") || (d != dir && excluded(d)) {
			continue
		}
		seen[d] = true
		text, ok := readManifest(root, d)
		if !ok {
			continue // a member glob also matches plain directories
		}
		name := parseCargoPackageName(text)
		names := map[string]bool{}
		tables(text, func(table, line string) {
			section := table[strings.LastIndex(table, ".")+1:]
			inline := strings.HasSuffix(section, "dependencies") && !strings.HasPrefix(table, "workspace")
			sub := ""
			if i := strings.LastIndex(table, "dependencies."); i >= 0 && !strings.HasPrefix(table, "workspace") {
				sub = table[i+len("dependencies."):]
				names[sub], names[renamed[sub]] = true, true
			}
			if !inline && sub == "" {
				return
			}
			if inline {
				if m := cargoKey.FindStringSubmatch(line); m != nil {
					names[m[1]], names[renamed[m[1]]] = true, true
				}
			}
			if r := cargoRename.FindStringSubmatch(line); r != nil {
				names[r[1]] = true
			}
			if p := cargoPathDep.FindStringSubmatch(line); p != nil {
				todo = append(todo, path.Join(d, p[1])) // a path dependency is a member too
			}
		})
		if name != "" {
			w.dirs[name], needs[name] = d, names
		}
	}
	for user, names := range needs {
		for n := range names {
			if _, ok := w.dirs[n]; ok && n != user {
				w.users[n] = append(w.users[n], user)
			}
		}
	}
	return w
}

// dependents is the crate file belongs to and every crate that depends on it, or
// nil for the whole workspace when no member owns the file.
func (w *cargoWorkspace) dependents(file string) []string {
	owner, best := "", -1
	for name, dir := range w.dirs {
		if (dir == "." || strings.HasPrefix(file, dir+"/")) && len(strings.TrimPrefix(dir, ".")) > best {
			owner, best = name, len(strings.TrimPrefix(dir, "."))
		}
	}
	if owner == "" || !w.complete {
		return nil
	}
	seen, todo := map[string]bool{owner: true}, []string{owner}
	for len(todo) > 0 {
		c := todo[0]
		todo = todo[1:]
		for _, u := range w.users[c] {
			if !seen[u] {
				seen[u] = true
				todo = append(todo, u)
			}
		}
	}
	return sortedNames(seen)
}

// runAffectedTestsGate plans and runs. It always returns at least one check, so
// a selection of nothing is reported as not run and never as silence.
func runAffectedTestsGate(ctx context.Context, root string, changed, reached []string, runner PRVerifyCmdRunner) []PRVerificationCheck {
	groups, unplaced := planAffectedTestsGate(root, changed, reached)
	var checks []PRVerificationCheck
	for i, g := range groups {
		name := "affected_tests:" + g.Kind
		if g.WorkDir != "." && g.WorkDir != "" {
			name += ":" + g.WorkDir
		}
		if i >= maxPRAffectedTestRuns {
			checks = append(checks, PRVerificationCheck{Name: name, Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun, Targets: g.Targets,
				Reason: fmt.Sprintf("affected test invocation cap (%d) reached", maxPRAffectedTestRuns)})
			continue
		}
		res := runner(ctx, filepath.Join(root, filepath.FromSlash(g.WorkDir)), g.Argv, maxPRVerifyCheckTimeout)
		checks = append(checks, verifyCmdResultToCheck(name, PRCheckKindAffectedTests, g.Targets, res))
	}
	if len(unplaced) > 0 {
		checks = append(checks, PRVerificationCheck{Name: "affected_tests:unsupported", Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun,
			Reason: "changed files in no project with a supported test runner", Targets: unplaced})
	}
	if len(checks) == 0 {
		checks = append(checks, PRVerificationCheck{Name: "affected_tests", Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun,
			Reason: "no test command covers the changed files"})
	}
	return checks
}

// verifyAutoFixTestsGate verifies a patch only when every planned test command
// ran and passed.
func (m *PRReviewModule) verifyAutoFixTestsGate(ctx context.Context, checkout, wtDir string, changed, reached, notes []string) (string, error) {
	runner := m.Deps.RunVerificationCmd
	if runner == nil {
		if !m.Deps.AllowVerificationExec {
			return strings.Join(append(notes, "affected_tests:not_run"), ", "), errors.New("not_run: no test ran on the patch, because running repository commands is disabled")
		}
		if checkout == "" {
			checkout = wtDir
		}
		runner = affectedTestsGateRunner(wtDir, checkout)
	}
	for _, tc := range runAffectedTestsGate(ctx, wtDir, changed, reached, runner) {
		notes = append(notes, fmt.Sprintf("%s:%s", tc.Name, tc.Status))
		if tc.Status != PRCheckPassed {
			return strings.Join(notes, ", "), fmt.Errorf("affected test check %s %s: %s", tc.Name, tc.Status, tc.Reason)
		}
	}
	return strings.Join(notes, ", "), nil
}

// prChangedPaths lists the files that differ between two commits.
func prChangedPaths(ctx context.Context, root, from, to string) ([]string, error) {
	out, err := scanGit(ctx, root, "diff", "--name-only", "--no-renames", "-z", "--no-ext-diff", "--end-of-options", from, to)
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}
