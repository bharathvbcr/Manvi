package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/internal/dcredacttest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// recordingModel reads notes.txt on its first turn and passes on its second,
// keeping the text of every request.
type recordingModel struct {
	name, baseURL string
	// tool is the call made on the first turn; empty reads notes.txt.
	tool, args string

	mu   sync.Mutex
	sent []string
}

func (p *recordingModel) Name() string    { return p.name }
func (p *recordingModel) BaseURL() string { return p.baseURL }

func (p *recordingModel) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{Provider: p.name, Model: model, ContextWindow: 32768, MaxOutputTokens: 4096, SupportsTools: true}, true
}

func (p *recordingModel) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	text := req.System
	for _, message := range req.Messages {
		text += marshalBlocks(message.Content)
	}
	p.mu.Lock()
	p.sent = append(p.sent, text)
	p.mu.Unlock()
	if len(req.Messages) == 1 {
		tool, args := p.tool, p.args
		if tool == "" {
			tool, args = "devcouncil_read_file", `{"path":"notes.txt"}`
		}
		return &scriptedStream{resp: wantToolCall(tool, args)}, nil
	}
	return &scriptedStream{resp: endTurn("MANVI-VERDICT[1]: PASS\n")}, nil
}

func (p *recordingModel) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sent...)
}

// egressCritic is a critic whose session runs on session, with the models in
// extra also built and tiers placing roles among them.
func egressCritic(t *testing.T, secret string, tiers agents.TierProfile, session llm.Provider, extra ...llm.Provider) (*serveCritic, string) {
	t.Helper()
	t.Chdir(t.TempDir())
	for _, key := range []string{"MANVI_PROJECT_ROOT", "MANVI_ROOT", "DEVCOUNCIL_ROOT"} {
		t.Setenv(key, "")
	}
	repo := initTestRepoForSubagents(t)
	if err := os.WriteFile(filepath.Join(repo, "notes.txt"), []byte("sentinel-from-file "+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	native, pipeline, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Fatalf("the native tool surface could not be built: %v", err)
	}
	models := llm.NewRegistry()
	for _, provider := range append([]llm.Provider{session}, extra...) {
		if err := models.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	runner := &subAgentRunner{}
	runner.attach(subAgentConfig{
		provider: session, models: models, model: "critic-model", tiers: tiers,
		registry: pipeline, native: native, systemPrompt: "parent", meter: &subAgentMeter{},
	})
	def, ok := agents.NewRegistry().Get(criticRoleName)
	if !ok {
		t.Fatal("no built-in critic role")
	}
	return &serveCritic{build: func(context.Context) (*criticRuntime, error) {
		return &criticRuntime{runner: runner, def: def}, nil
	}}, repo
}

// builtCredential has the shape of an AWS access key id and is assembled here,
// so no such literal is in the source.
func builtCredential() string { return "AK" + "IA" + strings.Repeat("Z7", 8) }

// requireRedacted reports every request that carries secret, and fails when the
// file the critic read never arrived to be judged.
func requireRedacted(t *testing.T, sent []string, secret string) {
	t.Helper()
	if len(sent) != 2 {
		t.Fatalf("requests = %d, want the prompt and then the file", len(sent))
	}
	if !strings.Contains(sent[1], "sentinel-from-file") {
		t.Fatalf("the file the critic read is not in the second request: %s", sent[1])
	}
	for i, text := range sent {
		if strings.Contains(text, secret) {
			t.Errorf("request %d carries the value", i+1)
		}
	}
}

func TestCriticRedactsEveryRequestToAModelOffThisMachine(t *testing.T) {
	dcredacttest.Use(t)
	secret := builtCredential()
	model := &recordingModel{name: "cloud-stand-in"}
	critic, repo := egressCritic(t, secret, nil, model)
	summary, err := critic.Judge(context.Background(), repo, "diff:\n+key = "+secret, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "MANVI-VERDICT[1]: PASS") {
		t.Fatalf("summary = %q", summary)
	}
	requireRedacted(t, model.requests(), secret)
}

// The critic is placed on its tier, which may be another provider than the
// session's; that provider is held to the same rule.
func TestCriticRedactsOnTheProviderItsTierPlacesItOn(t *testing.T) {
	dcredacttest.Use(t)
	secret := builtCredential()
	session := &recordingModel{name: "local", baseURL: "http://127.0.0.1:1/v1"}
	tier := &recordingModel{name: "cloud-stand-in"}
	def, ok := agents.NewRegistry().Get(criticRoleName)
	if !ok {
		t.Fatal("no built-in critic role")
	}
	spec := agents.TierSpec{Provider: tier.name, Model: "critic-model"}
	critic, repo := egressCritic(t, secret, agents.TierProfile{agents.Route(def, true, true, 1): spec}, session, tier)
	if _, err := critic.Judge(context.Background(), repo, "diff:\n+key = "+secret, 1); err != nil {
		t.Fatal(err)
	}
	if n := len(session.requests()); n != 0 {
		t.Fatalf("the session's model saw %d request(s)", n)
	}
	requireRedacted(t, tier.requests(), secret)
}

func TestCriticSendsNothingWithoutDcredactAndAsksAgainNextTime(t *testing.T) {
	t.Setenv(dcredact.BinaryEnv, filepath.Join(t.TempDir(), "absent"))
	model := &recordingModel{name: "cloud-stand-in"}
	critic, repo := egressCritic(t, builtCredential(), nil, model)
	_, err := critic.Judge(context.Background(), repo, "judge", 1)
	if err == nil || !strings.Contains(err.Error(), "dcredact") || !strings.Contains(err.Error(), "analysis suite") {
		t.Fatalf("err = %v, want the missing program and how to get it", err)
	}
	if n := len(model.requests()); n != 0 {
		t.Fatalf("requests = %d, want none", n)
	}
	// Installing it takes effect on the next verification.
	dcredacttest.Use(t)
	if _, err := critic.Judge(context.Background(), repo, "judge", 1); err != nil {
		t.Fatalf("after dcredact was installed: %v", err)
	}
}

func TestCriticOnALoopbackModelIsUnchanged(t *testing.T) {
	t.Setenv(dcredact.BinaryEnv, filepath.Join(t.TempDir(), "absent"))
	secret := builtCredential()
	model := &recordingModel{name: "local", baseURL: "http://127.0.0.1:1/v1"}
	critic, repo := egressCritic(t, secret, nil, model)
	if _, err := critic.Judge(context.Background(), repo, "diff:\n+key = "+secret, 1); err != nil {
		t.Fatal(err)
	}
	sent := model.requests()
	if len(sent) != 2 || !strings.Contains(sent[0], secret) || !strings.Contains(sent[1], secret) {
		t.Fatalf("loopback requests were changed: %d", len(sent))
	}
}

// A truncated diff loses the line it was cut in only where it is redacted.
func TestCriticCutsAPartialDiffLineOnlyOffThisMachine(t *testing.T) {
	dcredacttest.Use(t)
	const prompt = "evidence\n+a whole line\n+half-of-a-li\n[diff truncated]\n"
	for name, model := range map[string]*recordingModel{
		"remote":   {name: "cloud-stand-in"},
		"loopback": {name: "local", baseURL: "http://127.0.0.1:1/v1"},
	} {
		critic, repo := egressCritic(t, "nothing", nil, model)
		if _, err := critic.Judge(context.Background(), repo, prompt, 1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sent := model.requests()
		if len(sent) == 0 || !strings.Contains(sent[0], "a whole line") {
			t.Fatalf("%s: requests = %q", name, sent)
		}
		if kept := strings.Contains(sent[0], "half-of-a-li"); kept != (name == "loopback") {
			t.Errorf("%s: the partial line was kept: %v", name, kept)
		}
	}
}

// A tool result is JSON: a value first on a line, after a tab, or a quoted
// password has no boundary there unless it is looked behind.
func TestCriticRedactsWhatItsDiffToolReturns(t *testing.T) {
	dcredacttest.Use(t)
	token := "gh" + "p_" + strings.Repeat("aB3", 12)
	word := "Xk9fQ2" + strings.Repeat("mT7", 4)
	for name, shape := range map[string][2]string{
		"first on a line": {token + "\n", token},
		"after a tab":     {"token\t" + token + "\n", token},
		"quoted password": {`db_password = "` + word + "\"\n", word},
	} {
		model := &recordingModel{name: "cloud-stand-in", tool: "devcouncil_get_diff", args: `{}`}
		critic, repo := egressCritic(t, "nothing", nil, model)
		if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte(shape[0]), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := critic.Judge(context.Background(), repo, "judge", 1); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sent := model.requests()
		if len(sent) != 2 || !strings.Contains(sent[1], "shared.txt") {
			t.Fatalf("%s: the diff did not reach the second request: %q", name, sent)
		}
		if strings.Contains(sent[1], shape[1]) {
			t.Errorf("%s: the value was sent", name)
		}
	}
}
