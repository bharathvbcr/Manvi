package hostprogram

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// byName lists the places allowed to start git or gh by name. There are none.
var byName = map[string]string{}

// named reports whether expr is, or builds a list that begins with, the name
// git or gh.
func named(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(e.Value)
		s = strings.TrimSuffix(strings.ToLower(s), ".exe")
		return err == nil && (s == "git" || s == "gh")
	case *ast.CompositeLit:
		return len(e.Elts) > 0 && named(e.Elts[0])
	case *ast.CallExpr:
		if fn, ok := e.Fun.(*ast.Ident); ok && fn.Name == "append" && len(e.Args) > 0 {
			return named(e.Args[0])
		}
	}
	return false
}

// starts returns the positions in file that start git or gh by name: an
// exec.Command of the literal, or a list of arguments beginning with it that
// does not say the program is to be found by this package.
func starts(set *token.FileSet, file *ast.File) []string {
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "exec" {
				return true
			}
			at := map[string]int{"Command": 0, "CommandContext": 1}
			if i, ok := at[sel.Sel.Name]; ok && len(n.Args) > i && named(n.Args[i]) {
				found = append(found, set.Position(n.Pos()).String())
			}
		case *ast.CompositeLit:
			argv, marked := false, false
			for _, elt := range n.Elts {
				pair, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := pair.Key.(*ast.Ident)
				if !ok {
					continue
				}
				argv = argv || (key.Name == "argv" && named(pair.Value))
				value, ok := pair.Value.(*ast.Ident)
				marked = marked || (key.Name == "hostProgram" && ok && value.Name == "true")
			}
			if argv && !marked {
				found = append(found, set.Position(n.Pos()).String())
			}
		}
		return true
	})
	return found
}

func TestNoGitOrGhIsStartedByName(t *testing.T) {
	module, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(module, "go.mod")); err != nil {
		t.Fatalf("not the module's folder: %v", err)
	}
	set := token.NewFileSet()
	files := 0
	err = filepath.WalkDir(module, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// hostprogramtest sets tests up with the installed git.
			if name := d.Name(); name == "testdata" || name == "hostprogramtest" || (path != module && strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(set, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		rel, _ := filepath.Rel(module, path)
		if _, ok := byName[filepath.ToSlash(rel)]; ok {
			return nil
		}
		for _, at := range starts(set, file) {
			t.Errorf("%s starts git or gh by name; use hostprogram", at)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("only %d files read", files)
	}
}

func TestTheSourceCheckSeesEachForm(t *testing.T) {
	const source = `package p
func f() {
	exec.Command("git", "status")
	exec.CommandContext(ctx, "gh")
	exec.Command("GIT.exe")
	_ = spec{argv: []string{"git"}}
	_ = spec{argv: append([]string{"git", "-c"}, args...)}
	_ = spec{hostProgram: true, argv: []string{"git"}}
	exec.Command("sh", "-c", "git status")
}`
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "p.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	if got := starts(set, file); len(got) != 5 {
		t.Fatalf("found %d of 5: %v", len(got), got)
	}
}
