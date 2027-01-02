//go:build unix

package codingagent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// unexpectedCloseErr reports whether err from Close/close is unexpected on Unix.
func unexpectedCloseErr(err error) bool { return err != nil }

// pidAlive says whether pid names a live process; a zombie still counts, as it
// does for kill(2).
func pidAlive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// killOnCleanup SIGKILLs pid (a group when negative) once the test ends,
// whatever it concluded. A target already gone is the expected case, not an
// error.
func killOnCleanup(t *testing.T, pid int) {
	t.Helper()
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("cleanup: kill %d: %v", pid, err)
		}
	})
}

// startStranger starts an unrelated process in a group of its own, standing in
// for whatever takes a group number after the agent's group is gone. It is not
// cancelled with t.Context(): that ends before cleanups run, and os/exec would
// then SIGKILL the stranger into an unreaped zombie, which Darwin's kill(2)
// answers with EPERM when the cleanup signals its group. Only the cleanups end
// it: the group is killed, then the process is reaped.
func startStranger(t *testing.T) *exec.Cmd {
	t.Helper()
	stranger := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/sleep", "30")
	stranger.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Wait reports the SIGKILL the group cleanup below sends; reaping is all
		// that is wanted from it.
		_ = stranger.Wait()
	})
	killOnCleanup(t, -stranger.Process.Pid)
	return stranger
}

// startGrandchildAgent starts perl as the provider with script, which receives
// the path where its grandchild writes its pid, and returns the connection and
// that pid once it is known. The grandchild is killed on cleanup whatever the
// test concluded, so a failing assertion never leaves it running.
func startGrandchildAgent(t *testing.T, script string) (*connection, int) {
	t.Helper()
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("no perl to start a grandchild")
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	c, err := startConnection(t.Context(), perl, []string{"-e", script, pidFile}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The test asserts on its own close(); this one only makes sure the
		// connection is shut, so a failed assertion leaves nothing running.
		_, _ = c.close()
	})
	var pid int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && n > 0 {
			pid = n
			break
		}
	}
	if pid == 0 {
		t.Fatal("the grandchild never reported its pid")
	}
	killOnCleanup(t, pid)
	return c, pid
}

// A grandchild that ignores SIGTERM and holds the agent's stdout open does not
// survive close(): the agent leads its own process group and cancel kills the
// group while Wait is still pending. This pins that behaviour; it is not the
// case close() used to get wrong (see the test below).
func TestCloseKillsAGrandchildThatIgnoresStdinClosureAndHoldsStdout(t *testing.T) {
	c, grandchild := startGrandchildAgent(t, `
		if (fork() == 0) {
			open(F, ">$ARGV[0]"); print F $$; close F;
			$SIG{TERM} = "IGNORE"; $SIG{HUP} = "IGNORE";
			sleep 30; exit 0;
		}
		sleep 30`)
	exit, err := c.close()
	if !exit.Reaped {
		t.Fatalf("close: exit = %+v, err = %v, want the agent reaped", exit, err)
	}
	for deadline := time.Now().Add(2 * time.Second); pidAlive(grandchild) && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if pidAlive(grandchild) {
		t.Fatalf("grandchild %d survived close()", grandchild)
	}
}

// countSignals replaces signalGroup with one that counts and still delivers.
func countSignals(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := signalGroup
	signalGroup = func(pid int) { n.Add(1); old(pid) }
	t.Cleanup(func() { signalGroup = old })
	return &n
}

// The shape cmd.Cancel cannot reach: the agent exits, a grandchild in its group
// has redirected stdout and stderr away, so Wait has already returned and there
// is nothing left for cancel to interrupt. close() used to report the agent
// reaped with a nil error while the grandchild, which can still write the
// checkout, ran on. The group is now killed once, as the agent is reaped, and
// close() only waits for it.
func TestCloseKillsAGrandchildThatRedirectedItsStdioAfterTheAgentExited(t *testing.T) {
	signals := countSignals(t)
	c, grandchild := startGrandchildAgent(t, `
		if (fork() == 0) {
			open(STDOUT, ">/dev/null"); open(STDERR, ">/dev/null");
			open(F, ">$ARGV[0]"); print F $$; close F;
			sleep 30; exit 0;
		}
		select(undef, undef, undef, 0.01) until -s $ARGV[0];
		exit 0`)
	<-c.done
	if n := signals.Load(); n != 1 {
		t.Fatalf("the group was signalled %d times as the agent was reaped, want once", n)
	}
	exit, err := c.close()
	if !exit.Reaped || exit.Code != 0 || exit.GroupLive || err != nil {
		t.Fatalf("close: exit = %+v, err = %v, want the agent reaped with code 0 and no error", exit, err)
	}
	if pidAlive(grandchild) {
		t.Fatalf("grandchild %d is still running after close() reported the agent reaped", grandchild)
	}
	if n := signals.Load(); n != 1 {
		t.Fatalf("close() signalled the group (%d signals in all); only the reap-time sweep may", n)
	}
}

// A group found empty when the agent is reaped is never signalled or probed
// again: its number is free, and a later close() must not reach whatever process
// group has taken it. The stranger here is given the agent's group number.
func TestCloseNeverTouchesAGroupThatWasEmptyWhenTheAgentWasReaped(t *testing.T) {
	signals := countSignals(t)
	c, err := startConnection(t.Context(), "/bin/sh", []string{"-c", "exit 0"}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-c.done
	stranger := startStranger(t)
	c.pid = stranger.Process.Pid // the number the agent's group had, now held by another group
	exit, err := c.close()
	if !exit.Reaped || exit.GroupLive || err != nil {
		t.Fatalf("close: exit = %+v, err = %v, want a clean confirmation without looking at the number", exit, err)
	}
	if n := signals.Load(); n != 0 {
		t.Fatalf("close() or the sweep signalled %d times with nothing in the group", n)
	}
	if !pidAlive(stranger.Process.Pid) {
		t.Fatal("an unrelated process group was killed")
	}
}

// A group that had a member when the agent was reaped and was empty by the time
// close() ran (the member exited on its own) is the case a reap-time snapshot got
// wrong: close() signalled the number with no fresh look, and by then another
// process group could hold it. Only the sweep, which probes first, signals now.
func TestCloseNeverSignalsAfterTheSweepEvenIfTheNumberIsReusedByAnotherGroup(t *testing.T) {
	signals := countSignals(t)
	realProbe := probeGroup
	var swept atomic.Bool
	probeGroup = func(pid int) groupProbe { // a member exists at the sweep, and only then
		if swept.CompareAndSwap(false, true) {
			return groupProbePresent
		}
		return realProbe(pid)
	}
	oldBudget := reapBudget
	reapBudget = 200 * time.Millisecond
	t.Cleanup(func() { probeGroup, reapBudget = realProbe, oldBudget })
	c, err := startConnection(t.Context(), "/bin/sh", []string{"-c", "exit 0"}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-c.done
	stranger := startStranger(t)
	c.pid = stranger.Process.Pid
	// The stranger's group reads as a live member, so close() reports one; what
	// this test is about is that nothing but the sweep signalled.
	_, _ = c.close()
	if n := signals.Load(); n != 1 {
		t.Fatalf("%d signals in all, want only the sweep's", n)
	}
	if !pidAlive(stranger.Process.Pid) {
		t.Fatal("close() killed an unrelated process group that held the number")
	}
}

// Repeated and concurrent close calls agree and do not race (run with -race).
func TestConcurrentCloseOfAnAgentWithAGroupAgrees(t *testing.T) {
	c, _ := startGrandchildAgent(t, `
		if (fork() == 0) {
			open(STDOUT, ">/dev/null"); open(STDERR, ">/dev/null");
			open(F, ">$ARGV[0]"); print F $$; close F;
			sleep 30; exit 0;
		}
		sleep 30`)
	var wg sync.WaitGroup
	exits := make([]Exit, 8)
	errs := make([]error, 8)
	for i := range exits {
		wg.Add(1)
		go func() { defer wg.Done(); exits[i], errs[i] = c.close() }()
	}
	wg.Wait()
	for i := range exits {
		if !exits[i].Reaped || exits[i].GroupLive || errs[i] != nil {
			t.Errorf("close #%d: exit = %+v, err = %v", i, exits[i], errs[i])
		}
	}
}

// A zombie left in the group by a process that has itself left the group (setsid)
// and never waits cannot be cleared by SIGKILL, and kill(2) cannot tell it from a
// running member. The group stays reported live for as long as that parent lives:
// the known limit of group liveness, which fails closed.
func TestAZombieOrphanedInTheGroupByAParentOutsideItIsReportedLive(t *testing.T) {
	oldBudget := reapBudget
	reapBudget = time.Second
	t.Cleanup(func() { reapBudget = oldBudget })
	c, _ := startGrandchildAgent(t, `
		use POSIX;
		if (fork() == 0) {
			if (fork() == 0) { sleep 300; exit 0 }
			POSIX::setsid();
			open(F, ">$ARGV[0]"); print F $$; close F;
			sleep 300; exit 0;
		}
		select(undef, undef, undef, 0.01) until -s $ARGV[0];
		exit 0`)
	<-c.done
	exit, err := c.close()
	if !exit.Reaped || !exit.GroupLive || err == nil {
		t.Fatalf("close: exit = %+v, err = %v, want the zombie-held group reported live", exit, err)
	}
}

// listStubMember makes the group listing report one member that never changes,
// the member a stubbed probe stands in for: a probe that says "alive" for an
// agent that left no real member would otherwise meet an empty listing, which
// the product reads as a free number.
func listStubMember(t *testing.T) {
	t.Helper()
	stubSnapshot(t, func(int) ([]groupMember, error) { return []groupMember{{pid: 1, start: 1}}, nil })
}

// A member that outlives SIGKILL cannot be produced with a real process, so the
// probe is replaced. close() must then say the group is not gone, within the
// budget, and stay able to confirm it on a later call (the reaper in serve
// calls it again) once the member is.
func TestCloseReportsAProcessGroupThatOutlivesSIGKILL(t *testing.T) {
	listStubMember(t)
	var alive atomic.Bool
	alive.Store(true)
	oldProbe, oldBudget := probeGroup, reapBudget
	probeGroup, reapBudget = func(int) groupProbe {
		if alive.Load() {
			return groupProbePresent
		}
		return groupProbeGone
	}, 150*time.Millisecond
	t.Cleanup(func() { probeGroup, reapBudget = oldProbe, oldBudget })
	c, err := startConnection(t.Context(), "/bin/sh", []string{"-c", "exit 0"}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-c.done
	start := time.Now()
	exit, err := c.close()
	if err == nil || !strings.Contains(err.Error(), "still has a live member") {
		t.Fatalf("close: err = %v, want the live group reported", err)
	}
	if !exit.Reaped || exit.Code != 0 || !exit.GroupLive {
		t.Fatalf("close: exit = %+v, want the direct child reported reaped with code 0 and GroupLive beside the error", exit)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("close took %v, want it bounded by the reap budget", elapsed)
	}
	alive.Store(false)
	if exit, err = c.close(); err != nil || !exit.Reaped || exit.GroupLive {
		t.Fatalf("close once the group is gone: exit = %+v, err = %v, want a clean confirmation", exit, err)
	}
}

// slowWaitConnection is a connection whose Wait finishes only after waitTakes,
// measured from the call, and whose group, as probed, empties groupGoneAfter
// later still: the shape a single timer shared by Wait and the group got wrong.
func slowWaitConnection(t *testing.T, budget, waitTakes, groupGoneAfter time.Duration) (*connection, *atomic.Bool) {
	t.Helper()
	listStubMember(t)
	var alive atomic.Bool
	alive.Store(true)
	oldProbe, oldBudget := probeGroup, reapBudget
	probeGroup, reapBudget = func(int) groupProbe {
		if alive.Load() {
			return groupProbePresent
		}
		return groupProbeGone
	}, budget
	t.Cleanup(func() { probeGroup, reapBudget = oldProbe, oldBudget })
	c, err := startConnection(t.Context(), "/bin/sh", []string{"-c", "exit 0"}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-c.done // the real Wait is over; the one close() sees is staged below
	staged := make(chan struct{})
	c.done = staged
	go func() {
		time.Sleep(waitTakes)
		close(staged)
		time.Sleep(groupGoneAfter)
		alive.Store(false)
	}()
	return c, &alive
}

// Wait taking most of the budget must not leave the group none: a member that is
// gone a moment after Wait returned is gone, and the group gets a budget of its
// own that starts when Wait does.
func TestCloseGivesTheGroupItsOwnBudgetAfterASlowWait(t *testing.T) {
	c, _ := slowWaitConnection(t, 400*time.Millisecond, 350*time.Millisecond, 200*time.Millisecond)
	exit, err := c.close()
	if err != nil || !exit.Reaped || exit.GroupLive {
		t.Fatalf("close: exit = %+v, err = %v, want the group confirmed gone: it emptied 200ms after Wait returned, inside a fresh 400ms budget", exit, err)
	}
}

// A member still alive at the end of the group's own budget is still reported
// live (the hold stays), and the whole of close() stays within two budgets.
func TestCloseStillFailsClosedWhenTheGroupOutlivesItsOwnBudget(t *testing.T) {
	c, _ := slowWaitConnection(t, 200*time.Millisecond, 150*time.Millisecond, time.Hour)
	start := time.Now()
	exit, err := c.close()
	if err == nil || !strings.Contains(err.Error(), "still has a live member") || !exit.Reaped || !exit.GroupLive {
		t.Fatalf("close: exit = %+v, err = %v, want the live group reported", exit, err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("close took %v, want the Wait (150ms) plus the group's full 200ms budget, and no more than two budgets", elapsed)
	}
}

func TestClassifyGroupKillDistinguishesGonePresentAndPermDenied(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want groupProbe
	}{
		{"nil is present", nil, groupProbePresent},
		{"ESRCH is gone", syscall.ESRCH, groupProbeGone},
		{"EPERM is permission denied", syscall.EPERM, groupProbePermDenied},
		{"other errno fails closed as present", syscall.EINVAL, groupProbePresent},
	}
	for _, tc := range cases {
		if got := classifyGroupKill(tc.err); got != tc.want {
			t.Errorf("%s: classifyGroupKill(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
	if got := groupAlive(0); got != groupProbeGone {
		t.Errorf("groupAlive(0) = %v, want groupProbeGone", got)
	}
	if got := groupAlive(-1); got != groupProbeGone {
		t.Errorf("groupAlive(-1) = %v, want groupProbeGone", got)
	}
}

// Regression test for Linux /proc hidepid=2: kill(-pgid, 0) returning EPERM
// with an empty /proc snapshot must keep the group live (fail-closed) rather
// than trusting the empty snapshot and releasing checkout holds early.
func TestCloseTreatsEPERMWithEmptySnapshotAsLiveUntilESRCH(t *testing.T) {
	var snapshots atomic.Int32
	stubSnapshot(t, func(int) ([]groupMember, error) {
		snapshots.Add(1)
		return nil, nil
	})
	signals := countSignals(t)
	var state atomic.Uint32
	state.Store(uint32(groupProbePermDenied))
	oldProbe, oldBudget := probeGroup, reapBudget
	probeGroup = func(int) groupProbe { return groupProbe(state.Load()) }
	reapBudget = 120 * time.Millisecond
	t.Cleanup(func() { probeGroup, reapBudget = oldProbe, oldBudget })

	c, err := startConnection(t.Context(), "/bin/sh", []string{"-c", "exit 0"}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-c.done
	if c.groupGone.Load() {
		t.Fatal("sweepGroup latched groupGone on EPERM")
	}
	if c.membersKnown {
		t.Fatal("sweepGroup marked membersKnown=true on EPERM")
	}
	if n := signals.Load(); n != 1 {
		t.Fatalf("sweepGroup signalled %d times, want 1", n)
	}

	exit, err := c.close()
	if err == nil || !strings.Contains(err.Error(), "still has a live member") {
		t.Fatalf("close on EPERM: err = %v, want live member error", err)
	}
	if !exit.Reaped || !exit.GroupLive {
		t.Fatalf("close on EPERM: exit = %+v, want Reaped=true GroupLive=true", exit)
	}
	if c.groupGone.Load() {
		t.Fatal("groupGone was latched while EPERM persisted")
	}

	// Once the hidden UID-changed descendant exits, kill(-pgid, 0) answers ESRCH
	// and a subsequent close confirms the group gone cleanly.
	state.Store(uint32(groupProbeGone))
	exit, err = c.close()
	if err != nil || !exit.Reaped || exit.GroupLive {
		t.Fatalf("close after ESRCH: exit = %+v, err = %v, want clean confirmation", exit, err)
	}
	if !c.groupGone.Load() {
		t.Fatal("groupGone was not latched after ESRCH")
	}
}

// Regression test for Linux /proc hidepid=2 when a same-UID member was visible
// during sweepGroup (so membersKnown=true), that visible member exited, and a
// hidden UID-changed descendant remains so kill(-pgid, 0) returns EPERM during
// polling. groupLive must still report live without rescanning /proc.
func TestGroupLiveTreatsEPERMAsLiveEvenAfterCleanSnapshotExits(t *testing.T) {
	var snapshots atomic.Int32
	stubSnapshot(t, func(int) ([]groupMember, error) {
		snapshots.Add(1)
		return nil, nil
	})
	oldProbe := probeGroup
	probeGroup = func(int) groupProbe { return groupProbePermDenied }
	t.Cleanup(func() { probeGroup = oldProbe })

	c := &connection{
		pid:          4242,
		members:      []groupMember{{pid: 4243, start: 99}},
		membersKnown: true,
	}
	live, err := c.groupLive()
	if err != nil || !live {
		t.Fatalf("groupLive on EPERM with exited snapshot = (%v, %v), want (true, nil)", live, err)
	}
	if snapshots.Load() != 0 {
		t.Fatalf("groupLive triggered %d snapshot scans on EPERM, want 0", snapshots.Load())
	}
}

// Regression test for unsupported platforms: sweepGroup must not latch
// groupGone, and groupLive/awaitGroup/close must report
// ErrProcessGroupUnsupported immediately without waiting for reapBudget.
func TestUnsupportedPlatformReportsErrProcessGroupUnsupportedWithoutLatchingGone(t *testing.T) {
	var snapshots, signals atomic.Int32
	stubSnapshot(t, func(int) ([]groupMember, error) {
		snapshots.Add(1)
		return nil, nil
	})
	oldProbe, oldSignal, oldBudget := probeGroup, signalGroup, reapBudget
	probeGroup = func(int) groupProbe { return groupProbeUnsupported }
	signalGroup = func(int) { signals.Add(1) }
	reapBudget = 2 * time.Second
	t.Cleanup(func() { probeGroup, signalGroup, reapBudget = oldProbe, oldSignal, oldBudget })

	c, err := startConnection(t.Context(), "/bin/sh", []string{"-c", "exit 0"}, t.TempDir(), func([]byte) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-c.done
	if c.groupGone.Load() {
		t.Fatal("sweepGroup latched groupGone on unsupported platform")
	}
	if snapshots.Load() != 0 || signals.Load() != 0 {
		t.Fatalf("sweepGroup on unsupported platform: snapshots=%d signals=%d, want 0, 0", snapshots.Load(), signals.Load())
	}

	live, err := c.groupLive()
	if live || !errors.Is(err, ErrProcessGroupUnsupported) {
		t.Fatalf("groupLive on unsupported platform = (%v, %v), want (false, ErrProcessGroupUnsupported)", live, err)
	}

	start := time.Now()
	exit, err := c.close()
	if elapsed := time.Since(start); elapsed >= reapBudget {
		t.Fatalf("close on unsupported platform waited %v (reapBudget=%v), want immediate return", elapsed, reapBudget)
	}
	if !errors.Is(err, ErrProcessGroupUnsupported) {
		t.Fatalf("close on unsupported platform: err = %v, want ErrProcessGroupUnsupported", err)
	}
	if !exit.Reaped || exit.GroupLive {
		t.Fatalf("close on unsupported platform: exit = %+v, want Reaped=true GroupLive=false", exit)
	}
	if c.groupGone.Load() {
		t.Fatal("close latched groupGone on unsupported platform")
	}
}
