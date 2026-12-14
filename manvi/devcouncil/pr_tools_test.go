package devcouncil

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPRToolsAreRegisteredAndFailClosedOnExecute(t *testing.T) {
	f := newFixture(t)
	all := f.reg.Tools()
	want := map[string]bool{
		"devcouncil_pr_sync":    false,
		"devcouncil_pr_cluster": false,
		"devcouncil_pr_plan":    false,
		"devcouncil_pr_execute": false,
	}
	for _, tl := range all {
		if _, ok := want[tl.Schema.Name]; ok {
			want[tl.Schema.Name] = true
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("expected tool %s to be registered", name)
		}
	}

	// Missing approval_receipt must fail closed without invoking any external binary.
	t.Setenv(prWorktreeEnvBinary, filepath.Join(t.TempDir(), "does-not-exist"))
	res := f.call("devcouncil_pr_execute", map[string]any{
		"plan_hash":        "abc123",
		"approval_receipt": "",
	})
	if res.IsError {
		t.Fatalf("expected structured refusal, got tool error: %s", res.Text)
	}
	if !strings.Contains(res.Text, `"missing_approval_receipt"`) {
		t.Fatalf("expected missing_approval_receipt refusal, got: %s", res.Text)
	}

	if runtime.GOOS == "windows" {
		return
	}
	// With a mock waylode-worktree script, devcouncil_pr_cluster delegates cleanly.
	script := filepath.Join(t.TempDir(), "fake-waylode-worktree.sh")
	body := "#!/bin/sh\necho '{\"ok\":true,\"clusters\":[],\"args\":\"'$*'\" }'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(prWorktreeEnvBinary, script)
	clusterRes := f.call("devcouncil_pr_cluster", map[string]any{"base_ref": "main"})
	if clusterRes.IsError {
		t.Fatalf("devcouncil_pr_cluster failed: %s", clusterRes.Text)
	}
	if !strings.Contains(clusterRes.Text, `"ok":true`) || !strings.Contains(clusterRes.Text, `cluster`) {
		t.Fatalf("unexpected cluster output: %s", clusterRes.Text)
	}

	// Missing plan_hash must also fail closed without invoking any external binary.
	t.Setenv(prWorktreeEnvBinary, filepath.Join(t.TempDir(), "does-not-exist"))
	noHash := f.call("devcouncil_pr_execute", map[string]any{
		"plan_hash":        "",
		"approval_receipt": "rcpt-1",
	})
	if noHash.IsError {
		t.Fatalf("expected structured refusal for missing plan_hash, got tool error: %s", noHash.Text)
	}
	if !strings.Contains(noHash.Text, `"missing_plan_hash"`) {
		t.Fatalf("expected missing_plan_hash refusal, got: %s", noHash.Text)
	}

	// Verify sync, plan, and execute pass the exact CLI arguments expected by `waylode-worktree pr`.
	t.Setenv(prWorktreeEnvBinary, script)
	syncRes := f.call("devcouncil_pr_sync", map[string]any{
		"remote":     "origin",
		"pr_numbers": []int{1, 2},
		"offline":    true,
	})
	if syncRes.IsError || !strings.Contains(syncRes.Text, "pr sync --remote origin --pr 1,2 --offline") {
		t.Fatalf("unexpected sync delegation: err=%v text=%s", syncRes.IsError, syncRes.Text)
	}
	planRes := f.call("devcouncil_pr_plan", map[string]any{
		"base_ref":        "main",
		"merge_method":    "squash",
		"delete_branch":   true,
		"locked_branches": []string{"release/v1"},
	})
	if planRes.IsError || !strings.Contains(planRes.Text, "pr dry-run --base main --method squash --delete-branch --locked-branch release/v1") {
		t.Fatalf("unexpected plan delegation: err=%v text=%s", planRes.IsError, planRes.Text)
	}
	execRes := f.call("devcouncil_pr_execute", map[string]any{
		"plan_hash":           strings.Repeat("a", 64),
		"approval_receipt":    "rcpt-42",
		"approved_by":         "owner",
		"base_ref":            "main",
		"merge_method":        "rebase",
		"expected_head_shas":  []string{"1=" + strings.Repeat("b", 40)},
		"rate_limit_delay_ms": 100,
	})
	if execRes.IsError || !strings.Contains(execRes.Text, "pr apply --plan-hash ") || !strings.Contains(execRes.Text, "--approval-receipt rcpt-42") {
		t.Fatalf("unexpected execute delegation: err=%v text=%s", execRes.IsError, execRes.Text)
	}
}

func runGitPRToolTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPRToolsLiveWaylodeWorktreeBinary(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv(prWorktreeEnvBinary))
	if bin == "" {
		t.Skip("MANVI_WAYLODE_WORKTREE_BINARY not set")
	}

	f := newFixture(t)
	root := f.root
	bare := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitPRToolTest(t, bare, "init", "-q", "--bare", "-b", "main")
	// Ensure fixture repo has branch main and remote origin pointing to bare.
	runGitPRToolTest(t, root, "branch", "-M", "main")
	runGitPRToolTest(t, root, "remote", "add", "origin", bare)
	runGitPRToolTest(t, root, "push", "-q", "-u", "origin", "main")
	baseOID := runGitPRToolTest(t, root, "rev-parse", "HEAD")

	// PR #1: adds a.txt
	runGitPRToolTest(t, root, "checkout", "-q", "-b", "feat/a", baseOID)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRToolTest(t, root, "add", "a.txt")
	runGitPRToolTest(t, root, "commit", "-q", "-m", "add alpha")
	pr1SHA := runGitPRToolTest(t, root, "rev-parse", "HEAD")
	runGitPRToolTest(t, root, "push", "-q", "origin", pr1SHA+":refs/pull/1/head")

	// PR #2: duplicate patch of PR #1
	runGitPRToolTest(t, root, "checkout", "-q", "-b", "feat/a-dup", baseOID)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRToolTest(t, root, "add", "a.txt")
	runGitPRToolTest(t, root, "commit", "-q", "-m", "duplicate alpha")
	pr2SHA := runGitPRToolTest(t, root, "rev-parse", "HEAD")
	runGitPRToolTest(t, root, "push", "-q", "origin", pr2SHA+":refs/pull/2/head")

	// PR #3: stacked on PR #1, adds b.txt
	runGitPRToolTest(t, root, "checkout", "-q", "-b", "feat/b", pr1SHA)
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("beta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRToolTest(t, root, "add", "b.txt")
	runGitPRToolTest(t, root, "commit", "-q", "-m", "add beta")
	pr3SHA := runGitPRToolTest(t, root, "rev-parse", "HEAD")
	runGitPRToolTest(t, root, "push", "-q", "origin", pr3SHA+":refs/pull/3/head")

	// PR #4: locked branch release/v1
	runGitPRToolTest(t, root, "checkout", "-q", "-b", "release/v1", baseOID)
	if err := os.WriteFile(filepath.Join(root, "rel.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRToolTest(t, root, "add", "rel.txt")
	runGitPRToolTest(t, root, "commit", "-q", "-m", "release v1")
	pr4SHA := runGitPRToolTest(t, root, "rev-parse", "HEAD")
	runGitPRToolTest(t, root, "push", "-q", "origin", pr4SHA+":refs/pull/4/head")
	runGitPRToolTest(t, root, "push", "-q", "origin", "release/v1")

	runGitPRToolTest(t, root, "checkout", "-q", "main")

	// 1. devcouncil_pr_sync
	syncRes := f.call("devcouncil_pr_sync", map[string]any{"remote": "origin"})
	if syncRes.IsError {
		t.Fatalf("devcouncil_pr_sync failed: %s", syncRes.Text)
	}
	var syncOut struct {
		OK           bool `json:"ok"`
		FetchedCount int  `json:"fetched_count"`
	}
	if err := json.Unmarshal([]byte(syncRes.Text), &syncOut); err != nil {
		t.Fatalf("decode sync JSON: %v (%s)", err, syncRes.Text)
	}
	if !syncOut.OK || syncOut.FetchedCount != 4 {
		t.Fatalf("unexpected sync output: %+v", syncOut)
	}

	// 2. devcouncil_pr_cluster
	clusterRes := f.call("devcouncil_pr_cluster", map[string]any{
		"base_ref":        "main",
		"locked_branches": []string{"release/v1"},
	})
	if clusterRes.IsError {
		t.Fatalf("devcouncil_pr_cluster failed: %s", clusterRes.Text)
	}
	var clusterOut struct {
		OK             bool `json:"ok"`
		ClusterCount   int  `json:"cluster_count"`
		DuplicateCount int  `json:"duplicate_count"`
	}
	if err := json.Unmarshal([]byte(clusterRes.Text), &clusterOut); err != nil {
		t.Fatalf("decode cluster JSON: %v (%s)", err, clusterRes.Text)
	}
	if !clusterOut.OK || clusterOut.ClusterCount != 3 || clusterOut.DuplicateCount != 1 {
		t.Fatalf("unexpected cluster output: %+v", clusterOut)
	}

	// 3. devcouncil_pr_plan
	planRes := f.call("devcouncil_pr_plan", map[string]any{
		"base_ref":        "main",
		"merge_method":    "squash",
		"delete_branch":   true,
		"locked_branches": []string{"release/v1"},
	})
	if planRes.IsError {
		t.Fatalf("devcouncil_pr_plan failed: %s", planRes.Text)
	}
	var planOut struct {
		OK         bool     `json:"ok"`
		PlanHash   string   `json:"plan_hash"`
		MergeOrder []uint64 `json:"merge_order"`
	}
	if err := json.Unmarshal([]byte(planRes.Text), &planOut); err != nil {
		t.Fatalf("decode plan JSON: %v (%s)", err, planRes.Text)
	}
	if !planOut.OK || len(planOut.PlanHash) != 64 || len(planOut.MergeOrder) != 2 || planOut.MergeOrder[0] != 1 || planOut.MergeOrder[1] != 3 {
		t.Fatalf("unexpected plan output: %+v (%s)", planOut, planRes.Text)
	}

	// 4. devcouncil_pr_execute with mismatched plan_hash must fail closed with zero mutations.
	badHash := f.call("devcouncil_pr_execute", map[string]any{
		"plan_hash":        strings.Repeat("0", 64),
		"approval_receipt": "rcpt-live-1",
		"base_ref":         "main",
		"merge_method":     "squash",
		"delete_branch":    true,
		"locked_branches":  []string{"release/v1"},
	})
	if !badHash.IsError {
		t.Fatalf("expected error on mismatched plan_hash, got: %s", badHash.Text)
	}
	if got := runGitPRToolTest(t, bare, "rev-parse", "main"); got != baseOID {
		t.Fatalf("mismatched plan_hash mutated bare remote: got %s want %s", got, baseOID)
	}

	// 5. devcouncil_pr_execute with valid plan_hash, approval_receipt, and pinned head SHAs succeeds.
	execRes := f.call("devcouncil_pr_execute", map[string]any{
		"plan_hash":          planOut.PlanHash,
		"approval_receipt":   "rcpt-live-2",
		"approved_by":        "owner",
		"base_ref":           "main",
		"merge_method":       "squash",
		"delete_branch":      true,
		"locked_branches":    []string{"release/v1"},
		"expected_head_shas": []string{"1=" + pr1SHA, "3=" + pr3SHA},
	})
	if execRes.IsError {
		t.Fatalf("approved devcouncil_pr_execute failed: %s", execRes.Text)
	}
	var execOut struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(execRes.Text), &execOut); err != nil {
		t.Fatalf("decode execute JSON: %v (%s)", err, execRes.Text)
	}
	if !execOut.OK {
		t.Fatalf("expected ok=true from devcouncil_pr_execute, got: %s", execRes.Text)
	}
	if got := runGitPRToolTest(t, bare, "show", "main:a.txt"); got != "alpha" {
		t.Fatalf("expected a.txt on bare remote, got %q", got)
	}
	if got := runGitPRToolTest(t, bare, "show", "main:b.txt"); got != "beta" {
		t.Fatalf("expected b.txt on bare remote, got %q", got)
	}
	if got := runGitPRToolTest(t, bare, "rev-parse", "release/v1"); got != pr4SHA {
		t.Fatalf("locked branch release/v1 was altered or deleted: got %s want %s", got, pr4SHA)
	}
}
