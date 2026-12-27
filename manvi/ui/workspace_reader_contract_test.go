package ui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTUIWorkspaceReadersContract enforces two security invariants statically:
//  1. Non-test files in ui and ui/tui (except trustedtool.go, which resolves
//     trusted local tool binaries) must not call filepath.EvalSymlinks.
//  2. Workspace image and file readers (LoadWorkspaceImage,
//     ResolveWorkspaceImage, imageCache.load, and belowAlias) must not call
//     raw os.Open or os.Stat on untrusted targets.
func TestTUIWorkspaceReadersContract(t *testing.T) {
	fset := token.NewFileSet()

	checkDirNoEvalSymlinks := func(dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			if name == "trustedtool.go" {
				continue
			}
			full := filepath.Join(dir, name)
			file, err := parser.ParseFile(fset, full, nil, 0)
			if err != nil {
				t.Fatalf("ParseFile(%s): %v", full, err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if isPkgCall(call, "filepath", "EvalSymlinks") {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: forbidden filepath.EvalSymlinks call in TUI package (use internal/winpath + internal/treefile)", pos.Filename, pos.Line)
				}
				return true
			})
		}
	}

	checkDirNoEvalSymlinks(".")
	checkDirNoEvalSymlinks("tui")

	// Verify workspace image readers and belowAlias do not call raw os.Open or os.Stat.
	for _, spec := range []struct {
		file      string
		funcs     map[string]bool
		forbidden map[string]bool
	}{
		{
			file:      "image.go",
			funcs:     map[string]bool{"LoadWorkspaceImage": true, "ResolveWorkspaceImage": true, "ReadWorkspaceImage": true, "OpenWorkspaceImageDir": true},
			forbidden: map[string]bool{"os.Open": true, "os.Stat": true, "filepath.EvalSymlinks": true},
		},
		{
			file:      filepath.Join("tui", "image_cache.go"),
			funcs:     map[string]bool{"load": true},
			forbidden: map[string]bool{"os.Open": true, "os.Stat": true, "filepath.EvalSymlinks": true},
		},
		{
			file:      filepath.Join("..", "cmd", "manvi", "tui.go"),
			funcs:     map[string]bool{"belowAlias": true},
			forbidden: map[string]bool{"os.Open": true, "os.Stat": true},
		},
	} {
		file, err := parser.ParseFile(fset, spec.file, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", spec.file, err)
		}
		found := map[string]bool{}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !spec.funcs[fn.Name.Name] {
				continue
			}
			found[fn.Name.Name] = true
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				ident, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				callee := ident.Name + "." + sel.Sel.Name
				if spec.forbidden[callee] {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d: %s must not call %s", pos.Filename, pos.Line, fn.Name.Name, callee)
				}
				return true
			})
		}
		for name := range spec.funcs {
			if !found[name] {
				t.Errorf("%s: expected function %s not found", spec.file, name)
			}
		}
	}
}

func isPkgCall(call *ast.CallExpr, pkg, fn string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != fn {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg
}
