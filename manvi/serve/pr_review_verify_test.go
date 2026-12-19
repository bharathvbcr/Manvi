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
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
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
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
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
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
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
		verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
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

func TestPRReviewVerificationAffectedTestsZeroPathsNotRun(t *testing.T) {
	root := t.TempDir()
	runFlag := true

	cases := []struct {
		name         string
		blast        *mapclient.Blast
		wantContains string
	}{
		{
			name:         "nil_blast",
			blast:        nil,
			wantContains: "unavailable or skipped",
		},
		{
			name: "incomplete_blast_flag",
			blast: &mapclient.Blast{
				Complete: false,
			},
			wantContains: "incomplete",
		},
		{
			name: "incomplete_blast_unavailable",
			blast: &mapclient.Blast{
				Complete:    true,
				Unavailable: []mapclient.BlastUnavailable{{Kind: "impact_incomplete"}},
			},
			wantContains: "incomplete",
		},
		{
			name: "incomplete_blast_unattributed",
			blast: &mapclient.Blast{
				Complete:     true,
				Unattributed: []mapclient.BlastUnattributed{{Path: "pkg/a.go", Reason: "outside_every_symbol"}},
			},
			wantContains: "incomplete",
		},
		{
			name: "complete_clean_blast_zero_paths",
			blast: &mapclient.Blast{
				Complete: true,
			},
			wantContains: "complete DevMap blast discovered zero affected test paths",
		},
	}

	reasons := make(map[string]string, len(cases))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ran := false
			mod := &PRReviewModule{
				Deps: PRReviewDeps{
					RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
						ran = true
						return PRVerifyCmdResult{}
					},
				},
			}
			v := mod.runPRVerificationChecks(context.Background(), root, PRReviewCoverage{}, tc.blast, nil, PRReviewParams{
				RunAffectedTests: &runFlag,
			}, PRCheckPassed, "")
			if ran {
				t.Fatal("command runner must not be invoked when zero test paths exist")
			}
			var found *PRVerificationCheck
			for i := range v.Checks {
				if v.Checks[i].Name == "affected_tests" && v.Checks[i].Kind == PRCheckKindAffectedTests {
					found = &v.Checks[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("expected affected_tests check to be emitted, got %+v", v.Checks)
			}
			if found.Status != PRCheckNotRun {
				t.Fatalf("affected_tests status = %q, want %q", found.Status, PRCheckNotRun)
			}
			if !strings.Contains(found.Reason, tc.wantContains) {
				t.Fatalf("affected_tests reason = %q, want substring %q", found.Reason, tc.wantContains)
			}
			reasons[tc.name] = found.Reason

			verdict := prVerdict(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
			if verdict.Recommendation != PRVerdictNeedsReview {
				t.Fatalf("verdict = %+v, want %q", verdict, PRVerdictNeedsReview)
			}
		})
	}

	if reasons["nil_blast"] == reasons["incomplete_blast_flag"] ||
		reasons["nil_blast"] == reasons["complete_clean_blast_zero_paths"] ||
		reasons["incomplete_blast_flag"] == reasons["complete_clean_blast_zero_paths"] {
		t.Fatalf("expected three distinct reasons for nil, incomplete, and complete zero-path blasts, got %+v", reasons)
	}
}
