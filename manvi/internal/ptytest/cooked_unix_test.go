//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package ptytest

import (
	"os/exec"
	"syscall"
	"testing"
)

// Cooked must answer for the terminal a program leaves behind even when that
// program was the session leader holding the slave as its controlling terminal.
// On macOS that leader's exit revokes the slave, so a read through the slave
// descriptor fails with ENOTTY; Cooked reads through the master instead. Both
// outcomes are checked, so a reader that always says cooked -- which reopening
// the slave by name would be, since a reopen resets the line discipline -- fails
// the raw case.
func TestCookedAfterTheControllingSessionLeaderExits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
		cooked bool
	}{
		{"left raw", "stty raw -echo", false},
		{"raw then restored", "stty raw -echo && stty -raw icanon echo", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave := Open(t)
			go func() {
				buf := make([]byte, 4096)
				for {
					if _, err := master.Read(buf); err != nil {
						return
					}
				}
			}()
			// #nosec G204 -- a literal shell script this test wrote.
			cmd := exec.CommandContext(t.Context(), "sh", "-c", tc.script)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			if err := cmd.Run(); err != nil {
				t.Fatalf("running %q on the pty: %v", tc.script, err)
			}
			if got := Cooked(t, master); got != tc.cooked {
				t.Fatalf("Cooked after %q = %v, want %v", tc.script, got, tc.cooked)
			}
		})
	}
}
