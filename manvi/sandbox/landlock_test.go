package sandbox

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFindTrustedBinaryInDirs(t *testing.T) {
	base := t.TempDir()
	// TempDir is 0700 (not group/world writable).
	trustedDir := filepath.Join(base, "sw-bin")
	if err := os.MkdirAll(trustedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(trustedDir, "bwrap")
	if err := os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := findTrustedBinaryInDirs("bwrap", []string{filepath.Join(base, "missing"), trustedDir})
	if err != nil {
		t.Fatalf("findTrustedBinaryInDirs() error = %v", err)
	}
	if got != binPath {
		t.Fatalf("got %q, want %q", got, binPath)
	}

	// Group/world-writable directory must be refused.
	writableDir := filepath.Join(base, "world-writable")
	if err := os.MkdirAll(writableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writableDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(writableDir, "bwrap"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := findTrustedBinaryInDirs("bwrap", []string{writableDir}); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("expected writable directory refusal, got %v", err)
	}

	// Group/world-writable binary must be refused.
	writableBin := filepath.Join(trustedDir, "pasta")
	if err := os.WriteFile(writableBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(writableBin, 0o775); err != nil {
		t.Fatal(err)
	}
	if _, err := findTrustedBinaryInDirs("pasta", []string{trustedDir}); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("expected writable binary refusal, got %v", err)
	}
}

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

func TestProbeLauncherForEgressLandlockFallbackLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only probe test")
	}
	origBwrap := bwrapLookup
	origLandlock := landlockABIProbe
	t.Cleanup(func() {
		bwrapLookup = origBwrap
		landlockABIProbe = origLandlock
	})

	// Simulate Ubuntu 24.04 AppArmor userns refusal (bwrap fails) + Landlock ABI v3 available.
	bwrapLookup = func() (string, error) {
		return "", errors.New("bwrap: setting up uid map: Permission denied")
	}
	landlockABIProbe = func() (int, bool) {
		return 3, true
	}

	if err := ProbeLauncherForEgress(context.Background(), EgressOpen); err != nil {
		t.Fatalf("ProbeLauncherForEgress(Open) with Landlock fallback failed: %v", err)
	}
	if err := ProbeLauncherForEgress(context.Background(), EgressDenyAll); err != nil {
		t.Fatalf("ProbeLauncherForEgress(DenyAll) with Landlock fallback failed: %v", err)
	}
	if err := ProbeLauncherForEgress(context.Background(), EgressAllowlist); !errors.Is(err, ErrLandlockAllowlistUnsupported) {
		t.Fatalf("ProbeLauncherForEgress(Allowlist) without bwrap/pasta = %v, want ErrLandlockAllowlistUnsupported", err)
	}

	// Without Landlock ABI either, Open and DenyAll must fail closed.
	landlockABIProbe = func() (int, bool) {
		return 0, false
	}
	if err := ProbeLauncherForEgress(context.Background(), EgressDenyAll); err == nil {
		t.Fatalf("expected fail-closed error when both bwrap and Landlock are unavailable")
	}
}
