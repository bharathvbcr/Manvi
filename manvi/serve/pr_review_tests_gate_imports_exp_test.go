package serve

import (
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// importsDiffer compares goFileImports with go/parser on one file.
func importsDiffer(t *testing.T, name string, body []byte) (refused bool) {
	t.Helper()
	var want []string
	f, wantErr := parser.ParseFile(token.NewFileSet(), name, body, parser.ImportsOnly)
	if wantErr == nil {
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, path)
		}
	}
	got, gotErr := goFileImports(body)
	if (gotErr != nil) != (wantErr != nil) || !slices.Equal(got, want) {
		t.Errorf("%s: got %q, %v; go/parser says %q, %v", name, got, gotErr, want, wantErr)
	}
	return wantErr != nil
}

// goFileImports must agree with go/parser on every Go file at hand, the
// standard library's deliberately broken test files included.
func TestGoFileImportsAgreesWithGoParser(t *testing.T) {
	roots := []string{".."}
	if build.Default.GOROOT != "" {
		roots = append(roots, filepath.Join(build.Default.GOROOT, "src"))
	}
	checked := 0
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !strings.HasSuffix(p, ".go") || !d.Type().IsRegular() {
				return err
			}
			body, err := os.ReadFile(p) //nolint:gosec // a source file found by walking
			if err != nil {
				return err
			}
			importsDiffer(t, p, body)
			checked++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d files", checked)
	if checked < 100 {
		t.Fatalf("compared %d files: too few to mean anything", checked)
	}
}

// Every one-byte change to a header that uses the whole grammar.
func TestGoFileImportsAgreesOnBrokenHeaders(t *testing.T) {
	const header = "// c\npackage a /* b */\n\nimport \"x/y\"\nimport (\n\tz \"z\"\n\t. `w`; _ \"v\"\n\n\t// d\n\t\"u\")\nimport ()\n\nvar q = 1\n"
	refused, checked := 0, 0
	check := func(body string) {
		checked++
		if importsDiffer(t, strconv.Quote(body), []byte(body)) {
			refused++
		}
	}
	for i := range len(header) {
		check(header[:i])
		check(header[:i] + header[i+1:])
		for _, c := range "\n;()\"`_.a /*\x00\xff" {
			check(header[:i] + string(c) + header[i+1:])
			check(header[:i] + string(c) + header[i:])
		}
	}
	t.Logf("%d headers, %d refused by go/parser", checked, refused)
	if refused == 0 || refused == checked {
		t.Fatalf("%d of %d refused: the comparison means nothing", refused, checked)
	}
}
