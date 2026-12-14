//go:build unix

package anthropicaccount

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const realExecEnv = "ANTHROPIC_ACCOUNT_TEST_REAL_EXEC"

// TestExecCredentialFDRealExecHelper is the body of the re-executed binary: the
// real run() with the real pipe and the real syscall.Exec, over a fake Keychain.
func TestExecCredentialFDRealExecHelper(t *testing.T) {
	home := os.Getenv(realExecEnv)
	if home == "" {
		t.Skip("helper for TestExecCredentialFDDeliversTheKeyOnTheDescriptorAcrossARealExec")
	}
	script := os.Getenv(realExecEnv + "_SCRIPT")
	os.Exit(RunCLI([]string{"exec", "--no-fallback", "--credential-fd", "--repo", home, "--", script}, CLIDeps{
		Program:      "anthropic-account",
		Home:         home,
		Cwd:          home,
		Getenv:       os.Getenv,
		Environ:      ExecBaseEnv(childenv.Inherit(), os.LookupEnv),
		Keychain:     &fakeKeychain{items: map[string]string{KeychainPrefix + "main": mainKey}},
		LookPath:     exec.LookPath,
		Execve:       syscall.Exec,
		CredentialFD: InheritablePipe,
		Stdout:       os.Stdout,
		Stderr:       os.Stderr,
	}))
}

// Over a real exec the program receives the key on the descriptor named by
// MANVI_CREDENTIAL_FD, reads it to EOF, and finds it nowhere in its environment.
func TestExecCredentialFDDeliversTheKeyOnTheDescriptorAcrossARealExec(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, RegistryName), "main wrkspc_01Main\n")
	script := filepath.Join(home, "probe.sh")
	write(t, script, "#!/bin/sh\necho '--- env'\nenv\necho '--- fd'\neval \"cat <&$MANVI_CREDENTIAL_FD\"\necho\n")
	if err := os.Chmod(script, 0o755); err != nil { //nolint:gosec // G302: the fake keychain program must be executable; it is written under t.TempDir()
		t.Fatal(err)
	}
	// #nosec G204,G702 -- re-executes this test binary with a literal -test.run.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestExecCredentialFDRealExecHelper$")
	cmd.Env = append(os.Environ(), realExecEnv+"="+home, realExecEnv+"_SCRIPT="+script,
		"ANTHROPIC_API_KEY=sk-ant-inherited-parent", "MANVI_CREDENTIAL_FD=99")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v\nstdout: %s\nstderr: %s", err, out.String(), errb.String())
	}
	envPart, fdPart, ok := strings.Cut(out.String(), "--- fd\n")
	if !ok {
		t.Fatalf("probe output has no fd section:\n%s", out.String())
	}
	if strings.Contains(envPart, mainKey) || strings.Contains(envPart, "ANTHROPIC_API_KEY") || strings.Contains(envPart, "sk-ant-inherited-parent") {
		t.Errorf("a key or its variable is in the program's environment:\n%s", envPart)
	}
	if strings.Contains(envPart, "MANVI_CREDENTIAL_FD=99") || !strings.Contains(envPart, "MANVI_CREDENTIAL_FD=") {
		t.Errorf("MANVI_CREDENTIAL_FD should name the new descriptor, not the inherited one:\n%s", envPart)
	}
	if !strings.Contains(envPart, "ANTHROPIC_WORKSPACE_ID=wrkspc_01Main") {
		t.Errorf("the workspace id (not secret) should stay in the environment:\n%s", envPart)
	}
	if got, want := strings.TrimSpace(fdPart), `{"ANTHROPIC_API_KEY":"`+mainKey+`"}`; got != want {
		t.Errorf("descriptor carried %q, want %q", got, want)
	}
}
