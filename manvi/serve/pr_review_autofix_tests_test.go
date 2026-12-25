package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// When run_affected_tests is requested, an auto-fix is verified only if a test
// ran on it. With nothing to run it used to be verified all the same, and the
// result did not say that no test had run.
func TestPRReviewAutoFixIsNotVerifiedWhenRequestedTestsCannotRun(t *testing.T) {
	const patch = "--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n package main\n \n-func A() int { return 10 }\n+func A() int { return 42 }\n"
	requested := true
	ran := 0
	runTests := func(deps *PRReviewDeps, params *PRReviewParams) {
		params.RunAffectedTests = &requested
		deps.RunVerificationCmd = func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			ran++
			return PRVerifyCmdResult{ExitCode: 0, Output: "ok"}
		}
	}

	t.Run("no test to run", func(t *testing.T) {
		ran = 0
		repoDir, base, head, _ := makeTestGitRepo(t)
		res, checker := runAutoFixScenario(t, repoDir, base, head, "a.go", patch, []string{"a.go"}, true, runTests)
		fix := res.AutoFix
		if fix == nil || fix.Verified || fix.PatchDiff != "" {
			t.Fatalf("auto-fix = %+v, want an unverified fix without a patch: no test ran (%d)", fix, ran)
		}
		if fix.VerifySummary != "affected_tests:not_run" || !strings.Contains(fix.SkippedReason, "no affected test") {
			t.Fatalf("auto-fix = %+v, want a result that says no affected test ran", fix)
		}
		if checker.patchAsked.Load() {
			t.Fatal("the model was asked for a patch that could not be verified")
		}
	})

	t.Run("a test to run", func(t *testing.T) {
		ran = 0
		repoDir, base, _, _ := makeTestGitRepo(t)
		for name, body := range map[string]string{"go.mod": "module example.com/a\n\ngo 1.24\n", "a_test.go": "package main\n"} {
			if err := os.WriteFile(filepath.Join(repoDir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitIn(t, repoDir, "add", ".")
		gitIn(t, repoDir, "commit", "-m", "add a test")
		head := gitIn(t, repoDir, "rev-parse", "HEAD")
		res, _ := runAutoFixScenario(t, repoDir, base, head, "a.go", patch, []string{"a.go"}, true, runTests, func(_ *PRReviewDeps, params *PRReviewParams) {
			params.DevMapSlices = []PRDevMapSlice{{Path: "a.go", AffectedTests: []string{"a_test.go"}}}
		})
		if fix := res.AutoFix; fix == nil || !fix.Verified || !strings.Contains(fix.VerifySummary, "affected_tests:go:passed") {
			t.Fatalf("auto-fix = %+v, want it verified by its test", fix)
		}
		if ran < 2 { // once for the review, once in the fix's worktree
			t.Fatalf("test commands run = %d, want the fix's own run too", ran)
		}
	})

	t.Run("tests not requested", func(t *testing.T) {
		repoDir, base, head, _ := makeTestGitRepo(t)
		res, _ := runAutoFixScenario(t, repoDir, base, head, "a.go", patch, []string{"a.go"}, true)
		if fix := res.AutoFix; fix == nil || !fix.Verified {
			t.Fatalf("auto-fix = %+v, want the default unchanged", fix)
		}
	})
}

func TestAutoFixTestsUnavailable(t *testing.T) {
	unread := &mapclient.Blast{Unavailable: []mapclient.BlastUnavailable{{Kind: "change_unreadable"}}}
	capped := &mapclient.Blast{Unavailable: []mapclient.BlastUnavailable{{Kind: "impact_incomplete"}}}
	for _, tc := range []struct {
		name  string
		blast *mapclient.Blast
		paths []string
		want  string // "" when the fix can be tested
	}{
		{"devmap gave no answer", nil, nil, "blast unavailable"},
		{"complete answer without tests", &mapclient.Blast{Complete: true}, nil, "zero affected test paths"},
		{"incomplete answer without tests", capped, nil, "blast incomplete"},
		{"change not read", unread, nil, "could not read the change"},
		// The caller's own slices name a test, but devmap saw nothing of the change.
		{"change not read, tests from the caller", unread, []string{"a_test.go"}, "could not read the change"},
		{"incomplete answer with tests", capped, []string{"a_test.go"}, ""},
		{"tests from the caller, no devmap", nil, []string{"a_test.go"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := autoFixTestsUnavailable(tc.blast, tc.paths)
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}
