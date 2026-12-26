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
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
)

const (
	// EnvBinary names the waylode-worktree to run, by absolute path or by a
	// name looked up on PATH outside the repository; unset, it is
	// "waylode-worktree".
	EnvBinary = "MANVI_WAYLODE_WORKTREE_BINARY"
	// EnvActive is set on every waylode-worktree child to the "pr <op>" it
	// runs. A Manvi that inherits it is running underneath that call.
	EnvActive = "MANVI_WAYLODE_PR_ACTIVE"
)

var (
	// ErrUnavailable is a waylode-worktree that could not be had: the call did
	// not run.
	ErrUnavailable = errors.New("waylode-worktree CLI unavailable")
	// ErrReentered is a call refused because this process is already running
	// underneath a waylode-worktree pr call.
	ErrReentered = errors.New("waylode-worktree pr re-entered")
)

// Run runs waylode-worktree pr with args, then --repo root --json, in root,
// and returns its trimmed standard output. It fails with ErrReentered,
// without starting anything, when this process runs underneath another
// waylode-worktree pr call, and with ErrUnavailable when there is no root or no
// program outside the repository there. A non-zero exit is an error carrying the
// child's stderr (or stdout when stderr is empty).
func Run(ctx context.Context, root string, args []string, timeout time.Duration) ([]byte, error) {
	if outer := os.Getenv(EnvActive); outer != "" {
		return nil, fmt.Errorf("%w: this Manvi was started underneath `waylode-worktree %s` (%s=%q) and was asked to run `waylode-worktree pr %s`: "+
			"the waylode-worktree it ran routes pr back to Manvi, which would loop. Install a Waylode whose waylode-worktree runs the PR engine itself, "+
			"or point %s at one", ErrReentered, outer, EnvActive, outer, strings.Join(args, " "), EnvBinary)
	}
	if root == "" {
		return nil, fmt.Errorf("%w: no repository to run it for", ErrUnavailable)
	}
	program, err := hostprogram.Chosen(ctx, os.Getenv(EnvBinary), "waylode-worktree", root)
	if err != nil {
		return nil, fmt.Errorf("%w (%s names one): %w", ErrUnavailable, EnvBinary, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := append([]string{"pr"}, args...)
	fullArgs = append(fullArgs, "--repo", program.Root, "--json")
	active := "pr"
	if len(args) > 0 {
		active += " " + args[0]
	}

	cmd := program.InRoot(runCtx, append(childenv.Inherit(), EnvActive+"="+active), fullArgs...)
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
