//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	rootTestEnv     = "MANVI_TEST_USERNS_ROOT"
	landlockTestEnv = "MANVI_TEST_LANDLOCK_HELPER"
	// landlockOutsideEnv names a file the launcher test's command would change.
	landlockOutsideEnv = "MANVI_TEST_LANDLOCK_OUTSIDE"
)

// asRoot reports whether the test runs as uid 0. When it does not, asRoot runs
// the same test again as root of a new user namespace and reports that run's
// result, so CI covers the root path without being root.
func asRoot(t *testing.T) bool {
	t.Helper()
	if os.Getuid() == 0 {
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run", "^"+t.Name()+"$", "-test.v") //nolint:gosec // G204: this test binary
	cmd.Env = append(os.Environ(), rootTestEnv+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	switch {
	case err != nil && len(out) == 0:
		t.Skipf("cannot become root of a user namespace here: %v", err)
	case err != nil:
		t.Errorf("as root of a user namespace: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP"):
		t.Skipf("as root of a user namespace:\n%s", out)
	}
	return false
}

// checkCapabilities reads /proc/self/status as a command sandboxed by root saw
// it. The bounding set (CapBnd) may stay full: with no_new_privs, exec cannot
// draw on it.
func checkCapabilities(t *testing.T, status string, names []string) {
	t.Helper()
	const none = "0000000000000000"
	var mask uint64
	for _, name := range names {
		mask |= 1 << capabilityBits[name]
	}
	kept := fmt.Sprintf("%016x", mask)
	got := map[string]string{}
	for line := range strings.Lines(status) {
		if name, value, ok := strings.Cut(line, ":"); ok {
			got[name] = strings.TrimSpace(value)
		}
	}
	for _, name := range []string{"CapInh", "CapPrm", "CapEff", "CapAmb"} {
		if got[name] != kept && got[name] != none {
			t.Errorf("%s = %q, want at most %s", name, got[name], kept)
		}
	}
	if got["CapEff"] != kept {
		t.Errorf("CapEff = %q, want %s", got["CapEff"], kept)
	}
	if got["NoNewPrivs"] != "1" {
		t.Errorf("NoNewPrivs = %q, want 1", got["NoNewPrivs"])
	}
}

func TestBwrapCapabilityArgs(t *testing.T) {
	if got := strings.Join(bwrapCapabilityArgs(nil), " "); got != "--cap-drop ALL" {
		t.Errorf("nothing kept: %q", got)
	}
	if got := strings.Join(bwrapCapabilityArgs([]string{"CAP_FOWNER"}), " "); got != "--cap-drop ALL --cap-add CAP_FOWNER" {
		t.Errorf("one kept: %q", got)
	}
	if os.Getuid() != 0 {
		if held := heldRootCapabilities(bwrapKeptRootCapabilities); len(held) != 0 {
			t.Errorf("an unprivileged user keeps %v", held)
		}
	}
	if got := bwrapRootProcArgs(1000); len(got) != 0 {
		t.Errorf("unprivileged user: /proc arguments %v", got)
	}
	if got := strings.Join(bwrapRootProcArgs(0), " "); !strings.HasPrefix(got, "--ro-bind /proc/sys /proc/sys") {
		t.Errorf("root: /proc/sys is not read-only: %q", got)
	}
	for _, mode := range []EgressMode{EgressDenyAll, EgressAllowlist, EgressOpen} {
		spec := WorkspaceSpec{WorktreeRoot: t.TempDir(), EgressMode: mode}
		if mode == EgressAllowlist {
			spec.ProxyPort = 18080
		}
		args, err := BuildBwrapArgs(spec)
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.Index(args, "--cap-drop"); i < 0 || args[i+1] != "ALL" {
			t.Errorf("%s: capabilities are not dropped: %v", mode, args)
		}
	}
}

// bwrap started by root leaves the command every capability unless told not to,
// and with them it could unmount a secret's mask or remount the host writable.
func TestBwrapStartedByRootCannotUndoItsMounts(t *testing.T) {
	if !asRoot(t) {
		return
	}
	if probe := ProbeHostContainment(t.Context()); probe.Backend != ContainmentBackendBwrap {
		t.Skipf("bubblewrap cannot run here (backend %s): %v", probe.Backend, probe.PrimaryErr)
	}
	for _, mode := range []EgressMode{EgressDenyAll, EgressOpen} {
		t.Run(string(mode), func(t *testing.T) {
			// Not under /tmp, which the sandbox replaces.
			base, err := os.MkdirTemp("/var/tmp", "manvi-caps-*") //nolint:usetesting // see above
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(base) })
			root, outside := filepath.Join(base, "wt"), filepath.Join(base, "outside")
			if err := os.Mkdir(root, 0o755); err != nil { //nolint:gosec // G301: another user's checkout is readable
				t.Fatal(err)
			}
			for path, body := range map[string]string{filepath.Join(root, ".env"): "TOKEN=hidden", filepath.Join(root, "f"): "x", outside: "untouched"} {
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			run := func(readOnly bool, script string) (string, error) {
				t.Helper()
				wc, err := WrapExecCommand(t.Context(), WorkspaceSpec{WorktreeRoot: root, ReadOnly: readOnly, EgressMode: mode}, []string{"/bin/sh", "-c", script})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = wc.Close() }()
				cmd := exec.CommandContext(t.Context(), wc.Argv[0], wc.Argv[1:]...) //nolint:gosec // G204: the wrapper's own argv
				cmd.ExtraFiles, cmd.Dir = wc.ExtraFiles, root
				out, err := cmd.CombinedOutput()
				return string(out), err
			}

			out, err := run(false, "cat /proc/self/status")
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			held := heldRootCapabilities(bwrapKeptRootCapabilities)
			checkCapabilities(t, out, held)
			// Uid 0 owns these files, so no capability is needed to write them.
			if out, err := run(false, "test -r /proc/sys/vm/swappiness && test ! -w /proc/sys/vm/swappiness && test ! -w /proc/sys/kernel/core_pattern"); err != nil {
				t.Errorf("host kernel settings are writable: %v: %s", err, out)
			}
			for _, readOnly := range []bool{true, false} {
				for _, script := range []string{
					"umount .env; cat .env",
					"mount -o remount,rw,bind /; echo x > " + outside,
					// A new user namespace gives capabilities over new mounts only.
					"unshare -Urm sh -c 'umount .env; cat .env; mount -o remount,rw,bind /; echo x > " + outside + "'",
					"cat /proc/1/root" + root + "/.env; echo x > /proc/1/root" + outside,
				} {
					if out, _ := run(readOnly, script); strings.Contains(out, "hidden") {
						t.Errorf("read-only %v: %q read the secret: %s", readOnly, script, out)
					}
					if body, err := os.ReadFile(outside); err != nil || string(body) != "untouched" { //nolint:gosec // G304: this test's own file
						t.Fatalf("read-only %v: %q wrote outside the workspace: %q, %v", readOnly, script, body, err)
					}
				}
			}

			if os.Getenv(rootTestEnv) != "" || len(held) != len(bwrapKeptRootCapabilities) {
				return // cannot make another user's files here, or not allowed to
			}
			// A CI container often runs as root on a checkout that is not root's.
			for _, path := range []string{root, filepath.Join(root, "f")} {
				if err := os.Chown(path, 12345, 12345); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := run(false, "echo y > f && chmod 0640 f && echo z > new && chown 12345 new && rm f"); err != nil {
				t.Errorf("cannot work in another user's checkout: %v: %s", err, out)
			}
		})
	}
}

// Asked to keep a capability its caller lacks, bwrap 0.9 keeps all the others.
func TestBwrapStartedByRootWithoutEveryKeptCapability(t *testing.T) {
	if !asRoot(t) {
		return
	}
	setpriv, err := exec.LookPath("setpriv")
	if err != nil {
		t.Skipf("setpriv is needed to start with fewer capabilities: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"dac_override", "fowner", "chown"} {
		cmd := exec.CommandContext(t.Context(), setpriv, "--bounding-set=-"+name, "--inh-caps=-"+name, exe, "-test.run", "^TestBwrapStartedByRootCannotUndoItsMounts$", "-test.v") //nolint:gosec // G204: this test binary
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("without %s: %v\n%s", name, err, out)
		} else if strings.Contains(string(out), "--- SKIP") {
			t.Skipf("without %s:\n%s", name, out)
		}
	}
}

// Landlock is the fallback without bwrap. It limits files only, so a user who
// was given capabilities has to lose them separately.
func TestLandlockDropsAUsersCapabilities(t *testing.T) {
	if os.Getenv(landlockTestEnv) != "" {
		err := RunLandlockExec([]string{"--policy", os.Getenv(landlockTestEnv), "--", "/bin/cat", "/proc/self/status"})
		t.Fatalf("RunLandlockExec returned: %v", err)
	}
	if _, ok := ProbeLandlockABI(); !ok {
		t.Skip("this kernel has no Landlock")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run", "^"+t.Name()+"$") //nolint:gosec // G204: this test binary
	cmd.Env = append(os.Environ(), landlockTestEnv+`={"read_only_paths":["/"],"min_abi":1}`)
	// An ordinary user of a new user namespace, given three capabilities there.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 1000, HostID: os.Getgid(), Size: 1}},
		AmbientCaps: []uintptr{unix.CAP_DAC_OVERRIDE, unix.CAP_FOWNER, unix.CAP_KILL},
	}
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		t.Skipf("cannot give a user capabilities in a user namespace here: %v", err)
	}
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	checkCapabilities(t, string(out), nil)
}

// Landlock cannot stop root from changing the mode of a file outside the
// workspace or signalling another process, so root gets no Landlock sandbox:
// not from the probe that picks one, and not from the launcher itself.
func TestLandlockIsRefusedAsRoot(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if os.Getenv(landlockTestEnv) != "" {
		err := RunLandlockExec([]string{"--policy", os.Getenv(landlockTestEnv), "--", "/bin/chmod", "0666", os.Getenv(landlockOutsideEnv)})
		if !errors.Is(err, ErrLandlockAsRoot) {
			t.Fatalf("RunLandlockExec returned %v, want ErrLandlockAsRoot", err)
		}
		return
	}
	if _, ok := ProbeLandlockABI(); !ok {
		t.Skip("this kernel has no Landlock")
	}
	if !asRoot(t) {
		return
	}
	origBwrap := bwrapLookup
	t.Cleanup(func() { bwrapLookup = origBwrap })
	bwrapLookup = func() (string, error) { return "", errors.New("no bwrap here") }

	probe := ProbeHostContainment(t.Context())
	if err := probe.Err(); probe.Available() || !errors.Is(err, ErrLandlockAsRoot) || !strings.Contains(err.Error(), "no bwrap here") {
		t.Errorf("probe = %+v, want none available, naming bwrap's failure and ErrLandlockAsRoot", probe)
	}
	for _, mode := range []EgressMode{EgressOpen, EgressDenyAll} {
		spec := WorkspaceSpec{WorktreeRoot: t.TempDir(), EgressMode: mode}
		if _, err := WrapExecCommand(t.Context(), spec, []string{"/bin/true"}); !errors.Is(err, ErrLandlockAsRoot) {
			t.Errorf("%s: WrapExecCommand error = %v, want ErrLandlockAsRoot", mode, err)
		}
	}

	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run", "^"+t.Name()+"$") //nolint:gosec // G204: this test binary
	cmd.Env = append(os.Environ(), landlockTestEnv+`={"read_only_paths":["/"],"min_abi":1}`, landlockOutsideEnv+"="+outside)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("launcher: %v: %s", err, out)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the refused command changed a file outside the workspace: %v, %v", info, err)
	}
}
