//go:build unix

package anthropicaccount

import (
	"errors"
	"os"
	"strconv"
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
	// Read through the *os.File InheritablePipe keeps, and close that one: a
	// second os.File over the same number would leave inheritedPipe holding a
	// closed descriptor whose finalizer later closes whatever reused it.
	f := inheritedPipe
	if f == nil || int(f.Fd()) != fd {
		t.Fatalf("inheritedPipe does not hold descriptor %d", fd)
	}
	t.Cleanup(func() {
		_ = f.Close()
		inheritedPipe = nil
	})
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

// A failed exec after --credential-fd must not leave the key readable on the
// pipe's read end in this process.
func TestExecClosesTheCredentialPipeWhenTheExecFails(t *testing.T) {
	h := newHarness(t, "main\n")
	fd := -1
	code := RunCLI([]string{"exec", "--no-fallback", "--credential-fd", "--", "manvi"}, CLIDeps{
		Program:  "anthropic-account",
		Home:     h.home,
		Cwd:      h.home,
		Getenv:   func(string) string { return "" },
		Keychain: h.keychain,
		LookPath: func(name string) (string, error) { return "/bin/" + name, nil },
		Execve:   func(string, []string, []string) error { return errors.New("exec format error") },
		CredentialFD: func(payload []byte) (int, error) {
			n, err := InheritablePipe(payload)
			fd = n
			return n, err
		},
		ReleaseCredentialFD: ReleaseInheritablePipe,
		Stdout:              &h.stdout,
		Stderr:              &h.stderr,
	})
	if code != 1 || !strings.Contains(h.stderr.String(), "exec format error") {
		t.Fatalf("exit %d, stderr %q; want 1 naming the exec failure", code, h.stderr.String())
	}
	if fd < 3 {
		t.Fatalf("no credential pipe was made (fd %d)", fd)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Errorf("descriptor %d holding the key is still open after the exec failed (fcntl err %v)", fd, err)
	}
	if inheritedPipe != nil {
		t.Error("inheritedPipe still holds the read end")
	}
}

// Release leaves alone a descriptor it did not make.
func TestReleaseInheritablePipeIgnoresOtherDescriptors(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ReleaseInheritablePipe(int(r.Fd()))
	if _, err := unix.FcntlInt(r.Fd(), unix.F_GETFD, 0); err != nil {
		t.Errorf("an unrelated descriptor was closed: %v", err)
	}
}

// A descriptor a host handed this process under MANVI_CREDENTIAL_FD must not
// cross exec into CMD: the launcher strips the variable, and seals the
// descriptor close-on-exec.
func TestSealInheritedCredentialFDMarksTheDescriptorCloseOnExec(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fd := int(r.Fd())
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		t.Fatal(err)
	}
	SealInheritedCredentialFD(" " + strconv.Itoa(fd) + " ")
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Error("the inherited credential descriptor would cross exec into CMD")
	}
	// Nothing to seal: empty, not a number, a standard stream, nothing open.
	for _, v := range []string{"", "x", "-1", "0", "2", "99999"} {
		SealInheritedCredentialFD(v)
	}
	if flags, err := unix.FcntlInt(0, unix.F_GETFD, 0); err == nil && flags&unix.FD_CLOEXEC != 0 {
		t.Error("stdin was marked close-on-exec")
	}
}
