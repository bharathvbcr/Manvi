package main

import (
	"context"
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The operator settings that choose which tool schemas a turn offers. They are
// written as literals on purpose: a key the catalogue does not define fails the
// registry load, which is the failure these tests should show before the keys
// exist.
const (
	surfaceKey  = "harness.tool_surface"
	coreOnlyKey = "harness.core_tools_only"
	dynamicKey  = "harness.dynamic_tools"
	batchKey    = "harness.batch_tool"
	scriptKey   = "harness.script_tool"
)

func offeredNames(req llm.Request) map[string]bool {
	names := map[string]bool{}
	for _, s := range req.Tools {
		names[s.Name] = true
	}
	return names
}

// firstRequest runs one TUI turn on the replay provider, which is not the
// local provider, and returns what the model was first sent.
func firstRequest(t *testing.T, set map[string]string) llm.Request {
	t.Helper()
	reqs := tuiTurn(t, truncatedThenDone(), set)
	if len(reqs) == 0 {
		t.Fatal("the model was never asked")
	}
	return reqs[0]
}

// Every provider starts on the minimal (dynamic) profile by default and can
// select full, standard, core-only, or legacy dynamic_tools aliases.
// Observed from the request the model was sent.
func TestOperatorSettingsReachTheOfferedSchemas(t *testing.T) {
	def := firstRequest(t, nil)
	defNames := offeredNames(def)
	if !defNames[tools.BatchToolName] || !defNames[tools.ActivateToolName] || !defNames[tools.SearchToolName] {
		t.Fatalf("the default minimal surface is missing bootstrap/discovery tools: batch=%v activate=%v search=%v",
			defNames[tools.BatchToolName], defNames[tools.ActivateToolName], defNames[tools.SearchToolName])
	}
	if defNames["devcouncil_spawn_subagents"] {
		t.Fatal("the default minimal surface offered an extended subagent tool up front")
	}

	full := firstRequest(t, map[string]string{toolProfileKey: string(tools.ProfileFull)})
	fullNames := offeredNames(full)
	if !fullNames[tools.BatchToolName] || !fullNames["devcouncil_spawn_subagents"] {
		t.Fatalf("the full profile lost a tool it offered before: batch=%v spawn=%v",
			fullNames[tools.BatchToolName], fullNames["devcouncil_spawn_subagents"])
	}
	if fullNames[tools.SearchToolName] || fullNames[tools.ActivateToolName] {
		t.Fatalf("the full profile must omit discovery tools: search=%v activate=%v",
			fullNames[tools.SearchToolName], fullNames[tools.ActivateToolName])
	}

	t.Run("core only", func(t *testing.T) {
		req := firstRequest(t, map[string]string{coreOnlyKey: "true", toolProfileKey: string(tools.ProfileFull)})
		if len(req.Tools) >= len(full.Tools) {
			t.Fatalf("core_tools_only offered %d tools, the full set is %d", len(req.Tools), len(full.Tools))
		}
		if offeredNames(req)["devcouncil_spawn_subagents"] {
			t.Error("core_tools_only still offered a sub-agent tool")
		}
		if !offeredNames(req)[tools.BatchToolName] {
			t.Error("core_tools_only dropped devcouncil_batch, which is a core tool")
		}
	})

	t.Run("dynamic", func(t *testing.T) {
		req := firstRequest(t, map[string]string{dynamicKey: "true"})
		if len(req.Tools) >= len(full.Tools) {
			t.Fatalf("dynamic_tools offered %d tools, the full set is %d", len(req.Tools), len(full.Tools))
		}
		if !offeredNames(req)[tools.ActivateToolName] {
			t.Error("dynamic_tools did not offer the activation tool, so an omitted tool cannot be fetched")
		}
		if !strings.Contains(req.System, tools.ActivateToolName) {
			t.Error("dynamic_tools offered the tools but the prompt does not describe discovery")
		}
	})

	t.Run("local flags keep working off the local provider only", func(t *testing.T) {
		req := firstRequest(t, map[string]string{"llm.local.core_tools_only": "true"})
		if len(req.Tools) != len(def.Tools) {
			t.Fatalf("a local-only setting changed a non-local offer: %d vs %d", len(req.Tools), len(def.Tools))
		}
	})
}

// harness.batch_tool=off withholds devcouncil_batch and with it the prompt's
// batch line and the serial-lookup rule, which only fires while a batch is
// offered.
func TestBatchToolSwitchWithholdsTheToolTheLineAndTheRule(t *testing.T) {
	// The full profile, so the Extended devcouncil_script is offered up front
	// rather than left for dynamic activation under the minimal default.
	full := string(tools.ProfileFull)
	on := firstRequest(t, map[string]string{toolProfileKey: full})
	if !offeredNames(on)[tools.BatchToolName] || !strings.Contains(on.System, "devcouncil_batch") {
		t.Fatal("the default turn does not offer the batch tool and name it in the prompt")
	}
	if offeredNames(on)[tools.ScriptToolName] {
		t.Error("the default turn still offered devcouncil_script without harness.script_tool=on")
	}

	scriptOn := firstRequest(t, map[string]string{scriptKey: "on", toolProfileKey: full})
	if !offeredNames(scriptOn)[tools.ScriptToolName] {
		t.Error("harness.script_tool=on did not offer devcouncil_script")
	}
	if len(scriptOn.Tools) != len(on.Tools)+1 {
		t.Errorf("harness.script_tool=on offered %d tools, want %d (default + devcouncil_script)", len(scriptOn.Tools), len(on.Tools)+1)
	}
	scriptCoreOnly := firstRequest(t, map[string]string{scriptKey: "on", coreOnlyKey: "true"})
	if offeredNames(scriptCoreOnly)[tools.ScriptToolName] {
		t.Error("harness.core_tools_only=true still offered devcouncil_script, which must be Extended")
	}
	scriptWithBatchOff := firstRequest(t, map[string]string{scriptKey: "on", batchKey: "off"})
	if offeredNames(scriptWithBatchOff)[tools.ScriptToolName] {
		t.Error("harness.batch_tool=off still offered devcouncil_script when harness.script_tool=on")
	}

	set := map[string]string{batchKey: "off", toolProfileKey: full}
	off := firstRequest(t, set)
	if offeredNames(off)[tools.BatchToolName] {
		t.Error("harness.batch_tool=off still offered devcouncil_batch")
	}
	if strings.Contains(off.System, "devcouncil_batch") {
		t.Error("harness.batch_tool=off left devcouncil_batch in the system prompt")
	}
	if offeredNames(off)[tools.ScriptToolName] {
		t.Error("harness.batch_tool=off still offered devcouncil_script, the batch tool's chaining companion")
	}
	if len(off.Tools) != len(on.Tools)-1 {
		t.Errorf("off withheld %d tools, want exactly the batch tool", len(on.Tools)-len(off.Tools))
	}

	reqs := tuiTurn(t, lookupsThenDone(), set)
	var sent strings.Builder
	for _, m := range reqs[len(reqs)-1].Messages {
		for _, b := range m.Content {
			if r, ok := b.(llm.ToolResultBlock); ok {
				for _, part := range r.Content {
					if tb, ok := part.(llm.TextBlock); ok {
						sent.WriteString(tb.Text)
					}
				}
			}
		}
	}
	if strings.Contains(sent.String(), "refused, not run") || strings.Contains(sent.String(), "devcouncil_batch") {
		t.Errorf("the serial-lookup rule fired with no batch tool to point at: %q", sent.String())
	}
}

// The five settings change what the agent can reach, so a repository config
// the agent can write may not set them.
func TestToolOfferingSettingsAreRefusedFromTheRepository(t *testing.T) {
	for _, key := range []string{surfaceKey, coreOnlyKey, dynamicKey, batchKey, scriptKey} {
		t.Run(key, func(t *testing.T) {
			isolatedUserConfig(t)
			dir := t.TempDir()
			value := "true"
			switch key {
			case batchKey:
				value = "off"
			case surfaceKey:
				value = "core_only"
			case scriptKey:
				value = "on"
			}
			writeFile(t, dir, "config.yaml", key+": "+value+"\n")
			if _, err := newRegistry(filepath.Join(dir, "config.yaml")); err == nil ||
				!strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), key) {
				t.Fatalf("a repository config set %s without the operator-scope refusal: %v", key, err)
			}
		})
	}
}

// Records what the offered surface costs per request, estimated with the same
// function the prompt budget uses, and holds only what must be true: the core
// set is smaller than the whole. Run with -v to read the numbers.
func TestCoreSurfaceIsSmallerThanTheFullSurface(t *testing.T) {
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	_, pipeline, err := nativeToolsWith(registryWith(t, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	estimate := func(schemas []llm.ToolSchema) int {
		raw, err := json.Marshal(schemas)
		if err != nil {
			t.Fatal(err)
		}
		return prompt.EstimateTokens(string(raw))
	}
	full, core := pipeline.Schemas(), pipeline.CoreSchemas()
	fullTokens, coreTokens := estimate(full), estimate(core)
	t.Logf("tool schemas: full %d tools, ~%d tokens; core %d tools, ~%d tokens; difference ~%d tokens per request",
		len(full), fullTokens, len(core), coreTokens, fullTokens-coreTokens)
	if len(core) == 0 || len(core) >= len(full) {
		t.Fatalf("core set has %d tools, full set %d", len(core), len(full))
	}
	if coreTokens >= fullTokens {
		t.Fatalf("core set estimates %d tokens, full set %d", coreTokens, fullTokens)
	}
}

func TestResolveToolSurfaceMode(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		set      map[string]string
		wantMode ToolSurfaceMode
		wantWarn bool
	}{
		{"default non-local", "anthropic", nil, ToolSurfaceModeDynamic, false},
		{"default local", local.Name, nil, ToolSurfaceModeDynamic, false},
		{"harness enum core_only on non-local", "anthropic", map[string]string{surfaceKey: "core_only"}, ToolSurfaceModeCoreOnly, false},
		{"harness enum dynamic on non-local", "anthropic", map[string]string{surfaceKey: "dynamic"}, ToolSurfaceModeDynamic, false},
		{"harness enum full overrides local default", local.Name, map[string]string{surfaceKey: "full"}, ToolSurfaceModeFull, false},
		{"local enum core_only on local", local.Name, map[string]string{flags.LLMLocalToolSurface: "core_only"}, ToolSurfaceModeCoreOnly, false},
		{"local enum full on local", local.Name, map[string]string{flags.LLMLocalToolSurface: "full"}, ToolSurfaceModeFull, false},
		{"local enum does not leak to non-local", "anthropic", map[string]string{flags.LLMLocalToolSurface: "core_only"}, ToolSurfaceModeDynamic, false},
		{"legacy local core_tools_only", local.Name, map[string]string{flags.LLMLocalCoreToolsOnly: "true"}, ToolSurfaceModeCoreOnly, true},
		{"legacy local dynamic_tools=false -> full", local.Name, map[string]string{flags.LLMLocalDynamicTools: "false"}, ToolSurfaceModeFull, true},
		{"legacy local conflict -> core_only", local.Name, map[string]string{flags.LLMLocalCoreToolsOnly: "true", flags.LLMLocalDynamicTools: "true"}, ToolSurfaceModeCoreOnly, true},
		{"legacy harness conflict -> core_only", "anthropic", map[string]string{coreOnlyKey: "true", dynamicKey: "true"}, ToolSurfaceModeCoreOnly, true},
		{"legacy harness core_tools_only on local", local.Name, map[string]string{coreOnlyKey: "true"}, ToolSurfaceModeCoreOnly, true},
		{"legacy harness dynamic_tools on non-local", "anthropic", map[string]string{dynamicKey: "true"}, ToolSurfaceModeDynamic, true},
		{"legacy harness dynamic_tools=false on non-local -> full", "anthropic", map[string]string{dynamicKey: "false"}, ToolSurfaceModeFull, true},
		{"tool_profile full on non-local", "anthropic", map[string]string{toolProfileKey: "full"}, ToolSurfaceModeFull, false},
		{"tool_profile standard on non-local", "anthropic", map[string]string{toolProfileKey: "standard"}, ToolSurfaceModeDynamic, false},
		{"tool_profile beats legacy dynamic_tools", "anthropic", map[string]string{toolProfileKey: "full", dynamicKey: "true"}, ToolSurfaceModeFull, false},
		{"legacy core_tools_only beats tool_profile", "anthropic", map[string]string{coreOnlyKey: "true", toolProfileKey: "full"}, ToolSurfaceModeCoreOnly, true},
		{"harness enum beats tool_profile", "anthropic", map[string]string{surfaceKey: "full", toolProfileKey: "minimal"}, ToolSurfaceModeFull, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := registryWith(t, tc.set)
			got, warn := resolveToolSurfaceMode(reg, tc.provider)
			if got != tc.wantMode {
				t.Errorf("mode = %q, want %q", got, tc.wantMode)
			}
			if tc.wantWarn && warn == "" {
				t.Errorf("expected deprecation warning, got empty")
			}
			if !tc.wantWarn && warn != "" {
				t.Errorf("unexpected warning: %q", warn)
			}
			if tc.wantWarn && !strings.Contains(warn, "tool_surface") {
				t.Errorf("deprecation warning %q does not mention tool_surface", warn)
			}
		})
	}
}

func TestToolSurfaceEnumRejectsUnknownValues(t *testing.T) {
	reg := registryWith(t, nil)
	for _, key := range []string{surfaceKey, flags.LLMLocalToolSurface} {
		err := reg.Set(flags.Human, key, "invalid_mode")
		if err == nil {
			t.Errorf("%s accepted invalid_mode", key)
			continue
		}
		for _, allowed := range []string{"full", "dynamic", "core_only"} {
			if !strings.Contains(err.Error(), allowed) {
				t.Errorf("%s error %q does not name allowed value %q", key, err.Error(), allowed)
			}
		}
	}
}

func TestToolSurfaceModesEndToEnd(t *testing.T) {
	schemaByName := func(req llm.Request) map[string]llm.ToolSchema {
		m := make(map[string]llm.ToolSchema, len(req.Tools))
		for _, s := range req.Tools {
			m[s.Name] = s
		}
		return m
	}

	t.Run("full omits discovery tools and offers extended tools", func(t *testing.T) {
		req := firstRequest(t, map[string]string{surfaceKey: "full"})
		names := offeredNames(req)
		if names["devcouncil_search_tools"] || names[tools.ActivateToolName] {
			t.Error("full mode should omit devcouncil_search_tools and devcouncil_activate_tools")
		}
		if !names["devcouncil_spawn_subagents"] {
			t.Error("full mode should offer extended tools such as devcouncil_spawn_subagents")
		}
		if strings.Contains(req.System, "Loading more tools:") {
			t.Error("full mode should omit toolDiscoverySection()")
		}
	})

	t.Run("core_only omits discovery tools, extended tools, discovery section, and extended batch lookups", func(t *testing.T) {
		req := firstRequest(t, map[string]string{surfaceKey: "core_only"})
		byName := schemaByName(req)
		for _, absent := range []string{"devcouncil_search_tools", tools.ActivateToolName, "devcouncil_spawn_subagents", "devcouncil_graph_query"} {
			if _, ok := byName[absent]; ok {
				t.Errorf("core_only mode should omit %s", absent)
			}
		}
		if strings.Contains(req.System, "Loading more tools:") {
			t.Error("core_only mode should omit toolDiscoverySection()")
		}
		batchDesc := byName[tools.BatchToolName].Description
		if !strings.Contains(batchDesc, "devcouncil_read_file") {
			t.Errorf("core_only batch description missing core lookup devcouncil_read_file: %s", batchDesc)
		}
		if strings.Contains(batchDesc, "devcouncil_graph_query") || strings.Contains(batchDesc, "devcouncil_code_dead") {
			t.Errorf("core_only batch description advertised extended lookup: %s", batchDesc)
		}
		// devcouncil_script is Extended and opt-in (harness.script_tool), so
		// core_only never offers it, even with the operator switch on.
		scriptReq := firstRequest(t, map[string]string{surfaceKey: "core_only", scriptKey: "on"})
		if _, ok := schemaByName(scriptReq)[tools.ScriptToolName]; ok {
			t.Error("core_only mode offered devcouncil_script, which is Extended")
		}
	})

	t.Run("conflicting legacy booleans resolve to core_only without dynamic discovery", func(t *testing.T) {
		req := firstRequest(t, map[string]string{coreOnlyKey: "true", dynamicKey: "true"})
		names := offeredNames(req)
		if names["devcouncil_search_tools"] || names[tools.ActivateToolName] || names["devcouncil_spawn_subagents"] {
			t.Error("conflicting legacy booleans should resolve to core_only and omit discovery/extended tools")
		}
		if strings.Contains(req.System, "Loading more tools:") {
			t.Error("conflicting legacy booleans should omit toolDiscoverySection()")
		}
	})
}

func TestTUIMidSessionToolSurfaceSwitch(t *testing.T) {
	doneTurn := func(msg string) replay.Turn {
		return replay.Turn{
			Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: msg}},
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: msg}}},
			StopReason: llm.StopEndTurn,
		}
	}
	p := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			doneTurn("turn 1 done"),
			doneTurn("turn 2 done"),
			doneTurn("turn 3 done"),
		},
	})
	h := tuiTurnHost(t, p, map[string]string{surfaceKey: "dynamic"})

	// Turn 1: dynamic mode.
	if err := h.Submit(context.Background(), "S1", "turn 1"); err != nil {
		t.Fatalf("turn 1 Submit: %v", err)
	}
	if !h.sessions["S1"].pipeline.IsDynamic() {
		t.Fatal("expected registry dynamic mode enabled in dynamic turn")
	}

	// Switch to core_only mid-session.
	if err := h.reg.Set(flags.Human, surfaceKey, "core_only"); err != nil {
		t.Fatalf("Set core_only: %v", err)
	}
	if err := h.Submit(context.Background(), "S1", "turn 2"); err != nil {
		t.Fatalf("turn 2 Submit: %v", err)
	}
	if h.sessions["S1"].pipeline.IsDynamic() {
		t.Fatal("expected registry dynamic mode reset to false after switching to core_only")
	}

	// Switch to full mid-session.
	if err := h.reg.Set(flags.Human, surfaceKey, "full"); err != nil {
		t.Fatalf("Set full: %v", err)
	}
	if err := h.Submit(context.Background(), "S1", "turn 3"); err != nil {
		t.Fatalf("turn 3 Submit: %v", err)
	}
	if h.sessions["S1"].pipeline.IsDynamic() {
		t.Fatal("expected registry dynamic mode false in full mode")
	}

	reqs := p.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	// Turn 1 (dynamic): discovery tools present, extended tools absent initially.
	t1 := offeredNames(reqs[0])
	if !t1[tools.ActivateToolName] || t1["devcouncil_spawn_subagents"] {
		t.Errorf("turn 1 (dynamic): activate=%v spawn=%v, want true/false", t1[tools.ActivateToolName], t1["devcouncil_spawn_subagents"])
	}
	// Turn 2 (core_only): discovery tools absent, extended tools absent, no discovery prompt section.
	t2 := offeredNames(reqs[1])
	if t2[tools.ActivateToolName] || t2["devcouncil_spawn_subagents"] {
		t.Errorf("turn 2 (core_only): activate=%v spawn=%v, want false/false", t2[tools.ActivateToolName], t2["devcouncil_spawn_subagents"])
	}
	if strings.Contains(reqs[1].System, "Loading more tools:") {
		t.Error("turn 2 (core_only) still carried toolDiscoverySection()")
	}
	// Turn 3 (full): discovery tools absent, extended tools present.
	t3 := offeredNames(reqs[2])
	if t3[tools.ActivateToolName] || !t3["devcouncil_spawn_subagents"] {
		t.Errorf("turn 3 (full): activate=%v spawn=%v, want false/true", t3[tools.ActivateToolName], t3["devcouncil_spawn_subagents"])
	}
}
