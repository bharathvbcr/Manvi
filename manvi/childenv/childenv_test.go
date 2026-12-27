package childenv

import (
	"slices"
	"strings"
	"testing"
)

// The names a host injects for the harness's own adapter are the ones that
// must be on the list. If the catalogue stops naming one, a host that checks
// `withheld_provider_env` before injecting would be told the truth and refuse;
// this test makes that a failure here first.
func TestWithheldNamesEveryProviderCredentialAHostInjects(t *testing.T) {
	got := Withheld()
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_WORKSPACE_ID", "ANTHROPIC_AUTH_TOKEN",
		"ANTHROPIC_API_KEY_FALLBACK", "ANTHROPIC_WORKSPACE_ID_FALLBACK",
		"OPENAI_API_KEY", "XAI_API_KEY", "GROK_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "LOCAL_API_KEY",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK", "AWS_PROFILE",
		"MANVI_PR_REVIEW_SIGNING_KEY_FILE", "MANVI_REPO_CACHE_WORKER_SECRET", "MANVI_RELAY_WORKER_SECRET",
	} {
		if !slices.Contains(got, name) {
			t.Errorf("Withheld() = %q, missing %s", got, name)
		}
	}
	if !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Errorf("Withheld() = %q, want sorted with each name once", got)
	}
	// Mutating the returned slice must not affect subsequent calls.
	orig := slices.Clone(got)
	got[0] = "MUTATED"
	if !slices.Equal(Withheld(), orig) {
		t.Errorf("Withheld() returned shared state: got %q, want %q", Withheld(), orig)
	}
}

func TestInheritWithholdsBedrockCompanionCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIACHILDENVLEAK01")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret-childenv-leak-01")
	t.Setenv("AWS_SESSION_TOKEN", "session-token-childenv-leak-01")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "bearer-childenv-leak-01")
	t.Setenv("AWS_PROFILE", "profile-childenv-leak-01")
	t.Setenv("AWS_REGION", "us-east-1")

	env := Inherit()
	joined := strings.Join(env, "\n")
	for _, leaked := range []string{
		"AWS_ACCESS_KEY_ID=",
		"AWS_SECRET_ACCESS_KEY=",
		"AWS_SESSION_TOKEN=",
		"AWS_BEARER_TOKEN_BEDROCK=",
		"AWS_PROFILE=",
	} {
		if strings.Contains(joined, leaked) {
			t.Errorf("childenv.Inherit() leaked %s", leaked)
		}
	}
	if !slices.Contains(env, "AWS_REGION=us-east-1") {
		t.Errorf("childenv.Inherit() unexpectedly stripped non-credential AWS_REGION")
	}
}

func TestTheGitAllowlistNamesNoProviderCredential(t *testing.T) {
	for _, name := range gitAllowlist {
		if slices.Contains(Withheld(), name) {
			t.Errorf("%s is a provider credential and is on the git allowlist", name)
		}
	}
}

func TestTheAWSCLIAllowlistNamesNoProviderCredential(t *testing.T) {
	for _, name := range slices.Concat(awsCLIAllowlist, awsCLIFolders) {
		if slices.Contains(Withheld(), name) {
			t.Errorf("%s is a provider credential and is on the AWS CLI allowlist", name)
		}
	}
}

func TestGitWithholdsProviderCredentialsAndKeepsWhatGitNeeds(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-parent")
	t.Setenv("ANTHROPIC_WORKSPACE_ID", "wrkspc_parent")
	t.Setenv("OPENAI_API_KEY", "sk-openai-parent")
	t.Setenv("SOME_FUTURE_TOKEN", "unlisted")
	t.Setenv("GIT_DIR", "/elsewhere/.git")
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", "/home/operator")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/agent.sock")
	t.Setenv("LC_ALL", "en_US.UTF-8")

	env := Git("LC_ALL=C", "GIT_INDEX_FILE=/scratch/index")
	joined := strings.Join(env, "\n")
	for _, leaked := range []string{"sk-ant-parent", "wrkspc_parent", "sk-openai-parent", "unlisted", "/elsewhere/.git"} {
		if strings.Contains(joined, leaked) {
			t.Errorf("git environment carries %q:\n%s", leaked, joined)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin:/bin", "HOME=/home/operator", "SSH_AUTH_SOCK=/tmp/agent.sock", "GIT_INDEX_FILE=/scratch/index", "LC_ALL=C"} {
		if !slices.Contains(env, kept) {
			t.Errorf("git environment is missing %s:\n%s", kept, joined)
		}
	}
	if strings.Count(joined, "LC_ALL=") != 1 {
		t.Errorf("an extra did not replace the allowlisted value of the same name:\n%s", joined)
	}
}

func TestWithoutProviderCredentialsKeepsEverythingElse(t *testing.T) {
	in := []string{
		"ANTHROPIC_API_KEY=k", "ANTHROPIC_WORKSPACE_ID=w", "ANTHROPIC_AUTH_TOKEN=t", "OPENAI_API_KEY=o",
		"MANVI_PR_REVIEW_SIGNING_KEY_FILE=/secret/pr-review.key.json",
		"PATH=/bin", "GH_TOKEN=forge", "CLAUDE_CODE_OAUTH_TOKEN=login", "ANTHROPIC_BASE_URL=https://gw",
	}
	got := WithoutProviderCredentials(in)
	want := []string{"PATH=/bin", "GH_TOKEN=forge", "CLAUDE_CODE_OAUTH_TOKEN=login", "ANTHROPIC_BASE_URL=https://gw"}
	if !slices.Equal(got, want) {
		t.Fatalf("WithoutProviderCredentials = %q, want %q", got, want)
	}
	if WithoutProviderCredentials(nil) == nil {
		t.Fatal("an empty environment came back nil, which os/exec reads as full inheritance")
	}
}

func TestInheritWithholdsFromThisProcessEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-parent")
	t.Setenv("MANVI_PR_REVIEW_SIGNING_KEY_FILE", "/secret/pr-review.key.json")
	t.Setenv("PATH", "/usr/bin")
	env := Inherit()
	if slices.Contains(env, "ANTHROPIC_API_KEY=sk-ant-parent") ||
		slices.Contains(env, "MANVI_PR_REVIEW_SIGNING_KEY_FILE=/secret/pr-review.key.json") ||
		!slices.Contains(env, "PATH=/usr/bin") {
		t.Fatalf("Inherit() = %q", env)
	}
}

func TestWithheldAndFiltersStripAllBrokerEnvVars(t *testing.T) {
	brokerVars := []struct {
		name string
		val  string
	}{
		{"MANVI_CRED_BROKER_SOCKET", "/tmp/manvi-broker.sock"},
		{"MANVI_CRED_BROKER_FD", "7"},
		{"MANVI_CRED_BROKER_TOKEN", "tok-manvi-secret"},
		{"WAYLODE_CRED_BROKER_SOCKET", "/tmp/waylode-broker.sock"},
		{"WAYLODE_CRED_BROKER_FD", "8"},
		{"WAYLODE_CRED_BROKER_TOKEN", "tok-waylode-secret"},
	}

	withheld := Withheld()
	in := []string{"PATH=/usr/bin", "HOME=/home/user"}
	for _, bv := range brokerVars {
		if !slices.Contains(withheld, bv.name) {
			t.Errorf("Withheld() missing %s", bv.name)
		}
		in = append(in, bv.name+"="+bv.val)
		t.Setenv(bv.name, bv.val)
	}
	t.Setenv("PATH", "/usr/bin")

	filtered := WithoutProviderCredentials(in)
	if want := []string{"PATH=/usr/bin", "HOME=/home/user"}; !slices.Equal(filtered, want) {
		t.Fatalf("WithoutProviderCredentials = %q, want %q", filtered, want)
	}

	inherited := Inherit()
	joined := strings.Join(inherited, "\n")
	for _, bv := range brokerVars {
		if strings.Contains(joined, bv.name+"=") {
			t.Errorf("Inherit() leaked %s", bv.name)
		}
	}
	if !slices.Contains(inherited, "PATH=/usr/bin") {
		t.Errorf("Inherit() unexpectedly stripped PATH")
	}
}
