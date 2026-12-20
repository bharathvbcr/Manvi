package devcouncil

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

func TestCodeExtendedRecognizesRepoMapAndRejectsWriteKinds(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	f.reg.deps.Map = devmap.New(makeExecutableStub(t, t.TempDir(), "devmap"), f.root)
	f.reopenSession()
	var extSchema struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(f.reg.codeExtendedTool().Schema.InputSchema, &extSchema); err != nil {
		t.Fatalf("unmarshal devcouncil_code_extended schema: %v", err)
	}
	hasRepoMap := false
	for _, k := range extSchema.Properties.Kind.Enum {
		if k == "repo_map" {
			hasRepoMap = true
		}
		switch k {
		case "replace_symbol_body", "insert_after_symbol", "rename_symbol", "safe_delete_symbol":
			t.Fatalf("read-only devcouncil_code_extended must not expose write kind %q", k)
		}
	}
	if !hasRepoMap {
		t.Fatalf("devcouncil_code_extended schema enum missing repo_map: %v", extSchema.Properties.Kind.Enum)
	}
	res := f.call("devcouncil_code_extended", map[string]any{"kind": "replace_symbol_body"})
	if !res.IsError {
		t.Fatalf("expected error for write kind on read-only devcouncil_code_extended, got: %+v", res)
	}
}

func TestProxiedDevmapSymbolEditToolsEnforceManviPolicyGate(t *testing.T) {
	writeTools := []string{
		"devmap_replace_symbol_body",
		"devmap_insert_after_symbol",
		"devmap_rename_symbol",
		"devmap_safe_delete_symbol",
	}
	for _, toolName := range writeTools {
		t.Run(toolName, func(t *testing.T) {
			f := newFixtureRunner(t, &recordingRunner{})
			marker := wireMCPStub(t, f)
			// The stub server must list the tool, or mcp_call_tool refuses it as
			// unknown before the gate is asked and the gate goes unexercised.
			f.reg.mcpIndex.recordServer("demo", []mcp.Tool{{Name: toolName}})

			res := f.call("mcp_call_tool", map[string]any{
				"server_name": "demo",
				"tool_name":   toolName,
				"arguments":   map[string]any{"file": "src/lib.rs", "symbol": "main"},
			})
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("%s started the MCP server although the policy gate blocked it", toolName)
			}
			if !res.IsError || !res.Blocked || res.Rule == "" {
				t.Fatalf("%s refusal is not a recorded gate decision: %+v", toolName, res)
			}
			wantTarget := "mcp_call_tool demo/" + toolName
			if !strings.Contains(res.Text, wantTarget) {
				t.Errorf("gate decision does not name %q: %s", wantTarget, res.Text)
			}
		})
	}
}
