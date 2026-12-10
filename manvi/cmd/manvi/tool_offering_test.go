package main

import (
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The operator settings that choose which tool schemas a turn offers. They are
// written as literals on purpose: a key the catalogue does not define fails the
// registry load, which is the failure these tests should show before the keys
// exist.
const (
	coreOnlyKey = "harness.core_tools_only"
	dynamicKey  = "harness.dynamic_tools"
	batchKey    = "harness.batch_tool"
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

// Every provider defaults to dynamic activation with a compact manifest, and
// setting harness.dynamic_tools=false disables dynamic mode and hides
// discovery tools. Observed from the request the model was sent.
func TestOperatorSettingsReachTheOfferedSchemas(t *testing.T) {
	dyn := firstRequest(t, nil)
	dynNames := offeredNames(dyn)
	if !dynNames[tools.BatchToolName] || !dynNames[tools.ActivateToolName] {
		t.Fatalf("the default dynamic surface lost a required tool: batch=%v activate=%v",
			dynNames[tools.BatchToolName], dynNames[tools.ActivateToolName])
	}
	for _, deferred := range []string{"devcouncil_spawn_subagents", "devcouncil_dev_inspect", "devcouncil_git_status", tools.SearchToolName} {
		if dynNames[deferred] {
			t.Errorf("default dynamic surface should exclude %s up front", deferred)
		}
	}
	if !strings.Contains(dyn.System, "Deferred tools (group: names):") {
		t.Error("default dynamic surface did not inject the compact deferred-tool manifest")
	}

	full := firstRequest(t, map[string]string{dynamicKey: "false"})
	fullNames := offeredNames(full)
	if !fullNames[tools.BatchToolName] || !fullNames["devcouncil_spawn_subagents"] || !fullNames["devcouncil_git_status"] {
		t.Fatalf("harness.dynamic_tools=false did not restore full surface: batch=%v spawn=%v git=%v",
			fullNames[tools.BatchToolName], fullNames["devcouncil_spawn_subagents"], fullNames["devcouncil_git_status"])
	}
	if fullNames[tools.ActivateToolName] || fullNames[tools.SearchToolName] {
		t.Errorf("harness.dynamic_tools=false should hide discovery tools, got activate=%v search=%v",
			fullNames[tools.ActivateToolName], fullNames[tools.SearchToolName])
	}
	if strings.Contains(full.System, "Deferred tools (group: names):") || strings.Contains(full.System, tools.ActivateToolName) {
		t.Error("harness.dynamic_tools=false left the compact manifest or discovery instructions in the prompt")
	}

	t.Run("core only", func(t *testing.T) {
		req := firstRequest(t, map[string]string{coreOnlyKey: "true", dynamicKey: "false"})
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
		req := firstRequest(t, map[string]string{"llm.local.core_tools_only": "true", dynamicKey: "false"})
		if len(req.Tools) != len(full.Tools) {
			t.Fatalf("a local-only setting changed a non-local offer: %d vs %d", len(req.Tools), len(full.Tools))
		}
	})
}

// harness.batch_tool=off withholds devcouncil_batch and with it the prompt's
// batch line and the serial-lookup rule, which only fires while a batch is
// offered.
func TestBatchToolSwitchWithholdsTheToolTheLineAndTheRule(t *testing.T) {
	on := firstRequest(t, nil)
	if !offeredNames(on)[tools.BatchToolName] || !strings.Contains(on.System, "devcouncil_batch") {
		t.Fatal("the default turn does not offer the batch tool and name it in the prompt")
	}

	set := map[string]string{batchKey: "off"}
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
	if len(off.Tools) != len(on.Tools)-2 {
		t.Errorf("off withheld %d tools, want exactly the batch tool and the script tool", len(on.Tools)-len(off.Tools))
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

// The three settings change what the agent can reach, so a repository config
// the agent can write may not set them.
func TestToolOfferingSettingsAreRefusedFromTheRepository(t *testing.T) {
	for _, key := range []string{coreOnlyKey, dynamicKey, batchKey} {
		t.Run(key, func(t *testing.T) {
			isolatedUserConfig(t)
			dir := t.TempDir()
			value := "true"
			if key == batchKey {
				value = "off"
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

	pipeline.SyncDynamicMode(true)
	manifest := pipeline.InactiveManifest()
	if manifest == "" {
		t.Fatal("expected non-empty compact manifest in dynamic mode")
	}
	manifestTokens := prompt.EstimateTokens(manifest)
	t.Logf("compact manifest: %d bytes, ~%d tokens", len(manifest), manifestTokens)
	if manifestTokens >= 300 {
		t.Fatalf("compact manifest is %d tokens, exceeds 300-token guardrail:\n%s", manifestTokens, manifest)
	}
	if _, err := pipeline.Activate("devcouncil_git_status"); err != nil {
		t.Fatal(err)
	}
	// Simulating a second TUI turn: SyncDynamicMode(true) must retain activated tools.
	pipeline.SyncDynamicMode(true)
	foundGit := false
	for _, s := range pipeline.ActiveSchemas() {
		if s.Name == "devcouncil_git_status" {
			foundGit = true
		}
	}
	if !foundGit {
		t.Fatal("SyncDynamicMode(true) did not retain devcouncil_git_status across turns")
	}
}
