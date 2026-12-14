package devcouncil

import (
	"os"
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
