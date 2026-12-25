//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// childrenReapBound is how long ending the process's leftover children may
// take, in all: listing them, and then waiting for the kill to land.
const childrenReapBound = 3 * time.Second

// psCandidates are where the system's ps lives: /bin on macOS, and on Linux
// /bin or, where /bin is a link to it, /usr/bin. Never PATH: a directory the
// agent can write to may be on it, and a ps found there could name any process
// the user owns as ours (the class of ft-6ff33aaf).
var psCandidates = []string{"/bin/ps", "/usr/bin/ps"}

// trustedPS returns the system ps, resolved and judged outside the agent's
// reach, or false when there is none.
func trustedPS() (string, bool) {
	for _, c := range psCandidates {
		if p, ok := trustedResolved(c); ok {
			return p, true
		}
	}
	return "", false
}

// endLeftoverChildren kills every child this process still has and waits,
// bounded, until each is gone. It returns a problem for the caller to report,
// or "" when every child was ended or none was there.
//
// The TUI's index refresh runs a `devmap` that leads its own process group, and
// the client abandons that call as soon as the run's context is cancelled: the
// SIGKILL to the group is sent by a goroutine of the exec package that the
// exiting process does not wait for. Under load the process can be gone first,
// and the build it orphaned went on writing .devcouncil/codeintel
// (ft-90ef3b78). The client does not hand out the pid, so the process table is
// the one place left to find it.
//
// This is a mitigation. The cause is in DevCouncil, where the devmap client's
// invoke abandons the call instead of waiting for the cancel to be carried out
// (ft-4e2e8926: invoke should use RunBoundedWithCleanup, and Probe should run
// with a cancellable context); once that lands this sweep has
// nothing to find, and should be removed.
//
// It is every child, not only devmap's: at this point the run is over, the
// turns have been waited for and the sessions released, so nothing still
// running under this process has an owner that is going to end it. A child that
// leads a group is killed with the group, so what it spawned goes too.
//
// The one exception is the `manvi serve` daemon this process started for a
// scheduled wake-up (serveDaemons). It has an owner, itself: it is there to run
// what is due once the terminal is gone, and exits when it has nothing to do.
//
// Without a trusted ps there is no sweep, and that is reported; it is never
// replaced by one found on PATH. Each child is checked to still be this
// process's own immediately before it is killed, because one listed a moment
// ago may have exited and been reaped, and its pid handed to a stranger. What
// is left is the gap between that check and the kill itself: milliseconds
// under load (the ps exiting and a goroutine waking), against a pid that would
// have to be reused in that time. A child that could not be checked is left
// alone and named in the result: unverified means not killed, never unreported.
func endLeftoverChildren() string {
	ps, ok := trustedPS()
	if !ok {
		return "no trusted ps was found, so children that outlived the run were not looked for"
	}
	ctx, cancel := context.WithTimeout(context.Background(), childrenReapBound) //nolint:gocritic // post-run child reaping runs after the run context has ended
	defer cancel()
	rows, err := childRows(ctx, ps)
	if err != nil {
		return "the process table could not be read, so children that outlived the run were not looked for: " + err.Error()
	}
	self := os.Getpid()
	var live []childRow
	var unchecked []int
	for i, r := range rows {
		if !needsEnding(r) {
			continue
		}
		if ctx.Err() != nil {
			// The shared bound ran out before this child's turn.
			for _, rest := range rows[i:] {
				if needsEnding(rest) {
					unchecked = append(unchecked, rest.pid)
				}
			}
			break
		}
		// Re-read now: the listing is stale, and a pid is only ours while its
		// parent is.
		ppid, exists, err := parentOf(ctx, ps, r.pid)
		switch {
		case err != nil:
			// Could not verify. Not killed, which is right, and not silent
			// either: a check that did not run is not one that passed.
			unchecked = append(unchecked, r.pid)
			continue
		case !exists || ppid != self:
			continue
		}
		if r.pgid == r.pid {
			proc.KillGroup(r.pid)
		} else {
			_ = syscall.Kill(r.pid, syscall.SIGKILL)
		}
		live = append(live, r)
	}
	var left, unverified []int
	for _, r := range live {
		switch gone(ctx, ps, r) {
		case goneNo:
			left = append(left, r.pid)
		case goneUnknown:
			unverified = append(unverified, r.pid)
		}
	}
	var problems []string
	if len(unchecked) > 0 {
		problems = append(problems, fmt.Sprintf(
			"%d child process(es) could not be checked and were left running: %v", len(unchecked), unchecked))
	}
	if len(unverified) > 0 {
		problems = append(problems, fmt.Sprintf(
			"%d child process(es) were signalled but could not be confirmed gone, because the process table could not be read: %v",
			len(unverified), unverified))
	}
	if len(left) > 0 {
		problems = append(problems, fmt.Sprintf("child processes %v were still running at exit and could not be ended", left))
	}
	return strings.Join(problems, "; ")
}

// needsEnding says whether the sweep has anything to do about r. A live child
// does. A zombie is dead already and only its parent's Wait is missing, so it
// needs nothing itself; but a zombie that leads a group may have left live
// members behind it (a leader that exited before the processes it forked), and
// those are this process's to end like any other leftover. Whether it did is
// answered by the listing childRows already read (liveMembers: some non-zombie
// row shares the leader's pgid), not by a second ps whose failure would have to
// be turned into a guess about a process known to be dead. An unreaped leader
// still holds its pid and with it the group number, so such a group is ours and
// cannot have been handed to a stranger. A zombie that does not lead a group
// belongs to a group that is not its own, and is left alone.
//
// The live serve daemon is no leftover. One that has died is a zombie like any
// other, and what it left in its group is ended.
func needsEnding(r childRow) bool {
	if !r.zombie && r.pgid == r.pid && serveDaemons.has(r.pid) {
		return false
	}
	return !r.zombie || r.liveMembers
}

// gonePoll is how often a killed child is looked for, which costs a ps each time.
const gonePoll = 50 * time.Millisecond

// goneState is what gone found: the child is gone, is still there, or could not
// be told either way because the process table would not be read.
type goneState int

const (
	goneYes goneState = iota
	goneNo
	goneUnknown
)

// gone waits, until ctx ends, for the child to be gone. A child that has died
// but not been waited for is a zombie, which kill(2) still finds, so it counts
// as gone too: a group is gone when no member of it is anything but a zombie.
// Its parent's Wait is what removes it, in the goroutine that abandoned it.
// When ctx ends the answer is goneNo only if the table was read and showed a
// live member; a table that could not be read at the last look is goneUnknown,
// which is reported as unverified and never as "still running".
func gone(ctx context.Context, ps string, r childRow) goneState {
	target := r.pid
	if r.pgid == r.pid {
		target = -r.pid
	}
	var state goneState
	for {
		if err := syscall.Kill(target, 0); err == syscall.ESRCH {
			return goneYes
		}
		switch allZombies(ctx, ps, r) {
		case zombiesAll:
			return goneYes
		case zombiesUnread:
			state = goneUnknown
		default:
			state = goneNo
		}
		select {
		case <-ctx.Done():
			return state
		case <-time.After(gonePoll):
		}
	}
}

// zombieRead is what one read of the table showed about a group.
type zombieRead int

const (
	zombiesAll    zombieRead = iota // every member is a zombie or gone
	zombiesLive                     // a member is alive
	zombiesUnread                   // the table could not be read: nothing is shown
)

// allZombies reports, from one read of the table, whether every member of r's
// group (or r alone, when it does not lead one) is a zombie or gone. A table
// that cannot be read is zombiesUnread: not shown to be gone, and not shown to
// be alive either.
func allZombies(ctx context.Context, ps string, r childRow) zombieRead {
	rows, _, err := readTable(ctx, ps)
	if err != nil {
		return zombiesUnread
	}
	for _, row := range rows {
		member := row.pid == r.pid
		if r.pgid == r.pid {
			member = row.pgid == r.pid
		}
		if member && !row.zombie {
			return zombiesLive
		}
	}
	return zombiesAll
}

// procRow is one row of the process table.
type procRow struct {
	pid, ppid, pgid int
	zombie          bool
}

// readTable reads the whole process table in one ps call, and returns the pid
// of that ps, which is a child of this process while it runs and must not be
// mistaken for one that outlived the run. Every question about a process or a
// group is answered from a read of this shape, so a failure of it means the
// same thing wherever it happens.
func readTable(ctx context.Context, ps string) ([]procRow, int, error) {
	out, psPid, err := runPS(ctx, ps, "-A", "-o", "pid=,ppid=,pgid=,stat=")
	if err != nil {
		return nil, 0, err
	}
	var rows []procRow
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		pgid, e3 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		rows = append(rows, procRow{pid: pid, ppid: ppid, pgid: pgid, zombie: strings.HasPrefix(f[3], "Z")})
	}
	return rows, psPid, nil
}

type childRow struct {
	pid, pgid int
	zombie    bool
	// liveMembers is set on a child that leads a group (pgid == pid) when some
	// non-zombie process in the table, the child itself included, is in it.
	liveMembers bool
}

// runPS runs the trusted ps with args, bounded like every other exec boundary:
// a fork that never returns must not hold the exit. It returns what ps wrote
// and its own pid, which is a child of this process while it runs and must not
// be mistaken for one that outlived the run.
func runPS(ctx context.Context, ps string, args ...string) (string, int, error) {
	// #nosec G204 -- the system ps by absolute path, with literal arguments.
	cmd := exec.CommandContext(ctx, ps, args...)
	cmd.Env = childenv.Inherit() // ps needs no provider credential
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = time.Second
	var out strings.Builder
	cmd.Stdout = &out
	runErr, timedOut := proc.RunBounded(ctx, cmd.Run)
	if timedOut {
		return "", 0, ctx.Err()
	}
	if runErr != nil {
		return "", 0, runErr
	}
	return out.String(), cmd.Process.Pid, nil
}

// childRows lists this process's direct children, bar the ps that listed them,
// each with whether the group it leads still has a live member.
func childRows(ctx context.Context, ps string) ([]childRow, error) {
	table, psPid, err := readTable(ctx, ps)
	if err != nil {
		return nil, err
	}
	live := map[int]bool{}
	for _, row := range table {
		if !row.zombie && row.pid != psPid {
			live[row.pgid] = true
		}
	}
	self := os.Getpid()
	var rows []childRow
	for _, row := range table {
		if row.ppid != self || row.pid == psPid {
			continue
		}
		rows = append(rows, childRow{
			pid: row.pid, pgid: row.pgid, zombie: row.zombie,
			liveMembers: row.pgid == row.pid && live[row.pid],
		})
	}
	return rows, nil
}

// parentOf reads one process's parent. ps exits 1 when the pid does not exist,
// which is an answer (exists is false) once kill(2) agrees; any other failure, or a timeout, is an
// error and the process is unverified.
func parentOf(ctx context.Context, ps string, pid int) (ppid int, exists bool, err error) {
	out, _, err := runPS(ctx, ps, "-o", "ppid=", "-p", strconv.Itoa(pid))
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		// Believed only when the pid really is gone: a ps that exits 1 for a
		// process that still answers kill(2) has not said anything about it.
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			return 0, false, nil
		}
		return 0, false, err
	}
	if err != nil {
		return 0, false, err
	}
	ppid, err = strconv.Atoi(strings.TrimSpace(out))
	return ppid, err == nil, err
}
