//go:build research_task_router

package devcouncil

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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func findRealDevMapBin(t *testing.T) string {
	t.Helper()
	if envBin := strings.TrimSpace(os.Getenv("DEVMAP_BIN")); envBin != "" {
		if info, err := os.Stat(envBin); err == nil && !info.IsDir() {
			return envBin
		}
	}
	if p, err := exec.LookPath("devmap"); err == nil {
		return p
	}
	candidates := []string{
		filepath.Join("..", "..", "..", "DevCouncil", "rust", "target", "debug", "devmap"),
		filepath.Join("..", "..", "..", "DevCouncil", "rust", "target", "release", "devmap"),
		"/app/DevCouncil/rust/target/debug/devmap",
		"/app/DevCouncil/rust/target/release/devmap",
	}
	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return abs
		}
	}
	t.Skip("real devmap binary not found; set DEVMAP_BIN to run real devmap integration tests")
	return ""
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Manvi Test",
		"GIT_AUTHOR_EMAIL=test@manvi.local",
		"GIT_COMMITTER_NAME=Manvi Test",
		"GIT_COMMITTER_EMAIL=test@manvi.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
}

func buildRealDevMapIndex(t *testing.T, devmapBin, repoDir string) {
	t.Helper()
	cmd := exec.Command(devmapBin, "--root", repoDir, "build")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("devmap build in %s failed: %v\n%s", repoDir, err, string(out))
	}
}

// initIndexedTaskRouterRepo creates a real git repository with both:
//   - a low-blast, test-covered leaf file (`pkg/leaf.go` + `pkg/leaf_test.go`)
//   - a high-blast core function (`pkg/core.go` called through 4 layers + test)
//
// and indexes it with a real `devmap` binary.
func initIndexedTaskRouterRepo(t *testing.T, devmapBin string) string {
	t.Helper()
	repo := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(repo, func(path string, d os.DirEntry, err error) error {
			if err == nil {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	files := map[string]string{
		"go.mod": "module example.com/routerrepo\n\ngo 1.22\n",
		"pkg/leaf.go": `package pkg

func Leaf(x int) int {
	return x + 1
}
`,
		"pkg/leaf_test.go": `package pkg

import "testing"

func TestLeaf(t *testing.T) {
	if Leaf(1) != 2 {
		t.Fatalf("unexpected")
	}
}
`,
		"pkg/core.go": `package pkg

func Core(x int) int {
	return x * 2
}
`,
		"pkg/layer1.go": `package pkg

func Layer1(x int) int {
	return Core(x) + 1
}
`,
		"pkg/layer2.go": `package pkg

func Layer2(x int) int {
	return Layer1(x) + 1
}
`,
		"pkg/layer3.go": `package pkg

func Layer3(x int) int {
	return Layer2(x) + 1
}
`,
		"pkg/layer4.go": `package pkg

func Layer4(x int) int {
	return Layer3(x) + 1
}
`,
		"pkg/layer4_test.go": `package pkg

import "testing"

func TestLayer4(t *testing.T) {
	if Layer4(1) == 0 {
		t.Fatalf("unexpected")
	}
}
`,
	}
	for rel, body := range files {
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	runGitCmd(t, repo, "init", "-b", "main")
	runGitCmd(t, repo, "add", ".")
	runGitCmd(t, repo, "commit", "-m", "initial")
	buildRealDevMapIndex(t, devmapBin, repo)
	return repo
}

func taskRouterFixtureAt(t *testing.T, root string, runner SubAgentRunner) (*Registry, *agents.Registry) {
	t.Helper()
	roles := agents.NewRegistry()
	if err := roles.Register(agents.Definition{
		Name:             "builder",
		Description:      "write-capable builder role",
		SystemPrompt:     "build carefully",
		EnableWriteTools: true,
		Tier:             agents.TierHeavy,
	}); err != nil {
		t.Fatalf("register builder role: %v", err)
	}
	reg := &Registry{
		deps: Deps{
			Root:             root,
			SubagentRegistry: roles,
			SubagentMgr:      agents.NewInstanceManager(),
			SubAgent:         runner,
		},
		session: &Session{},
	}
	return reg, roles
}

func callRegistryTool(t *testing.T, reg *Registry, name string, args map[string]any) tools.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	tr := tools.NewRegistry(bus.New())
	if err := reg.Register(tr); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	return tr.Run(context.Background(), tools.Call{ID: "tc-1", Name: name, Arguments: raw})
}

type admitterFanoutRunner struct {
	mu       sync.Mutex
	admitted []SubAgentRequest
	seen     []SubAgentRequest
	onRun    func(req SubAgentRequest, idx int) (SubAgentResult, error)
}

func (r *admitterFanoutRunner) AdmitSubAgents(_ context.Context, reqs []SubAgentRequest) (agents.Budget, []int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.admitted = append([]SubAgentRequest(nil), reqs...)
	reserves := make([]int64, len(reqs))
	return nil, reserves, nil
}

func (r *admitterFanoutRunner) RunSubAgent(_ context.Context, req SubAgentRequest) (SubAgentResult, error) {
	r.mu.Lock()
	r.seen = append(r.seen, req)
	idx := len(r.seen)
	fn := r.onRun
	r.mu.Unlock()
	if fn != nil {
		return fn(req, idx)
	}
	return SubAgentResult{
		Summary: fmt.Sprintf("done-%s", req.Label),
		Steps:   1,
		Usage:   SubAgentUsage{InputTokens: 100, OutputTokens: 25},
	}, nil
}

func TestTaskRouterRealDevMapIntegration(t *testing.T) {
	devmapBin := findRealDevMapBin(t)
	repo := initIndexedTaskRouterRepo(t, devmapBin)

	t.Run("low-blast targeted write returns AffectedTests >= 1 and routes to TierLite", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		client := devmap.New(devmapBin, repo)

		signals := collectPreDispatchBlast(context.Background(), client, repo, "fix off-by-one in pkg/leaf.go:3")
		if signals == nil || signals.TimedOut {
			t.Fatalf("expected non-timeout real devmap blast signals, got %+v", signals)
		}
		if signals.AffectedTests < 1 {
			t.Fatalf("expected AffectedTests >= 1 for pkg/leaf.go, got %+v", signals)
		}

		runner := &recordingRunner{}
		reg, _ := taskRouterFixtureAt(t, repo, runner)
		reg.deps.Map = client
		reg.deps.VerifierBinary = "/usr/bin/true"

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "fix-leaf", "prompt": "fix helper in pkg/leaf.go:3"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke failed: %s", res.Text)
		}
		if len(runner.seen) != 1 {
			t.Fatalf("expected 1 child, got %d", len(runner.seen))
		}
		req := runner.seen[0]
		if req.Tier != agents.TierLite || !req.Mechanical || req.FanoutN != 1 {
			t.Fatalf("invoke low-blast req = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:lite Mechanical:true FanoutN:1}",
				req.Tier, req.Mechanical, req.FanoutN)
		}

		// Same routing on devcouncil_spawn_subagents.
		runner.seen = nil
		resSpawn := callRegistryTool(t, reg, "devcouncil_spawn_subagents", map[string]any{
			"tasks": []map[string]any{
				{"type": "builder", "label": "spawn-leaf", "prompt": "fix helper in pkg/leaf.go"},
			},
		})
		if resSpawn.IsError {
			t.Fatalf("spawn failed: %s", resSpawn.Text)
		}
		if len(runner.seen) != 1 {
			t.Fatalf("expected 1 spawned child, got %d", len(runner.seen))
		}
		sreq := runner.seen[0]
		if sreq.Tier != agents.TierLite || !sreq.Mechanical || sreq.FanoutN != 1 {
			t.Fatalf("spawn low-blast req = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:lite Mechanical:true FanoutN:1}",
				sreq.Tier, sreq.Mechanical, sreq.FanoutN)
		}
	})

	t.Run("high-blast with verifier routes to TierHeavy FanoutN=2, launches 2 isolated candidates, verifies both, and merges usage", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		client := devmap.New(devmapBin, repo)

		signals := collectPreDispatchBlast(context.Background(), client, repo, "refactor pkg/core.go:3")
		if signals == nil || signals.TimedOut {
			t.Fatalf("expected real devmap blast signals for pkg/core.go, got %+v", signals)
		}
		if signals.ImpactedFiles < 5 && signals.MaxDistance < 3 {
			t.Fatalf("expected high-blast signals for pkg/core.go, got %+v", signals)
		}

		runner := &admitterFanoutRunner{
			onRun: func(req SubAgentRequest, idx int) (SubAgentResult, error) {
				if strings.TrimSpace(req.WorktreePath) == "" {
					return SubAgentResult{}, fmt.Errorf("candidate %s missing WorktreePath", req.Label)
				}
				// Write candidate 1 with a failing TODO stub vs candidate 2 with a clean change.
				target := filepath.Join(req.WorktreePath, "pkg", "core.go")
				if strings.HasSuffix(req.Label, "#1") {
					if err := os.WriteFile(target, []byte("package pkg\n\nfunc Core(x int) int {\n\t// TODO: implement\n\treturn x * 2\n}\n"), 0o644); err != nil {
						return SubAgentResult{}, err
					}
					return SubAgentResult{
						Summary: "candidate-1",
						Steps:   2,
						Wrote:   []string{"pkg/core.go"},
						Usage:   SubAgentUsage{InputTokens: 150, OutputTokens: 30},
					}, nil
				}
				if err := os.WriteFile(target, []byte("package pkg\n\nfunc Core(x int) int {\n\treturn x * 3\n}\n"), 0o644); err != nil {
					return SubAgentResult{}, err
				}
				return SubAgentResult{
					Summary: "candidate-2",
					Steps:   1,
					Wrote:   []string{"pkg/core.go"},
					Usage:   SubAgentUsage{InputTokens: 200, OutputTokens: 45},
				}, nil
			},
		}
		reg, _ := taskRouterFixtureAt(t, repo, runner)
		reg.deps.Map = client
		reg.deps.VerifierBinary = "/usr/bin/true"
		reg.deps.Workspaces = &GitWorktreeCoordinator{Root: repo, DevmapBinary: devmapBin}

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "core-refactor", "prompt": "refactor pkg/core.go:3"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke high-blast failed: %s", res.Text)
		}

		if len(runner.admitted) != 2 {
			t.Fatalf("SubAgentAdmitter saw %d candidates, want 2", len(runner.admitted))
		}
		if len(runner.seen) != 2 {
			t.Fatalf("runner executed %d candidates, want 2", len(runner.seen))
		}
		if runner.seen[0].WorktreePath == "" || runner.seen[1].WorktreePath == "" {
			t.Fatalf("expected isolated worktree paths for both candidates, got %q and %q",
				runner.seen[0].WorktreePath, runner.seen[1].WorktreePath)
		}
		if runner.seen[0].WorktreePath == runner.seen[1].WorktreePath {
			t.Fatalf("both candidates collided on same worktree path %q", runner.seen[0].WorktreePath)
		}
		for _, req := range runner.seen {
			if req.Tier != agents.TierHeavy || req.Mechanical || req.FanoutN != 2 {
				t.Fatalf("candidate %s = {Tier:%s Mechanical:%v FanoutN:%d}, want {Tier:heavy Mechanical:false FanoutN:2}",
					req.Label, req.Tier, req.Mechanical, req.FanoutN)
			}
		}

		var payload map[string]any
		if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		usageMap, ok := payload["usage"].(map[string]any)
		if !ok {
			t.Fatalf("expected merged usage in payload, got %#v", payload["usage"])
		}
		if gotIn := int(usageMap["input_tokens"].(float64)); gotIn != 350 {
			t.Fatalf("merged input_tokens = %d, want 350 (150 + 200)", gotIn)
		}
		if gotOut := int(usageMap["output_tokens"].(float64)); gotOut != 75 {
			t.Fatalf("merged output_tokens = %d, want 75 (30 + 45)", gotOut)
		}

		// Clean up retained winning worktree if any.
		if resultsList, ok := payload["results"].([]any); ok && len(resultsList) == 1 {
			if first, ok := resultsList[0].(map[string]any); ok {
				if wtPath, ok := first["worktree_path"].(string); ok && wtPath != "" {
					_ = os.RemoveAll(filepath.Dir(wtPath))
				}
			}
		}

		// Without verifier or gate, selective fan-out stays N=1.
		runnerNoVerifier := &recordingRunner{}
		regNV, _ := taskRouterFixtureAt(t, repo, runnerNoVerifier)
		regNV.deps.Map = client
		resNV := callRegistryTool(t, regNV, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "core-noverify", "prompt": "refactor pkg/core.go:3"},
			},
		})
		if resNV.IsError {
			t.Fatalf("invoke without verifier failed: %s", resNV.Text)
		}
		if len(runnerNoVerifier.seen) != 1 || runnerNoVerifier.seen[0].FanoutN != 1 {
			t.Fatalf("without verifier: len=%d req=%+v, want 1 child with FanoutN=1", len(runnerNoVerifier.seen), runnerNoVerifier.seen)
		}
	})

	t.Run("branch base-ref fallback queries committed diff when prompt names no file", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		branchRepo := initIndexedTaskRouterRepo(t, devmapBin)
		runGitCmd(t, branchRepo, "checkout", "-b", "feat/leaf-tweak")
		if err := os.WriteFile(filepath.Join(branchRepo, "pkg", "leaf.go"), []byte("package pkg\n\nfunc Leaf(x int) int {\n\treturn x + 2\n}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGitCmd(t, branchRepo, "add", "pkg/leaf.go")
		runGitCmd(t, branchRepo, "commit", "-m", "tweak leaf")
		buildRealDevMapIndex(t, devmapBin, branchRepo)

		signals := collectPreDispatchBlast(context.Background(), devmap.New(devmapBin, branchRepo), branchRepo, "finish the tweak on this branch")
		if signals == nil || signals.TimedOut {
			t.Fatalf("expected non-timeout branch diff blast signals, got %+v", signals)
		}
		if signals.AffectedTests < 1 {
			t.Fatalf("expected AffectedTests >= 1 from branch base-ref diff, got %+v", signals)
		}
	})

	t.Run("missing binary, no target/diff, or timeout falls back cleanly to static agents.Route", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		runner := &recordingRunner{}
		reg, _ := taskRouterFixtureAt(t, repo, runner)
		reg.deps.Map = devmap.New(filepath.Join(t.TempDir(), "does-not-exist"), repo)

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "missing-bin", "prompt": "edit pkg/leaf.go"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke with missing devmap failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierHeavy || req.Mechanical || req.FanoutN != 1 {
			t.Fatalf("missing binary fallback = {Tier:%s Mechanical:%v FanoutN:%d}, want static {Tier:heavy Mechanical:false FanoutN:1}",
				req.Tier, req.Mechanical, req.FanoutN)
		}

		// No target file and no branch diff -> TimedOut fallback (no HEAD..HEAD query).
		noTarget := collectPreDispatchBlast(context.Background(), devmap.New(devmapBin, repo), repo, "do something general")
		if noTarget == nil || !noTarget.TimedOut {
			t.Fatalf("expected TimedOut=true when neither target file nor branch diff exists, got %+v", noTarget)
		}

		// Timeout fallback against real devmap binary.
		prevTimeout := taskRouterBlastTimeout
		taskRouterBlastTimeout = 1 * time.Nanosecond
		t.Cleanup(func() { taskRouterBlastTimeout = prevTimeout })

		timedOut := collectPreDispatchBlast(context.Background(), devmap.New(devmapBin, repo), repo, "fix pkg/leaf.go:3")
		if timedOut == nil || !timedOut.TimedOut {
			t.Fatalf("expected TimedOut=true on expired blast timeout, got %+v", timedOut)
		}
	})

	t.Run("env unset or 0 bypasses task router and preserves static Route", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "0")
		runner := &recordingRunner{}
		reg, _ := taskRouterFixtureAt(t, repo, runner)
		reg.deps.Map = devmap.New(devmapBin, repo)

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "disabled-router", "prompt": "edit pkg/leaf.go:3"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke with router disabled failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierHeavy || req.Mechanical || req.FanoutN != 0 {
			t.Fatalf("disabled router = {Tier:%s Mechanical:%v FanoutN:%d}, want static {Tier:heavy Mechanical:false FanoutN:0}",
				req.Tier, req.Mechanical, req.FanoutN)
		}
	})

	t.Run("enforces role.Ceiling() and excludes TierMain", func(t *testing.T) {
		t.Setenv(agents.ResearchTaskRouterEnv, "1")
		runner := &recordingRunner{}
		reg, roles := taskRouterFixtureAt(t, repo, runner)
		if err := roles.Register(agents.Definition{
			Name:             "lite_writer",
			Description:      "write role capped at lite",
			SystemPrompt:     "write carefully",
			EnableWriteTools: true,
			Tier:             agents.TierLite,
		}); err != nil {
			t.Fatalf("register lite_writer: %v", err)
		}
		reg.deps.Map = devmap.New(devmapBin, repo)

		res := callRegistryTool(t, reg, "devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"type_name": "lite_writer", "role": "capped", "prompt": "refactor pkg/core.go:3"},
			},
		})
		if res.IsError {
			t.Fatalf("invoke lite_writer failed: %s", res.Text)
		}
		req := runner.seen[0]
		if req.Tier != agents.TierLite {
			t.Fatalf("role ceiling violated: got tier %s, want lite", req.Tier)
		}
		if req.Tier == agents.TierMain {
			t.Fatal("child was routed to TierMain")
		}
	})
}
