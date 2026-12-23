package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

func TestHarnessHostReadWorkspaceFileContainmentAndBounds(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	// Normal nested file.
	if err := os.MkdirAll(filepath.Join(ws, "pkg"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "pkg", "hello.go"), []byte("package pkg\nfunc Hi() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Oversized file.
	big := strings.Repeat("0123456789abcdef\n", 100)
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	// Binary file.
	if err := os.WriteFile(filepath.Join(ws, "bin.dat"), []byte{'E', 'L', 'F', 0, 1, 2, 3}, 0o600); err != nil {
		t.Fatal(err)
	}
	// Outside target for traversal, symlink, and hardlink tests.
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(ws, "escape-link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outsideFile, filepath.Join(ws, "hardlink-trap.txt")); err != nil {
		t.Fatal(err)
	}

	h := &harnessHost{workspaceRootOverride: ws}

	// 1. Normal relative read.
	res, err := h.ReadWorkspaceFile("pkg/hello.go", 4096)
	if err != nil {
		t.Fatalf("ReadWorkspaceFile(pkg/hello.go): %v", err)
	}
	if res.Path != "pkg/hello.go" || !strings.Contains(res.Content, "func Hi()") || res.Truncated || res.Binary {
		t.Fatalf("unexpected normal read result: %+v", res)
	}

	// 2. Bounded read of oversized file sets Truncated=true and caps Content.
	res, err = h.ReadWorkspaceFile("big.txt", 128)
	if err != nil {
		t.Fatalf("ReadWorkspaceFile(big.txt): %v", err)
	}
	if !res.Truncated || int64(len(res.Content)) != 128 || res.Size != int64(len(big)) {
		t.Fatalf("expected truncated 128/%d read, got truncated=%v len=%d size=%d", len(big), res.Truncated, len(res.Content), res.Size)
	}

	// 3. Binary file sets Binary=true and returns no raw bytes.
	res, err = h.ReadWorkspaceFile("bin.dat", 4096)
	if err != nil {
		t.Fatalf("ReadWorkspaceFile(bin.dat): %v", err)
	}
	if !res.Binary || res.Content != "" || res.Size != 7 {
		t.Fatalf("unexpected binary result: %+v", res)
	}

	// 4. Containment refusals: traversal, outside abs path, file symlink, dir symlink, directory, hardlink trap.
	refused := []struct {
		name string
		path string
	}{
		{"dotdot", "../secret.txt"},
		{"outside-abs", outsideFile},
		{"file-symlink", "escape-link.txt"},
		{"dir-symlink", "escape-dir/secret.txt"},
		{"directory", "pkg"},
		{"hardlink-trap", "hardlink-trap.txt"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := h.ReadWorkspaceFile(tc.path, 4096); !errors.Is(err, treefile.ErrRefused) {
				t.Fatalf("ReadWorkspaceFile(%q) err = %v, want treefile.ErrRefused", tc.path, err)
			}
		})
	}
}

func TestHarnessHostReadArtifact(t *testing.T) {
	ws := t.TempDir()
	store, err := newArtifactStoreFor(ws)
	if err != nil {
		t.Fatalf("newArtifactStoreFor: %v", err)
	}
	if _, err := store.Create("design/plan.md", "# Architecture\nDetails here.\n", artifacts.Metadata{Summary: "plan"}); err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	h := &harnessHost{workspaceRootOverride: ws}
	res, err := h.ReadArtifact("design/plan.md", 4096)
	if err != nil {
		t.Fatalf("ReadArtifact: %v", err)
	}
	if !res.IsArtifact || res.Path != "design/plan.md" || !strings.Contains(res.Content, "# Architecture") {
		t.Fatalf("unexpected artifact result: %+v", res)
	}
	if !strings.Contains(res.ArtifactMeta, "rev 1") {
		t.Fatalf("expected revision in ArtifactMeta, got %q", res.ArtifactMeta)
	}

	// Bounded cap on artifact read.
	trunc, err := h.ReadArtifact("design/plan.md", 10)
	if err != nil {
		t.Fatalf("ReadArtifact capped: %v", err)
	}
	if !trunc.Truncated || len(trunc.Content) != 10 {
		t.Fatalf("expected truncated 10-byte artifact, got truncated=%v len=%d", trunc.Truncated, len(trunc.Content))
	}

	// Escaping artifact name must be refused.
	if _, err := h.ReadArtifact("../escape.md", 4096); err == nil {
		t.Fatal("expected escaping artifact name to fail")
	}
}

// A suggestion is a path the viewer and the agent's file tools resolve, and both
// start at the workspace root, wherever in it the session was started.
func TestHarnessHostSuggestsFilesTheViewerOpens(t *testing.T) {
	ws := t.TempDir()
	for name, content := range map[string]string{"notes.md": "root", "pkg/notes.md": "pkg", "pkg/sub/notes.md": "sub"} {
		path := filepath.Join(ws, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := &harnessHost{workspaceRootOverride: ws}
	want := []string{"notes.md", "pkg/notes.md", "pkg/sub/notes.md"}
	for _, start := range []string{".", "pkg", "pkg/sub"} {
		t.Chdir(filepath.Join(ws, start))
		got := h.Files("notes")
		if !slices.Equal(got, want) {
			t.Errorf("started in %s: suggests %q, want %q", start, got, want)
		}
		for _, name := range got {
			if res, err := h.ReadWorkspaceFile(name, 0); err != nil || res.Path != name {
				t.Errorf("started in %s: %s opens %q, %v", start, name, res.Path, err)
			}
		}
	}
}
