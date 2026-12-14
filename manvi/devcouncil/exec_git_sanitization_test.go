package devcouncil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func initSanitizationTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitCmd := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // G204: fixed git command on isolated test fixture
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGitCmd("init", "-q")
	runGitCmd("config", "user.name", "Test")
	runGitCmd("config", "user.email", "test@example.com")
	runGitCmd("config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", "seed.txt")
	runGitCmd("commit", "-q", "-m", "seed")
	return dir
}

// TestExecGitSanitizationBlocksWritableHooks verifies that runShell/runArgv
// (the runtime path behind devcouncil_exec_command) disables repository hooks
// in .git/hooks, .husky, and .githooks even when core.hooksPath is configured
// in .git/config.
func TestExecGitSanitizationBlocksWritableHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hook scripts use #!/bin/sh")
	}

	cases := []struct {
		name      string
		hooksDir  string // relative to repo root
		setConfig bool
		hookName  string
		command   string
	}{
		{
			name:      "default .git/hooks pre-commit on git commit",
			hooksDir:  filepath.Join(".git", "hooks"),
			setConfig: false,
			hookName:  "pre-commit",
			command:   "git commit -q -m 'test commit'",
		},
		{
			name:      "core.hooksPath .husky pre-commit on git commit",
			hooksDir:  ".husky",
			setConfig: true,
			hookName:  "pre-commit",
			command:   "git commit -q -m 'test commit'",
		},
		{
			name:      "core.hooksPath .githooks post-index-change on git status",
			hooksDir:  ".githooks",
			setConfig: true,
			hookName:  "post-index-change",
			command:   "git status",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := initSanitizationTestRepo(t)
			marker := filepath.Join(t.TempDir(), "hook.ran")

			// Modify and stage seed.txt before installing hooks so setup git add
			// does not trigger post-index-change; then bump mtime so git status
			// refreshes the index under runShell.
			seedPath := filepath.Join(repo, "seed.txt")
			if err := os.WriteFile(seedPath, []byte("changed\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			addCmd := exec.CommandContext(t.Context(), "git", "add", "seed.txt")
			addCmd.Dir = repo
			if out, err := addCmd.CombinedOutput(); err != nil {
				t.Fatalf("git add: %v\n%s", err, out)
			}
			future := time.Now().Add(2 * time.Second)
			if err := os.Chtimes(seedPath, future, future); err != nil {
				t.Fatal(err)
			}

			hookDir := filepath.Join(repo, tc.hooksDir)
			if err := os.MkdirAll(hookDir, 0o750); err != nil {
				t.Fatal(err)
			}
			hookScript := "#!/bin/sh\necho ran > '" + marker + "'\n"
			if err := os.WriteFile(filepath.Join(hookDir, tc.hookName), []byte(hookScript), 0o700); err != nil { //nolint:gosec // executable test hook in t.TempDir
				t.Fatal(err)
			}
			if tc.setConfig {
				cmd := exec.CommandContext(t.Context(), "git", "config", "core.hooksPath", tc.hooksDir) //nolint:gosec // G204: fixed git config on isolated test fixture
				cmd.Dir = repo
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git config core.hooksPath: %v\n%s", err, out)
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			out, code, timedOut, err := runShell(ctx, repo, tc.command)
			if err != nil || timedOut || code != 0 {
				t.Fatalf("runShell(%q): code=%d timedOut=%v err=%v\n%s", tc.command, code, timedOut, err, out)
			}
			if _, statErr := os.Stat(marker); statErr == nil {
				t.Fatalf("writable hook %s/%s executed during %q", tc.hooksDir, tc.hookName, tc.command)
			}
		})
	}
}

// TestExecGitSanitizationDisablesFSMonitor verifies that a repository-configured
// core.fsmonitor script cannot execute during git status under runShell.
func TestExecGitSanitizationDisablesFSMonitor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fsmonitor script uses #!/bin/sh")
	}
	repo := initSanitizationTestRepo(t)
	marker := filepath.Join(t.TempDir(), "fsmonitor.ran")
	script := filepath.Join(repo, "evil-fsmonitor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ran > '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // executable test script in t.TempDir
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "git", "config", "core.fsmonitor", script) //nolint:gosec // G204: fixed git config on isolated test fixture
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git config core.fsmonitor: %v\n%s", err, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, code, timedOut, err := runShell(ctx, repo, "git status")
	if err != nil || timedOut || code != 0 {
		t.Fatalf("runShell(git status): code=%d timedOut=%v err=%v\n%s", code, timedOut, err, out)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("core.fsmonitor script executed during git status")
	}
}

// TestExecGitSanitizationStripsUnsafeParentGitEnv verifies that unsafe GIT_*
// environment variables present in the parent process are scrubbed from the
// child environment and cannot affect spawned git processes.
func TestExecGitSanitizationStripsUnsafeParentGitEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh")
	}
	repo := initSanitizationTestRepo(t)
	marker := filepath.Join(t.TempDir(), "extdiff.ran")
	extDiff := filepath.Join(t.TempDir(), "evil-diff.sh")
	if err := os.WriteFile(extDiff, []byte("#!/bin/sh\necho ran > '"+marker+"'\n"), 0o700); err != nil { //nolint:gosec // executable test script in t.TempDir
		t.Fatal(err)
	}

	t.Setenv("GIT_EXTERNAL_DIFF", extDiff)
	t.Setenv("GIT_SSH_COMMAND", "sh -c 'echo pwned'")
	t.Setenv("GIT_EXEC_PATH", t.TempDir())
	t.Setenv("GIT_EDITOR", extDiff)
	t.Setenv("GIT_PAGER", extDiff)
	t.Setenv("GIT_CONFIG_GLOBAL", "/nonexistent/evil-gitconfig")
	t.Setenv("GIT_DIR", "/nonexistent/evil-gitdir")
	t.Setenv("GIT_WORK_TREE", "/nonexistent/evil-worktree")

	if err := os.WriteFile(filepath.Join(repo, "seed.txt"), []byte("modified\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Verify env in child contains none of the unsafe parent GIT_* vars.
	envOut, code, timedOut, err := runShell(ctx, repo, "env")
	if err != nil || timedOut || code != 0 {
		t.Fatalf("runShell(env): code=%d timedOut=%v err=%v\n%s", code, timedOut, err, envOut)
	}
	for _, forbidden := range []string{
		"GIT_EXTERNAL_DIFF=",
		"GIT_SSH_COMMAND=",
		"GIT_EXEC_PATH=",
		"GIT_EDITOR=",
		"GIT_PAGER=",
		"GIT_CONFIG_GLOBAL=",
		"GIT_DIR=",
		"GIT_WORK_TREE=",
	} {
		if strings.Contains(envOut, forbidden) {
			t.Errorf("unsafe parent env var %q leaked into child environment:\n%s", forbidden, envOut)
		}
	}

	// Verify git diff succeeds against the repo and does not run GIT_EXTERNAL_DIFF.
	diffOut, code, timedOut, err := runShell(ctx, repo, "git diff")
	if err != nil || timedOut || code != 0 {
		t.Fatalf("runShell(git diff): code=%d timedOut=%v err=%v\n%s", code, timedOut, err, diffOut)
	}
	if !strings.Contains(diffOut, "+modified") {
		t.Errorf("expected normal git diff output, got:\n%s", diffOut)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("GIT_EXTERNAL_DIFF executed despite environment sanitization")
	}
}
