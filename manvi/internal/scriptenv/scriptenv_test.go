package scriptenv

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

const importPath = "github.com/bharathvbcr/Manvi/manvi/internal/scriptenv"

// scriptEnvSources are the files that export MANVI_* variables around a run of
// `go test` or of the manvi binary: verify.sh and the scripts it and the
// release run, and the CI workflows that set them for whole jobs.
var scriptEnvSources = []string{"verify.sh", "scripts/*.sh", ".github/workflows/*.yml"}

// scriptEnvUse matches a MANVI_* name where a script sets or reads it: an
// assignment (NAME=), an export, a shell expansion ($NAME, ${NAME...}), or a
// workflow env key (NAME:). A name merely mentioned in prose is not matched,
// nor a workflow's vars.NAME or secrets.NAME, which are repository settings
// read by the workflow and never exported under that name.
var scriptEnvUse = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.])(?:export\s+|\$\{?)?(MANVI_[A-Z0-9_]*[A-Z0-9])(?:=|:\s|:$|\}|[^A-Za-z0-9_])`)

// Every MANVI_* variable Manvi's own scripts and CI set or read reaches the
// manvi binary and the test binaries those scripts start, and the registry
// refuses a MANVI_* name it does not know. That is how MANVI_FOOTPRINT_SUMMARY,
// set by verify.yml for every leg, failed the --approve-fd end-to-end tests and
// every test that builds a registry on the CI runners while passing locally. So
// the names are read out of the scripts themselves, and each must be one a
// registry accepts once this package is linked.
func TestEveryVariableTheScriptsExportIsAcceptedByTheRegistry(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	names := map[string][]string{}
	for _, pattern := range scriptEnvSources {
		files, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("%s matched no file under %s", pattern, root)
		}
		for _, file := range files {
			data, err := os.ReadFile(file) // #nosec G304 -- a file of this repository named by the fixed patterns above
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "#") {
					continue
				}
				for _, m := range scriptEnvUse.FindAllStringSubmatch(line, -1) {
					names[m[1]] = append(names[m[1]], rel)
				}
			}
		}
	}
	if len(names) == 0 {
		t.Fatal("no MANVI_* variable was found in the scripts; the pattern no longer matches them")
	}
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var unknown []string
	for name, where := range names {
		if err := reg.ValidateEnv([]string{name + "=1"}); err != nil {
			sort.Strings(where)
			unknown = append(unknown, name+" ("+where[0]+"): "+err.Error())
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		t.Fatalf("%d MANVI_* variable(s) the scripts set or read would stop a registry at startup:\n  %s",
			len(unknown), strings.Join(unknown, "\n  "))
	}
}

// The declaration reaches a process only when this package is linked into it,
// and a test binary links only what its package imports. So every non-test
// file that builds a registry imports this package, and a new builder that
// does not fails here instead of on the first CI run that exports one of
// the names.
func TestEveryRegistryBuilderLinksTheDeclarations(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var builders, missing []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || name == "vendor" || (strings.HasPrefix(name, ".") && path != root) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		var flagsName string
		linked := false
		for _, imp := range file.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			switch p {
			case importPath:
				linked = true
			case "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags":
				flagsName = "flags"
				if imp.Name != nil {
					flagsName = imp.Name.Name
				}
			}
		}
		if flagsName == "" {
			return nil
		}
		full, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		builds := false
		ast.Inspect(full, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == flagsName && sel.Sel.Name == "NewHarnessRegistry" {
				builds = true
			}
			return true
		})
		if !builds {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		builders = append(builders, rel)
		if !linked {
			missing = append(missing, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(builders) == 0 {
		t.Fatal("no file calls flags.NewHarnessRegistry; the scan no longer finds the registry builders")
	}
	if len(missing) > 0 {
		t.Fatalf("these files build a flags registry without importing %s, so a test of their package refuses the scripts' variables:\n  %s",
			importPath, strings.Join(missing, "\n  "))
	}
}

// envReadCall reports whether call reads one environment variable by name:
// os.Getenv, os.LookupEnv, or a same-named method or wrapper (an injected
// getenv, a syscall.Getenv), so a read routed through a helper is still seen.
func envReadCall(call *ast.CallExpr) bool {
	if len(call.Args) == 0 {
		return false
	}
	var name string
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	case *ast.Ident:
		name = fn.Name
	default:
		return false
	}
	switch strings.ToLower(name) {
	case "getenv", "lookupenv":
		return true
	}
	return false
}

// manviLiteral returns the MANVI_* name a string literal spells, if it is one.
func manviLiteral(e ast.Expr) (string, bool) {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil || !strings.HasPrefix(s, "MANVI_") || len(s) == len("MANVI_") {
		return "", false
	}
	return s, true
}

// Every MANVI_* variable the module reads itself must be one the registry
// accepts, or the harness that sets it stops Manvi at startup. Waylode sets
// MANVI_HOST_BUDGET_RPC for the budget RPC that cmd/manvi/budget.go reads, and
// with the name missing from the registry Manvi exited at hello with "unknown
// MANVI_ environment variable(s)". Each read whose name argument is a MANVI_*
// literal, or a constant or variable initialised to one in the same package (or
// named through a package selector), is checked against a registry built with
// this package linked.
func TestEveryVariableTheModuleReadsIsAcceptedByTheRegistry(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	type read struct {
		expr          ast.Expr
		pkgDir, where string
	}
	consts := map[string]map[string]string{} // package dir -> identifier -> literal
	byName := map[string][]string{}          // identifier -> literals, any package
	var reads []read
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "vendor", "node_modules", ".git":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.Dir(path)
		if consts[dir] == nil {
			consts[dir] = map[string]string{}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if i < len(n.Values) {
						if s, ok := manviLiteral(n.Values[i]); ok {
							consts[dir][id.Name] = s
							byName[id.Name] = append(byName[id.Name], s)
						}
					}
				}
			case *ast.CallExpr:
				if envReadCall(n) {
					reads = append(reads, read{n.Args[0], dir, fset.Position(n.Pos()).String()})
				}
			}
			return true
		})
		return nil
	})
	if walkErr != nil {
		t.Fatal(walkErr)
	}
	names := map[string]string{}
	for _, r := range reads {
		var found []string
		switch e := r.expr.(type) {
		case *ast.BasicLit:
			if s, ok := manviLiteral(e); ok {
				found = []string{s}
			}
		case *ast.Ident:
			if s, ok := consts[r.pkgDir][e.Name]; ok {
				found = []string{s}
			}
		case *ast.SelectorExpr:
			found = byName[e.Sel.Name]
		}
		for _, s := range found {
			if _, seen := names[s]; !seen {
				names[s] = r.where
			}
		}
	}
	if _, ok := names["MANVI_HOST_BUDGET_RPC"]; !ok {
		t.Fatal("the scan did not find cmd/manvi's read of MANVI_HOST_BUDGET_RPC; it no longer sees the module's reads")
	}
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var unknown []string
	for name, where := range names {
		if err := reg.ValidateEnv([]string{name + "=1"}); err != nil {
			unknown = append(unknown, name+" (read at "+where+")")
		}
	}
	sort.Strings(unknown)
	if len(unknown) > 0 {
		t.Fatalf("%d MANVI_* variable(s) the module reads would stop a registry at startup when set:\n  %s",
			len(unknown), strings.Join(unknown, "\n  "))
	}
}

func TestProxyBridgeAliasAcceptedByRegistry(t *testing.T) {
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.ValidateEnv([]string{"MANVI_PROXY_BRIDGE_BIN=/usr/local/bin/manvi-proxy-bridge"}); err != nil {
		t.Fatalf("MANVI_PROXY_BRIDGE_BIN must be accepted by ValidateEnv: %v", err)
	}
}
