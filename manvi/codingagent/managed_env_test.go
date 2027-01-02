package codingagent

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/childenv/childenvtest"
)

// envDumpVar names the file prefix a fixture child writes its environment to.
// The parent sets it; it passes through to the child because it is not a
// provider credential.
const envDumpVar = "MANVI_CODINGAGENT_ENV_DUMP"

// dumpFixtureEnv records what a fixture child was started with, so the parent
// can assert on the environment the real spawn path built.
func dumpFixtureEnv(tag string) {
	prefix := os.Getenv(envDumpVar)
	if prefix == "" {
		return
	}
	_ = os.WriteFile(prefix+"."+tag, []byte(strings.Join(os.Environ(), "\n")), 0o600) // #nosec G703 -- the parent test names this t.TempDir prefix; the fixture child writes nowhere else
}

// A managed Claude agent authenticates with its own login. Handed the host's
// ANTHROPIC_API_KEY it would move to API billing; handed the workspace it
// would bill that one. Neither the session nor the `--version` probe that
// precedes it may see them, whatever the budget settings say.
func TestManagedClaudeDoesNotSeeProviderCredentials(t *testing.T) {
	childenvtest.SetParent(t)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "the-cli-own-login")
	prefix := filepath.Join(t.TempDir(), "env")
	t.Setenv(envDumpVar, prefix)

	openFixture(t, "normal", "ask")

	for _, tag := range []string{"version", "session"} {
		seen, err := os.ReadFile(prefix + "." + tag) // #nosec G304 -- a file under this test's own t.TempDir
		if err != nil {
			t.Fatalf("the %s child did not record its environment: %v", tag, err)
		}
		dump := string(seen)
		childenvtest.Check(t, dump)
		if !strings.Contains(dump, "CLAUDE_CODE_OAUTH_TOKEN=the-cli-own-login") {
			t.Errorf("the %s child lost the CLI's own login:\n%s", tag, dump)
		}
	}
}

// The routing scrub agentEnv adds on top of childenv: a parent's git
// repository overrides and Manvi root never steer the agent elsewhere.
func TestAgentEnvScrubsRepositoryRouting(t *testing.T) {
	environ := []string{
		"CLAUDE_CODE_OAUTH_TOKEN=login", "HOME=/home/u",
		"GIT_DIR=/elsewhere", "GIT_CONFIG_KEY_0=core.x",
		"GIT_CONFIG_PARAMETERS='core.hooksPath=/dev/null'",
		"PWD=/old", "DEVCOUNCIL_ROOT=/old",
	}
	got := agentEnv(environ, "/repo")
	want := []string{"CLAUDE_CODE_OAUTH_TOKEN=login", "HOME=/home/u", "DEVCOUNCIL_ROOT=/repo", "PWD=/repo"}
	if !slices.Equal(got, want) {
		t.Fatalf("agentEnv = %q, want %q", got, want)
	}
}

func TestAgentEnvScrubsGitConfigParametersBeforeHooksPath(t *testing.T) {
	repoDir := t.TempDir()
	hooksPath := filepath.Join(t.TempDir(), "waylode-hooks")
	baseEnv := append(slices.Clone(os.Environ()),
		"GIT_CONFIG_PARAMETERS='core.hooksPath=/dev/null'",
	)
	env := agentEnv(baseEnv, repoDir)
	env = appendGitConfigEnv(env, "core.hooksPath", hooksPath)

	cmd := exec.CommandContext(t.Context(), "git", "config", "--get", "core.hooksPath")
	cmd.Dir = repoDir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git config --get core.hooksPath failed: %v\noutput: %s", err, string(out))
	}
	got := strings.TrimSpace(string(out))
	if got != hooksPath {
		t.Fatalf("git config --get core.hooksPath = %q, want %q", got, hooksPath)
	}
}

func TestAppendGitConfigEnvAppendsWithoutClobbering(t *testing.T) {
	base := []string{"HOME=/home/u"}
	got := appendGitConfigEnv(base, "core.hooksPath", "/repo/.git/waylode-hooks")
	want := []string{
		"HOME=/home/u",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/repo/.git/waylode-hooks",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("appendGitConfigEnv(empty) = %q, want %q", got, want)
	}

	got2 := appendGitConfigEnv(got, "commit.gpgsign", "false")
	want2 := []string{
		"HOME=/home/u",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/repo/.git/waylode-hooks",
		"GIT_CONFIG_KEY_1=commit.gpgsign",
		"GIT_CONFIG_VALUE_1=false",
	}
	if !slices.Equal(got2, want2) {
		t.Fatalf("appendGitConfigEnv(existing) = %q, want %q", got2, want2)
	}
}

const gitHooksEnvChildArg = "githooks-env-child"

func isGitHooksEnvChild(args []string) bool {
	return slices.Contains(args, gitHooksEnvChildArg)
}

func runGitHooksEnvChild() int {
	payload := struct {
		Count string `json:"count"`
		Key   string `json:"key"`
		Val   string `json:"val"`
	}{
		Count: os.Getenv("GIT_CONFIG_COUNT"),
		Key:   os.Getenv("GIT_CONFIG_KEY_0"),
		Val:   os.Getenv("GIT_CONFIG_VALUE_0"),
	}
	if err := json.NewEncoder(os.Stdout).Encode(payload); err != nil {
		return 2
	}
	return 0
}

func TestStartConnectionEnvWithHooksInjectsCoreHooksPathAfterScrub(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(t.TempDir(), "waylode-hooks")
	base := append(slices.Clone(os.Environ()),
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0=/stale/inherited/hooks",
	)
	c, err := startConnectionEnvWithHooks(
		t.Context(),
		bin,
		[]string{gitHooksEnvChildArg},
		t.TempDir(),
		base,
		hooksDir,
		func([]byte) error { return nil },
	)
	if err != nil {
		t.Fatalf("startConnectionEnvWithHooks: %v", err)
	}
	defer c.close()

	frame, ok := <-c.frames
	if !ok || frame.err != nil {
		t.Fatalf("reading child frame: ok=%v err=%v", ok, frame.err)
	}
	var got struct {
		Count string `json:"count"`
		Key   string `json:"key"`
		Val   string `json:"val"`
	}
	if err := json.Unmarshal(frame.raw, &got); err != nil {
		t.Fatalf("unmarshal child frame %q: %v", string(frame.raw), err)
	}
	if got.Count != "1" || got.Key != "core.hooksPath" || got.Val != hooksDir {
		t.Fatalf("child did not receive injected core.hooksPath: got=%+v want hooksDir=%q", got, hooksDir)
	}
	if got.Val == "/stale/inherited/hooks" {
		t.Fatalf("inherited GIT_CONFIG_* leaked into child: %+v", got)
	}
}
