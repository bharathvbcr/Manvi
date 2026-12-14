//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/ptytest"
)

const tuiHelperEnv = "MANVI_TUI_PTY_HELPER"

// TestTUIPtyHelper is the body of the re-executed binary: the same entry point
// `manvi tui` takes, on whatever terminal the parent gave it. It does nothing in
// an ordinary run.
func TestTUIPtyHelper(t *testing.T) {
	if os.Getenv(tuiHelperEnv) == "" {
		t.Skip("helper for the TUI pty tests")
	}
	if os.Getenv(tuiPanicEnv) != "" {
		http.DefaultTransport = panickingModel{}
	}
	os.Exit(exitStatus(os.Stdout, os.Stderr, []string{"tui"}))
}

// withEnv returns base with each KEY=value in set replacing any earlier entry of
// that key, so the child sees exactly one value per key.
func withEnv(base []string, set ...string) []string {
	replaced := map[string]bool{}
	for _, kv := range set {
		key, _, _ := strings.Cut(kv, "=")
		replaced[key] = true
	}
	env := make([]string, 0, len(base)+len(set))
	for _, kv := range base {
		if key, _, _ := strings.Cut(kv, "="); !replaced[key] {
			env = append(env, kv)
		}
	}
	return append(env, set...)
}

// ptyOutput collects what the child writes to its terminal.
type ptyOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *ptyOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *ptyOutput) len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Len()
}

func (o *ptyOutput) from(n int) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.buf.Bytes()[n:])
}

func (o *ptyOutput) contains(s string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return bytes.Contains(o.buf.Bytes(), []byte(s))
}

// ptyReadLag is how long a check waits for bytes the child already wrote.
var ptyReadLag = 5 * time.Second

// tailHas returns what the child wrote after mark once it holds every one of
// wants, waiting up to ptyReadLag for that, else what it holds then and false.
//
// The child's last words (its exit message, a panic's trace) go to the pty
// after the restore sequences restoredAfter waits for, and the reader goroutine
// that fills out is not synchronized with the process exiting: a check made
// the moment the process is reaped and the restore is seen can run before the
// reader has delivered bytes that are already in the pty. Manvi main 817095b2
// (run 47005498996, macOS) read the restore sequences and nothing after them,
// and failed "the stop was not reported".
func (o *ptyOutput) tailHas(mark int, wants ...string) (string, bool) {
	deadline := time.Now().Add(ptyReadLag)
	for {
		tail := o.from(mark)
		all := true
		for _, w := range wants {
			all = all && strings.Contains(tail, w)
		}
		if all || time.Now().After(deadline) {
			return tail, all
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The reader goroutine can deliver the child's last line after the restore
// sequences have been seen; tailHas waits for it instead of judging the buffer
// at that instant. Here the line arrives 100ms after the check starts.
func TestTailHasWaitsForBytesTheReaderHasNotDeliveredYet(t *testing.T) {
	out := &ptyOutput{}
	_, _ = out.Write([]byte("\x1b[?1049l"))
	mark := 0
	if tail := out.from(mark); strings.Contains(tail, "stopped by terminated") {
		t.Fatal("the line was already there; the test would prove nothing")
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = out.Write([]byte("manvi: stopped by terminated\r\n"))
	}()
	if tail, ok := out.tailHas(mark, "stopped by terminated"); !ok {
		t.Fatalf("a line delivered after the restore sequences was missed: %q", tail)
	}
	saved := ptyReadLag
	ptyReadLag = 200 * time.Millisecond
	defer func() { ptyReadLag = saved }()
	if _, ok := out.tailHas(mark, "never written"); ok {
		t.Fatal("tailHas reported text that was never written")
	}
}

// tuiOnAPty starts `manvi tui` as its own session on a fresh pty, waits for it
// to take the screen, and returns the process, the pty ends and its output.
func tuiOnAPty(t *testing.T) (cmd *exec.Cmd, master, slave *os.File, out *ptyOutput) {
	t.Helper()
	return tuiOnAPtyIn(t, t.TempDir())
}

// tuiOnAPtyIn is tuiOnAPty in a directory the caller chose, with extra
// environment entries (KEY=value) that replace any inherited value of the same
// key.
func tuiOnAPtyIn(t *testing.T, work string, extra ...string) (cmd *exec.Cmd, master, slave *os.File, out *ptyOutput) {
	t.Helper()
	return tuiOnAPtyOpts(t, work, false, extra...)
}

// tuiOnAPtyWithCttyIn is tuiOnAPtyIn with the pty slave attached as the child's
// controlling terminal (Setctty: true, Ctty: 0) so writing Ctrl-C (0x03) to
// master generates kernel SIGINT to the foreground process group in cooked mode.
// The child is then a session leader holding the slave as its controlling
// terminal, and on macOS its exit revokes the slave: the returned slave
// descriptor stops answering, so read the terminal's state through master.
func tuiOnAPtyWithCttyIn(t *testing.T, work string, extra ...string) (cmd *exec.Cmd, master, slave *os.File, out *ptyOutput) {
	t.Helper()
	return tuiOnAPtyOpts(t, work, true, extra...)
}

func tuiOnAPtyOpts(t *testing.T, work string, setctty bool, extra ...string) (cmd *exec.Cmd, master, slave *os.File, out *ptyOutput) {
	t.Helper()
	// #nosec G204 -- a literal git invocation in a test directory.
	if err := exec.CommandContext(t.Context(), "git", "init", "-q", work).Run(); err != nil {
		t.Skipf("git is needed for the project the TUI opens: %v", err)
	}
	master, slave = ptytest.Open(t)
	ptytest.SetWinsize(t, slave, 100, 30)

	// #nosec G204,G702 -- re-executes this test binary with a literal -test.run.
	cmd = exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTUIPtyHelper$")
	cmd.Dir = work
	own := append([]string{tuiHelperEnv + "=1", "HOME=" + t.TempDir(),
		"TERM=xterm-256color", "COLORTERM=truecolor", "LANG=en_US.UTF-8"}, extra...)
	cmd.Env = withEnv(os.Environ(), own...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: setctty, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the TUI: %v", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	out = &ptyOutput{}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				_, _ = out.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	deadline := time.Now().Add(60 * time.Second)
	for !out.contains("\x1b[?1049h") {
		if time.Now().After(deadline) {
			t.Fatalf("the TUI never took the alternate screen; it wrote %d bytes", out.len())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cmd, master, slave, out
}

// waitExit waits for the process to end and returns its error (nil is status 0).
func waitExit(t *testing.T, cmd *exec.Cmd, within time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("the TUI was still running %s after it was told to stop", within)
		return nil
	}
}

// restoredAfter checks everything a stopped TUI owes the terminal it took.
func restoredAfter(t *testing.T, master *os.File, out *ptyOutput, mark int) {
	t.Helper()
	// The sequences are written just before the process exits; give the pty
	// reader a moment to deliver them.
	want := map[string]string{
		"alternate screen": "\x1b[?1049l",
		"mouse reporting":  "\x1b[?1000l",
		"bracketed paste":  "\x1b[?2004l",
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		tail := out.from(mark)
		missing := ""
		for name, seq := range want {
			if !strings.Contains(tail, seq) {
				missing = name
			}
		}
		if missing == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the terminal was not given back: %s still set after the stop\ntail: %q", missing, tail)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ptytest.Cooked(t, master) {
		t.Fatal("the terminal was left in raw mode: echo or line editing is still off")
	}
}

// A TUI that is told to stop by its environment -- the window closing (SIGHUP),
// a supervisor (SIGTERM), or an interrupt that did not come through the keyboard
// (SIGINT; the terminal is raw, so Ctrl-C is a key) -- must leave the terminal as
// it found it and exit through the same path as a quit, which is what releases
// the sessions' leases and lets a running turn save its log. Without a handler
// the process died with the alternate screen, mouse reporting and bracketed
// paste still on and the tty raw.
func TestTUIStopSignalsRestoreTheTerminal(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		said string
	}{
		{"SIGTERM", syscall.SIGTERM, "stopped by terminated"},
		{"SIGHUP", syscall.SIGHUP, "stopped by hangup"},
		{"SIGINT", syscall.SIGINT, "stopped by interrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, master, _, out := tuiOnAPty(t)
			mark := out.len()
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("signalling the TUI: %v", err)
			}
			err := waitExit(t, cmd, 30*time.Second)
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("a stopped TUI exited with %v, want status 1", err)
			}
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				t.Fatalf("the TUI was killed by %v instead of shutting down", ws.Signal())
			}
			if ee.ExitCode() != 1 {
				t.Fatalf("exit status %d, want 1", ee.ExitCode())
			}
			restoredAfter(t, master, out, mark)
			if tail, ok := out.tailHas(mark, tc.said); !ok {
				t.Fatalf("the stop was not reported (want %q): %q", tc.said, tail)
			}
		})
	}
}

// The control: the keyboard quit restores the terminal the same way, so the
// signal paths above are held to what a normal exit does.
func TestTUIQuitKeyRestoresTheTerminal(t *testing.T) {
	cmd, master, _, out := tuiOnAPty(t)
	mark := out.len()
	// Ctrl-Q twice: the first arms the confirmation, the second quits.
	if _, err := master.Write([]byte{0x11}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := master.Write([]byte{0x11}); err != nil {
		t.Fatal(err)
	}
	if err := waitExit(t, cmd, 30*time.Second); err != nil {
		t.Fatalf("a keyboard quit exited with %v", err)
	}
	restoredAfter(t, master, out, mark)
}

// cancelOnSignal ends the run on the first signal, says which one it was, and
// leaves later signals to their default action.
func TestCancelOnSignalCancelsAndNamesTheSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	received, _, release := cancelOnSignal(cancel, syscall.SIGHUP)
	defer release()
	if received() != nil {
		t.Fatal("a signal was reported before one arrived")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the run was not cancelled by the signal")
	}
	if got := received(); got != syscall.SIGHUP {
		t.Fatalf("reported %v, want hangup", got)
	}
}

// Releasing the handler before any signal leaves nothing registered and the
// run uncancelled.
func TestCancelOnSignalReleaseStopsListening(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	received, _, release := cancelOnSignal(cancel, syscall.SIGUSR2)
	release()
	release() // idempotent
	if received() != nil || ctx.Err() != nil {
		t.Fatal("a released handler acted")
	}
}

// Pausing interrupt suppresses os.Interrupt while keeping SIGTERM and SIGHUP
// active, drains any queued os.Interrupt on resume, and re-arms os.Interrupt
// once all pause scopes resume.
func TestCancelOnSignalPauseInterrupt(t *testing.T) {
	t.Run("ignores SIGINT while paused, drains on resume, and cancels afterward", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		received, pauseInterrupt, release := cancelOnSignal(cancel, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer release()

		// probe observes the same os.Interrupt delivery from Go's signal
		// dispatcher so the test waits for actual delivery before calling
		// resume, avoiding a race with asynchronous signal_recv scheduling.
		probe := make(chan os.Signal, 1)
		signal.Notify(probe, os.Interrupt)
		defer signal.Stop(probe)
		sendAndWaitSIGINT := func() {
			t.Helper()
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			select {
			case <-probe:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for SIGINT delivery")
			}
			// Receiving on probe only proves probe was served. os/signal fans
			// a signal out to its listeners in map order while holding its
			// handlers lock, so the handler's channel may not have been sent
			// to yet; a resume racing ahead of that send would find nothing to
			// drain and let the late SIGINT cancel the run. Notify takes the
			// same lock, so re-registering probe (a no-op for a channel already
			// registered for os.Interrupt) returns only after the fan-out to
			// every listener has finished.
			signal.Notify(probe, os.Interrupt)
		}

		resume := pauseInterrupt()
		sendAndWaitSIGINT()
		if ctx.Err() != nil || received() != nil {
			t.Fatalf("SIGINT cancelled while paused: ctx=%v got=%v", ctx.Err(), received())
		}

		// Nested pause keeps suppression active until the outermost resume runs.
		resumeNested := pauseInterrupt()
		sendAndWaitSIGINT()
		resumeNested()
		sendAndWaitSIGINT()
		resume()
		resume() // idempotent

		// Stop the probe before checking post-resume cancellation so the
		// handler under test is the only listener.
		signal.Stop(probe)

		// Give the signal goroutine a chance to process anything still pending.
		time.Sleep(50 * time.Millisecond)
		if ctx.Err() != nil || received() != nil {
			t.Fatalf("queued SIGINT leaked across resume: ctx=%v got=%v", ctx.Err(), received())
		}

		// After resume, SIGINT cancels again.
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("SIGINT did not cancel after resume")
		}
		if got := received(); got != os.Interrupt {
			t.Fatalf("reported %v, want interrupt", got)
		}
	})

	t.Run("SIGTERM and SIGHUP still cancel while paused", func(t *testing.T) {
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
			t.Run(sig.String(), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				received, pauseInterrupt, release := cancelOnSignal(cancel, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
				defer release()

				resume := pauseInterrupt()
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Fatal(err)
				}
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Fatalf("%v did not cancel while SIGINT was paused", sig)
				}
				if got := received(); got != sig {
					t.Fatalf("reported %v, want %v", got, sig)
				}
				// Neither resume nor a new pause may block after shutdown.
				resume()
				pauseInterrupt()()
			})
		}
	})

	t.Run("pause and resume do not block after release", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		_, pauseInterrupt, release := cancelOnSignal(cancel, os.Interrupt, syscall.SIGTERM)
		resume := pauseInterrupt()
		release()
		resume()
		pauseInterrupt()()
		if ctx.Err() != nil {
			t.Fatalf("released handler unexpectedly cancelled ctx: %v", ctx.Err())
		}
	})
}

// A stop signal that arrives at any point before the run returns is reported,
// including one taken after the loop has ended, while leases are released; and
// the run's own failure is not hidden behind it.
func TestStoppedByNamesASignalThatArrivedAtAnyPoint(t *testing.T) {
	own := errors.New("the terminal went away")
	for _, tc := range []struct {
		name string
		sig  os.Signal
		run  error
		want string
	}{
		{"no signal, clean quit", nil, nil, ""},
		{"no signal, run failed", nil, own, own.Error()},
		{"signal, loop cancelled", syscall.SIGTERM, context.Canceled, "stopped by terminated"},
		{"signal after a clean loop exit, during release", syscall.SIGHUP, nil, "stopped by hangup"},
		{"signal, run failed for its own reason", syscall.SIGTERM, own, own.Error()},
	} {
		got := stoppedBy(tc.sig, tc.run)
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("%s: got %v, want nil", tc.name, got)
		case tc.want != "" && (got == nil || got.Error() != tc.want):
			t.Errorf("%s: got %v, want %q", tc.name, got, tc.want)
		}
	}
}

// slowIndexer writes a stand-in `devmap` that answers the capability probe at
// once and then, for any other command, records its pid and keeps writing into
// the state directory until it is killed -- an index build that is in flight
// when the TUI is told to stop. It returns the binary's path and the file the
// pid lands in.
func slowIndexer(t *testing.T) (binary, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	binary, pidFile = dir+"/devmap", dir+"/pid"
	script := `#!/bin/sh
case "$*" in *"manifest --help"*) echo "--graph-output"; exit 0;; esac
echo $$ > "` + pidFile + `.tmp" && mv "` + pidFile + `.tmp" "` + pidFile + `"
mkdir -p .devcouncil/codeintel
while :; do echo x >> .devcouncil/codeintel/writer; sleep 0.05; done
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil { // #nosec G306 -- an executable test stand-in.
		t.Fatal(err)
	}
	return binary, pidFile
}

// A stop signal ends the index refresh the TUI started. The refresh's devmap
// child leads its own process group, so it is not reached by anything aimed at
// the TUI, and the client abandons the call the moment the run is cancelled --
// the kill is delivered by a goroutine that the exiting process does not wait
// for. A build that outlived the TUI kept writing .devcouncil/codeintel after
// it had gone (ft-90ef3b78). Nothing the TUI started may be running when it has
// exited.
func TestTUIStopSignalLeavesNoIndexerRunning(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			binary, pidFile := slowIndexer(t)
			cmd, _, _, _ := tuiOnAPtyIn(t, t.TempDir(), "MANVI_MAP_BINARY="+binary)

			var pid int
			deadline := time.Now().Add(60 * time.Second)
			for pid == 0 {
				if b, err := os.ReadFile(pidFile); err == nil { // #nosec G304 -- a path this test made.
					pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				}
				if pid == 0 && time.Now().After(deadline) {
					t.Fatal("the TUI never started the index refresh")
				}
				time.Sleep(10 * time.Millisecond)
			}
			// Whatever happens to the TUI below, this one is not left running.
			t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })

			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatalf("signalling the TUI: %v", err)
			}
			_ = waitExit(t, cmd, 30*time.Second)
			// The group may take a moment to be reaped once it is dead (init
			// reaps what the exited TUI left), so wait for that, bounded. A
			// group still being written to is not going to stop in that time.
			reaped := time.Now().Add(5 * time.Second)
			for syscall.Kill(-pid, 0) == nil {
				if time.Now().After(reaped) {
					t.Fatalf("the index refresh's process group %d was still running after the TUI exited", pid)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// The sweep finds the process table through the system ps, never through PATH.
// A ps placed first on PATH -- as a directory the agent can write to may be --
// that names a process which is not this one's child must not get it killed,
// and must not be run at all.
func TestTUIExitIgnoresAPsOnPath(t *testing.T) {
	victim := sacrificialProcess(t)
	dir := t.TempDir()
	ran := dir + "/ran"
	// Answers every question with "the victim is your child".
	script := "#!/bin/sh\ntouch " + ran + "\necho " + strconv.Itoa(victim) + " $PPID " + strconv.Itoa(victim) + " S\n"
	if err := os.WriteFile(dir+"/ps", []byte(script), 0o700); err != nil { // #nosec G306 -- an executable test stand-in.
		t.Fatal(err)
	}
	cmd, _, _, _ := tuiOnAPtyIn(t, t.TempDir(), "PATH="+dir+":"+os.Getenv("PATH"))
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = waitExit(t, cmd, 30*time.Second)
	if err := syscall.Kill(victim, 0); err != nil {
		t.Fatalf("a process that was not the TUI's child was killed at its exit: %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the ps on PATH was run")
	}
}

// The sweep ends a child of this process, with its group, and leaves a process
// that is not its child alone even when it is in the table.
func TestEndLeftoverChildrenKillsOnlyOwnChildren(t *testing.T) {
	stranger := sacrificialProcess(t)
	// #nosec G204 -- a literal sleep.
	own := exec.CommandContext(t.Context(), "sleep", "300")
	own.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := own.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = own.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = syscall.Kill(-own.Process.Pid, syscall.SIGKILL) })

	// Other tests in this binary may have left children of their own that
	// nobody waits for, so what the sweep reports about those is not asserted;
	// only what it does to these two.
	_ = endLeftoverChildren()
	select {
	case <-reaped:
	case <-time.After(10 * time.Second):
		t.Fatal("a child of this process was left running")
	}
	if err := syscall.Kill(stranger, 0); err != nil {
		t.Fatalf("a process that is not this one's child was killed: %v", err)
	}
}

// Without a trusted ps the sweep does nothing and says so; it does not look
// elsewhere.
func TestEndLeftoverChildrenSaysWhenThereIsNoTrustedPS(t *testing.T) {
	saved := psCandidates
	psCandidates = []string{t.TempDir() + "/ps"}
	t.Cleanup(func() { psCandidates = saved })
	if got := endLeftoverChildren(); !strings.Contains(got, "no trusted ps") {
		t.Fatalf("got %q, want a report that no trusted ps was found", got)
	}
}

// externalEditorStandIn writes a stand-in $VISUAL script that traps SIGINT
// (which POSIX shells only honor when SIGINT was not inherited as SIG_IGN),
// records its PID and any received SIGINT, and waits for doneFile before
// writing edited text and exiting.
func externalEditorStandIn(t *testing.T) (scriptPath, pidFile, readyFile, intFile, doneFile string) {
	t.Helper()
	dir := t.TempDir()
	scriptPath = dir + "/editor.sh"
	pidFile = dir + "/pid"
	readyFile = dir + "/ready"
	intFile = dir + "/sigint"
	doneFile = dir + "/done"
	script := `#!/bin/sh
trap 'echo int >> "` + intFile + `"' INT
echo $$ > "` + pidFile + `.tmp" && mv "` + pidFile + `.tmp" "` + pidFile + `"
touch "` + readyFile + `"
while [ ! -f "` + doneFile + `" ]; do
  sleep 0.05
done
printf 'edited draft\n' > "$1"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil { // #nosec G306 -- an executable test stand-in.
		t.Fatal(err)
	}
	return scriptPath, pidFile, readyFile, intFile, doneFile
}

// openExternalEditorOnPty sends Alt+E until the stand-in editor signals it has
// taken the terminal, and returns the editor's PID.
func openExternalEditorOnPty(t *testing.T, master *os.File, pidFile, readyFile string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			b, err := os.ReadFile(pidFile) // #nosec G304 -- a path this test made.
			if err == nil {
				if pid, convErr := strconv.Atoi(strings.TrimSpace(string(b))); convErr == nil && pid > 0 {
					return pid
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("external editor never started on the PTY")
		}
		_, _ = master.Write([]byte{0x1b, 'e'})
		time.Sleep(100 * time.Millisecond)
	}
}

// Pressing Ctrl-C while an external editor owns the terminal in cooked mode
// sends SIGINT to the foreground process group. The editor must receive SIGINT
// (not SIG_IGN) and stay alive, manvi must stay alive, and after the editor
// exits manvi must re-enter raw mode and re-arm SIGINT cancellation.
func TestTUIExternalEditorCtrlCStaysInEditor(t *testing.T) {
	scriptPath, pidFile, readyFile, intFile, doneFile := externalEditorStandIn(t)
	cmd, master, _, out := tuiOnAPtyWithCttyIn(t, t.TempDir(),
		"VISUAL="+scriptPath,
		"MANVI_HARNESS_INIT_ENABLED=false",
	)

	editorPid := openExternalEditorOnPty(t, master, pidFile, readyFile)
	t.Cleanup(func() { _ = syscall.Kill(editorPid, syscall.SIGKILL) })

	if !ptytest.Cooked(t, master) {
		t.Fatal("terminal was not in cooked mode while external editor was active")
	}

	// Send Ctrl-C (0x03) through the PTY so the kernel delivers SIGINT to the
	// foreground process group (both the editor and manvi).
	if _, err := master.Write([]byte{0x03}); err != nil {
		t.Fatalf("writing Ctrl-C to PTY: %v", err)
	}

	intDeadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(intFile); err == nil && strings.Contains(string(b), "int") { // #nosec G304 -- a path this test made.
			break
		}
		if time.Now().After(intDeadline) {
			t.Fatal("external editor did not receive SIGINT from Ctrl-C (was SIGINT ignored?)")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Give any unintended cancellation time to take effect, then verify both
	// the editor and manvi are still running.
	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(editorPid, 0); err != nil {
		t.Fatalf("external editor exited after Ctrl-C: %v", err)
	}
	if err := syscall.Kill(cmd.Process.Pid, 0); err != nil {
		t.Fatalf("manvi exited after Ctrl-C in external editor: %v", err)
	}

	// Let the editor exit cleanly and wait for manvi to re-enter raw mode and
	// apply the edited draft (which only happens after actionEditorDone is
	// posted, strictly after interrupt cancellation has resumed).
	editMark := out.len()
	if err := os.WriteFile(doneFile, []byte("done"), 0o600); err != nil {
		t.Fatal(err)
	}
	rawDeadline := time.Now().Add(10 * time.Second)
	for ptytest.Cooked(t, master) {
		if time.Now().After(rawDeadline) {
			t.Fatal("manvi did not re-enter raw mode after external editor exited")
		}
		time.Sleep(20 * time.Millisecond)
	}
	draftDeadline := time.Now().Add(10 * time.Second)
	for {
		if _, ok := out.tailHas(editMark, "edited draft"); ok {
			break
		}
		if time.Now().After(draftDeadline) {
			t.Fatal("manvi did not apply edited draft after external editor exited")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// SIGINT must be re-armed once editor completion has been delivered.
	mark := out.len()
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("signalling manvi after editor exit: %v", err)
	}
	err := waitExit(t, cmd, 30*time.Second)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("manvi after post-editor SIGINT exited with %v, want status 1", err)
	}
	restoredAfter(t, master, out, mark)
	if tail, ok := out.tailHas(mark, "stopped by interrupt"); !ok {
		t.Fatalf("post-editor SIGINT was not reported: %q", tail)
	}
}

// SIGTERM while an external editor is open must still cancel the root context,
// stop the editor, restore the terminal, and exit cleanly.
func TestTUIExternalEditorSIGTERMExitsCleanly(t *testing.T) {
	scriptPath, pidFile, readyFile, _, _ := externalEditorStandIn(t)
	cmd, master, _, out := tuiOnAPtyWithCttyIn(t, t.TempDir(),
		"VISUAL="+scriptPath,
		"MANVI_HARNESS_INIT_ENABLED=false",
	)

	editorPid := openExternalEditorOnPty(t, master, pidFile, readyFile)
	t.Cleanup(func() { _ = syscall.Kill(editorPid, syscall.SIGKILL) })

	mark := out.len()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM to manvi: %v", err)
	}
	err := waitExit(t, cmd, 30*time.Second)
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("a stopped TUI exited with %v, want status 1", err)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		t.Fatalf("the TUI was killed by %v instead of shutting down", ws.Signal())
	}
	if ee.ExitCode() != 1 {
		t.Fatalf("exit status %d, want 1", ee.ExitCode())
	}
	restoredAfter(t, master, out, mark)
	if tail, ok := out.tailHas(mark, "stopped by terminated"); !ok {
		t.Fatalf("the stop was not reported: %q", tail)
	}

	reaped := time.Now().Add(5 * time.Second)
	for syscall.Kill(editorPid, 0) == nil {
		if time.Now().After(reaped) {
			t.Fatalf("external editor pid %d was still running after SIGTERM", editorPid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
