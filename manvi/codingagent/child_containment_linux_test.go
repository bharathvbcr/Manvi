//go:build linux

package codingagent

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestChildContainmentSetsPdeathsigOnLinux(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "1")
	configureParentDeath(cmd)
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig != syscall.SIGKILL {
		t.Fatalf("configureParentDeath did not set Pdeathsig=SIGKILL: %+v", cmd.SysProcAttr)
	}
}

func TestChildContainmentKillsChildOnParentSIGKILL(t *testing.T) {
	// Helper mode: this test re-executes itself as a simulated shim parent that
	// starts a child via startConnectionEnvWithContainment(..., bindParentDeath=true),
	// prints the child PID, and waits to be SIGKILLed by the test.
	if os.Getenv("MANVI_TEST_PDEATH_HELPER") == "1" {
		c, err := startConnectionEnvWithContainment(t.Context(), "/bin/sleep", []string{"60"}, t.TempDir(), os.Environ(), "", true, func([]byte) error { return nil })
		if err != nil {
			fmt.Fprintf(os.Stderr, "start failed: %v\n", err)
			os.Exit(2)
		}
		fmt.Printf("CHILD_PID=%d\n", c.pid)
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parent := exec.Command(exe, "-test.run=^TestChildContainmentKillsChildOnParentSIGKILL$")
	parent.Env = append(os.Environ(), "MANVI_TEST_PDEATH_HELPER=1")
	stdout, err := parent.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = parent.Process.Kill()
		_ = parent.Wait()
	}()

	buf := make([]byte, 256)
	var line string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, rerr := stdout.Read(buf)
		if n > 0 {
			line += string(buf[:n])
			if strings.Contains(line, "\n") {
				break
			}
		}
		if rerr != nil {
			break
		}
	}
	var childPID int
	for _, part := range strings.Split(line, "\n") {
		if strings.HasPrefix(part, "CHILD_PID=") {
			childPID, err = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(part, "CHILD_PID=")))
			if err != nil {
				t.Fatalf("parse child pid from %q: %v", part, err)
			}
			break
		}
	}
	if childPID <= 0 {
		t.Fatalf("did not receive child pid from helper, got %q", line)
	}
	childStart, err := ProcessStart(childPID)
	if err != nil {
		t.Fatalf("ProcessStart(%d): %v", childPID, err)
	}
	alive, err := CheckProcessAlive(childPID, strconv.FormatInt(childStart, 10))
	if err != nil || !alive {
		t.Fatalf("expected child %d to be alive before parent SIGKILL, got alive=%v err=%v", childPID, alive, err)
	}

	// SIGKILL the simulated shim parent; Linux kernel must deliver Pdeathsig (SIGKILL) to child.
	if err := parent.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = parent.Wait()

	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		alive, err = CheckProcessAlive(childPID, strconv.FormatInt(childStart, 10))
		if err == nil && !alive {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(-childPID, syscall.SIGKILL)
	t.Fatalf("child pid %d survived parent SIGKILL (alive=%v err=%v)", childPID, alive, err)
}
