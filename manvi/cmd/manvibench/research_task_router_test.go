//go:build research_task_router

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type benchRoutingProvider struct {
	mu      sync.Mutex
	seen    []llm.Request
	respond func(req llm.Request, callIdx int) llm.Response
}

func (p *benchRoutingProvider) Name() string { return "local" }

func (p *benchRoutingProvider) Capability(model string) (llm.Capability, bool) {
	switch model {
	case "lite-model", "heavy-model", "main-model":
		return llm.Capability{
			Provider:          "local",
			Model:             model,
			ContextWindow:     32768,
			MaxOutputTokens:   4096,
			SupportsTools:     true,
			SupportsStreaming: true,
			SupportsReasoning: true,
			EffortLevels:      []string{"none", "low", "medium", "high"},
		}, true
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

func writeRealBlastDevMapBin(t *testing.T, dir, blastJSON string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell devmap stub requires unix")
	}
	blastPath := filepath.Join(dir, "blast.json")
	if err := os.WriteFile(blastPath, []byte(blastJSON), 0o600); err != nil {
		t.Fatalf("write blast json: %v", err)
	}
	statusJSON := fmt.Sprintf(`{"host_contract_version":%d,"schema_version":19,"expected_schema_version":19,"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db","generation_id":4,"is_fresh":true}`, devmap.HostContractVersion)
	statusPath := filepath.Join(dir, "status.json")
	if err := os.WriteFile(statusPath, []byte(statusJSON), 0o600); err != nil {
		t.Fatalf("write status json: %v", err)
	}
	script := `#!/bin/sh
set -eu
case " $* " in
  *" build "*)
    mkdir -p .devmap
    printf '{"indexed":true}\n' > .devmap/index.json
    printf '{"ok":true,"command":"build"}\n'
    ;;
  *" status "*)
    cat "` + statusPath + `"
    ;;
  *" blast "*)
    cat "` + blastPath + `"
    ;;
  *)
    printf '{"ok":true,"command":"%s"}\n' "${1:-}"
    ;;
esac
`
	return writeShFake(t, filepath.Join(dir, "devmap"), script)
}

func TestBenchTaskRouterEndToEndDynamicTierAndEscalation(t *testing.T) {
	t.Setenv(agents.ResearchTaskRouterEnv, "1")

	lowBlastJSON := `{"change":"HEAD~1..HEAD","complete":true,"changed_files":[{"path":"a.go","status":{"kind":"modified"}}],"seeds":[],"impacted":[{"distance":1,"file_path":"a.go","qualified_name":"pkg.Fn","confidence":1.0}],"tests":[{"path":"a_test.go","distance":1}],"unattributed":[],"unavailable":[],"repository":{"root":"/tmp/repo"}}`
	highBlastJSON := `{"change":"HEAD~1..HEAD","complete":true,"changed_files":[{"path":"core.go","status":{"kind":"modified"}}],"seeds":[],"impacted":[{"distance":1,"file_path":"f1.go","qualified_name":"pkg.F1","confidence":1.0},{"distance":2,"file_path":"f2.go","qualified_name":"pkg.F2","confidence":1.0},{"distance":3,"file_path":"f3.go","qualified_name":"pkg.F3","confidence":1.0},{"distance":3,"file_path":"f4.go","qualified_name":"pkg.F4","confidence":1.0},{"distance":3,"file_path":"f5.go","qualified_name":"pkg.F5","confidence":1.0}],"tests":[{"path":"core_test.go","distance":1}],"unattributed":[],"unavailable":[],"repository":{"root":"/tmp/repo"}}`

	t.Run("low-blast dispatches to TierLite at low effort and climbs effort once on refusal", func(t *testing.T) {
		root := t.TempDir()
		flagsReg, err := harnessrun.BuildFlagRegistry(nil)
		if err != nil {
			t.Fatal(err)
		}
		devmapBin := writeRealBlastDevMapBin(t, t.TempDir(), lowBlastJSON)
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
			respond: func(req llm.Request, callIdx int) llm.Response {
				if callIdx <= 2 {
					// Initial + bounded empty-reply bounce triggers progress refusal -> coordinated effort climb.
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
		runner.attach(benchSubAgentConfig{
			provider:      provider,
			models:        models,
			model:         "heavy-model",
			effort:        "high",
			effortCeiling: "high",
			tiers: agents.TierProfile{
				agents.TierLite:  {Model: "lite-model", Effort: "high"},
				agents.TierHeavy: {Model: "heavy-model", Effort: "high"},
				agents.TierMain:  {Model: "main-model", Effort: "high"},
			},
			repoPath: root,
			native:   pipeline.Native,
			tools:    pipeline.Tools,
		})

		args, _ := json.Marshal(map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "mech-fix", "prompt": "fix helper"},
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

	t.Run("high-blast dispatches to TierHeavy directly", func(t *testing.T) {
		root := t.TempDir()
		flagsReg, err := harnessrun.BuildFlagRegistry(nil)
		if err != nil {
			t.Fatal(err)
		}
		devmapBin := writeRealBlastDevMapBin(t, t.TempDir(), highBlastJSON)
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
		runner.attach(benchSubAgentConfig{
			provider:      provider,
			models:        models,
			model:         "heavy-model",
			effort:        "high",
			effortCeiling: "high",
			tiers: agents.TierProfile{
				agents.TierLite:  {Model: "lite-model", Effort: "high"},
				agents.TierHeavy: {Model: "heavy-model", Effort: "high"},
			},
			repoPath: root,
			native:   pipeline.Native,
			tools:    pipeline.Tools,
		})

		args, _ := json.Marshal(map[string]any{
			"subagents": []map[string]any{
				{"type_name": "builder", "role": "high-blast-edit", "prompt": "refactor core"},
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
		if len(reqs) != 1 || reqs[0].Model != "heavy-model" || reqs[0].Effort != "high" {
			t.Fatalf("high-blast call = %+v, want single call on (heavy-model, high)", reqs)
		}
	})
}
