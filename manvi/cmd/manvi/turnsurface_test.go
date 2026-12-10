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
	reg := newTestRegistry(t)
	_, pipeline, err := nativeToolsWith(reg, nil)
	if err != nil {
		t.Skipf("the native tool surface could not be built here: %v", err)
	}
	pipeline.EnableDynamic()

	// Full and Dynamic surfaces run on the session's base registry itself:
	// dynamic mode and activations are session state kept there.
	if got := buildTurnSurface(pipeline, ToolSurfaceModeFull); got != pipeline {
		t.Error("full turn surface is not the base pipeline")
	}
	if got := buildTurnSurface(pipeline, ToolSurfaceModeDynamic); got != pipeline {
		t.Error("dynamic turn surface is not the base pipeline")
	}

	sub := buildTurnSurface(pipeline, ToolSurfaceModeCoreOnly)
	if sub == nil {
		t.Fatal("buildTurnSurface returned nil tools registry")
	}
	if sub == pipeline {
		t.Fatal("core-only turn surface is the base pipeline, want a projected subset")
	}
	if sub.IsDynamic() {
		t.Error("core-only turn registry has IsDynamic()=true, want false")
	}
	if !pipeline.IsDynamic() {
		t.Error("projecting a core-only surface turned dynamic mode off on the base pipeline")
	}
	if !pipeline.Has("devcouncil_graph_query") {
		t.Error("projecting a core-only surface removed an extended tool from the base pipeline")
	}

	// Every registered tool in the core-only subset must be non-extended,
	// non-MCP, and neither search nor activate.
	for _, s := range sub.ListSummaries() {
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
		if got := sub.Search(q); len(got) != 0 {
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
		if _, err := sub.Activate(target); err == nil {
			t.Errorf("Activate(%q) succeeded on core-only subset, want unknown tool/group error", target)
		}
	}

	// Container schemas must advertise only the Batchable tools present in the
	// subset. devcouncil_script is opt-in (harness.script_tool), so it is
	// checked only where the surface carries it.
	schemas := make(map[string]llm.ToolSchema)
	for _, s := range sub.Schemas() {
		schemas[s.Name] = s
	}
	if _, ok := schemas[tools.BatchToolName]; !ok {
		t.Fatalf("core-only subset dropped core container tool %q", tools.BatchToolName)
	}
	for _, container := range []string{tools.BatchToolName, tools.ScriptToolName} {
		sc, ok := schemas[container]
		if !ok {
			continue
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
		if s.Name == tools.BatchToolName || s.Name == tools.ScriptToolName {
			if !strings.Contains(s.Description, "devcouncil_graph_query") {
				t.Errorf("base pipeline %s description lost extended batchable tool", s.Name)
			}
		}
	}

	// Prompt options derived from the core-only surface omit tool discovery and the code map.
	mode := ToolSurfaceModeCoreOnly
	caps := harnessCapability{CodeMapConfigured: true, Areas: someAreas}
	if codeMapAvailable(caps, sub, mode) {
		t.Error("codeMapAvailable returned true for core-only subset")
	}
	text := promptText(reg, PromptOptions{
		Provider:             local.Name,
		TaskToolsOffered:     taskToolsOffered(sub, mode),
		BatchOffered:         batchToolOffered(sub, mode),
		ArtifactToolsOffered: artifactToolsOffered(sub, mode),
		SubagentToolsOffered: subagentToolsOffered(sub, mode),
		ToolSurface:          mode,
		ActiveGroups:         sub.ActiveGroups(),
		CodeMapAvailable:     codeMapAvailable(caps, sub, mode),
		DocLookupAvailable:   true,
		Areas:                someAreas,
	})
	for _, forbid := range []string{"Loading more tools:", tools.SearchToolName, tools.ActivateToolName} {
		if strings.Contains(text, forbid) {
			t.Errorf("core-only prompt unexpectedly contained %q", forbid)
		}
	}
}

// TestTUICoreOnlyTurnProjectsSurfaceWithoutNarrowingSessionPipeline checks the
// TUI's prepareTurn: a core-only turn runs on a projected registry that holds
// no extended or discovery tools, while dynamic mode and activations stay
// session state on s.pipeline, so a dynamic turn after the core-only one still
// has the groups activated before it.
func TestTUICoreOnlyTurnProjectsSurfaceWithoutNarrowingSessionPipeline(t *testing.T) {
	reg := newTestRegistry(t)
	native, pipeline, err := nativeToolsWith(reg, nil)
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

	setSurface := func(mode ToolSurfaceMode) {
		t.Helper()
		if err := reg.Set(flags.Human, toolSurfaceKey, string(mode)); err != nil {
			t.Fatalf("set %s=%s: %v", toolSurfaceKey, mode, err)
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

	// Turn 1: dynamic. The turn runs on the session pipeline itself.
	setSurface(ToolSurfaceModeDynamic)
	prompt1, _, turn1, mode1, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 1 prepareTurn: %v", err)
	}
	if mode1 != ToolSurfaceModeDynamic {
		t.Fatalf("turn 1 mode = %q, want dynamic", mode1)
	}
	if turn1 != pipeline {
		t.Fatal("turn 1 dynamic registry is not the session pipeline")
	}
	if !pipeline.IsDynamic() {
		t.Fatal("turn 1 did not enable dynamic mode on the session pipeline")
	}
	if !strings.Contains(prompt1, "Loading more tools:") {
		t.Error("turn 1 dynamic prompt omitted the tool discovery section")
	}
	if _, err := pipeline.Activate(tools.GroupNav); err != nil {
		t.Fatalf("activate nav on turn 1: %v", err)
	}
	if !hasActive(pipeline, "devcouncil_graph_query") {
		t.Fatal("devcouncil_graph_query not active after Activate(nav)")
	}

	// Turn 2: core-only. The turn runs on a projection; the session pipeline
	// keeps every tool.
	setSurface(ToolSurfaceModeCoreOnly)
	prompt2, _, turn2, mode2, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 2 prepareTurn: %v", err)
	}
	if mode2 != ToolSurfaceModeCoreOnly {
		t.Fatalf("turn 2 mode = %q, want core_only", mode2)
	}
	if turn2 == pipeline {
		t.Fatal("turn 2 core-only registry is the session pipeline, want a projection")
	}
	if turn2.IsDynamic() {
		t.Error("turn 2 core-only registry has IsDynamic()=true")
	}
	if strings.Contains(prompt2, "Loading more tools:") {
		t.Error("turn 2 core-only prompt included the tool discovery section")
	}
	if turn2.Has("devcouncil_graph_query") || turn2.Has(tools.SearchToolName) || turn2.Has(tools.ActivateToolName) {
		t.Error("turn 2 core-only registry retained extended or discovery tools")
	}
	if !pipeline.Has("devcouncil_graph_query") || !pipeline.Has(tools.SearchToolName) {
		t.Error("turn 2 removed tools from the session pipeline")
	}

	// Turn 3: back to dynamic. The nav activation from turn 1 survived the
	// core-only turn, because it lives on the session pipeline.
	setSurface(ToolSurfaceModeDynamic)
	_, _, turn3, _, err := host.prepareTurn(ctx, s, "S1", at)
	if err != nil {
		t.Fatalf("turn 3 prepareTurn: %v", err)
	}
	if turn3 != pipeline {
		t.Fatal("turn 3 dynamic registry is not the session pipeline")
	}
	if !hasActive(turn3, "devcouncil_graph_query") {
		t.Error("turn 3 lost the nav group activated before the core-only turn")
	}
}

func TestSubAgentInheritsCoreOnlyTurnSurfaceCeiling(t *testing.T) {
	reg := newTestRegistry(t)
	native, pipeline, err := nativeToolsWith(reg, nil)
	if err != nil {
		t.Skipf("the native tool surface could not be built here: %v", err)
	}

	sub := buildTurnSurface(pipeline, ToolSurfaceModeCoreOnly)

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
		provider:     prov,
		models:       models,
		model:        "replay-model",
		registry:     sub,
		native:       native,
		meter:        &subAgentMeter{},
		toolSurface:  ToolSurfaceModeCoreOnly,
		systemPrompt: "parent prompt",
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
		if sc.Name == tools.BatchToolName || sc.Name == tools.ScriptToolName {
			if strings.Contains(sc.Description, "devcouncil_graph_query") {
				t.Errorf("core-only child %s description leaked extended tool: %s", sc.Name, sc.Description)
			}
		}
	}
}
