package sandbox

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestBuildLandlockPolicyAllowsCleanWorktreeAndBlocksDenyAllSockets(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, tmpDir, filepath.Join(homeDir, ".ssh")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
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
	if err := os.MkdirAll(worktree, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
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

func TestPathIsWithinAbsentTargetUnderSymlinkedParent_V2_10(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real-repo")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "link-repo")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	absentViaLink := filepath.Join(linkDir, "nested", "nonexistent.env")
	if !pathIsWithin(absentViaLink, realDir) {
		t.Fatalf("pathIsWithin(%q, %q) = false, want true for absent target under symlinked parent", absentViaLink, realDir)
	}
	absentViaReal := filepath.Join(realDir, "nested", "nonexistent.env")
	if !pathIsWithin(absentViaReal, linkDir) {
		t.Fatalf("pathIsWithin(%q, %q) = false, want true for absent target when root is symlinked", absentViaReal, linkDir)
	}
	outside := filepath.Join(base, "other", "nonexistent.env")
	if pathIsWithin(outside, realDir) {
		t.Fatalf("pathIsWithin(%q, %q) = true, want false for sibling path", outside, realDir)
	}
}

func TestBuildLandlockPolicyFailsClosedOnDenyRead_V2_08(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	subDir := filepath.Join(worktree, "secrets")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{subDir, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	secretFile := filepath.Join(subDir, "token.txt")
	if err := os.WriteFile(secretFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// DenyRead inside writable worktree -> fail closed.
	_, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyRead:     []string{"secrets/token.txt"},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("DenyRead inside worktree: got %v, want ErrLandlockSecretOverlap", err)
	}

	// DenyRead inside a read-only system root (/etc) -> fail closed.
	if _, statErr := os.Stat("/etc"); statErr == nil {
		_, err = BuildLandlockPolicy(WorkspaceSpec{
			WorktreeRoot: worktree,
			TmpDir:       tmpDir,
			HomeDir:      homeDir,
			DenyRead:     []string{"/etc/hosts"},
			EgressMode:   EgressDenyAll,
		})
		if !errors.Is(err, ErrLandlockSecretOverlap) {
			t.Fatalf("DenyRead inside /etc: got %v, want ErrLandlockSecretOverlap", err)
		}
	}

	// DenyRead outside all allowed roots -> allowed.
	outsideSecret := filepath.Join(homeDir, "private.txt")
	if _, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyRead:     []string{outsideSecret},
		EgressMode:   EgressDenyAll,
	}); err != nil {
		t.Fatalf("DenyRead outside allowed roots: unexpected error %v", err)
	}
}

func TestBuildLandlockPolicyFailsClosedOnDenyWrite_V2_09(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	cfgDir := filepath.Join(worktree, "config")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{cfgDir, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	cfgFile := filepath.Join(cfgDir, "prod.yaml")
	if err := os.WriteFile(cfgFile, []byte("prod: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// DenyWrite inside writable worktree -> fail closed.
	_, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyWrite:    []string{"config/prod.yaml"},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("DenyWrite inside writable worktree: got %v, want ErrLandlockSecretOverlap", err)
	}

	// DenyWrite inside writable TmpDir -> fail closed.
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyWrite:    []string{filepath.Join(tmpDir, "locked.txt")},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("DenyWrite inside writable TmpDir: got %v, want ErrLandlockSecretOverlap", err)
	}

	// DenyWrite inside ReadOnly worktree is already write-denied -> allowed.
	if _, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		ReadOnly:     true,
		DenyWrite:    []string{"config/prod.yaml"},
		EgressMode:   EgressDenyAll,
	}); err != nil {
		t.Fatalf("DenyWrite inside read-only worktree: unexpected error %v", err)
	}
}

func TestBuildLandlockPolicyCarvesGitWorktreeAndProtectsGitAdmin_V2_09(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	dotGit := filepath.Join(worktree, ".git")
	hooksDir := filepath.Join(dotGit, "hooks")
	srcDir := filepath.Join(worktree, "src")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{hooksDir, srcDir, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	readmeFile := filepath.Join(worktree, "README.md")
	if err := os.WriteFile(readmeFile, []byte("# repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotGit, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pol, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressDenyAll,
	})
	if err != nil {
		t.Fatalf("BuildLandlockPolicy(git worktree) error = %v", err)
	}

	canonWorktree := resolveExistingPrefix(worktree)
	canonDotGit := resolveExistingPrefix(dotGit)
	canonHooks := resolveExistingPrefix(hooksDir)
	canonSrc := resolveExistingPrefix(srcDir)
	canonReadme := resolveExistingPrefix(readmeFile)

	// Top-level non-.git entries must be writable.
	if !slices.Contains(pol.ReadWritePaths, canonSrc) {
		t.Fatalf("expected carved src dir %q in ReadWritePaths %v", canonSrc, pol.ReadWritePaths)
	}
	if !slices.Contains(pol.ReadWritePaths, canonReadme) {
		t.Fatalf("expected carved README %q in ReadWritePaths %v", canonReadme, pol.ReadWritePaths)
	}
	// .git must be read-only and NEVER writable.
	if !slices.Contains(pol.ReadOnlyPaths, canonDotGit) {
		t.Fatalf("expected .git %q in ReadOnlyPaths %v", canonDotGit, pol.ReadOnlyPaths)
	}
	for _, rw := range pol.ReadWritePaths {
		if rw == canonWorktree {
			t.Fatalf("carved git worktree root %q must not be in ReadWritePaths", canonWorktree)
		}
		if pathIsWithin(canonDotGit, rw) || pathIsWithin(canonHooks, rw) {
			t.Fatalf(".git / .git/hooks overlaps ReadWritePaths entry %q", rw)
		}
	}

	// Custom core.hooksPath inside a writable carved subdir (existing) -> fail closed.
	customHooks := filepath.Join(srcDir, "hooks")
	if err := os.MkdirAll(customHooks, 0o750); err != nil {
		t.Fatal(err)
	}
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		GitRepoRoot:  worktree,
		GitDir:       dotGit,
		GitCommonDir: dotGit,
		HooksPath:    customHooks,
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("existing core.hooksPath inside writable subdir: got %v, want ErrLandlockSecretOverlap", err)
	}

	// Custom core.hooksPath inside a writable carved subdir (absent) -> fail closed.
	absentHooks := filepath.Join(srcDir, "absent-hooks")
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		GitRepoRoot:  worktree,
		GitDir:       dotGit,
		GitCommonDir: dotGit,
		HooksPath:    absentHooks,
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("absent core.hooksPath inside writable subdir: got %v, want ErrLandlockSecretOverlap", err)
	}

	// DenyRead or DenyWrite inside a carved writable subdir -> fail closed.
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyRead:     []string{"src/secret.txt"},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("DenyRead inside carved subdir: got %v, want ErrLandlockSecretOverlap", err)
	}
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyWrite:    []string{"src/locked.txt"},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("DenyWrite inside carved subdir: got %v, want ErrLandlockSecretOverlap", err)
	}

	// WritableRoots exposing the parent of .git -> fail closed.
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot:  worktree,
		WritableRoots: []string{base},
		TmpDir:        tmpDir,
		HomeDir:       homeDir,
		EgressMode:    EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("WritableRoots exposing parent of .git: got %v, want ErrLandlockSecretOverlap", err)
	}
}

func TestBuildLandlockPolicyCarvesLinkedGitWorktree(t *testing.T) {
	base := t.TempDir()
	mainGit := filepath.Join(base, "main-repo", ".git")
	wtMeta := filepath.Join(mainGit, "worktrees", "wt1")
	worktree := filepath.Join(base, "wt1")
	srcDir := filepath.Join(worktree, "pkg")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{filepath.Join(mainGit, "hooks"), wtMeta, srcDir, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wtMeta, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dotGitFile := filepath.Join(worktree, ".git")
	if err := os.WriteFile(dotGitFile, []byte("gitdir: "+wtMeta+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pol, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		EgressMode:   EgressDenyAll,
	})
	if err != nil {
		t.Fatalf("BuildLandlockPolicy(linked worktree) error = %v", err)
	}
	canonDotGitFile := resolveExistingPrefix(dotGitFile)
	canonSrc := resolveExistingPrefix(srcDir)
	if !slices.Contains(pol.ReadOnlyPaths, canonDotGitFile) {
		t.Fatalf("expected linked worktree .git pointer %q in ReadOnlyPaths", canonDotGitFile)
	}
	if !slices.Contains(pol.ReadWritePaths, canonSrc) {
		t.Fatalf("expected carved pkg dir %q in ReadWritePaths", canonSrc)
	}
	for _, rw := range pol.ReadWritePaths {
		if pathIsWithin(canonDotGitFile, rw) {
			t.Fatalf("linked worktree .git pointer overlaps ReadWritePaths entry %q", rw)
		}
	}
}

func TestBuildLandlockPolicyFailsClosedOnAbsentSymlinkedTarget_V2_10(t *testing.T) {
	base := t.TempDir()
	realRepo := filepath.Join(base, "real-repo")
	tmpDir := filepath.Join(base, "tmp")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{realRepo, tmpDir, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	linkRepo := filepath.Join(base, "link-repo")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatal(err)
	}

	absentViaLink := filepath.Join(linkRepo, "future.env")
	// Case 1: absent RepoSecretFiles under symlinked parent.
	_, err := BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot:    realRepo,
		TmpDir:          tmpDir,
		HomeDir:         homeDir,
		RepoSecretFiles: []string{absentViaLink},
		EgressMode:      EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("absent RepoSecretFiles via symlinked parent: got %v, want ErrLandlockSecretOverlap", err)
	}

	// Case 2: absent DenyRead under symlinked parent.
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: realRepo,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyRead:     []string{absentViaLink},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("absent DenyRead via symlinked parent: got %v, want ErrLandlockSecretOverlap", err)
	}

	// Case 3: absent DenyWrite under symlinked parent.
	_, err = BuildLandlockPolicy(WorkspaceSpec{
		WorktreeRoot: realRepo,
		TmpDir:       tmpDir,
		HomeDir:      homeDir,
		DenyWrite:    []string{absentViaLink},
		EgressMode:   EgressDenyAll,
	})
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("absent DenyWrite via symlinked parent: got %v, want ErrLandlockSecretOverlap", err)
	}
}

func TestBuildLandlockPolicyNeverAllowsSharedHostTmpDir_V2_11(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Landlock is Linux-only and the shared directory under test is /tmp, which Windows does not have")
	}
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	tmpLink := filepath.Join(base, "tmp-link")
	if err := os.Symlink("/tmp", tmpLink); err != nil {
		t.Fatal(err)
	}
	realTmp, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		tmpDir string
	}{
		{"empty", ""},
		{"slash-tmp", "/tmp"},
		{"resolved-slash-tmp", realTmp},
		{"os-tempdir", os.TempDir()},
		{"symlink-to-tmp", tmpLink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pol, err := BuildLandlockPolicy(WorkspaceSpec{
				WorktreeRoot: worktree,
				TmpDir:       tc.tmpDir,
				HomeDir:      homeDir,
				EgressMode:   EgressDenyAll,
			})
			if err != nil {
				t.Fatalf("BuildLandlockPolicy(%s) error = %v", tc.name, err)
			}
			for _, rw := range pol.ReadWritePaths {
				if isSharedHostTmpDir(rw) {
					t.Fatalf("ReadWritePaths must never include shared host tmpdir %q (got %v)", rw, pol.ReadWritePaths)
				}
			}
			if pol.TmpDir != "" {
				t.Fatalf("expected empty policy.TmpDir for shared host tmpdir, got %q", pol.TmpDir)
			}
		})
	}
}

func TestWrapWithLandlockExecProvisionsAndCleansUpPrivateTmpDir_V2_11(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Landlock is Linux-only and the 0700 mode under test does not exist on Windows")
	}
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}

	helperLookup := func() (string, error) { return "/usr/local/bin/manvi-fake", nil }

	for _, tc := range []struct {
		name   string
		tmpDir string
	}{
		{"empty", ""},
		{"slash-tmp", "/tmp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wc, err := WrapWithLandlockExec(WorkspaceSpec{
				WorktreeRoot: worktree,
				TmpDir:       tc.tmpDir,
				HomeDir:      homeDir,
				EgressMode:   EgressDenyAll,
			}, []string{"/bin/false"}, helperLookup)
			if err != nil {
				t.Fatalf("WrapWithLandlockExec(%s) error = %v", tc.name, err)
			}
			if len(wc.Argv) < 5 || wc.Argv[1] != InternalSandboxExecSubcommand || wc.Argv[2] != "--policy" {
				t.Fatalf("unexpected wrapped argv: %v", wc.Argv)
			}
			var pol LandlockPolicy
			if err := json.Unmarshal([]byte(wc.Argv[3]), &pol); err != nil {
				t.Fatalf("unmarshaling policy JSON: %v", err)
			}
			if pol.TmpDir == "" || isSharedHostTmpDir(pol.TmpDir) {
				t.Fatalf("expected private non-shared policy.TmpDir, got %q", pol.TmpDir)
			}
			if !slices.Contains(pol.ReadWritePaths, pol.TmpDir) {
				t.Fatalf("expected private tmpdir %q in ReadWritePaths %v", pol.TmpDir, pol.ReadWritePaths)
			}
			for _, rw := range pol.ReadWritePaths {
				if isSharedHostTmpDir(rw) {
					t.Fatalf("ReadWritePaths must not contain shared host tmpdir %q", rw)
				}
			}
			info, statErr := os.Stat(pol.TmpDir)
			if statErr != nil {
				t.Fatalf("expected private tmpdir %q to exist: %v", pol.TmpDir, statErr)
			}
			if perm := info.Mode().Perm(); perm != 0o700 {
				t.Fatalf("private tmpdir mode = %#o, want 0700", perm)
			}

			// Simulate a failing child command followed by deferred Cleanup().
			cmdErr := exec.Command("/bin/false").Run()
			if cmdErr == nil {
				t.Fatal("expected /bin/false to exit non-zero")
			}
			if err := wc.Cleanup(); err != nil {
				t.Fatalf("WrappedCommand.Cleanup() error = %v", err)
			}
			if _, statErr := os.Stat(pol.TmpDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("expected private tmpdir %q to be removed after Cleanup, stat err = %v", pol.TmpDir, statErr)
			}
			// Idempotent repeat Cleanup()/Close() must succeed.
			if err := wc.Close(); err != nil {
				t.Fatalf("second Close() error = %v", err)
			}
		})
	}
}

func TestWrapWithLandlockExecCleansUpPrivateTmpDirOnPolicyError(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{worktree, homeDir} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	// Point host TMPDIR at an isolated dir so we can verify no leak occurs on error.
	probeTmpRoot := filepath.Join(base, "host-tmp")
	if err := os.MkdirAll(probeTmpRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", probeTmpRoot)

	_, err := WrapWithLandlockExec(WorkspaceSpec{
		WorktreeRoot: worktree,
		TmpDir:       "",
		HomeDir:      homeDir,
		DenyRead:     []string{"secret.txt"},
		EgressMode:   EgressDenyAll,
	}, []string{"/bin/true"}, func() (string, error) { return "/usr/local/bin/manvi-fake", nil })
	if !errors.Is(err, ErrLandlockSecretOverlap) {
		t.Fatalf("expected ErrLandlockSecretOverlap, got %v", err)
	}
	entries, readErr := os.ReadDir(probeTmpRoot)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected private tmpdir to be cleaned up on policy error, found %d leftover entries", len(entries))
	}
}

func TestSetEnvVarReplacesOrAppendsTMPDIR(t *testing.T) {
	orig := []string{"PATH=/usr/bin", "TMPDIR=/tmp", "HOME=/home/user", "TMPDIR=/var/tmp"}
	got := setEnvVar(orig, "TMPDIR", "/tmp/manvi-landlock-tmp-123")
	if orig[1] != "TMPDIR=/tmp" {
		t.Fatalf("setEnvVar mutated input slice: %v", orig)
	}
	var count int
	var val string
	for _, e := range got {
		if strings.HasPrefix(e, "TMPDIR=") {
			count++
			val = e
		}
	}
	if count != 1 || val != "TMPDIR=/tmp/manvi-landlock-tmp-123" {
		t.Fatalf("unexpected TMPDIR entries in %v (count=%d val=%q)", got, count, val)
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

func TestWrapWithLandlockExecRefusesProgramThatDoesNotServeTheLauncher(t *testing.T) {
	spec := WorkspaceSpec{WorktreeRoot: t.TempDir(), TmpDir: t.TempDir(), HomeDir: t.TempDir(), EgressMode: EgressDenyAll}
	was := launcherRegistered.Swap(false)
	defer launcherRegistered.Store(was)
	if _, err := WrapWithLandlockExec(spec, []string{"/bin/true"}, nil); err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Fatalf("unregistered program: error = %v, want a refusal instead of re-executing this test binary", err)
	}
	RegisterLandlockLauncher()
	wc, err := WrapWithLandlockExec(spec, []string{"/bin/true"}, nil)
	if err != nil {
		t.Fatalf("registered program: %v", err)
	}
	defer func() { _ = wc.Close() }()
}

func TestBuildLandlockPolicyTopLevelSymlinkCarving_V3_01_V3_02(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Landlock is Linux-only and symlink tests target POSIX paths such as /tmp")
	}

	makeGitWorktree := func(t *testing.T) (base, worktree, tmpDir, homeDir string) {
		t.Helper()
		// Place the fixture outside /tmp when possible so an escaping
		// symlink to /tmp does not accidentally overlap worktree/.git or
		// homeDir/.ssh solely because t.TempDir() lives under /tmp.
		if dir, err := os.MkdirTemp("/var/tmp", "manvi-landlock-v3-*"); err == nil {
			base = dir
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
		} else {
			base = t.TempDir()
		}
		worktree = filepath.Join(base, "repo")
		dotGit := filepath.Join(worktree, ".git")
		docsDir := filepath.Join(worktree, "docs")
		srcDir := filepath.Join(worktree, "src", "lib")
		tmpDir = filepath.Join(base, "private-tmp")
		homeDir = filepath.Join(base, "home")
		for _, d := range []string{filepath.Join(dotGit, "hooks"), docsDir, srcDir, tmpDir, homeDir} {
			if err := os.MkdirAll(d, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dotGit, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(docsDir, "README.md"), []byte("# docs\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return base, worktree, tmpDir, homeDir
	}

	t.Run("V3-01_escape_tmp_symlink_rejected", func(t *testing.T) {
		_, worktree, tmpDir, homeDir := makeGitWorktree(t)
		if err := os.Symlink("/tmp", filepath.Join(worktree, "escape-tmp")); err != nil {
			t.Fatal(err)
		}
		pol, err := BuildLandlockPolicy(WorkspaceSpec{
			WorktreeRoot: worktree,
			TmpDir:       tmpDir,
			HomeDir:      homeDir,
			EgressMode:   EgressDenyAll,
		})
		if !errors.Is(err, ErrLandlockSecretOverlap) {
			t.Fatalf("V3-01 escape-tmp -> /tmp: err = %v (ReadWritePaths=%v), want ErrLandlockSecretOverlap", err, pol.ReadWritePaths)
		}
	})

	t.Run("V3-02_escape_outside_file_symlink_rejected", func(t *testing.T) {
		base, worktree, tmpDir, homeDir := makeGitWorktree(t)
		outsideDir := filepath.Join(base, "outside")
		if err := os.MkdirAll(outsideDir, 0o750); err != nil {
			t.Fatal(err)
		}
		outsideFile := filepath.Join(outsideDir, "host-target.txt")
		if err := os.WriteFile(outsideFile, []byte("host-secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(worktree, "escape-file")); err != nil {
			t.Fatal(err)
		}
		pol, err := BuildLandlockPolicy(WorkspaceSpec{
			WorktreeRoot: worktree,
			TmpDir:       tmpDir,
			HomeDir:      homeDir,
			EgressMode:   EgressDenyAll,
		})
		if !errors.Is(err, ErrLandlockSecretOverlap) {
			t.Fatalf("V3-02 escape-file -> %s: err = %v (ReadWritePaths=%v), want ErrLandlockSecretOverlap", outsideFile, err, pol.ReadWritePaths)
		}
	})

	t.Run("escape_root_self_dotgit_dangling_and_loop_rejected", func(t *testing.T) {
		cases := []struct {
			name   string
			target func(base, worktree string) string
		}{
			{"root", func(_, _ string) string { return "/" }},
			{"worktree-self", func(_, _ string) string { return "." }},
			{"dotgit", func(_, _ string) string { return ".git" }},
			{"dotgit-hooks", func(_, _ string) string { return ".git/hooks" }},
			{"dangling-outside", func(base, _ string) string { return filepath.Join(base, "outside", "missing.txt") }},
			{"dangling-relative-outside", func(_, _ string) string { return "../outside/missing.txt" }},
			{"symlink-loop", func(_, _ string) string { return "bad-link" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				base, worktree, tmpDir, homeDir := makeGitWorktree(t)
				if err := os.Symlink(tc.target(base, worktree), filepath.Join(worktree, "bad-link")); err != nil {
					t.Fatal(err)
				}
				pol, err := BuildLandlockPolicy(WorkspaceSpec{
					WorktreeRoot: worktree,
					TmpDir:       tmpDir,
					HomeDir:      homeDir,
					EgressMode:   EgressDenyAll,
				})
				if !errors.Is(err, ErrLandlockSecretOverlap) {
					t.Fatalf("%s: err = %v (ReadWritePaths=%v), want ErrLandlockSecretOverlap", tc.name, err, pol.ReadWritePaths)
				}
			})
		}
	})

	t.Run("internal_in_worktree_symlinks_allowed", func(t *testing.T) {
		_, worktree, tmpDir, homeDir := makeGitWorktree(t)
		if err := os.Symlink(filepath.Join("docs", "README.md"), filepath.Join(worktree, "README.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("src", "lib"), filepath.Join(worktree, "lib-link")); err != nil {
			t.Fatal(err)
		}

		pol, err := BuildLandlockPolicy(WorkspaceSpec{
			WorktreeRoot: worktree,
			TmpDir:       tmpDir,
			HomeDir:      homeDir,
			EgressMode:   EgressDenyAll,
		})
		if err != nil {
			t.Fatalf("internal top-level symlinks: BuildLandlockPolicy() error = %v", err)
		}

		canonWorktree := resolveExistingPrefix(worktree)
		canonTmp := resolveExistingPrefix(tmpDir)
		canonReadmeTarget := resolveExistingPrefix(filepath.Join(worktree, "docs", "README.md"))
		canonLibTarget := resolveExistingPrefix(filepath.Join(worktree, "src", "lib"))

		if !slices.Contains(pol.ReadWritePaths, canonReadmeTarget) {
			t.Fatalf("expected canonical internal file target %q in ReadWritePaths %v", canonReadmeTarget, pol.ReadWritePaths)
		}
		if !slices.Contains(pol.ReadWritePaths, canonLibTarget) {
			t.Fatalf("expected canonical internal dir target %q in ReadWritePaths %v", canonLibTarget, pol.ReadWritePaths)
		}
		for _, rw := range pol.ReadWritePaths {
			if isSharedHostTmpDir(rw) {
				t.Fatalf("ReadWritePaths must never include shared host tmpdir %q", rw)
			}
			if rw == "/dev/null" || rw == "/dev/tty" || rw == canonTmp {
				continue
			}
			if !pathIsWithin(rw, canonWorktree) || rw == canonWorktree {
				t.Fatalf("ReadWritePaths entry %q escapes carved worktree %q", rw, canonWorktree)
			}
		}
	})
}
