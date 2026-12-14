//go:build unix

package anthropicaccount

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// inheritedPipe is the read end handed to the exec'd program. It is kept here
// because an *os.File closes its descriptor when collected, and the descriptor
// has to survive until syscall.Exec replaces this process.
var inheritedPipe *os.File

// InheritablePipe writes payload into a new pipe, closes the write end, and
// leaves the read end open across exec, returning its descriptor number. The
// payload is written before any child exists, so it must fit the pipe buffer;
// a larger one is refused rather than left to block.
func InheritablePipe(payload []byte) (int, error) {
	// credential fd v1 caps the payload at 16 KiB, which fits the smallest
	// pipe buffer this runs on (macOS and the BSDs 16 KiB, Linux 64 KiB).
	if len(payload) > credentials.MaxCredentialFDPayload {
		return 0, errors.New("payload does not fit a pipe buffer")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return 0, errors.New("cannot create a pipe")
	}
	if _, err := w.Write(payload); err != nil {
		_ = r.Close()
		_ = w.Close()
		return 0, errors.New("cannot write the payload")
	}
	if err := w.Close(); err != nil {
		_ = r.Close()
		return 0, errors.New("cannot close the write end")
	}
	fd := int(r.Fd()) // Fd switches the file to blocking mode, which the child's read wants
	if fd < 3 {
		_ = r.Close()
		return 0, errors.New("pipe landed on a standard descriptor")
	}
	// os.Pipe sets close-on-exec; this one descriptor must cross exec.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		_ = r.Close()
		return 0, errors.New("cannot make the descriptor inheritable")
	}
	inheritedPipe = r
	return fd, nil
}

// ReleaseInheritablePipe closes the read end InheritablePipe left open for
// exec, when the exec it was made for did not happen. The key is still in the
// pipe buffer until then, readable by anything in this process holding the
// number. A descriptor other than the one InheritablePipe made is left alone.
func ReleaseInheritablePipe(fd int) {
	if inheritedPipe == nil || int(inheritedPipe.Fd()) != fd {
		return
	}
	_ = inheritedPipe.Close()
	inheritedPipe = nil
}

// SealInheritedCredentialFD marks the descriptor named by an inherited
// MANVI_CREDENTIAL_FD close-on-exec. That descriptor carries a key a host gave
// this process; the launcher strips the variable from CMD's environment, and
// this stops CMD inheriting the descriptor without the name. A value that does
// not name an open descriptor above the standard streams has nothing to seal.
func SealInheritedCredentialFD(value string) {
	fd, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || fd < 3 {
		return
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		return
	}
	syscall.CloseOnExec(fd)
}

func execProcess(path string, argv, env []string) error {
	// #nosec G204 -- exec intentionally replaces this process with the operator-specified command.
	return syscall.Exec(path, argv, env)
}
