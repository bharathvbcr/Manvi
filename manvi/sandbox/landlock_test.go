package sandbox

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildLandlockPolicyAllowsCleanWorktreeAndBlocksDenyAllSockets(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, tmpDir, filepath.Join(homeDir, ".ssh")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	spec := WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressDenyAll,
	}
	pol, err := BuildLandlockPolicy(spec)
	if err != nil {
		t.Fatalf("BuildLandlockPolicy() error = %v", err)
	}
	if !pol.DenyAllSockets {
		t.Fatalf("expected DenyAllSockets=true for EgressDenyAll")
	}
	// Protected home dir (~/.ssh) must never appear in allowed paths.
	for _, p := range append(pol.ReadOnlyPaths, pol.ReadWritePaths...) {
		if pathIsWithin(filepath.Join(homeDir, ".ssh"), p) {
			t.Fatalf("protected home dir ~/.ssh overlaps allowed path %q", p)
		}
	}

	// Open egress must not set DenyAllSockets.
	spec.EgressMode = EgressOpen
	polOpen, err := BuildLandlockPolicy(spec)
	if err != nil {
		t.Fatalf("BuildLandlockPolicy(Open) error = %v", err)
	}
	if polOpen.DenyAllSockets {
		t.Fatalf("expected DenyAllSockets=false for EgressOpen")
	}
}

func TestBuildLandlockPolicyFailsClosedOnSecretOverlap(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(worktree, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Case 1: .env inside worktree cannot be excluded by Landlock -> fail closed.
	spec := WorkspaceSpec{
		WorktreeRoot:    worktree,
		TmpDir:          tmpDir,
		HomeDir:         homeDir,
		RepoSecretFiles: []string{envFile},
		EgressMode:      EgressDenyAll,
	}
	_, err := BuildLandlockPolicy(spec)
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("expected ErrLandlockSecretOverlap for .env inside worktree, got %v", err)
	}

	// Case 2: WorktreeRoot == HomeDir exposes ~/.ssh -> fail closed.
	specHome := WorkspaceSpec{
		WorktreeRoot: homeDir,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressDenyAll,
	}
	_, err = BuildLandlockPolicy(specHome)
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("expected ErrLandlockSecretOverlap when worktree is HomeDir, got %v", err)
	}
}

func TestBuildLandlockPolicyFailsClosedOnAllowlistEgress(t *testing.T) {
	base := t.TempDir()
	spec := WorkspaceSpec{
		WorktreeRoot: filepath.Join(base, "repo"),
		TmpDir:       filepath.Join(base, "tmp"),
		HomeDir:      filepath.Join(base, "home"),
		EgressMode:   EgressAllowlist,
		ProxyPort:    8080,
	}
	_, err := BuildLandlockPolicy(spec)
	if !errors.Is(err, ErrLandlockAllowlistUnsupported) {
		t.Fatalf("expected ErrLandlockAllowlistUnsupported, got %v", err)
	}
}

func TestBuildDenyAllSocketsBPF(t *testing.T) {
	for _, tc := range []struct {
		goarch    string
		auditArch uint32
		sysSocket uint32
	}{
		{"amd64", linuxAuditArchX86_64, linuxSysSocketX86_64},
		{"arm64", linuxAuditArchAArch64, linuxSysSocketAArch64},
	} {
		bpf, err := BuildDenyAllSocketsBPF(tc.goarch)
		if err != nil {
			t.Fatalf("BuildDenyAllSocketsBPF(%s) error = %v", tc.goarch, err)
		}
		if len(bpf) == 0 || len(bpf)%sockFilterInstructionLen != 0 {
			t.Fatalf("unexpected BPF length %d", len(bpf))
		}
		insns := decodeBPFForTest(t, bpf)
		// socket(AF_UNIX), socket(AF_INET), socket(AF_INET6) all denied with EACCES.
		for _, domain := range []uint32{1, 2, 10, 16} {
			got := evalBPF(insns, tc.auditArch, tc.sysSocket, domain)
			if got != seccompRetErrno|linuxEACCES {
				t.Fatalf("%s socket(domain=%d) = %#x, want EACCES (%#x)", tc.goarch, domain, got, seccompRetErrno|linuxEACCES)
			}
		}
		// io_uring_* denied with EACCES.
		for _, nr := range []uint32{linuxSysIOUringSetup, linuxSysIOUringEnter, linuxSysIOUringRegister} {
			got := evalBPF(insns, tc.auditArch, nr, 0)
			if got != seccompRetErrno|linuxEACCES {
				t.Fatalf("%s io_uring nr=%d = %#x, want EACCES", tc.goarch, nr, got)
			}
		}
		// Foreign arch denied with EACCES.
		if got := evalBPF(insns, 0x40000003, 1, 0); got != seccompRetErrno|linuxEACCES {
			t.Fatalf("%s foreign arch = %#x, want EACCES", tc.goarch, got)
		}
		// Unrelated syscall (read=0) allowed.
		if got := evalBPF(insns, tc.auditArch, 0, 0); got != seccompRetAllow {
			t.Fatalf("%s read syscall = %#x, want ALLOW", tc.goarch, got)
		}
	}
	if _, err := BuildDenyAllSocketsBPF("riscv64"); err == nil {
		t.Fatalf("expected unsupported arch error")
	}
}

func decodeBPFForTest(t *testing.T, raw []byte) []sockFilter {
	t.Helper()
	n := len(raw) / sockFilterInstructionLen
	out := make([]sockFilter, n)
	for i := range n {
		off := i * sockFilterInstructionLen
		out[i] = sockFilter{
			code: binary.LittleEndian.Uint16(raw[off : off+2]),
			jt:   raw[off+2],
			jf:   raw[off+3],
			k:    binary.LittleEndian.Uint32(raw[off+4 : off+8]),
		}
	}
	return out
}

func evalBPF(insns []sockFilter, arch, nr, arg0 uint32) uint32 {
	var acc uint32
	for pc := 0; pc < len(insns); {
		ins := insns[pc]
		switch ins.code {
		case bpfLD | bpfW | bpfABS:
			switch ins.k {
			case seccompDataOffsetArch:
				acc = arch
			case seccompDataOffsetNR:
				acc = nr
			case seccompDataOffsetArg0Lo:
				acc = arg0
			}
			pc++
		case bpfJMP | bpfJEQ | bpfK:
			if acc == ins.k {
				pc += 1 + int(ins.jt)
			} else {
				pc += 1 + int(ins.jf)
			}
		case bpfRET | bpfK:
			return ins.k
		default:
			return 0
		}
	}
	return 0
}
