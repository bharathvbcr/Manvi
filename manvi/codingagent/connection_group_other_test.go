//go:build !unix

package codingagent

import (
	"errors"
	"os"
	"testing"
	"time"
)

// unexpectedCloseErr reports whether err from Close/close is unexpected on
// non-Unix platforms, where close() explicitly reports
// ErrProcessGroupUnsupported and no other error for a clean exit.
func unexpectedCloseErr(err error) bool {
	if !errors.Is(err, ErrProcessGroupUnsupported) {
		return true
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return len(j.Unwrap()) != 1
	}
	return err != ErrProcessGroupUnsupported
}

func TestProcessGroupVerificationReportsUnsupportedOffUnix(t *testing.T) {
	pid := os.Getpid()
	if got := groupAlive(pid); got != groupProbeUnsupported {
		t.Fatalf("groupAlive(%d) = %v, want groupProbeUnsupported", pid, got)
	}
	if _, err := groupMembers(pid); !errors.Is(err, ErrProcessGroupUnsupported) {
		t.Fatalf("groupMembers(%d) err = %v, want ErrProcessGroupUnsupported", pid, err)
	}

	c := &connection{pid: pid}
	c.sweepGroup()
	if c.groupGone.Load() {
		t.Fatal("sweepGroup latched groupGone on unsupported platform")
	}

	live, err := c.groupLive()
	if live || !errors.Is(err, ErrProcessGroupUnsupported) {
		t.Fatalf("groupLive() = (%v, %v), want (false, ErrProcessGroupUnsupported)", live, err)
	}

	if err := c.awaitGroup(time.After(time.Second)); !errors.Is(err, ErrProcessGroupUnsupported) {
		t.Fatalf("awaitGroup() = %v, want ErrProcessGroupUnsupported", err)
	}
	if c.groupGone.Load() {
		t.Fatal("awaitGroup latched groupGone on unsupported platform")
	}
}
