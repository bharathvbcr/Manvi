package serve

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestResolveVerifyExecutablePreservesSymlinkNameAndRejectsCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script and symlink test")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	extDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// Simulate rustup + cargo symlink outside the checkout.
	rustupPath := filepath.Join(extDir, "rustup")
	script := "#!/bin/sh\necho \"invoked_as=$(basename \"$0\")\"\n[ \"$(basename \"$0\")\" = \"cargo\" ]\n"
	if err := execfiletest.WriteFile(rustupPath, []byte(script)); err != nil {
		t.Fatal(err)
	}
	cargoLink := filepath.Join(extDir, "cargo")
	if err := os.Symlink(rustupPath, cargoLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", extDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := resolveVerifyExecutable("cargo", root)
	if err != nil {
		t.Fatalf("resolveVerifyExecutable(cargo): %v", err)
	}
	if got != cargoLink {
		t.Fatalf("resolveVerifyExecutable(cargo) = %q, want symlink path %q (not canonical %q)", got, cargoLink, rustupPath)
	}

	// Checkout-local binary and external symlink pointing into checkout must be refused.
	localBin := filepath.Join(root, "local-cargo")
	if err := execfiletest.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveVerifyExecutable(localBin, root); err == nil {
		t.Fatal("expected checkout-local binary to be refused")
	}
	sneakyLink := filepath.Join(extDir, "sneaky-cargo")
	if err := os.Symlink(localBin, sneakyLink); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveVerifyExecutable(sneakyLink, root); err == nil {
		t.Fatal("expected symlink resolving inside checkout to be refused")
	}

	// Confirm defaultPRVerifyCmdRunnerForRoot invokes the cargo symlink name.
	origWrap := prVerifyWrapExec
	origProbe := prVerifyProbeContainment
	t.Cleanup(func() {
		prVerifyWrapExec = origWrap
		prVerifyProbeContainment = origProbe
	})
	prVerifyProbeContainment = func(context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{Backend: sandbox.ContainmentBackendLandlock}
	}
	prVerifyWrapExec = func(_ context.Context, _ sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		return &sandbox.WrappedCommand{Argv: argv}, nil
	}
	res := defaultPRVerifyCmdRunnerForRoot(root)(t.Context(), root, []string{"cargo", "version"}, 15*time.Second)
	if res.ExitCode != 0 || res.Err != nil || !strings.Contains(res.Output, "invoked_as=cargo") {
		t.Fatalf("expected cargo symlink to run as cargo, got exit=%d err=%v out=%q", res.ExitCode, res.Err, res.Output)
	}
}

func TestDefaultPRVerifyCmdRunnerGoAndRustPassFailAndNotReady(t *testing.T) {
	origWrap := prVerifyWrapExec
	origProbe := prVerifyProbeContainment
	t.Cleanup(func() {
		prVerifyWrapExec = origWrap
		prVerifyProbeContainment = origProbe
	})
	// Use a pass-through wrapper when bubblewrap is absent so we still validate
	// real `go test` and `cargo test` execution, cache freshness, and exit codes.
	if sandbox.ProbeHostContainment(t.Context()).Backend != sandbox.ContainmentBackendBwrap {
		prVerifyProbeContainment = func(context.Context) sandbox.HostContainmentProbe {
			return sandbox.HostContainmentProbe{Backend: sandbox.ContainmentBackendLandlock}
		}
		prVerifyWrapExec = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
			if !spec.ReadOnly {
				t.Errorf("expected ReadOnly=true")
			}
			return &sandbox.WrappedCommand{Argv: argv}, nil
		}
	}

	t.Run("go_module_pass_then_edit_fail", func(t *testing.T) {
		if _, err := exec.LookPath("go"); err != nil {
			t.Skip("go not on PATH")
		}
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeVerifyFixture(t, root, "go.mod", "module example.com/singlego\n\ngo 1.24\n")
		writeVerifyFixture(t, root, "calc.go", "package singlego\n\nfunc Answer() int { return 42 }\n")
		writeVerifyFixture(t, root, "calc_test.go", "package singlego\n\nimport \"testing\"\n\nfunc TestAnswer(t *testing.T) {\n\tif Answer() != 42 {\n\t\tt.Fatalf(\"got %d, want 42\", Answer())\n\t}\n}\n")

		runner := defaultPRVerifyCmdRunnerForRoot(root)
		res := runner(t.Context(), root, []string{"go", "test", "-count=1", "."}, 2*time.Minute)
		chk := verifyCmdResultToCheck("go_pass", PRCheckKindAffectedTests, []string{"."}, res)
		if chk.Status != PRCheckPassed {
			t.Fatalf("green go module: status=%s reason=%q output=%q", chk.Status, chk.Reason, chk.OutputExcerpt)
		}

		// Edit newer than cached build: must fail and surface failing test name.
		writeVerifyFixture(t, root, "calc.go", "package singlego\n\nfunc Answer() int { return 7 }\n")
		res = runner(t.Context(), root, []string{"go", "test", "-count=1", "."}, 2*time.Minute)
		chk = verifyCmdResultToCheck("go_fail", PRCheckKindAffectedTests, []string{"."}, res)
		if chk.Status != PRCheckFailed || !strings.Contains(chk.OutputExcerpt, "TestAnswer") {
			t.Fatalf("broken go module: status=%s reason=%q output=%q", chk.Status, chk.Reason, chk.OutputExcerpt)
		}
	})

	t.Run("rust_crate_pass_then_edit_fail", func(t *testing.T) {
		if _, err := exec.LookPath("cargo"); err != nil {
			t.Skip("cargo not on PATH")
		}
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeVerifyFixture(t, root, "Cargo.toml", "[package]\nname = \"single_rust\"\nversion = \"0.1.0\"\nedition = \"2021\"\n")
		writeVerifyFixture(t, root, "src/lib.rs", "pub fn answer() -> i32 { 42 }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::answer(), 42); }\n}\n")

		runner := defaultPRVerifyCmdRunnerForRoot(root)
		res := runner(t.Context(), root, []string{"cargo", "test"}, 2*time.Minute)
		chk := verifyCmdResultToCheck("rust_pass", PRCheckKindAffectedTests, []string{"single_rust"}, res)
		if chk.Status != PRCheckPassed {
			t.Fatalf("green rust crate: status=%s reason=%q output=%q", chk.Status, chk.Reason, chk.OutputExcerpt)
		}

		// Edit newer than cached build: must fail and surface failing test name.
		writeVerifyFixture(t, root, "src/lib.rs", "pub fn answer() -> i32 { 7 }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn it_works() { assert_eq!(super::answer(), 42); }\n}\n")
		res = runner(t.Context(), root, []string{"cargo", "test"}, 2*time.Minute)
		chk = verifyCmdResultToCheck("rust_fail", PRCheckKindAffectedTests, []string{"single_rust"}, res)
		if chk.Status != PRCheckFailed || !strings.Contains(chk.OutputExcerpt, "it_works") {
			t.Fatalf("broken rust crate: status=%s reason=%q output=%q", chk.Status, chk.Reason, chk.OutputExcerpt)
		}
	})

	t.Run("missing_deps_and_sandbox_setup_return_not_run", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			program  string
			exitCode int
			output   string
			want     bool
		}{
			{"bwrap_setup_error", "go", 1, "bwrap: Can't mkdir /tmp/x: Read-only file system\n", true},
			{"go_missing_module", "go", 1, "a.go:3:8: module lookup disabled by GOPROXY=off\n", true},
			{"go_readonly_cache", "go", 1, "build cache is required, but could not be located: GOCACHE is not defined\n", true},
			{"go_real_test_failure", "go", 1, "--- FAIL: TestFoo (0.00s)\nmodule lookup disabled\nFAIL\n", false},
			{"go_test_prints_bwrap", "go", 1, "ran\nbwrap: no\n--- FAIL: TestFoo (0.00s)\nFAIL\n", false},
			{"go_test_prints_no_cache_then_exits", "go", 1, "build cache is required, but\nFAIL\texample.com/a\t0.012s\nFAIL\n", false},
			{"go_vet_message_mentions_cache", "go", 1, "a.go:1:1: build cache is required, she said\n", false},
			{"cargo_readonly_target", "cargo", 101, "error: failed to open: /w/target/debug/.cargo-lock\n\nCaused by:\n  Read-only file system (os error 30)\n", true},
			{"cargo_test_prints_readonly_then_aborts", "cargo", 101, "\nrunning 1 test\n  Read-only file system (os error 30)\nerror: test failed, to rerun pass `--lib`\n", false},
			{"cargo_missing_dep", "cargo", 101, "error: failed to get `foo` as a dependency\nCaused by:\n  failed to download\n", true},
			{"cargo_real_test_failure", "cargo", 101, "test tests::a ... FAILED\ntest result: FAILED. 0 passed; 1 failed\n", false},
		} {
			err := classifyVerifyBuildNotReady(tc.program, tc.exitCode, tc.output)
			if (err != nil) != tc.want {
				t.Errorf("%s: classifyVerifyBuildNotReady = %v, want non-nil=%t", tc.name, err, tc.want)
			}
		}
	})
}

func TestVerifyOutputTailPreservedAcrossCheckPromptAndAutoFix(t *testing.T) {
	// Build a >10 KiB output with noisy compilation lines followed by the failing test name.
	var sb strings.Builder
	for i := 0; i < 300; i++ {
		sb.WriteString("   Compiling some-workspace-crate v0.1.0 (/checkout/crates/some-crate)\n")
	}
	const failingTest = "tests::test_specific_regression_tail_marker"
	sb.WriteString("failures:\n\n---- " + failingTest + " stdout ----\nassertion failed: left == right\n")
	sb.WriteString("test result: FAILED. 12 passed; 1 failed; 0 ignored\n")
	bigOutput := sb.String()
	if len(bigOutput) < 10*1024 {
		t.Fatalf("expected >10 KiB fixture output, got %d bytes", len(bigOutput))
	}

	// 1. truncateReviewTail keeps tail within byte limit and on valid UTF-8 boundary.
	excerpt := truncateReviewTail(bigOutput, maxPRVerifyOutputExcerpt)
	if len(excerpt) > maxPRVerifyOutputExcerpt || !utf8.ValidString(excerpt) {
		t.Fatalf("excerpt len=%d valid=%t", len(excerpt), utf8.ValidString(excerpt))
	}
	if !strings.Contains(excerpt, failingTest) {
		t.Fatalf("excerpt dropped failing test name %q: %q", failingTest, excerpt)
	}
	if got := truncateReviewTail("ééé", 3); !utf8.ValidString(got) || len(got) > 3 {
		t.Fatalf("truncateReviewTail UTF-8 boundary = %q", got)
	}

	// 2. PRVerificationCheck.OutputExcerpt via runner preserves tail.
	chk := verifyCmdResultToCheck("affected_tests:rust", PRCheckKindAffectedTests, []string{"mdbook"}, PRVerifyCmdResult{
		ExitCode: 101,
		Output:   excerpt,
		Err:      errors.New("exit status 101"),
	})
	if !strings.Contains(chk.OutputExcerpt, failingTest) {
		t.Fatalf("OutputExcerpt missing failing test name: %q", chk.OutputExcerpt)
	}

	// 3. writePRVerificationSection preserves tail in 1,024-byte reviewer prompt excerpt.
	var prompt strings.Builder
	writePRVerificationSection(&prompt, PRReviewCoverage{Measured: true, Status: PRCheckPassed}, PRReviewVerification{
		Checks: []PRVerificationCheck{chk},
	})
	if !strings.Contains(prompt.String(), failingTest) {
		t.Fatalf("writePRVerificationSection dropped failing test name: %s", prompt.String())
	}

	// 4. Auto-fix error message preserves tail (both default and prototype paths).
	wtDir := t.TempDir()
	writeVerifyFixture(t, wtDir, "go.mod", "module example.com/tailtest\n\ngo 1.24\n")
	writeVerifyFixture(t, wtDir, "a.go", "package tailtest\n")
	writeVerifyFixture(t, wtDir, "a_test.go", "package tailtest\n")

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) { return okVerifier{}, nil },
			RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
				return PRVerifyCmdResult{
					ExitCode: 1,
					Output:   truncateReviewTail(bigOutput, maxPRVerifyOutputExcerpt),
					Err:      errors.New("exit status 1"),
				}
			},
		},
	}
	if _, err := mod.verifyAutoFixWorktree(t.Context(), wtDir, []string{"a.go"}, []string{"a_test.go"}); err == nil || !strings.Contains(err.Error(), failingTest) {
		t.Fatalf("default auto-fix error missing failing test tail: %v", err)
	}
	setAffectedTestsGateForTest(t, true)
	if _, err := mod.verifyAutoFixWorktree(t.Context(), wtDir, []string{"a.go"}, []string{"a_test.go"}); err == nil || !strings.Contains(err.Error(), failingTest) {
		t.Fatalf("prototype auto-fix error missing failing test tail: %v", err)
	}
}

func TestRunAutoFixRefusesAffectedTestsWithoutAllowVerificationExecUpfront(t *testing.T) {
	root := t.TempDir()
	writeVerifyFixture(t, root, "a.go", "package main\n\nfunc A() int { return 1 }\n")

	runAffected := true
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			AllowVerificationExec: false,
			RunVerificationCmd:    nil,
		},
	}
	blast := &mapclient.Blast{
		Complete: true,
		Tests:    []mapclient.BlastTest{{Path: "a_test.go", Distance: 1}},
	}
	comments := []PRInlineComment{{Path: "a.go", Line: 3, Body: "bug"}}
	params := PRReviewParams{
		RunAffectedTests: &runAffected,
		AutoFix:          &PRReviewAutoFixConfig{Enabled: true},
	}

	asked := 0
	egress := &capturePromptProvider{onReq: func(llm.Request) { asked++ }}
	res, inTok, outTok := mod.runAutoFix(t.Context(), root, params, blast, nil, nil, nil, "", "", egress, comments, nil, nil, nil)
	if res == nil || res.Verified {
		t.Fatalf("expected unverified auto-fix result, got %+v", res)
	}
	if asked != 0 {
		t.Fatalf("an upfront refusal still asked the model %d times", asked)
	}
	if inTok != 0 || outTok != 0 {
		t.Fatalf("expected 0 token spend on upfront refusal, got in=%d out=%d", inTok, outTok)
	}
	if res.VerifySummary != "affected_tests:not_run" {
		t.Fatalf("VerifySummary = %q, want affected_tests:not_run", res.VerifySummary)
	}
	if !strings.Contains(res.SkippedReason, "AllowVerificationExec") && !strings.Contains(res.SkippedReason, "--allow-verification-exec") {
		t.Fatalf("SkippedReason = %q, want explicit opt-in reason", res.SkippedReason)
	}
}

func TestAffectedTestsGateBuildEnvAndPlanPrivateCopyMdbookStyle(t *testing.T) {
	env := affectedTestsGateBuildEnv("/tmp/private-checkout")
	if !slices.Contains(env, "CARGO_TARGET_DIR="+filepath.FromSlash("/tmp/private-checkout/target")) {
		t.Fatalf("expected CARGO_TARGET_DIR inside private checkout copy, got %v", env)
	}

	// Git repo with git-ignored book/, target/, dist/, deps/, node_modules/.
	repo := t.TempDir()
	writeVerifyFixture(t, repo, ".gitignore", "target/\nbook/\ndist/\ndeps/\nnode_modules/\n")
	writeVerifyFixture(t, repo, "Cargo.toml", "[package]\nname = \"booktest\"\nversion = \"0.1.0\"\n")
	writeVerifyFixture(t, repo, "src/lib.rs", "")
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "init")
	writeVerifyFixture(t, repo, "book/index.html", "stale")
	writeVerifyFixture(t, repo, "dist/out.js", "stale")
	writeVerifyFixture(t, repo, "target/debug/bin", "stale")
	writeVerifyFixture(t, repo, "deps/lib.txt", "keep")
	writeVerifyFixture(t, repo, "node_modules/pkg/index.js", "aside")

	_, private, err := planPrivateCopy(t.Context(), repo, repo, false)
	if err != nil {
		t.Fatalf("planPrivateCopy: %v", err)
	}
	for _, omitted := range []string{"book", "dist", "target"} {
		if slices.Contains(private.Keep, omitted) {
			t.Fatalf("expected git-ignored output dir %q to be omitted from read-only Keep, got Keep=%v", omitted, private.Keep)
		}
	}
	if !slices.Contains(private.Keep, "deps") {
		t.Fatalf("expected deps to remain in Keep, got Keep=%v", private.Keep)
	}
	if !slices.Contains(private.Aside, "node_modules") {
		t.Fatalf("expected node_modules in Aside, got Aside=%v", private.Aside)
	}

	// Non-git directory fallback skips secrets and build outputs.
	nonGit := t.TempDir()
	writeVerifyFixture(t, nonGit, "go.mod", "module nongit\n")
	writeVerifyFixture(t, nonGit, "a_test.go", "package nongit\n")
	writeVerifyFixture(t, nonGit, ".env", "SECRET=1")
	writeVerifyFixture(t, nonGit, "target/debug/x", "stale")
	writeVerifyFixture(t, nonGit, "build/gen.go", "package build\n")
	names, nonGitPriv, err := planPrivateCopy(t.Context(), nonGit, nonGit, false)
	if err != nil {
		t.Fatalf("planPrivateCopy non-git: %v", err)
	}
	if !slices.Contains(names, "go.mod") || !slices.Contains(names, "a_test.go") {
		t.Fatalf("expected source files in non-git copy, got %v", names)
	}
	if !slices.Contains(names, "build/gen.go") {
		t.Fatalf("without git, build/ may be source and must be copied, got %v", names)
	}
	if slices.Contains(names, ".env") || slices.Contains(names, "target/debug/x") {
		t.Fatalf("expected secret and target output excluded from non-git copy, got %v (priv=%+v)", names, nonGitPriv)
	}
}

// A git failure is not the absence of git: the copy must not go ahead without
// knowing what git ignores.
func TestPlanPrivateCopyRefusesABrokenRepository(t *testing.T) {
	root := t.TempDir()
	writeVerifyFixture(t, root, "go.mod", "module broken\n")
	writeVerifyFixture(t, root, ".git", "gitdir: /nowhere/at/all\n")
	if names, _, err := planPrivateCopy(t.Context(), root, root, false); err == nil {
		t.Fatalf("a repository git cannot read was copied: %v", names)
	}
}

func TestPlanPrivateCopyLeavesSecretsOutUnderALinkedRoot(t *testing.T) {
	real := t.TempDir()
	writeVerifyFixture(t, real, "go.mod", "module linked\n")
	writeVerifyFixture(t, real, ".env", "SECRET=1")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	names, _, err := planPrivateCopy(t.Context(), link, link, false)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(names, ".env") {
		t.Fatalf("the secret was copied: %v", names)
	}
}

func TestHostVerifyRunnerGivesEachRunItsOwnTemp(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origWrap, origProbe := prVerifyWrapExec, prVerifyProbeContainment
	t.Cleanup(func() { prVerifyWrapExec, prVerifyProbeContainment = origWrap, origProbe })
	prVerifyProbeContainment = func(context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{Backend: sandbox.ContainmentBackendSeatbelt}
	}
	var seen []string
	prVerifyWrapExec = func(_ context.Context, spec sandbox.WorkspaceSpec, _ []string) (*sandbox.WrappedCommand, error) {
		if info, err := os.Stat(spec.TmpDir); err != nil || !info.IsDir() {
			t.Errorf("the run's temporary directory %q does not exist: %v", spec.TmpDir, err)
		}
		seen = append(seen, spec.TmpDir)
		return nil, errors.New("stop here")
	}
	for range 2 {
		_ = defaultPRVerifyCmdRunnerForRoot(root)(t.Context(), root, []string{"git", "version"}, time.Minute)
	}
	if len(seen) != 2 || seen[0] == seen[1] || filepath.Clean(seen[0]) == filepath.Clean(os.TempDir()) {
		t.Fatalf("temporary directories = %q", seen)
	}
	for _, dir := range seen {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s was left behind", dir)
		}
	}
	env := hostVerifyBuildEnv(root)
	for _, kv := range env {
		if strings.Contains(kv, affectedTestsGateScratch) {
			t.Errorf("%s is a shared path", kv)
		}
	}
}

func TestAffectedTestsGateCleanTreeBaselinePreflight(t *testing.T) {
	root := gateTree(t, map[string]string{
		"go.mod":    "module example.com/basepreflight\n\ngo 1.24\n",
		"a.go":      "package basepreflight\n",
		"a_test.go": "package basepreflight\n",
	})

	t.Run("unchanged_tree_failure_becomes_not_run_with_diagnostic", func(t *testing.T) {
		baseCalled := 0
		changedRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestTLSFixture", Err: errors.New("exit status 1")}
		}
		baseRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			baseCalled++
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestTLSFixture", Err: errors.New("exit status 1")}
		}
		checks := runAffectedTestsGate(t.Context(), root, []string{"a.go"}, nil, false, changedRunner, sameTreeBaseline(root, baseRunner))
		if baseCalled != 1 {
			t.Fatalf("expected baseline preflight to run once, ran %d times", baseCalled)
		}
		if len(checks) != 1 || checks[0].Status != PRCheckNotRun {
			t.Fatalf("expected PRCheckNotRun on unchanged-tree failure, got %+v", checks)
		}
		if !strings.Contains(checks[0].Reason, "on the unchanged tree") {
			t.Fatalf("expected explicit baseline diagnostic reason, got %q", checks[0].Reason)
		}
	})

	t.Run("baseline_that_could_not_run_leaves_the_failure", func(t *testing.T) {
		changedRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestRegression", Err: errors.New("exit status 1")}
		}
		baseRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: -1, TimedOut: true, Err: errors.New("killed")}
		}
		checks := runAffectedTestsGate(t.Context(), root, []string{"a.go"}, nil, false, changedRunner, sameTreeBaseline(root, baseRunner))
		if len(checks) != 1 || checks[0].Status != PRCheckFailed || !strings.Contains(checks[0].Reason, "could not be tried") {
			t.Fatalf("a baseline that never ran must not excuse a failure, got %+v", checks)
		}
	})

	t.Run("baseline_pass_preserves_failed_status", func(t *testing.T) {
		changedRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestRegression", Err: errors.New("exit status 1")}
		}
		baseRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 0, Output: "ok  \texample.com/basepreflight\t0.01s\n"}
		}
		checks := runAffectedTestsGate(t.Context(), root, []string{"a.go"}, nil, false, changedRunner, sameTreeBaseline(root, baseRunner))
		if len(checks) != 1 || checks[0].Status != PRCheckFailed {
			t.Fatalf("expected PRCheckFailed when baseline passes, got %+v", checks)
		}
	})

	t.Run("green_changed_tree_skips_baseline", func(t *testing.T) {
		baseCalled := 0
		changedRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 0, Output: "ok  \texample.com/basepreflight\t0.01s\n"}
		}
		baseRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			baseCalled++
			return PRVerifyCmdResult{ExitCode: 1, Err: errors.New("should not run")}
		}
		checks := runAffectedTestsGate(t.Context(), root, []string{"a.go"}, nil, false, changedRunner, sameTreeBaseline(root, baseRunner))
		if baseCalled != 0 {
			t.Fatalf("expected baseline preflight to be skipped on green run, ran %d times", baseCalled)
		}
		if len(checks) != 1 || checks[0].Status != PRCheckPassed {
			t.Fatalf("expected PRCheckPassed, got %+v", checks)
		}
	})

	t.Run("git_base_ref_creates_and_cleans_baseline_worktree", func(t *testing.T) {
		repo := t.TempDir()
		writeVerifyFixture(t, repo, "go.mod", "module example.com/gitbase\n\ngo 1.24\n")
		writeVerifyFixture(t, repo, "a.go", "package gitbase\n\nconst V = 1\n")
		writeVerifyFixture(t, repo, "a_test.go", "package gitbase\n")
		gitIn(t, repo, "init", "-q")
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-qm", "base")
		baseSHA := strings.TrimSpace(gitOut(t, repo, "rev-parse", "HEAD"))
		writeVerifyFixture(t, repo, "a.go", "package gitbase\n\nconst V = 2\n")
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-qm", "head")

		var sawBaseDir string
		changedRunner := func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestV", Err: errors.New("exit status 1")}
		}
		baseRunner := func(_ context.Context, dir string, _ []string, _ time.Duration) PRVerifyCmdResult {
			sawBaseDir = dir
			raw, err := os.ReadFile(filepath.Join(dir, "a.go")) //nolint:gosec // G304: test fixture inside temporary baseline worktree
			if err != nil || !strings.Contains(string(raw), "const V = 1") {
				t.Errorf("expected baseline worktree at BaseSHA with V=1, got %q err=%v", string(raw), err)
			}
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestV", Err: errors.New("exit status 1")}
		}
		checks := runAffectedTestsGate(t.Context(), repo, []string{"a.go"}, nil, false, changedRunner, gitBaselineCheck(repo, baseSHA, "", baseRunner))
		if len(checks) != 1 || checks[0].Status != PRCheckNotRun {
			t.Fatalf("expected PRCheckNotRun when git baseline also fails, got %+v", checks)
		}
		if sawBaseDir == "" {
			t.Fatal("expected baseline worktree runner to be invoked")
		}
		if _, err := os.Stat(sawBaseDir); !os.IsNotExist(err) {
			t.Fatalf("expected temporary baseline worktree %q to be cleaned up", sawBaseDir)
		}
	})
}

// sameTreeBaseline runs the unchanged tree's side with runner, in dir.
func sameTreeBaseline(dir string, runner PRVerifyCmdRunner) baselineCheckFunc {
	return func(context.Context) (string, PRVerifyCmdRunner, func(), error) { return dir, runner, func() {}, nil }
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...) //nolint:gosec // test helper
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
