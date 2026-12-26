package devcouncil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/gitversion"
)

func TestProvisionWorktreeWritesRelativePointerAndSurvivesRelocation(t *testing.T) {
	if !gitversion.SupportsRelativeWorktreePaths(context.Background(), t.TempDir()) {
		t.Skip("installed git is older than 2.48")
	}

	// The lease path comes back resolved, and the test moves its parent and
	// follows the relative path, so both must be spelled the same way.
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldParent := filepath.Join(outer, "mount-a")
	newParent := filepath.Join(outer, "mount-b")
	oldRepo := filepath.Join(oldParent, "repo")
	if err := os.MkdirAll(oldRepo, 0o750); err != nil {
		t.Fatal(err)
	}

	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, out)
		}
		return string(out)
	}

	run(oldRepo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(oldRepo, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(oldRepo, "add", "README.md")
	run(oldRepo, "commit", "-m", "init")

	coord := &GitWorktreeCoordinator{
		Root:          oldRepo,
		WaylodeLayout: true,
	}
	lease, err := coord.ProvisionWorktree(context.Background(), "reloc-lane")
	if err != nil {
		t.Fatalf("ProvisionWorktree failed: %v", err)
	}

	dotGitBytes, err := os.ReadFile(filepath.Join(lease.Path, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	dotGit := strings.TrimSpace(string(dotGitBytes))
	target, ok := strings.CutPrefix(dotGit, "gitdir: ")
	if !ok {
		t.Fatalf("expected gitdir pointer in .git, got %q", dotGit)
	}
	if filepath.IsAbs(target) {
		t.Fatalf("expected relative gitdir pointer on Git >= 2.48, got %q", target)
	}

	// Ensure shared .git/config was not mutated with worktree.useRelativePaths.
	cfgBytes, err := os.ReadFile(filepath.Join(oldRepo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgBytes), "useRelativePaths") {
		t.Fatalf("shared .git/config must not be mutated with worktree.useRelativePaths:\n%s", string(cfgBytes))
	}

	// Relocate parent directory and verify Git commands work immediately.
	relWt, err := filepath.Rel(oldParent, lease.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(oldParent, newParent); err != nil {
		t.Fatal(err)
	}
	newWt := filepath.Join(newParent, relWt)
	if out := strings.TrimSpace(run(newWt, "rev-parse", "--is-inside-work-tree")); out != "true" {
		t.Fatalf("expected relocated worktree to be valid git work tree, got %q", out)
	}
}
