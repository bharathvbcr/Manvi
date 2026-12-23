package gitversion

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

// The `git --version` probe runs from whatever directory the caller is in,
// which can be an agent-writable checkout, so it must carry the same
// core.hooksPath and core.fsmonitor settings as every other host-side git
// child (serve's TestAdvGitSpawnSitesAreTheKnownSet lists it on that basis).
// A fake git on PATH records the arguments it was given.
func TestVersionProbeCarriesHooksPathAndFSMonitor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub")
	}
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\necho 'git version 2.50.0'\n"
	if err := execfiletest.WriteFile(filepath.Join(dir, "git"), []byte(stub)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	// The probe runs once per process; reset it so this test spawns the stub
	// regardless of test order or -count, and leave it reset for the next one.
	resetProbe := func() { relativePathsOnce, relativePathsOK = sync.Once{}, false }
	resetProbe()
	t.Cleanup(resetProbe)

	if !SupportsRelativeWorktreePaths(t.Context()) {
		t.Fatal("SupportsRelativeWorktreePaths = false for a stub reporting git 2.50.0")
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("stub git was not run: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := []string{"--no-pager", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "--version"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("probe args = %q, want %q", args, want)
	}
}
