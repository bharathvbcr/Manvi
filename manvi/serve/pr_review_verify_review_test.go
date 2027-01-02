package serve

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func affectedAndRequired(t *testing.T, root string, changed []string, blast *mapclient.Blast, required ...PRRequiredCheck) []PRVerificationCheck {
	t.Helper()
	on := true
	m := &PRReviewModule{Deps: PRReviewDeps{AllowVerificationExec: true}}
	return m.runPRVerificationChecks(t.Context(), root, PRReviewCoverage{}, blast, nil,
		PRReviewParams{RunAffectedTests: &on, RequiredChecks: required}, PRCheckPassed, "", changed...).Checks
}

// A changed crate with no test exits 0 having shown nothing. The operator's own
// `cargo test --no-run` also runs none, and is answered by its exit status.
func TestAffectedTestsThatRanNothingAreNotRun(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("cargo not on PATH")
	}
	setAffectedTestsGateForTest(t, false)
	root := t.TempDir()
	writeVerifyFixture(t, root, "Cargo.toml", "[workspace]\nmembers = [\"core\"]\nresolver = \"2\"\n")
	writeVerifyFixture(t, root, "core/Cargo.toml", "[package]\nname = \"core1\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
	writeVerifyFixture(t, root, "core/src/lib.rs", "pub fn answer() -> i32 { 42 }\n")

	run := func(t *testing.T) {
		checks := affectedAndRequired(t, root, []string{"core/src/lib.rs"}, &mapclient.Blast{Complete: true},
			PRRequiredCheck{Name: "compiles", Command: []string{"cargo", "test", "--no-run"}})
		if len(checks) != 2 {
			t.Fatalf("checks = %+v", checks)
		}
		if c := checks[0]; c.Name != "affected_tests:rust" || c.Status != PRCheckNotRun || c.Reason != errNoTestRan.Error() {
			t.Errorf("affected tests of a crate without tests: %+v", c)
		}
		if c := checks[1]; c.Status != PRCheckPassed {
			t.Errorf("required check: %+v", c)
		}
	}
	t.Run("private copy", func(t *testing.T) {
		if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
			t.Skip("needs bubblewrap")
		}
		run(t)
	})
	t.Run("private copy with gate", func(t *testing.T) {
		if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
			t.Skip("needs bubblewrap")
		}
		setAffectedTestsGateForTest(t, true)
		run(t)
	})
	t.Run("in place", func(t *testing.T) {
		passThroughContainment(t)
		run(t)
	})
}

// passThroughContainment runs verification commands without a sandbox, on the
// path taken by every backend but bubblewrap.
func passThroughContainment(t *testing.T) {
	t.Helper()
	probe, wrap := prVerifyProbeContainment, prVerifyWrapExec
	t.Cleanup(func() { prVerifyProbeContainment, prVerifyWrapExec = probe, wrap })
	prVerifyProbeContainment = func(context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{Backend: sandbox.ContainmentBackendLandlock}
	}
	prVerifyWrapExec = func(_ context.Context, _ sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}
}

// builtCheckout is a repository with ignored build outputs left by an earlier step.
func builtCheckout(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeVerifyFixture(t, root, ".gitignore", "dist/\ncoverage/\ntarget/\nout/\n")
	writeVerifyFixture(t, root, "src.txt", "x")
	gitIn(t, root, "init", "-q")
	gitIn(t, root, "add", "-A")
	gitIn(t, root, "commit", "-qm", "init")
	writeVerifyFixture(t, root, "dist/js/built.js", "built")
	writeVerifyFixture(t, root, "dist/.env", "TOKEN=x")
	writeVerifyFixture(t, root, "coverage/lcov.info", "TN:")
	writeVerifyFixture(t, root, "target/site.txt", "site")
	writeVerifyFixture(t, root, "out/dep/.git/config", "[remote]")
	return root
}

func TestRequiredChecksSeeIgnoredBuildOutputs(t *testing.T) {
	if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
		t.Skip("needs bubblewrap")
	}
	setAffectedTestsGateForTest(t, false)
	root := builtCheckout(t)
	check := func(name, script string) PRVerificationCheck {
		t.Helper()
		checks := affectedAndRequired(t, root, nil, nil, PRRequiredCheck{Name: name, Command: []string{"sh", "-c", script}})
		return checks[len(checks)-1]
	}
	if c := check("reads", "cat dist/js/built.js coverage/lcov.info target/site.txt"); c.Status != PRCheckPassed {
		t.Errorf("a check that reads what an earlier step built: %+v", c)
	}
	if c := check("rebuilds", "rm -r coverage dist/js && mkdir coverage && echo new > dist/built.js"); c.Status != PRCheckPassed {
		t.Errorf("a check that builds again: %+v", c)
	}
	if c := check("secret", "! grep -q TOKEN dist/.env"); c.Status != PRCheckPassed {
		t.Errorf("a secret in a build output is readable: %+v", c)
	}
	if raw, err := os.ReadFile(filepath.Join(root, "dist", "js", "built.js")); err != nil || string(raw) != "built" { //nolint:gosec // G304: test fixture
		t.Errorf("the host's own build output changed: %q %v", raw, err)
	}
}

func TestPlanPrivateCopyShowsBuildOutputsOnRequest(t *testing.T) {
	root := builtCheckout(t)
	big, err := os.Create(filepath.Join(root, "target", "big")) //nolint:gosec // G304: test fixture
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(big.Truncate(buildOutputsMaxBytes+1), big.Close()); err != nil {
		t.Fatal(err)
	}
	names, private, err := planPrivateCopy(t.Context(), root, root, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"dist", "dist/js", "dist/js/built.js", "coverage/lcov.info"} {
		if !slices.Contains(names, want) {
			t.Errorf("%s is not copied: %v", want, names)
		}
	}
	if slices.Contains(names, "dist/.env") {
		t.Error("a secret is copied")
	}
	// Too large to copy, or a repository of its own: shown read-only instead.
	for _, dir := range []string{"target", "out"} {
		if !slices.Contains(private.Keep, dir) || slices.ContainsFunc(names, func(n string) bool { return n == dir || strings.HasPrefix(n, dir+"/") }) {
			t.Errorf("%s: Keep=%v names=%v", dir, private.Keep, names)
		}
	}
}

// cargo has to build somewhere when the checkout's own target is read-only.
func TestRequiredCargoCheckBuildsBesideAReadOnlyTarget(t *testing.T) {
	if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
		t.Skip("needs bubblewrap")
	}
	setAffectedTestsGateForTest(t, false)
	root := builtCheckout(t)
	writeVerifyFixture(t, root, "target/dep/.git/HEAD", "x") // so it is mounted, not copied
	res := requiredCheckRunnerForRoot(root)(t.Context(), root, []string{"sh", "-c", `! touch target/x 2>/dev/null && mkdir -p "$CARGO_TARGET_DIR" && touch "$CARGO_TARGET_DIR/x"`}, time.Minute)
	if res.ExitCode != 0 {
		t.Fatalf("exit %d (%v): %s", res.ExitCode, res.Err, res.Output)
	}
}
