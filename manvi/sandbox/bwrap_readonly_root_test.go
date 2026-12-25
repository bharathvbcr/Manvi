package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// readOnlyRootUnderTmp makes a workspace under /tmp holding one plain file and
// one secret file. /tmp is named rather than t.TempDir(), which follows TMPDIR.
func readOnlyRootUnderTmp(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("bubblewrap arguments for /tmp are only meaningful on linux")
	}
	dir, err := os.MkdirTemp("/tmp", "manvi-ro-root-*") //nolint:usetesting // the case under test is a workspace under /tmp whatever TMPDIR says
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	root := filepath.Join(dir, "wt")
	if err := os.Mkdir(root, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"plain.txt": "seen", ".env": "TOKEN=hidden"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// mountIndex returns where args mounts dst with flag, or -1.
func mountIndex(args []string, flag, dst string) int {
	for i := range args {
		if args[i] == flag && i+2 < len(args) && args[i+2] == dst {
			return i
		}
	}
	return -1
}

func TestBwrapReadOnlyWorkspaceUnderTmpIsMountedReadOnly(t *testing.T) {
	root := readOnlyRootUnderTmp(t)
	spec, err := PrepareWorkspaceSpec(t.Context(), WorkspaceSpec{WorktreeRoot: root, ReadOnly: true, EgressMode: EgressDenyAll}, nil)
	if err != nil {
		t.Fatal(err)
	}
	args, err := BuildBwrapArgs(spec)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	private := slices.Index(args, "/tmp")
	mounted := mountIndex(args, "--ro-bind", root)
	secret := mountIndex(args, "--ro-bind", filepath.Join(root, ".env"))
	if private < 0 || mounted < private {
		t.Errorf("workspace must be mounted after the private /tmp hides it:\n%s", joined)
	}
	if secret < mounted {
		t.Errorf("secret must be masked after the workspace is mounted:\n%s", joined)
	}
	if mountIndex(args, "--bind", root) >= 0 {
		t.Errorf("read-only workspace got a writable mount:\n%s", joined)
	}
}

// Only a workspace strictly inside /tmp is mounted: naming the shared /tmp
// itself must not hand the host's /tmp to the sandbox.
func TestBwrapReadOnlySharedTmpStaysPrivate(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	args, err := BuildBwrapArgs(WorkspaceSpec{WorktreeRoot: "/tmp", ReadOnly: true, EgressMode: EgressDenyAll})
	if err != nil {
		t.Fatal(err)
	}
	if mountIndex(args, "--ro-bind", "/tmp") >= 0 {
		t.Errorf("host /tmp was mounted:\n%s", strings.Join(args, " "))
	}
}

// A deny_write path inside the mounted workspace is already read-only; one
// elsewhere in the private /tmp still cannot be enforced and is refused.
func TestBwrapReadOnlyWorkspaceUnderTmpDenyWrite(t *testing.T) {
	root := readOnlyRootUnderTmp(t)
	spec := WorkspaceSpec{WorktreeRoot: root, ReadOnly: true, EgressMode: EgressDenyAll, DenyWrite: []string{filepath.Join(root, "plain.txt")}}
	if _, err := BuildBwrapArgs(spec); err != nil {
		t.Errorf("deny_write inside the workspace: %v", err)
	}
	spec.DenyWrite = []string{filepath.Join(filepath.Dir(root), "other.txt")}
	if _, err := BuildBwrapArgs(spec); err == nil {
		t.Error("deny_write outside the workspace was accepted but nothing enforces it")
	}
}

func TestBwrapReadOnlyWorkspaceUnderTmpLive(t *testing.T) {
	root := readOnlyRootUnderTmp(t)
	if probe := ProbeHostContainment(t.Context()); probe.Backend != ContainmentBackendBwrap {
		t.Skipf("bubblewrap cannot run here (backend %s): %v", probe.Backend, probe.PrimaryErr)
	}
	sibling := filepath.Join(filepath.Dir(root), "sibling.txt")
	if err := os.WriteFile(sibling, []byte("other"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(script string) (string, error) {
		t.Helper()
		wc, err := WrapExecCommand(t.Context(), WorkspaceSpec{WorktreeRoot: root, ReadOnly: true, EgressMode: EgressDenyAll}, []string{"/bin/sh", "-c", script})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = wc.Close() }()
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), wc.Argv[0], wc.Argv[1:]...) //nolint:gosec // G204: the wrapper's own argv
		cmd.ExtraFiles = wc.ExtraFiles
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := run("pwd; cat plain.txt"); err != nil || out != root+"\nseen" {
		t.Errorf("workspace is not visible at its own path: %q, %v", out, err)
	}
	if out, err := run("cat .env"); strings.Contains(out, "hidden") {
		t.Errorf("secret is readable: %q, %v", out, err)
	}
	if out, err := run("echo x > plain.txt || echo x > new.txt"); err == nil {
		t.Errorf("workspace is writable: %q", out)
	}
	if out, err := run("test ! -e " + sibling); err != nil {
		t.Errorf("the rest of /tmp is visible: %q, %v", out, err)
	}
	if out, err := run("echo x > /tmp/scratch && cat /tmp/scratch"); err != nil || out != "x" {
		t.Errorf("private /tmp is not usable: %q, %v", out, err)
	}
}
