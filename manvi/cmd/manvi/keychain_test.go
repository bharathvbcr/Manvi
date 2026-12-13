package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// fakeItems is a Keychain of service to key. reads records every secret read
// and checks every presence check, so a test can say no secret was read.
type fakeItems struct {
	items         map[string]string
	reads, checks []string
}

func (f *fakeItems) read(service string) (string, error) {
	f.reads = append(f.reads, service)
	v, ok := f.items[service]
	if !ok {
		return "", anthropicaccount.ErrItemMissing
	}
	return v, nil
}

func (f *fakeItems) has(service string) (bool, error) {
	f.checks = append(f.checks, service)
	_, ok := f.items[service]
	return ok, nil
}

const (
	mainKeychainKey = "sk-ant-keychain-main-0123456789"
	altKeychainKey  = "sk-ant-keychain-alt-0123456789"
)

// withKeychain installs a fallback over a fake Keychain and a temporary home,
// as main would over the real ones, and removes it when the test ends. The
// environment has no Anthropic key. registry is ~/.anthropic-accounts, or ""
// for none.
func withKeychain(t *testing.T, registry string) (*keychainFallback, *fakeItems, map[string]string) {
	t.Helper()
	noAnthropicKey(t)
	t.Setenv(credentials.AnthropicWorkspaceEnv, "")
	home := t.TempDir()
	if registry != "" {
		if err := os.WriteFile(filepath.Join(home, anthropicaccount.RegistryName), []byte(registry), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cwd := filepath.Join(home, "repo")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &fakeItems{items: map[string]string{
		anthropicaccount.KeychainPrefix + "main": mainKeychainKey,
		anthropicaccount.KeychainPrefix + "alt":  altKeychainKey,
	}}
	env := map[string]string{}
	k := &keychainFallback{home: home, cwd: cwd, getenv: func(n string) string { return env[n] }, read: f.read, has: f.has}
	activeKeychain = k
	credentials.SetFallback(k)
	t.Cleanup(func() {
		activeKeychain = nil
		credentials.SetFallback(nil)
	})
	return k, f, env
}

func reveal(t *testing.T, s credentials.Secret) string {
	t.Helper()
	v, err := s.Reveal()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A shell with no key now runs on the key anthropic-account keeps, chosen as
// the launcher chooses it, read once; a key in the environment still wins and
// the Keychain is not touched.
func TestTheKeychainAnswersOnlyWhenTheEnvironmentHasNoKey(t *testing.T) {
	_, f, _ := withKeychain(t, "main\nalt\n")
	r := credentials.NewResolver()
	s, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if got := reveal(t, s); got != mainKeychainKey {
		t.Fatalf("resolved the wrong key")
	}
	if !strings.Contains(s.Source(), "Keychain anthropic-api-key-main") || !strings.Contains(s.Source(), "default") {
		t.Fatalf("source = %q", s.Source())
	}
	if _, err := credentials.NewResolver().Resolve("anthropic"); err != nil {
		t.Fatal(err)
	}
	if len(f.reads) != 1 {
		t.Fatalf("reads = %v, want one read for the process", f.reads)
	}
	// The second organisation, as exec hands the child its fallback key.
	fb, err := r.Resolve(credentials.AnthropicFallback)
	if err != nil || reveal(t, fb) != altKeychainKey {
		t.Fatalf("fallback key: err=%v", err)
	}

	f.reads = nil
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-from-the-environment-01234")
	s, err = credentials.NewResolver().Resolve("anthropic")
	if err != nil || s.Source() != "ANTHROPIC_API_KEY" {
		t.Fatalf("with a key in the environment: source=%q err=%v", s.Source(), err)
	}
	if len(f.reads) != 0 {
		t.Fatalf("read the Keychain although the environment had a key: %v", f.reads)
	}
}

// The account is the one exec would pick: a repository's marker wins over the
// default, and a name the registry does not list is refused, not skipped.
func TestTheKeychainFollowsTheLaunchersChoice(t *testing.T) {
	k, f, env := withKeychain(t, "main\nalt\n")
	if err := os.WriteFile(filepath.Join(k.cwd, anthropicaccount.MarkerName), []byte("alt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := credentials.NewResolver().Resolve("anthropic")
	if err != nil || reveal(t, s) != altKeychainKey {
		t.Fatalf("marker naming alt: err=%v", err)
	}

	k2, f2, env2 := withKeychain(t, "main\nalt\n")
	_ = k2
	env2["ANTHROPIC_ACCOUNT"] = "nope"
	_, err = credentials.NewResolver().Resolve("anthropic")
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("an unknown ANTHROPIC_ACCOUNT was not refused: %v", err)
	}
	if len(f2.reads) != 0 {
		t.Fatalf("read a secret for a refused choice: %v", f2.reads)
	}
	_, _ = f, env
}

// No registry, no fallback: the old unnamed item is never read, and the
// lookup is the plain "missing" it was.
func TestWithoutARegistryTheKeychainIsNotRead(t *testing.T) {
	_, f, _ := withKeychain(t, "")
	_, err := credentials.NewResolver().Resolve("anthropic")
	var missing *credentials.ErrMissing
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want missing", err)
	}
	if len(f.reads)+len(f.checks) != 0 {
		t.Fatalf("touched the Keychain with no registry: reads=%v checks=%v", f.reads, f.checks)
	}
}

// providers and doctor say where the key would come from by its presence and
// read no secret to say it.
func TestReportsNameTheKeychainAccountWithoutReadingTheKey(t *testing.T) {
	_, f, _ := withKeychain(t, "main\nalt\n")
	reg := newTestRegistry(t)
	var prov, doc bytes.Buffer
	if err := showProviders(t.Context(), &prov, reg); err != nil {
		t.Fatal(err)
	}
	if err := doctor(t.Context(), &doc, reg); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{"providers": prov.String(), "doctor": doc.String()} {
		if !strings.Contains(out, "Keychain anthropic-api-key-main (account main") {
			t.Errorf("%s does not name the Keychain account:\n%s", name, out)
		}
	}
	if len(f.reads) != 0 {
		t.Fatalf("a report read a secret: %v", f.reads)
	}
	if !slices.Contains(f.checks, anthropicaccount.KeychainPrefix+"main") {
		t.Fatalf("checks = %v, want the main item checked", f.checks)
	}
}

// ANTHROPIC_BASE_URL decides where the key is sent; the launcher clears an
// inherited one, and a Keychain key is not sent to one this environment set.
func TestAKeychainKeyIsNotSentToAnInheritedBaseURL(t *testing.T) {
	_, f, env := withKeychain(t, "main\n")
	env[anthropicBaseURLEnv] = "https://gateway.invalid"
	_, err := credentials.NewResolver().Resolve("anthropic")
	if err == nil || !strings.Contains(err.Error(), anthropicBaseURLEnv) {
		t.Fatalf("err = %v, want the base URL refusal", err)
	}
	if len(f.reads) != 0 {
		t.Fatalf("read the key although it would not be sent: %v", f.reads)
	}
	// Nothing is held, so the scrubber has nothing to watch and stays armed;
	// treating the refusal as a failed read withheld every line of output.
	s := credentials.NewScrubber()
	s.WatchAll(credentials.NewResolver())
	if got := s.Clean("a tool result"); got != "a tool result" {
		t.Fatalf("the scrubber withheld output after a refused Keychain key: %q", got)
	}
}

// The test suite keeps every binary it starts out of the real Keychain.
func TestTheSuiteKeepsChildBinariesOutOfTheKeychain(t *testing.T) {
	if os.Getenv(keychainOffEnv) != "off" {
		t.Fatalf("%s is %q in the test process; a child manvi would read this machine's Keychain", keychainOffEnv, os.Getenv(keychainOffEnv))
	}
	if newKeychainFallback() != nil {
		t.Fatal("newKeychainFallback built a fallback with the Keychain switched off")
	}
}

// The workspace is the chosen account's own line, never the environment's: an
// inherited workspace may be another organisation's, a 404 under this key.
func TestAKeychainKeyActsInItsOwnAccountsWorkspace(t *testing.T) {
	withKeychain(t, "main wrkspc_01Main\nalt wrkspc_01Alt\n")
	t.Setenv(credentials.AnthropicWorkspaceEnv, "wrkspc_inherited")
	if got := anthropicWorkspace("anthropic"); got != "wrkspc_01Main" {
		t.Fatalf("workspace = %q, want the registry's wrkspc_01Main", got)
	}
	if got := anthropicWorkspace(credentials.AnthropicFallback); got != "wrkspc_01Alt" {
		t.Fatalf("fallback workspace = %q, want wrkspc_01Alt", got)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-from-the-environment-01234")
	if got := anthropicWorkspace("anthropic"); got != "wrkspc_inherited" {
		t.Fatalf("with an environment key, workspace = %q, want the environment's", got)
	}
}

// Only main installs the fallback: run, which every test drives, does not, so
// the suite never reaches this machine's Keychain.
func TestRunDoesNotInstallTheKeychain(t *testing.T) {
	t.Chdir(t.TempDir())
	var out, notes bytes.Buffer
	_ = run(&out, &notes, []string{"providers"})
	if activeKeychain != nil {
		t.Fatal("run installed the Keychain fallback")
	}
	_ = context.Background()
}
