package relayworker

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestBuildPRReviewParamsForwardsLastReviewedSHA(t *testing.T) {
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	lastSHA := strings.Repeat("c", 40)

	job := ReviewJob{
		Owner:           "acme",
		Repo:            "payments",
		PullNumber:      42,
		BaseSHA:         baseSHA,
		HeadSHA:         headSHA,
		LastReviewedSHA: "  " + lastSHA + "  ",
		BudgetEnvelope:  BudgetEnvelope{MaxSpendNanoUSD: 500_000_000, EnvelopeToken: "gpbe_signed"},
		EgressConsent:   EgressConsent{Approved: true, Provider: serve.PRReviewEndpointAWSBedrock},
	}

	params := BuildPRReviewParams(job, "/tmp/checkout")
	if params.LastReviewedSHA != lastSHA {
		t.Fatalf("expected LastReviewedSHA=%q, got %q", lastSHA, params.LastReviewedSHA)
	}

	// Non-40-hex values must be ignored so git never sees malformed refs.
	job.LastReviewedSHA = "--not-a-sha"
	params = BuildPRReviewParams(job, "/tmp/checkout")
	if params.LastReviewedSHA != "" {
		t.Fatalf("expected invalid LastReviewedSHA to be cleared, got %q", params.LastReviewedSHA)
	}
}

func setupIncrementalReviewFixture(t *testing.T) (repoDir, baseSHA, review1SHA, headSHA string, worker *Worker, envToken string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in dcredact is a #!/bin/sh script, which Windows cannot start")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	var err error
	repoDir, err = filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "base")
	baseSHA = runGit("rev-parse", "HEAD")

	// Commit 1: PR introduces 10 Go files.
	for i := 1; i <= 10; i++ {
		name := fmt.Sprintf("file%02d.go", i)
		src := fmt.Sprintf("package fixture\n\nfunc Func%02d(x int) int { return x + %d }\n", i, i)
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial 10-file PR commit")
	review1SHA = runGit("rev-parse", "HEAD")

	// Commit 2: follow-up push modifies only 2 of the 10 files.
	for _, i := range []int{1, 2} {
		name := fmt.Sprintf("file%02d.go", i)
		src := fmt.Sprintf("package fixture\n\nfunc Func%02d(x int) int { return x + %d + 1 }\n", i, i)
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "follow-up 2-file fix commit")
	headSHA = runGit("rev-parse", "HEAD")

	binDir := t.TempDir()
	fakeRedact := filepath.Join(binDir, "dcredact")
	fakeRedactScript := `#!/bin/sh
python3 -c '
import sys, json
req = json.loads(sys.stdin.read())
t = req["text"]
print(json.dumps({
    "ok": True,
    "id": "dcredact",
    "component": "dc-redact",
    "schema_version": 1,
    "redaction_ran": True,
    "text": t,
    "redacted_lines": 0,
    "redacted_spans": 0,
    "kinds": [],
    "input_bytes": len(t.encode("utf-8")),
    "output_bytes": len(t.encode("utf-8")),
}))
'
`
	if err := execfiletest.WriteFile(fakeRedact, []byte(fakeRedactScript)); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1760000500, 0)
	var budgetKey [32]byte
	for i := range budgetKey {
		budgetKey[i] = byte(i + 1)
	}
	envToken, err = serve.SignBudgetEnvelope(serve.BudgetEnvelopeClaims{
		V:              1,
		RootTaskID:     "pr-review-inc-42",
		USDCeilingNano: 5_000_000_000,
		ExpiresAtMs:    uint64(now.Add(1 * time.Hour).UnixMilli()),
		Issuer:         "gitpulse-relay",
	}, budgetKey)
	if err != nil {
		t.Fatalf("SignBudgetEnvelope: %v", err)
	}

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}

	provider := &fakeBedrockProvider{}
	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewBedrock:   func() llm.Provider { return provider },
			RedactBinary: fakeRedact,
			BudgetKey:    &budgetKey,
			Now:          func() time.Time { return now },
			SigningKeyID: "manvi-inc-test-1",
			SigningKey:   priv,
		},
	}
	worker, err = NewWorker(WorkerConfig{Module: mod})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	return repoDir, baseSHA, review1SHA, headSHA, worker, envToken
}

func TestExecuteJobIncrementalReviewNarrowsScopeAndFallsBackOnForcePush(t *testing.T) {
	repoDir, baseSHA, review1SHA, headSHA, worker, envToken := setupIncrementalReviewFixture(t)

	makeJob := func(lastReviewedSHA string, slicesIn []serve.PRDevMapSlice) ReviewJob {
		return ReviewJob{
			Schema:          "devcouncil.pr_gate.review_dispatch/v1",
			JobID:           "job-inc-42",
			InstallationID:  777,
			CheckRunID:      888,
			Owner:           "acme",
			Repo:            "fixture",
			PullNumber:      42,
			BaseSHA:         baseSHA,
			HeadSHA:         headSHA,
			LastReviewedSHA: lastReviewedSHA,
			CheckoutPath:    repoDir,
			DevMapSlices:    slicesIn,
			BudgetEnvelope: BudgetEnvelope{
				MaxSpendNanoUSD: 5_000_000_000,
				EnvelopeToken:   envToken,
			},
			EgressConsent: EgressConsent{
				Approved: true,
				Provider: serve.PRReviewEndpointAWSBedrock,
			},
		}
	}

	// 1. Baseline full review (no last_reviewed_sha) reviews all 10 PR files.
	fullComp := worker.ExecuteJob(context.Background(), makeJob("", nil))
	if fullComp.Error != "" {
		t.Fatalf("full review failed: %s", fullComp.Error)
	}
	if fullComp.IncrementalFromSHA != "" {
		t.Fatalf("expected empty IncrementalFromSHA on full review, got %q", fullComp.IncrementalFromSHA)
	}
	if len(fullComp.FilesReviewed) != 10 {
		t.Fatalf("expected 10 files reviewed on full review, got %d (%v)", len(fullComp.FilesReviewed), fullComp.FilesReviewed)
	}

	// 2. Incremental review with last_reviewed_sha narrows to the 2 changed files.
	incComp := worker.ExecuteJob(context.Background(), makeJob(review1SHA, nil))
	if incComp.Error != "" {
		t.Fatalf("incremental review failed: %s", incComp.Error)
	}
	if incComp.IncrementalFromSHA != review1SHA {
		t.Fatalf("expected IncrementalFromSHA=%q, got %q", review1SHA, incComp.IncrementalFromSHA)
	}
	wantTwo := []string{"file01.go", "file02.go"}
	if !slices.Equal(incComp.FilesReviewed, wantTwo) {
		t.Fatalf("expected incremental FilesReviewed=%v, got %v", wantTwo, incComp.FilesReviewed)
	}

	// 3. Incremental review with DevMap caller slice widens scope to include caller file03.go.
	widenedComp := worker.ExecuteJob(context.Background(), makeJob(review1SHA, []serve.PRDevMapSlice{
		{
			Path:            "file01.go",
			ImpactedSymbols: []string{"file01.go::Func01"},
			Callers:         []string{"file03.go::Func03"},
		},
	}))
	if widenedComp.Error != "" {
		t.Fatalf("widened incremental review failed: %s", widenedComp.Error)
	}
	wantThree := []string{"file01.go", "file02.go", "file03.go"}
	if !slices.Equal(widenedComp.FilesReviewed, wantThree) {
		t.Fatalf("expected caller-widened FilesReviewed=%v, got %v", wantThree, widenedComp.FilesReviewed)
	}

	// 4. Force-push with unreachable last_reviewed_sha falls back cleanly to full base..head review.
	unreachableSHA := strings.Repeat("f", 40)
	fallbackComp := worker.ExecuteJob(context.Background(), makeJob(unreachableSHA, nil))
	if fallbackComp.Error != "" {
		t.Fatalf("force-push fallback review failed: %s", fallbackComp.Error)
	}
	if fallbackComp.IncrementalFromSHA != "" {
		t.Fatalf("expected empty IncrementalFromSHA on force-push fallback, got %q", fallbackComp.IncrementalFromSHA)
	}
	if len(fallbackComp.FilesReviewed) != 10 {
		t.Fatalf("expected 10 files reviewed on force-push fallback, got %d (%v)", len(fallbackComp.FilesReviewed), fallbackComp.FilesReviewed)
	}
}

func TestIncrementalScopeReductionBenchmark5Runs(t *testing.T) {
	repoDir, baseSHA, review1SHA, headSHA, worker, envToken := setupIncrementalReviewFixture(t)

	allSlices := make([]serve.PRDevMapSlice, 0, 10)
	for i := 1; i <= 10; i++ {
		allSlices = append(allSlices, serve.PRDevMapSlice{
			Path:            fmt.Sprintf("file%02d.go", i),
			ImpactedSymbols: []string{fmt.Sprintf("file%02d.go::Func%02d", i, i)},
		})
	}
	incSlices := allSlices[:2]

	const runs = 5
	fullCounts := make([]int, 0, runs)
	incCounts := make([]int, 0, runs)
	fullSliceCounts := make([]int, 0, runs)
	incSliceCounts := make([]int, 0, runs)

	for run := 0; run < runs; run++ {
		fullJob := ReviewJob{
			Schema:         "devcouncil.pr_gate.review_dispatch/v1",
			JobID:          fmt.Sprintf("bench-full-%d", run),
			InstallationID: 777,
			CheckRunID:     888,
			Owner:          "acme",
			Repo:           "fixture",
			PullNumber:     42,
			BaseSHA:        baseSHA,
			HeadSHA:        headSHA,
			CheckoutPath:   repoDir,
			DevMapSlices:   allSlices,
			BudgetEnvelope: BudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000, EnvelopeToken: envToken},
			EgressConsent:  EgressConsent{Approved: true, Provider: serve.PRReviewEndpointAWSBedrock},
		}
		incJob := fullJob
		incJob.JobID = fmt.Sprintf("bench-inc-%d", run)
		incJob.LastReviewedSHA = review1SHA
		incJob.DevMapSlices = incSlices

		fullComp := worker.ExecuteJob(context.Background(), fullJob)
		if fullComp.Error != "" {
			t.Fatalf("run %d full failed: %s", run, fullComp.Error)
		}
		incComp := worker.ExecuteJob(context.Background(), incJob)
		if incComp.Error != "" {
			t.Fatalf("run %d incremental failed: %s", run, incComp.Error)
		}
		fullCounts = append(fullCounts, len(fullComp.FilesReviewed))
		incCounts = append(incCounts, len(incComp.FilesReviewed))
		fullSliceCounts = append(fullSliceCounts, len(BuildPRReviewParams(fullJob, repoDir).DevMapSlices))
		incSliceCounts = append(incSliceCounts, len(BuildPRReviewParams(incJob, repoDir).DevMapSlices))
	}

	slices.Sort(fullCounts)
	slices.Sort(incCounts)
	slices.Sort(fullSliceCounts)
	slices.Sort(incSliceCounts)

	t.Logf("BENCHMARK_INCREMENTAL_SCOPE runs=%d baseline_files_median=%d baseline_files_range=[%d,%d] incremental_files_median=%d incremental_files_range=[%d,%d] baseline_slices_median=%d baseline_slices_range=[%d,%d] incremental_slices_median=%d incremental_slices_range=[%d,%d]",
		runs,
		fullCounts[runs/2], fullCounts[0], fullCounts[runs-1],
		incCounts[runs/2], incCounts[0], incCounts[runs-1],
		fullSliceCounts[runs/2], fullSliceCounts[0], fullSliceCounts[runs-1],
		incSliceCounts[runs/2], incSliceCounts[0], incSliceCounts[runs-1],
	)

	if fullCounts[runs/2] != 10 || incCounts[runs/2] != 2 {
		t.Fatalf("unexpected medians: full=%d inc=%d", fullCounts[runs/2], incCounts[runs/2])
	}
	if incCounts[0] != incCounts[runs-1] {
		t.Fatalf("expected zero variance across %d runs, got %v", runs, incCounts)
	}
}
