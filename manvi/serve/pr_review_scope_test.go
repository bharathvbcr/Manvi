package serve

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func reviewResult(t *testing.T, params PRReviewParams) PRReviewResult {
	t.Helper()
	mod, _ := reviewModuleWith(t, nil)
	params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, LedgerPath: filepath.Join(t.TempDir(), "ledger.json")}
	resp := reviewRaw(t, mod, params)
	if !resp.OK {
		t.Fatalf("review failed: %+v", resp.Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

// A later commit with no file change (a rebase onto the same tree) leaves the
// incremental delta empty. Reviewing that delta would sign a clean review of
// an empty diff; the whole pull request is reviewed instead.
func TestPRReviewWithAnEmptyDeltaReviewsTheWholePullRequest(t *testing.T) {
	root, base, head := budgetRepo(t, 1, 1<<10)
	gitIn(t, root, "commit", "-q", "--allow-empty", "-m", "no change")
	later := gitIn(t, root, "rev-parse", "HEAD")

	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: later, LastReviewedSHA: head})
	if res.IncrementalFromSHA != "" {
		t.Errorf("incremental_from_sha = %q, want a full review", res.IncrementalFromSHA)
	}
	if !slices.Contains(res.FilesReviewed, "f00.go") || len(res.FilesSkipped) != 0 {
		t.Fatalf("reviewed %v, skipped %v; want the pull request's file reviewed", res.FilesReviewed, res.FilesSkipped)
	}
}

// git quotes a path holding a newline in line-separated output and in diff
// headers, so the review cannot use it. It is named as omitted, and the
// verdict asks for a person, rather than the change going missing.
func TestPRReviewNamesAChangedPathItCannotUse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name cannot hold a newline on Windows")
	}
	root, base, _ := budgetRepo(t, 1, 1<<10)
	odd := "odd\nname.go"
	if err := os.WriteFile(filepath.Join(root, odd), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, root, "add", "--", odd)
	gitIn(t, root, "commit", "-qm", "odd name")
	head := gitIn(t, root, "rev-parse", "HEAD")

	res := reviewResult(t, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if !slices.Contains(res.FilesOmitted, PRFileOmission{Path: odd, Reason: PROmitUnsafePath}) {
		t.Fatalf("files_omitted = %+v, want %q named as an unsafe path", res.FilesOmitted, odd)
	}
	if res.Verdict == nil || res.Verdict.Recommendation == PRVerdictNoConcerns {
		t.Fatalf("verdict = %+v, want a person asked to look", res.Verdict)
	}
}
