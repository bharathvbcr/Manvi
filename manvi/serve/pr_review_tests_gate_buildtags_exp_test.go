package serve

import (
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func hostBuild() *build.Context {
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH = runtime.GOOS, runtime.GOARCH
	return &ctx
}

// goFileBuilds must agree with go/build on every Go file at hand: the standard
// library, which uses every platform suffix and tag, and this module.
func TestGoFileBuildsAgreesWithGoBuild(t *testing.T) {
	roots := []string{".."}
	if src := filepath.Join(build.Default.GOROOT, "src"); build.Default.GOROOT != "" {
		roots = append(roots, src)
	}
	checked, excluded := 0, 0
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			if !strings.HasSuffix(p, ".go") || !d.Type().IsRegular() {
				return nil
			}
			body, err := os.ReadFile(p) //nolint:gosec // a source file found by walking
			if err != nil {
				return err
			}
			goBuild, _ := goConstraintLines(body)
			if strings.Contains(goBuild, "goexperiment.") || strings.Contains(goBuild, "boringcrypto") || strings.Contains(goBuild, "amd64.v") {
				return nil // tool tags, which it says it does not know
			}
			want, wantErr := hostBuild().MatchFile(filepath.Dir(p), d.Name())
			got, gotErr := goFileBuilds(d.Name(), body)
			if got != want || (gotErr != nil) != (wantErr != nil) {
				t.Errorf("%s: got %v, %v; go/build says %v, %v", p, got, gotErr, want, wantErr)
			}
			checked++
			if !want {
				excluded++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d files, %d of them not built here", checked, excluded)
	if checked < 100 || excluded == 0 {
		t.Fatalf("compared %d files, %d excluded: too few to mean anything", checked, excluded)
	}
}

func TestGoFileBuildsEdges(t *testing.T) {
	other := "windows"
	if runtime.GOOS == other {
		other = "linux"
	}
	for _, tc := range []struct{ name, body string }{
		{"a.go", "package a\n"},
		{"a_" + other + ".go", "package a\n"},
		{"a_" + other + "_test.go", "package a\n"},
		{other + ".go", "package a\n"},
		{"_a.go", "package a\n"},
		{"a.go", "//go:build ignore\n\npackage a\n"},
		{"a.go", "/* licence\n//go:build ignore\n*/\n\npackage a\n"},
		{"a.go", "/* one */ /* two */\n//go:build ignore\n\npackage a\n"},
		{"a.go", "// +build ignore\n\npackage a\n"},
		{"a.go", "// +build ignore\npackage a\n"},
		{"a.go", "//go:build " + runtime.GOOS + "\n// +build ignore\n\npackage a\n"},
		{"a.go", "package a\n\n//go:build ignore\n"},
		{"a.go", "//go:build (\n\npackage a\n"},
		{"a.go", "\xef\xbb\xbf//go:build ignore\n\npackage a\n"},
		{"a.go", "//go:build go1.1 && !go1.999\n\npackage a\n"},
		{"a.go", "//go:build cgo\r\n\r\npackage a\r\n"},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		want, wantErr := hostBuild().MatchFile(dir, tc.name)
		got, gotErr := goFileBuilds(tc.name, []byte(tc.body))
		if got != want || (gotErr != nil) != (wantErr != nil) {
			t.Errorf("%s %q: got %v, %v; go/build says %v, %v", tc.name, tc.body, got, gotErr, want, wantErr)
		}
	}
}
