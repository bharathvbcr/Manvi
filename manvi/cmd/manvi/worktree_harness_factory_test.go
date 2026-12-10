package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func addDetachedWorktree(t *testing.T, repo, name string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), name)
	cmd := exec.CommandContext(t.Context(), "git", "worktree", "add", "--detach", wt, "HEAD") //nolint:gosec // G204: literal git with test fixture paths
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add %s: %v\n%s", name, err, out)
	}
	resolved, err := filepath.EvalSymlinks(wt)
	if err == nil {
		wt = resolved
	}
	t.Cleanup(func() {
		rm := exec.CommandContext(context.Background(), "git", "worktree", "remove", "--force", wt) //nolint:gosec // G204: literal git cleanup
		rm.Dir = repo
		_, _ = rm.CombinedOutput()
	})
	return wt
}

// TestBootWorkspaceHarnessRootsArtifactsMCPSubsystemsAndDoesNotLeakSkills
// verifies that worktree children built through bootWorkspaceHarness get their
// own Artifacts, MCP, Map, Grep, and Subsystems rooted at wtRoot, never inherit
// parent-only devcouncil_load_skill via MergeMissingFrom, and accept explicitly
// declared hostExtensions.
func TestBootWorkspaceHarnessRootsArtifactsMCPSubsystemsAndDoesNotLeakSkills(t *testing.T) {
	parentRepo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", parentRepo)
	t.Setenv("MANVI_POLICY_FILE_MODE", "advisory")

	// Give the parent checkout a skill so parent registers devcouncil_load_skill.
	skillDir := filepath.Join(parentRepo, ".agents", "skills", "parent-only-skill")
	if err := os.MkdirAll(skillDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: parent-only-skill\ndescription: parent only\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Give the parent checkout its own mcp.json.
	if err := os.WriteFile(filepath.Join(parentRepo, "mcp.json"), []byte(`{"mcpServers":{"parent_srv":{"command":"echo"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := newTestRegistry(t)
	native, pipeline, err := nativeTools(reg)
	if err != nil {
		t.Fatalf("nativeTools: %v", err)
	}
	if !pipeline.Has("devcouncil_load_skill") {
		t.Fatal("expected parent pipeline to register devcouncil_load_skill")
	}

	wt := addDetachedWorktree(t, parentRepo, "wt-isolated")
	// Worktree has NO skills, its own mcp.json, and its own minimal code_graph.json.
	if err := os.WriteFile(filepath.Join(wt, "mcp.json"), []byte(`{"mcpServers":{"wt_srv":{"command":"echo"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	graphDir := filepath.Join(wt, ".devcouncil", "graph")
	if err := os.MkdirAll(graphDir, 0o750); err != nil {
		t.Fatal(err)
	}
	wtGraph := `{"nodes":[{"id":"n1","file":"wtpkg/a.go","kind":"func","name":"A"}],"edges":[]}`
	if err := os.WriteFile(filepath.Join(graphDir, "code_graph.json"), []byte(wtGraph), 0o600); err != nil {
		t.Fatal(err)
	}

	shared := harnessSharedFor(pipeline, native)
	if shared == nil {
		t.Fatal("parent pipeline missing shared harness context")
	}
	extTool := tools.Tool{
		Schema:   llm.ToolSchema{Name: "host_ext_ping", InputSchema: json.RawMessage(`{"type":"object"}`)},
		ReadOnly: true,
		Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "pong"} },
	}
	wtGate := native.Gate().NewChild(wt, "worker-iso")
	wh, err := bootWorkspaceHarness(workspaceHarnessOpts{
		root:       wt,
		gate:       wtGate,
		shared:     shared,
		extraTools: []tools.Tool{extTool},
	})
	if err != nil {
		t.Fatalf("bootWorkspaceHarness: %v", err)
	}
	t.Cleanup(func() { _ = wh.core.plugins.Close() })

	// 1. devcouncil_load_skill must NOT leak from parent to worktree.
	if wh.pipeline.Has("devcouncil_load_skill") {
		t.Error("devcouncil_load_skill leaked from parent checkout into skill-less worktree")
	}

	// 2. Explicitly declared host extension IS registered.
	if !wh.pipeline.Has("host_ext_ping") {
		t.Error("explicitly declared host extension host_ext_ping was not registered on worktree pipeline")
	}

	// 3. Artifacts store is rooted at wt, not parentRepo.
	parentCore := harnessCoreFor(pipeline)
	if parentCore == nil || wh.core.artifacts == nil || wh.core.artifacts == parentCore.artifacts {
		t.Fatalf("worktree core.artifacts must be a distinct store rooted at wt (parent=%v wt=%v)",
			parentCore, wh.core.artifacts)
	}
	wantArtifactPath := filepath.Join(wt, ".devcouncil", "artifacts", "wt-plan")
	res, err := wh.pipeline.Run(context.Background(), tools.Call{
		ID:        "art-1",
		Name:      "devcouncil_create_artifact",
		Arguments: json.RawMessage(`{"name":"wt-plan","content":"worktree artifact","metadata":{"summary":"worktree plan"}}`),
	})
	if err != nil {
		t.Fatalf("create_artifact: %v", err)
	}
	if res.IsError {
		// Container overlayfs refuses treefile hard-link verification, but the
		// error still names the exact target path the store attempted to write.
		if !strings.Contains(res.Text, wantArtifactPath) || strings.Contains(res.Text, parentRepo) {
			t.Fatalf("devcouncil_create_artifact in worktree failed with unexpected target: %s", res.Text)
		}
	} else {
		wtEntries, err := os.ReadDir(filepath.Join(wt, ".devcouncil", "artifacts"))
		if err != nil || len(wtEntries) == 0 {
			t.Fatalf("expected artifact under worktree .devcouncil/artifacts, err=%v entries=%d", err, len(wtEntries))
		}
		if parentEntries, err := os.ReadDir(filepath.Join(parentRepo, ".devcouncil", "artifacts")); err == nil && len(parentEntries) > 0 {
			t.Fatalf("worktree artifact leaked into parent .devcouncil/artifacts: %d entries", len(parentEntries))
		}
	}

	// 4. MCP manager discovered wt's mcp.json, not parent's.
	servers := wh.core.mcp.ServerNames()
	var sawWT, sawParent bool
	for _, name := range servers {
		if name == "wt_srv" {
			sawWT = true
		}
		if name == "parent_srv" {
			sawParent = true
		}
	}
	if !sawWT || sawParent {
		t.Errorf("worktree MCP servers = %v, want wt_srv only (not parent_srv)", servers)
	}

	// 5. Subsystems loaded wt's graph (not nil, and wired into wtGate).
	if wh.core.subsystems == nil {
		t.Error("expected worktree core.subsystems to load wt's code_graph.json")
	}
	if wtGate.Subsystems == nil {
		t.Error("expected wtGate.Subsystems to be wired to wt's loaded graph")
	}
}

// TestWorktreeChildDenialPropagatesToParentGateReport verifies that a worktree
// child's policy denial propagates to parentGate.Report() with agent label and
// worktree root attribution, and causes parentGate.Report().Strict() to return false.
func TestWorktreeChildDenialPropagatesToParentGateReport(t *testing.T) {
	parentRepo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", parentRepo)

	reg := newTestRegistry(t)
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(reg)
	if err != nil {
		t.Fatalf("nativeTools: %v", err)
	}
	parentGate := native.Gate()
	if !parentGate.Report().Strict() {
		t.Fatalf("expected clean initial parentGate.Report().Strict() == true, got %+v", parentGate.Report())
	}

	wt := addDetachedWorktree(t, parentRepo, "wt-denied")
	provider := &scriptProvider{
		calls: [][2]string{
			{"devcouncil_write_file", `{"path":".env","content":"SECRET=1\n"}`},
		},
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner, _ := harnessFor(pipeline)
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "zadv-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "worker",
		meter:        &subAgentMeter{},
	})

	if _, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "secret-writer",
		Prompt:       "try writing .env",
		WorktreePath: wt,
	}); err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}

	rep := parentGate.Report()
	if rep.Strict() {
		t.Fatalf("parentGate.Report().Strict() = true after child .env denial, want false: %+v", rep)
	}
	if rep.Denied == 0 {
		t.Fatalf("parentGate.Report().Denied = 0, want >= 1: %+v", rep)
	}
	if len(rep.Children) != 1 {
		t.Fatalf("parentGate.Report().Children = %+v, want 1 attributed child", rep.Children)
	}
	cr := rep.Children[0]
	if cr.Label != "secret-writer" || cr.Root != wt || cr.Denied == 0 {
		t.Fatalf("child report = %+v, want label=secret-writer root=%q denied>=1", cr, wt)
	}
}

// TestWorktreeChildDisposalDoesNotAccumulateProcessExitOrLeakGoroutines
// verifies that an 8-way parallel worktree fan-out does not append to
// onProcessExit and disposes every child plugin kernel cleanly via childTurn.close().
func TestWorktreeChildDisposalDoesNotAccumulateProcessExitOrLeakGoroutines(t *testing.T) {
	parentRepo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", parentRepo)
	t.Setenv("MANVI_POLICY_FILE_MODE", "advisory")

	reg := newTestRegistry(t)
	native, pipeline, err := nativeTools(reg)
	if err != nil {
		t.Fatalf("nativeTools: %v", err)
	}
	runner, _ := harnessFor(pipeline)

	provider := &scriptProvider{}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "zadv-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "worker",
		meter:        &subAgentMeter{},
	})

	const workers = 8
	worktrees := make([]string, workers)
	for i := range workers {
		worktrees[i] = addDetachedWorktree(t, parentRepo, fmt.Sprintf("wt-fanout-%d", i))
	}

	processExitMu.Lock()
	exitBefore := len(processExitFns)
	processExitMu.Unlock()

	runtime.GC()
	goroutinesBefore := runtime.NumGoroutine()

	start := time.Now()
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cfg, err := runner.config(devcouncil.SubAgentRequest{Label: fmt.Sprintf("w-%d", idx), Prompt: "ping"})
			if err != nil {
				t.Errorf("worker %d config: %v", idx, err)
				return
			}
			turn, err := runner.prepare(cfg, devcouncil.SubAgentRequest{
				Label:        fmt.Sprintf("w-%d", idx),
				Prompt:       "ping",
				WorktreePath: worktrees[idx],
			})
			if err != nil {
				t.Errorf("worker %d prepare: %v", idx, err)
				return
			}
			turn.close()
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	t.Logf("8-way parallel worktree prepare+close finished in %s", elapsed)

	processExitMu.Lock()
	exitAfter := len(processExitFns)
	processExitMu.Unlock()
	if exitAfter != exitBefore {
		t.Errorf("processExitFns grew from %d to %d during worktree child boots; child disposal must stay scoped to childTurn.cleanup",
			exitBefore, exitAfter)
	}

	// Give any closing goroutines a brief moment to settle, then check for leaks.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= goroutinesBefore+4 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > goroutinesBefore+4 {
		t.Errorf("goroutine count grew from %d to %d after closing 8 worktree children", goroutinesBefore, after)
	}
}
