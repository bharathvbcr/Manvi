package sandbox

import (
	"encoding/binary"
	"fmt"
	"testing"
)

// seccompDataLen is sizeof(struct seccomp_data): nr, arch, instruction_pointer
// and six 64-bit arguments.
const seccompDataLen = 64

// newSeccompData lays out struct seccomp_data the way a little-endian kernel
// hands it to a filter: args[0] is one 64-bit word whose low half sits at
// offset 16 and high half at offset 20.
func newSeccompData(arch, nr uint32, arg0 uint64) []byte {
	d := make([]byte, seccompDataLen)
	binary.LittleEndian.PutUint32(d[seccompDataOffsetNR:], nr)
	binary.LittleEndian.PutUint32(d[seccompDataOffsetArch:], arch)
	binary.LittleEndian.PutUint64(d[seccompDataOffsetArg0Lo:], arg0)
	return d
}

// runSeccompBPF interprets the subset of classic BPF BuildDenyUnixSocketBPF may
// emit (32-bit absolute loads, jeq against a constant, return a constant) over
// one seccomp_data, so the filter's verdict can be checked on any host OS. Any
// other opcode, an out-of-range load, or running off the end of the program is
// an error rather than a guess.
func runSeccompBPF(prog []byte, data []byte) (uint32, error) {
	if len(prog)%sockFilterInstructionLen != 0 {
		return 0, fmt.Errorf("program length %d is not a whole number of instructions", len(prog))
	}
	n := len(prog) / sockFilterInstructionLen
	var acc uint32
	for pc := 0; pc < n; {
		off := pc * sockFilterInstructionLen
		code := binary.LittleEndian.Uint16(prog[off : off+2])
		jt, jf := int(prog[off+2]), int(prog[off+3])
		k := binary.LittleEndian.Uint32(prog[off+4 : off+8])
		switch code {
		case bpfLD | bpfW | bpfABS:
			if int(k)+4 > len(data) {
				return 0, fmt.Errorf("pc %d: load at offset %d is outside seccomp_data", pc, k)
			}
			acc = binary.LittleEndian.Uint32(data[k : k+4])
			pc++
		case bpfJMP | bpfJEQ | bpfK:
			if acc == k {
				pc += 1 + jt
			} else {
				pc += 1 + jf
			}
		case bpfRET | bpfK:
			return k, nil
		default:
			return 0, fmt.Errorf("pc %d: opcode %#x is not interpreted by this test", pc, code)
		}
	}
	return 0, fmt.Errorf("program ran off its end without returning")
}

// TestDenyUnixSocketBPFDeniesEveryArgThatTruncatesToAFUnix checks the filter's
// verdict, not its bytes. socket(2) declares its domain as int, so the kernel
// uses only the low 32 bits of args[0]: every 64-bit value whose low half is
// AF_UNIX creates an AF_UNIX socket whatever its high half holds, and the
// filter must deny all of them. A filter that also required the high half to
// be zero let socket(0x1_0000_0001, ...) through while the kernel still made an
// AF_UNIX socket.
func TestDenyUnixSocketBPFDeniesEveryArgThatTruncatesToAFUnix(t *testing.T) {
	const denyEACCES = seccompRetErrno | linuxEACCES
	highs := []uint32{0, 1, 2, 0x7fffffff, 0x80000000, 0xfffffffe, 0xffffffff, 0xdeadbeef}
	lows := []uint32{0, 1, 2, 10, 16, 0x80000001, 0xffffffff, 0x100}
	arches := []struct {
		goarch    string
		auditArch uint32
		sysSocket uint32
	}{
		{"amd64", linuxAuditArchX86_64, linuxSysSocketX86_64},
		{"arm64", linuxAuditArchAArch64, linuxSysSocketAArch64},
	}
	for _, a := range arches {
		prog, err := BuildDenyUnixSocketBPF(a.goarch)
		if err != nil {
			t.Fatalf("BuildDenyUnixSocketBPF(%q): %v", a.goarch, err)
		}
		for _, hi := range highs {
			for _, lo := range lows {
				arg0 := uint64(hi)<<32 | uint64(lo)
				got, err := runSeccompBPF(prog, newSeccompData(a.auditArch, a.sysSocket, arg0))
				if err != nil {
					t.Fatalf("%s socket(domain=%#x): %v", a.goarch, arg0, err)
				}
				// The kernel's view of the domain: int(arg0), the low 32 bits.
				kernelDomain := int32(uint32(arg0)) // #nosec G115 -- deliberate truncation, as the syscall ABI does
				want := seccompRetAllow
				if kernelDomain == int32(linuxAFUnix) {
					want = denyEACCES
				}
				if got != want {
					t.Errorf("%s socket(domain=%#x) [kernel domain %d] verdict = %#x, want %#x", a.goarch, arg0, kernelDomain, got, want)
				}
			}
		}
		// io_uring syscalls are denied outright regardless of arguments because
		// IORING_OP_SOCKET can create AF_UNIX sockets without invoking SYS_SOCKET.
		for _, nr := range []uint32{linuxSysIOUringSetup, linuxSysIOUringEnter, linuxSysIOUringRegister} {
			for _, arg0 := range []uint64{0, 1, 2, 1<<32 | 1} {
				got, err := runSeccompBPF(prog, newSeccompData(a.auditArch, nr, arg0))
				if err != nil {
					t.Fatalf("%s io_uring nr=%d arg0=%#x: %v", a.goarch, nr, arg0, err)
				}
				if got != denyEACCES {
					t.Errorf("%s io_uring nr=%d arg0=%#x verdict = %#x, want deny (%#x)", a.goarch, nr, arg0, got, denyEACCES)
				}
			}
		}
		// Unrelated syscalls (including neighbours of io_uring) are allowed
		// whatever their first argument holds.
		for _, nr := range []uint32{a.sysSocket + 1, linuxSysIOUringSetup - 1, linuxSysIOUringRegister + 1} {
			for _, arg0 := range []uint64{1, 1<<32 | 1} {
				got, err := runSeccompBPF(prog, newSeccompData(a.auditArch, nr, arg0))
				if err != nil {
					t.Fatal(err)
				}
				if got != seccompRetAllow {
					t.Errorf("%s nr=%d arg0=%#x verdict = %#x, want allow", a.goarch, nr, arg0, got)
				}
			}
		}
		// A foreign architecture (a compat syscall) is denied outright.
		got, err := runSeccompBPF(prog, newSeccompData(0x40000003, a.sysSocket, 2))
		if err != nil {
			t.Fatal(err)
		}
		if got != denyEACCES {
			t.Errorf("%s foreign-arch verdict = %#x, want deny", a.goarch, got)
		}
	}
}
