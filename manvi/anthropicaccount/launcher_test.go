package anthropicaccount

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const (
	mainKey = "sk-ant-test-main-0000"
	altKey  = "sk-ant-test-alt-1111"
)

// fakeKeychain is a map of service to key. reads records every secret read,
// so a test can prove a command never asked for one.
type fakeKeychain struct {
	items map[string]string
	reads []string
}

func (k *fakeKeychain) Read(service string) (string, error) {
	k.reads = append(k.reads, service)
	v, ok := k.items[service]
	if !ok {
		return "", ErrItemMissing
	}
	return v + "\n", nil
}

func (k *fakeKeychain) Has(service string) (bool, error) {
	_, ok := k.items[service]
	return ok, nil
}

type launch struct {
	path string
	argv []string
	env  []string
}

type harness struct {
	home     string
	keychain *fakeKeychain
	env      map[string]string
	launched *launch
	stdout   bytes.Buffer
	stderr   bytes.Buffer
	// failStdout replaces stdout with a writer that always errors.
	failStdout bool
	// fdPayloads records what credentialFD was asked to carry; fdFail makes it fail.
	fdPayloads []string
	fdFail     bool
	// version is what the version subcommand reports.
	version string
}

func newHarness(t *testing.T, registry string) *harness {
	t.Helper()
	home := t.TempDir()
	if registry != "" {
		write(t, filepath.Join(home, RegistryName), registry)
	}
	return &harness{
		home: home,
		keychain: &fakeKeychain{items: map[string]string{
			KeychainPrefix + "main": mainKey,
			KeychainPrefix + "alt":  altKey,
		}},
		env: map[string]string{},
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) run(cwd string, args ...string) int {
	h.stdout.Reset()
	h.stderr.Reset()
	h.launched = nil
	environ := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + h.home,
		"ANTHROPIC_API_KEY=sk-ant-inherited",
		"ANTHROPIC_WORKSPACE_ID=wrkspc_inherited",
		"ANTHROPIC_AUTH_TOKEN=bearer-inherited",
		"ANTHROPIC_API_KEY_FALLBACK=sk-ant-inherited-fallback",
		"ANTHROPIC_WORKSPACE_ID_FALLBACK=wrkspc_inherited_fallback",
		"ANTHROPIC_BASE_URL=https://example.invalid",
	}
	if cwd == "" {
		cwd = h.home
	}
	var stdout io.Writer = &h.stdout
	if h.failStdout {
		stdout = brokenWriter{}
	}
	return RunCLI(args, CLIDeps{
		Program:  "anthropic-account",
		Version:  h.version,
		Home:     h.home,
		Cwd:      cwd,
		Getenv:   func(k string) string { return h.env[k] },
		Environ:  environ,
		Keychain: h.keychain,
		LookPath: func(name string) (string, error) { return "/bin/" + name, nil },
		Execve: func(path string, argv, env []string) error {
			h.launched = &launch{path: path, argv: argv, env: env}
			return nil
		},
		CredentialFD: func(payload []byte) (int, error) {
			if h.fdFail {
				return 0, errors.New("no pipe")
			}
			h.fdPayloads = append(h.fdPayloads, string(payload))
			return 7, nil
		},
		Stdout: stdout,
		Stderr: &h.stderr,
	})
}

// brokenWriter is a stdout whose reader has gone away.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestStdoutWriteFailureIsAFailedRun: a command whose answer could not be
// written must not exit 0, or a host reading the pipe takes silence for a
// complete answer.
func TestStdoutWriteFailureIsAFailedRun(t *testing.T) {
	for _, args := range [][]string{{"list"}, {"which"}, {"doctor"}, {"help"}} {
		h := newHarness(t, "main\nalt\n")
		h.failStdout = true
		if code := h.run("", args...); code != 1 || !strings.Contains(h.stderr.String(), "broken pipe") {
			t.Errorf("%v: exit %d, stderr %q, want exit 1 naming the write failure", args, code, h.stderr.String())
		}
	}
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestParseRegistry(t *testing.T) {
	got, err := ParseRegistry([]byte("# accounts\n\nmain\n  alt   wrkspc_01Alt  \n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []Account{{Name: "main"}, {Name: "alt", Workspace: "wrkspc_01Alt"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, bad := range []string{
		"main\nmain\n",          // listed twice
		"main wrkspc_1 extra\n", // too many fields
		"ma/in\n",               // name outside the alphabet
		"main wrkspc$01\n",      // workspace outside the alphabet
		"main " + strings.Repeat("w", 200) + "\n", // workspace over the bound
	} {
		if _, err := ParseRegistry([]byte(bad)); err == nil {
			t.Errorf("ParseRegistry(%q) accepted", bad)
		}
	}
	var many strings.Builder
	for i := 0; i <= MaxAccounts; i++ {
		many.WriteString("a" + strings.Repeat("x", i) + "\n")
	}
	if _, err := ParseRegistry([]byte(many.String())); err == nil {
		t.Error("accepted more than MaxAccounts accounts")
	}
}

func TestNoRegistryRefusesWithMigrationSteps(t *testing.T) {
	h := newHarness(t, "")
	if code := h.run("", "exec", "--", "manvi"); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if h.launched != nil {
		t.Fatal("launched without a registry")
	}
	msg := h.stderr.String()
	for _, want := range []string{"no account registry", "security add-generic-password", KeychainPrefix + "<name>", RegistryName} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal lacks %q:\n%s", want, msg)
		}
	}
	if len(h.keychain.reads) != 0 {
		t.Fatalf("read the Keychain before finding a registry: %v", h.keychain.reads)
	}
}

func TestEmptyRegistryIsRefused(t *testing.T) {
	h := newHarness(t, "# nothing yet\n")
	if code := h.run("", "exec", "--", "manvi"); code != 1 || h.launched != nil {
		t.Fatalf("exit %d, launched %v", code, h.launched != nil)
	}
	if !strings.Contains(h.stderr.String(), "lists no accounts") {
		t.Fatalf("stderr: %s", h.stderr.String())
	}
}

func TestSelectionOrder(t *testing.T) {
	h := newHarness(t, "main\nalt wrkspc_01Alt\n")
	repo := filepath.Join(h.home, "Code", "proj")
	sub := filepath.Join(repo, "pkg", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	which := func(args ...string) WhichReport {
		t.Helper()
		if code := h.run(sub, append([]string{"which", "--json"}, args...)...); code != 0 {
			t.Fatalf("which exit %d: %s", code, h.stderr.String())
		}
		var r WhichReport
		if err := json.Unmarshal(h.stdout.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	if r := which(); r.Account != "main" || r.Source != "default" || r.Fallback == nil || r.Fallback.Name != "alt" {
		t.Fatalf("default: %+v", r)
	}
	write(t, filepath.Join(repo, MarkerName), "alt\n")
	if r := which(); r.Account != "alt" || r.Source != filepath.Join(repo, MarkerName) || r.Workspace != "wrkspc_01Alt" || r.Fallback.Name != "main" {
		t.Fatalf("marker: %+v", r)
	}
	h.env["ANTHROPIC_ACCOUNT"] = "main"
	if r := which(); r.Account != "main" || r.Source != "ANTHROPIC_ACCOUNT" {
		t.Fatalf("env over marker: %+v", r)
	}
	if r := which("--account", "alt"); r.Account != "alt" || r.Source != "--account" {
		t.Fatalf("flag over env: %+v", r)
	}
	if len(h.keychain.reads) != 0 {
		t.Fatalf("which read secrets: %v", h.keychain.reads)
	}
}

func TestMarkerInHomeIsIgnored(t *testing.T) {
	h := newHarness(t, "main\nalt\n")
	write(t, filepath.Join(h.home, MarkerName), "alt\n")
	dir := filepath.Join(h.home, "Code")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code := h.run(dir, "which", "--json"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), `"account":"main"`) {
		t.Fatalf("a marker in home pinned the account: %s", h.stdout.String())
	}
}

func TestRepoFlagChoosesWhereToLookForTheMarker(t *testing.T) {
	h := newHarness(t, "main\nalt\n")
	repo := filepath.Join(h.home, "proj")
	write(t, filepath.Join(repo, MarkerName), "alt")
	if code := h.run(h.home, "which", "--repo", repo, "--json"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), `"account":"alt"`) {
		t.Fatalf("--repo marker ignored: %s", h.stdout.String())
	}
}

func TestBadSelectorsAreRefusedNotSkipped(t *testing.T) {
	h := newHarness(t, "main\nalt\n")
	repo := filepath.Join(h.home, "proj")
	write(t, filepath.Join(repo, MarkerName), "  \n")
	if code := h.run(repo, "exec", "--", "manvi"); code != 1 || !strings.Contains(h.stderr.String(), "is empty") {
		t.Fatalf("empty marker: exit %d, %s", code, h.stderr.String())
	}
	write(t, filepath.Join(repo, MarkerName), "nobody\n")
	if code := h.run(repo, "exec", "--", "manvi"); code != 1 || !strings.Contains(h.stderr.String(), `"nobody"`) {
		t.Fatalf("unknown marker: exit %d, %s", code, h.stderr.String())
	}
	if code := h.run(h.home, "exec", "--account", "../x", "--", "manvi"); code != 1 {
		t.Fatalf("bad flag name: exit %d", code)
	}
	if h.launched != nil {
		t.Fatal("launched after a refusal")
	}
}

func TestExecReplacesInheritedCredentials(t *testing.T) {
	h := newHarness(t, "main\nalt wrkspc_01Alt\n")
	if code := h.run("", "exec", "--", "manvi", "run", "--json"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	l := h.launched
	if l == nil || l.path != "/bin/manvi" || strings.Join(l.argv, " ") != "manvi run --json" {
		t.Fatalf("launch: %+v", l)
	}
	env := envMap(l.env)
	if env["ANTHROPIC_API_KEY"] != mainKey {
		t.Errorf("key: got %q", env["ANTHROPIC_API_KEY"])
	}
	if _, ok := env["ANTHROPIC_WORKSPACE_ID"]; ok {
		t.Errorf("main lists no workspace, but the child got %q", env["ANTHROPIC_WORKSPACE_ID"])
	}
	if _, ok := env["ANTHROPIC_AUTH_TOKEN"]; ok {
		t.Error("inherited ANTHROPIC_AUTH_TOKEN survived")
	}
	if env[credentials.AnthropicFallbackKeyEnv] != altKey || env[credentials.AnthropicFallbackWorkspaceEnv] != "wrkspc_01Alt" {
		t.Errorf("fallback: key %q workspace %q", env[credentials.AnthropicFallbackKeyEnv], env[credentials.AnthropicFallbackWorkspaceEnv])
	}
	if _, ok := env["ANTHROPIC_BASE_URL"]; ok {
		t.Error("an inherited ANTHROPIC_BASE_URL reached the child without --keep-base-url")
	}
	if env["PATH"] != "/usr/bin:/bin" {
		t.Error("unrelated variables were not passed through")
	}
	for _, kv := range l.env {
		if strings.Contains(kv, "inherited") {
			t.Errorf("inherited credential survived: %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	counts := map[string]int{}
	for _, kv := range l.env {
		k, _, _ := strings.Cut(kv, "=")
		counts[k]++
	}
	for k, n := range counts {
		if n > 1 {
			t.Errorf("%s set %d times", k, n)
		}
	}
	if out := h.stdout.String() + h.stderr.String(); strings.Contains(out, mainKey) || strings.Contains(out, altKey) {
		t.Fatal("a key was printed")
	}
}

// With --credential-fd the key travels on a descriptor: it is in the payload,
// and nowhere in the environment the child is exec'd with.
func TestExecCredentialFDKeepsTheKeyOutOfTheEnvironment(t *testing.T) {
	h := newHarness(t, "main wrkspc_01Main\nalt\n")
	h.fdPayloads = nil
	if code := h.run("", "exec", "--no-fallback", "--credential-fd", "--", "manvi", "serve"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	l := h.launched
	if l == nil || strings.Join(l.argv, " ") != "manvi serve" {
		t.Fatalf("launch: %+v", l)
	}
	if len(h.fdPayloads) != 1 || h.fdPayloads[0] != "{\"ANTHROPIC_API_KEY\":\""+mainKey+"\"}" {
		t.Fatalf("payload = %q, want exactly {ANTHROPIC_API_KEY: chosen key}", h.fdPayloads)
	}
	env := envMap(l.env)
	if _, ok := env["ANTHROPIC_API_KEY"]; ok {
		t.Error("ANTHROPIC_API_KEY is in the child's environment in --credential-fd mode")
	}
	if env[credentials.CredentialFDEnv] != "7" {
		t.Errorf("%s = %q, want the descriptor number", credentials.CredentialFDEnv, env[credentials.CredentialFDEnv])
	}
	if env["ANTHROPIC_WORKSPACE_ID"] != "wrkspc_01Main" {
		t.Errorf("workspace = %q, want the chosen account's (not a secret, so it stays in the environment)", env["ANTHROPIC_WORKSPACE_ID"])
	}
	for _, name := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", credentials.AnthropicFallbackKeyEnv, credentials.AnthropicFallbackWorkspaceEnv} {
		if _, ok := env[name]; ok {
			t.Errorf("inherited %s survived", name)
		}
	}
	for _, kv := range l.env {
		if strings.Contains(kv, mainKey) || strings.Contains(kv, "inherited") {
			t.Errorf("a key reached the environment: %s", strings.SplitN(kv, "=", 2)[0])
		}
	}
	if out := h.stdout.String() + h.stderr.String(); strings.Contains(out, mainKey) {
		t.Fatal("the key was printed")
	}
}

// An inherited MANVI_CREDENTIAL_FD would name a descriptor nobody here made.
func TestExecDropsAnInheritedCredentialFDVariable(t *testing.T) {
	names, err := AnthropicEnvNames()
	if err != nil {
		t.Fatal(err)
	}
	env := ChildEnv([]string{"PATH=/bin", credentials.CredentialFDEnv + "=9"}, names, Account{Name: "main"}, mainKey, nil, "")
	if _, ok := envMap(env)[credentials.CredentialFDEnv]; ok {
		t.Error("an inherited credential fd variable reached the child")
	}
}

func TestExecCredentialFDRefusals(t *testing.T) {
	h := newHarness(t, "main\nalt wrkspc_01Alt\n")
	// A fallback key has no place in credential fd v1.
	if code := h.run("", "exec", "--credential-fd", "--", "manvi"); code != 2 || h.launched != nil {
		t.Errorf("without --no-fallback: exit %d, launched %+v; want a usage refusal and no launch", code, h.launched)
	}
	// A pipe that cannot be made is a failed launch, never a fall back to the environment.
	h.fdFail = true
	if code := h.run("", "exec", "--no-fallback", "--credential-fd", "--", "manvi"); code != 1 || h.launched != nil {
		t.Errorf("pipe failure: exit %d, launched %+v; want exit 1 and no launch", code, h.launched)
	}
	if out := h.stderr.String(); strings.Contains(out, mainKey) || !strings.Contains(out, "credential fd") {
		t.Errorf("stderr = %q", out)
	}
}

func TestExecChosenWorkspaceAndNoFallback(t *testing.T) {
	h := newHarness(t, "main\nalt wrkspc_01Alt\n")
	if code := h.run("", "exec", "--account", "alt", "--no-fallback", "--", "vani", "draft"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	env := envMap(h.launched.env)
	if env["ANTHROPIC_API_KEY"] != altKey || env["ANTHROPIC_WORKSPACE_ID"] != "wrkspc_01Alt" {
		t.Fatalf("alt: key %q workspace %q", env["ANTHROPIC_API_KEY"], env["ANTHROPIC_WORKSPACE_ID"])
	}
	if _, ok := env[credentials.AnthropicFallbackKeyEnv]; ok {
		t.Fatal("--no-fallback still handed over a fallback key")
	}
	if strings.Join(h.keychain.reads, ",") != KeychainPrefix+"alt" {
		t.Fatalf("reads: %v", h.keychain.reads)
	}
}

func TestSingleAccountHasNoFallback(t *testing.T) {
	h := newHarness(t, "main\n")
	if code := h.run("", "exec", "--", "manvi"); code != 0 {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	if _, ok := envMap(h.launched.env)[credentials.AnthropicFallbackKeyEnv]; ok {
		t.Fatal("one account produced a fallback")
	}
}

func TestMissingPrimaryKeyRefuses(t *testing.T) {
	h := newHarness(t, "main\nalt\n")
	delete(h.keychain.items, KeychainPrefix+"main")
	if code := h.run("", "exec", "--", "manvi"); code != 1 || h.launched != nil {
		t.Fatalf("exit %d, launched %v", code, h.launched != nil)
	}
	if !strings.Contains(h.stderr.String(), "security add-generic-password") {
		t.Fatalf("no remedy in: %s", h.stderr.String())
	}
}

func TestMissingFallbackKeyWarnsAndRuns(t *testing.T) {
	h := newHarness(t, "main\nalt wrkspc_01Alt\n")
	delete(h.keychain.items, KeychainPrefix+"alt")
	if code := h.run("", "exec", "--", "manvi"); code != 0 || h.launched == nil {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
	env := envMap(h.launched.env)
	if _, ok := env[credentials.AnthropicFallbackKeyEnv]; ok {
		t.Fatal("fallback key set without one")
	}
	if _, ok := env[credentials.AnthropicFallbackWorkspaceEnv]; ok {
		t.Fatal("fallback workspace set without a fallback key")
	}
	if !strings.Contains(h.stderr.String(), "warning: no fallback key") {
		t.Fatalf("no warning: %s", h.stderr.String())
	}
}

func TestMalformedKeyIsRefused(t *testing.T) {
	h := newHarness(t, "main\n")
	h.keychain.items[KeychainPrefix+"main"] = "sk-ant-one\nsk-ant-two"
	if code := h.run("", "exec", "--", "manvi"); code != 1 || h.launched != nil {
		t.Fatalf("exit %d", code)
	}
	if strings.Contains(h.stderr.String(), "sk-ant-one") {
		t.Fatal("the refusal printed the item's contents")
	}
}

func TestExecNeedsACommand(t *testing.T) {
	h := newHarness(t, "main\n")
	if code := h.run("", "exec", "--"); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if len(h.keychain.reads) != 0 {
		t.Fatal("read a key with nothing to launch")
	}
}

func TestExecReportsALaunchFailure(t *testing.T) {
	h := newHarness(t, "main\n")
	code := RunCLI([]string{"exec", "--", "manvi"}, CLIDeps{
		Program: "anthropic-account",
		Home:    h.home, Cwd: h.home,
		Getenv:   func(string) string { return "" },
		Keychain: h.keychain,
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Execve:   func(string, []string, []string) error { t.Fatal("execve after a failed lookup"); return nil },
		Stdout:   &h.stdout, Stderr: &h.stderr,
	})
	if code != 1 || !strings.Contains(h.stderr.String(), "exec manvi") {
		t.Fatalf("exit %d: %s", code, h.stderr.String())
	}
}

func TestDoctor(t *testing.T) {
	h := newHarness(t, "main\nalt\n")
	if code := h.run("", "doctor"); code != 0 {
		t.Fatalf("exit %d: %s%s", code, h.stdout.String(), h.stderr.String())
	}
	delete(h.keychain.items, KeychainPrefix+"alt")
	if code := h.run("", "doctor"); code != 1 || !strings.Contains(h.stdout.String(), "FAIL  alt") {
		t.Fatalf("exit %d: %s", code, h.stdout.String())
	}
	if len(h.keychain.reads) != 0 {
		t.Fatalf("doctor read secrets: %v", h.keychain.reads)
	}
}

func TestList(t *testing.T) {
	h := newHarness(t, "main\nalt wrkspc_01Alt\n")
	if code := h.run("", "list", "--json"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got []Account
	if err := json.Unmarshal(h.stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Workspace != "wrkspc_01Alt" {
		t.Fatalf("got %+v", got)
	}
}

// TestStripSetCoversTheCatalogue pins the launcher to Manvi's credential
// catalogue: every variable that carries or scopes an Anthropic key is one the
// launcher clears, so nothing inherited can ride along with the chosen key.
func TestStripSetCoversTheCatalogue(t *testing.T) {
	names, err := AnthropicEnvNames()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for k := range names.Strip {
		got = append(got, k)
	}
	sort.Strings(got)
	for _, want := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
		credentials.AnthropicWorkspaceEnv,
		credentials.AnthropicFallbackKeyEnv, credentials.AnthropicFallbackWorkspaceEnv,
	} {
		if !names.Strip[want] {
			t.Errorf("strip set %v lacks %s", got, want)
		}
	}
	if names.Key != "ANTHROPIC_API_KEY" {
		t.Errorf("key variable %q", names.Key)
	}
}

func TestExecBaseEnvPreservesNonAnthropicProviderCredentials(t *testing.T) {
	inherited := map[string]string{
		"GEMINI_API_KEY":             "gem-test-key",
		"GOOGLE_API_KEY":             "goog-test-key",
		"XAI_API_KEY":                "xai-test-key",
		"GROK_API_KEY":               "grok-test-key",
		"LOCAL_API_KEY":              "local-test-key",
		"OPENAI_API_KEY":             "openai-test-key",
		"ANTHROPIC_API_KEY":          "sk-ant-should-not-pass",
		"ANTHROPIC_WORKSPACE_ID":     "wrkspc_should_not_pass",
		"ANTHROPIC_AUTH_TOKEN":       "tok-should-not-pass",
		"ANTHROPIC_API_KEY_FALLBACK": "sk-ant-fb-should-not-pass",
	}
	base := []string{
		"PATH=/usr/bin:/bin",
		"MANVI_LLM_PROVIDER_DEFAULT=anthropic",
		"ANTHROPIC_BASE_URL=https://gateway.invalid",
	}
	combined := ExecBaseEnv(base, func(k string) (string, bool) {
		v, ok := inherited[k]
		return v, ok
	})
	names, err := AnthropicEnvNames()
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(ChildEnv(combined, names, Account{Name: "main", Workspace: "wrkspc_01Main"}, mainKey, nil, ""))
	for _, want := range []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "XAI_API_KEY", "GROK_API_KEY", "LOCAL_API_KEY", "OPENAI_API_KEY"} {
		if env[want] != inherited[want] {
			t.Errorf("%s = %q, want %q", want, env[want], inherited[want])
		}
	}
	if env["MANVI_LLM_PROVIDER_DEFAULT"] != "anthropic" {
		t.Errorf("MANVI_LLM_PROVIDER_DEFAULT = %q, want anthropic", env["MANVI_LLM_PROVIDER_DEFAULT"])
	}
	if env["ANTHROPIC_API_KEY"] != mainKey || env["ANTHROPIC_WORKSPACE_ID"] != "wrkspc_01Main" {
		t.Errorf("anthropic vars not replaced: key=%q ws=%q", env["ANTHROPIC_API_KEY"], env["ANTHROPIC_WORKSPACE_ID"])
	}
	for _, gone := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY_FALLBACK", "ANTHROPIC_BASE_URL"} {
		if _, ok := env[gone]; ok {
			t.Errorf("%s survived into child env", gone)
		}
	}
}

func TestNonAnthropicAllowlistCoversCatalogue(t *testing.T) {
	have := map[string]bool{}
	for _, k := range NonAnthropicProviderEnvAllowlist {
		have[k] = true
	}
	for _, req := range credentials.DefaultRequirements() {
		if req.Provider == "anthropic" || req.Provider == credentials.AnthropicFallback {
			continue
		}
		for _, list := range [][]string{req.EnvVars, req.Related} {
			for _, name := range list {
				if !have[name] {
					t.Errorf("NonAnthropicProviderEnvAllowlist lacks %s (provider %s)", name, req.Provider)
				}
			}
		}
	}
}

func TestVersionSubcommand(t *testing.T) {
	h := newHarness(t, "")
	h.version = "v1.2.3"
	for _, arg := range []string{"version", "--version"} {
		if code := h.run("", arg); code != 0 {
			t.Fatalf("%s exited %d, stderr=%q", arg, code, h.stderr.String())
		}
		if got := strings.TrimSpace(h.stdout.String()); got != "anthropic-account v1.2.3" {
			t.Errorf("%s stdout = %q, want %q", arg, got, "anthropic-account v1.2.3")
		}
		if len(h.keychain.reads) != 0 {
			t.Errorf("%s touched Keychain: %v", arg, h.keychain.reads)
		}
	}

	h.version = ""
	if code := h.run("", "version"); code != 0 {
		t.Fatalf("unstamped version exited %d, stderr=%q", code, h.stderr.String())
	}
	if got := strings.TrimSpace(h.stdout.String()); !strings.HasPrefix(got, "anthropic-account ") {
		t.Errorf("unstamped version stdout = %q, want prefix %q", got, "anthropic-account ")
	}

	if code := h.run("", "version", "extra"); code != 2 {
		t.Errorf("version extra exited %d, want 2", code)
	}

	h.failStdout = true
	if code := h.run("", "version"); code != 1 {
		t.Errorf("version with broken stdout exited %d, want 1", code)
	}
}
