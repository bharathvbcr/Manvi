package devcouncil

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

func TestForWorktreeRequiresExplicitNonSharedArtifactsAndMCP(t *testing.T) {
	f := newFixture(t)
	parentArt, err := artifacts.NewStoreUnder(f.root, filepath.Join(".devcouncil", "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	parentMCP := mcp.NewManager(f.root)
	t.Cleanup(parentMCP.CloseAll)
	f.reg.deps.Artifacts = parentArt
	f.reg.deps.MCP = parentMCP

	wtRoot := t.TempDir()
	parentGate := f.reg.Gate()
	wtGate := &gate.Gate{
		Flags:      parentGate.Flags,
		Ledger:     parentGate.Ledger,
		Root:       wtRoot,
		Subsystems: parentGate.Subsystems,
		Matcher:    parentGate.Matcher,
	}
	wtArt, err := artifacts.NewStoreUnder(wtRoot, filepath.Join(".devcouncil", "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	wtMCP := mcp.NewManager(wtRoot)
	t.Cleanup(wtMCP.CloseAll)

	cases := []struct {
		name    string
		deps    WorktreeDeps
		wantErr string
	}{
		{
			name:    "missing artifacts and artifactsErr",
			deps:    WorktreeDeps{Root: wtRoot, Gate: wtGate, MCP: wtMCP},
			wantErr: "nil worktree artifact store",
		},
		{
			name:    "shared parent artifacts",
			deps:    WorktreeDeps{Root: wtRoot, Gate: wtGate, Artifacts: parentArt, MCP: wtMCP},
			wantErr: "artifact store must not be shared with parent",
		},
		{
			name:    "missing MCP",
			deps:    WorktreeDeps{Root: wtRoot, Gate: wtGate, Artifacts: wtArt},
			wantErr: "nil worktree MCP manager",
		},
		{
			name:    "shared parent MCP",
			deps:    WorktreeDeps{Root: wtRoot, Gate: wtGate, Artifacts: wtArt, MCP: parentMCP},
			wantErr: "MCP manager must not be shared with parent",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.reg.ForWorktree(tc.deps); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("ForWorktree(%s) err = %v, want substring %q", tc.name, err, tc.wantErr)
			}
		})
	}

	// Carrying ArtifactsErr without Artifacts is permitted (fail-closed state dir).
	errChild, err := f.reg.ForWorktree(WorktreeDeps{
		Root:         wtRoot,
		Gate:         wtGate,
		ArtifactsErr: errors.New("refused state dir"),
		MCP:          wtMCP,
	})
	if err != nil {
		t.Fatalf("ForWorktree with ArtifactsErr failed: %v", err)
	}
	if errChild.deps.Artifacts != nil || errChild.deps.ArtifactsErr == nil {
		t.Fatalf("errChild artifacts = (%v, %v), want (nil, non-nil)", errChild.deps.Artifacts, errChild.deps.ArtifactsErr)
	}

	// Distinct worktree-scoped Artifacts and MCP succeed and never carry over parent deps.
	child, err := f.reg.ForWorktree(WorktreeDeps{
		Root:      wtRoot,
		Gate:      wtGate,
		Artifacts: wtArt,
		MCP:       wtMCP,
	})
	if err != nil {
		t.Fatalf("ForWorktree with explicit worktree deps failed: %v", err)
	}
	if child.deps.Artifacts != wtArt || child.deps.MCP != wtMCP || child.deps.Root != wtRoot {
		t.Fatalf("child deps not re-rooted: root=%q art=%p mcp=%p", child.deps.Root, child.deps.Artifacts, child.deps.MCP)
	}
}
