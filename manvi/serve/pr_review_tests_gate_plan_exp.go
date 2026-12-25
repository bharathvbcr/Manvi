package serve

import (
	"errors"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/testplan"
)

const affectedTestsGateMaxFiles = 50_000

// planAffectedTestsGate turns the changed files and the tests DevMap reached into
// commands. It reads files and runs nothing. What it cannot place is returned in
// unplaced, for the caller to report as not run. With whole, a Python or
// TypeScript change runs its project's suite whatever was reached.
func planAffectedTestsGate(root string, changed, reached []string, whole bool) (groups []testplan.Group, unplaced []string) {
	p := &gatePlan{root: root, crates: unitSet{}, packages: unitSet{}, suites: map[string]testplan.Group{}, forced: map[string]bool{}, alone: map[string]bool{}, workspaces: map[string]*cargoWorkspace{}}
	for _, file := range changed {
		file = path.Clean(filepath.ToSlash(file))
		ok := true
		switch lang := testplan.DetectLanguage(file); lang {
		case testplan.LangGo:
			ok = p.goFile(file, true)
		case testplan.LangRust:
			ok = p.rustFile(file, true)
		case testplan.LangPython, testplan.LangTypeScript, testplan.LangSwift:
			ok = p.project(lang, file, whole)
		default:
			ok = p.otherFile(file)
		}
		if !ok {
			unplaced = append(unplaced, file)
		}
	}

	var rest []string
	for _, file := range reached {
		file = path.Clean(filepath.ToSlash(file))
		ok := true
		switch lang := testplan.DetectLanguage(file); {
		case lang == testplan.LangGo:
			ok = p.goFile(file, false)
		case lang == testplan.LangRust:
			ok = p.rustFile(file, false)
		case lang == testplan.LangPython && !pytestCollects(file):
			// DevMap calls every file under tests/ a test. Naming a helper or a
			// typing sample can fail on healthy code, and leaving it out could
			// miss a test under a custom pattern, so the project decides.
			ok = p.project(lang, file, true)
		default:
			rest = append(rest, file)
		}
		if !ok {
			unplaced = append(unplaced, file)
		}
	}

	plan := testplan.PlanTests(root, rest, testplan.Options{})
	unplaced = append(unplaced, plan.Unsupported...)
	for _, g := range plan.Groups {
		key := g.Kind + "\x00" + g.WorkDir
		if len(g.Files) > maxPRAffectedTestPaths {
			p.project(g.Kind, g.Files[0], true)
		}
		if !p.forced[key] {
			delete(p.suites, key)
			groups = append(groups, g)
		}
	}
	for _, key := range sortedNames(p.suites) {
		groups = append(groups, p.suites[key])
	}
	for i, g := range groups {
		if len(g.Argv) > 3 && g.Argv[0] == "npx" && g.Argv[1] == "--no-install" {
			groups[i].Argv = append([]string{"sh", "-c", affectedTestsGateLocalBin}, g.Argv[2:]...)
		}
	}
	for _, dir := range sortedNames(p.packages) {
		argv := []string{"go", "test", "-count=1"}
		if p.packages[dir] == nil {
			argv = append(argv, "./...")
		}
		for _, pkg := range sortedNames(p.packages[dir]) {
			argv = append(argv, "./"+pkg)
		}
		groups = append(groups, testplan.Group{Kind: testplan.LangGo, Runner: testplan.RunnerGo, WorkDir: dir, Targets: argv[3:], Argv: argv})
	}
	for _, dir := range sortedNames(p.crates) {
		argv, targets := cargoTest(root, dir), sortedNames(p.crates[dir])
		if p.crates[dir] == nil {
			argv, targets = append(argv, "--workspace"), []string{"--workspace"}
		}
		for _, c := range sortedNames(p.crates[dir]) {
			argv = append(argv, "-p", c)
		}
		groups = append(groups, testplan.Group{Kind: testplan.LangRust, Runner: testplan.RunnerCargo, WorkDir: dir, Targets: targets, Argv: argv})
	}
	for _, dir := range sortedNames(p.alone) {
		groups = append(groups, testplan.Group{Kind: testplan.LangRust, Runner: testplan.RunnerCargo, WorkDir: dir, Targets: []string{"."}, Argv: cargoTest(root, dir)})
	}
	return groups, unplaced
}

// cargoTest asks for the locked versions only where there is a lock file: without
// one cargo refuses, whatever the code.
func cargoTest(root, dir string) []string {
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(dir), "Cargo.lock")); err != nil {
		return []string{"cargo", "test"}
	}
	return []string{"cargo", "test", "--locked"}
}

// unitSet is directory -> units to test in it; a nil inner map means all.
type unitSet map[string]map[string]bool

func (s unitSet) all(dir string) { s[dir] = nil }

func (s unitSet) add(dir string, names ...string) {
	have, ok := s[dir]
	if ok && have == nil {
		return
	}
	if have == nil {
		have = map[string]bool{}
		s[dir] = have
	}
	for _, n := range names {
		have[n] = true
	}
}

type gatePlan struct {
	root             string
	crates, packages unitSet
	alone            map[string]bool           // crates their workspace excludes
	suites           map[string]testplan.Group // kind and project -> its whole suite
	forced           map[string]bool           // suites that run whatever was reached
	workspaces       map[string]*cargoWorkspace
	graph            *goGraph
}

func (p *gatePlan) goFile(file string, dependents bool) bool {
	if fixture, _, found := strings.Cut("/"+file, "/testdata/"); found {
		dir, ok := nearestFile(p.root, path.Clean("."+fixture), "go.mod")
		if ok && dependents {
			p.packages.all(dir)
		}
		return ok
	}
	dir, ok := nearestFile(p.root, path.Dir(file), "go.mod")
	if !ok {
		return false
	}
	if p.graph == nil {
		p.graph = readGoGraph(p.root)
	}
	pkg := p.graph.at[path.Dir(file)]
	switch {
	case !dependents:
		if pkg != nil {
			p.packages.add(dir, pkg.rel)
		}
	case pkg == nil || !p.graph.complete:
		p.packages.all(dir)
	default:
		tested := map[string]bool{}
		units := p.graph.dependents(pkg)
		for _, u := range units {
			tested[u.module] = tested[u.module] || u.hasTests
		}
		if !tested[dir] {
			p.packages.all(dir)
		}
		for _, u := range units {
			if tested[u.module] {
				p.packages.add(u.module, u.rel)
			}
		}
	}
	return true
}

func (p *gatePlan) rustFile(file string, dependents bool) bool {
	dir, ok := cargoWorkspaceOf(p.root, file)
	if !ok {
		return false
	}
	w := p.workspaces[dir]
	if w == nil {
		w = readCargoWorkspace(p.root, dir)
		p.workspaces[dir] = w
	}
	home, isCrate := crateOf(p.root, file)
	name := w.names[home]
	switch {
	case isCrate && name != "" && !dependents:
		p.crates.add(dir, name)
	case isCrate && name != "" && w.complete:
		p.crates.add(dir, w.dependents(name)...)
	case isCrate && w.excludes(home):
		if !dependents {
			return false // a fixture's tests are not this project's to run
		}
		p.alone[home] = true
	case dependents:
		p.crates.all(dir)
	default:
		return false
	}
	return true
}

// project plans the whole suite of the project file is in.
func (p *gatePlan) project(lang, file string, force bool) bool {
	suite, ok := wholeSuite(p.root, lang, path.Dir(file))
	if ok {
		key := suite.Kind + "\x00" + suite.WorkDir
		p.suites[key] = suite
		p.forced[key] = p.forced[key] || force
	}
	return ok
}

// otherFile is for what is not source: a manifest, a fixture, a document. The
// build or a test may read it, so every project around it runs in full. It is
// false for source in a language whose tests cannot be run here, because the
// projects around it passing says nothing about it.
func (p *gatePlan) otherFile(file string) bool {
	if dir, ok := nearestFile(p.root, path.Dir(file), "go.mod"); ok {
		p.packages.all(dir)
	}
	if dir, ok := cargoWorkspaceOf(p.root, file); ok {
		p.crates.all(dir)
	}
	for _, manifest := range []string{"pyproject.toml", "setup.py", "setup.cfg", "pytest.ini", "tox.ini"} {
		if _, ok := nearestFile(p.root, path.Dir(file), manifest); ok {
			p.project(testplan.LangPython, file, true)
			break
		}
	}
	node := p.project(testplan.LangTypeScript, file, true)
	switch strings.ToLower(path.Ext(file)) {
	case ".js", ".jsx", ".mjs", ".cjs", ".vue", ".svelte":
		return node
	case ".java", ".kt", ".scala", ".rb", ".php", ".cs", ".ex", ".dart":
		return false
	}
	return true
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// pytestCollects reports whether pytest would collect the file by itself.
func pytestCollects(p string) bool {
	base := path.Base(p)
	return strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")
}

// wholeSuite is the command that runs every test of the project dir is in.
func wholeSuite(root, lang, dir string) (testplan.Group, bool) {
	probe := map[string]string{testplan.LangPython: "test_manvi_probe.py", testplan.LangTypeScript: "manvi-probe.test.ts"}[lang]
	if probe == "" {
		return testplan.Group{}, false
	}
	groups := testplan.PlanTests(root, []string{path.Join(dir, probe)}, testplan.Options{}).Groups
	if len(groups) != 1 {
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

// goPackage is one package directory, built for this host.
type goPackage struct {
	module, rel   string // the module's directory, and the package's under it
	hasTests      bool
	users, tester []*goPackage // whose code, and whose tests, import it
}

// goGraph is every package of the checkout, across its modules.
type goGraph struct {
	at       map[string]*goPackage // directory -> package
	complete bool
}

var (
	goModuleLine = regexp.MustCompile(`(?m)^module\s+"?([^\s"]+)`)
	goReplace    = regexp.MustCompile(`(?m)^\s*(?:replace\s+)?\S+(?:\s+v\S+)?\s+=>\s+(\.{1,2}(?:/\S*)?)\s*(?://.*)?$`)
)

func readGoGraph(root string) *goGraph {
	g := &goGraph{at: map[string]*goPackage{}}
	modules := map[string]string{} // directory -> module path
	linked := map[[2]string]bool{} // module directory, the module directory it replaces with
	_, workErr := os.Stat(filepath.Join(root, "go.work"))
	type use struct {
		by   *goPackage
		path string
		test bool
	}
	var uses []use
	files := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			n := d.Name()
			if rel != "." && (n == "testdata" || n == "vendor" || n == "node_modules" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_")) {
				return filepath.SkipDir
			}
			mod, err := os.ReadFile(filepath.Join(p, "go.mod")) //nolint:gosec // inside the reviewed checkout
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if m := goModuleLine.FindSubmatch(mod); m != nil {
				modules[rel] = string(m[1])
			}
			for _, r := range goReplace.FindAllSubmatch(mod, -1) {
				linked[[2]string{rel, path.Join(rel, string(r[1]))}] = true
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || !d.Type().IsRegular() {
			return nil
		}
		if files++; files > affectedTestsGateMaxFiles {
			return errors.New("too many files")
		}
		if match, err := build.Default.MatchFile(filepath.Dir(p), d.Name()); err != nil || !match {
			return err // built on another platform, or only with a tag
		}
		dir := path.Dir(rel)
		module := dir
		for modules[module] == "" {
			if module == "." {
				return nil // in no module
			}
			module = path.Dir(module)
		}
		pkg := g.at[dir]
		if pkg == nil {
			pkg = &goPackage{module: module, rel: under(module, dir)}
			g.at[dir] = pkg
		}
		test := strings.HasSuffix(rel, "_test.go")
		pkg.hasTests = pkg.hasTests || test
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			name, _ := strconv.Unquote(imp.Path.Value)
			uses = append(uses, use{pkg, name, test})
		}
		return nil
	})
	g.complete = err == nil
	named := map[string]*goPackage{}
	for _, dir := range sortedNames(g.at) {
		if name := path.Join(modules[g.at[dir].module], g.at[dir].rel); named[name] == nil {
			named[name] = g.at[dir]
		}
	}
	for _, u := range uses {
		used := named[u.path]
		if used == nil || (used.module != u.by.module && workErr != nil && !linked[[2]string{u.by.module, used.module}]) {
			continue
		}
		if u.test {
			used.tester = append(used.tester, u.by)
		} else {
			used.users = append(used.users, u.by)
		}
	}
	return g
}

func under(base, dir string) string {
	if base == "." {
		return dir
	}
	if dir == base {
		return "."
	}
	return strings.TrimPrefix(dir, base+"/")
}

// dependents is pkg and every package whose code or tests build it. One without
// tests stays: go test compiles it, which is a check of its own.
func (g *goGraph) dependents(pkg *goPackage) []*goPackage {
	seen, all := map[*goPackage]bool{pkg: true}, []*goPackage{pkg}
	for i := 0; i < len(all); i++ {
		for _, u := range all[i].users {
			if !seen[u] {
				seen[u] = true
				all = append(all, u)
			}
		}
	}
	for _, p := range slices.Clone(all) {
		for _, t := range p.tester {
			if !seen[t] {
				seen[t] = true
				all = append(all, t)
			}
		}
	}
	return all
}

// cargoWorkspace is which crates of a workspace depend on which.
type cargoWorkspace struct {
	dir      string
	names    map[string]string   // directory -> crate
	users    map[string][]string // crate -> crates that name it as a dependency
	exclude  []string
	complete bool
}

var (
	cargoTable   = regexp.MustCompile(`^\s*\[\[?\s*([A-Za-z0-9_-](?:"[^"]*"|'[^']*'|[^\]"'])*?)\s*\]\]?\s*(?:#.*)?$`)
	cargoKey     = regexp.MustCompile(`^\s*["']?([A-Za-z0-9_-]+)["']?\s*(?:\.\s*([A-Za-z0-9_-]+)\s*)?=`)
	cargoRename  = regexp.MustCompile(`\bpackage\s*=\s*["']([^"']+)["']`)
	cargoPathDep = regexp.MustCompile(`\bpath\s*=\s*["']([^"']+)["']`)
	cargoQuoted  = regexp.MustCompile(`"([^"]*)"|'([^']*)'`)
	cargoComment = regexp.MustCompile(`(?m)^\s*#.*$`)
)

func readManifest(root, dir string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dir), "Cargo.toml")) //nolint:gosec // inside the reviewed checkout
	return cargoComment.ReplaceAllString(string(raw), ""), err == nil
}

// tables calls fn for every line of a manifest with the table it is in, and once
// with an empty line for the table's own header.
func tables(manifest string, fn func(table, line string)) {
	table := ""
	for line := range strings.Lines(manifest) {
		line = strings.TrimRight(line, "\r\n")
		if m := cargoTable.FindStringSubmatch(line); m != nil {
			table, line = strings.NewReplacer(`"`, "", "'", "").Replace(m[1]), ""
		}
		fn(table, line)
	}
}

func hasTable(manifest, want string) bool {
	found := false
	tables(manifest, func(table, _ string) { found = found || table == want || strings.HasPrefix(table, want+".") })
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

// crateOf is the directory of the nearest manifest above file that is a package.
func crateOf(root, file string) (string, bool) {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if text, ok := readManifest(root, dir); ok && hasTable(text, "package") {
			return dir, true
		}
		if dir == "." || dir == "/" {
			return "", false
		}
	}
}

func (w *cargoWorkspace) excludes(dir string) bool {
	return dir != w.dir && slices.ContainsFunc(w.exclude, func(x string) bool {
		x = path.Join(w.dir, x)
		return dir == x || strings.HasPrefix(dir, x+"/")
	})
}

func readCargoWorkspace(root, dir string) *cargoWorkspace {
	w := &cargoWorkspace{dir: dir, names: map[string]string{}, users: map[string][]string{}, complete: true}
	top, ok := readManifest(root, dir)
	if !ok {
		w.complete = false
		return w
	}
	type shared struct{ name, dir string }
	inherited := map[string]shared{} // a workspace dependency's key -> what it names
	lists := map[string][]string{}
	open := ""
	inherit := func(key, line string) {
		d := inherited[key]
		if m := cargoRename.FindStringSubmatch(line); m != nil {
			d.name = m[1]
		}
		if m := cargoPathDep.FindStringSubmatch(line); m != nil {
			d.dir = path.Join(dir, m[1])
		}
		inherited[key] = d
	}
	tables(top, func(table, line string) {
		switch {
		case table == "workspace":
			if m := cargoKey.FindStringSubmatch(line); m != nil {
				open = m[1]
			}
			for _, q := range cargoQuoted.FindAllStringSubmatch(line, -1) {
				lists[open] = append(lists[open], q[1]+q[2])
			}
		case table == "workspace.dependencies":
			if m := cargoKey.FindStringSubmatch(line); m != nil {
				inherit(m[1], line)
			}
		case strings.HasPrefix(table, "workspace.dependencies."):
			inherit(strings.TrimPrefix(table, "workspace.dependencies."), line)
		}
	})
	w.exclude = lists["exclude"]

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
	needs, seen := map[string]map[string]bool{}, map[string]bool{}
	for len(todo) > 0 {
		d := path.Clean(todo[0])
		todo = todo[1:]
		if seen[d] || d == ".." || strings.HasPrefix(d, "../") || w.excludes(d) || (dir != "." && d != dir && !strings.HasPrefix(d, dir+"/")) {
			continue
		}
		seen[d] = true
		text, ok := readManifest(root, d)
		if !ok {
			continue // a member glob also matches plain directories
		}
		names := map[string]bool{}
		depend := func(key, line string) {
			names[key] = true
			if s, ok := inherited[key]; ok {
				names[s.name] = true
				if s.dir != "" {
					todo = append(todo, s.dir) // a path dependency is a member too
				}
			}
			if m := cargoRename.FindStringSubmatch(line); m != nil {
				names[m[1]] = true
			}
			if m := cargoPathDep.FindStringSubmatch(line); m != nil {
				todo = append(todo, path.Join(d, m[1]))
			}
		}
		tables(text, func(table, line string) {
			if strings.HasPrefix(table, "workspace") || strings.HasPrefix(table, "patch") {
				return
			}
			if i := strings.LastIndex(table, "dependencies."); i >= 0 {
				depend(table[i+len("dependencies."):], line)
			} else if strings.HasSuffix(table, "dependencies") {
				if m := cargoKey.FindStringSubmatch(line); m != nil {
					depend(m[1], line)
				}
			}
		})
		if name := parseCargoPackageName(text); name != "" {
			w.names[d], needs[name] = name, names
		} else if hasTable(text, "package") {
			w.complete = false
		}
	}
	for user, names := range needs {
		for n := range names {
			if needs[n] != nil && n != user {
				w.users[n] = append(w.users[n], user)
			}
		}
	}
	return w
}

// dependents is the crate and every crate of the workspace that depends on it.
func (w *cargoWorkspace) dependents(name string) []string {
	seen, all := map[string]bool{name: true}, []string{name}
	for i := 0; i < len(all); i++ {
		for _, u := range w.users[all[i]] {
			if !seen[u] {
				seen[u] = true
				all = append(all, u)
			}
		}
	}
	return all
}
