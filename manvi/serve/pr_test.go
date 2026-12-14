package serve

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPRModuleDelegatesLocalOpsAndFailsClosedOnExecute(t *testing.T) {
	// The serve plane refuses a root that passes through a symlink (macOS
	// TempDir is under /var -> /private/var), so hand it the resolved path.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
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

func runGitPRTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPRModuleLiveWaylodeWorktreeBinary(t *testing.T) {
	bin := strings.TrimSpace(os.Getenv(waylodeWorktreeEnvBinary))
	if bin == "" {
		t.Skip("MANVI_WAYLODE_WORKTREE_BINARY not set")
	}

	baseTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(baseTmp, "remote.git")
	work := filepath.Join(baseTmp, "repo")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	runGitPRTest(t, bare, "init", "-q", "--bare", "-b", "main")
	runGitPRTest(t, work, "init", "-q", "-b", "main")
	runGitPRTest(t, work, "config", "user.name", "Serve PR Tester")
	runGitPRTest(t, work, "config", "user.email", "serve-pr@example.test")
	runGitPRTest(t, work, "remote", "add", "origin", bare)
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRTest(t, work, "add", "README.md")
	runGitPRTest(t, work, "commit", "-q", "-m", "initial")
	runGitPRTest(t, work, "push", "-q", "-u", "origin", "main")
	baseOID := runGitPRTest(t, work, "rev-parse", "HEAD")

	// PR #1: clean addition
	runGitPRTest(t, work, "checkout", "-q", "-b", "feat/one", baseOID)
	if err := os.WriteFile(filepath.Join(work, "one.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRTest(t, work, "add", "one.txt")
	runGitPRTest(t, work, "commit", "-q", "-m", "add one")
	pr1SHA := runGitPRTest(t, work, "rev-parse", "HEAD")
	runGitPRTest(t, work, "push", "-q", "origin", pr1SHA+":refs/pull/1/head")

	// PR #2: duplicate patch of PR #1
	runGitPRTest(t, work, "checkout", "-q", "-b", "feat/one-dup", baseOID)
	if err := os.WriteFile(filepath.Join(work, "one.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitPRTest(t, work, "add", "one.txt")
	runGitPRTest(t, work, "commit", "-q", "-m", "dup one")
	pr2SHA := runGitPRTest(t, work, "rev-parse", "HEAD")
	runGitPRTest(t, work, "push", "-q", "origin", pr2SHA+":refs/pull/2/head")

	runGitPRTest(t, work, "checkout", "-q", "main")

	// Use real PRModule (nil Run delegates to defaultRunWaylodeWorktree).
	mod := PRModule{}

	// 1. pr.sync
	syncResp := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "sync-1", Op: OpPRSync, Params: mustJSON(t, PRSyncParams{Root: work, Remote: "origin"})},
	)[0]
	if !syncResp.OK {
		t.Fatalf("pr.sync failed: %+v", syncResp.Error)
	}
	var syncRes PRCommandResult
	if err := json.Unmarshal(syncResp.Result, &syncRes); err != nil {
		t.Fatal(err)
	}
	var syncOut struct {
		OK           bool `json:"ok"`
		FetchedCount int  `json:"fetched_count"`
	}
	if err := json.Unmarshal(syncRes.Output, &syncOut); err != nil {
		t.Fatalf("decode sync output: %v (%s)", err, syncRes.Output)
	}
	if !syncOut.OK || syncOut.FetchedCount != 2 {
		t.Fatalf("unexpected sync output: %+v", syncOut)
	}

	// 2. pr.cluster
	clusterResp := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "cluster-1", Op: OpPRCluster, Params: mustJSON(t, PRClusterParams{Root: work, BaseRef: "main"})},
	)[0]
	if !clusterResp.OK {
		t.Fatalf("pr.cluster failed: %+v", clusterResp.Error)
	}
	var clusterRes PRCommandResult
	if err := json.Unmarshal(clusterResp.Result, &clusterRes); err != nil {
		t.Fatal(err)
	}
	var clusterOut struct {
		OK             bool `json:"ok"`
		ClusterCount   int  `json:"cluster_count"`
		DuplicateCount int  `json:"duplicate_count"`
	}
	if err := json.Unmarshal(clusterRes.Output, &clusterOut); err != nil {
		t.Fatalf("decode cluster output: %v (%s)", err, clusterRes.Output)
	}
	if !clusterOut.OK || clusterOut.ClusterCount != 1 || clusterOut.DuplicateCount != 1 {
		t.Fatalf("unexpected cluster output: %+v", clusterOut)
	}

	// 3. pr.plan
	planResp := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "plan-1", Op: OpPRPlan, Params: mustJSON(t, PRPlanParams{Root: work, BaseRef: "main", MergeMethod: "squash"})},
	)[0]
	if !planResp.OK {
		t.Fatalf("pr.plan failed: %+v", planResp.Error)
	}
	var planRes PRCommandResult
	if err := json.Unmarshal(planResp.Result, &planRes); err != nil {
		t.Fatal(err)
	}
	var planOut struct {
		OK         bool     `json:"ok"`
		PlanHash   string   `json:"plan_hash"`
		MergeOrder []uint64 `json:"merge_order"`
	}
	if err := json.Unmarshal(planRes.Output, &planOut); err != nil {
		t.Fatalf("decode plan output: %v (%s)", err, planRes.Output)
	}
	if !planOut.OK || len(planOut.PlanHash) != 64 || len(planOut.MergeOrder) != 1 || planOut.MergeOrder[0] != 1 {
		t.Fatalf("unexpected plan output: %+v", planOut)
	}

	// 4. pr.execute with mismatched plan_hash must fail closed without mutating bare remote.
	badHashResp := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "exec-bad", Op: OpPRExecute, Params: mustJSON(t, PRExecuteParams{
			Root:            work,
			PlanHash:        strings.Repeat("0", 64),
			ApprovalReceipt: "rcpt-live-1",
			BaseRef:         "main",
			MergeMethod:     "squash",
		})},
	)[0]
	if badHashResp.OK {
		t.Fatalf("expected error on mismatched plan_hash, got OK: %s", badHashResp.Result)
	}
	if got := runGitPRTest(t, bare, "rev-parse", "main"); got != baseOID {
		t.Fatalf("mismatched plan_hash mutated bare remote: got %s want %s", got, baseOID)
	}

	// 5. pr.execute with verified plan_hash and receipt merges PR #1 into bare remote.
	execResp := roundTrip(t, Options{Modules: []Module{mod}},
		Request{ID: "exec-ok", Op: OpPRExecute, Params: mustJSON(t, PRExecuteParams{
			Root:             work,
			PlanHash:         planOut.PlanHash,
			ApprovalReceipt:  "rcpt-live-2",
			ApprovedBy:       "ci-owner",
			BaseRef:          "main",
			MergeMethod:      "squash",
			ExpectedHeadSHAs: []string{"1=" + pr1SHA},
		})},
	)[0]
	if !execResp.OK {
		t.Fatalf("approved pr.execute failed: %+v", execResp.Error)
	}
	if got := runGitPRTest(t, bare, "show", "main:one.txt"); got != "one" {
		t.Fatalf("expected merged one.txt on bare remote, got %q", got)
	}
}
