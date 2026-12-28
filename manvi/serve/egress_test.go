package serve

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/internal/dcredacttest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// builtCredential has the shape of an AWS access key id and is assembled here,
// so no such literal is in the source.
func builtCredential() string { return "AK" + "IA" + strings.Repeat("Z7", 8) }

func sentText(request llm.Request) string {
	var b strings.Builder
	b.WriteString(request.System)
	for _, message := range request.Messages {
		b.WriteString(message.Text())
	}
	return b.String()
}

// suggest runs one suggestion over a task whose description holds value, and
// returns why it failed. Only what was sent and whether it was held back matter
// here, so a refusal of the answer "ok" is not looked at.
func suggest(t *testing.T, runner *EnhancementRunner, provider, value string, automatic bool) error {
	t.Helper()
	record := enhancementSource(t, "tidy the sensor", "the key is "+value, "title")
	record.Provider, record.Automatic = provider, automatic
	_, err := runner.infer(context.Background(), record)
	return err
}

// egressProbe is a runner over one provider that keeps what it was sent.
func egressProbe(t *testing.T, name, baseURL string) (*EnhancementRunner, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var sent []string
	provider := &enhancementTestProvider{name: name, baseURL: baseURL,
		cap: llm.Capability{Provider: name, Model: "test-model", ContextWindow: 4_000_000, MaxOutputTokens: 8192}}
	provider.stream = func(_ context.Context, request llm.Request) (llm.Stream, error) {
		mu.Lock()
		sent = append(sent, sentText(request))
		mu.Unlock()
		return &enhancementTestStream{response: llm.Response{StopReason: llm.StopEndTurn, MaxTokensApplied: request.MaxTokens,
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}}}}, nil
	}
	runner := &EnhancementRunner{provider: func(context.Context, string, string) (llm.Provider, error) { return provider, nil }}
	return runner, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), sent...) }
}

// A token on its own line, a token after a tab, a quoted password and a plain
// key, each in the description of an automatic suggestion.
func credentialShapes() map[string][2]string {
	token := "gh" + "p_" + strings.Repeat("aB3", 12)
	word := "Xk9fQ2" + strings.Repeat("mT7", 4)
	return map[string][2]string{
		"first on a line": {"see below\n" + token, token},
		"after a tab":     {"token\t" + token, token},
		"quoted password": {`db_password = "` + word + `"`, word},
	}
}

func TestAutomaticSuggestionWithACredentialIsNotSent(t *testing.T) {
	dcredacttest.Use(t)
	shapes := credentialShapes()
	shapes["plain"] = [2]string{"the key is " + builtCredential(), builtCredential()}
	for name, shape := range shapes {
		for provider, baseURL := range map[string]string{"anthropic": "", "local": "http://192.0.2.1:8080/v1"} {
			runner, sent := egressProbe(t, provider, baseURL)
			err := suggest(t, runner, provider, shape[0], true)
			if got := sent(); len(got) != 0 {
				t.Errorf("%s to %s: sent %q", name, provider, got)
			}
			if err == nil || !strings.Contains(err.Error(), "looks like a credential") || strings.Contains(err.Error(), shape[1]) {
				t.Errorf("%s to %s: err = %v", name, provider, err)
			}
		}
	}
}

func TestAutomaticSuggestionWithOrdinaryBackslashesIsSent(t *testing.T) {
	dcredacttest.Use(t)
	runner, sent := egressProbe(t, "anthropic", "")
	_ = suggest(t, runner, "anthropic", `open C:\new\table and match \d+\n`, true)
	if got := sent(); len(got) != 1 || !strings.Contains(got[0], `C:\\new\\table`) {
		t.Fatalf("requests = %q", got)
	}
}

// A task that cannot be sent fails on its own; automatic work is not paused.
func TestAutomaticSuggestionWithACredentialDoesNotPauseTheQueue(t *testing.T) {
	dcredacttest.Use(t)
	client := automaticFixture(t)
	enhancementCall(t, client, "items.put", `{"id":"t","request_id":"value","expected_revision":2,"title":"`+builtCredential()+`","description":"Keep the original task evidence.","locked_fields":["description"],"repository_ids":["r"],"primary_repository_id":"r"}`)
	var calls atomic.Int32
	provider := automaticProvider(&calls)
	provider.baseURL = "http://192.0.2.1:8080/v1"
	runner := enhancementTestRunner(t, client, provider)
	if response := automaticRequest(t, client, runner, "wake", "{}", "test-model"); !response.OK {
		t.Fatalf("wake failed: %+v", response)
	}
	automaticState(t, client, runner, "idle")
	if calls.Load() != 0 {
		t.Fatalf("model calls=%d, want none", calls.Load())
	}
	failed := enhancementCall(t, client, "enhancements.list", `{"automatic":true,"states":["failed"]}`)
	if !strings.Contains(string(failed), "looks like a credential") {
		t.Fatalf("the reason is not on the suggestion: %s", failed)
	}
}

// A tracked secret file is left out of the diff in the first prompt, whatever
// its values look like and wherever the model is.
func TestCriticPromptLeavesSecretFilesOutOfTheDiff(t *testing.T) {
	h := newVerifyHarness(t, []string{"adds A"}, nil)
	writeFile(t, h.repo, ".env", "SETTING=before\n")
	gitIn(t, h.repo, "add", "-f", ".env")
	gitIn(t, h.repo, "commit", "-q", "-m", "env")
	h.base = gitIn(t, h.repo, "rev-parse", "HEAD")
	var prompt string
	h.critic.answer = func(ctx context.Context, text string, criteria int) (string, error) {
		prompt = text
		return allPass(ctx, text, criteria)
	}
	writeFile(t, h.repo, ".env", "SETTING=orange-kettle-value\n")
	h.change()
	h.settled("t", "req-1")
	if strings.Contains(prompt, "orange-kettle-value") {
		t.Fatal("the secret file's content is in the prompt")
	}
	if !strings.Contains(prompt, "Withheld from the diff as secret files: .env") || !strings.Contains(prompt, "func A() int") {
		t.Fatalf("prompt = %s", prompt)
	}
}

// requireHeldBack is a suggestion that was not sent, for the cause named.
func requireHeldBack(t *testing.T, err error, sent []string, want string, installable bool) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if strings.Contains(err.Error(), "install it") != installable {
		t.Errorf("err = %v: whether installing would help is wrong", err)
	}
	if strings.Contains(err.Error(), builtCredential()) {
		t.Errorf("the message holds the value: %v", err)
	}
	if len(sent) != 0 {
		t.Fatalf("requests = %q, want none", sent)
	}
}

func TestAutomaticSuggestionSendsNothingWithoutDcredact(t *testing.T) {
	t.Setenv(dcredact.BinaryEnv, filepath.Join(t.TempDir(), "absent"))
	runner, sent := egressProbe(t, "anthropic", "")
	err := suggest(t, runner, "anthropic", builtCredential(), true)
	requireHeldBack(t, err, sent(), "analysis suite", true)
}

func TestAutomaticSuggestionNamesAFailingDcredact(t *testing.T) {
	dcredacttest.Use(t)
	t.Setenv(dcredacttest.FailOnEnv, "the key is")
	runner, sent := egressProbe(t, "anthropic", "")
	err := suggest(t, runner, "anthropic", builtCredential(), true)
	requireHeldBack(t, err, sent(), "did not give a usable answer", false)
}

// A person starts these, and they are sent as before.
func TestManualSuggestionIsSentAsWritten(t *testing.T) {
	t.Setenv(dcredact.BinaryEnv, filepath.Join(t.TempDir(), "absent"))
	runner, sent := egressProbe(t, "anthropic", "")
	secret := builtCredential()
	_ = suggest(t, runner, "anthropic", secret, false)
	if got := sent(); len(got) != 1 || !strings.Contains(got[0], secret) {
		t.Fatalf("requests = %q, want the text as written", got)
	}
}

func TestAutomaticSuggestionToALoopbackModelIsUnchanged(t *testing.T) {
	t.Setenv(dcredact.BinaryEnv, filepath.Join(t.TempDir(), "absent"))
	runner, sent := egressProbe(t, "local", "http://127.0.0.1:8080/v1")
	secret := builtCredential()
	_ = suggest(t, runner, "local", secret, true)
	if got := sent(); len(got) != 1 || !strings.Contains(got[0], secret) {
		t.Fatalf("requests = %q, want the text as written", got)
	}
}

// A job held back after the queue gave it up pauses automatic work.
func TestAutomaticPausesWhenAJobIsHeldBack(t *testing.T) {
	dcredacttest.Use(t)
	t.Setenv(dcredacttest.FailOnEnv, "E42")
	client := automaticFixture(t)
	var calls atomic.Int32
	provider := automaticProvider(&calls)
	provider.baseURL = "http://192.0.2.1:8080/v1"
	runner := enhancementTestRunner(t, client, provider)
	if response := automaticRequest(t, client, runner, "wake", "{}", "test-model"); !response.OK {
		t.Fatalf("wake failed: %+v", response)
	}
	automaticState(t, client, runner, "paused")
	if calls.Load() != 0 {
		t.Fatalf("model calls=%d, want none", calls.Load())
	}
}

// A criterion that needs a withheld file is not judged: the verification is
// degraded and names the files, and it is not failed.
func TestVerifyWithAWithheldFileIsDegradedNotFailed(t *testing.T) {
	h := newVerifyHarness(t, []string{"sets SETTING"}, nil)
	writeFile(t, h.repo, ".env", "SETTING=before\n")
	gitIn(t, h.repo, "add", "-f", ".env")
	gitIn(t, h.repo, "commit", "-q", "-m", "env")
	h.base = gitIn(t, h.repo, "rev-parse", "HEAD")
	var prompt string
	h.critic.answer = func(_ context.Context, text string, _ int) (string, error) {
		prompt = text
		return "I cannot see it.\nMANVI-VERDICT[1]: NOT-JUDGED\n", nil
	}
	writeFile(t, h.repo, ".env", "SETTING=after\n")
	h.change()
	record := h.settled("t", "req-1")
	requireDegraded(t, record, "1 secret file(s) were withheld from the critic's diff: .env")
	requireDegraded(t, record, "criterion 1 was not judged")
	if !strings.Contains(prompt, "MANVI-VERDICT[n]: NOT-JUDGED") {
		t.Errorf("the critic was not told how to say so: %s", prompt)
	}
}

// The reason names the field and the kind of match, never the value.
func TestAutomaticRefusalNamesTheFieldAndTheKind(t *testing.T) {
	dcredacttest.Use(t)
	token := "gh" + "p_" + strings.Repeat("aB3", 12)
	runner, sent := egressProbe(t, "anthropic", "")
	err := suggest(t, runner, "anthropic", token, true)
	if err == nil || !strings.Contains(err.Error(), "description") || !strings.Contains(err.Error(), "github-token") || strings.Contains(err.Error(), token) {
		t.Errorf("err = %v", err)
	}
	if got := sent(); len(got) != 0 {
		t.Errorf("sent %q", got)
	}
}

// A person's diff.submodule setting does not change the diff the critic reads.
func TestCriticPromptShowsASubmoduleAsItsCommit(t *testing.T) {
	h := newVerifyHarness(t, []string{"moves s"}, nil)
	first := h.base
	gitIn(t, h.repo, "update-index", "--add", "--cacheinfo", "160000,"+first+",s")
	gitIn(t, h.repo, "commit", "-q", "-m", "link")
	h.base = gitIn(t, h.repo, "rev-parse", "HEAD")
	gitIn(t, h.repo, "update-index", "--cacheinfo", "160000,"+h.base+",s")
	gitIn(t, h.repo, "commit", "-q", "-m", "move")
	if err := os.Mkdir(filepath.Join(h.repo, "s"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, h.repo, "config", "diff.submodule", "log")
	var prompt string
	h.critic.answer = func(ctx context.Context, text string, criteria int) (string, error) {
		prompt = text
		return allPass(ctx, text, criteria)
	}
	h.change()
	h.settled("t", "req-1")
	if !strings.Contains(prompt, "+Subproject commit ") {
		t.Errorf("prompt = %s", prompt)
	}
}
