package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/lessons"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBuiltinHarnessSpecRestoresStructuredWorkflowAndRecordsIdentity(t *testing.T) {
	reg := specRegistry(t, map[string]string{harnessSpecKey: harness.BuiltinStructuredWorkflowSpec})
	st := &turnState{}
	text, report, faults, id := assembleTurn(t, reg, "anthropic", inputsFor(repoFiles{}, nil, nil), st)
	if len(faults) != 0 {
		t.Fatalf("unexpected faults: %v", faults)
	}
	if id.Name != harness.BuiltinStructuredWorkflowSpec || len(id.Digest) != 64 {
		t.Fatalf("unexpected spec identity: %+v", id)
	}
	var names []string
	for _, in := range report.Included {
		names = append(names, in.Name)
	}
	wantSections := []string{
		"codebase-review", "mode-guidance", "problem-deconstruction",
		"hardening-stress-testing", "inquiry-impact",
	}
	policyIdx := slices.Index(names, "policy")
	if policyIdx < 0 {
		t.Fatalf("policy section missing from report: %v", names)
	}
	for _, sec := range wantSections {
		idx := slices.Index(names, sec)
		if idx < 0 {
			t.Errorf("opt-in spec section %q missing from report: %v", sec, names)
			continue
		}
		if idx <= policyIdx {
			t.Errorf("opt-in spec section %q (idx %d) appeared before policy (idx %d)", sec, idx, policyIdx)
		}
	}
	if strings.Contains(text, ".devcouncil/artifacts/") {
		t.Error("opt-in spec should not hardcode .devcouncil/artifacts/")
	}

	log := session.NewLog()
	if err := recordPromptAssembly(log, report, text, 0, id); err != nil {
		t.Fatal(err)
	}
	ev := lastPromptAssembled(t, log)
	if ev.SpecName != harness.BuiltinStructuredWorkflowSpec || ev.SpecDigest != id.Digest {
		t.Fatalf("PromptAssembled did not record opt-in spec identity: %+v", ev)
	}
}

func TestSecondaryCLIPromptPathsUseAssemblerAndEmitReports(t *testing.T) {
	t.Run("subagent", func(t *testing.T) {
		text, report := assembleSubAgentPrompt("parent prompt", "role prompt", "verdict contract")
		if len(report.Included) != 2 || report.Tokens <= 0 {
			t.Fatalf("unexpected subagent report: %+v", report)
		}
		if report.Included[0].Name != "role-prompt" || report.Included[1].Name != "verdict-contract" {
			t.Fatalf("unexpected subagent sections: %+v", report.Included)
		}
		if !strings.Contains(text, "role prompt") || !strings.Contains(text, "verdict contract") {
			t.Fatalf("unexpected subagent text: %q", text)
		}

		// Inherited prompt path when rolePrompt is empty.
		inherited, inhReport := assembleSubAgentPrompt("parent prompt", "", "")
		if len(inhReport.Included) != 1 || inhReport.Included[0].Name != "inherited-prompt" {
			t.Fatalf("unexpected inherited report: %+v", inhReport)
		}
		if inherited != "parent prompt" {
			t.Fatalf("inherited = %q, want parent prompt", inherited)
		}
	})

	t.Run("verifycritic", func(t *testing.T) {
		def, ok := agents.NewRegistry().Get(criticRoleName)
		if !ok {
			t.Fatal("missing critic role")
		}
		text, report := assembleVerifyCriticPrompt(def.SystemPrompt, 2)
		if len(report.Included) != 2 || report.Tokens <= 0 {
			t.Fatalf("unexpected verifycritic report: %+v", report)
		}
		if report.Included[0].Name != "role-prompt" || report.Included[1].Name != "criterion-verdict" {
			t.Fatalf("unexpected verifycritic sections: %+v", report.Included)
		}
		if !strings.Contains(text, "MANVI-VERDICT") {
			t.Fatalf("verifycritic prompt missing criterion verdict instruction: %q", text)
		}
	})

	t.Run("reflect", func(t *testing.T) {
		def, ok := agents.NewRegistry().Get(reflectorRoleName)
		if !ok {
			t.Fatal("missing reflector role")
		}
		text, report := assembleReflectPrompt(def.SystemPrompt, lessons.Prompt("session evidence"))
		if len(report.Included) != 2 || report.Tokens <= 0 {
			t.Fatalf("unexpected reflect report: %+v", report)
		}
		if report.Included[0].Name != "reflector-role" || report.Included[1].Name != "reflection-instructions" {
			t.Fatalf("unexpected reflect sections: %+v", report.Included)
		}
		if !strings.Contains(text, lessons.PacketBegin) || !strings.Contains(text, "session evidence") {
			t.Fatalf("reflect prompt missing evidence packet: %q", text)
		}
	})
}

func TestSubAgentRecordsPromptAssembledInChildSessionLog(t *testing.T) {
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
	registry := tools.NewRegistry(bus.New())
	if err := registry.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "read_thing", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "{}"} },
		ReadOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	runner := &subAgentRunner{}
	runner.attach(subAgentConfig{
		provider: provider, models: models, model: "m",
		registry: registry, systemPrompt: "parent system prompt", meter: &subAgentMeter{},
	})

	turn, err := runner.prepare(runner.cfg, devcouncil.SubAgentRequest{
		Label:        "child",
		Prompt:       "check",
		SystemPrompt: "custom role prompt",
	})
	if err != nil {
		t.Fatal(err)
	}
	if turn.cleanup != nil {
		defer turn.cleanup()
	}
	ev := lastPromptAssembled(t, turn.log)
	if !slices.Contains(ev.Included, "role-prompt") || ev.Tokens <= 0 || len(ev.Digest) != 64 {
		t.Fatalf("child log missing PromptAssembled attribution: %+v", ev)
	}
}
