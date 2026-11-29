package serve

import (
	"os"
	"path/filepath"
	"testing"
)

// fixtureGitDir is root's .git, made to exist. dc-store resolves a run's
// git_dir and git_common_dir and refuses one that is not a directory
// (DevCouncil 72cbf091, "resolve checkout paths so one directory cannot hold
// two runs"), so a fixture checkout names a .git that is there, as every real
// host's does.
func fixtureGitDir(t testing.TB, root string) string {
	t.Helper()
	dir := filepath.Join(root, ".git")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	return dir
}
