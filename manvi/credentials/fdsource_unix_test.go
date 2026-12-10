//go:build unix

package credentials_test

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const fdSecret = "sk-ant-fd-secret-0123456789" //nolint:gosec // G101: a fake key the tests deliver and check for leaks

// payloadFD returns a descriptor, not owned by any *os.File, whose content is
// payload and then EOF. ClaimFD closes it, as a host's inherited one would be.
func payloadFD(t *testing.T, payload string) int {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() { // larger than the pipe buffer must not block the test
		_, _ = w.WriteString(payload)
		_ = w.Close()
	}()
	fd, err := syscall.Dup(int(r.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	t.Cleanup(func() { _ = syscall.Close(fd) }) // harmless EBADF when ClaimFD closed it
	return fd
}

func claimWith(t *testing.T, value string) error {
	t.Helper()
	credentials.ResetFDSourceForTest()
	t.Cleanup(credentials.ResetFDSourceForTest)
	t.Setenv(credentials.CredentialFDEnv, value)
	return credentials.ClaimFD()
}

func TestClaimFDSuppliesTheKeyWithoutTouchingTheEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-must-lose")
	fd := payloadFD(t, "{\"ANTHROPIC_API_KEY\":\""+fdSecret+"\"}")
	if err := claimWith(t, strconv.Itoa(fd)); err != nil {
		t.Fatalf("ClaimFD: %v", err)
	}
	if v, set := os.LookupEnv(credentials.CredentialFDEnv); set {
		t.Errorf("%s still set to %q", credentials.CredentialFDEnv, v)
	}
	for _, kv := range os.Environ() {
		if strings.Contains(kv, fdSecret) {
			t.Fatalf("the key is in this process's environment under %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	if err := syscall.Close(fd); err == nil {
		t.Error("the descriptor was still open after ClaimFD")
	}
	secret, err := credentials.NewResolver().Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	got, err := secret.Reveal()
	if err != nil || got != fdSecret {
		t.Errorf("Resolve returned %q, %v; want the fd's key over the environment's", got, err)
	}
	if secret.Source() != "credential fd" {
		t.Errorf("source = %q", secret.Source())
	}
	if !credentials.FDHolds("anthropic") {
		t.Error("FDHolds(anthropic) = false")
	}
}

func TestClaimFDAcceptsManviLabsToken(t *testing.T) {
	const labsTok = "waylode-labs-fd-token-9876543210"
	fd := payloadFD(t, `{"MANVI_LABS_TOKEN":"`+labsTok+`"}`)
	if err := claimWith(t, strconv.Itoa(fd)); err != nil {
		t.Fatalf("ClaimFD(MANVI_LABS_TOKEN): %v", err)
	}
	for _, kv := range os.Environ() {
		if strings.Contains(kv, labsTok) {
			t.Fatalf("MANVI_LABS_TOKEN leaked into environment: %s", kv)
		}
	}
	secret, err := credentials.NewResolver().Resolve("labs")
	if err != nil {
		t.Fatalf("Resolve(labs): %v", err)
	}
	got, err := secret.Reveal()
	if err != nil || got != labsTok {
		t.Fatalf("Resolve(labs) = %q, %v; want %q", got, err, labsTok)
	}
	if !credentials.FDHolds("labs") {
		t.Fatal("FDHolds(labs) = false")
	}
}

func TestClaimFDNeverReachesAChild(t *testing.T) {
	fd := payloadFD(t, "{\"ANTHROPIC_API_KEY\":\""+fdSecret+"\"}")
	if err := claimWith(t, strconv.Itoa(fd)); err != nil {
		t.Fatalf("ClaimFD: %v", err)
	}
	for name, env := range map[string][]string{
		"inherited environment": nil, // os/exec reads nil as os.Environ()
		"childenv.Inherit":      childenv.Inherit(),
	} {
		cmd := exec.CommandContext(t.Context(), "/usr/bin/env")
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(string(out), fdSecret) || strings.Contains(string(out), credentials.CredentialFDEnv) {
			t.Errorf("%s: the child can see the credential or its descriptor variable", name)
		}
	}
}

func TestClaimFDUnsetChangesNothing(t *testing.T) {
	credentials.ResetFDSourceForTest()
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-key")
	if err := credentials.ClaimFD(); err != nil {
		t.Fatalf("ClaimFD with %s unset: %v", credentials.CredentialFDEnv, err)
	}
	if credentials.FDHolds("anthropic") {
		t.Fatal("a credential appeared from nowhere")
	}
	secret, err := credentials.NewResolver().Resolve("anthropic")
	if err != nil {
		t.Fatal(err)
	}
	got, err := secret.Reveal()
	if err != nil {
		t.Fatalf("the resolved environment key would not open: %v", err)
	}
	if got != "sk-ant-env-key" || secret.Source() != "ANTHROPIC_API_KEY" {
		t.Errorf("resolved %q from %q, want the environment's key", got, secret.Source())
	}
}

func TestClaimFDFailsClosedWithoutEchoingThePayload(t *testing.T) {
	big := "{\"ANTHROPIC_API_KEY\":\"" + fdSecret + strings.Repeat("x", credentials.MaxCredentialFDPayload) + "\"}"
	cases := map[string]string{
		"not json":               "ANTHROPIC_API_KEY=" + fdSecret,
		"json array":             "[\"" + fdSecret + "\"]",
		"json string":            "\"" + fdSecret + "\"",
		"null":                   "null",
		"non-string value":       "{\"ANTHROPIC_API_KEY\":12345}",
		"truncated":              "{\"ANTHROPIC_API_KEY\":\"" + fdSecret,
		"trailing data":          "{\"ANTHROPIC_API_KEY\":\"" + fdSecret + "\"} {}",
		"unknown name":           "{\"OPENAI_API_KEY\":\"" + fdSecret + "\"}",
		"secret as a name":       "{\"" + fdSecret + "\":\"x\"}",
		"known name and unknown": "{\"ANTHROPIC_API_KEY\":\"" + fdSecret + "\",\"NOPE\":\"y\"}",
		"empty value":            "{\"ANTHROPIC_API_KEY\":\"  \"}",
		"empty object":           "{}",
		"empty payload":          "",
		"oversize":               big,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			err := claimWith(t, strconv.Itoa(payloadFD(t, payload)))
			if err == nil {
				t.Fatal("ClaimFD accepted it")
			}
			if strings.Contains(err.Error(), fdSecret) {
				t.Errorf("the error echoes the payload: %v", err)
			}
			if _, set := os.LookupEnv(credentials.CredentialFDEnv); set {
				t.Errorf("%s left in the environment after a failed claim", credentials.CredentialFDEnv)
			}
			if credentials.FDHolds("anthropic") {
				t.Error("a rejected payload still supplied a credential")
			}
		})
	}
}

func TestClaimFDRejectsBadDescriptorNumbers(t *testing.T) {
	for _, v := range []string{"", "abc", "-1", "+5", " 5", "5 ", "0x10", "1.5", "0", "1", "2", "99999999999", "999999"} {
		err := claimWith(t, v)
		if err == nil {
			t.Errorf("%s=%q accepted", credentials.CredentialFDEnv, v)
			continue
		}
		if _, set := os.LookupEnv(credentials.CredentialFDEnv); set {
			t.Errorf("%q: variable left set", v)
		}
	}
}
