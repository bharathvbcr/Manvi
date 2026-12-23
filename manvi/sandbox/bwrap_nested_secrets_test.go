package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A secret directory or file under another masked secret directory is hidden by
// the outer read-only tmpfs and gets no mount of its own: bwrap cannot create a
// mount point inside that read-only tmpfs, and an argv that asks it to fails the
// whole sandbox (manvibench protects bench/ and bench/tasks/ together).
func TestBwrapNestedSecretPathsAreCoveredByTheOuterMask(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "work")
	outer := filepath.Join(root, "bench")
	inner := filepath.Join(outer, "tasks")
	innerFile := filepath.Join(outer, "mh", "tools.py")
	for _, d := range []string{worktree, inner, filepath.Dir(innerFile)} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(innerFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := WorkspaceSpec{
		WorktreeRoot:    worktree,
		TmpDir:          filepath.Join(root, "tmp"),
		RepoSecretDirs:  []string{inner, outer},
		RepoSecretFiles: []string{innerFile},
		DenyNetwork:     true,
	}
	if err := os.MkdirAll(spec.TmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	args, err := BuildBwrapArgs(spec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--tmpfs "+outer+" --remount-ro "+outer) {
		t.Fatalf("outer secret directory is not masked:\n%s", joined)
	}
	for _, p := range []string{inner, innerFile} {
		for i, a := range args {
			if a == p && i > 0 && args[i-1] != "--bind" {
				t.Errorf("%s is under the masked %s but still gets a mount (%s %s):\n%s", p, outer, args[i-1], a, joined)
				break
			}
		}
	}

	if runtime.GOOS != "linux" {
		return
	}
	bwrap, lerr := exec.LookPath("bwrap")
	if lerr != nil {
		t.Skip("bwrap not installed: the live half of this check did not run")
	}
	probe := append([]string{bwrap}, args...)
	probe = append(probe, "--", "/bin/sh", "-c", "test ! -e "+innerFile)
	out, rerr := exec.CommandContext(t.Context(), probe[0], probe[1:]...).CombinedOutput()
	if rerr != nil && strings.Contains(string(out), "Read-only file system") {
		t.Fatalf("bwrap refused the nested masks: %v: %s", rerr, out)
	}
	if rerr != nil && !strings.Contains(string(out), "No permissions to create new namespace") && !strings.Contains(string(out), "setting up uid map") {
		t.Fatalf("bwrap run failed: %v: %s", rerr, out)
	}
}
