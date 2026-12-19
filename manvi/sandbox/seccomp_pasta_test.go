//go:build !windows

package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// seccompShimFilterPath returns the filter file the /bin/sh shim opens on fd 3,
// failing the test when argv does not carry the shim.
func seccompShimFilterPath(t *testing.T, argv []string) string {
	t.Helper()
	for i := 0; i+4 < len(argv); i++ {
		if argv[i] == seccompReopenShell && argv[i+1] == "-c" && argv[i+2] == seccompReopenScript && argv[i+3] == seccompReopenArgv0 {
			return argv[i+4]
		}
	}
	t.Fatalf("argv carries no seccomp shim: %q", argv)
	return ""
}

func writeStubScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { // #nosec G306 -- test stub executable
		t.Fatal(err)
	}
	return p
}

// A pasta that closes every inherited descriptor above stderr, as passt
// releases from 2025 on do, must not cost bwrap its seccomp filter: the stub
// bwrap reads the descriptor named by --seccomp and reports its size.
func TestAllowlistSeccompFilterReachesBwrapThroughAPastaThatClosesDescriptors(t *testing.T) {
	stubs := t.TempDir()
	pasta := writeStubScript(t, stubs, "pasta", `while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do shift; done
shift
exec 3<&- 4<&- 5<&- 6<&- 7<&- 8<&- 9<&-
exec "$@"`)
	bwrap := writeStubScript(t, stubs, "bwrap", `fd=
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--seccomp" ]; then fd=$2; break; fi
  shift
done
[ -n "$fd" ] || { echo "stub bwrap: no --seccomp" >&2; exit 90; }
n=$(eval "wc -c <&$fd") || exit 91
echo "SECCOMP_BYTES=$(echo $n | tr -d ' ')"`)
	saved := pastaLookup
	t.Cleanup(func() { pastaLookup = saved })
	pastaLookup = func() (string, error) { return pasta, nil }

	spec := WorkspaceSpec{WorktreeRoot: t.TempDir(), TmpDir: t.TempDir(), EgressMode: EgressAllowlist, ProxyPort: 18080}
	wc, err := WrapWithBwrapExec(spec, []string{"true"}, func() (string, error) { return bwrap, nil })
	if err != nil {
		t.Fatalf("WrapWithBwrapExec: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), wc.Argv[0], wc.Argv[1:]...) // #nosec G204 -- test stubs
	cmd.ExtraFiles = wc.ExtraFiles
	out, runErr := cmd.CombinedOutput()
	want, bErr := BuildDenyUnixSocketBPF(runtime.GOARCH)
	if bErr != nil {
		t.Fatalf("BuildDenyUnixSocketBPF: %v", bErr)
	}
	if runErr != nil || !strings.Contains(string(out), "SECCOMP_BYTES="+strconv.Itoa(len(want))) {
		t.Fatalf("bwrap did not read the %d-byte filter through pasta: err=%v out=%q", len(want), runErr, out)
	}

	filterPath := seccompShimFilterPath(t, wc.Argv)
	if err := wc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(filterPath)); !os.IsNotExist(err) {
		t.Fatalf("Close left the seccomp filter dir behind: %v", err)
	}
}

// A filter file inside a directory the sandbox mounts writable could be
// replaced by a sandboxed process before bwrap reads it, so the launch refuses.
func TestAllowlistSeccompFilterRefusesATempDirInsideTheSandbox(t *testing.T) {
	saved := pastaLookup
	t.Cleanup(func() { pastaLookup = saved })
	pastaLookup = func() (string, error) { return PastaPath, nil }

	tmp := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(tmp, "nested"))
	if err := os.Mkdir(filepath.Join(tmp, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	spec := WorkspaceSpec{WorktreeRoot: t.TempDir(), TmpDir: tmp, EgressMode: EgressAllowlist, ProxyPort: 18080}
	wc, err := WrapWithBwrapExec(spec, []string{"true"}, func() (string, error) { return BwrapPath, nil })
	if err == nil {
		_ = wc.Close()
		t.Fatal("WrapWithBwrapExec put the seccomp filter inside the sandbox's writable TmpDir")
	}
	if !strings.Contains(err.Error(), "inside the sandbox's writable") {
		t.Fatalf("unexpected error: %v", err)
	}
	entries, rErr := os.ReadDir(filepath.Join(tmp, "nested"))
	if rErr != nil || len(entries) != 0 {
		t.Fatalf("refused launch left files behind: %v %v", entries, rErr)
	}
}
