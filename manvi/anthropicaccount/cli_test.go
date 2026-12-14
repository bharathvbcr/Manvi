package anthropicaccount

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

const (
	testMainKey = "test-main-key-0000"
	testAltKey  = "test-alt-key-1111"
)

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

type fakeLaunch struct {
	path string
	argv []string
	env  []string
}

func newTestCLIDeps(t *testing.T, registry string) (CLIDeps, *fakeKeychain, *bytes.Buffer, *bytes.Buffer, **fakeLaunch, *[]string) {
	t.Helper()
	home := t.TempDir()
	if registry != "" {
		if err := os.WriteFile(filepath.Join(home, RegistryName), []byte(registry), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	kc := &fakeKeychain{items: map[string]string{
		KeychainPrefix + "main": testMainKey,
		KeychainPrefix + "alt":  testAltKey,
	}}
	var stdout, stderr bytes.Buffer
	var launched *fakeLaunch
	var fdPayloads []string
	d := CLIDeps{
		Program: "manvi account",
		Home:    home,
		Cwd:     home,
		Getenv:  func(string) string { return "" },
		Environ: []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + home,
			"ANTHROPIC_API_KEY=inherited-key",
			"ANTHROPIC_WORKSPACE_ID=wrkspc_inherited",
			"ANTHROPIC_API_KEY_FALLBACK=inherited-fallback",
			"ANTHROPIC_BASE_URL=https://example.invalid",
			"MANVI_CREDENTIAL_FD=99",
			"GEMINI_API_KEY=gemini-keep",
		},
		Keychain: kc,
		LookPath: func(name string) (string, error) { return "/bin/" + name, nil },
		Execve: func(path string, argv, env []string) error {
			launched = &fakeLaunch{path: path, argv: argv, env: env}
			return nil
		},
		CredentialFD: func(payload []byte) (int, error) {
			fdPayloads = append(fdPayloads, string(payload))
			return 7, nil
		},
		Stdout: &stdout,
		Stderr: &stderr,
	}
	return d, kc, &stdout, &stderr, &launched, &fdPayloads
}

func envToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestRunCLIWhichListDoctorAndHelp(t *testing.T) {
	d, kc, stdout, stderr, _, _ := newTestCLIDeps(t, "main wrkspc_01Main\nalt wrkspc_01Alt\n")

	// which --json
	if code := RunCLI([]string{"which", "--json", "--repo", d.Home}, d); code != 0 {
		t.Fatalf("which --json exited %d: %s", code, stderr.String())
	}
	var report WhichReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal which report: %v\nraw: %s", err, stdout.String())
	}
	if report.Account != "main" || report.Source != "default" || report.Workspace != "wrkspc_01Main" || report.Fallback == nil || report.Fallback.Name != "alt" {
		t.Fatalf("unexpected which report: %+v", report)
	}
	if len(kc.reads) != 0 {
		t.Fatalf("which must not read Keychain secrets, got %v", kc.reads)
	}

	// list --json
	stdout.Reset()
	stderr.Reset()
	if code := RunCLI([]string{"list", "--json"}, d); code != 0 {
		t.Fatalf("list --json exited %d: %s", code, stderr.String())
	}
	var accounts []Account
	if err := json.Unmarshal(stdout.Bytes(), &accounts); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(accounts) != 2 || accounts[0].Name != "main" || accounts[1].Name != "alt" {
		t.Fatalf("unexpected accounts: %+v", accounts)
	}

	// doctor
	stdout.Reset()
	stderr.Reset()
	if code := RunCLI([]string{"doctor"}, d); code != 0 {
		t.Fatalf("doctor exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ok    main") || !strings.Contains(stdout.String(), "ok    alt") {
		t.Fatalf("unexpected doctor output:\n%s", stdout.String())
	}
	if len(kc.reads) != 0 {
		t.Fatalf("doctor must not read Keychain secrets, got %v", kc.reads)
	}

	// help
	stdout.Reset()
	stderr.Reset()
	if code := RunCLI([]string{"--help"}, d); code != 0 {
		t.Fatalf("--help exited %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "manvi account exec") {
		t.Fatalf("help missing program prefix:\n%s", stdout.String())
	}

	// no args -> exit 2
	stdout.Reset()
	stderr.Reset()
	if code := RunCLI(nil, d); code != 2 {
		t.Fatalf("no args exited %d, want 2", code)
	}
}

func TestRunCLIExecCredentialFDAndNoFallback(t *testing.T) {
	d, _, _, stderr, launched, fdPayloads := newTestCLIDeps(t, "main wrkspc_01Main\nalt wrkspc_01Alt\n")

	// --credential-fd without --no-fallback must fail with exit 2
	if code := RunCLI([]string{"exec", "--credential-fd", "--", "manvi", "serve"}, d); code != 2 {
		t.Fatalf("--credential-fd without --no-fallback exited %d, want 2 (stderr: %s)", code, stderr.String())
	}
	if *launched != nil {
		t.Fatal("exec should not have launched")
	}

	// --no-fallback --credential-fd delivers key on fd, strips inherited Anthropic env and MANVI_CREDENTIAL_FD, preserves non-Anthropic key
	stderr.Reset()
	if code := RunCLI([]string{"exec", "--no-fallback", "--credential-fd", "--repo", d.Home, "--", "manvi", "serve"}, d); code != 0 {
		t.Fatalf("exec --no-fallback --credential-fd exited %d: %s", code, stderr.String())
	}
	if *launched == nil {
		t.Fatal("expected execve to be called")
	}
	env := envToMap((*launched).env)
	if _, ok := env["ANTHROPIC_API_KEY"]; ok {
		t.Error("ANTHROPIC_API_KEY must not be set in env with --credential-fd")
	}
	if _, ok := env[credentials.AnthropicFallbackKeyEnv]; ok {
		t.Error("fallback key must not be set with --no-fallback")
	}
	if _, ok := env["ANTHROPIC_BASE_URL"]; ok {
		t.Error("inherited ANTHROPIC_BASE_URL must be stripped by default")
	}
	if env[credentials.AnthropicWorkspaceEnv] != "wrkspc_01Main" {
		t.Errorf("workspace = %q, want wrkspc_01Main", env[credentials.AnthropicWorkspaceEnv])
	}
	if env[credentials.CredentialFDEnv] != "7" {
		t.Errorf("MANVI_CREDENTIAL_FD = %q, want 7", env[credentials.CredentialFDEnv])
	}
	if env["GEMINI_API_KEY"] != "gemini-keep" {
		t.Errorf("GEMINI_API_KEY = %q, want gemini-keep", env["GEMINI_API_KEY"])
	}
	if len(*fdPayloads) != 1 || (*fdPayloads)[0] != `{"ANTHROPIC_API_KEY":"`+testMainKey+`"}` {
		t.Errorf("fdPayloads = %v", *fdPayloads)
	}
}

func TestExecBaseEnvPreservesNonAnthropicAllowlistOnly(t *testing.T) {
	lookup := func(k string) (string, bool) {
		switch k {
		case "GEMINI_API_KEY":
			return "g-val", true
		case "XAI_API_KEY":
			return "x-val", true
		case "ANTHROPIC_API_KEY":
			return "a-val", true
		default:
			return "", false
		}
	}
	env := envToMap(ExecBaseEnv([]string{"PATH=/usr/bin"}, lookup))
	if env["GEMINI_API_KEY"] != "g-val" || env["XAI_API_KEY"] != "x-val" {
		t.Fatalf("expected non-Anthropic allowlisted keys preserved: %v", env)
	}
	if _, ok := env["ANTHROPIC_API_KEY"]; ok {
		t.Fatalf("ExecBaseEnv must not restore ANTHROPIC_API_KEY: %v", env)
	}
}

func TestIsAccountAlias(t *testing.T) {
	for _, tc := range []struct {
		argv0 string
		want  bool
	}{
		{"anthropic-account", true},
		{"/usr/local/bin/anthropic-account", true},
		{"/home/u/.devcouncil/current/bin/anthropic-account", true},
		{"anthropic-account.exe", true},
		{"ANTHROPIC-ACCOUNT.EXE", true},
		{"manvi", false},
		{"/usr/local/bin/manvi", false},
		{"", false},
	} {
		if got := IsAccountAlias(tc.argv0); got != tc.want {
			t.Errorf("IsAccountAlias(%q) = %v, want %v", tc.argv0, got, tc.want)
		}
	}
}

func TestRunCLIPropagatesStdoutWriteError(t *testing.T) {
	d, _, _, stderr, _, _ := newTestCLIDeps(t, "main\n")
	d.Stdout = errWriter{}
	if code := RunCLI([]string{"list"}, d); code != 1 || !strings.Contains(stderr.String(), "broken pipe") {
		t.Fatalf("exit=%d stderr=%q, want exit 1 with broken pipe", code, stderr.String())
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }
