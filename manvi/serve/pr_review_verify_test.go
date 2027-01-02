package serve

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

type okVerifier struct{}

func (okVerifier) VerifyPaths(_ context.Context, paths []string, _ string, _ devcouncil.Baseline) devcouncil.PathReport {
	return devcouncil.PathReport{Verdict: "passed", Source: "dcverify", Examined: paths}
}

func countCheckStatuses(checks []PRVerificationCheck) (passed, failed, notRun int) {
	for _, c := range checks {
		switch c.Status {
		case PRCheckPassed:
			passed++
		case PRCheckFailed:
			failed++
		case PRCheckNotRun:
			notRun++
		}
	}
	return passed, failed, notRun
}

func (okVerifier) ExistingPaths(paths []string) (present, missing []string) {
	return paths, nil
}

func TestPRReviewVerificationAffectedTestsAndRequiredChecks(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/test\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pkg", "a_test.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	blast := &mapclient.Blast{
		Tests: []mapclient.BlastTest{
			{Path: "pkg/a_test.go", Distance: 1},
		},
	}

	t.Run("default_off_when_omitted", func(t *testing.T) {
		ran := false
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
					ran = true
					return PRVerifyCmdResult{}
				},
			},
		}
		v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{Measured: false, Status: PRCheckNotRun}, blast, nil, PRReviewParams{
			// RunAffectedTests nil -> default off, CoveragePath empty -> optional.
		}, PRCheckPassed, "")
		if ran {
			t.Fatal("affected tests ran when run_affected_tests was omitted")
		}
		// Omitted optional coverage must not degrade a clean verdict.
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
		if verdict.Recommendation != PRVerdictNoConcerns {
			t.Fatalf("omitted optional coverage degraded verdict: %+v (checks=%+v)", verdict, v.Checks)
		}
	})

	t.Run("refused_without_allow_verification_exec", func(t *testing.T) {
		runFlag := true
		mod := &PRReviewModule{
			// AllowVerificationExec is false and RunVerificationCmd is nil.
		}
		v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{}, blast, nil, PRReviewParams{
			RunAffectedTests: &runFlag,
			RequiredChecks: []PRRequiredCheck{
				{Name: "vet", Command: []string{"go", "vet", "./..."}},
			},
		}, PRCheckPassed, "")
		_, _, notRun := countCheckStatuses(v.Checks)
		if notRun < 2 {
			t.Fatalf("expected affected tests and required checks to be refused (not_run) when AllowVerificationExec is false, got %+v", v.Checks)
		}
	})

	t.Run("all_passed_including_dot_workdir", func(t *testing.T) {
		runFlag := true
		var ranCmds [][]string
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				RunVerificationCmd: func(_ context.Context, _ string, argv []string, _ time.Duration) PRVerifyCmdResult {
					ranCmds = append(ranCmds, append([]string(nil), argv...))
					return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
				},
			},
		}
		v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{Measured: true, Status: PRCheckPassed}, blast, nil, PRReviewParams{
			RunAffectedTests: &runFlag,
			CoveragePath:     "cover.out",
			RequiredChecks: []PRRequiredCheck{
				{Name: "vet", Command: []string{"go", "vet", "./..."}, WorkDir: "."},
			},
		}, PRCheckPassed, "")
		passed, failed, notRun := countCheckStatuses(v.Checks)
		if failed != 0 || notRun != 0 || passed < 2 {
			t.Fatalf("verification = %+v, want all passed", v)
		}
		if len(ranCmds) != 2 {
			t.Fatalf("expected 2 commands (go test + vet), ran %v", ranCmds)
		}
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
		if verdict.Recommendation != PRVerdictNoConcerns {
			t.Fatalf("verdict = %+v, want no_concerns_found", verdict)
		}
	})

	t.Run("failed_check_raises_to_changes_required", func(t *testing.T) {
		runFlag := true
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
					return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL pkg", Err: errors.New("exit status 1")}
				},
			},
		}
		v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{Measured: true, Status: PRCheckPassed}, blast, nil, PRReviewParams{
			RunAffectedTests: &runFlag,
		}, PRCheckPassed, "")
		_, failed, _ := countCheckStatuses(v.Checks)
		if failed == 0 {
			t.Fatalf("verification = %+v, want failed > 0", v)
		}
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
		if verdict.Recommendation != PRVerdictChangesRequired {
			t.Fatalf("verdict = %+v, want changes_required", verdict)
		}
	})

	t.Run("unrun_check_or_requested_coverage_raises_floor_to_needs_review", func(t *testing.T) {
		unsupportedBlast := &mapclient.Blast{
			Tests: []mapclient.BlastTest{
				{Path: "web/app.spec.ts", Distance: 1},
			},
		}
		runFlag := true
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
					t.Fatal("unsupported runner should not invoke command")
					return PRVerifyCmdResult{}
				},
			},
		}
		v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{Measured: false, Status: PRCheckNotRun, SkippedReason: "no coverage"}, unsupportedBlast, nil, PRReviewParams{
			RunAffectedTests: &runFlag,
			CoveragePath:     "cover.out",
		}, PRCheckNotRun, "dcgrep missing")
		_, _, notRun := countCheckStatuses(v.Checks)
		if notRun == 0 {
			t.Fatalf("verification = %+v, want not_run > 0", v)
		}
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
		if verdict.Recommendation != PRVerdictNeedsReview {
			t.Fatalf("verdict = %+v, want needs_review", verdict)
		}
	})
}

func TestResolveExternalVerifyBinaryRefusesCheckoutLocal(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	localBin := filepath.Join(root, "evil.sh")
	if err := execfiletest.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveExternalVerifyBinary(root, localBin); err == nil {
		t.Fatal("expected checkout-local binary to be refused")
	}
	if _, err := resolveExternalVerifyBinary(root, "./evil.sh"); err == nil {
		t.Fatal("expected relative checkout-local binary to be refused")
	}

	// Symlink outside root pointing into root must also be refused.
	extDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sym := filepath.Join(extDir, "sneaky")
	if err := os.Symlink(localBin, sym); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveExternalVerifyBinary(root, sym); err == nil {
		t.Fatal("expected symlink targeting checkout-local binary to be refused")
	}

	// External binary on host (e.g., sh) resolves cleanly outside root.
	resolved, err := resolveExternalVerifyBinary(root, "sh")
	if err != nil {
		t.Fatalf("expected external sh to resolve, got %v", err)
	}
	if !filepath.IsAbs(resolved) {
		t.Fatalf("resolved = %q, want absolute path", resolved)
	}
}

func TestDefaultPRVerifyCmdRunnerUsesOSContainmentAndFailsClosed(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	origWrap := prVerifyWrapExec
	t.Cleanup(func() { prVerifyWrapExec = origWrap })

	var wrapped bool
	prVerifyWrapExec = func(_ context.Context, spec sandbox.WorkspaceSpec, _ []string) (*sandbox.WrappedCommand, error) {
		wrapped = true
		if !spec.ReadOnly {
			t.Errorf("expected ReadOnly=true in sandbox.WorkspaceSpec")
		}
		if spec.EgressPolicy == nil || spec.EgressPolicy.Mode != sandbox.EgressDenyAll {
			t.Errorf("expected EgressDenyAll in sandbox.WorkspaceSpec.EgressPolicy")
		}
		if spec.SecretDiscoveryMode != sandbox.SecretDiscoveryMerge {
			t.Errorf("expected SecretDiscoveryMode=%q in sandbox.WorkspaceSpec, got %q", sandbox.SecretDiscoveryMerge, spec.SecretDiscoveryMode)
		}
		return nil, errors.New("sandbox unavailable")
	}
	runner := defaultPRVerifyCmdRunnerForRoot(root)
	res := runner(context.Background(), root, []string{"sh", "-c", "true"}, 5*time.Second)
	if !wrapped {
		t.Fatal("expected prVerifyWrapExec to be invoked")
	}
	if res.Err == nil || !strings.Contains(res.Err.Error(), "sandbox") {
		t.Fatalf("expected fail-closed sandbox error, got %+v", res)
	}
}

func TestParseCargoPackageNameIgnoresInlineComments(t *testing.T) {
	content := "[package]\nname = \"my-crate\" # crate name\nversion = \"0.1.0\"\n"
	if got := parseCargoPackageName(content); got != "my-crate" {
		t.Fatalf("parseCargoPackageName = %q, want my-crate", got)
	}
}

func TestPRReviewAutoFixWorktreeRejectsFailingAffectedTests(t *testing.T) {
	wtDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wtDir, "go.mod"), []byte("module example.com/test\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "a_test.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) { return okVerifier{}, nil },
			RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
				return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL TestA", Err: errors.New("exit status 1")}
			},
		},
	}
	_, err := mod.verifyAutoFixWorktree(context.Background(), wtDir, []string{"a.go"}, []string{"a_test.go"})
	if err == nil {
		t.Fatal("expected verifyAutoFixWorktree to reject failing affected tests")
	}
}

// A required check names a program outside the checkout or the request is
// refused with E_BAD_REQUEST before anything is reviewed or run: it used to be
// accepted and reported not_run, so a caller could not tell a refused argv
// from a check the host chose not to execute.
func TestPRReviewRequiredCheckArgvZeroIsResolvedOutsideTheCheckout(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\nfunc A() int { return 2 }\n")
	if err := os.WriteFile(filepath.Join(root, "check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // G306: the test's own executable fixture
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	gitPath, err = filepath.EvalSymlinks(gitPath)
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string][]string{
		"empty command":           {},
		"blank argv0":             {"  "},
		"checkout-local absolute": {filepath.Join(root, "check.sh")},
		"relative path":           {"./check.sh"},
		"unresolvable name":       {"manvi-no-such-check-binary"},
		"too many arguments":      append([]string{gitPath}, make([]string, maxPRRequiredCheckArgs)...),
	}
	for name, argv := range refused {
		mod, calls := reviewModuleWith(t, nil)
		resp := reviewRaw(t, mod, PRReviewParams{
			CheckoutPath: root, BaseSHA: base, HeadSHA: head,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			RequiredChecks: []PRRequiredCheck{{Name: "lint", Command: argv}},
		})
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
			t.Errorf("%s: want E_BAD_REQUEST, got ok=%v err=%+v", name, resp.OK, resp.Error)
		}
		if len(*calls) != 0 {
			t.Errorf("%s: %d provider calls made for a refused request", name, len(*calls))
		}
	}

	// A program outside the checkout is accepted; with execution not opted
	// in it is reported not_run, never run.
	mod, _ := reviewModuleWith(t, nil)
	resp := reviewRaw(t, mod, PRReviewParams{
		CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		RequiredChecks: []PRRequiredCheck{{Name: "lint", Command: []string{gitPath, "--version"}}},
	})
	if !resp.OK {
		t.Fatalf("an external argv[0] was refused: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range res.Verification.Checks {
		if c.Name == "lint" {
			found = true
			if c.Status != PRCheckNotRun {
				t.Errorf("required check status = %q, want not_run when execution is not opted in", c.Status)
			}
		}
	}
	if !found {
		t.Fatalf("required check missing from verification: %+v", res.Verification)
	}
}

func writeVerifyFixture(t *testing.T, root, rel, content string) {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPlanAffectedTestsMultiLanguageRunners(t *testing.T) {
	root := t.TempDir()
	writeVerifyFixture(t, root, "go.mod", "module example.com/app\n\ngo 1.24\n")
	writeVerifyFixture(t, root, "pkg/a_test.go", "package pkg\n")
	writeVerifyFixture(t, root, "rust/Cargo.toml", "[package]\nname = \"core\"\nversion = \"0.1.0\"\n")
	writeVerifyFixture(t, root, "rust/tests/it.rs", "")
	writeVerifyFixture(t, root, "ts-vitest/package.json", `{"devDependencies":{"vitest":"^2.0.0"}}`)
	writeVerifyFixture(t, root, "ts-vitest/src/a.test.ts", "")
	writeVerifyFixture(t, root, "ts-jest/package.json", `{"devDependencies":{"jest":"^29.0.0"}}`)
	writeVerifyFixture(t, root, "ts-jest/src/b.spec.tsx", "")
	writeVerifyFixture(t, root, "ts-node/package.json", `{"scripts":{"test":"node --test"}}`)
	writeVerifyFixture(t, root, "ts-node/src/c.test.mts", "")
	writeVerifyFixture(t, root, "py/pyproject.toml", "[tool.pytest.ini_options]\n")
	writeVerifyFixture(t, root, "py/tests/test_api.py", "")
	writeVerifyFixture(t, root, "ios/Package.swift", "let package = Package(name: \"App\", targets: [.testTarget(name: \"AppTests\")])\n")
	writeVerifyFixture(t, root, "ios/Tests/AppTests/AppTests.swift", "")

	paths := []string{
		"pkg/a_test.go",
		"rust/tests/it.rs",
		"ts-vitest/src/a.test.ts",
		"ts-jest/src/b.spec.tsx",
		"ts-node/src/c.test.mts",
		"py/tests/test_api.py",
		"ios/Tests/AppTests/AppTests.swift",
	}
	plan := planAffectedTests(root, paths)
	if len(plan.Unsupported) != 0 {
		t.Fatalf("expected no unsupported paths, got %v", plan.Unsupported)
	}
	if len(plan.AllTestPaths) != len(paths) {
		t.Fatalf("AllTestPaths = %v, want %d paths", plan.AllTestPaths, len(paths))
	}
}

func TestRunAffectedTestsInDirAllFiveLanguagesStatuses(t *testing.T) {
	root := t.TempDir()
	writeVerifyFixture(t, root, "go.mod", "module example.com/app\n\ngo 1.24\n")
	writeVerifyFixture(t, root, "pkg/a_test.go", "package pkg\n")
	writeVerifyFixture(t, root, "rust/Cargo.toml", "[package]\nname = \"core\"\nversion = \"0.1.0\"\n")
	writeVerifyFixture(t, root, "rust/tests/it.rs", "")
	writeVerifyFixture(t, root, "web/package.json", `{"devDependencies":{"jest":"^29.0.0"}}`)
	writeVerifyFixture(t, root, "web/src/app.spec.ts", "")
	writeVerifyFixture(t, root, "py/pyproject.toml", "[tool.pytest.ini_options]\n")
	writeVerifyFixture(t, root, "py/tests/test_app.py", "")
	writeVerifyFixture(t, root, "ios/Package.swift", "let package = Package(name: \"App\", targets: [.testTarget(name: \"AppTests\")])\n")
	writeVerifyFixture(t, root, "ios/Tests/AppTests/AppTests.swift", "")

	paths := []string{
		"pkg/a_test.go",
		"rust/tests/it.rs",
		"web/src/app.spec.ts",
		"py/tests/test_app.py",
		"ios/Tests/AppTests/AppTests.swift",
	}

	t.Run("all_five_pass_and_verdict_is_no_concerns_found", func(t *testing.T) {
		var ran [][]string
		checks := runAffectedTestsInDir(context.Background(), root, paths, func(_ context.Context, _ string, argv []string, _ time.Duration) PRVerifyCmdResult {
			ran = append(ran, append([]string(nil), argv...))
			return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
		})
		passed, failed, notRun := countCheckStatuses(checks)
		if passed != 5 || failed != 0 || notRun != 0 {
			t.Fatalf("got passed=%d failed=%d notRun=%d checks=%+v, want 5 passed", passed, failed, notRun, checks)
		}
		if len(ran) != 5 {
			t.Fatalf("expected 5 commands executed, got %v", ran)
		}
		// Verify bare external argv[0] and read-only/offline flags.
		var sawJestNoCache, sawPytestNoCache, sawSwiftScratch bool
		for _, argv := range ran {
			if len(argv) == 0 || strings.ContainsAny(argv[0], `/\`) {
				t.Errorf("argv[0] = %q must be a bare executable name", argv[0])
			}
			joined := strings.Join(argv, " ")
			if strings.Contains(joined, "npx --no-install jest --no-cache") {
				sawJestNoCache = true
			}
			if strings.Contains(joined, "pytest -p no:cacheprovider") {
				sawPytestNoCache = true
			}
			if strings.Contains(joined, "swift test --scratch-path ") && strings.Contains(joined, "--filter AppTests") {
				sawSwiftScratch = true
			}
		}
		if !sawJestNoCache || !sawPytestNoCache || !sawSwiftScratch {
			t.Fatalf("missing read-only flags in commands: jest=%t pytest=%t swift=%t cmds=%v", sawJestNoCache, sawPytestNoCache, sawSwiftScratch, ran)
		}
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, checks, nil, nil)
		if verdict.Recommendation != PRVerdictNoConcerns {
			t.Fatalf("verdict = %+v, want no_concerns_found", verdict)
		}
	})

	t.Run("test_failure_returns_failed", func(t *testing.T) {
		checks := runAffectedTestsInDir(context.Background(), root, []string{"py/tests/test_app.py"}, func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAILED test_app.py", Err: errors.New("exit status 1")}
		})
		if len(checks) != 1 || checks[0].Status != PRCheckFailed {
			t.Fatalf("checks = %+v, want 1 failed check", checks)
		}
	})

	t.Run("missing_binary_returns_not_run_and_needs_review", func(t *testing.T) {
		invoked := false
		checks := runAffectedTestsInDir(context.Background(), root, []string{"ios/Tests/AppTests/AppTests.swift"}, func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
			invoked = true
			return PRVerifyCmdResult{ExitCode: -1, Err: exec.ErrNotFound}
		})
		if !invoked {
			t.Fatal("expected swift test runner to be invoked")
		}
		if len(checks) != 1 || checks[0].Status != PRCheckNotRun || checks[0].Name != "affected_tests:swift:ios" {
			t.Fatalf("checks = %+v, want 1 not_run check named affected_tests:swift:ios", checks)
		}
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, checks, nil, nil)
		if verdict.Recommendation != PRVerdictNeedsReview {
			t.Fatalf("verdict = %+v, want needs_review", verdict)
		}
	})
}

func TestPRReviewAffectedTestsMissingBinaryFailsClosedToNeedsReview(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeVerifyFixture(t, root, "py/pyproject.toml", "[project]\nname = \"py\"\n")
	writeVerifyFixture(t, root, "py/tests/test_ok.py", "def test_ok(): pass\n")
	writeVerifyFixture(t, root, "ios/Package.swift", "// swift-tools-version: 5.9\nimport PackageDescription\nlet package = Package(name: \"App\", targets: [.testTarget(name: \"AppTests\")])\n")
	writeVerifyFixture(t, root, "ios/Tests/AppTests/AppTests.swift", "final class AppTests {}\n")

	// Empty PATH ensures pytest and swift cannot be resolved externally.
	t.Setenv("PATH", t.TempDir())

	runFlag := true
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			AllowVerificationExec: true,
		},
	}
	blast := &mapclient.Blast{
		Tests: []mapclient.BlastTest{
			{Path: "py/tests/test_ok.py", Distance: 1},
			{Path: "ios/Tests/AppTests/AppTests.swift", Distance: 1},
		},
	}
	v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{Measured: true, Status: PRCheckPassed}, blast, nil, PRReviewParams{
		RunAffectedTests: &runFlag,
		CoveragePath:     "cover.out",
	}, PRCheckPassed, "")

	var pyNotRun, swiftNotRun bool
	for _, c := range v.Checks {
		if c.Name == "affected_tests:python:py" && c.Status == PRCheckNotRun && strings.Contains(c.Reason, "pytest") {
			pyNotRun = true
		}
		if c.Name == "affected_tests:swift:ios" && c.Status == PRCheckNotRun && strings.Contains(c.Reason, "swift") {
			swiftNotRun = true
		}
	}
	if !pyNotRun || !swiftNotRun {
		t.Fatalf("expected missing pytest and swift binaries to emit PRCheckNotRun with binary reason, got checks=%+v", v.Checks)
	}
	verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
	if verdict.Recommendation != PRVerdictNeedsReview {
		t.Fatalf("verdict = %+v, want needs_review when toolchain binaries are missing", verdict)
	}
}

func TestPRVerifyAllowlistedEnvIncludesNonSecretToolchainVarsAndBytecodeGuard(t *testing.T) {
	t.Setenv("NPM_TOKEN", "secret-npm-token")
	t.Setenv("GITHUB_TOKEN", "secret-gh-token")
	t.Setenv("PYTHONPATH", "/opt/pylib")
	t.Setenv("PYTHONDONTWRITEBYTECODE", "")

	env := prVerifyAllowlistedEnv()
	var sawPyPath, sawNoBytecode bool
	for _, entry := range env {
		if strings.HasPrefix(entry, "NPM_TOKEN=") || strings.HasPrefix(entry, "GITHUB_TOKEN=") {
			t.Fatalf("secret leaked into allowlisted env: %q", entry)
		}
		if entry == "PYTHONPATH=/opt/pylib" {
			sawPyPath = true
		}
		if entry == "PYTHONDONTWRITEBYTECODE=1" {
			sawNoBytecode = true
		}
	}
	if !sawPyPath || !sawNoBytecode {
		t.Fatalf("expected PYTHONPATH and PYTHONDONTWRITEBYTECODE=1 in allowlisted env, got %v", env)
	}
}

// rustc finds the Windows linker through the installer's directories; without
// them it runs whatever link.exe is first on PATH, such as the one of Git.
func TestPRVerifyAllowlistedEnvKeepsWhatWindowsToolchainsNeed(t *testing.T) {
	want := []string{"ProgramData=pd", "ProgramFiles(x86)=pf86", "SystemDrive=C:"}
	for _, entry := range want {
		name, value, _ := strings.Cut(entry, "=")
		t.Setenv(name, value)
	}
	env := prVerifyAllowlistedEnv()
	// By name as the OS compares them: a shell that started the tests may have
	// respelled one, as Git's bash does SYSTEMDRIVE, and setting it may keep that.
	got := map[string]string{}
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		got[childenv.Key(name)] = value
	}
	for _, entry := range want {
		name, value, _ := strings.Cut(entry, "=")
		if got[childenv.Key(name)] != value {
			t.Errorf("%q is missing from %v", entry, env)
		}
	}
	if _, path := got["PATH"]; !path {
		t.Errorf("PATH is missing from %v", env)
	}
}

func TestAffectedTestsZeroPathsEmitsExplicitNotRunWithDistinctReasons(t *testing.T) {
	root := t.TempDir()
	runFlag := true
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			AllowVerificationExec: true,
			RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
				t.Fatal("command runner must not be invoked when zero test paths exist")
				return PRVerifyCmdResult{}
			},
		},
	}

	cases := []struct {
		name        string
		blast       *mapclient.Blast
		wantContain string
	}{
		{
			name:        "nil_blast",
			blast:       nil,
			wantContain: "devmap blast unavailable",
		},
		{
			name: "incomplete_blast_not_complete",
			blast: &mapclient.Blast{
				Complete: false,
			},
			wantContain: "devmap blast incomplete",
		},
		{
			name: "incomplete_blast_with_unavailable",
			blast: &mapclient.Blast{
				Complete:    true,
				Unavailable: []mapclient.BlastUnavailable{{Kind: "impact_incomplete"}},
			},
			wantContain: "devmap blast incomplete",
		},
		{
			name: "incomplete_blast_with_unattributed",
			blast: &mapclient.Blast{
				Complete:     true,
				Unattributed: []mapclient.BlastUnattributed{{Path: "pkg/a.go", Reason: "file_not_indexed"}},
			},
			wantContain: "devmap blast incomplete",
		},
		{
			name: "clean_complete_blast",
			blast: &mapclient.Blast{
				Complete: true,
			},
			wantContain: "devmap blast complete",
		},
	}

	reasons := make(map[string]string, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := mod.runPRVerificationChecks(
				context.Background(),
				root,
				PRReviewCoverage{Measured: false, Status: PRCheckNotRun},
				tc.blast,
				nil,
				PRReviewParams{RunAffectedTests: &runFlag},
				PRCheckPassed,
				"",
			)
			var found *PRVerificationCheck
			for i := range v.Checks {
				if v.Checks[i].Name == "affected_tests" {
					found = &v.Checks[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("expected explicit affected_tests check, got %+v", v.Checks)
			}
			if found.Kind != PRCheckKindAffectedTests || found.Status != PRCheckNotRun {
				t.Fatalf("affected_tests = %+v, want kind=%q status=%q", *found, PRCheckKindAffectedTests, PRCheckNotRun)
			}
			if !strings.Contains(found.Reason, tc.wantContain) {
				t.Fatalf("reason = %q, want substring %q", found.Reason, tc.wantContain)
			}
			reasons[tc.name] = found.Reason

			verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
			if verdict.Recommendation != PRVerdictNeedsReview {
				t.Fatalf("verdict = %+v, want %q", verdict, PRVerdictNeedsReview)
			}
		})
	}

	if reasons["nil_blast"] == reasons["incomplete_blast_not_complete"] ||
		reasons["nil_blast"] == reasons["clean_complete_blast"] ||
		reasons["incomplete_blast_not_complete"] == reasons["clean_complete_blast"] {
		t.Fatalf("expected distinct reasons for nil, incomplete, and clean blast, got %+v", reasons)
	}
}

// The checks raise a review's verdict, so a schema this build does not know must
// neither be read as if it were known nor make every check disappear.
func TestPRGateChecksHonourTheReportSchema(t *testing.T) {
	report := func(schema string) []byte {
		return []byte(`{"schema":"` + schema + `","checks":[{"name":"secret_scan","status":"failed"}]}`)
	}
	for _, schema := range []string{prgate.SchemaVersion, "devcouncil.pr_gate/v2"} {
		if got := parsePRGateV2Checks(report(schema)); len(got) != 1 || got[0].Name != "secret_scan" || got[0].Status != PRCheckFailed {
			t.Fatalf("%s: checks = %+v, want the failed secret_scan", schema, got)
		}
	}
	for _, schema := range []string{"", "devcouncil.pr_gate/v3", "waylode.symbol_claims/v1"} {
		checks := parsePRGateV2Checks(report(schema))
		if len(checks) != 1 || checks[0].Status != PRCheckNotRun || checks[0].ReasonCode != "unsupported_schema" {
			t.Fatalf("%q: checks = %+v, want one not_run check", schema, checks)
		}
		var verdict string
		prVerdictApplyGateChecks(func(to, _ string) { verdict = to }, checks, prgate.OutcomeSuccess)
		if verdict != PRVerdictNeedsReview {
			t.Fatalf("%q: verdict = %q, want %q", schema, verdict, PRVerdictNeedsReview)
		}
	}
	// An unknown schema may keep its checks elsewhere, so finding none is no pass.
	if got := parsePRGateV2Checks([]byte(`{"schema":"devcouncil.pr_gate/v3"}`)); len(got) != 1 || got[0].ReasonCode != "unsupported_schema" {
		t.Fatalf("unknown schema without checks = %+v, want one not_run check", got)
	}
	for _, r := range []prgate.Report{{}, {Schema: prgate.SchemaVersion}} {
		if got := prGateChecksFromReport(r); len(got) != 0 {
			t.Fatalf("report %q without checks = %+v, want none", r.Schema, got)
		}
	}
}

func TestPRGateV2ChecksConsumption(t *testing.T) {
	v2JSON := []byte(`{
		"schema": "devcouncil.pr_gate/v2",
		"outcome": "success",
		"checks": [
			{"name": "assert_free_test", "status": "not_applicable", "reason_code": "no_supported_ast_files"},
			{"name": "binary_scan", "status": "not_run", "reason_code": "binary_scan_degraded"},
			{"name": "diff_coverage", "status": "passed"},
			{"name": "secret_scan", "status": "failed", "reason_code": "findings_detected"}
		]
	}`)

	checks := parsePRGateV2Checks(v2JSON)
	if len(checks) != 4 {
		t.Fatalf("len(checks) = %d, want 4: %+v", len(checks), checks)
	}

	cov := applyPRGateV2ChecksToCoverage(checks, "cover.out", PRReviewCoverage{Measured: false, Status: PRCheckNotRun})
	if !cov.Measured || cov.Status != PRCheckPassed || cov.SkippedReason != "" {
		t.Fatalf("coverage from v2 passed diff_coverage = %+v, want measured/passed", cov)
	}

	var raised []string
	var maxTo string
	rank := map[string]int{PRVerdictNoConcerns: 0, PRVerdictNeedsReview: 1, PRVerdictChangesRequired: 2}
	maxTo = PRVerdictNoConcerns
	prVerdictApplyGateChecks(func(to, why string) {
		if rank[to] > rank[maxTo] {
			maxTo = to
		}
		raised = append(raised, why)
	}, checks, prgate.OutcomeSuccess)

	if maxTo != PRVerdictChangesRequired {
		t.Fatalf("maxTo = %q, want %q (raised=%v)", maxTo, PRVerdictChangesRequired, raised)
	}
	if len(raised) != 2 {
		t.Fatalf("expected 2 raised reasons (binary_scan not_run + secret_scan failed), got %v", raised)
	}
}

func TestPRReviewAffectedTestsRustWorkspaceDependents(t *testing.T) {
	t.Setenv("MANVI_EXP_AFFECTED_TESTS_GATE", "")
	root := t.TempDir()

	writeVerifyFixture(t, root, "Cargo.toml", `[workspace]
members = ["crates/*"]
exclude = ["examples/demo_trycmd"]

[workspace.dependencies]
core-alias = { package = "core", path = "crates/core" }
`)
	writeVerifyFixture(t, root, "Cargo.lock", "# lock\n")
	writeVerifyFixture(t, root, "crates/core/Cargo.toml", "[package]\nname = \"core\"\nversion = \"0.1.0\"\n")
	writeVerifyFixture(t, root, "crates/core/src/lib.rs", "pub fn val() -> i32 { 1 }\n")
	writeVerifyFixture(t, root, "crates/mid/Cargo.toml", "[package]\nname = \"mid\"\nversion = \"0.1.0\"\n[dependencies]\ncore-alias.workspace = true\n")
	writeVerifyFixture(t, root, "crates/mid/src/lib.rs", "pub fn mid() -> i32 { core_alias::val() }\n")
	writeVerifyFixture(t, root, "crates/cli/Cargo.toml", "[package]\nname = \"cli\"\nversion = \"0.1.0\"\n[dependencies]\nmid = { path = \"../mid\" }\n")
	writeVerifyFixture(t, root, "crates/cli/src/main.rs", "fn main() { let _ = mid::mid(); }\n")
	writeVerifyFixture(t, root, "crates/other/Cargo.toml", "[package]\nname = \"other\"\nversion = \"0.1.0\"\n")
	writeVerifyFixture(t, root, "crates/other/src/lib.rs", "pub fn other() {}\n")
	writeVerifyFixture(t, root, "examples/demo_trycmd/Cargo.toml", "[package]\nname = \"demo_trycmd\"\nversion = \"0.1.0\"\n[dependencies]\ncore = { path = \"../../crates/core\" }\n")
	writeVerifyFixture(t, root, "examples/demo_trycmd/tests/cli.rs", "#[test] fn demo() {}\n")

	runFlag := true

	t.Run("runs_changed_crate_and_transitive_dependents_excluding_out_of_workspace", func(t *testing.T) {
		var ran [][]string
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				AllowVerificationExec: true,
				RunVerificationCmd: func(_ context.Context, _ string, argv []string, _ time.Duration) PRVerifyCmdResult {
					ran = append(ran, append([]string(nil), argv...))
					return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
				},
			},
		}
		// Even when blast reports zero tests, the changed Rust crate + its
		// transitive workspace dependents run, while unrelated crates and
		// out-of-workspace examples/demo_trycmd are excluded.
		blast := &mapclient.Blast{Complete: true}
		v := mod.runPRVerificationChecks(
			context.Background(),
			root,
			PRReviewCoverage{},
			blast,
			nil,
			PRReviewParams{RunAffectedTests: &runFlag},
			PRCheckPassed,
			"",
			"crates/core/src/lib.rs",
		)
		if len(ran) != 1 {
			t.Fatalf("expected 1 cargo test command, got %v (checks=%+v)", ran, v.Checks)
		}
		want := []string{"cargo", "test", "--locked", "-p", "cli", "-p", "core", "-p", "mid"}
		if !slices.Equal(ran[0], want) {
			t.Fatalf("cargo argv = %v, want %v", ran[0], want)
		}
		if len(v.Checks) != 1 || v.Checks[0].Status != PRCheckPassed {
			t.Fatalf("checks = %+v, want 1 passed check", v.Checks)
		}
	})

	t.Run("exec_disabled_refuses_rust_affected_tests", func(t *testing.T) {
		mod := &PRReviewModule{}
		v := mod.runPRVerificationChecks(
			context.Background(),
			root,
			PRReviewCoverage{},
			&mapclient.Blast{Complete: true},
			nil,
			PRReviewParams{RunAffectedTests: &runFlag},
			PRCheckPassed,
			"",
			"crates/core/src/lib.rs",
		)
		if len(v.Checks) != 1 || v.Checks[0].Status != PRCheckNotRun {
			t.Fatalf("checks = %+v, want 1 not_run check when exec is disabled", v.Checks)
		}
		if !strings.Contains(v.Checks[0].Reason, "AllowVerificationExec") {
			t.Fatalf("reason = %q, want AllowVerificationExec mention", v.Checks[0].Reason)
		}
	})

	t.Run("non_rust_zero_paths_preserves_existing_not_run_reason", func(t *testing.T) {
		mod := &PRReviewModule{
			Deps: PRReviewDeps{
				AllowVerificationExec: true,
				RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
					t.Fatal("non-Rust zero-path run should not execute commands")
					return PRVerifyCmdResult{}
				},
			},
		}
		v := mod.runPRVerificationChecks(
			context.Background(),
			root,
			PRReviewCoverage{},
			&mapclient.Blast{Complete: true},
			nil,
			PRReviewParams{RunAffectedTests: &runFlag},
			PRCheckPassed,
			"",
			"pkg/app.go",
		)
		if len(v.Checks) != 1 || v.Checks[0].Status != PRCheckNotRun {
			t.Fatalf("checks = %+v, want 1 not_run check", v.Checks)
		}
		if !strings.Contains(v.Checks[0].Reason, "zero affected test paths discovered") {
			t.Fatalf("reason = %q, want zero affected test paths discovered", v.Checks[0].Reason)
		}
	})
}

// DevMap names a test in a crate the changed crate's workspace does not hold. It
// is run by itself, or reported; it is never left out without a word.
func TestAffectedTestInACrateOutsideTheWorkspaceIsNotDropped(t *testing.T) {
	setAffectedTestsGateForTest(t, false)
	root := t.TempDir()
	writeVerifyFixture(t, root, "Cargo.toml", "[workspace]\nmembers = [\"core\"]\nexclude = [\"ext\"]\n")
	writeVerifyFixture(t, root, "core/Cargo.toml", crateManifest("core1", ""))
	writeVerifyFixture(t, root, "core/src/lib.rs", "")
	for _, dir := range []string{"ext", "stray"} {
		writeVerifyFixture(t, root, dir+"/Cargo.toml", crateManifest(dir, "[dependencies]\ncore1 = { path = \"../core\" }\n"))
		writeVerifyFixture(t, root, dir+"/tests/t.rs", "")
	}
	var ran []string
	runner := func(_ context.Context, dir string, argv []string, _ time.Duration) PRVerifyCmdResult {
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			t.Error(err)
		}
		ran = append(ran, filepath.ToSlash(rel)+"> "+strings.Join(argv, " "))
		if rel == "ext" {
			return PRVerifyCmdResult{ExitCode: 101, Err: errors.New("exit status 101")}
		}
		return PRVerifyCmdResult{}
	}
	checks := runAffectedTestsInDirWithChanged(t.Context(), root, []string{"core/src/lib.rs"}, []string{"ext/tests/t.rs", "stray/tests/t.rs"}, runner)
	if want := []string{".> cargo test -p core1", "ext> cargo test"}; !slices.Equal(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}
	got := map[string]PRVerificationCheck{}
	for _, c := range checks {
		got[c.Name] = c
	}
	if got["affected_tests:rust"].Status != PRCheckPassed || got["affected_tests:rust:ext"].Status != PRCheckFailed {
		t.Errorf("checks = %+v", checks)
	}
	if c := got["affected_tests:unsupported"]; c.Status != PRCheckNotRun || !slices.Equal(c.Targets, []string{"stray/tests/t.rs"}) {
		t.Errorf("a crate that is neither member nor excluded: %+v", c)
	}
}

func TestRunPRReviewCollectsChangedPathsForDefaultVerification(t *testing.T) {
	t.Setenv(affectedTestsGateEnv, "")
	if affectedTestsGateOn() {
		t.Fatal("affectedTestsGateOn() must be false when env var is unset")
	}

	initRepo := func(t *testing.T, baseFiles, headFiles map[string]string) (root, baseSHA, headSHA string) {
		t.Helper()
		var err error
		root, err = filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		gitOut := func(args ...string) string {
			t.Helper()
			out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput() //nolint:gosec // G204: literal git; test arguments
			if err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		commit := func(msg string, files map[string]string) string {
			for rel, content := range files {
				writeVerifyFixture(t, root, rel, content)
			}
			gitOut("add", "-A")
			gitOut("commit", "-qm", msg)
			return gitOut("rev-parse", "HEAD")
		}
		gitOut("init", "-q")
		baseSHA = commit("base", baseFiles)
		headSHA = commit("head", headFiles)
		return root, baseSHA, headSHA
	}

	runReview := func(
		t *testing.T,
		root, baseSHA, headSHA string,
		blastTests []string,
		runAffected *bool,
		runner PRVerifyCmdRunner,
	) PRReviewResult {
		t.Helper()
		dm := &countingPRDevmapClient{
			blastJSON: blastFixture{
				root:     root,
				since:    baseSHA,
				head:     headSHA,
				complete: true,
				tests:    blastTests,
			}.json(t),
		}
		mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, nil)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
		mod.Deps.AllowVerificationExec = true
		mod.Deps.RunVerificationCmd = runner
		res, rpcErr := mod.RunPRReview(t.Context(), PRReviewParams{
			CheckoutPath:      root,
			BaseSHA:           baseSHA,
			HeadSHA:           headSHA,
			DisableDevCouncil: false,
			RunAffectedTests:  runAffected,
			LappiMode:         PRTriageModeLocalOnly,
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview failed: %+v", rpcErr)
		}
		if len(*calls) != 0 {
			t.Fatalf("local-only review unexpectedly invoked model %d time(s)", len(*calls))
		}
		return res
	}

	on := true
	off := false

	t.Run("rust_workspace_zero_devmap_paths_runs_changed_crate_and_dependents", func(t *testing.T) {
		root, baseSHA, headSHA := initRepo(t, map[string]string{
			"Cargo.toml":                        "[workspace]\nmembers = [\"crates/*\"]\nexclude = [\"examples/demo_trycmd\"]\n",
			"Cargo.lock":                        "# lockfile\n",
			"crates/core/Cargo.toml":            "[package]\nname = \"core\"\nversion = \"0.1.0\"\n",
			"crates/core/src/lib.rs":            "pub fn core() -> i32 { 1 }\n",
			"crates/mid/Cargo.toml":             "[package]\nname = \"mid\"\nversion = \"0.1.0\"\n[dependencies]\ncore = { path = \"../core\" }\n",
			"crates/mid/src/lib.rs":             "pub fn mid() -> i32 { core::core() }\n",
			"crates/cli/Cargo.toml":             "[package]\nname = \"cli\"\nversion = \"0.1.0\"\n[dependencies]\nmid = { path = \"../mid\" }\n",
			"crates/cli/src/main.rs":            "fn main() { let _ = mid::mid(); }\n",
			"crates/other/Cargo.toml":           "[package]\nname = \"other\"\nversion = \"0.1.0\"\n",
			"crates/other/src/lib.rs":           "pub fn other() {}\n",
			"examples/demo_trycmd/Cargo.toml":   "[package]\nname = \"demo_trycmd\"\nversion = \"0.1.0\"\n[dependencies]\ncore = { path = \"../../crates/core\" }\n",
			"examples/demo_trycmd/tests/cli.rs": "#[test] fn demo() {}\n",
		}, map[string]string{
			"crates/core/src/lib.rs": "pub fn core() -> i32 { 2 }\n",
		})

		var ran [][]string
		res := runReview(t, root, baseSHA, headSHA, nil, &on, func(_ context.Context, _ string, argv []string, _ time.Duration) PRVerifyCmdResult {
			ran = append(ran, append([]string(nil), argv...))
			return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
		})

		if len(ran) != 1 {
			t.Fatalf("expected 1 cargo test command, got %v (checks=%+v)", ran, res.Verification.Checks)
		}
		want := []string{"cargo", "test", "--locked", "-p", "cli", "-p", "core", "-p", "mid"}
		if !slices.Equal(ran[0], want) {
			t.Fatalf("cargo argv = %v, want %v", ran[0], want)
		}
		var sawPassed bool
		for _, c := range res.Verification.Checks {
			if c.Name == "affected_tests:rust" && c.Status == PRCheckPassed {
				sawPassed = true
			}
			if c.Name == "affected_tests" && c.Status == PRCheckNotRun {
				t.Fatalf("unexpected affected_tests not_run check: %+v", c)
			}
		}
		if !sawPassed {
			t.Fatalf("expected affected_tests:rust passed check, got %+v", res.Verification.Checks)
		}
	})

	t.Run("rust_workspace_excluded_and_stray_crates", func(t *testing.T) {
		root, baseSHA, headSHA := initRepo(t, map[string]string{
			"Cargo.toml":       "[workspace]\nmembers = [\"core\"]\nexclude = [\"ext\"]\n",
			"core/Cargo.toml":  crateManifest("core1", ""),
			"core/src/lib.rs":  "pub fn v() -> i32 { 1 }\n",
			"ext/Cargo.toml":   crateManifest("ext", "[dependencies]\ncore1 = { path = \"../core\" }\n"),
			"ext/tests/t.rs":   "#[test] fn t() {}\n",
			"stray/Cargo.toml": crateManifest("stray", "[dependencies]\ncore1 = { path = \"../core\" }\n"),
			"stray/tests/t.rs": "#[test] fn t() {}\n",
		}, map[string]string{
			"core/src/lib.rs": "pub fn v() -> i32 { 2 }\n",
		})

		var ran []string
		res := runReview(t, root, baseSHA, headSHA, []string{"ext/tests/t.rs", "stray/tests/t.rs"}, &on, func(_ context.Context, dir string, argv []string, _ time.Duration) PRVerifyCmdResult {
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				t.Error(err)
			}
			ran = append(ran, filepath.ToSlash(rel)+"> "+strings.Join(argv, " "))
			if rel == "ext" {
				return PRVerifyCmdResult{ExitCode: 101, Err: errors.New("exit status 101")}
			}
			return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
		})

		if want := []string{".> cargo test -p core1", "ext> cargo test"}; !slices.Equal(ran, want) {
			t.Fatalf("ran %q, want %q (checks=%+v)", ran, want, res.Verification.Checks)
		}
		got := map[string]PRVerificationCheck{}
		for _, c := range res.Verification.Checks {
			got[c.Name] = c
		}
		if got["affected_tests:rust"].Status != PRCheckPassed || got["affected_tests:rust:ext"].Status != PRCheckFailed {
			t.Fatalf("checks = %+v, want affected_tests:rust passed and affected_tests:rust:ext failed", res.Verification.Checks)
		}
		if c := got["affected_tests:unsupported"]; c.Status != PRCheckNotRun || !slices.Equal(c.Targets, []string{"stray/tests/t.rs"}) {
			t.Fatalf("affected_tests:unsupported = %+v, want not_run with stray/tests/t.rs", c)
		}
	})

	t.Run("non_rust_zero_devmap_paths_reports_not_run", func(t *testing.T) {
		root, baseSHA, headSHA := initRepo(t, map[string]string{
			"go.mod":     "module example.com/app\n\ngo 1.24\n",
			"pkg/app.go": "package pkg\n\nfunc V() int { return 1 }\n",
		}, map[string]string{
			"pkg/app.go": "package pkg\n\nfunc V() int { return 2 }\n",
		})

		res := runReview(t, root, baseSHA, headSHA, nil, &on, func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
			t.Fatal("non-Rust zero-path review should not execute verification commands")
			return PRVerifyCmdResult{}
		})

		var found *PRVerificationCheck
		for i := range res.Verification.Checks {
			if res.Verification.Checks[i].Name == "affected_tests" {
				found = &res.Verification.Checks[i]
				break
			}
		}
		if found == nil || found.Status != PRCheckNotRun {
			t.Fatalf("expected affected_tests not_run check, got %+v", res.Verification.Checks)
		}
		if !strings.Contains(found.Reason, "zero affected test paths discovered") {
			t.Fatalf("reason = %q, want zero affected test paths discovered", found.Reason)
		}
	})

	t.Run("run_affected_tests_disabled_skips_pr_changed_paths", func(t *testing.T) {
		root, baseSHA, headSHA := initRepo(t, map[string]string{
			"Cargo.toml":      "[workspace]\nmembers = [\"core\"]\n",
			"core/Cargo.toml": crateManifest("core1", ""),
			"core/src/lib.rs": "pub fn v() -> i32 { 1 }\n",
		}, map[string]string{
			"core/src/lib.rs": "pub fn v() -> i32 { 2 }\n",
		})

		var logFile string
		if runtime.GOOS != "windows" {
			realGit, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			binDir := t.TempDir()
			logFile = filepath.Join(binDir, "git.log")
			wrapper := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + logFile + "\nexec " + realGit + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0o700); err != nil { //nolint:gosec // G306: executable test shim in t.TempDir
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		}

		for _, tc := range []struct {
			name string
			flag *bool
		}{
			{name: "nil", flag: nil},
			{name: "false", flag: &off},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if logFile != "" {
					_ = os.Remove(logFile)
				}
				res := runReview(t, root, baseSHA, headSHA, nil, tc.flag, func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
					t.Fatal("verification command should not run when RunAffectedTests is disabled")
					return PRVerifyCmdResult{}
				})
				for _, c := range res.Verification.Checks {
					if c.Kind == PRCheckKindAffectedTests {
						t.Fatalf("unexpected affected_tests check when disabled: %+v", c)
					}
				}
				if logFile != "" {
					data, err := os.ReadFile(logFile) //nolint:gosec // G304: file under this test's own t.TempDir
					if err != nil {
						t.Fatalf("read git invocation log: %v", err)
					}
					if len(data) == 0 {
						t.Fatal("expected git wrapper to record git invocations during RunPRReview")
					}
					if strings.Contains(string(data), "diff --name-only --no-renames -z --no-ext-diff") {
						t.Fatalf("expected prChangedPaths to be skipped when RunAffectedTests is %s, git log:\n%s", tc.name, string(data))
					}
				}
			})
		}
	})
}
