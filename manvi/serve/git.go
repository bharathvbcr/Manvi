package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

// gitWaitDelay bounds how long a cancelled or finished git is waited for once
// it has gone: a filter or hook it started can hold its stderr pipe open, and
// without a bound Wait waits for that child however long it runs.
const gitWaitDelay = 2 * time.Second

// runGit runs git in dir and reads at most limit bytes of stdout. The read
// is capped during the copy: a worktree holding an unignored dependency tree
// lists millions of paths, and the bound has to hold before the answer exists.
//
// This runs on the host, in a worktree the agent can write, so the repository
// is not trusted to name a program through the two channels the helper pins:
// core.hooksPath at the null device means no hook is found (a tracked .husky or
// .githooks is an ordinary writable path), and core.fsmonitor=false is the same
// for a monitor named in its config. Those are the only two the helper itself
// closes. Today's callers run diff, ls-files and rev-parse, which run no hook,
// and GIT_OPTIONAL_LOCKS=0 stops the index write a post-index-change hook needs.
//
// A diff driver (diff.external, diff.<drv>.textconv) is not pinned here; it is
// closed only because the callers pass --no-ext-diff --no-textconv, so a new
// diff caller must do the same.
//
// Everything else the repository's config can name runs if the subcommand
// reaches it: filter.<x>.clean and process (on any diff that compares content),
// core.sshCommand, core.editor and gpg.program. That is by decision (2026-11-07,
// the gitSpec decision block in devcouncil/verify.go): .git/config is the
// operator's protected write path, so these are the operator's configured
// commands, and the agent only routes content it already controls through them.
// The childenv allowlist keeps provider keys out of their environment. The same
// two settings are carried by bootstrap's git and, for the shell, by gitSpec.
func runGit(ctx context.Context, dir string, limit int, args ...string) (out []byte, truncated bool, err error) {
	// Named once: a call with no subcommand must fail, not panic while
	// reporting that it did.
	what := "git"
	if len(args) > 0 {
		what += " " + args[0]
	}
	// Built, not inherited: a hook or filter in the repository runs with it.
	// Every caller places a request-supplied revision behind --end-of-options or
	// verifies it first.
	cmd, err := hostprogram.Git(ctx, dir, childenv.Git("GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"),
		append([]string{"--no-pager", "-c", "core.quotepath=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}, args...)...)
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", what, err)
	}
	// Its own process group, so cancelling kills the clean filters and other
	// programs git started as well as git: killing git alone left a filter
	// holding a pipe, and the call waiting on it past every deadline.
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = gitWaitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, left: 4096}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	out, readErr := io.ReadAll(io.LimitReader(pipe, int64(limit)+1))
	if len(out) > limit {
		out, truncated = out[:limit], true
		proc.KillGroup(cmd.Process.Pid)
		// Where there are no process groups (Windows) KillGroup does nothing;
		// git itself still has to go, or it blocks writing to a full pipe.
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	// ErrWaitDelay means git exited 0 and something it started still held
	// stderr when the wait bound ran out. Git's output is complete; only its
	// stderr may not be, and that is read only on failure.
	if errors.Is(waitErr, exec.ErrWaitDelay) {
		waitErr = nil
		// Whatever is left holding the pipe is still in git's group, which
		// keeps the id from being reused while it lives.
		proc.KillGroup(cmd.Process.Pid)
	}
	switch {
	case ctx.Err() != nil:
		return nil, false, ctx.Err()
	case readErr != nil:
		return nil, false, readErr
	case waitErr != nil && !truncated:
		return nil, false, fmt.Errorf("%s: %w: %s", what, waitErr, strings.TrimSpace(stderr.String()))
	}
	return out, truncated, nil
}

// ResolveCommit names the 40-hex commit ref resolves to in the checkout at
// dir. It runs the same hardened git as every serve git child (no hooks, no
// fsmonitor, a built environment), and the ref is placed behind
// --end-of-options, so a ref spelled like an option is a ref that does not
// resolve rather than an option git acts on.
func ResolveCommit(ctx context.Context, dir, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("empty git ref")
	}
	out, err := scanGit(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	sha := strings.TrimSpace(string(out))
	if !isPRReviewSHA40(sha) {
		return "", fmt.Errorf("git rev-parse returned %q for %q, not a commit SHA", sha, ref)
	}
	return sha, nil
}

// applyGitPatch applies an untrusted unified diff, given on stdin, to the
// worktree at wtDir, restricted to includePaths via --include. It carries the
// same two pins as runGit (core.hooksPath at the null device,
// core.fsmonitor=false) and the built, allowlisted environment, because the
// worktree is one the agent can write.
func applyGitPatch(ctx context.Context, wtDir, patchDiff string, includePaths []string) error {
	if len(includePaths) == 0 {
		return fmt.Errorf("git apply: no approved include paths provided")
	}
	args := make([]string, 0, 8+len(includePaths))
	args = append(args,
		"--no-pager",
		"-c", "core.hooksPath="+os.DevNull,
		"-c", "core.fsmonitor=false",
		"apply",
		"--whitespace=nowarn",
	)
	for _, p := range includePaths {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("git apply: empty include path")
		}
		args = append(args, "--include="+p)
	}
	args = append(args, "-")
	// includePaths are pre-validated repo-relative paths and the patch is stdin data.
	cmd, err := hostprogram.Git(ctx, wtDir,
		childenv.Git("GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"), args...)
	if err != nil {
		return fmt.Errorf("git apply: %w", err)
	}
	cmd.Stdin = strings.NewReader(patchDiff)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, left: 4096}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git apply: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// limitedWriter keeps at most left bytes of what is written to it and
// discards the rest, reporting every write as complete so a chatty process
// is never failed by its own stderr. Errors from the underlying writer are
// returned.
type limitedWriter struct {
	w    io.Writer
	left int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.left > 0 {
		n := min(len(p), l.left)
		l.left -= n
		if _, err := l.w.Write(p[:n]); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
