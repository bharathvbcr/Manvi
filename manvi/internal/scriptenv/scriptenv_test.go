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
