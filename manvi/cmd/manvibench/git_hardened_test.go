package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// A task repository is third-party content. A hook in its .git/hooks (or one a
// user config points core.hooksPath at) must not run when the runner drives
// git there.
func TestRunnerGitRunsNoRepositoryHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook is a POSIX shell script")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "hook-ran")
	ctx := t.Context()
	if err := runGit(ctx, dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(ctx, dir, "-c", "user.name=t", "-c", "user.email=t@local", "commit", "-q", "--allow-empty", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // G306: the hook must be executable to prove it is not run
		t.Fatal(err)
	}
	if err := runGit(ctx, dir, "checkout", "-q", "-b", "probe"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, dir, "checkout", "-q", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a post-checkout hook in the task repository ran")
	}
}
