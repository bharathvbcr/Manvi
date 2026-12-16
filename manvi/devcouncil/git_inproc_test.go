package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInProcGitDifferentialOracle compares in-process CaptureBaseline and
// scopedDiff byte-for-byte against the cold git CLI oracle across tracked,
// untracked, deleted, renamed, binary, ignored, packed-object, and
// linked-worktree repositories.
func TestInProcGitDifferentialOracle(t *testing.T) {
	ctx := context.Background()

	runScenario := func(t *testing.T, root string) {
		t.Helper()
		r := benchRegistry(root)

		// Capture baseline in-process and verify tree ID matches cold git oracle.
		beforeSpawns := procSpawns.Load()
		b := r.CaptureBaseline(ctx)
		captureSpawns := procSpawns.Load() - beforeSpawns
		if !b.Captured() {
			t.Fatalf("CaptureBaseline failed: %+v", b)
		}
		if captureSpawns != 0 {
			t.Fatalf("CaptureBaseline spawned %d processes, want 0", captureSpawns)
		}

		coldTree, err := r.worktreeTree(ctx, false)
		if err != nil {
			t.Fatalf("cold worktreeTree: %v", err)
		}
		if b.Tree != coldTree {
			t.Fatalf("in-process tree %s != cold git tree %s", b.Tree, coldTree)
		}

		// Apply diverse turn mutations.
		write(t, root, "tracked.go", "package p\n\nfunc F() int { return 42 }\n")
		write(t, root, "untracked.go", "package p\n\nfunc New() {}\n")
		if err := os.Remove(filepath.Join(root, "deleted.go")); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(root, "rename_src.txt"), filepath.Join(root, "rename_dst.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "bin.dat"), []byte{0x00, 0xff, 0x10, 0x20}, 0o600); err != nil {
			t.Fatal(err)
		}
		write(t, root, "noeol.txt", "line without eol\n")
		write(t, root, "ignored_dir/skip.tmp", "should be ignored\n")

		paths := []string{
			"tracked.go",
			"untracked.go",
			"deleted.go",
			"rename_src.txt",
			"rename_dst.txt",
			"bin.dat",
			"noeol.txt",
			"ignored_dir/skip.tmp",
		}

		diffSpawnsBefore := procSpawns.Load()
		gotDiff, gotNotes, err := r.scopedDiff(ctx, paths, b)
		diffSpawns := procSpawns.Load() - diffSpawnsBefore
		if err != nil {
			t.Fatalf("in-process scopedDiff: %v", err)
		}
		if diffSpawns != 0 {
			t.Fatalf("in-process scopedDiff spawned %d processes, want 0", diffSpawns)
		}

		// Cold git CLI oracle: drop both inproc and seed.
		wantDiff, wantNotes, err := r.scopedDiff(ctx, paths, Baseline{Tree: b.Tree})
		if err != nil {
			t.Fatalf("cold oracle scopedDiff: %v", err)
		}
		if gotDiff != wantDiff {
			t.Fatalf("in-process diff != cold git diff\n--- WANT ---\n%s\n--- GOT ---\n%s", wantDiff, gotDiff)
		}
		if len(gotNotes) != len(wantNotes) {
			t.Fatalf("notes mismatch: got %v, want %v", gotNotes, wantNotes)
		}
		if strings.Contains(gotDiff, "ignored_dir/skip.tmp") {
			t.Fatalf("ignored file leaked into diff:\n%s", gotDiff)
		}
	}

	setupBaseRepo := func(t *testing.T, pack bool) string {
		t.Helper()
		root := benchRepo(t, 20, 0, 0)
		write(t, root, ".gitignore", "ignored_dir/\n*.bak\n")
		write(t, root, "tracked.go", "package p\n\nfunc F() int { return 1 }\n")
		write(t, root, "deleted.go", "package p\n\nfunc Old() {}\n")
		write(t, root, "rename_src.txt", "rename payload line 1\nrename payload line 2\n")
		if err := os.WriteFile(filepath.Join(root, "bin.dat"), []byte{0x00, 0x01, 0x02, 0x03}, 0o600); err != nil {
			t.Fatal(err)
		}
		write(t, root, "noeol.txt", "line without eol")
		gitIn(t, root, "add", "-A")
		gitIn(t, root, "commit", "-qm", "oracle fixture")
		if pack {
			gitIn(t, root, "gc", "-q", "--aggressive")
		}
		return root
	}

	t.Run("standard_repo", func(t *testing.T) {
		root := setupBaseRepo(t, false)
		runScenario(t, root)
	})

	t.Run("packed_repo_gc", func(t *testing.T) {
		root := setupBaseRepo(t, true)
		runScenario(t, root)
	})

	t.Run("linked_worktree", func(t *testing.T) {
		mainRoot := setupBaseRepo(t, false)
		wtRoot := filepath.Join(t.TempDir(), "wt")
		gitIn(t, mainRoot, "worktree", "add", "-q", "-b", "wt-branch", wtRoot)
		runScenario(t, wtRoot)
	})

	t.Run("exotic_gitattributes_falls_back_to_git", func(t *testing.T) {
		root := setupBaseRepo(t, false)
		write(t, root, ".gitattributes", "*.go text eol=lf\n")
		r := benchRegistry(root)
		before := procSpawns.Load()
		b := r.CaptureBaseline(ctx)
		spawns := procSpawns.Load() - before
		if !b.Captured() {
			t.Fatalf("CaptureBaseline failed on .gitattributes repo: %+v", b)
		}
		if spawns == 0 {
			t.Fatalf("expected .gitattributes repo to fall back to git CLI, got 0 spawns")
		}
	})

	t.Run("global_autocrlf_falls_back_to_git", func(t *testing.T) {
		globalCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(globalCfg, []byte("[core]\n\tautocrlf = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		root := setupBaseRepo(t, false)
		gitIn(t, root, "config", "--unset", "core.autocrlf")
		wtRoot := filepath.Join(t.TempDir(), "wt")
		gitIn(t, root, "worktree", "add", "-q", "-b", "wt-crlf", wtRoot)
		r := benchRegistry(wtRoot)
		before := procSpawns.Load()
		b := r.CaptureBaseline(ctx)
		spawns := procSpawns.Load() - before
		if !b.Captured() {
			t.Fatalf("CaptureBaseline failed with global core.autocrlf=true: %+v", b)
		}
		if spawns == 0 {
			t.Fatalf("expected global core.autocrlf=true repo to fall back to git CLI, got 0 spawns")
		}
		coldTree, err := r.worktreeTree(ctx, false)
		if err != nil {
			t.Fatalf("cold worktreeTree: %v", err)
		}
		if b.Tree != coldTree {
			t.Fatalf("fallback tree %s != cold git tree %s", b.Tree, coldTree)
		}
	})
}
