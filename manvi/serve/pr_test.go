package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

type fakePRForge struct {
	mu           sync.Mutex
	openPRs      []PRRecord
	heads        map[int]string
	states       map[int]string
	rateLimitFor map[int]int // remaining RateLimitErrors to emit for PR number
	mergeCalls   []int
	closeCalls   []int
	headCalls    []int
}

func (f *fakePRForge) ListOpenPRs(_ context.Context, _ string, _ int) ([]PRRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]PRRecord(nil), f.openPRs...), nil
}

func (f *fakePRForge) GetPRHead(_ context.Context, _ string, number int) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headCalls = append(f.headCalls, number)
	state := f.states[number]
	if state == "" {
		state = "OPEN"
	}
	return f.heads[number], state, nil
}

func (f *fakePRForge) MergePR(_ context.Context, _ string, number int, _ string, expectedHeadSHA string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rateLimitFor[number] > 0 {
		f.rateLimitFor[number]--
		return "", &RateLimitError{RetryAfter: 20 * time.Millisecond, Message: "simulated 429"}
	}
	f.mergeCalls = append(f.mergeCalls, number)
	return "merge-" + expectedHeadSHA[:8], nil
}

func (f *fakePRForge) ClosePR(_ context.Context, _ string, number int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCalls = append(f.closeCalls, number)
	return nil
}

func (f *fakePRForge) totalRemoteMutations() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.mergeCalls) + len(f.closeCalls) + len(f.headCalls)
}

func initPRTestRepo(t *testing.T) (repoDir, baseSHA, pr1SHA, pr2DupSHA, pr3ConflictSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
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
	writeFile := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	run("init", "-b", "main")
	writeFile("README.md", "hello\n")
	writeFile("shared.txt", "line1\nline2\n")
	run("add", ".")
	run("commit", "-m", "initial")
	baseSHA = run("rev-parse", "HEAD")

	// PR #101: adds feature.txt cleanly.
	run("checkout", "-b", "pr-101")
	writeFile("feature.txt", "feature-a\n")
	run("add", "feature.txt")
	run("commit", "-m", "add feature a")
	pr1SHA = run("rev-parse", "HEAD")
	run("update-ref", "refs/remotes/pr/101", pr1SHA)

	// PR #102: identical patch to PR #101 on a different commit (different commit message/timestamp).
	run("checkout", "-b", "pr-102", "main")
	writeFile("feature.txt", "feature-a\n")
	run("add", "feature.txt")
	run("commit", "-m", "duplicate add feature a")
	pr2DupSHA = run("rev-parse", "HEAD")
	run("update-ref", "refs/remotes/pr/102", pr2DupSHA)

	// PR #103: modifies shared.txt in a way that conflicts with main once main advances.
	run("checkout", "-b", "pr-103", "main")
	writeFile("shared.txt", "line1-pr103\nline2\n")
	run("add", "shared.txt")
	run("commit", "-m", "edit shared in pr 103")
	pr3ConflictSHA = run("rev-parse", "HEAD")
	run("update-ref", "refs/remotes/pr/103", pr3ConflictSHA)

	// Advance main on shared.txt so PR #103 conflicts in dry-run merge-tree.
	run("checkout", "main")
	writeFile("shared.txt", "line1-main\nline2\n")
	run("add", "shared.txt")
	run("commit", "-m", "edit shared on main")
	baseSHA = run("rev-parse", "HEAD")
	return repoDir, baseSHA, pr1SHA, pr2DupSHA, pr3ConflictSHA
}

func TestPRDaemonPersistenceClusteringApprovalAndExecution(t *testing.T) {
	repoDir, _, pr1SHA, pr2DupSHA, pr3ConflictSHA := initPRTestRepo(t)
	dbPath := filepath.Join(t.TempDir(), "profile.sqlite")
	stateDir := filepath.Join(t.TempDir(), "pr-state")

	client := storeguard.NewClient(t, testsupport.DCStore(t), dbPath)
	t.Cleanup(client.Close)

	forge := &fakePRForge{
		openPRs: []PRRecord{
			{Number: 101, Title: "Add feature A", HeadSHA: pr1SHA, BaseRefName: "main", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED"},
			{Number: 102, Title: "Add feature A (dup)", HeadSHA: pr2DupSHA, BaseRefName: "main", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED"},
			{Number: 103, Title: "Conflicting change", HeadSHA: pr3ConflictSHA, BaseRefName: "main", MergeStateStatus: "CLEAN", ReviewDecision: "APPROVED"},
		},
		heads: map[int]string{
			101: pr1SHA,
			102: pr2DupSHA,
			103: pr3ConflictSHA,
		},
		states: map[int]string{
			101: "OPEN",
			102: "OPEN",
			103: "OPEN",
		},
		rateLimitFor: map[int]int{
			101: 1, // Trigger one rate-limit pause/resume on PR #101.
		},
	}

	runner1, err := NewPRRunner(PRDeps{Client: client, StateDir: stateDir, Forge: forge})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Sync backlog (without remote fetch since refs/remotes/pr/* are already populated locally).
	fetchFalse := false
	syncRaw, _ := json.Marshal(PRSyncParams{RepoRoot: repoDir, FetchRefs: &fetchFalse})
	syncRes, rpcErr := runner1.Sync(t.Context(), syncRaw)
	if rpcErr != nil {
		t.Fatalf("pr.sync failed: %v", rpcErr)
	}
	if syncRes.Count != 3 {
		t.Fatalf("want 3 synced PRs, got %d", syncRes.Count)
	}

	// 2. Cluster locally via canonical git patch-id.
	clusterRaw, _ := json.Marshal(PRClusterParams{RepoRoot: repoDir, BaseRef: "main"})
	clusterRes, rpcErr := runner1.Cluster(t.Context(), clusterRaw)
	if rpcErr != nil {
		t.Fatalf("pr.cluster failed: %v", rpcErr)
	}
	if clusterRes.DuplicateGroups != 1 {
		t.Fatalf("want 1 duplicate group (PR #101 + #102), got %d: %+v", clusterRes.DuplicateGroups, clusterRes.Clusters)
	}
	if len(clusterRes.Clusters) != 2 {
		t.Fatalf("want 2 clusters, got %d", len(clusterRes.Clusters))
	}

	// 3. Plan (auto-derived from backlog + clusters: merge #101, close dup #102, merge #103 which fails dry-run).
	planRaw, _ := json.Marshal(PRPlanParams{RepoRoot: repoDir, BaseRef: "main", Method: "squash"})
	planRes, rpcErr := runner1.Plan(t.Context(), planRaw)
	if rpcErr != nil {
		t.Fatalf("pr.plan failed: %v", rpcErr)
	}
	if planRes.ApprovalState != "pending" {
		t.Fatalf("want approval_state=pending, got %q", planRes.ApprovalState)
	}
	if planRes.DecisionID == "" || planRes.PlanDigest == "" {
		t.Fatalf("plan missing decision_id or plan_digest: %+v", planRes)
	}
	if planRes.DryRunOK {
		t.Fatalf("expected DryRunOK=false because PR #103 conflicts with main")
	}

	// 4. Simulate daemon restart: close runner1 and create runner2 with the same StateDir & DB.
	if err := runner1.Close(); err != nil {
		t.Fatal(err)
	}
	runner2, err := NewPRRunner(PRDeps{Client: client, StateDir: stateDir, Forge: forge})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner2.Close() })

	// Verify state survived restart via pr.status and pr.list.
	statusRaw, _ := json.Marshal(PRStatusParams{RepoRoot: repoDir})
	statusRes, rpcErr := runner2.Status(t.Context(), statusRaw)
	if rpcErr != nil {
		t.Fatalf("pr.status after restart failed: %v", rpcErr)
	}
	if statusRes.SyncedCount != 3 || statusRes.LatestCluster == nil || statusRes.Plan == nil {
		t.Fatalf("state lost across restart: %+v", statusRes)
	}
	if statusRes.Plan.PlanID != planRes.PlanID || statusRes.Plan.PlanDigest != planRes.PlanDigest {
		t.Fatalf("persisted plan mismatch after restart")
	}

	// 5. Unapproved pr.execute MUST return typed E_PR_APPROVAL_REQUIRED and perform ZERO remote calls.
	execRaw, _ := json.Marshal(PRExecuteParams{
		RepoRoot:   repoDir,
		PlanID:     planRes.PlanID,
		PlanDigest: planRes.PlanDigest,
		DecisionID: planRes.DecisionID,
	})
	if _, rpcErr := runner2.Execute(t.Context(), execRaw); rpcErr == nil || rpcErr.Code != ErrPRApprovalRequired {
		t.Fatalf("want E_PR_APPROVAL_REQUIRED before approval, got %v", rpcErr)
	}
	if forge.totalRemoteMutations() != 0 {
		t.Fatalf("expected 0 remote forge calls before approval, got %d", forge.totalRemoteMutations())
	}

	// 6. Approve the pending work.decisions.* entry via decisions.decide.
	decideInput := fmt.Sprintf(
		`{"id":%q,"request_id":"owner-approve-1","expected_revision":%d,"payload_digest":%q,"decision":"approve"}`,
		planRes.DecisionID, planRes.DecisionRevision, planRes.DecisionPayloadDigest,
	)
	if _, err := client.Workbench(t.Context(), "decisions.decide", json.RawMessage(decideInput)); err != nil {
		t.Fatalf("decisions.decide approve failed: %v", err)
	}

	// Mismatched plan_digest MUST still be refused with zero remote calls.
	badExecRaw, _ := json.Marshal(PRExecuteParams{
		RepoRoot:   repoDir,
		PlanID:     planRes.PlanID,
		PlanDigest: strings.Repeat("a", 64),
		DecisionID: planRes.DecisionID,
	})
	if _, rpcErr := runner2.Execute(t.Context(), badExecRaw); rpcErr == nil || rpcErr.Code != ErrPRApprovalRequired {
		t.Fatalf("want E_PR_APPROVAL_REQUIRED on digest mismatch, got %v", rpcErr)
	}
	if forge.totalRemoteMutations() != 0 {
		t.Fatalf("expected 0 remote forge calls on digest mismatch, got %d", forge.totalRemoteMutations())
	}

	// Mutate PR #103's remote head SHA so the worker's pinned-SHA re-check skips it.
	forge.mu.Lock()
	forge.heads[103] = strings.Repeat("f", 40)
	forge.mu.Unlock()

	// 7. Execute the approved plan and poll pr.status until completed.
	execRes, rpcErr := runner2.Execute(t.Context(), execRaw)
	if rpcErr != nil {
		t.Fatalf("approved pr.execute failed: %v", rpcErr)
	}
	if execRes.JobID == "" {
		t.Fatalf("expected non-empty job_id")
	}

	deadline := time.Now().Add(5 * time.Second)
	var finalJob *PRExecuteResult
	for time.Now().Before(deadline) {
		st, err := runner2.Status(t.Context(), statusRaw)
		if err != nil {
			t.Fatalf("pr.status poll failed: %v", err)
		}
		if st.Job != nil && (st.Job.State == prJobStateCompleted || st.Job.State == prJobStateFailed) {
			finalJob = st.Job
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalJob == nil {
		t.Fatalf("execution job did not finish before timeout")
	}
	if finalJob.State != prJobStateCompleted {
		t.Fatalf("want job state completed, got %q: %+v", finalJob.State, finalJob)
	}
	if finalJob.Completed != 2 || finalJob.Skipped != 1 || finalJob.Failed != 0 {
		t.Fatalf("want completed=2 skipped=1 failed=0, got %+v", finalJob)
	}
}
