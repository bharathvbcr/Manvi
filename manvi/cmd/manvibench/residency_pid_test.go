package main

import (
	"os"
	"os/exec"
	"runtime"
	"testing"
)

// The runner lease is honoured only while its holder is alive, so pidAlive
// failing open drops every conflicting lease. Two ways it did: on Windows,
// os.Process.Signal(0) is unsupported, so every holder read as dead and two
// runners loaded different models at once; on Unix, a holder owned by another
// user answers signal 0 with EPERM, which read as dead too.
func TestPIDAliveSeesLiveProcessesAndNotExitedOnes(t *testing.T) {
	if !pidAlive(os.Getpid()) {
		t.Fatalf("pidAlive(self %d) = false", os.Getpid())
	}
	if pidAlive(0) || pidAlive(-1) {
		t.Fatal("a non-positive pid is alive")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run a child that exits: %v", err)
	}
	if pidAlive(cmd.Process.Pid) {
		t.Fatalf("pidAlive(%d) = true for a child that exited and was reaped", cmd.Process.Pid)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		// init belongs to root: signal 0 from this user is EPERM.
		if !pidAlive(1) {
			t.Fatal("pidAlive(1) = false: a process owned by another user was read as gone")
		}
	}
}
