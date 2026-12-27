package hostprogram_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// A link followed by `..` leads where the system says, not where the text does:
// the folder judged and the folder git works in are that one.
func TestALinkFollowedByDotDot(t *testing.T) {
	installed := hp.Installed(t, "git")
	named, led := hp.Repo(t), hp.Repo(t)
	if err := os.Mkdir(filepath.Join(led, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(led, "sub"), filepath.Join(named, "link")); err != nil {
		t.Fatal(err)
	}
	standIn := hp.NewStandIn(t, filepath.Join(led, "bin"), "git")
	hp.SetPath(t, standIn.Dir, installed)
	folder := named + "/link/.."

	cmd, err := hostprogram.Git(context.Background(), folder, childenv.Git(), "rev-parse", "--show-toplevel")
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != led {
		t.Errorf("git worked in %s, want %s", got, led)
	}
	standIn.Untouched(t)
}

func TestARefusalNamesNoPath(t *testing.T) {
	root := hp.Repo(t)
	standIn := hp.NewStandIn(t, filepath.Join(root, "bin"), "git")
	for _, c := range []struct {
		path []string
		root string
		kind error
	}{
		{[]string{standIn.Dir}, root, nil},
		{[]string{t.TempDir()}, root, exec.ErrNotFound},
		{[]string{standIn.Dir}, filepath.Join(root, "gone"), nil},
	} {
		hp.SetPath(t, c.path...)
		_, err := hostprogram.Find(context.Background(), "git", c.root)
		if err == nil {
			t.Fatalf("a git was had for %v", c.path)
		}
		if strings.Contains(err.Error(), string(os.PathSeparator)) {
			t.Errorf("the refusal names a path: %v", err)
		}
		if c.kind != nil && !errors.Is(err, c.kind) {
			t.Errorf("%v is not %v", err, c.kind)
		}
	}
	standIn.Untouched(t)
	// Found only inside reads the same as not found at all.
	sentence := func(path string) string {
		hp.SetPath(t, path)
		_, err := hostprogram.Find(context.Background(), "git", root)
		if err == nil {
			t.Fatalf("a git was had from %s", path)
		}
		return err.Error()
	}
	if inside, none := sentence(standIn.Dir), sentence(t.TempDir()); inside != none {
		t.Errorf("%q and %q tell the two apart", inside, none)
	}
	if _, err := hostprogram.Find(context.Background(), "git", ""); err == nil {
		t.Error("an empty root was taken")
	}
}

// A folder on PATH can become a checkout of the repository at any time, so the
// next lookup has to see it.
func TestAFolderThatBecomesAWorktreeIsLeftOut(t *testing.T) {
	installed := hp.Installed(t, "git")
	root := hp.Repo(t)
	empty := t.TempDir()
	hp.SetPath(t, empty, installed)
	listed := func() bool {
		t.Helper()
		program, err := hostprogram.Find(context.Background(), "git", root)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(filepath.SplitList(program.SearchPath), empty)
	}
	if !listed() {
		t.Fatal("an empty folder outside the repository was left out")
	}
	hp.Git(t, root, "worktree", "add", "-q", "--detach", empty)
	if listed() {
		t.Error("the folder is a worktree now and is still on the PATH")
	}
}

// The folder that was judged is the folder git is told about, whatever the name
// it was asked under comes to mean afterwards.
func TestGitIsToldTheFolderThatWasJudged(t *testing.T) {
	root := hp.Repo(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Skip("no symlinks here")
	}
	program, err := hostprogram.Find(context.Background(), "git", link)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hp.Repo(t), link); err != nil {
		t.Fatal(err)
	}
	out, err := program.GitIn(context.Background(), childenv.Git(), "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Clean(strings.TrimSpace(string(out))); got != want {
		t.Errorf("git answered for %s, judged %s", got, want)
	}
}

// The person's own full path is taken as it is. Its PATH is git's, so without a
// git there is no program; a relative one is refused.
func TestChosenByThePerson(t *testing.T) {
	root := hp.Repo(t)
	git := hp.Installed(t, "git")
	own := hp.NewStandIn(t, t.TempDir(), "devcouncil")
	path := filepath.Join(own.Dir, "devcouncil")
	ctx := context.Background()

	hp.SetPath(t, git)
	program, err := hostprogram.Chosen(ctx, path, "devcouncil", root)
	if err != nil || program.Path != path {
		t.Errorf("full path: %q, %v", program.Path, err)
	}
	if _, err := hostprogram.Chosen(ctx, filepath.Join("bin", "devcouncil"), "devcouncil", root); err == nil {
		t.Error("a relative path was taken")
	}
	hp.SetPath(t, t.TempDir())
	if _, err := hostprogram.Chosen(ctx, path, "devcouncil", root); err == nil {
		t.Error("a program was had without a git")
	}
}
