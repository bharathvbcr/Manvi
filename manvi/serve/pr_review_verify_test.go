package serve

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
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
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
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
	if err := os.WriteFile(localBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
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
		if !spec.AutoDiscoverSecrets {
			t.Errorf("expected AutoDiscoverSecrets=true in sandbox.WorkspaceSpec")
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

func TestPRReviewAffectedTestsTypeScriptPythonSwift(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// TypeScript: vitest
	writeFile("web/package.json", `{"name":"web","devDependencies":{"vitest":"^2.0.0"}}`)
	writeFile("web/src/app.test.ts", "export {}\n")

	// TypeScript: jest
	writeFile("admin/package.json", `{"name":"admin","scripts":{"test":"jest --ci"}}`)
	writeFile("admin/src/util.spec.ts", "export {}\n")

	// TypeScript: node --test
	writeFile("cli/package.json", `{"name":"cli","scripts":{"test":"node --test"}}`)
	writeFile("cli/test/cli.test.mjs", "export {}\n")

	// Python: pyproject.toml (with conftest.py + test file)
	writeFile("pyservice/pyproject.toml", "[project]\nname = \"pyservice\"\n")
	writeFile("pyservice/tests/conftest.py", "# fixture\n")
	writeFile("pyservice/tests/test_api.py", "def test_ok(): pass\n")

	// Python: pytest.ini
	writeFile("pyworker/pytest.ini", "[pytest]\naddopts = -q\n")
	writeFile("pyworker/tests/test_worker.py", "def test_worker(): pass\n")

	// Swift: Package.swift
	writeFile("ios/Package.swift", "// swift-tools-version: 5.9\nimport PackageDescription\nlet package = Package(name: \"MyLib\")\n")
	writeFile("ios/Tests/MyLibTests/ParserTests.swift", "final class ParserTests {}\n")
	writeFile("ios/Tests/MyLibTests/RouterTests.swift", "final class RouterTests {}\n")

	type recordedCall struct {
		dir  string
		argv []string
	}
	var calls []recordedCall
	runFlag := true
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			RunVerificationCmd: func(_ context.Context, dir string, argv []string, _ time.Duration) PRVerifyCmdResult {
				relDir, err := filepath.Rel(root, dir)
				if err != nil {
					t.Fatalf("filepath.Rel(%q, %q): %v", root, dir, err)
				}
				calls = append(calls, recordedCall{
					dir:  filepath.ToSlash(relDir),
					argv: append([]string(nil), argv...),
				})
				return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
			},
		},
	}

	blast := &mapclient.Blast{
		Tests: []mapclient.BlastTest{
			{Path: "web/src/app.test.ts", Distance: 1},
			{Path: "admin/src/util.spec.ts", Distance: 1},
			{Path: "cli/test/cli.test.mjs", Distance: 1},
			{Path: "pyservice/tests/conftest.py", Distance: 1},
			{Path: "pyservice/tests/test_api.py", Distance: 1},
			{Path: "pyworker/tests/test_worker.py", Distance: 1},
			{Path: "ios/Tests/MyLibTests/ParserTests.swift", Distance: 1},
			{Path: "ios/Tests/MyLibTests/RouterTests.swift", Distance: 1},
		},
	}

	v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{Measured: true, Status: PRCheckPassed}, blast, nil, PRReviewParams{
		RunAffectedTests: &runFlag,
		CoveragePath:     "cover.out",
	}, PRCheckPassed, "")

	passed, failed, notRun := countCheckStatuses(v.Checks)
	if failed != 0 || notRun != 0 {
		t.Fatalf("expected all checks to pass with 0 not_run, got passed=%d failed=%d notRun=%d checks=%+v", passed, failed, notRun, v.Checks)
	}
	verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks, nil, nil)
	if verdict.Recommendation != PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v, want no_concerns_found", verdict)
	}

	wantByDir := map[string][]string{
		"admin":     {"npx", "--no-install", "jest", "--no-cache", "--runTestsByPath", "src/util.spec.ts"},
		"cli":       {"node", "--test", "test/cli.test.mjs"},
		"web":       {"npx", "--no-install", "vitest", "run", "src/app.test.ts"},
		"pyservice": {"pytest", "-p", "no:cacheprovider", "tests", "tests/test_api.py"},
		"pyworker":  {"pytest", "-p", "no:cacheprovider", "tests/test_worker.py"},
		"ios":       {"swift", "test", "--scratch-path", filepath.Join(os.TempDir(), "manvi-swift-scratch"), "--filter", "MyLibTests.ParserTests|MyLibTests.RouterTests"},
	}
	if len(calls) != len(wantByDir) {
		t.Fatalf("ran %d commands (%+v), want %d", len(calls), calls, len(wantByDir))
	}
	for _, c := range calls {
		want, ok := wantByDir[c.dir]
		if !ok {
			t.Fatalf("unexpected call dir %q argv=%v", c.dir, c.argv)
		}
		if strings.Join(c.argv, "\x00") != strings.Join(want, "\x00") {
			t.Errorf("dir %q argv = %q, want %q", c.dir, c.argv, want)
		}
	}
}

func TestPRReviewAffectedTestsUnsupportedAndMalformedManifestFallback(t *testing.T) {
	root := t.TempDir()
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("bad-ts/package.json", `{not valid json`)
	writeFile("bad-ts/a.test.ts", "export {}\n")
	writeFile("norunner-ts/package.json", `{"name":"norunner","scripts":{"test":"echo nope"}}`)
	writeFile("norunner-ts/b.test.ts", "export {}\n")
	writeFile("bad-py/pyproject.toml", "[project\nname = \"broken\"\n")
	writeFile("bad-py/test_bad.py", "def test_x(): pass\n")
	writeFile("orphan-py/test_orphan.py", "def test_y(): pass\n")
	writeFile("bad-swift/Package.swift", "not a swift package manifest\n")
	writeFile("bad-swift/Tests/BadTests/FooTests.swift", "class FooTests {}\n")

	paths := []string{
		"bad-ts/a.test.ts",
		"norunner-ts/b.test.ts",
		"bad-py/test_bad.py",
		"orphan-py/test_orphan.py",
		"bad-swift/Tests/BadTests/FooTests.swift",
	}
	checks := runAffectedTestsInDir(context.Background(), root, paths, func(_ context.Context, _ string, argv []string, _ time.Duration) PRVerifyCmdResult {
		t.Fatalf("expected no command to execute for unsupported/malformed manifests, got %v", argv)
		return PRVerifyCmdResult{}
	})
	if len(checks) != 1 || checks[0].Name != "affected_tests:unsupported" || checks[0].Status != PRCheckNotRun {
		t.Fatalf("checks = %+v, want single affected_tests:unsupported not_run check", checks)
	}
	if len(checks[0].Targets) != len(paths) {
		t.Fatalf("unsupported targets = %v, want all %d paths", checks[0].Targets, len(paths))
	}
}

func TestPRReviewAffectedTestsMissingBinaryFailsClosedToNeedsReview(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("py/pyproject.toml", "[project]\nname = \"py\"\n")
	writeFile("py/tests/test_ok.py", "def test_ok(): pass\n")
	writeFile("ios/Package.swift", "// swift-tools-version: 5.9\nimport PackageDescription\nlet package = Package(name: \"App\")\n")
	writeFile("ios/Tests/AppTests/AppTests.swift", "final class AppTests {}\n")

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

func TestPRVerifyAllowlistedEnvSetsPythonDontWriteBytecode(t *testing.T) {
	env := prVerifyAllowlistedEnv()
	found := false
	for _, entry := range env {
		if entry == "PYTHONDONTWRITEBYTECODE=1" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("prVerifyAllowlistedEnv() missing PYTHONDONTWRITEBYTECODE=1: %v", env)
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
