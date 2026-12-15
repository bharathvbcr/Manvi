package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/childenv/childenvtest"
)

// A repository's alias, hook or filter runs with the git child's environment.
// An alias that prints it is that vector, run through the real seam — with and
// without the scratch index, which used to be the only case given an
// environment at all.
func TestGitChildrenDoNotSeeProviderCredentials(t *testing.T) {
	childenvtest.SetParent(t)
	for _, index := range []string{"", "/nonexistent/scratch-index"} {
		spec := gitSpec(t.TempDir(), index, []string{"-c", "alias.dumpenv=!env", "dumpenv"})
		spec.stdoutLimit = 1 << 20
		res := runProc(context.Background(), spec)
		if res.err != nil {
			t.Fatalf("index %q: %v (%s)", index, res.err, res.stderr)
		}
		dump := string(res.stdout)
		childenvtest.Check(t, dump)
		if index != "" && !strings.Contains(dump, "GIT_INDEX_FILE="+index) {
			t.Errorf("the scratch index did not reach git:\n%s", dump)
		}
	}
}

// os/exec reads a nil Env as "inherit everything", so a spec that names no
// environment is refused rather than run with this process's credentials.
func TestRunProcRefusesASpecWithNoEnvironment(t *testing.T) {
	res := runProc(context.Background(), procSpec{argv: []string{"true"}, timeout: 5 * time.Second})
	if res.err == nil || !strings.Contains(res.err.Error(), "environment") {
		t.Fatalf("runProc with a nil env = %v, want a refusal naming the environment", res.err)
	}
}

// The verifier is the operator's own tool and inherits the operator's
// environment, minus the provider credentials. A stand-in records what it saw.
func TestTheVerifierDoesNotSeeProviderCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in verifier is a #!/bin/sh script, which Windows cannot start; the withheld-credentials rule itself is covered on Windows by the childenv package tests")
	}
	childenvtest.SetParent(t)
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	bin := filepath.Join(dir, "dcverify")
	script := "#!/bin/sh\nenv > '" + dump + "'\nprintf '{\"ok\":true,\"verifier\":\"dc-verify\",\"schema_version\":0}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in executable under t.TempDir must be executable
		t.Fatal(err)
	}
	_ = VerifierAvailable(context.Background(), bin)
	seen, err := os.ReadFile(dump) // #nosec G304 -- a file under this test's own t.TempDir
	if err != nil {
		t.Fatalf("the stand-in verifier did not run: %v", err)
	}
	childenvtest.Check(t, string(seen))
}

// The agent shell's allowlist is checked against the same catalogue the git
// and managed-agent environments are derived from.
func TestTheShellAllowlistNamesNoProviderCredential(t *testing.T) {
	for _, name := range childEnvAllowlist {
		if slices.Contains(childenv.Withheld(), name) {
			t.Errorf("%s is a provider credential and is on the shell allowlist", name)
		}
	}
}

func TestSanitizedEnvPreservesWaylodeLeaseShimOnPATH(t *testing.T) {
	shimDir := filepath.Join(t.TempDir(), "lease-bin")
	// leaseShimDir only adds a directory that exists.
	if err := os.Mkdir(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYLODE_LEASE_BIN", shimDir)
	t.Setenv("PATH", "/usr/bin"+string(os.PathListSeparator)+"/bin")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-should-not-leak")

	env := sanitizedEnv("/tmp")
	var gotPath, gotLeaseBin string
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			gotPath = strings.TrimPrefix(kv, "PATH=")
		}
		if strings.HasPrefix(kv, "WAYLODE_LEASE_BIN=") {
			gotLeaseBin = strings.TrimPrefix(kv, "WAYLODE_LEASE_BIN=")
		}
		if strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") {
			t.Fatalf("credential leaked into sanitizedEnv: %s", kv)
		}
	}
	if gotLeaseBin != shimDir {
		t.Fatalf("WAYLODE_LEASE_BIN = %q, want %q", gotLeaseBin, shimDir)
	}
	parts := filepath.SplitList(gotPath)
	if len(parts) == 0 || parts[0] != shimDir {
		t.Fatalf("PATH = %q, want %q prepended first", gotPath, shimDir)
	}

	// If shimDir is already on PATH, sanitizedEnv must preserve it without duplicating it.
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+"/usr/bin")
	env2 := sanitizedEnv("/tmp")
	for _, kv := range env2 {
		if strings.HasPrefix(kv, "PATH=") {
			got := strings.TrimPrefix(kv, "PATH=")
			if strings.Count(got, shimDir) != 1 {
				t.Fatalf("PATH duplicated shimDir: %q", got)
			}
		}
	}
}

// TestSanitizedEnvRefusesALeaseShimDirectoryTheAgentCouldControl pins that the
// lease-shim directory is the only PATH entry sanitizedEnv adds, and only when
// it is an absolute, existing directory outside the repository the command runs
// in. Each refused value would otherwise let a file in the agent-writable tree,
// or an arbitrary extra directory, decide what a bare command name runs.
func TestSanitizedEnvRefusesALeaseShimDirectoryTheAgentCouldControl(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "bin")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	base := "/usr/bin" + string(os.PathListSeparator) + "/bin"
	pathOf := func(env []string) string {
		for _, kv := range env {
			if strings.HasPrefix(kv, "PATH=") {
				return strings.TrimPrefix(kv, "PATH=")
			}
		}
		return ""
	}
	for _, tc := range []struct {
		name, value string
	}{
		{"relative", "bin"},
		{"dot", "."},
		{"two entries", outside + string(os.PathListSeparator) + inside},
		{"missing", filepath.Join(outside, "absent")},
		{"a file, not a directory", filepath.Join(outside, "file")},
		{"inside the repository", inside},
		{"the repository itself", root},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "a file, not a directory" {
				if err := os.WriteFile(tc.value, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", base)
			t.Setenv("WAYLODE_LEASE_BIN", tc.value)
			t.Setenv("GITPULSE_LEASE_BIN", "")
			if got := pathOf(sanitizedEnv(root)); got != base {
				t.Fatalf("PATH = %q, want the allowlisted PATH %q unchanged", got, base)
			}
		})
	}
	t.Run("legacy GITPULSE_LEASE_BIN is held to the same rule", func(t *testing.T) {
		t.Setenv("PATH", base)
		t.Setenv("WAYLODE_LEASE_BIN", "")
		t.Setenv("GITPULSE_LEASE_BIN", inside)
		if got := pathOf(sanitizedEnv(root)); got != base {
			t.Fatalf("PATH = %q, want %q unchanged", got, base)
		}
		t.Setenv("GITPULSE_LEASE_BIN", outside)
		if got := pathOf(sanitizedEnv(root)); got != outside+string(os.PathListSeparator)+base {
			t.Fatalf("PATH = %q, want %q prepended to %q", got, outside, base)
		}
	})
}

func TestSanitizedEnvWithExtraScopesChildOnlyAndRefusesProtectedKeys(t *testing.T) {
	t.Setenv("DEVMAP_EXP_CONTEXT_PACK", "")
	_ = os.Unsetenv("DEVMAP_EXP_CONTEXT_PACK")

	dir := t.TempDir()
	env := sanitizedEnvWithExtra(dir, []string{
		"DEVMAP_EXP_CONTEXT_PACK=1",
		"ANTHROPIC_API_KEY=sk-ant-must-not-pass",
		"PWD=/evil",
		"GIT_CONFIG_COUNT=0",
		"GIT_CONFIG_VALUE_0=/evil",
	})

	if _, inParent := os.LookupEnv("DEVMAP_EXP_CONTEXT_PACK"); inParent {
		t.Fatal("sanitizedEnvWithExtra mutated parent process environment")
	}
	foundExp := false
	for _, kv := range env {
		switch {
		case kv == "DEVMAP_EXP_CONTEXT_PACK=1":
			foundExp = true
		case strings.HasPrefix(kv, "ANTHROPIC_API_KEY="):
			t.Fatalf("withheld credential leaked through extra env: %s", kv)
		case kv == "PWD=/evil":
			t.Fatalf("PWD override leaked through extra env: %s", kv)
		case kv == "GIT_CONFIG_COUNT=0" || kv == "GIT_CONFIG_VALUE_0=/evil":
			t.Fatalf("GIT_CONFIG_* override leaked through extra env: %s", kv)
		}
	}
	if !foundExp {
		t.Fatalf("expected DEVMAP_EXP_CONTEXT_PACK=1 in child env, got %v", env)
	}
}
