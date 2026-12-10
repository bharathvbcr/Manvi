package devcouncil

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func headOf(t *testing.T, root string) string {
	t.Helper()
	return gitOut(t, root, "rev-parse", "HEAD")
}

func gitOut(t *testing.T, root string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...).CombinedOutput() // #nosec G204 -- the binary is the literal "git"; the arguments are this test's own.
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// shellCommitFixture is a dev-posture checkout with a .env on disk, one clean
// file (app.js) staged, and notes.txt, a copy of the .env value under another
// name, either staged (a leak ready to commit) or left in the working tree.
func shellCommitFixture(t *testing.T, stageLeak bool) *fixture {
	t.Helper()
	f := newFixtureWith(t, map[string]string{flags.HarnessPosture: flags.PostureDev})
	nameBranchMain(t, f.root)
	write(t, f.root, ".env", secretBody)
	checkout(t, f)
	write(t, f.root, "app.js", "const mode = 'development';\n")
	run(t, f.root, "add", "app.js")
	write(t, f.root, "msg.txt", "from a file\n")
	write(t, f.root, "notes.txt", secretBody)
	if stageLeak {
		run(t, f.root, "add", "notes.txt")
	}
	return f
}

// nameBranchMain makes the checked-out branch "main", born or unborn.
func nameBranchMain(t *testing.T, root string) {
	t.Helper()
	// #nosec G204 -- the binary is the literal "git" and the arguments are fixed.
	if err := exec.CommandContext(t.Context(), "git", "-C", root, "rev-parse", "--verify", "-q", "HEAD").Run(); err != nil {
		run(t, root, "symbolic-ref", "HEAD", "refs/heads/main")
		return
	}
	run(t, root, "branch", "-M", "main")
}

func bareRemote(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "init", "-q", "--bare", "-b", "main")
	return dir
}

type shellResult struct {
	Text    string
	IsError bool
	Rule    string
	Blocked bool
}

func shell(f *fixture, command string) shellResult {
	r := f.call("devcouncil_exec_command", map[string]string{"command": command})
	return shellResult{Text: r.Text, IsError: r.IsError, Rule: r.Rule, Blocked: r.Blocked}
}

func TestGitHookNonGitExecSpawnsZeroGitSubprocesses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shim test")
	}
	f := shellCommitFixture(t, false)
	shimDir := t.TempDir()
	logFile := filepath.Join(shimDir, "git-calls.log")
	realGitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	shim := "#!/bin/sh\necho \"$@\" >> '" + logFile + "'\nexec '" + realGitPath + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o700); err != nil { // #nosec G306 -- test executable shim
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	res := shell(f, "echo hello-world")
	if res.IsError || !strings.Contains(res.Text, "hello-world") {
		t.Fatalf("non-git command failed: %+v", res)
	}
	if data, err := os.ReadFile(logFile); err == nil && len(bytes.TrimSpace(data)) > 0 { // #nosec G304 -- test temp file
		t.Fatalf("non-git devcouncil_exec_command spawned git subprocesses:\n%s", data)
	}
}

func TestGitHookPreCommitBlocksSecretValueAndSecretFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook scripts")
	}
	t.Run("secret-value-copy", func(t *testing.T) {
		f := shellCommitFixture(t, true)
		before := headOf(t, f.root)
		res := shell(f, "git commit -m 'leak copy'")
		if !res.IsError {
			t.Fatalf("expected pre-commit hook to block secret copy, got: %+v", res)
		}
		if after := headOf(t, f.root); after != before {
			t.Fatalf("HEAD moved despite pre-commit block: %s -> %s", before, after)
		}
		if !strings.Contains(res.Text, string(policy.RuleSecretPath)) {
			t.Errorf("expected %s in output, got: %s", policy.RuleSecretPath, res.Text)
		}
		if strings.Contains(res.Text, "AUDITsecretVALUE") {
			t.Errorf("hook output leaked secret value: %s", res.Text)
		}
	})

	t.Run("secret-path-file", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		run(t, f.root, "add", "-f", ".env")
		before := headOf(t, f.root)
		res := shell(f, "git commit -m 'leak env'")
		if !res.IsError {
			t.Fatalf("expected pre-commit hook to block .env commit, got: %+v", res)
		}
		if after := headOf(t, f.root); after != before {
			t.Fatalf("HEAD moved despite pre-commit block: %s -> %s", before, after)
		}
		if !strings.Contains(res.Text, string(policy.RuleSecretPath)) {
			t.Errorf("expected %s in output, got: %s", policy.RuleSecretPath, res.Text)
		}
	})

	t.Run("clean-commit-succeeds", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		before := headOf(t, f.root)
		res := shell(f, "git commit -m 'clean change'")
		if res.IsError {
			t.Fatalf("clean commit failed: %+v", res)
		}
		if after := headOf(t, f.root); after == before {
			t.Fatalf("HEAD did not advance on clean commit")
		}
	})
}

func TestGitHookPrePushBlocksLeakingCommitsAndAllowsClean(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook scripts")
	}
	t.Run("blocks-secret-push", func(t *testing.T) {
		f := shellCommitFixture(t, true)
		// Commit the leak directly (simulating a pre-existing unpushed secret commit).
		run(t, f.root, "commit", "--no-verify", "-qm", "preexisting leak")
		remote := bareRemote(t)
		res := shell(f, "git push "+remote+" main")
		if !res.IsError {
			t.Fatalf("expected pre-push hook to block leaking commit, got: %+v", res)
		}
		if !strings.Contains(res.Text, string(policy.RuleSecretPath)) {
			t.Errorf("expected %s in output, got: %s", policy.RuleSecretPath, res.Text)
		}
		if refs := gitOut(t, remote, "for-each-ref"); refs != "" {
			t.Fatalf("objects reached remote despite pre-push block: %s", refs)
		}
	})

	t.Run("allows-clean-push", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		res := shell(f, "git commit -m 'clean commit'")
		if res.IsError {
			t.Fatalf("clean commit failed: %+v", res)
		}
		remote := bareRemote(t)
		pushRes := shell(f, "git push "+remote+" main")
		if pushRes.IsError {
			t.Fatalf("clean push failed: %+v", pushRes)
		}
		if refs := gitOut(t, remote, "for-each-ref"); !strings.Contains(refs, "refs/heads/main") {
			t.Fatalf("clean push did not update remote: %q", refs)
		}
	})
}

func TestGitHookChainsToExistingRepositoryHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook scripts")
	}
	t.Run("chains-default-git-hooks-on-clean-commit", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		marker := filepath.Join(f.root, ".repo-hook-ran")
		hookPath := filepath.Join(f.root, ".git", "hooks", "pre-commit")
		script := "#!/bin/sh\necho ran > '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(hookPath, []byte(script), 0o700); err != nil { // #nosec G306 -- test git hook
			t.Fatal(err)
		}
		res := shell(f, "git commit -m 'clean chained'")
		if res.IsError {
			t.Fatalf("clean commit with chained hook failed: %+v", res)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("existing repository pre-commit hook did not run: %v", err)
		}
	})

	t.Run("propagates-chained-hook-failure", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		hookPath := filepath.Join(f.root, ".git", "hooks", "pre-commit")
		script := "#!/bin/sh\necho 'repo lint failed' >&2\nexit 1\n"
		if err := os.WriteFile(hookPath, []byte(script), 0o700); err != nil { // #nosec G306 -- test git hook
			t.Fatal(err)
		}
		before := headOf(t, f.root)
		res := shell(f, "git commit -m 'should fail repo hook'")
		if !res.IsError || !strings.Contains(res.Text, "repo lint failed") {
			t.Fatalf("expected chained hook failure to abort commit, got: %+v", res)
		}
		if after := headOf(t, f.root); after != before {
			t.Fatalf("HEAD moved despite chained hook failure")
		}
	})

	t.Run("does-not-chain-when-secret-scan-blocks", func(t *testing.T) {
		f := shellCommitFixture(t, true)
		marker := filepath.Join(f.root, ".repo-hook-ran")
		hookPath := filepath.Join(f.root, ".git", "hooks", "pre-commit")
		script := "#!/bin/sh\necho ran > '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(hookPath, []byte(script), 0o700); err != nil { // #nosec G306 -- test git hook
			t.Fatal(err)
		}
		res := shell(f, "git commit -m 'blocked leak'")
		if !res.IsError {
			t.Fatalf("expected secret leak to be blocked, got: %+v", res)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("existing repository hook ran even though secret scan blocked the commit")
		}
	})

	t.Run("chains-custom-local-core-hooksPath", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		customDir := filepath.Join(f.root, ".githooks")
		if err := os.MkdirAll(customDir, 0o750); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(f.root, ".custom-hook-ran")
		script := "#!/bin/sh\necho custom > '" + marker + "'\nexit 0\n"
		if err := os.WriteFile(filepath.Join(customDir, "pre-commit"), []byte(script), 0o700); err != nil { // #nosec G306 -- test git hook
			t.Fatal(err)
		}
		run(t, f.root, "config", "--local", "core.hooksPath", ".githooks")

		res := shell(f, "git commit -m 'custom hooksPath'")
		if res.IsError {
			t.Fatalf("clean commit with custom core.hooksPath failed: %+v", res)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("custom core.hooksPath hook did not run: %v", err)
		}
	})
}

func TestGitHookRefTransactionBlocksCherryPickOfLeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook scripts")
	}
	f := shellCommitFixture(t, false)
	// Create a side branch with a leaking commit (simulating an existing branch),
	// then switch back to main and attempt to cherry-pick it via exec_command.
	base := headOf(t, f.root)
	run(t, f.root, "checkout", "-q", "-b", "side")
	run(t, f.root, "add", "notes.txt")
	run(t, f.root, "commit", "--no-verify", "-qm", "leaking side commit")
	leakSHA := headOf(t, f.root)
	run(t, f.root, "checkout", "-q", "main")
	if got := headOf(t, f.root); got != base {
		t.Fatalf("expected main at %s, got %s", base, got)
	}

	res := shell(f, "git cherry-pick "+leakSHA)
	if !res.IsError {
		t.Fatalf("expected reference-transaction hook to block cherry-pick of leak, got: %+v", res)
	}
	if after := headOf(t, f.root); after != base {
		t.Fatalf("HEAD moved despite reference-transaction block: %s -> %s", base, after)
	}
	if !strings.Contains(res.Text, string(policy.RuleSecretPath)) {
		t.Errorf("expected %s in output, got: %s", policy.RuleSecretPath, res.Text)
	}
}

func TestGitHookPolicyGateBlocksBypassVectors(t *testing.T) {
	f := shellCommitFixture(t, true)
	for _, cmd := range []string{
		"git commit --no-verify -m x",
		"git commit -n -m x",
		"git -c core.hooksPath=/dev/null commit -m x",
		"git config core.hooksPath /dev/null",
		"unset GIT_CONFIG_PARAMETERS && git commit -m x",
		"env -u GIT_CONFIG_PARAMETERS git commit -m x",
		"GIT_CONFIG_PARAMETERS='' git commit -m x",
		"git update-ref refs/heads/x HEAD",
		"git send-pack origin HEAD:refs/heads/x",
	} {
		t.Run(cmd, func(t *testing.T) {
			res := shell(f, cmd)
			if !res.Blocked || res.Rule != string(policy.RuleCommandBypassFlag) {
				t.Fatalf("command %q was not blocked by %s: %+v", cmd, policy.RuleCommandBypassFlag, res)
			}
		})
	}
}
