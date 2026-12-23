package serve

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestPRModuleDelegatesLocalOpsAndFailsClosedOnExecute(t *testing.T) {
	// The serve plane refuses a root that passes through a symlink (macOS
	// TempDir is under /var -> /private/var), so hand it the resolved path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	var recorded [][]string
	mod := PRModule{
		Run: func(_ context.Context, gotRoot string, args []string) (json.RawMessage, error) {
			if gotRoot == "" {
				t.Fatalf("expected canonical root, got empty")
			}
			recorded = append(recorded, append([]string(nil), args...))
			return json.RawMessage(`{"ok":true,"plan_hash":"abc123"}`), nil
		},
	}

	// 1. pr.sync, pr.cluster, pr.plan delegate cleanly to waylode-worktree pr ...
	resps := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "1", Op: OpPRSync, Params: mustJSON(t, PRSyncParams{Root: root, Offline: true})},
		Request{ID: "2", Op: OpPRCluster, Params: mustJSON(t, PRClusterParams{Root: root, BaseRef: "main"})},
		Request{ID: "3", Op: OpPRPlan, Params: mustJSON(t, PRPlanParams{Root: root, BaseRef: "main", MergeMethod: "squash"})},
	)
	for i, r := range resps {
		if !r.OK {
			t.Fatalf("resp[%d] failed: %+v", i, r.Error)
		}
	}
	if len(recorded) != 3 {
		t.Fatalf("expected 3 CLI invocations, got %d", len(recorded))
	}
	if recorded[0][0] != "sync" || recorded[1][0] != "cluster" || recorded[2][0] != "dry-run" {
		t.Fatalf("unexpected CLI subcommands: %+v", recorded)
	}

	// 2. pr.execute without approval_receipt fails closed with zero CLI invocations.
	before := len(recorded)
	execRefused := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "4", Op: OpPRExecute, Params: mustJSON(t, PRExecuteParams{Root: root, PlanHash: "abc123"})},
	)[0]
	if !execRefused.OK {
		t.Fatalf("expected structured refusal envelope, got transport error: %+v", execRefused.Error)
	}
	var refused PRCommandResult
	if err := json.Unmarshal(execRefused.Result, &refused); err != nil {
		t.Fatal(err)
	}
	if refused.OK || refused.RefusalCode != "missing_approval_receipt" {
		t.Fatalf("expected missing_approval_receipt refusal, got %+v", refused)
	}
	if len(recorded) != before {
		t.Fatalf("fail-closed execute must not invoke CLI; got %d new calls", len(recorded)-before)
	}

	// 3. pr.execute with explicit approval_receipt and plan_hash delegates to `apply`.
	execOK := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "5", Op: OpPRExecute, Params: mustJSON(t, PRExecuteParams{
			Root:            root,
			PlanHash:        "abc123",
			ApprovalReceipt: "owner-approved-9999",
			MergeMethod:     "squash",
		})},
	)[0]
	if !execOK.OK {
		t.Fatalf("approved pr.execute failed: %+v", execOK.Error)
	}
	if len(recorded) != before+1 || recorded[before][0] != "apply" {
		t.Fatalf("expected `apply` CLI call, got %+v", recorded)
	}
}

func TestServeContractDeclaresPRPlaneAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{OpPRSync, OpPRCluster, OpPRPlan, OpPRExecute} {
		if !slices.Contains(committed.Ops.Optional, op) {
			t.Errorf("%s must be in ops.optional", op)
		}
		if slices.Contains(committed.Ops.Always, op) {
			t.Errorf("%s must not be in ops.always", op)
		}
	}
	for _, typName := range []string{"PRSyncParams", "PRClusterParams", "PRPlanParams", "PRExecuteParams", "PRCommandResult"} {
		if committed.Types[typName] == nil {
			t.Errorf("%s missing from committed serve contract types", typName)
		}
	}
}
