package serve

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func gateTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func crateManifest(name, rest string) string {
	return "[package]\nname = \"" + name + "\"\nversion = \"0.1.0\"\n" + rest
}

func gateArgv(t *testing.T, root string, changed, reached []string) ([]string, []string) {
	t.Helper()
	groups, unplaced := planAffectedTestsGate(root, changed, reached, false)
	var out []string
	for _, g := range groups {
		out = append(out, g.WorkDir+"> "+strings.Join(g.Argv, " "))
	}
	return out, unplaced
}

func TestAffectedTestsGatePlansTheChangedUnitAndItsDependents(t *testing.T) {
	t.Parallel()
	rust := map[string]string{
		"Cargo.lock": "",
		"Cargo.toml": "[workspace]\nmembers = [\n  \"crates/*\", # all of them\n]\nexclude = [\"crates/left-out\"]\n" +
			"[workspace.dependencies]\nbase-alias = { package = \"base\", path = \"crates/base\" }\n" + crateManifest("app", "[dependencies]\nmid = { path = \"crates/mid\" }\n"),
		"src/main.rs":                "",
		"crates/base/Cargo.toml":     crateManifest("base", ""),
		"crates/base/src/lib.rs":     "",
		"crates/mid/Cargo.toml":      crateManifest("mid", "[dependencies]\nbase-alias.workspace = true\n"),
		"crates/shared/Cargo.toml":   crateManifest("shared", ""),
		"crates/shared/src/lib.rs":   "",
		"crates/plat/Cargo.toml":     crateManifest("plat", "[features]\n\n[target.'cfg(target_os = \"linux\")'.dependencies]\nshared = { path = '../shared' }\n"),
		"crates/dev/Cargo.toml":      crateManifest("dev", "[dev-dependencies.renamed]\npackage = \"base\"\npath = \"../base\"\n"),
		"crates/alone/Cargo.toml":    crateManifest("alone", "# base = \"1\"\n[dependencies]\nserde = \"1\"\n"),
		"crates/alone/src/lib.rs":    "",
		"crates/left-out/Cargo.toml": crateManifest("left-out", "[dependencies]\nbase = { path = \"../base\" }\n"),
	}
	gomod := map[string]string{
		"go.mod":             "module example.com/m\n\ngo 1.27\n",
		"a/a.go":             "package a\n",
		"a/a_test.go":        "package a\n",
		"b/b.go":             "package b\n\nimport _ \"example.com/m/a\"\n",
		"c/c_test.go":        "package c\n\nimport _ \"example.com/m/b\"\n",
		"d/d_test.go":        "package d\n",
		"e/e.go":             "package e\n",
		"nested/go.mod":      "module example.com/m/nested\n\nreplace example.com/m => ../\n",
		"nested/y/y_test.go": "package y\n\nimport _ \"example.com/m/b\"\n",
		"cmd/main.go":        "package main\n\nimport _ \"example.com/m/a\"\n",
		"win/w.go":           "//go:build never\n\npackage win\n\nimport _ \"example.com/m/a\"\n",
		"win/w_test.go":      "//go:build never\n\npackage win\n",
		"nested/x_test.go":   "package nested\n",
		"a/testdata/x.json":  "{}",
	}
	for _, tc := range []struct {
		name             string
		files            map[string]string
		changed, reached []string
		want, unplaced   []string
	}{
		{"a crate and every dependent, renamed or not", rust, []string{"crates/base/src/lib.rs"}, nil, []string{".> cargo test --locked -p app -p base -p dev -p mid"}, nil},
		{"a leaf crate alone", rust, []string{"crates/alone/src/lib.rs"}, nil, []string{".> cargo test --locked -p alone"}, nil},
		{"what DevMap reached is added", rust, []string{"crates/alone/src/lib.rs"}, []string{"crates/mid/src/lib.rs"}, []string{".> cargo test --locked -p alone -p mid"}, nil},
		{"a platform's dependents", rust, []string{"crates/shared/src/lib.rs"}, nil, []string{".> cargo test --locked -p plat -p shared"}, nil},
		{"an excluded crate runs by itself", rust, []string{"crates/left-out/src/lib.rs"}, nil, []string{"crates/left-out> cargo test"}, nil},
		{"a reached fixture crate is said not to run", rust, []string{"crates/alone/src/lib.rs"}, []string{"crates/left-out/tests/t.rs"}, []string{".> cargo test --locked -p alone"}, []string{"crates/left-out/tests/t.rs"}},
		{
			"a crate no list names runs the workspace", map[string]string{"Cargo.toml": "[workspace]\n" + crateManifest("app", ""), "fix/x/Cargo.toml": crateManifest("x", ""), "fix/x/src/lib.rs": ""},
			[]string{"fix/x/src/lib.rs"},
			nil,
			[]string{".> cargo test --workspace"}, nil,
		},
		{
			"source nobody can test is said not to run", map[string]string{"go.mod": "module m\n", "a.go": "package m\n", "web/package.json": `{"scripts":{"test":"mocha"}}`},
			[]string{"web/app.js", "Main.java"},
			nil,
			[]string{".> go test -count=1 ./..."}, []string{"web/app.js", "Main.java"},
		},
		{"a manifest runs the workspace", rust, []string{"crates/alone/Cargo.toml"}, nil, []string{".> cargo test --locked --workspace"}, nil},
		{"a package, its importers, and tests importing those", gomod, []string{"a/a.go"}, nil, []string{".> go test -count=1 ./a ./b ./c ./cmd", "nested> go test -count=1 ./y"}, nil},
		{"a package nothing tests runs the module", gomod, []string{"e/e.go"}, nil, []string{".> go test -count=1 ./..."}, nil},
		{"a Go fixture runs the module", gomod, []string{"a/testdata/x.json"}, nil, []string{".> go test -count=1 ./..."}, nil},
		{
			"Python with nothing reached runs the suite", map[string]string{"pyproject.toml": "", "src/x.py": ""},
			[]string{"src/x.py"},
			nil,
			[]string{".> pytest -p no:cacheprovider"}, nil,
		},
		{
			"Python runs what was reached", map[string]string{"pyproject.toml": "", "src/x.py": ""},
			[]string{"src/x.py"},
			[]string{"tests/test_x.py"},
			[]string{".> pytest -p no:cacheprovider tests/test_x.py"}, nil,
		},
		{
			"Python runs the suite when a reached file is not a plain test file, or data changed", map[string]string{"pyproject.toml": "", "src/x.py": ""},
			[]string{"src/x.py", "tests/data.json"},
			[]string{"tests/test_x.py", "tests/typing_sample.py"},
			[]string{".> pytest -p no:cacheprovider"}, nil,
		},
		{
			"TypeScript with nothing reached runs the suite", map[string]string{"package.json": `{"scripts":{"test":"vitest"}}`, "src/x.ts": ""},
			[]string{"src/x.ts"},
			nil,
			[]string{".> sh -c " + affectedTestsGateLocalBin + " vitest run"}, nil,
		},
		{"a source file in no project is not run, and said so", map[string]string{"x.rs": "", "y.ts": ""}, []string{"x.rs", "y.ts"}, nil, nil, []string{"x.rs", "y.ts"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, unplaced := gateArgv(t, gateTree(t, tc.files), tc.changed, tc.reached)
			if !slices.Equal(got, tc.want) || !slices.Equal(unplaced, tc.unplaced) {
				t.Fatalf("planned %q, unplaced %q; want %q, %q", got, unplaced, tc.want, tc.unplaced)
			}
		})
	}
}

type passingPathChecker struct{ devcouncil.PathChecker }

func (passingPathChecker) ExistingPaths(p []string) ([]string, []string) { return p, nil }
func (passingPathChecker) VerifyPaths(context.Context, []string, string, devcouncil.Baseline) devcouncil.PathReport {
	return devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}
}

func TestAffectedTestsGateNeverVerifiesAFixNoTestRanOn(t *testing.T) {
	root := gateTree(t, map[string]string{"Cargo.toml": crateManifest("only", ""), "src/lib.rs": "", "notes.txt": ""})
	ran := 0
	module := func(run bool, exit int) *PRReviewModule {
		deps := PRReviewDeps{NewVerifier: func(string, string, string) (devcouncil.PathChecker, error) { return passingPathChecker{}, nil }}
		if run {
			deps.RunVerificationCmd = func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
				ran++
				return PRVerifyCmdResult{ExitCode: exit}
			}
		}
		return &PRReviewModule{Deps: deps}
	}
	verify := func(m *PRReviewModule) error {
		_, err := m.verifyAutoFixWorktree(t.Context(), root, []string{"src/lib.rs"}, nil)
		return err
	}
	if err := verify(module(true, 0)); err != nil || ran != 0 {
		t.Fatalf("flag off: err=%v ran=%d; an empty list is verified today without a test", err, ran)
	}
	t.Setenv(affectedTestsGateEnv, "1")
	if err := verify(module(false, 0)); err == nil {
		t.Fatal("a fix was verified although running commands is disabled")
	}
	if err := verify(module(true, 0)); err != nil || ran != 1 {
		t.Fatalf("err=%v ran=%d; want the changed crate's tests to run and the fix to verify", err, ran)
	}
	if err := verify(module(true, 1)); err == nil {
		t.Fatal("a fix whose tests fail was verified")
	}
	on := true
	v := module(true, 0).runPRVerificationChecks(t.Context(), root, PRReviewCoverage{}, &mapclient.Blast{}, nil, PRReviewParams{RunAffectedTests: &on}, "", "", "src/lib.rs")
	if len(v.Checks) != 1 || v.Checks[0].Status != PRCheckPassed || !slices.Equal(v.Checks[0].Targets, []string{"only"}) {
		t.Fatalf("checks %+v", v.Checks)
	}
}

// The sandboxed runner must be able to build a healthy module whose tests write
// beside their source, in a checkout under /tmp, and leave no trace on the host.
func TestAffectedTestsGateRunnerWorksOnAPrivateCopy(t *testing.T) {
	if err := exec.CommandContext(t.Context(), "/usr/bin/bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--", "true").Run(); err != nil {
		t.Logf("NOT COVERED: bubblewrap cannot start here (%v), so the sandboxed build was not run", err)
		return
	}
	work, err := os.MkdirTemp("/tmp", "manvi-gate-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(work) })
	checkout, fix := filepath.Join(work, "checkout"), filepath.Join(work, "fix")
	write := func(root, name, text string) {
		t.Helper()
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(root string, args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput(); err != nil { //nolint:gosec // G204: literal git; the arguments are this test's own
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	write(checkout, "go.mod", "module healthy\n\ngo 1.27\n")
	write(checkout, ".gitignore", "deps/\nnode_modules/\n.env\n")
	write(checkout, "value.go", "package healthy\n\nconst value = 1\n")
	write(checkout, "a_test.go", `package healthy

import (
	"os"
	"testing"
)

func TestA(t *testing.T) {
	if err := os.WriteFile("escape", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if os.WriteFile("deps/escape", nil, 0o600) == nil {
		t.Fatal("the installed dependencies are writable")
	}
	if b, err := os.ReadFile("deps/lib.txt"); err != nil || string(b) != "lib" {
		t.Fatalf("dependencies: %q %v", b, err)
	}
	for _, p := range []string{".env", ".git/config", "node_modules/pkg/.env", "/tmp/manvi-aside/node_modules/pkg/.env"} {
		if b, _ := os.ReadFile(p); len(b) > 0 {
			t.Fatalf("%s is readable", p)
		}
	}
	if _, err := os.ReadFile("node_modules/pkg/index.js"); err != nil {
		t.Fatal(err)
	}
	if value != 2 {
		t.Fatalf("value is %d", value)
	}
}
`)
	git(work, "init", "-q", checkout)
	git(checkout, "add", "-A")
	git(checkout, "commit", "-qm", "x")
	write(checkout, "deps/lib.txt", "lib")
	write(checkout, ".env", "TOKEN=x")
	write(checkout, "node_modules/pkg/index.js", "x")
	write(checkout, "node_modules/pkg/.env", "TOKEN=x")
	git(checkout, "worktree", "add", "-q", "--detach", fix)
	write(fix, "value.go", "package healthy\n\nconst value = 2\n")

	write(checkout, "empty/e.go", "package empty\n")
	argv := []string{"go", "test", "-count=1", "."}
	if res := defaultPRVerifyCmdRunnerForRoot(checkout)(t.Context(), checkout, argv, time.Minute); res.ExitCode == 0 {
		t.Fatalf("flag off: the build passed; the study recorded that it cannot: %s", res.Output)
	}
	t.Setenv(affectedTestsGateEnv, "1")
	if res := affectedTestsGateRunner(fix, checkout)(t.Context(), fix, argv, 4*time.Minute); res.ExitCode != 0 {
		t.Fatalf("the fixed tree: exit %d (%v): %s", res.ExitCode, res.Err, res.Output)
	}
	res := defaultPRVerifyCmdRunnerForRoot(checkout)(t.Context(), checkout, argv, 4*time.Minute)
	if res.ExitCode != 1 || !strings.Contains(res.Output, "value is 1") {
		t.Fatalf("the unfixed tree: exit %d (%v): %s", res.ExitCode, res.Err, res.Output)
	}
	if res := defaultPRVerifyCmdRunnerForRoot(checkout)(t.Context(), checkout, []string{"go", "test", "./empty"}, 4*time.Minute); !errors.Is(res.Err, errNoTestRan) || res.ExitCode != -1 {
		t.Fatalf("a package without tests: exit %d (%v): %s", res.ExitCode, res.Err, res.Output)
	}
	for _, p := range []string{filepath.Join(checkout, "escape"), filepath.Join(fix, "escape"), affectedTestsGateScratch} {
		if _, err := os.Lstat(p); err == nil {
			t.Fatalf("%s reached the host", p)
		}
	}
}

func TestTestsRanNeedsATest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		program, output string
		want            bool
	}{
		{"cargo", "running 0 tests\n\ntest result: ok. 0 passed", false},
		{"cargo", "running 1 test\ntest result: ok. 0 passed; 0 failed; 1 ignored", false},
		{"cargo", "test result: ok. 0 passed\n\ntest result: ok. 1 passed; 0 failed", true},
		{"go", "?   \tm/integ\t[no test files]\n", false},
		{"go", "ok  \tm/a\t0.004s [no tests to run]\n", false},
		{"go", "?   \tm/integ\t[no test files]\nok  \tm/a\t0.004s\n", true},
		{"pytest", "3 skipped in 0.01s", false},
		{"pytest", "\x1b[32m\x1b[1m1017 passed\x1b[0m, 2 skipped in 7.58s", true},
		{"sh", " \x1b[2m      Tests \x1b[22m \x1b[1m\x1b[32m3598 passed\x1b[39m\x1b[22m (3598)\n", true},
		{"sh", "No test files found, exiting with code 0\n", false},
		{"node", "# tests 2\n# pass 2\n", true},
	} {
		if got := testsRan(tc.program, tc.output); got != tc.want {
			t.Errorf("%s %q: %v, want %v", tc.program, tc.output, got, tc.want)
		}
	}
}

func TestAffectedTestsGateNotReadyNeedsTheToolsOwnWords(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]bool{
		"error: failed to get `x` as a dependency of package `y`\n\nCaused by:\n  failed to download\n":  true,
		"error: cannot update the lock file /r/Cargo.lock because --locked was passed to prevent this\n": true,
		"error[E0308]: mismatched types\n3 |     a.expect(\"failed to get the value\");\n":               false,
	} {
		if got := gatePatterns().cargoNotReady.MatchString(out); got != want {
			t.Errorf("cargo %q: %v", out, got)
		}
	}
	if !gatePatterns().goNotReady.MatchString("a.go:2:8: mkdir /root/go/pkg/mod/cache/download/example.com: read-only file system") || gatePatterns().goNotReady.MatchString("open out/r.txt: read-only file system") {
		t.Error("go: a missing module is told from a test's own write")
	}
}

// The auto-fix case: the files come from a worktree and are shown in place of
// the checkout, and the command can see neither the worktree nor its secrets.
func TestAffectedTestsGateRunsAFixWithoutShowingItsWorktree(t *testing.T) {
	if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
		t.Log("NOT COVERED: bubblewrap cannot start here")
		return
	}
	base, err := os.MkdirTemp(".", "atg-fix-") // not under /tmp, which the sandbox hides anyway
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base, err = filepath.Abs(base)
	if err != nil {
		t.Fatal(err)
	}
	repo, wt := filepath.Join(base, "repo"), filepath.Join(base, "wt")
	files := map[string]string{"go.mod": "module m\n\ngo 1.21\n", "a.go": "package m\n\nconst V = 1\n", ".env": "TOKEN=x", "gone/x.txt": "x", "z.txt": "",
		"a_test.go": "package m\n\nimport (\"os\"; \"testing\")\n\nfunc TestV(t *testing.T) {\n\tif V != 2 { t.Fatal(V) }\n\tif _, err := os.ReadFile(" + strconv.Quote(filepath.Join(wt, ".env")) + "); err == nil { t.Fatal(\"read the secret\") }\n}\n"}
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A", "-f"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "x"}, {"worktree", "add", "-q", "--detach", wt}} {
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil { //nolint:gosec // G204: literal git; the arguments are this test's own
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := errors.Join(os.WriteFile(filepath.Join(wt, "a.go"), []byte("package m\n\nconst V = 2\n"), 0o600),
		os.RemoveAll(filepath.Join(wt, "gone")), os.WriteFile(filepath.Join(wt, "gone"), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if res := affectedTestsGateRunner(wt, repo)(t.Context(), wt, []string{"go", "test", "-count=1", "."}, 4*time.Minute); res.ExitCode != 0 || res.Err != nil {
		t.Fatalf("exit %d (%v): %s", res.ExitCode, res.Err, res.Output)
	}
}
