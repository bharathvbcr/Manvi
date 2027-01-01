//go:build research_task_router

package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type benchRoutingProvider struct {
	name           string
	supportsEffort bool
	mu             sync.Mutex
	seen           []llm.Request
	respond        func(req llm.Request, callIdx int) llm.Response
}

func (p *benchRoutingProvider) Name() string {
	if p.name != "" {
		return p.name
	}
	return "local"
}

func (p *benchRoutingProvider) Capability(model string) (llm.Capability, bool) {
	switch model {
	case "lite-model", "heavy-model", "main-model", "qwen-7b-lite", "qwen-32b-heavy":
		cap := llm.Capability{
			Provider:          p.Name(),
			Model:             model,
			ContextWindow:     32768,
			MaxOutputTokens:   4096,
			SupportsTools:     true,
			SupportsStreaming: true,
		}
		if p.supportsEffort {
			cap.SupportsReasoning = true
			cap.EffortLevels = []string{"none", "low", "medium", "high"}
		}
		return cap, true
	default:
		return llm.Capability{}, false
	}
}

func (p *benchRoutingProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.seen = append(p.seen, req)
	idx := len(p.seen)
	p.mu.Unlock()
	resp := p.respond(req, idx)
	return &benchStaticStream{resp: resp}, nil
}

func (p *benchRoutingProvider) requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.seen...)
}

type benchStaticStream struct {
	resp llm.Response
}

func (s *benchStaticStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *benchStaticStream) Close() error                    { return nil }
func (s *benchStaticStream) Response() (llm.Response, error) { return s.resp, nil }

func findRealBenchDevMapBin(t *testing.T) string {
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
		filepath.Join("..", "..", "..", "..", "DevCouncil", "rust", "target", "debug", "devmap"),
		filepath.Join("..", "..", "..", "..", "DevCouncil", "rust", "target", "release", "devmap"),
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

func initBenchIndexedRepo(t *testing.T, devmapBin string) string {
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
		"go.mod": "module example.com/benchrouter\n\ngo 1.22\n",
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
	gitRun := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Manvi Bench",
			"GIT_AUTHOR_EMAIL=bench@manvi.local",
			"GIT_COMMITTER_NAME=Manvi Bench",
			"GIT_COMMITTER_EMAIL=bench@manvi.local",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	gitRun("init", "-b", "main")
	gitRun("add", ".")
	gitRun("commit", "-m", "initial")

	cmd := exec.Command(devmapBin, "--root", repo, "build")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("devmap build: %v\n%s", err, string(out))
	}
	return repo
}

func TestTaskRouterTierProfileDistinctNonAnthropicProviders(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")
	role := agents.Definition{
		Name:             "builder",
		EnableWriteTools: true,
		Tier:             agents.TierHeavy,
	}

	for _, provName := range []string{"local", "openai", "gemini", "openrouter"} {
		t.Run(provName, func(t *testing.T) {
			p := &benchRoutingProvider{name: provName}
			profile := taskRouterTierProfile(p, "heavy-model", "lite-model", "heavy-model")
			if profile[agents.TierLite].Model != "lite-model" {
				t.Fatalf("provider %s TierLite = %+v, want lite-model", provName, profile[agents.TierLite])
			}
			if profile[agents.TierHeavy].Model != "heavy-model" {
				t.Fatalf("provider %s TierHeavy = %+v, want heavy-model", provName, profile[agents.TierHeavy])
			}
			if profile[agents.TierLite].Same(profile[agents.TierHeavy]) {
				t.Fatalf("provider %s collapsed TierLite and TierHeavy to same spec", provName)
			}
			next, ok := agents.NextEscalationTier(profile, agents.TierLite, role)
			if !ok || next != agents.TierHeavy {
				t.Fatalf("provider %s NextEscalationTier(TierLite) = (%s, %v), want (heavy, true)", provName, next, ok)
			}
		})
	}
}

func TestBenchTaskRouterEndToEndDynamicTierAndEscalation(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")
	devmapBin := findRealBenchDevMapBin(t)
	root := initBenchIndexedRepo(t, devmapBin)

	t.Run("low-blast dispatches to TierLite at low effort and climbs effort once on refusal", func(t *testing.T) {
		flagsReg, err := harnessrun.BuildFlagRegistry(nil)
		if err != nil {
			t.Fatal(err)
		}
		meter := &SubAgentMeter{}
		runner := newMeteredSubAgentRunner(meter, nil)
		pipeline, err := harnessrun.BuildPipeline(context.Background(), harnessrun.PipelineConfig{
			Flags:           flagsReg,
			Root:            root,
			DevMapBin:       devmapBin,
			ExecContainment: devcouncil.ContainmentOff,
			SubAgent:        runner,
		})
		if err != nil {
			t.Fatalf("BuildPipeline: %v", err)
		}
		defer pipeline.Close()

		provider := &benchRoutingProvider{
			name:           "local",
			supportsEffort: true,
			respond: func(req llm.Request, callIdx int) llm.Response {
				if callIdx <= 2 {
					return llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}},
						StopReason: llm.StopEndTurn,
						Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
					}
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "fixed"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 20},
				}
			},
		}
		models := llm.NewRegistry()
		if err := models.Register(provider); err != nil {
			t.Fatal(err)
		}
		tiers := taskRouterTierProfile(provider, "heavy-model", "lite-model", "heavy-model")
		runner.attach(benchSubAgentConfig{
			provider:      provider,
			models:        models,
			model:         "heavy-model",
			effort:        "high",
			effortCeiling: "high",
			tiers:         tiers,
			repoPath:      root,
			native:        pipeline.Native,
			tools:         pipeline.Tools,
		})

		args, _ := json.Marshal(map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "mech-fix", "prompt": "fix helper in pkg/leaf.go:3"},
			},
		})
		res := pipeline.Tools.Run(context.Background(), tools.Call{
			ID:        "call-1",
			Name:      "devcouncil_invoke_subagent",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("devcouncil_invoke_subagent failed: %s", res.Text)
		}

		reqs := provider.requests()
		if len(reqs) != 3 {
			t.Fatalf("expected 3 LLM calls (initial + empty bounce + 1 escalation), got %d", len(reqs))
		}
		if reqs[0].Model != "lite-model" || reqs[0].Effort != "low" {
			t.Fatalf("first call = (%s, %s), want (lite-model, low)", reqs[0].Model, reqs[0].Effort)
		}
		if reqs[2].Model != "lite-model" || reqs[2].Effort != "medium" {
			t.Fatalf("escalated call = (%s, %s), want (lite-model, medium)", reqs[2].Model, reqs[2].Effort)
		}
	})

	t.Run("local provider with distinct lite/heavy models escalates via NextEscalationTier on refusal", func(t *testing.T) {
		flagsReg, err := harnessrun.BuildFlagRegistry(nil)
		if err != nil {
			t.Fatal(err)
		}
		meter := &SubAgentMeter{}
		runner := newMeteredSubAgentRunner(meter, nil)
		pipeline, err := harnessrun.BuildPipeline(context.Background(), harnessrun.PipelineConfig{
			Flags:           flagsReg,
			Root:            root,
			DevMapBin:       devmapBin,
			ExecContainment: devcouncil.ContainmentOff,
			SubAgent:        runner,
		})
		if err != nil {
			t.Fatalf("BuildPipeline: %v", err)
		}
		defer pipeline.Close()

		// Non-reasoning local models have no effort ladder, so refusal escalates
		// directly across tiers via agents.NextEscalationTier(TierLite -> TierHeavy).
		provider := &benchRoutingProvider{
			name:           "local",
			supportsEffort: false,
			respond: func(req llm.Request, callIdx int) llm.Response {
				if req.Model == "qwen-7b-lite" {
					return llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}},
						StopReason: llm.StopEndTurn,
						Usage:      llm.Usage{InputTokens: 80, OutputTokens: 5},
					}
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "fixed by heavy"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 160, OutputTokens: 30},
				}
			},
		}
		models := llm.NewRegistry()
		if err := models.Register(provider); err != nil {
			t.Fatal(err)
		}
		tiers := taskRouterTierProfile(provider, "qwen-32b-heavy", "qwen-7b-lite", "qwen-32b-heavy")
		runner.attach(benchSubAgentConfig{
			provider: provider,
			models:   models,
			model:    "qwen-32b-heavy",
			tiers:    tiers,
			repoPath: root,
			native:   pipeline.Native,
			tools:    pipeline.Tools,
		})

		args, _ := json.Marshal(map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "local-escalate", "prompt": "fix helper in pkg/leaf.go:3"},
			},
		})
		res := pipeline.Tools.Run(context.Background(), tools.Call{
			ID:        "call-local-esc",
			Name:      "devcouncil_invoke_subagent",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("devcouncil_invoke_subagent failed: %s", res.Text)
		}

		reqs := provider.requests()
		if len(reqs) < 2 {
			t.Fatalf("expected at least 2 LLM calls (lite refusal -> heavy escalation), got %d", len(reqs))
		}
		if reqs[0].Model != "qwen-7b-lite" {
			t.Fatalf("first call model = %q, want qwen-7b-lite", reqs[0].Model)
		}
		if last := reqs[len(reqs)-1].Model; last != "qwen-32b-heavy" {
			t.Fatalf("escalated call model = %q, want qwen-32b-heavy", last)
		}
	})

	t.Run("high-blast dispatches to TierHeavy with selective N=2 fanout", func(t *testing.T) {
		flagsReg, err := harnessrun.BuildFlagRegistry(nil)
		if err != nil {
			t.Fatal(err)
		}
		meter := &SubAgentMeter{}
		runner := newMeteredSubAgentRunner(meter, nil)
		pipeline, err := harnessrun.BuildPipeline(context.Background(), harnessrun.PipelineConfig{
			Flags:           flagsReg,
			Root:            root,
			DevMapBin:       devmapBin,
			ExecContainment: devcouncil.ContainmentOff,
			SubAgent:        runner,
		})
		if err != nil {
			t.Fatalf("BuildPipeline: %v", err)
		}
		defer pipeline.Close()

		provider := &benchRoutingProvider{
			name:           "local",
			supportsEffort: true,
			respond: func(_ llm.Request, _ int) llm.Response {
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "refactored"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 200, OutputTokens: 40},
				}
			},
		}
		models := llm.NewRegistry()
		if err := models.Register(provider); err != nil {
			t.Fatal(err)
		}
		tiers := taskRouterTierProfile(provider, "heavy-model", "lite-model", "heavy-model")
		runner.attach(benchSubAgentConfig{
			provider:      provider,
			models:        models,
			model:         "heavy-model",
			effort:        "high",
			effortCeiling: "high",
			tiers:         tiers,
			repoPath:      root,
			native:        pipeline.Native,
			tools:         pipeline.Tools,
		})

		args, _ := json.Marshal(map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "high-blast-edit", "prompt": "refactor pkg/core.go:3"},
			},
		})
		res := pipeline.Tools.Run(context.Background(), tools.Call{
			ID:        "call-2",
			Name:      "devcouncil_invoke_subagent",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("devcouncil_invoke_subagent failed: %s", res.Text)
		}
		reqs := provider.requests()
		if len(reqs) != 2 {
			t.Fatalf("high-blast with verifier/gate expected 2 selective fanout calls on (heavy-model, high), got %d", len(reqs))
		}
		for i, req := range reqs {
			if req.Model != "heavy-model" || req.Effort != "high" {
				t.Fatalf("high-blast candidate %d = (%s, %s), want (heavy-model, high)", i+1, req.Model, req.Effort)
			}
		}
	})
}
