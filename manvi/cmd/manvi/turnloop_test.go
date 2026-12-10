package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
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
	// The sensor captures a baseline of the working tree, so the turn runs in
	// a repository of its own, with the native surface production builds.
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	reg := registryWith(t, set)
	native, pipeline, err := nativeToolsWith(reg, nil)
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
		provider: p, registry: models, model: "m",
	}
	return &harnessHost{reg: reg, sessions: map[string]*tuiSession{"S1": s}}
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
	if got := tuiMaxTokens(reg); got != 8192 {
		t.Fatalf("tuiMaxTokens = %d, want the face's default 8192", got)
	}
}

// TestTheTUIBoundsOutputAtTheLocalCap: with the local provider selected, the
// operator's local output cap is the bound.
func TestTheTUIBoundsOutputAtTheLocalCap(t *testing.T) {
	reqs := tuiTurn(t, truncatedThenDone(), map[string]string{
		"llm.provider.default":        "local",
		"llm.local.max_output_tokens": "1234",
	})
	if len(reqs) == 0 {
		t.Fatal("the model was never asked")
	}
	if got := reqs[0].MaxTokens; got != 1234 {
		t.Fatalf("TUI request MaxTokens = %d, want the local cap 1234", got)
	}
}

// TestTheTUIsEndOfTurnCheckIsOnTheLoopsBus: a truncated answer is verified by
// the sensor on the loop's bus and recorded without bouncing.
func TestTheTUIsEndOfTurnCheckIsOnTheLoopsBus(t *testing.T) {
	p := truncatedThenDone()
	h := tuiTurnHost(t, p, nil)
	if err := h.Submit(context.Background(), "S1", "answer me"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if reqs := p.Requests(); len(reqs) != 1 {
		t.Fatalf("the model was asked %d time(s), want 1 (no bounce loop)", len(reqs))
	}
	s := h.sessions["S1"]
	got := reports(t, s.log)
	if len(got) != 1 || got[0].Verdict != "failed" || got[0].Source != "output cap" {
		t.Fatalf("reports = %+v, want one failed output-cap report from the sensor on the loop's bus", got)
	}
}

// TestASubAgentLeavesTheOutputBoundToTheAdapterAndHasNoSensor: a child names no
// output bound, and has no end-of-turn check of its own — its written paths
// come back to the parent, whose check covers them (SubAgentResult.Wrote).
func TestASubAgentLeavesTheOutputBoundToTheAdapterAndHasNoSensor(t *testing.T) {
	p := truncatedThenDone()
	models := llm.NewRegistry()
	if err := models.Register(p); err != nil {
		t.Fatal(err)
	}
	r := &subAgentRunner{}
	r.attach(subAgentConfig{
		provider: p, models: models, model: "m",
		registry: tools.NewRegistry(bus.New()), systemPrompt: "child prompt",
	})
	if _, err := r.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label: "worker", Prompt: "answer me", ReadOnly: true,
	}); err != nil {
		t.Fatalf("RunSubAgent: %v", err)
	}
	reqs := p.Requests()
	if len(reqs) != 1 {
		t.Fatalf("the child was asked %d time(s), want 1: a child has no end-of-turn check, "+
			"so nothing bounces its truncated answer", len(reqs))
	}
	if got := reqs[0].MaxTokens; got != 0 {
		t.Fatalf("child request MaxTokens = %d, want 0 (left to the adapter)", got)
	}
}

// TestHeadlessRunLeavesTheOutputBoundToTheAdapterAndChecksTheTurn drives the
// shipped binary. `manvi run` names no output bound — the local adapter then
// applies the window it discovered, which is the point of leaving it zero —
// and its end-of-turn check records a failed report for a truncated answer
// without bouncing.
func TestHeadlessRunLeavesTheOutputBoundToTheAdapterAndChecksTheTurn(t *testing.T) {
	model := &e2eModel{reply: func(turn int) (map[string]any, string) {
		return map[string]any{"content": "half an ans"}, "length"
	}}
	base := model.start(t)
	repo := e2eRepo(t)

	state := t.TempDir()
	out, status := e2eRun(t, repo, base, "answer me", "MANVI_STATE_DIR="+state)
	if status != 3 {
		t.Fatalf("exit %d, want 3 (output cap)\n%s", status, out)
	}
	seen := model.seen()
	if len(seen) != 1 {
		t.Fatalf("the model server saw %d request(s), want 1 (no bounce loop)\n%s", len(seen), out)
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

// Consecutive single read-only lookups run cleanly without refusal or scolding,
// regardless of whether the deprecated harness.serial_lookups flag is set.
func TestTheFaceRunsConsecutiveSingleLookupsWithoutRefusal(t *testing.T) {
	for _, c := range []struct {
		name string
		set  map[string]string
	}{
		{"default", nil},
		{"deprecated refuse", map[string]string{serialLookupsKey: "refuse"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			reqs := tuiTurn(t, lookupsThenDone(), c.set)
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
				t.Fatalf("consecutive single lookup was refused or scolded: %q", sent.String())
			}
		})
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

// End to end through a face: a file read inside devcouncil_script does not
// satisfy the overwrite guard, and the same file read by a top-level
// devcouncil_read_file does (the control that shows the write can pass).
func TestAScriptReadDoesNotSatisfyTheOverwriteGuard(t *testing.T) {
	const write = `{"path":"x.go","content":"package x"}`
	for _, c := range []struct {
		name    string
		read    [2]string
		refused bool
	}{
		{"script read", [2]string{"devcouncil_script", `{"script":"r = devcouncil_read_file(path=\"x.go\")\nprint(r.text)"}`}, true},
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
			if c.name == "script read" && !strings.Contains(results[0], "Keep") {
				t.Fatalf("the script did not read the file: %q", results[0])
			}
			got := strings.Contains(results[1], "not been read in full")
			if got != c.refused {
				t.Fatalf("overwrite refused = %v, want %v: %q", got, c.refused, results[1])
			}
		})
	}
}
