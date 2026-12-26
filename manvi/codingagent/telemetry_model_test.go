package codingagent

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestModelPinningCodexLaunchArgs(t *testing.T) {
	base, err := codexLaunchArgsForOptions(Options{})
	if err != nil {
		t.Fatalf("empty model: %v", err)
	}
	if !slices.Equal(base, []string{"app-server"}) {
		t.Fatalf("empty model args = %v, want [app-server]", base)
	}

	pinned, err := codexLaunchArgsForOptions(Options{Model: "o3-mini"})
	if err != nil {
		t.Fatalf("pinned model: %v", err)
	}
	want := []string{"-c", `model="o3-mini"`, "app-server"}
	if !slices.Equal(pinned, want) {
		t.Fatalf("pinned model args = %v, want %v", pinned, want)
	}

	if _, err := codexLaunchArgsForOptions(Options{Model: "--evil"}); err == nil {
		t.Fatal("expected flag-like model to be rejected")
	}

	withTurns, err := codexLaunchArgsForOptions(Options{Model: "o3-mini", MaxTurns: 12})
	if err != nil {
		t.Fatalf("model + max_turns: %v", err)
	}
	// Codex has no max_turns setting, and 0.180.0 exits on an unknown -c key.
	if !slices.Equal(withTurns, want) {
		t.Fatalf("model + max_turns args = %v, want %v", withTurns, want)
	}

	local, err := codexLaunchArgsForOptions(Options{BaseURL: "http://127.0.0.1:8080/v1"})
	if err != nil {
		t.Fatalf("local endpoint: %v", err)
	}
	wantLocal := []string{
		"-c", `model_providers.manvi_endpoint={name = "manvi_endpoint", base_url = "http://127.0.0.1:8080/v1", wire_api = "responses"}`,
		"-c", `model_provider="manvi_endpoint"`,
		"app-server",
	}
	if !slices.Equal(local, wantLocal) {
		t.Fatalf("local endpoint args = %v, want %v", local, wantLocal)
	}

	if _, err := codexLaunchArgsForOptions(Options{MaxTurns: -1}); err == nil {
		t.Fatal("expected negative max_turns to be rejected")
	}

	codexEnv := codexExtraEnv(Options{BaseURL: "http://127.0.0.1:8080/v1"})
	if !slices.Contains(codexEnv, "OPENAI_BASE_URL=http://127.0.0.1:8080/v1") {
		t.Fatalf("codexExtraEnv = %v, want OPENAI_BASE_URL", codexEnv)
	}
	claudeEnv := claudeExtraEnv(Options{BaseURL: "http://127.0.0.1:8080/v1"})
	// Claude Code appends /v1/messages itself, and without its own token it sends
	// the stored login to whatever server the base URL names.
	want = []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:8080", "ANTHROPIC_AUTH_TOKEN=" + customEndpointToken}
	if !slices.Equal(claudeEnv, want) {
		t.Fatalf("claudeExtraEnv = %v, want %v", claudeEnv, want)
	}
	explicit := []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:9/v1", "ANTHROPIC_AUTH_TOKEN=mine"}
	if got := claudeExtraEnv(Options{BaseURL: "http://127.0.0.1:8080/v1", ExtraEnv: explicit}); !slices.Equal(got, explicit) {
		t.Fatalf("claudeExtraEnv = %v, want the caller's own values %v", got, explicit)
	}
	for _, opts := range []Options{
		{BaseURL: "http://127.0.0.1:8080", ExtraEnv: []string{"ANTHROPIC_AUTH_TOKEN=mine"}},
		{ExtraEnv: []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:8080", "ANTHROPIC_AUTH_TOKEN=mine"}},
	} {
		if got := strings.Join(claudeExtraEnv(opts), " "); strings.Contains(got, customEndpointToken) {
			t.Fatalf("the placeholder replaced the caller's token: %v", got)
		}
	}
	if got := claudeExtraEnv(Options{ExtraEnv: []string{"ANTHROPIC_BASE_URL=http://127.0.0.1:8080"}}); !slices.Contains(got, "ANTHROPIC_AUTH_TOKEN="+customEndpointToken) {
		t.Fatalf("a base URL given through ExtraEnv has no placeholder: %v", got)
	}
}

// Seat routing runs after the extra environment and unsets ANTHROPIC_AUTH_TOKEN,
// which put the seat's stored login back on its way to the custom endpoint.
func TestCustomEndpointTokenSurvivesSeatRouting(t *testing.T) {
	seat := envOverrides{
		unsetKeys: []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"},
		set:       []string{"CLAUDE_CONFIG_DIR=/seat"},
	}
	extra, applied := claudeLaunchEnv(Options{BaseURL: "http://127.0.0.1:8080/v1"}, seat)
	child := applyEnvOverrides(mergeExtraEnv([]string{"HOME=/h"}, extra), applied)
	if !slices.Contains(child, "ANTHROPIC_AUTH_TOKEN="+customEndpointToken) {
		t.Fatalf("child environment has no placeholder token: %v", child)
	}
	if _, applied := claudeLaunchEnv(Options{}, seat); !slices.Contains(applied.unsetKeys, "ANTHROPIC_AUTH_TOKEN") {
		t.Fatal("without a custom endpoint the seat must still unset the token")
	}
}

func TestModelPinningCodexVerify(t *testing.T) {
	dir := realTempDir(t)
	baseEffective := Effective{
		Cwd:               dir,
		ApprovalPolicy:    "never",
		ApprovalsReviewer: "user",
		Sandbox:           Sandbox{Type: "workspaceWrite"},
		Model:             "o3-mini",
		ModelProvider:     "openai",
	}
	baseEffective.Thread.ID = "thr_1"
	baseEffective.Thread.Cwd = dir
	baseEffective.Thread.Ephemeral = true

	s := &Codex{effective: baseEffective}
	opts := Options{Cwd: dir, Mode: "preapproved", Model: "o3-mini"}
	if err := s.verify(opts, "workspace-write", "never", "user"); err != nil {
		t.Fatalf("matching model rejected: %v", err)
	}

	mismatch := Options{Cwd: dir, Mode: "preapproved", Model: "gpt-5"}
	err := s.verify(mismatch, "workspace-write", "never", "user")
	if err == nil || !strings.Contains(err.Error(), "differs from requested model") {
		t.Fatalf("mismatched model error = %v, want mismatch error", err)
	}
}

func TestCodexTelemetryCapture(t *testing.T) {
	s := &Codex{
		started: true,
		turnID:  "turn_1",
		pending: map[string]*pendingRequest{},
		seen:    map[string]bool{},
	}
	s.effective.Thread.ID = "thr_1"

	// 1. Token usage notification updates accumulators without emitting a spurious event.
	ev, meaningful, err := s.event(packet{
		Method: "thread/tokenUsage/updated",
		Params: []byte(`{
			"threadId":"thr_1",
			"turnId":"turn_1",
			"tokenUsage":{
				"total":{
					"inputTokens":1200,
					"cachedInputTokens":300,
					"outputTokens":250,
					"reasoningOutputTokens":50
				}
			}
		}`),
	})
	if err != nil || meaningful {
		t.Fatalf("tokenUsage event = (%+v, %v, %v), want non-meaningful nil err", ev, meaningful, err)
	}

	// 2. Two completed items increment fallback step count.
	for _, raw := range []string{
		`{"threadId":"thr_1","turnId":"turn_1","item":{"id":"item_1","type":"commandExecution","status":"completed"}}`,
		`{"threadId":"thr_1","turnId":"turn_1","item":{"id":"item_2","type":"agentMessage","text":"done"}}`,
	} {
		if _, _, err := s.event(packet{Method: "item/completed", Params: []byte(raw)}); err != nil {
			t.Fatalf("item/completed: %v", err)
		}
	}

	// 3. turn/completed emits accumulated tokens and step count.
	doneEv, meaningful, err := s.event(packet{
		Method: "turn/completed",
		Params: []byte(`{"threadId":"thr_1","turn":{"id":"turn_1","status":"completed"}}`),
	})
	if err != nil || !meaningful {
		t.Fatalf("turn/completed = (%+v, %v, %v), want meaningful event", doneEv, meaningful, err)
	}
	if doneEv.PromptTokens != 1500 || doneEv.OutputTokens != 300 || doneEv.Steps != 2 {
		t.Fatalf("codex completion telemetry = (prompt=%d, out=%d, steps=%d), want (1500, 300, 2)",
			doneEv.PromptTokens, doneEv.OutputTokens, doneEv.Steps)
	}
}

func TestModelPinningClaudeInitVerification(t *testing.T) {
	dir := realTempDir(t)
	makeSession := func(requested string) *Claude {
		return &Claude{
			options:   Options{Cwd: dir, Mode: "preapproved", Model: requested},
			sessionID: "sess_1",
			build:     "2.1.300",
			reported:  "dontAsk",
			pending:   map[string]*claudePending{},
			seen:      map[string]bool{},
		}
	}

	initFrame := func(model string) claudeFrame {
		return claudeFrame{
			Type:      "system",
			Subtype:   "init",
			SessionID: "sess_1",
			Cwd:       dir,
			Mode:      "dontAsk",
			Model:     model,
			Version:   "2.1.300",
		}
	}

	// Exact match accepted.
	s1 := makeSession("claude-sonnet-4-6")
	if _, _, err := s1.system(initFrame("claude-sonnet-4-6")); err != nil {
		t.Fatalf("exact match rejected: %v", err)
	}
	if s1.effective.Model != "claude-sonnet-4-6" {
		t.Fatalf("effective.Model = %q, want claude-sonnet-4-6", s1.effective.Model)
	}

	// Snapshot suffix accepted.
	s2 := makeSession("claude-sonnet-4-6")
	if _, _, err := s2.system(initFrame("claude-sonnet-4-6-20260201")); err != nil {
		t.Fatalf("snapshot match rejected: %v", err)
	}

	// Mismatched model rejected.
	s3 := makeSession("claude-sonnet-4-6")
	if _, _, err := s3.system(initFrame("claude-haiku-4-5")); err == nil || !strings.Contains(err.Error(), "requested") {
		t.Fatalf("mismatched model error = %v, want mismatch error", err)
	}
}

func TestClaudeTelemetryCapture(t *testing.T) {
	s := &Claude{
		started: true,
		pending: map[string]*claudePending{},
		seen:    map[string]bool{},
	}

	// Assistant turn with usage.
	if _, _, err := s.assistant(claudeFrame{
		Type: "assistant",
		Message: []byte(`{
			"id":"msg_1",
			"content":[{"type":"text","text":"working"}],
			"usage":{"input_tokens":100,"cache_read_input_tokens":50,"output_tokens":20}
		}`),
	}); err != nil {
		t.Fatalf("assistant frame: %v", err)
	}

	// Result frame with explicit usage and num_turns takes precedence.
	ev, meaningful, err := s.result(claudeFrame{
		Type:         "result",
		Subtype:      "success",
		TotalCostUSD: 0.042,
		NumTurns:     3,
		Usage: &claudeUsage{
			InputTokens:              400,
			CacheCreationInputTokens: 100,
			CacheReadInputTokens:     50,
			OutputTokens:             125,
		},
	})
	if err != nil || !meaningful {
		t.Fatalf("result frame = (%+v, %v, %v)", ev, meaningful, err)
	}
	if ev.PromptTokens != 550 || ev.OutputTokens != 125 || ev.Steps != 3 || ev.CostUSD != 0.042 {
		t.Fatalf("claude completion telemetry = %+v, want prompt=550 out=125 steps=3 cost=0.042", ev)
	}

	// Fallback when result frame omits usage and num_turns.
	s2 := &Claude{
		started: true,
		pending: map[string]*claudePending{},
		seen:    map[string]bool{},
	}
	for range 2 {
		if _, _, err := s2.assistant(claudeFrame{
			Type: "assistant",
			Message: []byte(`{
				"id":"msg_a",
				"content":[{"type":"text","text":"step"}],
				"usage":{"input_tokens":75,"output_tokens":15}
			}`),
		}); err != nil {
			t.Fatalf("assistant fallback frame: %v", err)
		}
	}
	ev2, _, err := s2.result(claudeFrame{Type: "result", Subtype: "success"})
	if err != nil {
		t.Fatalf("result fallback frame: %v", err)
	}
	if ev2.PromptTokens != 150 || ev2.OutputTokens != 30 || ev2.Steps != 2 {
		t.Fatalf("claude fallback telemetry = (prompt=%d, out=%d, steps=%d), want (150, 30, 2)",
			ev2.PromptTokens, ev2.OutputTokens, ev2.Steps)
	}
}

// realTempDir is t.TempDir() with symlinks resolved: the session checks compare
// the checkout a provider reports with the resolved one, and on macOS the temp
// root (/var/folders) is a symlink into /private.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return dir
}
