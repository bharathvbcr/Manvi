package devcouncil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"

	"github.com/bharathvbcr/Manvi/manvi/internal/childgroup"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/internal/proctree"
)

// procWaitDelay bounds how long a descendant may hold the stdio pipes after
// the direct child is gone. Without it, cancelling the context kills the child
// but os/exec's copy goroutine keeps waiting on a pipe a grandchild — a git
// hook, a credential helper, a command the agent backgrounded — still holds
// open, so a bounded context still produces an unbounded wait.
const procWaitDelay = 5 * time.Second

// procSpawns counts the child processes started through runProc, which every
// git invocation here goes through. It exists so a test can state a spawn
// bound for a tool call and fail when a change quietly adds one: a subprocess
// is the dominant cost of most tools here and is invisible in a diff.
var procSpawns atomic.Int64

// procSpec is one child process this package runs.
type procSpec struct {
	argv []string
	dir  string
	// env is the child's whole environment, and is required: os/exec reads
	// nil as "inherit this process's", provider keys included, so runProc
	// refuses a spec without one. childenv builds every value used here.
	env        []string
	stdin      io.Reader
	extraFiles []*os.File
	// stdout, when set, receives the child's stdout as it is written instead of
	// a capture: the way to read an output too large to hold, such as a blob.
	// It then owns bounding what it takes; stdoutLimit and combined do not
	// apply, and procResult.stdout is empty. A write error ends the child.
	stdout io.Writer
	// timeout bounds the call on top of whatever deadline ctx carries. Zero
	// leaves the bound to ctx, which must then have a deadline.
	timeout time.Duration
	// gracefulStop, when positive, sends SIGTERM to the child's process group
	// on cancellation or timeout and waits up to gracefulStop for a clean exit
	// before escalating to SIGKILL. Zero preserves immediate group SIGKILL.
	gracefulStop time.Duration
	// stdoutLimit and stderrLimit cap each capture; zero keeps none of that
	// stream. combined sends stderr into the stdout capture, under
	// stdoutLimit, in the order the child wrote it.
	stdoutLimit, stderrLimit int
	combined                 bool
	// onOutput, when non-nil, receives each captured output chunk as bytes
	// arrive, from both streams but one chunk at a time, and none after runProc
	// has returned. Write errors from onOutput are ignored so a slow or broken sink
	// never causes os/exec to tear down the child's pipe with SIGPIPE.
	onOutput io.Writer
	// keepTail, when true, splits the capture limit into a fixed head slice
	// (256 KiB of 1 MiB, or proportionally for smaller limits) and a
	// ring-buffered tail slice (768 KiB of 1 MiB) joined with a truncation
	// marker in snapshot(). When false, default head-only limitWriter behavior
	// is preserved.
	keepTail bool
	// hostProgram says argv[0] names a program this package asks on its own
	// account, so it is found outside dir's repository. A command of the
	// agent's is run as it was written.
	hostProgram bool
	// searchPath, when set, is the PATH a hostProgram is looked for on, in place
	// of this process's.
	searchPath *string
}

// procResult is what a bounded call produced.
type procResult struct {
	stdout, stderr []byte
	// stdoutNote and stderrNote say what each cap discarded, empty when the
	// capture is whole. A capped capture is never a complete one.
	stdoutNote, stderrNote string
	// stdoutDropped is how many bytes of stdout the cap discarded, so a caller
	// can know the whole size of what the child wrote without keeping all of
	// it. Zero exactly when stdoutNote is empty.
	stdoutDropped int
	// exitCode is the child's own exit status; -1 when a signal ended it.
	exitCode int
	// err is nil on a clean exit, an *exec.ExitError on a non-zero one, and
	// otherwise the reason the child could not be run or was cancelled.
	err error
	// timedOut reports that the deadline ended the call. err is nil then: a
	// timeout is its own outcome, not a failure to run.
	timedOut bool
}

// failedToRun reports an error that is not the child's own exit status.
func (r procResult) failedToRun() bool {
	var exitErr *exec.ExitError
	return r.err != nil && !errors.As(r.err, &exitErr)
}

// runProc is the one place this package starts a child process.
//
// Every property below was learned at one call site and missing at the next,
// which is the argument for a single owner rather than five runners that each
// re-derive them:
//
//   - The child leads its own process group, and the group is killed when the
//     deadline fires and again on every other way out, so what the child
//     started and left in that group does not survive the call: `sleep 30 &`
//     used to outlive the tool call that ran it, unattached to anything that
//     would clean it up.
//     On Windows a job object stands in for the group, and is ended when ctx
//     ends but not on the other ways out: there a daemon such as devmap's has no
//     way to leave it. The limit is the group itself. A
//     descendant that leaves the group, by setsid or setpgid, or a
//     double-forked daemon that does so, is not signalled and outlives the call,
//     reparented to init/launchd. Nothing here bounds it afterwards: macOS has
//     no subreaper, and on Linux PR_SET_CHILD_SUBREAPER would only let this
//     process find such orphans, not stop them, so it is not used. What does
//     bound an escapee is partial: procWaitDelay stops its open pipes from
//     holding the call, and refguard.go's ref guard keeps the refs as the last
//     call left them (refGuard.baseline) and compares the next call with that.
//     That comparison reports only moved commits that carry a credential, not
//     every moved ref, and overlapping calls or unreadable refs drop the
//     baseline (guardFinish), so a survivor can move refs unreported. See
//     TestRunProcLeavesASetsidDescendantRunning.
//   - proc.RunBounded runs the whole call, Start included, under the deadline.
//   - Both streams are captured through limitWriter, which caps without
//     killing the child and counts what it dropped.
//   - procWaitDelay unblocks Wait when a descendant holds a pipe.
//
// The captures are read under a lock. When the deadline wins, RunBounded
// abandons the goroutine still copying output, and what was captured before
// the deadline is still the evidence the caller reports.
func runProc(ctx context.Context, spec procSpec) procResult {
	if len(spec.argv) == 0 {
		return procResult{err: errors.New("no command to run")}
	}
	if spec.env == nil {
		return procResult{err: errors.New("refusing to run " + spec.argv[0] + " without a built environment: a nil one inherits this process's credentials")}
	}
	procSpawns.Add(1)
	if spec.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, spec.timeout)
		defer cancel()
	} else if _, ok := ctx.Deadline(); !ok {
		return procResult{err: errors.New("refusing to run " + spec.argv[0] + " without a time bound")}
	}

	// #nosec G204 -- argv is built by this package's callers from fixed verbs
	// and gate-approved arguments, never through a shell unless the caller is
	// the shell tool itself.
	var cmd *exec.Cmd
	env := spec.env
	if spec.hostProgram {
		searchPath := os.Getenv("PATH")
		if spec.searchPath != nil {
			searchPath = *spec.searchPath
		}
		program, err := hostprogram.FindOn(ctx, spec.argv[0], searchPath, spec.dir)
		if err != nil {
			// Time that ran out before the program was had is this call's
			// timeout, as it is when it runs out while the program runs: the
			// same outcome below, not a failure to look it up.
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				return procResult{timedOut: true}
			case ctx.Err() != nil:
				return procResult{err: ctx.Err()}
			}
			return procResult{err: err}
		}
		cmd = program.GitIn(ctx, spec.env, spec.argv[1:]...)
		env = cmd.Env
	} else {
		cmd = exec.CommandContext(ctx, spec.argv[0], spec.argv[1:]...)
	}
	proc.ConfigureGroup(cmd)
	if spec.gracefulStop > 0 {
		prevCancel := cmd.Cancel
		grace := spec.gracefulStop
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			if runtime.GOOS == "windows" {
				if prevCancel != nil {
					return prevCancel()
				}
				return cmd.Process.Kill()
			}
			proc.KillGroupWithEscalation(cmd.Process.Pid, grace)
			return nil
		}
	}
	cmd.WaitDelay = procWaitDelay
	if !spec.hostProgram {
		cmd.Dir = spec.dir
	}
	cmd.Env = env
	cmd.Stdin = spec.stdin
	if len(spec.extraFiles) > 0 {
		cmd.ExtraFiles = spec.extraFiles
	}

	var live io.Writer
	if spec.onOutput != nil {
		lo := &liveOutput{w: spec.onOutput}
		// A copy goroutine abandoned at the deadline must not keep writing to
		// the caller's sink after this call has returned.
		defer lo.stop()
		live = lo
	}
	stdout := newCapture(spec.stdoutLimit, spec.keepTail, live)
	stderr := stdout
	if !spec.combined {
		stderr = newCapture(spec.stderrLimit, spec.keepTail, live)
	}
	cmd.Stdout = stdout
	if spec.stdout != nil {
		cmd.Stdout = spec.stdout
	}
	cmd.Stderr = stderr

	hooks := childgroup.From(ctx)

	var exitCode int
	runFn := func() error {
		tree, err := proctree.Start(cmd)
		if err == nil {
			pgid := 0
			if cmd.Process != nil {
				pgid = cmd.Process.Pid
			}
			if hooks != nil && pgid > 0 {
				if hooks.OnStart != nil {
					hooks.OnStart(pgid)
				}
				if hooks.OnExit != nil {
					defer hooks.OnExit(pgid)
				}
			}
			defer tree.Close()
			err = cmd.Wait()
		}
		// Reaped on a clean or failed exit as well as on the deadline. Read
		// here, inside the goroutine that owns cmd, because on a timeout this
		// goroutine may still be writing it.
		if tree != nil && (runtime.GOOS != "windows" || ctx.Err() != nil) {
			tree.Kill()
		}
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		return err
	}
	var (
		runErr   error
		timedOut bool
	)
	if spec.gracefulStop > 0 {
		done := make(chan error, 1)
		go func() { done <- runFn() }()
		select {
		case runErr = <-done:
		case <-ctx.Done():
			timedOut = true
			select {
			case <-done:
			case <-time.After(spec.gracefulStop + time.Second):
			}
		}
	} else {
		runErr, timedOut = proc.RunBounded(ctx, runFn)
	}

	res := procResult{}
	res.stdout, res.stdoutNote, res.stdoutDropped = stdout.snapshot()
	if !spec.combined {
		res.stderr, res.stderrNote, _ = stderr.snapshot()
	}
	if timedOut {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.timedOut = true
		} else {
			res.err = ctx.Err()
		}
		return res
	}
	res.exitCode = exitCode
	if errors.Is(runErr, exec.ErrWaitDelay) {
		// os/exec returns this only when the child itself exited cleanly and
		// a leftover descendant kept the pipes open past the grace period.
		// The command succeeded; plumbing cleanup is not its failure.
		runErr = nil
	}
	res.err = runErr
	return res
}

const (
	// headTailHeadBytes and headTailTotalBytes define the default 1/4 head
	// (256 KiB) and 3/4 tail (768 KiB) split for a 1 MiB keepTail capture.
	headTailHeadBytes  = 256 * 1024
	headTailTotalBytes = 1024 * 1024
)

// lockedCapture serialises a capture between the copy goroutine and a reader
// that may arrive while it is still running. When keepTail is true, it retains
// a fixed head slice and a ring-buffered tail slice within the cap; otherwise
// it delegates to limitWriter for head-only capture. When onOutput is non-nil,
// every written chunk is also teed to onOutput as bytes arrive.
type lockedCapture struct {
	mu       sync.Mutex
	onOutput io.Writer
	keepTail bool
	total    int64 // bytes written to it, kept or not

	// Head-only capture state (keepTail == false).
	buf bytes.Buffer
	lw  limitWriter

	// Head+tail capture state (keepTail == true).
	headLimit int
	tailLimit int
	head      []byte
	tail      []byte
	tailPos   int
	tailFull  bool
	dropped   int
}

func headTailSplit(limit int) (headLimit, tailLimit int) {
	if limit <= 0 {
		return 0, 0
	}
	headLimit = int(int64(limit) * headTailHeadBytes / headTailTotalBytes)
	if limit >= 2 && headLimit == 0 {
		headLimit = 1
	}
	tailLimit = limit - headLimit
	return headLimit, tailLimit
}

func newCapture(limit int, keepTail bool, onOutput io.Writer) *lockedCapture {
	c := &lockedCapture{
		onOutput: onOutput,
		keepTail: keepTail,
	}
	if keepTail {
		c.headLimit, c.tailLimit = headTailSplit(limit)
	} else {
		c.lw = limitWriter{w: &c.buf, limit: limit}
	}
	return c
}

func (c *lockedCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.keepTail {
		c.writeHeadTailLocked(p)
	} else {
		_, _ = c.lw.Write(p)
	}
	c.total += int64(len(p))
	c.mu.Unlock()
	// Outside mu, so a slow sink cannot hold up snapshot at a deadline.
	if c.onOutput != nil && len(p) > 0 {
		_, _ = c.onOutput.Write(p)
	}
	return len(p), nil
}

// written is how many bytes have been written so far, kept or not.
func (c *lockedCapture) written() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.total
}

// liveOutput passes output on to w one chunk at a time, whichever stream it
// came from, until stop. It never reports an error: see procSpec.onOutput.
type liveOutput struct {
	mu      sync.Mutex
	w       io.Writer
	stopped atomic.Bool
}

func (l *liveOutput) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.stopped.Load() {
		_, _ = l.w.Write(p)
	}
	return len(p), nil
}

// stop ends the forwarding. It does not wait for a write in progress, which a
// blocked sink could hold forever.
func (l *liveOutput) stop() { l.stopped.Store(true) }

func (c *lockedCapture) writeHeadTailLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(c.head) < c.headLimit {
		need := c.headLimit - len(c.head)
		if len(p) <= need {
			c.head = append(c.head, p...)
			return
		}
		c.head = append(c.head, p[:need]...)
		p = p[need:]
	}
	if c.tailLimit <= 0 {
		c.dropped += len(p)
		return
	}
	if len(p) >= c.tailLimit {
		prevTailLen := len(c.tail)
		if c.tailFull {
			prevTailLen = c.tailLimit
		}
		c.dropped += prevTailLen + (len(p) - c.tailLimit)
		if len(c.tail) < c.tailLimit {
			c.tail = make([]byte, c.tailLimit)
		}
		copy(c.tail, p[len(p)-c.tailLimit:])
		c.tailPos = 0
		c.tailFull = true
		return
	}
	if !c.tailFull {
		if len(c.tail)+len(p) <= c.tailLimit {
			c.tail = append(c.tail, p...)
			if len(c.tail) == c.tailLimit {
				c.tailPos = 0
				c.tailFull = true
			} else {
				c.tailPos = len(c.tail)
			}
			return
		}
		fill := c.tailLimit - len(c.tail)
		c.tail = append(c.tail, p[:fill]...)
		rem := p[fill:]
		copy(c.tail, rem)
		c.tailPos = len(rem)
		c.tailFull = true
		c.dropped += len(rem)
		return
	}
	c.dropped += len(p)
	first := min(len(p), c.tailLimit-c.tailPos)
	copy(c.tail[c.tailPos:], p[:first])
	if first < len(p) {
		copy(c.tail, p[first:])
	}
	c.tailPos = (c.tailPos + len(p)) % c.tailLimit
}

// snapshot copies what has been captured so far, the truncation note, and how
// many bytes the cap discarded.
func (c *lockedCapture) snapshot() ([]byte, string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.keepTail {
		return bytes.Clone(c.buf.Bytes()), c.lw.truncationNote(), c.lw.dropped
	}
	tailLen := len(c.tail)
	if c.tailFull {
		tailLen = c.tailLimit
	}
	if c.dropped == 0 {
		out := make([]byte, 0, len(c.head)+tailLen)
		out = append(out, c.head...)
		if c.tailFull {
			out = append(out, c.tail[c.tailPos:]...)
			out = append(out, c.tail[:c.tailPos]...)
		} else {
			out = append(out, c.tail...)
		}
		return out, "", 0
	}
	note := truncationNoteFor(len(c.head)+tailLen, c.dropped)
	out := make([]byte, 0, len(c.head)+len(note)+2+tailLen)
	out = append(out, c.head...)
	if len(c.head) > 0 && c.head[len(c.head)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, note...)
	if tailLen > 0 {
		out = append(out, '\n')
		if c.tailFull {
			out = append(out, c.tail[c.tailPos:]...)
			out = append(out, c.tail[:c.tailPos]...)
		} else {
			out = append(out, c.tail...)
		}
	}
	return out, note, c.dropped
}

// limitWriter forwards at most limit bytes to w and silently discards the rest,
// while remaining a well-behaved io.Writer.
//
// That second half is the whole point. io.Writer requires a short return to
// carry a non-nil error, and os/exec copies a child's stdout with io.Copy,
// which enforces it: the write that straddled the cap used to return
// (truncated, nil), io.Copy turned that into io.ErrShortWrite, os/exec closed
// the pipe, and the child took SIGPIPE. A command that had already run to
// completion was then reported as a failure — "failed to execute command" from
// exec_command, and "git … failed with exit code 141" from the git tools — for
// work whose side effects were already on disk. Capping output is not a reason
// to kill the process producing it, and it is never a reason to call a
// successful command failed.
//
// dropped counts what the cap ate, so a truncated capture can say so rather
// than passing a partial sample off as the whole output.
type limitWriter struct {
	w       io.Writer
	limit   int
	wrote   int
	dropped int
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.wrote >= l.limit {
		l.dropped += len(p)
		return len(p), nil
	}
	remaining := l.limit - l.wrote
	if len(p) <= remaining {
		n, err := l.w.Write(p)
		l.wrote += n
		return n, err
	}
	n, err := l.w.Write(p[:remaining])
	l.wrote += n
	if err != nil {
		// A real downstream failure is still short, and still an error.
		return n, err
	}
	l.dropped += len(p) - remaining
	return len(p), nil
}

// truncated reports whether the cap discarded anything.
func (l *limitWriter) truncated() bool { return l.dropped > 0 }

// truncationNote renders the discarded byte count for a result, so a capped
// capture is never presented as complete coverage.
func (l *limitWriter) truncationNote() string {
	if !l.truncated() {
		return ""
	}
	return truncationNoteFor(l.wrote, l.dropped)
}

// truncationNoteFor is the wording of a capped capture, given what was kept
// and what was dropped.
//
// Separate from truncationNote so a caller that captured more than its share
// and cut the rest itself — the untracked-file fan-out in verify.go does —
// reports the cut in exactly the words the cap would have used. Two spellings
// of one fact would be a diff whose degradation notes depend on how it was
// scheduled.
func truncationNoteFor(wrote, dropped int) string {
	return fmt.Sprintf("[output truncated: %d bytes captured, %d further bytes discarded]",
		wrote, dropped)
}
