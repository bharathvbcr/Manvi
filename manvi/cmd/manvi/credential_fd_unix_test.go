//go:build unix

package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const credentialFDMainEnv = "MANVI_TEST_CREDENTIAL_FD_MAIN" //nolint:gosec // G101: the name of a test environment variable, not a credential

// TestCredentialFDMainHelper is the body of the re-executed binary: the real
// main(), running `manvi version --json`. It does nothing in an ordinary run.
func TestCredentialFDMainHelper(t *testing.T) {
	if os.Getenv(credentialFDMainEnv) == "" {
		t.Skip("helper for TestMainClaimsTheCredentialFD")
	}
	os.Args = []string{"manvi", "version", "--json"}
	main()
}

// main claims the credential fd before anything else: a good payload lets the
// command run, a bad one is fail closed — non-zero, a message on stderr, the
// command's answer never printed, and the payload nowhere in either stream.
func TestMainClaimsTheCredentialFD(t *testing.T) {
	const secret = "sk-ant-main-fd-secret-0123456789" //nolint:gosec // G101: a fake key; the test asserts it never reaches either output stream
	cases := []struct {
		name, payload, fdEnv string
		wantExit             bool
	}{
		{"valid payload", "{\"ANTHROPIC_API_KEY\":\"" + secret + "\"}", "3", true},
		{"fd unset", "{\"ANTHROPIC_API_KEY\":\"" + secret + "\"}", "", true},
		{"bad json", "ANTHROPIC_API_KEY=" + secret, "3", false},
		{"unknown name", "{\"OPENAI_API_KEY\":\"" + secret + "\"}", "3", false},
		{"bad number", "{\"ANTHROPIC_API_KEY\":\"" + secret + "\"}", "three", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.WriteString(tc.payload); err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
			// #nosec G204,G702 -- re-executes this test binary with a literal -test.run.
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCredentialFDMainHelper$")
			cmd.Env = append(os.Environ(), credentialFDMainEnv+"=1")
			if tc.fdEnv != "" {
				cmd.Env = append(cmd.Env, credentials.CredentialFDEnv+"="+tc.fdEnv)
			}
			cmd.ExtraFiles = []*os.File{r} // descriptor 3 in the child
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			_ = r.Close()
			if got := err == nil; got != tc.wantExit {
				t.Fatalf("success = %v, want %v\nstdout: %s\nstderr: %s", got, tc.wantExit, stdout.String(), stderr.String())
			}
			if out := stdout.String() + stderr.String(); strings.Contains(out, secret) {
				t.Errorf("the payload reached the output:\n%s", out)
			}
			if !tc.wantExit {
				if stdout.Len() != 0 || !strings.Contains(stderr.String(), "credential fd") {
					t.Errorf("a refused claim must print nothing on stdout and say why on stderr; stdout %q stderr %q", stdout.String(), stderr.String())
				}
			} else if !strings.Contains(stdout.String(), "accepts_credential_fd") {
				t.Errorf("version --json did not advertise accepts_credential_fd:\n%s", stdout.String())
			}
		})
	}
}
