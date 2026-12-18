package sandbox

import (
	"encoding/binary"
	"testing"
)

func TestBuildDenyUnixSocketBPFBytecode(t *testing.T) {
	const (
		ldW    = bpfLD | bpfW | bpfABS
		jeqK   = bpfJMP | bpfJEQ | bpfK
		retK   = bpfRET | bpfK
		denyOp = seccompRetErrno | linuxEACCES
	)

	cases := []struct {
		goarch    string
		auditArch uint32
		sysSocket uint32
	}{
		{
			goarch:    "amd64",
			auditArch: linuxAuditArchX86_64,
			sysSocket: linuxSysSocketX86_64,
		},
		{
			goarch:    "arm64",
			auditArch: linuxAuditArchAArch64,
			sysSocket: linuxSysSocketAArch64,
		},
	}

	for _, tc := range cases {
		t.Run(tc.goarch, func(t *testing.T) {
			bpf, err := BuildDenyUnixSocketBPF(tc.goarch)
			if err != nil {
				t.Fatalf("BuildDenyUnixSocketBPF(%q) error = %v", tc.goarch, err)
			}

			want := []sockFilter{
				{code: ldW, jt: 0, jf: 0, k: seccompDataOffsetArch},
				{code: jeqK, jt: 0, jf: 8, k: tc.auditArch},
				{code: ldW, jt: 0, jf: 0, k: seccompDataOffsetNR},
				{code: jeqK, jt: 6, jf: 0, k: linuxSysIOUringSetup},
				{code: jeqK, jt: 5, jf: 0, k: linuxSysIOUringEnter},
				{code: jeqK, jt: 4, jf: 0, k: linuxSysIOUringRegister},
				{code: jeqK, jt: 0, jf: 2, k: tc.sysSocket},
				{code: ldW, jt: 0, jf: 0, k: seccompDataOffsetArg0Lo},
				{code: jeqK, jt: 1, jf: 0, k: linuxAFUnix},
				{code: retK, jt: 0, jf: 0, k: seccompRetAllow},
				{code: retK, jt: 0, jf: 0, k: denyOp},
			}

			wantLen := len(want) * sockFilterInstructionLen
			if len(bpf) != wantLen {
				t.Fatalf("len(bpf) = %d, want %d (%d instructions)", len(bpf), wantLen, len(want))
			}

			for i, wantIns := range want {
				off := i * sockFilterInstructionLen
				got := sockFilter{
					code: binary.LittleEndian.Uint16(bpf[off : off+2]),
					jt:   bpf[off+2],
					jf:   bpf[off+3],
					k:    binary.LittleEndian.Uint32(bpf[off+4 : off+8]),
				}
				if got != wantIns {
					t.Errorf("instruction[%d] = %+v, want %+v", i, got, wantIns)
				}
			}
		})
	}
}

func TestBuildDenyUnixSocketBPFUnsupportedArch(t *testing.T) {
	for _, goarch := range []string{"", "386", "arm", "riscv64", "ppc64le"} {
		t.Run(goarch, func(t *testing.T) {
			bpf, err := BuildDenyUnixSocketBPF(goarch)
			if err == nil {
				t.Fatalf("BuildDenyUnixSocketBPF(%q) succeeded with %d bytes, want error", goarch, len(bpf))
			}
			if bpf != nil {
				t.Errorf("BuildDenyUnixSocketBPF(%q) returned non-nil slice on error", goarch)
			}
		})
	}
}
