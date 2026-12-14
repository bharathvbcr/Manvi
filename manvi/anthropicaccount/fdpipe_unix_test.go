//go:build unix

package anthropicaccount

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The real pipe: the payload is readable to EOF from the returned descriptor,
// the write end is already closed, and the descriptor survives exec.
func TestInheritablePipeCarriesThePayloadAcrossExec(t *testing.T) {
	const payload = `{"ANTHROPIC_API_KEY":"sk-ant-pipe-test"}`
	fd, err := InheritablePipe([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC != 0 {
		t.Error("the descriptor is close-on-exec, so the child would never see it")
	}
	if fd < 3 {
		t.Errorf("descriptor %d is a standard stream", fd)
	}
	data := make([]byte, 256)
	f := os.NewFile(uintptr(fd), "pipe")
	defer f.Close()
	n, err := f.Read(data)
	if err != nil || string(data[:n]) != payload {
		t.Fatalf("read %q, %v", data[:n], err)
	}
	if n, err := f.Read(data); n != 0 || err == nil {
		t.Errorf("second read = %d, %v; want EOF because the write end is closed", n, err)
	}
}

func TestInheritablePipeRefusesAPayloadThatMightBlock(t *testing.T) {
	if _, err := InheritablePipe([]byte(strings.Repeat("x", 1<<20))); err == nil {
		t.Fatal("an oversized payload was accepted")
	}
}
