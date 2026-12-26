package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestServeGitSelection(t *testing.T) {
	t.Run("root check", func(t *testing.T) {
		hp.Taken(t, "git", func(root string) error {
			_, err := CanonicalWorktree(context.Background(), root)
			return err
		})
	})
	t.Run("read", func(t *testing.T) {
		hp.Taken(t, "git", func(root string) error {
			_, err := ResolveCommit(context.Background(), root, "HEAD")
			return err
		})
	})
	t.Run("apply", func(t *testing.T) {
		hp.Taken(t, "git", func(root string) error {
			file := filepath.Join(root, "a.txt")
			if err := os.WriteFile(file, []byte("a\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			patch := "--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-a\n+b\n"
			return applyGitPatch(context.Background(), root, patch, []string{"a.txt"})
		})
	})
}

// A folder of a request that reads as two folders is refused.
func TestARequestFolderThatReadsTwoWays(t *testing.T) {
	named, led := hp.Repo(t), hp.Repo(t)
	if err := os.Mkdir(filepath.Join(led, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(led, "sub"), filepath.Join(named, "link")); err != nil {
		t.Fatal(err)
	}
	if root, err := CanonicalWorktree(context.Background(), named+"/link/.."); err == nil {
		t.Errorf("taken as %s", root)
	}
}

// The repository is the request's, however many one process serves, and every
// checkout of it counts.
func TestServeGitSelectionByRequest(t *testing.T) {
	installed := hp.Installed(t, "git")
	ask := func(t *testing.T, root string, standIn hp.StandIn, dirs ...string) {
		t.Helper()
		hp.SetPath(t, append(dirs, installed)...)
		if _, err := CanonicalWorktree(context.Background(), root); err != nil {
			t.Error(err)
		}
		standIn.Untouched(t)
	}
	first, second := hp.Repo(t), hp.Repo(t)
	linked := filepath.Join(filepath.Dir(hp.Repo(t)), "linked")
	hp.Git(t, first, "worktree", "add", "-q", "--detach", linked)
	inFirst := hp.NewStandIn(t, filepath.Join(first, "bin"), "git")
	inSecond := hp.NewStandIn(t, filepath.Join(second, "bin"), "git")
	inLinked := hp.NewStandIn(t, filepath.Join(linked, "bin"), "git")

	t.Run("two repositories", func(t *testing.T) {
		ask(t, first, inFirst, inFirst.Dir)
		ask(t, second, inSecond, inSecond.Dir)
	})
	t.Run("main checkout from a linked one", func(t *testing.T) { ask(t, linked, inFirst, inFirst.Dir) })
	t.Run("linked checkout from the main one", func(t *testing.T) { ask(t, first, inLinked, inLinked.Dir) })
	t.Run("link into the repository", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "bin")
		if err := os.Symlink(inFirst.Dir, link); err != nil {
			t.Fatal(err)
		}
		ask(t, first, inFirst, link)
	})
	t.Run("link out of the repository", func(t *testing.T) {
		elsewhere := hp.NewStandIn(t, filepath.Join(t.TempDir(), "bin"), "git")
		link := filepath.Join(first, "linked-bin")
		if err := os.Symlink(elsewhere.Dir, link); err != nil {
			t.Fatal(err)
		}
		ask(t, first, elsewhere, link)
	})
}

// Without a git the answer says so; it says nothing about the folder.
func TestNoGitIsNotReportedAsNoWorkTree(t *testing.T) {
	root := hp.Repo(t)
	hp.SetPath(t, t.TempDir())
	_, err := CanonicalWorktree(context.Background(), root)
	if err == nil || strings.Contains(err.Error(), "not a git work tree") || !strings.Contains(err.Error(), "git unavailable") {
		t.Errorf("err = %v", err)
	}
}
