//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
)

// spawnStandInDaemon starts body the way the TUI starts its daemon and returns
// the pid of that process, which body must write to the file $PIDFILE names.
func spawnStandInDaemon(t *testing.T, body string) int {
	t.Helper()
	dir := t.TempDir()
	pidFile, exe := filepath.Join(dir, "pid"), filepath.Join(dir, "manvi")
	t.Setenv("PIDFILE", pidFile)
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { // #nosec G306 -- an executable test stand-in.
		t.Fatal(err)
	}
	if err := spawnDetachedServeDaemon(t.Context(), exe, filepath.Join(dir, "serve.sock"), filepath.Join(dir, "serve.log")); err != nil {
		t.Fatal(err)
	}
	pid := 0
	waitUntil(t, 10*time.Second, "the stand-in daemon to start", func() bool {
		raw, err := os.ReadFile(pidFile) // #nosec G304 -- a file this test named.
		if err != nil || !strings.HasSuffix(string(raw), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil
	})
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_, _ = syscall.Wait4(pid, nil, 0, nil)
	})
	return pid
}

// The exit sweep leaves the daemon a schedule needs, and nothing else.
func TestTheExitSweepLeavesOnlyTheServeDaemon(t *testing.T) {
	daemon := spawnStandInDaemon(t, "echo $$ > \"$PIDFILE\"\nexec sleep 300")
	other := zadvChild(t, false)
	if problem := endLeftoverChildren(); problem != "" {
		t.Error(problem)
	}
	if !zadvAlive(t, daemon) {
		t.Error("the sweep killed the daemon")
	}
	if zadvAlive(t, other.Process.Pid) {
		t.Error("the sweep left another child running")
	}
}

// A daemon that has died is not what the exemption is for: a process it left in
// its group is a leftover like any other.
func TestTheExitSweepEndsWhatADeadDaemonLeft(t *testing.T) {
	daemon := spawnStandInDaemon(t, "sleep 300 </dev/null >/dev/null 2>&1 &\necho $! > \"$PIDFILE.member\"\necho $$ > \"$PIDFILE\"")
	raw, err := os.ReadFile(os.Getenv("PIDFILE") + ".member") //nolint:gosec // the path this test put in PIDFILE, under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	member, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 10*time.Second, "the stand-in daemon to exit", func() bool { return !zadvAlive(t, daemon) })
	if !zadvAlive(t, member) {
		t.Fatal("the dead daemon left nothing behind; the test would prove nothing")
	}
	if problem := endLeftoverChildren(); problem != "" {
		t.Error(problem)
	}
	if zadvAlive(t, member) {
		t.Error("what the dead daemon left behind outlived the sweep")
	}
}

// The whole of it, in the real binary: a session schedules a wake-up, the
// terminal goes away, and the wake-up still runs, whichever way it went.
func TestAScheduledWakeUpRunsAfterTheTUIIsGone(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*testing.T, *exec.Cmd, *os.File)
		said string // "" is a clean exit
	}{
		{"quit", func(t *testing.T, _ *exec.Cmd, master *os.File) { quitMidTurn(t, master) }, ""},
		{"SIGTERM", signalTUI(syscall.SIGTERM), "stopped by terminated"},
		{"SIGHUP", signalTUI(syscall.SIGHUP), "stopped by hangup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			model := &e2eModel{reply: func(int) (map[string]any, string) {
				return map[string]any{"content": "all done here"}, "stop"
			}}
			f := newStateFixture(t, model.start(t))
			// A socket path has to be short, which a test's directory is not.
			sockDir, err := os.MkdirTemp("", "mv")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
			sock := filepath.Join(sockDir, "s", "serve.sock")
			cmd, master, _, out := tuiOnAPtyIn(t, f.work, append(f.env, envServeSocket+"="+sock)...)

			waitUntil(t, 30*time.Second, "the composer to draw", func() bool { return out.contains("mock-model") })
			if _, err := master.WriteString("first prompt\r"); err != nil {
				t.Fatal(err)
			}
			// The tab's title: /schedule is refused while the turn is still ending.
			waitUntil(t, 60*time.Second, "the first turn to end", func() bool { return out.contains("done · session S1") })
			daemon := newDaemonClient(sock)
			t.Cleanup(func() {
				st, err := daemon.Status(t.Context())
				if err != nil {
					return
				}
				_ = syscall.Kill(st.ProcessID, syscall.SIGKILL)
			})
			// Far enough out that the TUI is gone before it is due.
			const delay = 12 * time.Second
			due := time.Now().Add(delay)
			if _, err := master.WriteString("/schedule " + delay.String() + " wake up please\r"); err != nil {
				t.Fatal(err)
			}
			store := sessiontest.NewStore(t, filepath.Join(f.stateDir, "sessions"))
			stored := func() session.Schedule {
				all, err := store.ListSchedules(t.Context(), session.ScheduleFilter{})
				if err != nil || len(all) == 0 {
					return session.Schedule{}
				}
				return all[0]
			}
			waitUntil(t, 10*time.Second, "the schedule and its daemon", func() bool {
				_, err := daemon.Status(t.Context())
				return err == nil && stored().ID != ""
			})
			st, err := daemon.Status(t.Context())
			if err != nil {
				t.Fatal(err)
			}

			mark := out.len()
			tc.stop(t, cmd, master)
			exit := waitExit(t, cmd, 60*time.Second)
			if tc.said == "" && exit != nil {
				t.Errorf("the quit failed: %v", exit)
			}
			if tc.said != "" {
				var ee *exec.ExitError
				if !errors.As(exit, &ee) {
					t.Errorf("exit = %v, want a failure", exit)
				}
				if tail, ok := out.tailHas(mark, tc.said); !ok {
					t.Errorf("the stop was not reported: %q", tail)
				}
			}
			if tail := out.from(mark); strings.Contains(tail, "still running at exit") || strings.Contains(tail, "left running") {
				t.Errorf("the daemon is reported as a leftover: %q", tail)
			}
			if time.Now().After(due) {
				t.Fatalf("the TUI took longer than %v to stop, so the wake-up may have run before it was gone", delay)
			}
			if !zadvAlive(t, st.ProcessID) {
				t.Fatal("the daemon went with the TUI")
			}
			if n := len(model.seen()); n != 1 {
				t.Fatalf("%d model requests before the wake-up was due", n)
			}

			waitUntil(t, 60*time.Second, "the wake-up to finish", func() bool { return stored().Status == session.ScheduleCompleted })
			log, _, err := store.Load(stored().SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if !containsText(log, "wake up please") {
				t.Error("the wake-up's turn is not in the saved session")
			}
		})
	}
}

func signalTUI(sig syscall.Signal) func(*testing.T, *exec.Cmd, *os.File) {
	return func(t *testing.T, cmd *exec.Cmd, _ *os.File) {
		t.Helper()
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatalf("signalling the TUI: %v", err)
		}
	}
}
