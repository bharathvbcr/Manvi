// Package hostprogramtest sets up PATHs for tests of which git or gh is run.
package hostprogramtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// Installed is the folder of the program installed here. Ask before SetPath.
func Installed(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("no %s here: %v", name, err)
	}
	return filepath.Dir(path)
}

// Repo is a new repository with one commit and no hook files.
func Repo(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in programs are shell scripts")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "init", "-q", "--template=", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "add", "a.txt")
	Git(t, dir, "commit", "-q", "-m", "one")
	return dir
}

// Git runs the installed git in dir, to set a test up.
func Git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir = dir
	cmd.Env = childenv.Git()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// StandIn is a program that only records that it ran.
type StandIn struct {
	// Dir holds the program.
	Dir    string
	marker string
}

// NewStandIn writes a stand-in called name into dir.
func NewStandIn(t *testing.T, dir, name string) StandIn {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n: > '" + marker + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	return StandIn{Dir: dir, marker: marker}
}

// Untouched fails the test if the stand-in ran.
func (s StandIn) Untouched(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(s.marker); err == nil {
		t.Errorf("the program in %s ran", s.Dir)
	}
}

// SetPath makes PATH the given folders.
func SetPath(t *testing.T, dirs ...string) {
	t.Helper()
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
}

// Taken checks a place that starts name for the repository at root: with a
// stand-in in the repository ahead of the installed program the installed one
// answers, and with the stand-in alone the place refuses.
func Taken(t *testing.T, name string, run func(root string) error) {
	t.Helper()
	installed := Installed(t, name)
	root := Repo(t)
	standIn := NewStandIn(t, filepath.Join(root, ".venv", "bin"), name)
	SetPath(t, standIn.Dir, installed)
	if err := run(root); err != nil {
		t.Errorf("with the installed %s further along PATH: %v", name, err)
	}
	standIn.Untouched(t)
	SetPath(t, standIn.Dir)
	if err := run(root); err == nil {
		t.Errorf("with no %s outside the repository: no refusal", name)
	}
	standIn.Untouched(t)
}
