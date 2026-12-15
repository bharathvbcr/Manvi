package serve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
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

	t.Run("all_passed", func(t *testing.T) {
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
			RequiredChecks: []PRRequiredCheck{
				{Name: "vet", Command: []string{"go", "vet", "./..."}},
			},
		}, PRCheckPassed, "")
		passed, failed, notRun := countCheckStatuses(v.Checks)
		if failed != 0 || notRun != 0 || passed < 2 {
			t.Fatalf("verification = %+v, want all passed", v)
		}
		if len(ranCmds) != 2 {
			t.Fatalf("expected 2 commands (go test + vet), ran %v", ranCmds)
		}
		verdict := prVerdictWithVerification(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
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
		verdict := prVerdictWithVerification(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
		if verdict.Recommendation != PRVerdictChangesRequired {
			t.Fatalf("verdict = %+v, want changes_required", verdict)
		}
	})

	t.Run("unrun_check_or_coverage_raises_floor_to_needs_review", func(t *testing.T) {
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
		}, PRCheckNotRun, "dcgrep missing")
		_, _, notRun := countCheckStatuses(v.Checks)
		if notRun == 0 {
			t.Fatalf("verification = %+v, want not_run > 0", v)
		}
		verdict := prVerdictWithVerification(prgate.Report{Outcome: prgate.OutcomeSuccess}, 2, 2, nil, 0, nil, 0, "", 0, v.Checks)
		if verdict.Recommendation != PRVerdictNeedsReview {
			t.Fatalf("verdict = %+v, want needs_review", verdict)
		}
	})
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
	_, err := mod.verifyAutoFixWorktreeWithTests(context.Background(), wtDir, []string{"a.go"}, []string{"a_test.go"})
	if err == nil {
		t.Fatal("expected verifyAutoFixWorktreeWithTests to reject failing affected tests")
	}
}
