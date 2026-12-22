package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Completion and the file viewer have to agree on what a relative path is
// relative to, including when manvi was started below the workspace root.
func TestFileCompletionIsRelativeToTheWorkspaceRoot(t *testing.T) {
	ws := t.TempDir()
	sub := filepath.Join(ws, "pkg", "inner")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "top.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	h := &harnessHost{workspaceRootOverride: ws}
	got := h.Files("top")
	if !slices.Contains(got, "top.txt") {
		t.Fatalf("Files = %v, want the workspace-relative top.txt", got)
	}
	if _, err := h.ReadWorkspaceFile(got[0], 64); err != nil {
		t.Fatalf("a suggested path cannot be viewed: %v", err)
	}
}
