package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestCoreToolsOnlyTakesPrecedenceOverDynamicTools(t *testing.T) {
	t.Run("local core_tools_only overrides default local dynamic_tools", func(t *testing.T) {
		reg := registryWith(t, map[string]string{
			flags.LLMLocalCoreToolsOnly: "true",
		})
		if !coreToolsOnly(reg, local.Name) {
			t.Fatal("expected coreToolsOnly=true for local")
		}
		if dynamicToolsEnabled(reg, local.Name) {
			t.Fatal("dynamicToolsEnabled must return false when llm.local.core_tools_only=true")
		}
		if notice := coreOnlyOverridesDynamicNotice(reg, local.Name); notice != "" {
			t.Errorf("expected no conflict notice when dynamic_tools is only at its default, got %q", notice)
		}
	})

	t.Run("explicit local core_tools_only and local dynamic_tools emits notice", func(t *testing.T) {
		reg := registryWith(t, map[string]string{
			flags.LLMLocalCoreToolsOnly: "true",
			flags.LLMLocalDynamicTools:  "true",
		})
		if dynamicToolsEnabled(reg, local.Name) {
			t.Fatal("dynamicToolsEnabled must return false when both flags are true")
		}
		if notice := coreOnlyOverridesDynamicNotice(reg, local.Name); notice == "" {
			t.Fatal("expected operator notice when both llm.local.core_tools_only and llm.local.dynamic_tools are explicitly true")
		}
	})

	t.Run("explicit harness core_tools_only and dynamic_tools emits notice on any provider", func(t *testing.T) {
		reg := registryWith(t, map[string]string{
			coreToolsOnlyKey: "true",
			dynamicToolsKey:  "true",
		})
		if dynamicToolsEnabled(reg, "anthropic") {
			t.Fatal("dynamicToolsEnabled must return false when harness.core_tools_only=true")
		}
		if notice := coreOnlyOverridesDynamicNotice(reg, "anthropic"); notice == "" {
			t.Fatal("expected operator notice when both harness.core_tools_only and harness.dynamic_tools are explicitly true")
		}
	})

	t.Run("default local loads tools on demand", func(t *testing.T) {
		reg := registryWith(t, nil)
		if coreToolsOnly(reg, local.Name) {
			t.Fatal("expected coreToolsOnly=false by default")
		}
		if !dynamicToolsEnabled(reg, local.Name) {
			t.Fatal("expected dynamicToolsEnabled=true by default on local, as llm.local.tool_surface documents")
		}
		if notice := coreOnlyOverridesDynamicNotice(reg, local.Name); notice != "" {
			t.Errorf("unexpected notice on default local config: %q", notice)
		}
	})
}

func TestCodeMapAvailableFalseUnderCoreToolsOnly(t *testing.T) {
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	stubDevmapForTest(t)
	_, pipeline, err := nativeToolsWith(context.Background(), registryWith(t, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	caps := harnessCapability{CodeMapConfigured: true, Areas: someAreas}
	if codeMapAvailable(caps, pipeline, false, true) {
		t.Error("codeMapAvailable returned true under core_tools_only even though devcouncil_graph_query is not in CoreSchemas")
	}
	if codeMapAvailable(caps, pipeline, true, true) {
		t.Error("codeMapAvailable must not assume extended nav tools can be activated when coreOnly=true")
	}
	if !codeMapAvailable(caps, pipeline, true, false) {
		t.Error("codeMapAvailable returned false under dynamic non-core-only mode")
	}
}

func TestHeadlessLocalCoreOnlyDisablesDynamicAndFiltersContainers(t *testing.T) {
	runLocalHeadless := func(t *testing.T, extraFlags map[string]string) (e2eRequest, string) {
		t.Helper()
		t.Chdir(e2eRepo(t))
		t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
		model := &e2eModel{
			reply: func(_ int) (map[string]any, string) {
				return map[string]any{"content": "done"}, "stop"
			},
		}
		baseURL := model.start(t)
		set := map[string]string{
			flags.LLMDefaultProvider:    local.Name,
			flags.LLMLocalModel:         "mock-model",
			flags.LLMLocalBaseURL:       baseURL,
			flags.LLMLocalCoreToolsOnly: "true",
		}
		for k, v := range extraFlags {
			set[k] = v
		}
		isolatedUserConfig(t)
		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.LoadConfig(set); err != nil {
			t.Fatal(err)
		}
		var out, notes bytes.Buffer
		if err := runHeadless(&out, &notes, reg, []string{"-p", "hello", "--quiet"}); err != nil {
			t.Fatalf("runHeadless: %v (notes: %s)", err, notes.String())
		}
		reqs := model.seen()
		if len(reqs) == 0 {
			t.Fatal("model received no requests")
		}
		return reqs[0], notes.String()
	}

	req, notes := runLocalHeadless(t, nil)
	if strings.Contains(notes, "core_tools_only takes precedence") {
		t.Errorf("unexpected precedence notice when dynamic_tools was not explicitly set: %q", notes)
	}

	var sysPrompt string
	for _, m := range req.Messages {
		if m["role"] == "system" {
			if s, ok := m["content"].(string); ok {
				sysPrompt += s
			}
		}
	}
	if strings.Contains(sysPrompt, "Loading more tools:") || strings.Contains(sysPrompt, tools.ActivateToolName) || strings.Contains(sysPrompt, "devcouncil_search_tools") {
		t.Errorf("core-only headless system prompt still contains tool discovery instructions:\n%s", sysPrompt)
	}
	if !strings.Contains(sysPrompt, "A tool that is not listed does not exist") {
		t.Errorf("core-only headless system prompt missing static tool contract:\n%s", sysPrompt)
	}

	offered := map[string]string{}
	for _, rawTool := range req.Tools {
		fn, _ := rawTool["function"].(map[string]any)
		name, _ := fn["name"].(string)
		desc, _ := fn["description"].(string)
		offered[name] = desc
	}
	for _, forbidden := range []string{
		"devcouncil_search_tools",
		tools.ActivateToolName,
		"mcp_list_tools",
		"mcp_call_tool",
		"mcp_list_resources",
		"mcp_read_resource",
		"devcouncil_graph_query",
		"devcouncil_code_dead",
		"devcouncil_graph_context",
	} {
		if _, ok := offered[forbidden]; ok {
			t.Errorf("core-only headless request unexpectedly offered %q", forbidden)
		}
	}
	for _, container := range []string{tools.BatchToolName} {
		desc, ok := offered[container]
		if !ok {
			t.Fatalf("core-only headless request omitted %q", container)
		}
		for _, ext := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
			if strings.Contains(desc, ext) {
				t.Errorf("%s description in core-only headless request still listed Extended tool %q:\n%s", container, ext, desc)
			}
		}
	}

	// Explicit conflict emits operator notice to notes.
	_, conflictNotes := runLocalHeadless(t, map[string]string{flags.LLMLocalDynamicTools: "true"})
	if !strings.Contains(conflictNotes, "core_tools_only takes precedence") {
		t.Errorf("expected operator notice when both flags are explicitly true, got: %q", conflictNotes)
	}
}

func TestTUISwitchFromDynamicToCoreOnlyResetsPipelineAndEmitsNotice(t *testing.T) {
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")

	localReplay := replay.New(replay.Fixture{
		Provider: local.Name,
		Capabilities: []llm.Capability{{
			Provider: local.Name, Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "turn 1"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 1"}}},
				StopReason: llm.StopEndTurn,
			},
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "turn 2"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 2"}}},
				StopReason: llm.StopEndTurn,
			},
		},
	})

	regDynamic := registryWith(t, map[string]string{
		flags.LLMLocalDynamicTools: "true",
	})
	native, pipeline, err := nativeToolsWith(context.Background(), regDynamic, nil)
	if err != nil {
		t.Fatal(err)
	}
	models := llm.NewRegistry()
	if err := models.Register(localReplay); err != nil {
		t.Fatal(err)
	}
	var notices []string
	sink := ui.SinkFunc(func(ev ui.Event) {
		if ev.Kind == ui.KindNotice {
			notices = append(notices, ev.Text)
		}
	})
	s := &tuiSession{
		id: "S1", storeID: "0123456789abcdef0123456789abcdef",
		log:      newSessionLog(),
		native:   native,
		pipeline: pipeline,
		subMeter: &subAgentMeter{},
		provider: localReplay, registry: models, model: "m",
	}
	h := &harnessHost{
		reg:      regDynamic,
		sessions: map[string]*tuiSession{"S1": s},
		sinks:    func(string) ui.Sink { return sink },
	}
	// Submit hands each turn's session save to a background writer under the
	// repository's .devcouncil/sessions, and the TUI drains it with Flush on
	// shutdown. Drain it here too, before the repository's TempDir is removed,
	// or the removal races a save still writing into it. Closing the store as
	// well lets Windows remove the database file.
	t.Cleanup(func() {
		if err := h.closeSessionStore(); err != nil {
			t.Errorf("close the session store: %v", err)
		}
	})

	// Turn 1: explicit local dynamic_tools=true -> dynamic mode enabled on turn registry.
	if err := h.Submit(context.Background(), "S1", "first"); err != nil {
		t.Fatalf("turn 1 Submit: %v", err)
	}
	if !turnRegistry(s).IsDynamic() {
		t.Fatal("expected turnRegistry(s).IsDynamic()=true after dynamic turn")
	}

	// Turn 2: switch to core_tools_only=true (and explicit dynamic_tools=true) on the reused session.
	h.reg = registryWith(t, map[string]string{
		flags.LLMLocalCoreToolsOnly: "true",
		flags.LLMLocalDynamicTools:  "true",
	})
	if err := h.Submit(context.Background(), "S1", "second"); err != nil {
		t.Fatalf("turn 2 Submit: %v", err)
	}
	if s.pipeline.IsDynamic() {
		t.Fatal("expected the core_tools_only turn to run without dynamic mode")
	}

	reqs := localReplay.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	turn1, turn2 := reqs[0], reqs[1]

	// Turn 1 offered activation tool and discovery section; Turn 2 must omit both.
	if !offeredNames(turn1)[tools.ActivateToolName] {
		t.Error("turn 1 (dynamic) did not offer devcouncil_activate_tools")
	}
	if offeredNames(turn2)[tools.ActivateToolName] || offeredNames(turn2)["devcouncil_search_tools"] {
		t.Error("turn 2 (core_tools_only) still offered discovery/activation tools")
	}
	for _, mcpTool := range []string{"mcp_list_tools", "mcp_call_tool", "mcp_list_resources", "mcp_read_resource"} {
		if offeredNames(turn2)[mcpTool] {
			t.Errorf("turn 2 (core_tools_only) offered MCP tool %q", mcpTool)
		}
	}
	if strings.Contains(turn2.System, "Loading more tools:") || strings.Contains(turn2.System, tools.ActivateToolName) {
		t.Errorf("turn 2 (core_tools_only) system prompt still included tool discovery section:\n%s", turn2.System)
	}
	if !strings.Contains(turn2.System, "A tool that is not listed does not exist") {
		t.Errorf("turn 2 (core_tools_only) system prompt missing static tool contract")
	}

	// Container tool descriptions on turn 2 must omit Extended batchable tools.
	for _, s := range turn2.Tools {
		if s.Name != tools.BatchToolName {
			continue
		}
		for _, ext := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
			if strings.Contains(s.Description, ext) {
				t.Errorf("turn 2 %s description still advertised Extended tool %q:\n%s", s.Name, ext, s.Description)
			}
		}
	}

	// Verify operator notice was emitted on the TUI sink for explicit conflict.
	joined, _ := json.Marshal(notices)
	if !strings.Contains(string(joined), "core_tools_only takes precedence") {
		t.Errorf("expected TUI notice for explicit core_tools_only + dynamic_tools conflict, got %s", joined)
	}
}
