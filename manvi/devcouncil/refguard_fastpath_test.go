package devcouncil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// After the first baseline snapshot, a non-git shell command in
// devcouncil_exec_command spawns zero git subprocesses in guardBegin and
// guardFinish.
func TestRefGuardFastPathZeroGitSpawnsAfterBaseline(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("mtime/inode fast-path requires linux or darwin")
	}
	f := shellCommitFixture(t, false)
	// Cold call establishes the baseline snapshot and fingerprint.
	res1 := shell(f, "true")
	if res1.IsError || res1.Blocked {
		t.Fatalf("baseline command failed: %+v", res1)
	}
	if f.reg.guard.baseline == nil || f.reg.guard.baselineFP == nil {
		t.Fatalf("expected baseline and baselineFP to be populated after first command")
	}

	// Warm guardBegin + guardFinish with no git changes must spawn zero subprocesses.
	beforeGuard := procSpawns.Load()
	runState, err := f.reg.guardBegin(t.Context())
	if err != nil {
		t.Fatalf("warm guardBegin failed: %v", err)
	}
	v, between := f.reg.guardFinish(t.Context(), runState, "echo hello")
	afterGuard := procSpawns.Load()
	if v != nil || between != nil {
		t.Fatalf("unexpected violation: v=%+v between=%+v", v, between)
	}
	if delta := afterGuard - beforeGuard; delta != 0 {
		t.Fatalf("warm guardBegin+guardFinish spawned %d subprocesses, want 0", delta)
	}

	// End-to-end warm non-git devcouncil_exec_command spawns only the shell itself (1),
	// with 0 git subprocesses from guardBegin/guardFinish.
	beforeShell := procSpawns.Load()
	res2 := shell(f, "echo hello")
	afterShell := procSpawns.Load()
	if res2.IsError || res2.Blocked {
		t.Fatalf("warm command failed: %+v", res2)
	}
	if delta := afterShell - beforeShell; delta != 1 {
		t.Fatalf("warm non-git exec_command spawned %d subprocesses (expected 1 for shell, 0 for git)", delta)
	}
}

// Any shell command that commits a secret after the baseline is established
// still triggers a full snapshotRefs diff and rollback.
func TestRefGuardFastPathDetectsCommitAndRollsBackSecret(t *testing.T) {
	f := shellCommitFixture(t, true)
	// Establish baseline with a no-op command.
	if res := shell(f, "true"); res.IsError || res.Blocked {
		t.Fatalf("baseline command failed: %+v", res)
	}
	before := headOf(t, f.root)
	// Now commit the staged secret file (shellCommitFixture(t, true) staged .env).
	res := shell(f, "git commit -m leak")
	requireViolation(t, res, f.root, before)
}

// Writing a root ref file (e.g. .git/MYLEAK_HEAD) after the baseline is
// established invalidates the fingerprint and triggers full scanning + rollback.
func TestRefGuardFastPathDetectsRootRefFile(t *testing.T) {
	f := shellCommitFixture(t, true)
	// Create a leaking commit on a detached HEAD first, record its SHA, then reset back.
	before := headOf(t, f.root)
	run(t, f.root, "commit", "-m", "secret-obj")
	leakOID := headOf(t, f.root)
	run(t, f.root, "reset", "--hard", before)

	// Establish baseline with a clean command.
	if res := shell(f, "true"); res.IsError || res.Blocked {
		t.Fatalf("baseline command failed: %+v", res)
	}

	// Command writes a root ref file pointing to the leaking commit.
	res := shell(f, "printf '%s\\n' "+leakOID+" > .git/MYLEAK_HEAD")
	if !res.Blocked || !res.IsError {
		t.Fatalf("expected root ref file leak to be blocked, got: %+v", res)
	}
	if _, err := os.Lstat(filepath.Join(f.root, ".git", "MYLEAK_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("expected .git/MYLEAK_HEAD to be removed by rollback, err=%v", err)
	}
}

// A ref change that happens externally between two exec_command calls
// invalidates the fingerprint in guardBegin and is reported as between.
func TestRefGuardFastPathDetectsExternalBetweenChange(t *testing.T) {
	f := shellCommitFixture(t, true)
	// Establish baseline.
	if res := shell(f, "true"); res.IsError || res.Blocked {
		t.Fatalf("baseline command failed: %+v", res)
	}
	// External writer commits the staged secret file between calls.
	run(t, f.root, "commit", "-m", "external-leak")

	res := shell(f, "true")
	if !res.Blocked || !strings.Contains(res.Text, "ref_changed_between_calls") {
		t.Fatalf("expected external ref change to be reported between calls, got: %+v", res)
	}
}

// Coarse (1-second) timestamps and symlinks inside .git/ must force fallback to
// full snapshotRefs.
func TestRefGuardFastPathFallsBackOnCoarseMtimeAndSymlink(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("mtime/inode fast-path requires linux or darwin")
	}
	t.Run("coarse mtime", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		coarse := time.Now().Add(-time.Minute).Truncate(time.Second)
		if err := os.Chtimes(filepath.Join(f.root, ".git", "HEAD"), coarse, coarse); err != nil {
			t.Fatal(err)
		}
		if res := shell(f, "true"); res.IsError || res.Blocked {
			t.Fatalf("command failed: %+v", res)
		}
		if f.reg.guard.baselineFP != nil {
			t.Fatalf("expected baselineFP to be nil when HEAD has coarse 1s mtime")
		}
	})
	t.Run("symlink in git dir", func(t *testing.T) {
		f := shellCommitFixture(t, false)
		target := filepath.Join(f.root, "README.md")
		if err := os.WriteFile(target, []byte("hi\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(f.root, ".git", "custom_link")); err != nil {
			t.Fatal(err)
		}
		if res := shell(f, "true"); res.IsError || res.Blocked {
			t.Fatalf("command failed: %+v", res)
		}
		if f.reg.guard.baselineFP != nil {
			t.Fatalf("expected baselineFP to be nil when .git contains a symlink")
		}
	})
}

// adminDirsCached avoids spawning git rev-parse on repeat calls and invalidates
// cleanly when worktrees/ changes.
func TestRefGuardAdminDirsCacheInvalidatesOnWorktreesChange(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("mtime/inode fast-path requires linux or darwin")
	}
	f := shellCommitFixture(t, false)
	ctx := t.Context()

	// First call populates dirCache via git rev-parse.
	d1, err := f.reg.adminDirsCached(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Second call must hit cache with 0 git subprocesses.
	before := procSpawns.Load()
	d2, err := f.reg.adminDirsCached(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if delta := procSpawns.Load() - before; delta != 0 {
		t.Fatalf("cached adminDirsCached spawned %d git processes, want 0", delta)
	}
	if d1.common != d2.common || d1.own != d2.own || d1.hashLen != d2.hashLen || d1.reftable != d2.reftable {
		t.Fatalf("cached dirs mismatch: %+v vs %+v", d1, d2)
	}

	// Add a linked worktree and ensure adminDirsCached picks it up.
	wt := filepath.Join(t.TempDir(), "wt1")
	run(t, f.root, "worktree", "add", "-b", "wt-branch", wt)
	d3, err := f.reg.adminDirsCached(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(d3.admins) != 1 {
		t.Fatalf("expected 1 linked worktree admin dir after worktree add, got %v", d3.admins)
	}
}
