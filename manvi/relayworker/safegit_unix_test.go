//go:build unix

package relayworker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

// runSafeGit is the only git spawn in this package, and it runs inside an
// untrusted PR checkout whose config the PR's author may have prepared. A
// hooks directory and an fsmonitor program configured in that repository must
// not run through it, while the same repository run through plain git does run
// them (so the test cannot pass by never reaching the program).
func TestRunSafeGitRunsNoRepositoryConfiguredProgram(t *testing.T) {
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "--quiet")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "f.txt")
	git("commit", "--quiet", "-m", "one")

	marker := filepath.Join(t.TempDir(), "ran")
	hooks := filepath.Join(repo, ".git", "evil-hooks")
	if err := os.MkdirAll(hooks, 0o750); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho ran >> '" + marker + "'\nexit 0\n"
	if err := execfiletest.WriteFile(filepath.Join(hooks, "post-checkout"), []byte(script)); err != nil {
		t.Fatal(err)
	}
	monitor := filepath.Join(repo, ".git", "evil-fsmonitor")
	if err := execfiletest.WriteFile(monitor, []byte(script)); err != nil {
		t.Fatal(err)
	}
	git("config", "core.hooksPath", hooks)
	git("config", "core.fsmonitor", monitor)

	ctx := context.Background()
	if _, err := runSafeGit(ctx, repo, "checkout", "--detach", "--quiet", "HEAD"); err != nil {
		t.Fatalf("runSafeGit checkout: %v", err)
	}
	if _, err := runSafeGit(ctx, repo, "status", "--porcelain"); err != nil {
		t.Fatalf("runSafeGit status: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("a repository-configured program ran through runSafeGit (marker stat err=%v)", err)
	}

	// Control: plain git in the same repository runs them.
	plain := exec.CommandContext(t.Context(), "git", "checkout", "--detach", "--quiet", "HEAD")
	plain.Dir = repo
	_ = plain.Run()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: plain git did not run the configured hook, so the test proves nothing: %v", err)
	}
}
