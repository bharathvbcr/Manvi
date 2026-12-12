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
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { // #nosec G306 -- a stand-in executable under t.TempDir must be executable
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
}
