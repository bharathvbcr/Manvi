package gitversion

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// The version question finds what it runs by name outside the repository, the
// interpreter of a git that is a script included.
func TestVersionQuestionSearchPath(t *testing.T) {
	relativePaths.Clear()
	t.Cleanup(relativePaths.Clear)
	root := hp.Repo(t)
	outside := t.TempDir()
	script := "#!/usr/bin/env bash\necho 'git version 2.50.0'\n"
	if err := os.WriteFile(filepath.Join(outside, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	inside := hp.NewStandIn(t, filepath.Join(root, ".venv", "bin"), "bash")
	hp.SetPath(t, inside.Dir, outside, "/usr/bin", "/bin")

	if !SupportsRelativeWorktreePaths(context.Background(), root) {
		t.Error("the version was not read")
	}
	inside.Untouched(t)
}

// Each git has its own version, whichever repository asked first.
func TestVersionAnswerPerProgram(t *testing.T) {
	relativePaths.Clear()
	t.Cleanup(relativePaths.Clear)
	root := hp.Repo(t)
	for _, c := range []struct {
		version string
		want    bool
	}{{"2.50.0", true}, {"2.30.0", false}} {
		dir := t.TempDir()
		script := "#!/bin/sh\necho 'git version " + c.version + "'\n"
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program.
			t.Fatal(err)
		}
		hp.SetPath(t, dir)
		if got := SupportsRelativeWorktreePaths(context.Background(), root); got != c.want {
			t.Errorf("git %s: %v, want %v", c.version, got, c.want)
		}
	}
}

// A version that cannot be read is no answer: the same program is asked again.
func TestUnreadableVersionIsNotKept(t *testing.T) {
	relativePaths.Clear()
	t.Cleanup(relativePaths.Clear)
	root := hp.Repo(t)
	dir := t.TempDir()
	hp.SetPath(t, dir)
	for _, c := range []struct {
		says string
		want bool
	}{{"not a version", false}, {"git version 2.50.0", true}} {
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho '"+c.says+"'\n"), 0o700); err != nil { // #nosec G306 -- a test program.
			t.Fatal(err)
		}
		if got := SupportsRelativeWorktreePaths(context.Background(), root); got != c.want {
			t.Errorf("%q: %v, want %v", c.says, got, c.want)
		}
	}
}
