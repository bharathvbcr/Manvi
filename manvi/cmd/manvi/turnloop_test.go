package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// These pin what each of the three faces hands the agent loop, observed from
// outside the loop rather than read off the source: the output bound that
// reaches the wire, and whether the end-of-turn check is listening on the bus
// the loop actually dispatches on.
//
// The check is probed with a truncated first answer. The sensor's first rule
// is that a cut-off answer is not a finished one, so with the sensor attached
// the loop bounces and the model is asked a second time; without it the turn
// ends on the first reply. A sensor registered on the wrong bus is
// indistinguishable from no sensor, which is the drift this guards.

// truncatedThenDone is a model whose first answer hits the output cap and whose
// second finishes. Each answer reports a distinct spend, so a face that sums
// the turn's usage can be checked against 300 in / 30 out.
func truncatedThenDone() *replay.Provider {
	return replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "half an ans"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "half an ans"}}},
				StopReason: llm.StopMaxTokens,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
			},
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "the whole answer"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "the whole answer"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 200, OutputTokens: 20},
			},
		},
	})
}

// tuiTurn runs one TUI submission against p with the given flag overrides and
// returns what the provider was asked.
func tuiTurn(t *testing.T, p *replay.Provider, set map[string]string) []llm.Request {
	t.Helper()
	h := tuiTurnHost(t, p, set)
	if err := h.Submit(context.Background(), "S1", "answer me"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return p.Requests()
}

// tuiTurnHost is a TUI host with one session, S1, attached to p, in a
// repository of its own.
func tuiTurnHost(t *testing.T, p *replay.Provider, set map[string]string) *harnessHost {
	t.Helper()
	return tuiTurnHostWithProvider(t, p, "m", set)
}

func tuiTurnHostWithProvider(t *testing.T, p llm.Provider, model string, set map[string]string) *harnessHost {
	t.Helper()
	// The sensor captures a baseline of the working tree, so the turn runs in
	// a repository of its own, with the native surface production builds.
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	reg := registryWith(t, set)
	native, pipeline, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Fatalf("the native tool surface could not be built: %v", err)
	}
	models := llm.NewRegistry()
	if err := models.Register(p); err != nil {
		t.Fatal(err)
	}
	s := &tuiSession{
		id: "S1", storeID: "0123456789abcdef0123456789abcdef",
		log:      newSessionLog(),
		native:   native,
		pipeline: pipeline,
		subMeter: &subAgentMeter{},
		provider: p, registry: models, model: model,
	}
	h := &harnessHost{reg: reg, sessions: map[string]*tuiSession{"S1": s}}
	t.Cleanup(func() { _ = h.closeSessionStore() }) // flushes first
	return h
}

// TestTheTUIBoundsOutputAtItsDefault: the TUI names an output bound of its own
// rather than leaving it to the adapter.
func TestTheTUIBoundsOutputAtItsDefault(t *testing.T) {
	reqs := tuiTurn(t, truncatedThenDone(), nil)
	if len(reqs) == 0 {
		t.Fatal("the model was never asked")
	}
	if got := reqs[0].MaxTokens; got != 8192 {
		t.Fatalf("TUI request MaxTokens = %d, want the face's default 8192", got)
	}
}

// TestTheTUITestRegistryReadsNeitherTheEnvironmentNorAnyFile pins the property
// TestTheTUIBoundsOutputAtItsDefault relies on: registryWith, which tuiTurnHost
// builds its host on, never calls LoadEnv and opens no config file, so every flag
// resolves from its default whatever MANVI_* variables or user config the machine
// running the suite has. It sets the provider and the output cap in the
// environment and names a user config holding the provider, then asks each flag's
// origin. It characterises the helper; it does not show that production ignores
// the environment (newRegistry honours both, which other tests cover).
func TestTheTUITestRegistryReadsNeitherTheEnvironmentNorAnyFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	user := filepath.Join(home, "user-config.yaml")
	if err := os.WriteFile(user, []byte("llm.provider.default: local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envUserConfig, user)
	t.Setenv(flags.EnvKey(flags.LLMDefaultProvider), "local")
	t.Setenv(flags.EnvKey(flags.LLMLocalMaxOutputTokens), "1234")
	reg := registryWith(t, nil)
	for _, key := range []string{flags.LLMDefaultProvider, flags.LLMLocalMaxOutputTokens} {
		v, err := reg.Lookup(key)
		if err != nil {
			t.Fatal(err)
		}
		if v.Origin != flags.OriginDefault {
			t.Fatalf("%s resolved from %v (%q); the TUI test helper's registry is not hermetic", key, v.Origin, v.Raw)
		}
	}
	prov, _, err := reg.String(flags.LLMDefaultProvider)
	if err != nil {
		t.Fatal(err)
	}
	if got := tuiMaxTokens(prov); got != 8192 {
		t.Fatalf("tuiMaxTokens(%q) = %d, want the face's default 8192", prov, got)
	}
}

// TestTheTUIBoundsOutputAtTheLocalCap: with the local provider attached, the
// TUI leaves MaxTokens at 0 so local.Adapter applies the discovered and clamped
// output cap (and honours any smaller operator cap in llm.local.max_output_tokens).
func TestTheTUIBoundsOutputAtTheLocalCap(t *testing.T) {
	p := replay.New(replay.Fixture{
		Provider: "local",
		Capabilities: []llm.Capability{{
			Provider: "local", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "done"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
			},
		},
	})
	reqs := tuiTurn(t, p, map[string]string{
		"llm.provider.default":        "local",
		"llm.local.max_output_tokens": "1234",
	})
	if len(reqs) == 0 {
		t.Fatal("the model was never asked")
	}
	if got := reqs[0].MaxTokens; got != 0 {
		t.Fatalf("TUI request MaxTokens = %d, want 0 (delegated to local adapter)", got)
	}
}

// TestTheTUILocalAdapterClampsOutputToSmallDiscoveredWindow exercises the TUI
// submit path against a real local.Adapter talking to a server that reports
// n_ctx: 8192 on /props. With default flags (llm.local.max_output_tokens=16384)
// the TUI must delegate the cap to local.Adapter so it clamps to 4096 instead
// of failing Capability.Validate; an explicit smaller cap (1234) is still
// honoured.
func TestTheTUILocalAdapterClampsOutputToSmallDiscoveredWindow(t *testing.T) {
	const model = "qwen-local"
	tests := []struct {
		name      string
		extraFlag map[string]string
		wantMax   int64
	}{
		{
			name:    "default_flags_clamped_to_half_window",
			wantMax: 4096,
		},
		{
			name: "explicit_smaller_cap_honored",
			extraFlag: map[string]string{
				flags.LLMLocalMaxOutputTokens: "1234",
			},
			wantMax: 1234,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var sentMaxTokens atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
				case "/props":
					_ = json.NewEncoder(w).Encode(map[string]any{"default_generation_settings": map[string]any{"n_ctx": 8192}})
				case "/v1/chat/completions":
					var body struct {
						MaxTokens int `json:"max_tokens"`
					}
					_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body)
					sentMaxTokens.Store(int64(body.MaxTokens))
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			set := map[string]string{
				flags.LLMDefaultProvider: "local",
				flags.LLMLocalBaseURL:    srv.URL + "/v1",
			}
			for k, v := range tc.extraFlag {
				set[k] = v
			}

			reg := registryWith(t, set)
			cfg, err := harnessrun.DefaultLocalConfig(reg)
			if err != nil {
				t.Fatalf("localConfig: %v", err)
			}
			adapter := local.New(cfg, nil)
			h := tuiTurnHostWithProvider(t, adapter, model, set)
			if err := h.Submit(context.Background(), "S1", "answer me"); err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if got := sentMaxTokens.Load(); got != tc.wantMax {
				t.Fatalf("sent max_tokens = %d, want %d", got, tc.wantMax)
			}
		})
	}
}

// TestTheTUIsEndOfTurnCheckIsOnTheLoopsBus: a truncated answer is bounced.
func TestTheTUIsEndOfTurnCheckIsOnTheLoopsBus(t *testing.T) {
	reqs := tuiTurn(t, truncatedThenDone(), nil)
	if len(reqs) != 2 {
		t.Fatalf("the model was asked %d time(s), want 2: a truncated answer the sensor "+
			"did not bounce means the check is not listening on the loop's bus", len(reqs))
	}
}

// TestASubAgentLeavesTheOutputBoundToTheAdapterAndHasNoSensor: a child names no
// output bound, and has no end-of-turn check of its own — its written paths
// come back to the parent, whose check covers them (SubAgentResult.Wrote).
// The loop's built-in truncated continuation still finishes a cut-off answer,
// while the absence of any forwarded verify.report proves no sensor ran on the
// child's bus.
func TestASubAgentLeavesTheOutputBoundToTheAdapterAndHasNoSensor(t *testing.T) {
	p := truncatedThenDone()
	models := llm.NewRegistry()
	if err := models.Register(p); err != nil {
		t.Fatal(err)
	}
	sink := &capturingSink{}
	r := &subAgentRunner{}
	r.attach(subAgentConfig{
		provider: p, models: models, model: "m",
		registry: tools.NewRegistry(bus.New()), systemPrompt: "child prompt",
		sink: sink,
	})
	if _, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label: "worker", Prompt: "answer me", ReadOnly: true,
	}); err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}
	reqs := p.Requests()
	if len(reqs) != 2 {
		t.Fatalf("the child was asked %d time(s), want 2: the loop's built-in truncated "+
			"continuation should bounce the cut-off answer once", len(reqs))
	}
	lastMsg := reqs[1].Messages[len(reqs[1].Messages)-1]
	if got := lastMsg.Text(); got != agent.TruncatedBouncePrompt() {
		t.Fatalf("bounce prompt = %q, want %q", got, agent.TruncatedBouncePrompt())
	}
	for _, ev := range sink.events {
		if ev.Kind == ui.KindVerifyReport {
			t.Fatalf("child emitted %s (%+v), want no end-of-turn sensor report", ev.Kind, ev)
		}
	}
	if got := reqs[0].MaxTokens; got != 0 {
		t.Fatalf("child request MaxTokens = %d, want 0 (left to the adapter)", got)
	}
}

// TestHeadlessRunLeavesTheOutputBoundToTheAdapterAndChecksTheTurn drives the
// shipped binary. `manvi run` names no output bound — the local adapter then
// applies the window it discovered, which is the point of leaving it zero —
// and its end-of-turn check bounces a truncated answer like the TUI's does.
func TestHeadlessRunLeavesTheOutputBoundToTheAdapterAndChecksTheTurn(t *testing.T) {
	model := &e2eModel{reply: func(turn int) (map[string]any, string) {
		if turn == 1 {
			return map[string]any{"content": "half an ans"}, "length"
		}
		return map[string]any{"content": "the whole answer"}, "stop"
	}}
	base := model.start(t)
	repo := e2eRepo(t)

	state := t.TempDir()
	out, status := e2eRun(t, repo, base, "answer me", "MANVI_STATE_DIR="+state)
	if status != 0 {
		t.Fatalf("exit %d\n%s", status, out)
	}
	seen := model.seen()
	if len(seen) != 2 {
		t.Fatalf("the model server saw %d request(s), want 2: a truncated answer the sensor "+
			"did not bounce means the check is not listening on the loop's bus\n%s", len(seen), out)
	}
	// Not the TUI's 8192: the bound is the adapter's, from discovery.
	if got := seen[0].MaxTokens; got == 8192 || got <= 0 {
		t.Fatalf("run sent max_tokens=%d, want the adapter's discovered bound", got)
	}

	// The session store is the durable record of the turn; the check's report
	// is in it whatever the face printed.
	var verified bool
	walkErr := filepath.WalkDir(state, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// #nosec G304 -- a path under this test's own t.TempDir.
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), "verify/report") {
			verified = true
		}
		return err
	})
	if walkErr != nil {
		t.Fatal(walkErr)
	}
	if !verified {
		t.Fatal("the saved session records no end-of-turn check")
	}
}

// lookupsThenDone is a model that makes five single find_files lookups, one
// per step, and then answers.
func lookupsThenDone() *replay.Provider {
	turns := []replay.Turn{}
	for i, pattern := range []string{"*.go", "*.md", "*.txt", "*.json", "*.yaml"} {
		id := llm.CallID(fmt.Sprintf("f%d", i+1))
		args := []byte(fmt.Sprintf(`{"pattern":%q}`, pattern))
		turns = append(turns, replay.Turn{
			Chunks: []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: id, ToolName: "devcouncil_find_files"}},
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: id, Name: "devcouncil_find_files", Arguments: args},
			}},
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
		})
	}
	turns = append(turns, replay.Turn{
		Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "done"}},
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	})
	return replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: turns,
	})
}

// Consecutive lone lookups run without refusal or scolding on default turns.
func TestTheFaceRunsSerialLookupsWithoutRefusal(t *testing.T) {
	reqs := tuiTurn(t, lookupsThenDone(), nil)
	if len(reqs) == 0 {
		t.Fatal("the model was never asked")
	}
	var sent strings.Builder
	for _, m := range reqs[len(reqs)-1].Messages {
		for _, b := range m.Content {
			if r, ok := b.(llm.ToolResultBlock); ok {
				for _, part := range r.Content {
					if tb, ok := part.(llm.TextBlock); ok {
						sent.WriteString(tb.Text)
					}
				}
			}
		}
	}
	if strings.Contains(sent.String(), "refused, not run") || strings.Contains(sent.String(), "[harness:") {
		t.Fatalf("serial lookups were refused or scolded: %q", sent.String())
	}
}

// scriptedTurns is a model that sends the given tool calls one per step and
// then answers.
func scriptedTurns(calls [][2]string) *replay.Provider {
	turns := []replay.Turn{}
	for i, c := range calls {
		id := llm.CallID(fmt.Sprintf("c%d", i+1))
		turns = append(turns, replay.Turn{
			Chunks: []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: id, ToolName: c[0]}},
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: id, Name: c[0], Arguments: []byte(c[1])},
			}},
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
		})
	}
	turns = append(turns, replay.Turn{
		Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "done"}},
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	})
	return replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: turns,
	})
}

// End to end through a face: a file read by a top-level devcouncil_read_file
// satisfies the overwrite guard so a subsequent write can pass.
func TestATopLevelReadSatisfiesTheOverwriteGuard(t *testing.T) {
	const write = `{"path":"x.go","content":"package x"}`
	for _, c := range []struct {
		name    string
		read    [2]string
		refused bool
	}{
		{"top-level read", [2]string{"devcouncil_read_file", `{"path":"x.go"}`}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := scriptedTurns([][2]string{c.read, {"devcouncil_write_file", write}})
			h := tuiTurnHost(t, p, nil)
			if err := os.WriteFile("x.go", []byte("package x\n\nfunc Keep() {}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := h.Submit(context.Background(), "S1", "go"); err != nil {
				t.Fatalf("Submit: %v", err)
			}
			reqs := p.Requests()
			var results []string
			for _, m := range reqs[len(reqs)-1].Messages {
				for _, b := range m.Content {
					if r, ok := b.(llm.ToolResultBlock); ok {
						var sb strings.Builder
						for _, part := range r.Content {
							if tb, ok := part.(llm.TextBlock); ok {
								sb.WriteString(tb.Text)
							}
						}
						results = append(results, sb.String())
					}
				}
			}
			if len(results) < 2 {
				t.Fatalf("want two tool results, got %d: %q", len(results), results)
			}
			got := strings.Contains(results[1], "not been read in full")
			if got != c.refused {
				t.Fatalf("overwrite refused = %v, want %v: %q", got, c.refused, results[1])
			}
		})
	}
}

// simpleProvider returns a replay provider that responds with "ok" for the
// given number of turns under the specified provider name.
func simpleProvider(providerName string, turns int) *replay.Provider {
	script := make([]replay.Turn, turns)
	for i := range script {
		script[i] = replay.Turn{
			Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "ok"}},
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
		}
	}
	return replay.New(replay.Fixture{
		Provider: providerName,
		Capabilities: []llm.Capability{{
			Provider: providerName, Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: script,
	})
}

// turnRegistry is the registry the last turn ran with: the session's projected
// dynamic registry while dynamic mode is on (it carries activations between
// turns), otherwise the base pipeline. The base pipeline itself is never
// mutated by a turn.
func turnRegistry(s *tuiSession) *tools.Registry {
	if s.dynamicTools != nil {
		return s.dynamicTools
	}
	return s.pipeline
}

// discoveryToolCount is how many registered tools exist only to discover other
// tools; the full profile leaves them out.
func discoveryToolCount(r *tools.Registry) int {
	n := 0
	for _, s := range r.Schemas() {
		if s.Name == tools.SearchToolName || s.Name == tools.ActivateToolName {
			n++
		}
	}
	return n
}

func hasToolSchema(schemas []llm.ToolSchema, name string) bool {
	return slices.ContainsFunc(schemas, func(s llm.ToolSchema) bool {
		return s.Name == name
	})
}

// TestTUIDynamicToolModeAcrossMultiTurnSessions verifies that prepareTurn syncs
// dynamic mode with SetDynamicMode: first turn activates core tools on local,
// consecutive dynamic turns preserve extended groups activated earlier, disabling
// llm.local.dynamic_tools or switching to a non-local provider turns dynamic
// mode off and restores all schemas, and switching back to local re-enables
// dynamic mode with prior activations intact.
func TestTUIDynamicToolModeAcrossMultiTurnSessions(t *testing.T) {
	t.Run("flag toggle preserves activations and restores all schemas", func(t *testing.T) {
		ctx := context.Background()
		p := simpleProvider("local", 4)
		h := tuiTurnHost(t, p, map[string]string{flags.LLMLocalDynamicTools: "true"})
		s := h.sessions["S1"]
		allCount := len(s.pipeline.Schemas())
		discoveryCount := discoveryToolCount(s.pipeline)

		// Turn 1: local with dynamic tools enabled activates core tools only.
		if err := h.Submit(ctx, "S1", "turn 1"); err != nil {
			t.Fatalf("turn 1 Submit: %v", err)
		}
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 1: expected dynamic mode to be enabled on local")
		}
		if !slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupCore) {
			t.Fatalf("turn 1: expected %q in ActiveGroups, got %v", tools.GroupCore, turnRegistry(s).ActiveGroups())
		}
		if slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupArtifact) {
			t.Fatalf("turn 1: expected %q not yet active, got %v", tools.GroupArtifact, turnRegistry(s).ActiveGroups())
		}
		reqs := p.Requests()
		if len(reqs) != 1 {
			t.Fatalf("turn 1: got %d requests, want 1", len(reqs))
		}
		if len(reqs[0].Tools) >= allCount {
			t.Fatalf("turn 1: expected narrowed tool schemas (< %d), got %d", allCount, len(reqs[0].Tools))
		}

		// Activate an extended group during Turn 1.
		activated, err := turnRegistry(s).Activate(tools.GroupArtifact)
		if err != nil {
			t.Fatalf("Activate(%q): %v", tools.GroupArtifact, err)
		}
		if len(activated) == 0 {
			t.Fatalf("Activate(%q) returned no tools", tools.GroupArtifact)
		}
		extTool := activated[0]

		// Turn 2: dynamic mode stays enabled and preserves the activated artifact group.
		if err := h.Submit(ctx, "S1", "turn 2"); err != nil {
			t.Fatalf("turn 2 Submit: %v", err)
		}
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 2: expected dynamic mode to remain enabled")
		}
		if !slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupArtifact) {
			t.Fatalf("turn 2: expected %q to stay active, got %v", tools.GroupArtifact, turnRegistry(s).ActiveGroups())
		}
		reqs = p.Requests()
		if !hasToolSchema(reqs[1].Tools, extTool) {
			t.Fatalf("turn 2: expected activated tool %q in offered schemas", extTool)
		}

		// Turn 3: disabling llm.local.dynamic_tools turns dynamic mode off and restores all schemas.
		if err := h.reg.Set(flags.Human, flags.LLMLocalDynamicTools, "false"); err != nil {
			t.Fatalf("Set(%q=false): %v", flags.LLMLocalDynamicTools, err)
		}
		if err := h.Submit(ctx, "S1", "turn 3"); err != nil {
			t.Fatalf("turn 3 Submit: %v", err)
		}
		if s.pipeline.IsDynamic() {
			t.Fatal("turn 3: expected dynamic mode to be disabled when llm.local.dynamic_tools=false")
		}
		reqs = p.Requests()
		// The full profile offers every tool except the two discovery tools,
		// which exist only to fetch what a narrowed set omits.
		if got, want := len(reqs[2].Tools), allCount-discoveryCount; got != want {
			t.Fatalf("turn 3: offered %d tools, want all %d non-discovery schemas", got, want)
		}

		// Turn 4: re-enabling llm.local.dynamic_tools re-enables dynamic mode with a fresh turn registry (the earlier activations are dropped).
		if err := h.reg.Set(flags.Human, flags.LLMLocalDynamicTools, "true"); err != nil {
			t.Fatalf("Set(%q=true): %v", flags.LLMLocalDynamicTools, err)
		}
		if err := h.Submit(ctx, "S1", "turn 4"); err != nil {
			t.Fatalf("turn 4 Submit: %v", err)
		}
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 4: expected dynamic mode to be re-enabled")
		}
		// Leaving dynamic mode drops the projected registry, so re-entering it
		// starts fresh rather than leaking the earlier activations.
		if slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupArtifact) {
			t.Fatalf("turn 4: expected %q not to survive a dynamic-off turn, got %v", tools.GroupArtifact, turnRegistry(s).ActiveGroups())
		}
		reqs = p.Requests()
		if hasToolSchema(reqs[3].Tools, extTool) {
			t.Fatalf("turn 4: previously activated tool %q leaked into the fresh dynamic turn", extTool)
		}
		if len(reqs[3].Tools) >= allCount {
			t.Fatalf("turn 4: expected narrowed dynamic schemas (< %d), got %d", allCount, len(reqs[3].Tools))
		}
	})

	t.Run("provider switch to anthropic and back to local", func(t *testing.T) {
		ctx := context.Background()
		localProv := simpleProvider("local", 3)
		h := tuiTurnHost(t, localProv, map[string]string{flags.LLMLocalDynamicTools: "true"})
		s := h.sessions["S1"]
		// The base pipeline is not dynamic, so ActiveSchemas is every tool a static
		// turn offers: the discovery-only tools are never part of it.
		allCount := len(s.pipeline.ActiveSchemas())

		// Turn 1 on local activates core tools.
		if err := h.Submit(ctx, "S1", "turn 1"); err != nil {
			t.Fatalf("turn 1 Submit: %v", err)
		}
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 1: expected dynamic mode enabled on local")
		}
		if slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupArtifact) {
			t.Fatalf("turn 1: expected %q not yet active, got %v", tools.GroupArtifact, turnRegistry(s).ActiveGroups())
		}

		// Activate extended artifact group.
		activated, err := turnRegistry(s).Activate(tools.GroupArtifact)
		if err != nil {
			t.Fatalf("Activate(%q): %v", tools.GroupArtifact, err)
		}
		if len(activated) == 0 {
			t.Fatalf("Activate(%q) returned no tools", tools.GroupArtifact)
		}
		extTool := activated[0]

		// Turn 2 on local keeps extended artifact group active.
		if err := h.Submit(ctx, "S1", "turn 2"); err != nil {
			t.Fatalf("turn 2 Submit: %v", err)
		}
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 2: expected dynamic mode enabled on local")
		}
		if !slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupArtifact) {
			t.Fatalf("turn 2: expected %q to stay active, got %v", tools.GroupArtifact, turnRegistry(s).ActiveGroups())
		}
		if !hasToolSchema(localProv.Requests()[1].Tools, extTool) {
			t.Fatalf("turn 2: expected %q in offered schemas", extTool)
		}

		// Turn 3: switch provider to anthropic -> dynamic mode turns off and all schemas are offered.
		anthProv := simpleProvider("anthropic", 1)
		anthModels := llm.NewRegistry()
		if err := anthModels.Register(anthProv); err != nil {
			t.Fatal(err)
		}
		s.provider = anthProv
		s.registry = anthModels
		if err := h.Submit(ctx, "S1", "turn 3"); err != nil {
			t.Fatalf("turn 3 Submit: %v", err)
		}
		// The tool profile is provider-independent: the default stays dynamic on
		// anthropic, and the activation made on local stays in force.
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 3: expected dynamic mode to stay on for anthropic")
		}
		anthReqs := anthProv.Requests()
		if len(anthReqs) != 1 {
			t.Fatalf("turn 3: got %d anthropic requests, want 1", len(anthReqs))
		}
		if got := len(anthReqs[0].Tools); got >= allCount {
			t.Fatalf("turn 3: anthropic offered %d tools, want a narrowed set (< %d)", got, allCount)
		}
		if !hasToolSchema(anthReqs[0].Tools, extTool) {
			t.Fatalf("turn 3: anthropic lost the previously activated tool %q", extTool)
		}

		// Turn 4: switch back to local -> dynamic mode never left, so the prior artifact activation is intact.
		localModels := llm.NewRegistry()
		if err := localModels.Register(localProv); err != nil {
			t.Fatal(err)
		}
		s.provider = localProv
		s.registry = localModels
		if err := h.Submit(ctx, "S1", "turn 4"); err != nil {
			t.Fatalf("turn 4 Submit: %v", err)
		}
		if !turnRegistry(s).IsDynamic() {
			t.Fatal("turn 4: expected dynamic mode re-enabled on local")
		}
		if !slices.Contains(turnRegistry(s).ActiveGroups(), tools.GroupArtifact) {
			t.Fatalf("turn 4: expected %q active after switching back to local, got %v", tools.GroupArtifact, turnRegistry(s).ActiveGroups())
		}
		localReqs := localProv.Requests()
		if len(localReqs) != 3 {
			t.Fatalf("turn 4: got %d local requests, want 3", len(localReqs))
		}
		if !hasToolSchema(localReqs[2].Tools, extTool) {
			t.Fatalf("turn 4: expected previously activated tool %q in offered schemas", extTool)
		}
		if len(localReqs[2].Tools) >= allCount {
			t.Fatalf("turn 4: expected narrowed dynamic schemas (< %d), got %d", allCount, len(localReqs[2].Tools))
		}
	})
}

// TestLocalFullToolSurfaceIsByteIdenticalAcrossStepsAndTurns verifies that
// local sessions with llm.local.tool_surface=full start with dynamic mode disabled, declare all
// registered non-discovery tools on step 1, and send byte-identical serialized
// tools JSON across multi-step and multi-turn runs.
func TestLocalFullToolSurfaceIsByteIdenticalAcrossStepsAndTurns(t *testing.T) {
	ctx := context.Background()
	localProv := replay.New(replay.Fixture{
		Provider: "local",
		Capabilities: []llm.Capability{{
			Provider: "local", Model: "m", ContextWindow: 32768,
			MaxOutputTokens: 16384, SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{
			// Turn 1, Step 1: call an extended tool directly without activating it first.
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{
							ID:        "call-1",
							Name:      "devcouncil_list_artifacts",
							Arguments: json.RawMessage(`{}`),
						},
					},
				},
				StopReason: llm.StopToolUse,
			},
			// Turn 1, Step 2: finish turn 1 after tool result.
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "turn 1 done"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 1 done"}}},
				StopReason: llm.StopEndTurn,
			},
			// Turn 2, Step 1: call another tool.
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{
							ID:        "call-2",
							Name:      "devcouncil_git_status",
							Arguments: json.RawMessage(`{}`),
						},
					},
				},
				StopReason: llm.StopToolUse,
			},
			// Turn 2, Step 2: finish turn 2.
			{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "turn 2 done"}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 2 done"}}},
				StopReason: llm.StopEndTurn,
			},
		},
	})

	h := tuiTurnHost(t, localProv, map[string]string{flags.LLMLocalToolSurface: flags.ToolSurfaceFull})
	s := h.sessions["S1"]
	wantCount := len(s.pipeline.ActiveSchemas())

	if err := h.Submit(ctx, "S1", "list artifacts"); err != nil {
		t.Fatalf("turn 1 Submit: %v", err)
	}
	if turnRegistry(s).IsDynamic() {
		t.Fatal("a local session with the full surface must start with IsDynamic() == false")
	}

	if err := h.Submit(ctx, "S1", "check git status"); err != nil {
		t.Fatalf("turn 2 Submit: %v", err)
	}
	if turnRegistry(s).IsDynamic() {
		t.Fatal("turn 2 of a local session with the full surface must keep IsDynamic() == false")
	}

	reqs := localProv.Requests()
	if len(reqs) != 4 {
		t.Fatalf("got %d requests across 2 multi-step turns, want 4", len(reqs))
	}
	if got := len(reqs[0].Tools); got != wantCount {
		t.Fatalf("step 1 offered %d tools, want all %d static tools", got, wantCount)
	}
	if !hasToolSchema(reqs[0].Tools, "devcouncil_list_artifacts") || !hasToolSchema(reqs[0].Tools, "devcouncil_git_status") {
		t.Fatal("step 1 missing extended tools under default static local mode")
	}

	firstBytes, err := json.Marshal(reqs[0].Tools)
	if err != nil {
		t.Fatalf("marshal step 1 tools: %v", err)
	}
	for i := 1; i < len(reqs); i++ {
		gotBytes, err := json.Marshal(reqs[i].Tools)
		if err != nil {
			t.Fatalf("marshal request %d tools: %v", i, err)
		}
		if !bytes.Equal(firstBytes, gotBytes) {
			t.Fatalf("request %d serialized tools JSON differed from step 1 (KV cache invalidation)", i)
		}
	}
}
