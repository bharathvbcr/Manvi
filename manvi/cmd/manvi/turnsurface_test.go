package main

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBuildTurnSurfaceCoreOnlyExcludesExtendedAndDiscoveryAndRebuildsContainers(t *testing.T) {
	stubDevmapForTest(t)
	reg := newTestRegistry(t)
	_, pipeline, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Skipf("the native tool surface could not be built here: %v", err)
	}

	// Request both coreOnly=true and dynamicRequested=true, mirroring
	// llm.local.core_tools_only=true alongside default llm.local.dynamic_tools=true.
	surface := buildTurnSurface(pipeline, true, true, nil)
	if surface.tools == nil {
		t.Fatal("buildTurnSurface returned nil tools registry")
	}
	if surface.dynamic {
		t.Error("core-only turn surface reported dynamic=true, want false")
	}
	if surface.tools.IsDynamic() {
		t.Error("core-only turn registry has IsDynamic()=true, want false")
	}
	if pipeline.IsDynamic() {
		t.Error("base pipeline was mutated to dynamic mode")
	}

	// Every registered tool in the core-only subset must be non-extended,
	// non-MCP, and neither search nor activate.
	for _, s := range surface.tools.ListSummaries() {
		if s.Extended {
			t.Errorf("core-only subset retained Extended tool %q (group %q)", s.Name, s.Group)
		}
		if s.Group == tools.GroupMCP || strings.HasPrefix(s.Name, "devcouncil_mcp_") {
			t.Errorf("core-only subset retained MCP tool %q", s.Name)
		}
		if s.Name == tools.SearchToolName || s.Name == tools.ActivateToolName {
			t.Errorf("core-only subset retained discovery tool %q", s.Name)
		}
	}

	// Search and Activate on the projected subset cannot surface or activate extended tools.
	for _, q := range []string{"mcp", "subagent", "graph_query"} {
		if got := surface.tools.Search(q); len(got) != 0 {
			t.Errorf("Search(%q) on core-only subset returned %v, want none", q, got)
		}
	}
	for _, target := range []string{
		"devcouncil_spawn_subagents",
		"devcouncil_graph_query",
		"devcouncil_code_dead",
		"devcouncil_graph_context",
		tools.GroupMCP,
		tools.GroupSubagent,
	} {
		if _, err := surface.tools.Activate(target); err == nil {
			t.Errorf("Activate(%q) succeeded on core-only subset, want unknown tool/group error", target)
		}
	}

	// Container schemas must advertise only the Batchable tools present in the subset.
	schemas := make(map[string]llm.ToolSchema)
	for _, s := range surface.tools.Schemas() {
		schemas[s.Name] = s
	}
	for _, container := range []string{tools.BatchToolName} {
		sc, ok := schemas[container]
		if !ok {
			t.Fatalf("core-only subset dropped core container tool %q", container)
		}
		for _, want := range []string{"devcouncil_grep", "devcouncil_read_file"} {
			if !strings.Contains(sc.Description, want) {
				t.Errorf("%s description missing core batchable tool %q: %s", container, want, sc.Description)
			}
		}
		for _, forbid := range []string{
			"devcouncil_graph_query",
			"devcouncil_code_dead",
			"devcouncil_graph_context",
		} {
			if strings.Contains(sc.Description, forbid) {
				t.Errorf("%s description leaked extended batchable tool %q: %s", container, forbid, sc.Description)
			}
		}
	}

	// Base pipeline still retains full container descriptions.
	for _, s := range pipeline.Schemas() {
		if s.Name == tools.BatchToolName {
			if !strings.Contains(s.Description, "devcouncil_graph_query") {
				t.Errorf("base pipeline %s description lost extended batchable tool", s.Name)
			}
		}
	}

	// Prompt options derived from the core-only surface omit toolDiscoverySection and code map.
	caps := harnessCapability{CodeMapConfigured: true, Areas: someAreas}
	if codeMapAvailable(caps, surface.tools, surface.dynamic, true) {
		t.Error("codeMapAvailable returned true for core-only subset")
	}
	text := promptText(reg, PromptOptions{
		Provider:           local.Name,
		TaskToolsOffered:   taskToolsOffered(surface.tools, true),
		BatchOffered:       batchToolOffered(surface.tools, true),
		DynamicTools:       surface.dynamic,
		ActiveGroups:       surface.tools.ActiveGroups(),
		CodeMapAvailable:   codeMapAvailable(caps, surface.tools, surface.dynamic, true),
		DocLookupAvailable: true,
		Areas:              someAreas,
	})
	for _, forbid := range []string{"Loading more tools:", tools.SearchToolName, tools.ActivateToolName} {
		if strings.Contains(text, forbid) {
			t.Errorf("core-only prompt unexpectedly contained %q", forbid)
		}
	}
}

func TestTUITurnTransitionsDoNotMutateBasePipelineAndPreserveDynamicActivations(t *testing.T) {
	stubDevmapForTest(t)
	reg := newTestRegistry(t)
	native, pipeline, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Skipf("the native tool surface could not be built here: %v", err)
	}

	prov := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "replay-model", ContextWindow: 32768,
			MaxOutputTokens: 4096, SupportsTools: true, SupportsStreaming: true,
		}},
	})
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatalf("register provider: %v", err)
	}
	host := &harnessHost{
		reg:      reg,
		sessions: map[string]*tuiSession{},
	}
	s := &tuiSession{
		id:       "S1",
		log:      newSessionLog(),
		native:   native,
		pipeline: pipeline,
		subMeter: &subAgentMeter{},
	}
	at := attached{
		provider: prov,
		registry: models,
		model:    "replay-model",
	}

	setFlags := func(coreOnly, dynamic bool) {
		t.Helper()
		coreVal := "false"
		if coreOnly {
			coreVal = "true"
		}
		dynVal := "false"
		if dynamic {
			dynVal = "true"
		}
		if err := reg.Set(flags.Human, coreToolsOnlyKey, coreVal); err != nil {
			t.Fatalf("set %s=%s: %v", coreToolsOnlyKey, coreVal, err)
		}
		if err := reg.Set(flags.Human, dynamicToolsKey, dynVal); err != nil {
			t.Fatalf("set %s=%s: %v", dynamicToolsKey, dynVal, err)
		}
	}

	hasActive := func(r *tools.Registry, name string) bool {
		for _, sc := range r.ActiveSchemas() {
			if sc.Name == name {
				return true
			}
		}
		return false
	}

	ctx := context.Background()

	// Turn 1: dynamic mode enabled.
	setFlags(false, true)
	prompt1, _, turn1, core1, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 1 prepareTurn: %v", err)
	}
	if core1 {
		t.Fatal("turn 1 reported coreOnly=true")
	}
	if pipeline.IsDynamic() {
		t.Fatal("turn 1 mutated base s.pipeline to dynamic mode")
	}
	if !turn1.IsDynamic() {
		t.Fatal("turn 1 registry is not dynamic")
	}
	if !strings.Contains(prompt1, "Loading more tools:") {
		t.Error("turn 1 dynamic prompt omitted toolDiscoverySection")
	}
	if hasActive(turn1, "devcouncil_code_extended") {
		t.Fatal("devcouncil_code_extended should start inactive in dynamic mode")
	}
	if _, err := turn1.Activate(tools.GroupNav); err != nil {
		t.Fatalf("activate nav on turn 1: %v", err)
	}
	if !hasActive(turn1, "devcouncil_code_extended") {
		t.Fatal("devcouncil_code_extended not active after Activate(nav)")
	}

	// Turn 2: consecutive dynamic turn preserves nav activation.
	_, _, turn2, _, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 2 prepareTurn: %v", err)
	}
	if pipeline.IsDynamic() {
		t.Fatal("turn 2 mutated base s.pipeline to dynamic mode")
	}
	if !turn2.IsDynamic() {
		t.Fatal("turn 2 registry is not dynamic")
	}
	if !hasActive(turn2, "devcouncil_code_extended") {
		t.Error("turn 2 lost nav group activation across consecutive dynamic turns")
	}

	// Turn 3: switch to core-only (with dynamic flag still on).
	setFlags(true, true)
	prompt3, _, turn3, core3, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 3 prepareTurn: %v", err)
	}
	if !core3 {
		t.Fatal("turn 3 reported coreOnly=false")
	}
	if pipeline.IsDynamic() {
		t.Fatal("turn 3 mutated base s.pipeline")
	}
	if turn3.IsDynamic() {
		t.Error("turn 3 core-only registry has IsDynamic()=true")
	}
	if strings.Contains(prompt3, "Loading more tools:") {
		t.Error("turn 3 core-only prompt included toolDiscoverySection")
	}
	if turn3.Has("devcouncil_code_extended") || turn3.Has(tools.SearchToolName) || turn3.Has(tools.ActivateToolName) {
		t.Error("turn 3 core-only registry retained extended or discovery tools")
	}

	// Turn 4: switch to full mode.
	setFlags(false, false)
	_, _, turn4, core4, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 4 prepareTurn: %v", err)
	}
	if core4 {
		t.Fatal("turn 4 reported coreOnly=true")
	}
	if pipeline.IsDynamic() {
		t.Fatal("turn 4 mutated base s.pipeline")
	}
	if turn4.IsDynamic() {
		t.Error("turn 4 full registry has IsDynamic()=true")
	}
	if len(turn4.Schemas()) != len(pipeline.Schemas()) {
		t.Errorf("turn 4 full schemas = %d, want %d", len(turn4.Schemas()), len(pipeline.Schemas()))
	}

	// Turn 5: switch back to dynamic mode starts fresh without leaked activations from turn 1/2.
	setFlags(false, true)
	_, _, turn5, _, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 5 prepareTurn: %v", err)
	}
	if pipeline.IsDynamic() {
		t.Fatal("turn 5 mutated base s.pipeline")
	}
	if !turn5.IsDynamic() {
		t.Fatal("turn 5 registry is not dynamic")
	}
	if hasActive(turn5, "devcouncil_code_extended") {
		t.Error("turn 5 leaked nav activation across mode switch")
	}
}

func TestSubAgentInheritsCoreOnlyTurnSurfaceCeiling(t *testing.T) {
	reg := newTestRegistry(t)
	native, pipeline, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Skipf("the native tool surface could not be built here: %v", err)
	}

	surface := buildTurnSurface(pipeline, true, true, nil)

	prov := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "replay-model", ContextWindow: 32768,
			MaxOutputTokens: 4096, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{{
			Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "done"}},
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
			StopReason: llm.StopEndTurn,
		}},
	})
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatalf("register provider: %v", err)
	}

	runner := &subAgentRunner{}
	runner.attach(subAgentConfig{
		provider:      prov,
		models:        models,
		model:         "replay-model",
		registry:      surface.tools,
		native:        native,
		meter:         &subAgentMeter{},
		coreToolsOnly: true,
		systemPrompt:  "parent prompt",
	})

	_, err = runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:  "core-child",
		Prompt: "inspect the workspace",
	})
	if err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}

	reqs := prov.Requests()
	if len(reqs) == 0 {
		t.Fatal("sub-agent sent no request")
	}
	for _, sc := range reqs[0].Tools {
		if sc.Name == tools.SearchToolName || sc.Name == tools.ActivateToolName {
			t.Errorf("core-only child was offered discovery tool %q", sc.Name)
		}
		if sc.Name == "devcouncil_graph_query" || strings.HasPrefix(sc.Name, "devcouncil_mcp_") {
			t.Errorf("core-only child was offered extended tool %q", sc.Name)
		}
		if sc.Name == tools.BatchToolName {
			if strings.Contains(sc.Description, "devcouncil_graph_query") {
				t.Errorf("core-only child %s description leaked extended tool: %s", sc.Name, sc.Description)
			}
		}
	}
}
