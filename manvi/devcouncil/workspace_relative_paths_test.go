package devcouncil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseGitMajorMinor(t *testing.T) {
	tests := []struct {
		raw       string
		wantMaj   int
		wantMin   int
		wantOK    bool
		wantRelWT bool
	}{
		{"git version 2.48.0", 2, 48, true, true},
		{"git version 2.56.1\n", 2, 56, true, true},
		{"git version 2.48.1.windows.1", 2, 48, true, true},
		{"git version 3.0.0", 3, 0, true, true},
		{"git version 2.47.9", 2, 47, true, false},
		{"git version 2.39.3 (Apple Git-146)", 2, 39, true, false},
		{"hub version 2.48.0", 0, 0, false, false},
		{"", 0, 0, false, false},
	}
	for _, tc := range tests {
		maj, min, ok := parseGitMajorMinor(tc.raw)
		if ok != tc.wantOK || maj != tc.wantMaj || min != tc.wantMin {
			t.Errorf("parseGitMajorMinor(%q) = (%d, %d, %v), want (%d, %d, %v)",
				tc.raw, maj, min, ok, tc.wantMaj, tc.wantMin, tc.wantOK)
		}
		gotRel := ok && (maj > 2 || (maj == 2 && min >= 48))
		if gotRel != tc.wantRelWT {
			t.Errorf("relative worktree gate(%q) = %v, want %v", tc.raw, gotRel, tc.wantRelWT)
		}
	}
}

func TestProvisionWorktreeUsesRelativeGitdirOnGit248Plus(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o750); err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run(repo, "init", "-q")
	run(repo, "config", "user.name", "Test")
	run(repo, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(repo, "add", "README.md")
	run(repo, "commit", "-q", "-m", "init")

	if !gitSupportsRelativeWorktreePaths(ctx, repo) {
		t.Skip("installed git is older than 2.48")
	}

	coord := &GitWorktreeCoordinator{
		Root:          repo,
		WaylodeLayout: true,
	}
	lease, err := coord.ProvisionWorktree(ctx, "rel-check")
	if err != nil {
		t.Fatalf("ProvisionWorktree failed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = coord.ReleaseWorktree(ctx, lease, false)
	})

	dotGitBytes, err := os.ReadFile(filepath.Join(lease.Path, ".git"))
	if err != nil {
		t.Fatalf("read worktree .git: %v", err)
	}
	line := strings.TrimSpace(string(dotGitBytes))
	target, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok {
		t.Fatalf("unexpected .git contents: %q", line)
	}
	if filepath.IsAbs(target) {
		t.Fatalf("expected relative gitdir pointer on git >= 2.48, got absolute %q", target)
	}
}
