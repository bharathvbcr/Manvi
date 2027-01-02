package serve

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestTestFailuresNamesWhatFailed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, program, output string
		want                  []string
	}{
		{"go", "go", "--- FAIL: TestOld (0.00s)\n    --- FAIL: TestOld/sub_case (0.00s)\n        p_test.go:3: x\nFAIL\nFAIL\tm/p\t0.004s\nok  \tm/ok\t0.1s\n--- FAIL: TestP (0.00s)\npanic: boom [recovered, repanicked]\n\ngoroutine 6 [running]:\nFAIL\tm/q\t0.004s\nFAIL\tm/r [build failed]\nFAIL\tm/s\t0.004s\nFAIL\n",
			[]string{"m/p TestOld", "m/p TestOld/sub_case", "m/q TestP", "m/q panic", "m/r [build failed]", "m/s"}},
		{"cargo", "cargo", "running 2 tests\ntest sp - should panic ... FAILED\ntest old ... FAILED\ntest fine ... ok\n\nerror: test failed, to rerun pass `-p a --lib`\n" +
			"running 1 test\nerror: test failed, to rerun pass `-p a --test ab`\n\nCaused by:\n  process didn't exit successfully: `/t/ab-697d14c5` (signal: 6, SIGABRT: process abort signal)\n" +
			"   Doc-tests a\ntest a/src/lib.rs - x (line 1) ... FAILED\n\nerror: doctest failed, to rerun pass `-p a --doc`\n\nerror: 3 targets failed:\n    `-p a --lib`\n",
			[]string{"-p a --doc a/src/lib.rs - x", "-p a --lib old", "-p a --lib sp - should panic", "-p a --test ab", "-p a --test ab signal: 6"}},
		{"cargo build", "cargo", "error[E0308]: mismatched types\nerror: could not compile `c` (lib test) due to 1 previous error\n", []string{"build of `c` (lib test)"}},
		{"pytest", "pytest", "ERROR    root:test_a.py:4 hi\n\x1b[31mFAILED\x1b[0m test_a.py::\x1b[1mtest_x[a - b]\x1b[0m - AssertionError: msg - x\nFAILED test_a.py::test_y - x\nERROR test_a.py::test_e\n===== 2 failed =====\n",
			[]string{"test_a.py::test_e", "test_a.py::test_x[a - b]", "test_a.py::test_y"}},
		{"vitest", "sh", " FAIL  src/a.test.ts > suite > adds\nAssertionError: x\n", []string{"src/a.test.ts > suite > adds"}},
		{"jest", "sh", "FAIL src/a.test.js (5.2 s)\n  ● Console\n  ● suite › adds\n", []string{"src/a.test.js", "suite › adds"}},
		{"node", "node", "    not ok 1 - inner\nnot ok 1 - outer\n✖ spec (1.25ms)\nok 2 - fine\n", []string{"inner", "outer", "spec"}},
		{"swift", "swift", "Test Case 'A.testB' failed (0.0 seconds)\n", []string{"A.testB"}},
		{"nothing", "go", "exit status 1\n", []string{}},
	} {
		if got := sortedNames(testFailures(tc.program, tc.output)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	// Two documentation tests of one item differ only by line, so they are counted.
	one := testFailures("cargo", "test src/lib.rs - x (line 1) ... FAILED\nerror: doctest failed, to rerun pass `--doc`\n")
	two := testFailures("cargo", "test src/lib.rs - x (line 3) ... FAILED\ntest src/lib.rs - x (line 9) ... FAILED\nerror: doctest failed, to rerun pass `--doc`\n")
	if got := newTestFailures(two, one); len(got) != 1 {
		t.Errorf("a second failing example is not new: %q", got)
	}
	if got := newTestFailures(one, two); len(got) != 0 {
		t.Errorf("a repaired example is new: %q", got)
	}
}

// A group that was red before the change can still turn redder.
func TestBaselineFailureDoesNotHideANewOne(t *testing.T) {
	root := gateTree(t, map[string]string{"go.mod": "module m\n\ngo 1.24\n", "a.go": "package m\n", "a_test.go": "package m\n"})
	failing := func(names ...string) PRVerifyCmdRunner {
		out := ""
		for _, n := range names {
			out += "--- FAIL: " + n + " (0.00s)\n"
		}
		return func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: out + "FAIL\tm\t0.01s\n", Err: errors.New("exit status 1")}
		}
	}
	noBuild := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
		return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL\tm [build failed]\n", Err: errors.New("exit status 1")}
	}
	unnamed := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
		return PRVerifyCmdResult{ExitCode: 1, Output: "killed\n", Err: errors.New("exit status 1")}
	}
	for _, tc := range []struct {
		name          string
		changed, base PRVerifyCmdRunner
		status        string
		reason        string
	}{
		{"a new failure", failing("TestNew", "TestOld"), failing("TestOld"), PRCheckFailed, "not in: m TestNew"},
		{"the build broke", noBuild, failing("TestOld"), PRCheckFailed, "not in: m [build failed]"},
		{"a failure without a name", unnamed, failing("TestOld"), PRCheckFailed, "names none"},
		{"the same failure", failing("TestOld"), failing("TestOld"), PRCheckNotRun, "also failed on the unchanged tree"},
		{"one of two repaired", failing("TestOld"), failing("TestOld", "TestOther"), PRCheckNotRun, "also failed on the unchanged tree"},
		{"nothing to compare", unnamed, unnamed, PRCheckNotRun, "also failed on the unchanged tree"},
	} {
		checks := runAffectedTestsGate(t.Context(), root, []string{"a.go"}, nil, false, tc.changed, sameTreeBaseline(root, tc.base))
		if len(checks) != 1 || checks[0].Status != tc.status || !strings.Contains(checks[0].Reason, tc.reason) {
			t.Errorf("%s: %+v, want %s with %q", tc.name, checks, tc.status, tc.reason)
		}
	}
}

// The same with the real tools: cargo has to go on past the crate that was red
// already, and a new failure is found in output longer than the excerpt.
func TestBaselineComparesWholeRunsOfRealTools(t *testing.T) {
	if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
		t.Skip("needs bubblewrap")
	}
	setAffectedTestsGateForTest(t, true)
	on := true
	run := func(root, file, broken string) PRVerificationCheck {
		t.Helper()
		gitIn(t, root, "init", "-q")
		gitIn(t, root, "add", "-A")
		gitIn(t, root, "commit", "-qm", "base")
		base := gitIn(t, root, "rev-parse", "HEAD")
		writeVerifyFixture(t, root, file, broken)
		gitIn(t, root, "commit", "-qam", "head")
		m := &PRReviewModule{Deps: PRReviewDeps{AllowVerificationExec: true}}
		checks := m.runPRVerificationChecks(t.Context(), root, PRReviewCoverage{}, &mapclient.Blast{Complete: true}, nil,
			PRReviewParams{RunAffectedTests: &on, BaseSHA: base, HeadSHA: gitIn(t, root, "rev-parse", "HEAD")}, PRCheckPassed, "", file).Checks
		if len(checks) != 1 {
			t.Fatalf("checks = %+v", checks)
		}
		return checks[0]
	}
	t.Run("cargo", func(t *testing.T) {
		if _, err := exec.LookPath("cargo"); err != nil {
			t.Skip("cargo not on PATH")
		}
		root := gateTree(t, map[string]string{
			"Cargo.toml":      "[workspace]\nmembers = [\"a\", \"b\"]\nresolver = \"2\"\n",
			"a/Cargo.toml":    crateManifest("a", "edition = \"2021\"\n[dependencies]\nb = { path = \"../b\" }\n"),
			"a/src/lib.rs":    "#[test]\nfn old() { assert_eq!(b::two(), 3); }\n",
			"b/Cargo.toml":    crateManifest("b", "edition = \"2021\"\n"),
			"b/src/lib.rs":    "pub fn two() -> i32 { 2 }\n",
			"b/tests/new.rs":  "#[test]\nfn new() { assert_eq!(b::two(), 2); }\n",
			"b/src/unused.rs": "",
		})
		if c := run(root, "b/src/lib.rs", "pub fn two() -> i32 { 1 }\n"); c.Status != PRCheckFailed || !strings.Contains(c.Reason, "--test new new") {
			t.Errorf("a crate that broke behind one that was broken: %+v", c)
		}
	})
	t.Run("go", func(t *testing.T) {
		root := gateTree(t, map[string]string{
			"go.mod": "module m\n\ngo 1.24\n",
			"v.go":   "package m\n\nconst v = 1\n",
			"v_test.go": `package m

import (
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	if v != 1 {
		t.Fatal("v changed")
	}
}

func TestOld(t *testing.T) { t.Fatal(strings.Repeat("noise\n", 50_000)) }
`,
		})
		if c := run(root, "v.go", "package m\n\nconst v = 2\n"); c.Status != PRCheckFailed || !strings.Contains(c.Reason, "not in: m TestNew") {
			t.Errorf("a new failure ahead of a long old one: status %s, reason %q", c.Status, c.Reason)
		}
	})
}
