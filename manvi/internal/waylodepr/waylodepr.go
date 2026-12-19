// Package waylodepr runs Waylode's PR engine, `waylode-worktree pr <op>
// --repo ROOT --json`: the one place Manvi shells out to it, for serve's pr.*
// operations and the devcouncil_pr_* tools alike.
//
// A waylode-worktree that hands pr back to Manvi (Waylode main did, before it
// ran the engine in-process) would make that a loop: Manvi runs
// waylode-worktree, which starts Manvi, which runs waylode-worktree again. So
// every child is started with EnvActive set, and a Manvi that finds it already
// set refuses to start another: the stale binary fails loudly, at the second
// level, instead of recursing until a timeout or the process table gives out.
package waylodepr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	// EnvBinary names the waylode-worktree to run, by absolute path or by a
	// name resolved on PATH; unset, it is "waylode-worktree".
	EnvBinary = "MANVI_WAYLODE_WORKTREE_BINARY"
	// EnvActive is set on every waylode-worktree child to the "pr <op>" it
	// runs. A Manvi that inherits it is running underneath that call.
	EnvActive = "MANVI_WAYLODE_PR_ACTIVE"
)

var (
	// ErrUnavailable is a waylode-worktree that cannot be resolved to an
	// absolute path: the call did not run.
	ErrUnavailable = errors.New("waylode-worktree CLI unavailable")
	// ErrReentered is a call refused because this process is already running
	// underneath a waylode-worktree pr call.
	ErrReentered = errors.New("waylode-worktree pr re-entered")
)

// Run runs waylode-worktree pr with args, then --repo root --json, in root,
// and returns its trimmed standard output. It fails with ErrReentered,
// without starting anything, when this process runs underneath another
// waylode-worktree pr call, and with ErrUnavailable when the binary cannot be
// resolved to an absolute path. A non-zero exit is an error carrying the
// child's stderr (or stdout when stderr is empty).
func Run(ctx context.Context, root string, args []string, timeout time.Duration) ([]byte, error) {
	if outer := os.Getenv(EnvActive); outer != "" {
		return nil, fmt.Errorf("%w: this Manvi was started underneath `waylode-worktree %s` (%s=%q) and was asked to run `waylode-worktree pr %s`: "+
			"the waylode-worktree it ran routes pr back to Manvi, which would loop. Install a Waylode whose waylode-worktree runs the PR engine itself, "+
			"or point %s at one", ErrReentered, outer, EnvActive, outer, strings.Join(args, " "), EnvBinary)
	}
	bin := strings.TrimSpace(os.Getenv(EnvBinary))
	if bin == "" {
		bin = "waylode-worktree"
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("%w: binary not found (%s): %w", ErrUnavailable, bin, err)
	}
	// cmd.Dir is the agent-writable repository root, so a relative resolution
	// (an operator value or a PATH entry such as ".") would run an agent-written
	// file. Only an absolute path is executed.
	if !filepath.IsAbs(resolved) {
		return nil, fmt.Errorf("%w: %q resolved to the relative path %q; set %s to an absolute path", ErrUnavailable, bin, resolved, EnvBinary)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{"pr"}, args...)
	fullArgs = append(fullArgs, "--repo", root, "--json")
	active := "pr"
	if len(args) > 0 {
		active += " " + args[0]
	}

	// #nosec G204 -- the operator-configured waylode-worktree, resolved to an absolute path, with fixed argv.
	cmd := exec.CommandContext(runCtx, resolved, fullArgs...)
	cmd.Dir = root
	cmd.Env = append(childenv.Inherit(), EnvActive+"="+active)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("waylode-worktree pr failed: %s", msg)
	}
	return bytes.TrimSpace(stdout.Bytes()), nil
}
