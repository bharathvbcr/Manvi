package sandbox

import (
	"encoding/binary"
	"fmt"
	"os"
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
	seccompDataOffsetArg0Hi  uint32 = 20
	seccompRetAllow          uint32 = 0x7fff0000
	seccompRetErrno          uint32 = 0x00050000
	linuxEACCES              uint32 = 13
	linuxAFUnix              uint32 = 1
	linuxAuditArchX86_64     uint32 = 0xc000003e
	linuxAuditArchAArch64    uint32 = 0xc00000b7
	linuxSysSocketX86_64     uint32 = 41
	linuxSysSocketAArch64    uint32 = 198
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
// denies socket(AF_UNIX, ...) with EACCES and allows all other syscalls on the
// target architecture. Non-native architectures (e.g. 32-bit compat syscalls)
// also fail with EACCES to prevent architecture-switch bypasses.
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
		// [1] if A == auditArch -> [2], else -> [9] (deny)
		{code: jeqK, jt: 0, jf: 7, k: auditArch},
		// [2] A = seccomp_data.nr
		{code: ldW, k: seccompDataOffsetNR},
		// [3] if A == SYS_SOCKET -> [4], else -> [8] (allow)
		{code: jeqK, jt: 0, jf: 4, k: sysSocket},
		// [4] A = low32(args[0]) (domain)
		{code: ldW, k: seccompDataOffsetArg0Lo},
		// [5] if A == AF_UNIX -> [6], else -> [8] (allow)
		{code: jeqK, jt: 0, jf: 2, k: linuxAFUnix},
		// [6] A = high32(args[0])
		{code: ldW, k: seccompDataOffsetArg0Hi},
		// [7] if A == 0 -> [9] (deny), else -> [8] (allow)
		{code: jeqK, jt: 1, jf: 0, k: 0},
		// [8] ALLOW
		{code: retK, k: seccompRetAllow},
		// [9] ERRNO(EACCES)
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
