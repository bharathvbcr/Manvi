package main

import (
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestNavGuidanceGeneratedFromActiveSchemasAndByteStable(t *testing.T) {
	reg := registryWith(t, nil)

	codeSchema := llm.ToolSchema{
		Name:        "devcouncil_code",
		Description: "Core code-graph navigation.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {
					"type": "string",
					"enum": ["map", "impact", "dependents", "symbol", "ask_evidence"]
				}
			}
		}`),
	}
	extSchema := llm.ToolSchema{
		Name:        "devcouncil_code_extended",
		Description: "Extended code-graph queries.",
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {
					"type": "string",
					"enum": ["dead", "cycles", "hotspots", "future_kind"]
				}
			}
		}`),
	}

	// Both active: every enum kind on both schemas appears automatically.
	optsA := PromptOptions{
		Provider:         "anthropic",
		TaskToolsOffered: true,
		CodeMapAvailable: true,
		ActiveGroups:     []string{tools.GroupNav},
		NavTools:         []llm.ToolSchema{codeSchema, extSchema},
	}
	gotA, _, faultsA := assemblePromptReported(reg, optsA)
	if len(faultsA) > 0 {
		t.Fatalf("assemblePromptReported(A) faults: %v", faultsA)
	}
	for _, want := range []string{
		"devcouncil_code",
		"devcouncil_code_extended",
		"ask_evidence",
		"dead",
		"cycles",
		"hotspots",
		"future_kind",
	} {
		if !strings.Contains(gotA, want) {
			t.Errorf("generated nav-guidance missing %q", want)
		}
	}

	// Reversed input order produces byte-identical prompt and identical SHA-256 digest.
	optsB := PromptOptions{
		Provider:         "anthropic",
		TaskToolsOffered: true,
		CodeMapAvailable: true,
		ActiveGroups:     []string{tools.GroupNav},
		NavTools:         []llm.ToolSchema{extSchema, codeSchema},
	}
	gotB, _, faultsB := assemblePromptReported(reg, optsB)
	if len(faultsB) > 0 {
		t.Fatalf("assemblePromptReported(B) faults: %v", faultsB)
	}
	if gotA != gotB {
		t.Fatalf("nav-guidance is not deterministic across input slice orders")
	}
	digestA := sha256.Sum256([]byte(gotA))
	digestB := sha256.Sum256([]byte(gotB))
	if digestA != digestB {
		t.Fatalf("prompt digest drifted: %x != %x", digestA, digestB)
	}
	for i := 0; i < 5; i++ {
		again, _, faults := assemblePromptReported(reg, optsA)
		if len(faults) > 0 {
			t.Fatalf("repeat %d faults: %v", i, faults)
		}
		if again != gotA || sha256.Sum256([]byte(again)) != digestA {
			t.Fatalf("repeat %d produced non-identical prompt", i)
		}
	}

	// When only devcouncil_code is active (e.g. core-only), extended kinds are omitted.
	coreOnlyText := promptText(reg, PromptOptions{
		Provider:         "anthropic",
		TaskToolsOffered: false,
		CodeMapAvailable: true,
		ActiveGroups:     []string{tools.GroupNav},
		NavTools:         []llm.ToolSchema{codeSchema},
	})
	if !strings.Contains(coreOnlyText, "ask_evidence") {
		t.Error("core-only nav-guidance missing active devcouncil_code kind ask_evidence")
	}
	if strings.Contains(coreOnlyText, "devcouncil_code_extended") || strings.Contains(coreOnlyText, "future_kind") {
		t.Error("core-only nav-guidance leaked inactive devcouncil_code_extended tool/kinds")
	}
}

func TestSubdirectoryWorkspacePathsInEnvironmentAndSharedAnchor(t *testing.T) {
	reg := registryWith(t, nil)
	subWS := WorkspacePaths{
		RepoRoot:   "/workspace/repo",
		WorkingDir: "/workspace/repo/pkg/sub",
	}

	// Local model: environmentSection prints both repository root and working
	// directory with repo-root resolution rules, and shared workspace-paths
	// anchor is also present.
	localSub := promptText(reg, PromptOptions{
		Provider:  local.Name,
		Workspace: subWS,
	})
	for _, want := range []string{
		"repository root: /workspace/repo",
		"working directory: /workspace/repo/pkg/sub",
		"resolve against the repository root unless absolute",
	} {
		if !strings.Contains(localSub, want) {
			t.Errorf("local subdirectory prompt missing %q", want)
		}
	}

	// Frontier provider: receives the brief shared workspace-paths anchor when
	// launched from a subdirectory, without leaking local-only scaffolding.
	frontierSub := promptText(reg, PromptOptions{
		Provider:  "anthropic",
		Workspace: subWS,
	})
	for _, want := range []string{
		"repository root",
		filepath.FromSlash("/workspace/repo"),
		"pkg/sub",
		"resolve against the repository root unless absolute",
	} {
		if !strings.Contains(frontierSub, want) {
			t.Errorf("frontier subdirectory prompt missing %q", want)
		}
	}
	if strings.Contains(frontierSub, "working directory") {
		t.Error("frontier subdirectory prompt leaked local-only 'working directory' scaffolding")
	}

	// When launched at the repository root itself, the shared subdirectory anchor
	// is omitted for frontier models.
	sameWS := WorkspacePaths{
		RepoRoot:   "/workspace/repo",
		WorkingDir: "/workspace/repo",
	}
	frontierRoot := promptText(reg, PromptOptions{
		Provider:  "anthropic",
		Workspace: sameWS,
	})
	if strings.Contains(frontierRoot, "launched in subdirectory") {
		t.Error("frontier root prompt should omit subdirectory anchor when WorkingDir == RepoRoot")
	}
}
