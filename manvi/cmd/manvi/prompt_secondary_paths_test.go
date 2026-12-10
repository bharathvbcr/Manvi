package main

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestSecondaryPromptPathsUseAssemblerAndEmitReports(t *testing.T) {
	t.Run("subagent", func(t *testing.T) {
		text, report := assembleSubAgentPrompt("parent prompt", "role prompt", "verdict rules")
		if !strings.Contains(text, "role prompt") || !strings.Contains(text, "verdict rules") {
			t.Fatalf("unexpected subagent prompt: %q", text)
		}
		if strings.Contains(text, "parent prompt") {
			t.Errorf("role prompt should replace parent prompt: %q", text)
		}
		if len(report.Included) != 2 || report.Included[0].Name != "role-prompt" || report.Included[1].Name != "verdict-contract" {
			t.Fatalf("unexpected subagent report sections: %+v", report.Included)
		}
		if report.Tokens <= 0 {
			t.Errorf("subagent report tokens = %d, want > 0", report.Tokens)
		}
	})

	t.Run("subagent-inherits-parent", func(t *testing.T) {
		text, report := assembleSubAgentPrompt("parent prompt", "", "")
		if text != "parent prompt" {
			t.Fatalf("got %q, want %q", text, "parent prompt")
		}
		if len(report.Included) != 1 || report.Included[0].Name != "parent-prompt" {
			t.Fatalf("unexpected inherited report sections: %+v", report.Included)
		}
	})

	t.Run("verifycritic", func(t *testing.T) {
		text, report := assembleVerifyCriticPrompt("critic role", 2)
		if !strings.Contains(text, "critic role") || !strings.Contains(text, "MANVI-VERDICT[n]: PASS") {
			t.Fatalf("unexpected verifycritic prompt: %q", text)
		}
		if len(report.Included) != 2 || report.Included[0].Name != "role-prompt" || report.Included[1].Name != "criterion-verdict" {
			t.Fatalf("unexpected verifycritic report sections: %+v", report.Included)
		}
		if report.Tokens <= 0 {
			t.Errorf("verifycritic report tokens = %d, want > 0", report.Tokens)
		}
	})

	t.Run("reflect", func(t *testing.T) {
		text, report := assembleReflectorPrompt("reflector role")
		if text != "reflector role" {
			t.Fatalf("got %q, want %q", text, "reflector role")
		}
		if len(report.Included) != 1 || report.Included[0].Name != "role-prompt" {
			t.Fatalf("unexpected reflector report sections: %+v", report.Included)
		}
		if report.Tokens <= 0 {
			t.Errorf("reflector report tokens = %d, want > 0", report.Tokens)
		}
	})
}

func TestSubAgentLogsPromptAssembledOnChildTurn(t *testing.T) {
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 4096, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{{
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
			StopReason: llm.StopEndTurn,
		}},
	})
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var events []ui.Event
	sink := ui.SinkFunc(func(ev ui.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})

	runner := &subAgentRunner{}
	runner.attach(subAgentConfig{
		provider:     provider,
		models:       models,
		model:        "m",
		registry:     tools.NewRegistry(bus.New()),
		systemPrompt: "parent system prompt",
		meter:        &subAgentMeter{},
		sink:         sink,
	})

	_, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:        "child-check",
		Prompt:       "inspect",
		SystemPrompt: "child role prompt",
	})
	if err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, ev := range events {
		if ev.Kind == ui.KindDiagnostic && ev.Agent == "child-check" && ev.Type == string(session.PromptAssembled) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("child turn did not emit %s diagnostic event; got %+v", session.PromptAssembled, events)
	}
}
