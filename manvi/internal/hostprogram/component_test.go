package hostprogram_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestComponentForARepository(t *testing.T) {
	root, other := hp.Repo(t), hp.Repo(t)
	tree := filepath.Join(t.TempDir(), "tree")
	hp.Git(t, root, "worktree", "add", "-q", "--detach", tree)
	for _, dir := range []string{filepath.Join(root, "target"), filepath.Join(tree, "target")} {
		standIn := hp.NewStandIn(t, dir, "dcverify")
		found := hostprogram.Component{Path: filepath.Join(standIn.Dir, "dcverify")}
		path, err := found.For(context.Background(), root)
		if err == nil || !strings.Contains(path, "manvi-no-program-dcverify") {
			t.Errorf("%s: %q, %v", dir, path, err)
		}
		if _, err := found.For(context.Background(), ""); err == nil {
			t.Error("ran for no repository")
		}
		if path, err := found.For(context.Background(), other); err != nil || filepath.Base(path) != "dcverify" || strings.Contains(path, "manvi-") {
			t.Errorf("another repository: %q, %v", path, err)
		}
		found.Chosen = true
		if path, err := found.For(context.Background(), root); err != nil || path != found.Path {
			t.Errorf("the person's own: %q, %v", path, err)
		}
	}
}

// With a record that cannot be read no checkout on the machine can be placed,
// and the refusal says that is why.
func TestUnreadableWorktreeRecordIsNamed(t *testing.T) {
	root, checkout := hp.Repo(t), hp.Repo(t)
	standIn := hp.NewStandIn(t, filepath.Join(checkout, "bin"), "dcstore")
	// A folder where the file is expected cannot be read, by anyone.
	if err := os.MkdirAll(filepath.Join(root, ".git", "worktrees", "broken", "gitdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := hostprogram.Component{Path: filepath.Join(standIn.Dir, "dcstore")}.For(context.Background(), root)
	if err == nil || !strings.Contains(err.Error(), "worktrees could not be read") {
		t.Errorf("component: %v", err)
	}
	// PATH holds only what the test puts there: the search needs no other
	// program, and one installed on this machine would be found beside it.
	inCheckout := hp.NewStandIn(t, filepath.Join(checkout, "tools"), "gh")
	hp.SetPath(t, inCheckout.Dir)
	_, err = hostprogram.Find(context.Background(), "gh", root)
	if err == nil || !strings.Contains(err.Error(), "worktrees could not be read") {
		t.Errorf("find: %v", err)
	}
	// While a record cannot be read, only a program the user can change neither
	// itself nor through a folder on the way to it is taken. A folder of the
	// user's own is not one, though it is in no checkout.
	outside := hp.NewStandIn(t, t.TempDir(), "gh")
	hp.SetPath(t, inCheckout.Dir, outside.Dir)
	_, err = hostprogram.Find(context.Background(), "gh", root)
	if err == nil || !strings.Contains(err.Error(), "worktrees could not be read") {
		t.Errorf("find with one of the user's outside: %v", err)
	}
	inCheckout.Untouched(t)
	outside.Untouched(t)
	// The system's is such a program. Windows does not ask who can change one,
	// and the superuser can change every file.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		hp.SetPath(t, inCheckout.Dir, "/usr/bin")
		program, err := hostprogram.Find(context.Background(), "env", root)
		if err != nil || program.Path != "/usr/bin/env" {
			t.Errorf("find the system's: %q, %v", program.Path, err)
		}
		inCheckout.Untouched(t)
	}
}

func TestHostProgramsAreJudgedByEachRepository(t *testing.T) {
	root, other := hp.Repo(t), hp.Repo(t)
	standIn := hp.NewStandIn(t, filepath.Join(root, "target"), "dcstore")
	ctx := hostprogram.WithHost(context.Background(), hostprogram.Component{Path: filepath.Join(standIn.Dir, "dcstore")})
	if err := hostprogram.CheckHost(ctx, root); err == nil {
		t.Error("the repository holding the store was served")
	}
	if err := hostprogram.CheckHost(ctx, other); err != nil {
		t.Errorf("another repository: %v", err)
	}
}

func TestOffIsNotAProgramToLookFor(t *testing.T) {
	root := hp.Repo(t)
	standIn := hp.NewStandIn(t, t.TempDir(), "off")
	hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
	if _, err := hostprogram.Chosen(context.Background(), "off", "devcouncil", root); err == nil {
		t.Error("a program named off was taken")
	}
}

func TestIsNoProgramKnowsOnlyItsOwnPaths(t *testing.T) {
	sep := string(filepath.Separator)
	if !hostprogram.IsNoProgram(hostprogram.NoProgram("no-program", "dcverify")) {
		t.Error("its own path is not known")
	}
	for _, path := range []string{sep + filepath.Join("manvi-tools", "bin"), sep + filepath.Join("manvi-no-trusted-dcverify", "dcverify"), sep + filepath.Join("opt", "manvi-no-program-dcverify", "dcverify")} {
		if hostprogram.IsNoProgram(path) {
			t.Errorf("%s taken for a refusal", path)
		}
	}
}

// A caller that has given up is told so, and not that there is no program.
func TestComponentForAGivenUpCaller(t *testing.T) {
	root := hp.Repo(t)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	path, err := hostprogram.Component{Path: "devmap"}.For(gone, root)
	if !errors.Is(err, context.Canceled) || !hostprogram.IsNoProgram(path) {
		t.Errorf("path %q, err %v", path, err)
	}
}

// The judgment's own time running out is an error of its own, and a program
// that is simply not there is answered as before.
func TestComponentLookupTooSlow(t *testing.T) {
	root := hp.Repo(t)
	found := hostprogram.Component{Path: "manvi-no-such-program"}
	ctx, slowLookup := hostprogram.WatchLookups(t.Context())
	path, err := found.For(hostprogram.WithLookupLimit(ctx, 0), root)
	var slow *hostprogram.SlowLookup
	if !errors.As(err, &slow) || !errors.Is(err, context.DeadlineExceeded) || !hostprogram.IsNoProgram(path) {
		t.Errorf("path %q, err %v", path, err)
	}
	if err == nil || err.Error() != "looking for manvi-no-such-program took too long; try again" {
		t.Errorf("said %v", err)
	}
	if !errors.Is(slowLookup(), err) {
		t.Errorf("kept %v", slowLookup())
	}
	ctx, slowLookup = hostprogram.WatchLookups(t.Context())
	if path, err := found.For(ctx, root); err != nil || path != found.Path || slowLookup() != nil {
		t.Errorf("not there: path %q, err %v, kept %v", path, err, slowLookup())
	}
}
