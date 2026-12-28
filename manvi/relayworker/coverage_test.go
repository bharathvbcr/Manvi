package relayworker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// A file whose diff was cut is among the files reviewed, so a server that is
// told nothing else starts the next review after it and the rest is never read.
func TestExecuteJobReportsWhatTheReviewLeftOut(t *testing.T) {
	repo, base, reviewed, last, worker, envelope := setupIncrementalReviewFixture(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	big := "package fixture\n" + strings.Repeat("\nfunc use() { call(1, 2, 3) }\n", 60_000)
	if err := os.WriteFile(filepath.Join(repo, "big.go"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "a file no review shows whole")
	job := ReviewJob{
		JobID: "job-left-out", Owner: "acme", Repo: "fixture", PullNumber: 42,
		BaseSHA: last, HeadSHA: git("rev-parse", "HEAD"), CheckoutPath: repo,
		BudgetEnvelope: BudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, EnvelopeToken: envelope},
		EgressConsent:  EgressConsent{Approved: true, Provider: serve.PRReviewEndpointAWSBedrock},
	}
	full := worker.ExecuteJob(t.Context(), job)
	cut := []serve.PRFileOmission{{Path: "big.go", Reason: serve.PROmitTruncated}}
	if full.Error != "" || !slices.Equal(full.FilesReviewed, []string{"big.go"}) || !slices.Equal(full.FilesOmitted, cut) {
		t.Fatalf("error %q, reviewed %v, omitted %v", full.Error, full.FilesReviewed, full.FilesOmitted)
	}

	job.BaseSHA = base
	job.LastReviewedSHA = reviewed
	next := worker.ExecuteJob(t.Context(), job)
	if next.Error != "" || next.IncrementalFromSHA != reviewed || !slices.Contains(next.FilesSkipped, "file09.go") {
		t.Fatalf("error %q, from %q, skipped %v", next.Error, next.IncrementalFromSHA, next.FilesSkipped)
	}
	next.FindingsOverCap, next.ReviewersAtCap = 1, 1
	raw, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"files_reviewed", "files_omitted", "files_skipped", "findings_over_cap", "reviewers_at_cap", "incremental_from_sha"} {
		if !strings.Contains(string(raw), `"`+name+`":`) {
			t.Errorf("the completion has no %s: %s", name, raw)
		}
	}
}
