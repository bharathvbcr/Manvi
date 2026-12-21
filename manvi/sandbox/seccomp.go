package sandbox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Linux classic BPF, seccomp, and audit ABI constants. Kept architecture-neutral
// so the filter bytecode can be built and unit-tested on any host OS while
// targeting Linux bubblewrap (--seccomp <fd>).
const (
	bpfLD  uint16 = 0x00
	bpfJMP uint16 = 0x05
	bpfRET uint16 = 0x06
	bpfW   uint16 = 0x00
	bpfABS uint16 = 0x20
	bpfJEQ uint16 = 0x10
	bpfK   uint16 = 0x00

	seccompDataOffsetNR      uint32 = 0
	seccompDataOffsetArch    uint32 = 4
	seccompDataOffsetArg0Lo  uint32 = 16
	seccompRetAllow          uint32 = 0x7fff0000
	seccompRetErrno          uint32 = 0x00050000
	linuxEACCES              uint32 = 13
	linuxAFUnix              uint32 = 1
	linuxAuditArchX86_64     uint32 = 0xc000003e
	linuxAuditArchAArch64    uint32 = 0xc00000b7
	linuxSysSocketX86_64     uint32 = 41
	linuxSysSocketAArch64    uint32 = 198
	linuxSysIOUringSetup     uint32 = 425
	linuxSysIOUringEnter     uint32 = 426
	linuxSysIOUringRegister  uint32 = 427
	bwrapSeccompChildFD             = 3
	sockFilterInstructionLen        = 8
)

type sockFilter struct {
	code uint16
	jt   uint8
	jf   uint8
	k    uint32
}

// BuildDenyUnixSocketBPF builds a minimal classic BPF seccomp filter for Linux
// (serialized as native little-endian struct sock_filter instructions) that
// denies socket(AF_UNIX, ...) as well as io_uring_setup, io_uring_enter, and
// io_uring_register (which can create AF_UNIX sockets via IORING_OP_SOCKET
// without invoking SYS_SOCKET) with EACCES and allows all other syscalls on
// the target architecture. Non-native architectures (e.g. 32-bit compat
// syscalls) also fail with EACCES to prevent architecture-switch bypasses.
func BuildDenyUnixSocketBPF(goarch string) ([]byte, error) {
	var auditArch, sysSocket uint32
	switch goarch {
	case "amd64":
		auditArch = linuxAuditArchX86_64
		sysSocket = linuxSysSocketX86_64
	case "arm64":
		auditArch = linuxAuditArchAArch64
		sysSocket = linuxSysSocketAArch64
	default:
		return nil, fmt.Errorf("sandbox: seccomp AF_UNIX filter unsupported on architecture %q", goarch)
	}

	const (
		ldW    = bpfLD | bpfW | bpfABS
		jeqK   = bpfJMP | bpfJEQ | bpfK
		retK   = bpfRET | bpfK
		denyOp = seccompRetErrno | linuxEACCES
	)

	prog := []sockFilter{
		// [0] A = seccomp_data.arch
		{code: ldW, k: seccompDataOffsetArch},
		// [1] if A == auditArch -> [2], else -> [10] (deny)
		{code: jeqK, jt: 0, jf: 8, k: auditArch},
		// [2] A = seccomp_data.nr
		{code: ldW, k: seccompDataOffsetNR},
		// [3] if A == SYS_IO_URING_SETUP -> [10] (deny), else -> [4]
		{code: jeqK, jt: 6, jf: 0, k: linuxSysIOUringSetup},
		// [4] if A == SYS_IO_URING_ENTER -> [10] (deny), else -> [5]
		{code: jeqK, jt: 5, jf: 0, k: linuxSysIOUringEnter},
		// [5] if A == SYS_IO_URING_REGISTER -> [10] (deny), else -> [6]
		{code: jeqK, jt: 4, jf: 0, k: linuxSysIOUringRegister},
		// [6] if A == SYS_SOCKET -> [7], else -> [9] (allow)
		{code: jeqK, jt: 0, jf: 2, k: sysSocket},
		// [7] A = low32(args[0]) (domain)
		{code: ldW, k: seccompDataOffsetArg0Lo},
		// [8] if A == AF_UNIX -> [10] (deny), else -> [9] (allow)
		{code: jeqK, jt: 1, jf: 0, k: linuxAFUnix},
		// [9] ALLOW
		{code: retK, k: seccompRetAllow},
		// [10] ERRNO(EACCES)
		{code: retK, k: denyOp},
	}

	buf := make([]byte, len(prog)*sockFilterInstructionLen)
	for i, ins := range prog {
		off := i * sockFilterInstructionLen
		binary.LittleEndian.PutUint16(buf[off:off+2], ins.code)
		buf[off+2] = ins.jt
		buf[off+3] = ins.jf
		binary.LittleEndian.PutUint32(buf[off+4:off+8], ins.k)
	}
	return buf, nil
}

// BuildDenyAllSocketsBPF builds a minimal classic BPF seccomp filter for Linux
// that denies ALL socket(2) calls (AF_UNIX, AF_INET, AF_INET6, AF_NETLINK,
// AF_PACKET, AF_VSOCK, etc.) as well as io_uring_setup, io_uring_enter, and
// io_uring_register with EACCES, and allows all other syscalls on the native
// architecture. Used by the native Landlock + seccomp-bpf backend under
// EgressDenyAll where network namespaces (--unshare-net) are unavailable.
func BuildDenyAllSocketsBPF(goarch string) ([]byte, error) {
	var auditArch, sysSocket uint32
	switch goarch {
	case "amd64":
		auditArch = linuxAuditArchX86_64
		sysSocket = linuxSysSocketX86_64
	case "arm64":
		auditArch = linuxAuditArchAArch64
		sysSocket = linuxSysSocketAArch64
	default:
		return nil, fmt.Errorf("sandbox: seccomp socket filter unsupported on architecture %q", goarch)
	}

	const (
		ldW    = bpfLD | bpfW | bpfABS
		jeqK   = bpfJMP | bpfJEQ | bpfK
		retK   = bpfRET | bpfK
		denyOp = seccompRetErrno | linuxEACCES
	)

	prog := []sockFilter{
		// [0] A = seccomp_data.arch
		{code: ldW, k: seccompDataOffsetArch},
		// [1] if A == auditArch -> [2], else -> [8] (deny)
		{code: jeqK, jt: 0, jf: 6, k: auditArch},
		// [2] A = seccomp_data.nr
		{code: ldW, k: seccompDataOffsetNR},
		// [3] if A == SYS_IO_URING_SETUP -> [8] (deny), else -> [4]
		{code: jeqK, jt: 4, jf: 0, k: linuxSysIOUringSetup},
		// [4] if A == SYS_IO_URING_ENTER -> [8] (deny), else -> [5]
		{code: jeqK, jt: 3, jf: 0, k: linuxSysIOUringEnter},
		// [5] if A == SYS_IO_URING_REGISTER -> [8] (deny), else -> [6]
		{code: jeqK, jt: 2, jf: 0, k: linuxSysIOUringRegister},
		// [6] if A == SYS_SOCKET -> [8] (deny), else -> [7] (allow)
		{code: jeqK, jt: 1, jf: 0, k: sysSocket},
		// [7] ALLOW
		{code: retK, k: seccompRetAllow},
		// [8] ERRNO(EACCES)
		{code: retK, k: denyOp},
	}

	buf := make([]byte, len(prog)*sockFilterInstructionLen)
	for i, ins := range prog {
		off := i * sockFilterInstructionLen
		binary.LittleEndian.PutUint16(buf[off:off+2], ins.code)
		buf[off+2] = ins.jt
		buf[off+3] = ins.jf
		binary.LittleEndian.PutUint32(buf[off+4:off+8], ins.k)
	}
	return buf, nil
}

// newDenyUnixSocketSeccompPipe writes the AF_UNIX-denying BPF program into an
// anonymous pipe, closes the write end, and returns the read end for passing to
// bwrap via --seccomp 3 (exec.Cmd.ExtraFiles[0]).
func newDenyUnixSocketSeccompPipe(goarch string) (*os.File, error) {
	bpf, err := BuildDenyUnixSocketBPF(goarch)
	if err != nil {
		return nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("sandbox: creating seccomp pipe: %w", err)
	}
	if _, err := w.Write(bpf); err != nil {
		_ = w.Close()
		_ = r.Close()
		return nil, fmt.Errorf("sandbox: writing seccomp filter: %w", err)
	}
	if err := w.Close(); err != nil {
		_ = r.Close()
		return nil, fmt.Errorf("sandbox: closing seccomp pipe writer: %w", err)
	}
	return r, nil
}

// The shim that carries the seccomp filter across pasta: pasta closes inherited
// descriptors, so /bin/sh opens the filter file on fd 3 inside pasta's namespace
// and execs bwrap with it. A redirection that fails ends the shell, so bwrap
// never starts without its filter.
const (
	seccompReopenShell  = "/bin/sh"
	seccompReopenScript = `exec 3<"$1" && shift && exec "$@"`
	seccompReopenArgv0  = "manvi-seccomp"
)

// writeDenyUnixSocketSeccompFile writes the AF_UNIX-denying BPF program to a
// 0600 file in a fresh 0700 directory and returns its path and a function that
// removes the directory. It refuses a temp directory that the sandbox spec
// mounts writable (WorktreeRoot or TmpDir), since a sandboxed process could
// then replace the filter before bwrap reads it.
func writeDenyUnixSocketSeccompFile(goarch string, spec WorkspaceSpec) (string, func() error, error) {
	bpf, err := BuildDenyUnixSocketBPF(goarch)
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "manvi-seccomp-")
	if err != nil {
		return "", nil, fmt.Errorf("sandbox: creating seccomp filter dir: %w", err)
	}
	remove := func() error { return os.RemoveAll(dir) }
	for _, root := range []string{spec.WorktreeRoot, spec.TmpDir} {
		if root != "" && pathIsWithin(dir, root) {
			return "", nil, errors.Join(fmt.Errorf("sandbox: seccomp filter dir %s is inside the sandbox's writable %s; set TMPDIR outside it", dir, root), remove())
		}
	}
	path := filepath.Join(dir, "deny-unix.bpf")
	if err := os.WriteFile(path, bpf, 0o600); err != nil {
		return "", nil, errors.Join(fmt.Errorf("sandbox: writing seccomp filter: %w", err), remove())
	}
	return path, remove, nil
}

// pathIsWithin reports whether path is root or lies under it, comparing
// cleaned absolute paths both lexically and with symlinks resolved on the
// longest existing ancestor prefix (so absent targets under symlinked parent
// directories are still detected).
func pathIsWithin(path, root string) bool {
	if strings.TrimSpace(path) == "" || strings.TrimSpace(root) == "" {
		return false
	}
	cleanAbs := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		return filepath.Clean(p)
	}
	absPath := cleanAbs(path)
	absRoot := cleanAbs(root)
	if isCleanedPathWithin(absPath, absRoot) {
		return true
	}
	return isCleanedPathWithin(
		filepath.Clean(resolveExistingPrefix(absPath)),
		filepath.Clean(resolveExistingPrefix(absRoot)),
	)
}
