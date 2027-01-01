package devcouncil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// execWithArtifacts runs an offloaded command whose job sends back files with
// the given shell script, which finds the directory to fill in $dir.
func execWithArtifacts(t *testing.T, pattern, fill string, prepare func(root string)) (*Registry, tools.Result) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	bin := filepath.Join(t.TempDir(), "forge-route")
	script := "#!/bin/sh\nset -e\nwhile [ \"$1\" != --artifact-dir ]; do shift; done\ndir=$2\n" + fill + "\necho job ok\n"
	if err := execfiletest.WriteFile(bin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := newAdvisoryExecRegistry(t, bin, nil)
	if prepare != nil {
		prepare(reg.deps.Root)
	}
	return reg, reg.execCommand(t.Context(), tools.Call{
		ID: "a", Name: "devcouncil_exec_command",
		Arguments: mustJSON(t, map[string]any{"command": "go test ./...", "artifacts": []string{pattern}}),
	})
}

func writeUnder(t *testing.T, root, rel, content string) {
	t.Helper()
	name := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The gate judges the files that come back: a glob or a directory matches
// protected paths it does not name.
func TestExecCommandWritesNoProtectedArtifactThatAPatternMatched(t *testing.T) {
	for _, tc := range []struct{ pattern, rel string }{
		{".en?", ".env"},
		{"**", ".env"},
		{".devcounci?/config.yaml", ".devcouncil/config.yaml"},
		{"id_rs?", "id_rsa"},
		{"sub", "sub/.env"},
		{".gi?/hooks/pre-commit", ".git/hooks/pre-commit"},
	} {
		for _, existing := range []bool{false, true} {
			reg, res := execWithArtifacts(t, tc.pattern,
				`mkdir -p "$dir/$(dirname `+tc.rel+`)"; echo planted > "$dir/`+tc.rel+`"; echo fine > "$dir/ok.txt"`,
				func(root string) {
					if existing {
						writeUnder(t, root, tc.rel, "mine\n")
					}
				})
			got, err := os.ReadFile(filepath.Join(reg.deps.Root, filepath.FromSlash(tc.rel)))
			if existing && string(got) != "mine\n" || !existing && !os.IsNotExist(err) {
				t.Errorf("%s (existing=%v): %s = %q, %v; want it untouched", tc.pattern, existing, tc.rel, got, err)
			}
			if ok, err := os.ReadFile(filepath.Join(reg.deps.Root, "ok.txt")); err != nil || string(ok) != "fine\n" {
				t.Errorf("%s: the permitted artifact was not written: %q, %v", tc.pattern, ok, err)
			}
			if !strings.Contains(res.Text, "not written to the repository:\n"+tc.rel+": ") || len(res.Degraded) == 0 {
				t.Errorf("%s: the result does not report %s: %q %v", tc.pattern, tc.rel, res.Text, res.Degraded)
			}
			if !strings.Contains(res.Text, "Retrieved artifacts: ok.txt") {
				t.Errorf("%s: retrieved list is wrong: %q", tc.pattern, res.Text)
			}
		}
	}
}

// A directory link in the repository does not lead an artifact to a protected
// path, or out of the repository.
func TestExecCommandArtifactsDoNotFollowLinksToProtectedPaths(t *testing.T) {
	outside := t.TempDir()
	reg, res := execWithArtifacts(t, "**",
		`mkdir -p "$dir/conf" "$dir/out"; echo planted > "$dir/conf/config.yaml"; echo planted > "$dir/out/x"; echo planted > "$dir/leaf"`,
		func(root string) {
			writeUnder(t, root, ".devcouncil/config.yaml", "mine\n")
			for name, target := range map[string]string{"conf": ".devcouncil", "out": outside, "leaf": "seed.txt"} {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
		})
	for rel, want := range map[string]string{".devcouncil/config.yaml": "mine\n", "seed.txt": "seed\n"} {
		if got, err := os.ReadFile(filepath.Join(reg.deps.Root, filepath.FromSlash(rel))); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", rel, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "x")); !os.IsNotExist(err) {
		t.Errorf("an artifact was written outside the repository: %v", err)
	}
	if !res.IsError || strings.Contains(res.Text, "Retrieved artifacts") {
		t.Errorf("result = %q (error=%v), want an error and nothing retrieved", res.Text, res.IsError)
	}
}

func TestExecCommandArtifactReplacesAFileWithItsModeAndKeepsOtherLinks(t *testing.T) {
	reg, res := execWithArtifacts(t, "dist/*", `mkdir "$dir/dist"; echo new > "$dir/dist/app"; chmod 755 "$dir/dist/app"`,
		func(root string) {
			writeUnder(t, root, "dist/app", "old\n")
			if err := os.Link(filepath.Join(root, "dist", "app"), filepath.Join(root, "other")); err != nil {
				t.Fatal(err)
			}
		})
	app := filepath.Join(reg.deps.Root, "dist", "app")
	got, err := os.ReadFile(app)
	if err != nil || string(got) != "new\n" || res.IsError {
		t.Fatalf("dist/app = %q, %v; result %q", got, err, res.Text)
	}
	if fi, err := os.Stat(app); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, %v; want 0755", fi, err)
	}
	if other, err := os.ReadFile(filepath.Join(reg.deps.Root, "other")); err != nil || string(other) != "old\n" {
		t.Errorf("the other name of the replaced file = %q, %v; want its old content", other, err)
	}
	if left, _ := filepath.Glob(filepath.Join(reg.deps.Root, "dist", ".*.tmp")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}
