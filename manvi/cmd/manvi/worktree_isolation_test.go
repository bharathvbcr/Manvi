package main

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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type isolatedWorktreeProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *isolatedWorktreeProvider) Name() string { return "isolated-test" }

func (p *isolatedWorktreeProvider) Capability(model string) (llm.Capability, bool) {
	if model != "worker-model" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          p.Name(),
		Model:             model,
		ContextWindow:     32768,
		MaxOutputTokens:   4096,
		SupportsTools:     true,
		SupportsStreaming: false,
	}, true
}

func (p *isolatedWorktreeProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()

	prompt := ""
	if len(req.Messages) > 0 {
		prompt = req.Messages[0].Text()
	}
	step := len(req.Messages)

	var resp llm.Response

	switch {
	case strings.HasPrefix(prompt, "ALPHA:"):
		switch step {
		case 1:
			// Read before overwriting: write_file refuses an existing file
			// the session has not read (manvi/devcouncil/inspect.go).
			resp = wantToolCall("devcouncil_read_file", `{"path":"shared.txt"}`)
		case 3:
			resp = wantToolCall("devcouncil_write_file", `{"path":"shared.txt","content":"alpha isolated content\n"}`)
		case 5:
			resp = wantToolCall("devcouncil_read_file", `{"path":"shared.txt"}`)
		default:
			lastTool := req.Messages[len(req.Messages)-1]
			payload := marshalBlocks(lastTool.Content)
			if !strings.Contains(payload, "alpha isolated content") {
				return nil, fmt.Errorf("alpha read_file saw %s, want alpha isolated content", payload)
			}
			resp = endTurn("alpha wrote and verified shared.txt in isolated worktree")
		}

	case strings.HasPrefix(prompt, "BETA:"):
		switch step {
		case 1:
			// Read before overwriting: write_file refuses an existing file
			// the session has not read (manvi/devcouncil/inspect.go).
			resp = wantToolCall("devcouncil_read_file", `{"path":"shared.txt"}`)
		case 3:
			resp = wantToolCall("devcouncil_write_file", `{"path":"shared.txt","content":"beta isolated content\n"}`)
		case 5:
			resp = wantToolCall("devcouncil_read_file", `{"path":"shared.txt"}`)
		default:
			lastTool := req.Messages[len(req.Messages)-1]
			payload := marshalBlocks(lastTool.Content)
			if !strings.Contains(payload, "beta isolated content") {
				return nil, fmt.Errorf("beta read_file saw %s, want beta isolated content", payload)
			}
			resp = endTurn("beta wrote and verified shared.txt in isolated worktree")
		}

	case strings.HasPrefix(prompt, "READER:"):
		if step == 1 {
			resp = wantToolCall("devcouncil_read_file", `{"path":"shared.txt"}`)
		} else {
			lastTool := req.Messages[len(req.Messages)-1]
			payload := marshalBlocks(lastTool.Content)
			if !strings.Contains(payload, "parent baseline content") {
				return nil, fmt.Errorf("reader saw %s, want parent baseline content", payload)
			}
			resp = endTurn("reader verified parent baseline without mutating")
		}

	default:
		resp = endTurn("done")
	}

	resp.Usage = llm.Usage{InputTokens: 20, OutputTokens: 10}
	return &scriptedStream{resp: resp}, nil
}

func marshalBlocks(blocks []llm.ContentBlock) string {
	b, _ := json.Marshal(blocks)
	return string(b)
}

func initTestRepoForSubagents(t *testing.T) string {
	t.Helper()
	raw := t.TempDir()
	repo, err := filepath.EvalSymlinks(raw)
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // G204: literal git; args are this test's own fixture commands
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".devcouncil/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("parent baseline content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "baseline")
	return repo
}

func TestParallelWorktreeSubagentsMutateSameFileWithoutTouchingParentCheckout(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_POLICY_FILE_MODE", "advisory")

	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(flagReg)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}

	provider := &isolatedWorktreeProvider{}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "worker-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "You are an isolated worker.",
		meter:        &subAgentMeter{},
	})

	args, err := json.Marshal(map[string]any{
		"tasks": []map[string]any{
			{"label": "alpha", "prompt": "ALPHA: update shared.txt", "workspace": "worktree"},
			{"label": "beta", "prompt": "BETA: update shared.txt", "workspace": "worktree"},
			{"label": "reader", "prompt": "READER: inspect shared.txt", "workspace": "worktree", "read_only": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res := pipeline.Run(context.Background(), tools.Call{
		ID:        "fanout-1",
		Name:      "devcouncil_spawn_subagents",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("devcouncil_spawn_subagents failed: %s", res.Text)
	}
	if len(res.Wrote) != 0 {
		t.Fatalf("parent res.Wrote = %v, want empty because all mutations stayed in isolated child worktrees", res.Wrote)
	}

	// Parent checkout's shared.txt must be completely untouched.
	parentBytes, err := os.ReadFile(filepath.Clean(filepath.Join(repo, "shared.txt")))
	if err != nil {
		t.Fatal(err)
	}
	if string(parentBytes) != "parent baseline content\n" {
		t.Fatalf("parent shared.txt was clobbered: %q", string(parentBytes))
	}

	var payload struct {
		Clean   bool             `json:"clean"`
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
		t.Fatalf("unmarshal spawn result: %v\n%s", err, res.Text)
	}
	if !payload.Clean || len(payload.Results) != 3 {
		t.Fatalf("unexpected fanout payload: %+v", payload)
	}

	coord := &devcouncil.GitWorktreeCoordinator{Root: repo}
	byLabel := map[string]map[string]any{}
	for _, r := range payload.Results {
		lbl, _ := r["label"].(string)
		byLabel[lbl] = r
	}

	for _, tc := range []struct {
		label string
		want  string
	}{
		{"alpha", "alpha isolated content\n"},
		{"beta", "beta isolated content\n"},
	} {
		out := byLabel[tc.label]
		if out == nil {
			t.Fatalf("missing child %s in %+v", tc.label, payload.Results)
		}
		wtPath, _ := out["worktree_path"].(string)
		retained, _ := out["worktree_retained"].(bool)
		t.Cleanup(func() {
			if wtPath != "" {
				_, _ = coord.ReleaseWorktree(context.Background(), &devcouncil.WorkspaceLease{
					Path:         wtPath,
					ContainerDir: filepath.Dir(wtPath),
				}, false)
			}
		})
		if !retained || wtPath == "" || wtPath == repo {
			t.Fatalf("%s: retained=%v worktree_path=%q", tc.label, retained, wtPath)
		}
		gotBytes, err := os.ReadFile(filepath.Clean(filepath.Join(wtPath, "shared.txt")))
		if err != nil {
			t.Fatalf("%s worktree shared.txt missing: %v", tc.label, err)
		}
		if string(gotBytes) != tc.want {
			t.Fatalf("%s worktree shared.txt = %q, want %q", tc.label, string(gotBytes), tc.want)
		}
		wtWrote, _ := out["worktree_wrote"].([]any)
		if len(wtWrote) != 1 || wtWrote[0] != "shared.txt" {
			t.Fatalf("%s worktree_wrote = %v, want [shared.txt]", tc.label, wtWrote)
		}
		if _, leaked := out["wrote"]; leaked {
			t.Fatalf("%s leaked parent 'wrote' field on isolated worktree outcome: %+v", tc.label, out)
		}
	}

	readerOut := byLabel["reader"]
	if readerOut == nil {
		t.Fatalf("missing reader result: %+v", payload.Results)
	}
	readerWT, _ := readerOut["worktree_path"].(string)
	readerRetained, _ := readerOut["worktree_retained"].(bool)
	if readerRetained {
		t.Fatalf("clean reader worktree was retained: %+v", readerOut)
	}
	if readerWT == "" {
		t.Fatalf("reader did not report worktree_path: %+v", readerOut)
	}
	if _, err := os.Stat(readerWT); !os.IsNotExist(err) {
		t.Fatalf("clean reader worktree %s still exists on disk after release: %v", readerWT, err)
	}
}

type worktreeContainmentProvider struct {
	mu       sync.Mutex
	calls    [][2]string
	failStep int
	offered  map[string]bool
	results  []string
}

func (p *worktreeContainmentProvider) Name() string { return "worktree-containment-test" }

func (p *worktreeContainmentProvider) Capability(model string) (llm.Capability, bool) {
	if model != "worker-model" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          p.Name(),
		Model:             model,
		ContextWindow:     32768,
		MaxOutputTokens:   4096,
		SupportsTools:     true,
		SupportsStreaming: false,
	}, true
}

func (p *worktreeContainmentProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.offered == nil {
		p.offered = map[string]bool{}
	}
	for _, s := range req.Tools {
		p.offered[s.Name] = true
	}
	turn := len(req.Messages) / 2
	if turn > 0 {
		p.results = append(p.results, marshalBlocks(req.Messages[len(req.Messages)-1].Content))
	}
	if p.failStep > 0 && turn == p.failStep {
		return nil, fmt.Errorf("simulated mid-turn provider failure at step %d", turn)
	}
	if turn < len(p.calls) {
		resp := wantToolCall(p.calls[turn][0], p.calls[turn][1])
		resp.Usage = llm.Usage{InputTokens: 20, OutputTokens: 10}
		return &scriptedStream{resp: resp}, nil
	}
	resp := endTurn("completed containment check")
	resp.Usage = llm.Usage{InputTokens: 20, OutputTokens: 10}
	return &scriptedStream{resp: resp}, nil
}

func TestWorktreeSubagentDisablesArtifactsAndMCP(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	t.Setenv("MANVI_PROJECT_ROOT", repo)
	t.Setenv("MANVI_POLICY_FILE_MODE", "advisory")

	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(flagReg)
	if err != nil {
		t.Fatal(err)
	}
	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}

	provider := &worktreeContainmentProvider{
		calls: [][2]string{
			{"devcouncil_create_artifact", `{"name":"leak.md","content":"should not land","metadata":{"summary":"test"}}`},
			{"mcp_call_tool", `{"server_name":"demo","tool_name":"ping","arguments":{}}`},
		},
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "worker-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "You are an isolated worker.",
		meter:        &subAgentMeter{},
	})

	args, err := json.Marshal(map[string]any{
		"tasks": []map[string]any{
			{"label": "probe", "prompt": "try artifact and mcp", "workspace": "worktree"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res := pipeline.Run(context.Background(), tools.Call{
		ID:        "fanout-disabled",
		Name:      "devcouncil_spawn_subagents",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("devcouncil_spawn_subagents failed: %s", res.Text)
	}

	provider.mu.Lock()
	results := append([]string(nil), provider.results...)
	provider.mu.Unlock()
	if len(results) < 2 {
		t.Fatalf("expected 2 tool results, got %d: %v", len(results), results)
	}
	if !strings.Contains(results[0], "disabled in isolated worktrees") {
		t.Fatalf("devcouncil_create_artifact result did not report worktree disabled error: %s", results[0])
	}
	if !strings.Contains(results[1], "disabled in isolated worktrees") {
		t.Fatalf("mcp_call_tool result did not report worktree disabled error: %s", results[1])
	}

	// Zero writes to the parent checkout's artifact directory.
	if _, err := os.Stat(filepath.Join(repo, ".devcouncil", "artifacts", "leak.md")); !os.IsNotExist(err) {
		t.Fatalf("artifact leaked into parent checkout: stat err = %v", err)
	}
}

func TestWorktreeSubagentDoesNotInheritParentLoadSkill(t *testing.T) {
	repo := initTestRepoForSubagents(t)
	// Place an untracked skill in the parent checkout so the parent registers
	// devcouncil_load_skill, while a freshly checked-out worktree at HEAD has
	// no skills at all.
	skillDir := filepath.Join(repo, ".agents", "skills", "parent-only")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillBody := "---\nname: parent-only\ndescription: parent skill\n---\n# Parent Skill\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBody), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MANVI_PROJECT_ROOT", repo)
	flagReg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeTools(flagReg)
	if err != nil {
		t.Fatal(err)
	}

	// Sanity check: parent registry DOES offer devcouncil_load_skill.
	parentHasSkill := false
	for _, s := range pipeline.Schemas() {
		if s.Name == "devcouncil_load_skill" {
			parentHasSkill = true
			break
		}
	}
	if !parentHasSkill {
		t.Fatal("expected parent registry to offer devcouncil_load_skill")
	}

	runner, _ := harnessFor(pipeline)
	if runner == nil {
		t.Fatal("nativeTools did not attach subAgentRunner")
	}
	provider := &worktreeContainmentProvider{
		calls: [][2]string{
			{"devcouncil_load_skill", `{"name":"parent-only"}`},
		},
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "worker-model",
		registry:     pipeline,
		native:       native,
		systemPrompt: "You are an isolated worker.",
		meter:        &subAgentMeter{},
	})

	args, err := json.Marshal(map[string]any{
		"tasks": []map[string]any{
			{"label": "noskill", "prompt": "inspect skills", "workspace": "worktree", "read_only": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res := pipeline.Run(context.Background(), tools.Call{
		ID:        "fanout-noskill",
		Name:      "devcouncil_spawn_subagents",
		Arguments: args,
	})
	if res.IsError {
		t.Fatalf("devcouncil_spawn_subagents failed: %s", res.Text)
	}

	provider.mu.Lock()
	offered := provider.offered["devcouncil_load_skill"]
	results := append([]string(nil), provider.results...)
	provider.mu.Unlock()

	if offered {
		t.Fatal("devcouncil_load_skill leaked into worktree child with no skills")
	}
	if len(results) == 0 || !strings.Contains(results[0], "was not offered") {
		t.Fatalf("calling devcouncil_load_skill in skill-less worktree should be refused as not offered, got: %v", results)
	}
}

func TestWorktreeSubagentMergesGateDenialsIntoParentOnExitAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failStep int
	}{
		{name: "child_finishes_after_denial", failStep: 0},
		{name: "child_fails_mid_turn_after_denial", failStep: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initTestRepoForSubagents(t)
			t.Setenv("MANVI_PROJECT_ROOT", repo)
			t.Setenv("MANVI_HARNESS_POSTURE", flags.PostureStrict)

			flagReg, err := flags.NewHarnessRegistry("")
			if err != nil {
				t.Fatal(err)
			}
			native, pipeline, err := nativeTools(flagReg)
			if err != nil {
				t.Fatal(err)
			}
			parentGate := native.Gate()
			if !parentGate.Report().Strict() {
				t.Fatalf("parentGate should start strict, got %+v", parentGate.Report())
			}

			runner, _ := harnessFor(pipeline)
			if runner == nil {
				t.Fatal("nativeTools did not attach subAgentRunner")
			}
			provider := &worktreeContainmentProvider{
				calls: [][2]string{
					// Writing .env is a hard policy denial even without a task lease.
					{"devcouncil_write_file", `{"path":".env","content":"SECRET=1\n"}`},
				},
				failStep: tc.failStep,
			}
			models := llm.NewRegistry()
			if err := models.Register(provider); err != nil {
				t.Fatal(err)
			}
			runner.attach(subAgentConfig{
				provider:     provider,
				models:       models,
				model:        "worker-model",
				registry:     pipeline,
				native:       native,
				systemPrompt: "You are an isolated worker.",
				meter:        &subAgentMeter{},
			})

			args, err := json.Marshal(map[string]any{
				"tasks": []map[string]any{
					{"label": "denied-worker", "prompt": "try restricted write", "workspace": "worktree"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			_ = pipeline.Run(context.Background(), tools.Call{
				ID:        llm.CallID("fanout-gate-" + tc.name),
				Name:      "devcouncil_spawn_subagents",
				Arguments: args,
			})

			rep := parentGate.Report()
			if rep.Denied == 0 {
				t.Fatalf("parentGate.Report().Denied = 0 after worktree child denial, want > 0: %+v", rep)
			}
			if rep.Strict() {
				t.Fatalf("parentGate.Report().Strict() = true after worktree child denial, want false: %+v", rep)
			}
		})
	}
}
