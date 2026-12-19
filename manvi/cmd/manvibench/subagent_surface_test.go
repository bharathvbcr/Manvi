package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type benchScriptedProvider struct {
	name   string
	serves []string
	script []llm.Response
	seen   []llm.Request
	turn   int
}

func (p *benchScriptedProvider) Name() string { return p.name }

func (p *benchScriptedProvider) Capability(model string) (llm.Capability, bool) {
	for _, m := range p.serves {
		if m == model {
			return llm.Capability{
				Provider:          p.name,
				Model:             model,
				ContextWindow:     32768,
				MaxOutputTokens:   4096,
				SupportsTools:     true,
				SupportsStreaming: true,
			}, true
		}
	}
	return llm.Capability{}, false
}

func (p *benchScriptedProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.seen = append(p.seen, req)
	resp := p.script[len(p.script)-1]
	if p.turn < len(p.script) {
		resp = p.script[p.turn]
	}
	p.turn++
	return &benchScriptedStream{resp: resp}, nil
}

type benchScriptedStream struct{ resp llm.Response }

func (s *benchScriptedStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *benchScriptedStream) Close() error                    { return nil }
func (s *benchScriptedStream) Response() (llm.Response, error) { return s.resp, nil }

func benchEndTurn(text string) llm.Response {
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: text}},
		},
		StopReason: llm.StopEndTurn,
	}
}

func benchWantToolCall(name, args string) llm.Response {
	return llm.Response{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.ToolCallBlock{
				ID: "call-1", Name: name, Arguments: json.RawMessage(args),
			}},
		},
		StopReason: llm.StopToolUse,
	}
}

func benchOfferedTools(t *testing.T, p *benchScriptedProvider) map[string]bool {
	t.Helper()
	if len(p.seen) == 0 {
		t.Fatal("the provider was never called; the child never ran")
	}
	out := map[string]bool{}
	for _, s := range p.seen[0].Tools {
		out[s.Name] = true
	}
	return out
}

func benchToolResultText(t *testing.T, p *benchScriptedProvider) string {
	t.Helper()
	if len(p.seen) < 2 {
		t.Fatalf("the child made %d request(s); it never received a tool result", len(p.seen))
	}
	var found []string
	for _, msg := range p.seen[len(p.seen)-1].Messages {
		for _, block := range msg.Content {
			result, ok := block.(llm.ToolResultBlock)
			if !ok {
				continue
			}
			for _, nested := range result.Content {
				if text, ok := nested.(llm.TextBlock); ok {
					found = append(found, text.Text)
				}
			}
		}
	}
	if len(found) == 0 {
		t.Fatal("no tool result reached the child's follow-up request")
	}
	return strings.Join(found, "\n")
}

func benchRunnerOver(t *testing.T, reg *tools.Registry, p *benchScriptedProvider) *meteredSubAgentRunner {
	t.Helper()
	models := llm.NewRegistry()
	if err := models.Register(p); err != nil {
		t.Fatalf("registering provider: %v", err)
	}
	r := newMeteredSubAgentRunner(&SubAgentMeter{}, nil)
	r.attach(benchSubAgentConfig{
		provider:     p,
		models:       models,
		model:        p.serves[0],
		systemPrompt: "BENCH PARENT PROMPT",
		tools:        reg,
	})
	return r
}

func benchSurfaceRegistry(t *testing.T) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry(bus.New())
	for _, spec := range []struct {
		name     string
		group    string
		readOnly bool
	}{
		{"fake_read", tools.GroupCore, true},
		{"fake_write", tools.GroupCore, false},
		{"fake_mcp_read", tools.GroupMCP, true},
		{"fake_mcp_call", tools.GroupMCP, false},
		{"fake_nav", tools.GroupNav, true},
		{"devcouncil_spawn_subagents", tools.GroupSubagent, false},
		{"devcouncil_invoke_subagent", tools.GroupSubagent, false},
	} {
		if err := reg.Register(tools.Tool{
			Schema:   llm.ToolSchema{Name: spec.name, Description: spec.name, InputSchema: json.RawMessage(`{"type":"object"}`)},
			Group:    spec.group,
			ReadOnly: spec.readOnly,
			Handler: func(ctx context.Context, call tools.Call) tools.Result {
				return tools.Result{Text: "ran " + spec.name}
			},
		}); err != nil {
			t.Fatalf("registering %s: %v", spec.name, err)
		}
	}
	return reg
}

func TestBenchSubAgentSurfaceForbidsMCPTools(t *testing.T) {
	p := &benchScriptedProvider{
		name: "p", serves: []string{"m"},
		script: []llm.Response{
			benchWantToolCall("fake_mcp_call", `{}`),
			benchEndTurn("done"),
		},
	}
	r := benchRunnerOver(t, benchSurfaceRegistry(t), p)

	if _, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:  "critic",
		Prompt: "review it",
		Surface: agents.Definition{
			Name:             "critic",
			EnableMCPTools:   false,
			EnableWriteTools: true,
		}.Surface(),
	}); err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}

	offered := benchOfferedTools(t, p)
	for _, mcpTool := range []string{"fake_mcp_read", "fake_mcp_call"} {
		if offered[mcpTool] {
			t.Errorf("role with enable_mcp_tools:false was offered %s", mcpTool)
		}
	}
	if !offered["fake_read"] || !offered["fake_write"] || !offered["fake_nav"] {
		t.Errorf("denying MCP removed unrelated tools: %v", offered)
	}
	if got := benchToolResultText(t, p); !strings.Contains(got, "was not offered") {
		t.Errorf("MCP-denied child executed fake_mcp_call by name: %q", got)
	}
}

func TestBenchSubAgentSurfaceEnforcesAllowedToolsAndFloor(t *testing.T) {
	p := &benchScriptedProvider{
		name: "p", serves: []string{"m"},
		script: []llm.Response{
			benchWantToolCall("devcouncil_spawn_subagents", `{}`),
			benchEndTurn("done"),
		},
	}
	r := benchRunnerOver(t, benchSurfaceRegistry(t), p)

	if _, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:    "narrow-planner",
		Prompt:   "plan it",
		ReadOnly: true,
		Surface: agents.Definition{
			Name:            "narrow-planner",
			EnableMCPTools:  true,
			AllowedTools:    []string{"fake_read", "fake_write", "devcouncil_spawn_subagents", "devcouncil_invoke_subagent"},
			WriteExceptions: []string{"fake_write"},
		}.Surface(),
	}); err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}

	offered := benchOfferedTools(t, p)
	if !offered["fake_read"] || !offered["fake_write"] {
		t.Errorf("expected fake_read and permitted write exception fake_write to be offered: %v", offered)
	}
	for _, denied := range []string{"fake_nav", "fake_mcp_read", "fake_mcp_call", "devcouncil_spawn_subagents", "devcouncil_invoke_subagent"} {
		if offered[denied] {
			t.Errorf("tool %s should not be offered to constrained child: %v", denied, offered)
		}
	}
	if got := benchToolResultText(t, p); !strings.Contains(got, "was not offered") {
		t.Errorf("child executed subagent dispatch tool by name: %q", got)
	}
}

func TestBenchSubAgentSurfaceRejectsStrandedPrerequisites(t *testing.T) {
	reg := tools.NewRegistry(bus.New())
	handler := func(ctx context.Context, call tools.Call) tools.Result { return tools.Result{Text: "ok"} }
	if err := reg.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "needs_lease", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Group:    tools.GroupTask,
		ReadOnly: true,
		Handler:  handler,
		Requires: []string{"takes_lease"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "takes_lease", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Group:   tools.GroupTask,
		Handler: handler,
	}); err != nil {
		t.Fatal(err)
	}

	p := &benchScriptedProvider{name: "p", serves: []string{"m"}, script: []llm.Response{benchEndTurn("done")}}
	r := benchRunnerOver(t, reg, p)

	_, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:  "stranded",
		Prompt: "verify it",
		Surface: agents.Definition{
			Name:             "stranded",
			EnableWriteTools: true,
			AllowedTools:     []string{"needs_lease"},
		}.Surface(),
	})
	if err == nil {
		t.Fatal("expected error when allowlist strands a prerequisite tool, got nil")
	}
	for _, want := range []string{"stranded", "needs_lease", "takes_lease"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err.Error(), want)
		}
	}
	if len(p.seen) != 0 {
		t.Errorf("child turn loop ran despite stranded prerequisite: %d request(s)", len(p.seen))
	}

	// Pre-existing read-only dead end must not be blamed on the role surface.
	if _, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:    "reader",
		Prompt:   "verify it",
		ReadOnly: true,
		Surface: agents.Definition{
			Name:         "reader",
			AllowedTools: []string{"needs_lease"},
		}.Surface(),
	}); err != nil {
		t.Fatalf("pre-existing read-only dead end was rejected as role's fault: %v", err)
	}
}

func TestBenchSubAgentSurfaceRejectsEmptyNarrowedSurface(t *testing.T) {
	p := &benchScriptedProvider{name: "p", serves: []string{"m"}, script: []llm.Response{benchEndTurn("done")}}
	r := benchRunnerOver(t, benchSurfaceRegistry(t), p)

	_, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:  "empty-surface",
		Prompt: "do work",
		Surface: agents.Definition{
			Name:         "empty-surface",
			AllowedTools: []string{"nonexistent_tool"},
		}.Surface(),
	})
	if err == nil {
		t.Fatal("expected error when narrowed surface removes all permitted tools, got nil")
	}
	if len(p.seen) != 0 {
		t.Errorf("child turn loop ran despite empty tool surface: %d request(s)", len(p.seen))
	}
}

func TestBenchSubAgentUnconstrainedSurfacePreservesTools(t *testing.T) {
	p := &benchScriptedProvider{name: "p", serves: []string{"m"}, script: []llm.Response{benchEndTurn("done")}}
	r := benchRunnerOver(t, benchSurfaceRegistry(t), p)

	if _, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:  "untyped",
		Prompt: "work",
	}); err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}
	offered := benchOfferedTools(t, p)
	for _, name := range []string{"fake_read", "fake_write", "fake_mcp_read", "fake_mcp_call", "fake_nav"} {
		if !offered[name] {
			t.Errorf("unconstrained child lost tool %s: %v", name, offered)
		}
	}
	for _, sub := range []string{"devcouncil_spawn_subagents", "devcouncil_invoke_subagent"} {
		if offered[sub] {
			t.Errorf("unconstrained child was offered subagent tool %s", sub)
		}
	}
}
