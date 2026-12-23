//go:build linux

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestDenyUnixSocketBPFMatchesLinuxABI(t *testing.T) {
	if uint32(unix.AF_UNIX) != linuxAFUnix {
		t.Fatalf("AF_UNIX mismatch: got %d, want %d", linuxAFUnix, unix.AF_UNIX)
	}
	if uint32(unix.EACCES) != linuxEACCES {
		t.Fatalf("EACCES mismatch: got %d, want %d", linuxEACCES, unix.EACCES)
	}
	if uint32(unix.SECCOMP_RET_ALLOW) != seccompRetAllow {
		t.Fatalf("SECCOMP_RET_ALLOW mismatch: got %#x, want %#x", seccompRetAllow, unix.SECCOMP_RET_ALLOW)
	}
	if uint32(unix.SECCOMP_RET_ERRNO) != seccompRetErrno {
		t.Fatalf("SECCOMP_RET_ERRNO mismatch: got %#x, want %#x", seccompRetErrno, unix.SECCOMP_RET_ERRNO)
	}
	if uint32(unix.SYS_IO_URING_SETUP) != linuxSysIOUringSetup {
		t.Fatalf("SYS_IO_URING_SETUP mismatch: got %d, want %d", linuxSysIOUringSetup, unix.SYS_IO_URING_SETUP)
	}
	if uint32(unix.SYS_IO_URING_ENTER) != linuxSysIOUringEnter {
		t.Fatalf("SYS_IO_URING_ENTER mismatch: got %d, want %d", linuxSysIOUringEnter, unix.SYS_IO_URING_ENTER)
	}
	if uint32(unix.SYS_IO_URING_REGISTER) != linuxSysIOUringRegister {
		t.Fatalf("SYS_IO_URING_REGISTER mismatch: got %d, want %d", linuxSysIOUringRegister, unix.SYS_IO_URING_REGISTER)
	}
	switch runtime.GOARCH {
	case "amd64":
		if uint32(unix.SYS_SOCKET) != linuxSysSocketX86_64 {
			t.Fatalf("SYS_SOCKET mismatch on amd64: got %d, want %d", linuxSysSocketX86_64, unix.SYS_SOCKET)
		}
	case "arm64":
		if uint32(unix.SYS_SOCKET) != linuxSysSocketAArch64 {
			t.Fatalf("SYS_SOCKET mismatch on arm64: got %d, want %d", linuxSysSocketAArch64, unix.SYS_SOCKET)
		}
	}
}

func TestDenyUnixSocketBPFKernelEnforcement(t *testing.T) {
	if os.Getenv("MANVI_TEST_SECCOMP_CHILD") == "1" {
		bpf, err := BuildDenyUnixSocketBPF(runtime.GOARCH)
		if err != nil {
			t.Fatalf("BuildDenyUnixSocketBPF: %v", err)
		}
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			t.Fatalf("PR_SET_NO_NEW_PRIVS: %v", err)
		}
		insCount := len(bpf) / sockFilterInstructionLen
		prog := unix.SockFprog{
			Len:    uint16(insCount), // #nosec G115 -- fixed 11-instruction BPF program
			Filter: (*unix.SockFilter)(unsafe.Pointer(&bpf[0])),
		}
		if err := unix.Prctl(unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
			t.Fatalf("PR_SET_SECCOMP: %v", err)
		}

		// AF_UNIX socket creation must fail with EACCES.
		if fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0); err == nil {
			_ = unix.Close(fd)
			t.Fatalf("socket(AF_UNIX) unexpectedly succeeded under seccomp filter")
		} else if !errors.Is(err, unix.EACCES) {
			t.Fatalf("socket(AF_UNIX) err = %v, want EACCES", err)
		}

		// Raw SYS_SOCKET with non-zero upper 32 bits in args[0] must also fail with EACCES,
		// because the Linux kernel truncates the domain argument to a 32-bit int.
		for _, domain := range []uintptr{
			(1 << 32) | uintptr(unix.AF_UNIX),
			(0xffffffff << 32) | uintptr(unix.AF_UNIX),
		} {
			r1, _, errno := unix.Syscall(unix.SYS_SOCKET, domain, unix.SOCK_STREAM, 0)
			if errno == 0 {
				_ = unix.Close(int(r1)) // #nosec G115 -- valid file descriptor returned by SYS_SOCKET
				t.Fatalf("raw SYS_SOCKET(domain=%#x) unexpectedly succeeded under seccomp filter", domain)
			}
			if !errors.Is(errno, unix.EACCES) {
				t.Fatalf("raw SYS_SOCKET(domain=%#x) errno = %v, want EACCES", domain, errno)
			}
		}

		// io_uring syscalls must fail with EACCES so IORING_OP_SOCKET cannot
		// bypass the AF_UNIX filter.
		for _, tc := range []struct {
			name string
			nr   uintptr
		}{
			{name: "SYS_IO_URING_SETUP", nr: unix.SYS_IO_URING_SETUP},
			{name: "SYS_IO_URING_ENTER", nr: unix.SYS_IO_URING_ENTER},
			{name: "SYS_IO_URING_REGISTER", nr: unix.SYS_IO_URING_REGISTER},
		} {
			r1, _, errno := unix.Syscall6(tc.nr, 0, 0, 0, 0, 0, 0)
			if errno == 0 {
				if tc.nr == unix.SYS_IO_URING_SETUP {
					_ = unix.Close(int(r1)) // #nosec G115 -- valid file descriptor returned by SYS_IO_URING_SETUP
				}
				t.Fatalf("%s unexpectedly succeeded under seccomp filter", tc.name)
			}
			if !errors.Is(errno, unix.EACCES) {
				t.Fatalf("%s errno = %v, want EACCES", tc.name, errno)
			}
		}

		// Non-AF_UNIX sockets (AF_INET) must remain allowed by this filter.
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
		if err != nil {
			t.Fatalf("socket(AF_INET) failed under seccomp filter: %v", err)
		}
		_ = unix.Close(fd)
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestDenyUnixSocketBPFKernelEnforcement$") // #nosec G204 -- re-execs current test binary
	cmd.Env = append(os.Environ(), "MANVI_TEST_SECCOMP_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seccomp child failed: %v\n%s", err, out)
	}
}
