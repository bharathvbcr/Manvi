package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestCountRequestTokensForSkipsNonReplayableReasoningAndEmptiedScaffolding(t *testing.T) {
	localAdapter := local.New(local.Config{BaseURL: "http://127.0.0.1:0"}, adaptertest.Secret("k"))
	xaiAdapter := xai.New("http://127.0.0.1:0", adaptertest.Secret("k"))
	anthropicAdapter := anthropic.New("http://127.0.0.1:0", adaptertest.Secret("k"))

	bigThought := strings.Repeat("deep chain of thought reasoning token ", 400)

	mixed := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
		{
			Role:       llm.RoleAssistant,
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3"},
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: bigThought},
				llm.TextBlock{Text: "done"},
			},
		},
	}

	// Nil target preserves legacy behavior and counts all reasoning blocks.
	legacy := CountRequestTokens("sys", nil, mixed)
	nilTarget := CountRequestTokensFor("sys", nil, mixed, CompactionTarget{})
	if nilTarget != legacy {
		t.Fatalf("nil target = %d, want legacy %d", nilTarget, legacy)
	}

	// Non-replayable target skips the reasoning block and matches PrepareHistoryFor.
	for _, tc := range []struct {
		name     string
		provider llm.Provider
		model    string
		provName string
	}{
		{"local", localAdapter, "qwen3", "local"},
		{"xai", xaiAdapter, "grok-4.6", "xai"},
	} {
		t.Run(tc.name+"/mixed", func(t *testing.T) {
			msgs := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
				{
					Role:       llm.RoleAssistant,
					Provenance: &llm.AssistantProvenance{Provider: tc.provName, Model: tc.model},
					Content: []llm.ContentBlock{
						llm.ReasoningBlock{Text: bigThought},
						llm.TextBlock{Text: "done"},
					},
				},
			}
			got := CountRequestTokensFor("sys", nil, msgs, CompactionTarget{Provider: tc.provider, Model: tc.model})
			prepared, _ := llm.PrepareHistoryFor(msgs, tc.provider, tc.model)
			want := CountRequestTokens("sys", nil, prepared)
			if got != want {
				t.Fatalf("CountRequestTokensFor = %d, want post-PrepareHistoryFor %d (raw=%d)",
					got, want, CountRequestTokens("sys", nil, msgs))
			}
			if got >= CountRequestTokens("sys", nil, msgs) {
				t.Fatalf("expected non-replayable reasoning tokens to be skipped: got=%d raw=%d",
					got, CountRequestTokens("sys", nil, msgs))
			}
		})

		t.Run(tc.name+"/reasoning-only-emptied", func(t *testing.T) {
			msgs := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
				{
					Role:       llm.RoleAssistant,
					Provenance: &llm.AssistantProvenance{Provider: tc.provName, Model: tc.model},
					Content:    []llm.ContentBlock{llm.ReasoningBlock{Text: bigThought}},
				},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}}},
			}
			got := CountRequestTokensFor("sys", nil, msgs, CompactionTarget{Provider: tc.provider, Model: tc.model})
			prepared, drops := llm.PrepareHistoryFor(msgs, tc.provider, tc.model)
			// The emptied assistant turn leaves two adjacent user messages, which
			// PrepareHistoryFor coalesces into one canonical user turn.
			if len(prepared) != 1 || len(drops) != 1 || !drops[0].Emptied {
				t.Fatalf("fixture did not empty reasoning-only message: len=%d drops=%+v", len(prepared), drops)
			}
			// Counting is per message and does not model user-turn coalescing, so
			// the expectation is the history without the emptied assistant turn.
			want := CountRequestTokens("sys", nil, []llm.Message{msgs[0], msgs[2]})
			if got != want {
				t.Fatalf("reasoning-only message overhead not skipped: got=%d, want=%d (diff=%d)",
					got, want, got-want)
			}
		})
	}

	// Replayable provider (Anthropic reasoning model) includes ReasoningBlock tokens.
	t.Run("anthropic/replayable", func(t *testing.T) {
		msgs := []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
			{
				Role:       llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{Provider: "anthropic", Model: "claude-opus-5"},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: bigThought, Signature: "sig"},
					llm.TextBlock{Text: "done"},
				},
			},
		}
		got := CountRequestTokensFor("sys", nil, msgs, CompactionTarget{Provider: anthropicAdapter, Model: "claude-opus-5"})
		want := CountRequestTokens("sys", nil, msgs)
		if got != want {
			t.Fatalf("replayable provider CountRequestTokensFor = %d, want full %d", got, want)
		}
	})
}

func TestReplayableProviderStillTriggersCompactionForReasoningTokens(t *testing.T) {
	// A provider without ReasoningReplayer replays reasoning on the exact same model.
	provider := fixedCapProvider{window: 8192, maxOut: 1024}
	const model = "m1"
	budget := testBudget(8192) // Threshold = 6656

	// Build a history where tool results alone fit under threshold, but adding
	// replayable reasoning blocks pushes the request over Budget.Threshold().
	bigThought := strings.Repeat("replayable reasoning token ", 800)
	var msgs []llm.Message
	msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "work"}}})
	for i := 0; i < 6; i++ {
		id := llm.CallID(fmt.Sprintf("c%d", i))
		msgs = append(msgs,
			llm.Message{
				Role:       llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{Provider: provider.Name(), Model: model},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: bigThought},
					llm.ToolCallBlock{ID: id, Name: "read", Arguments: json.RawMessage(`{}`)},
				},
			},
			toolResultMsg(id, bigOutput(25, fmt.Sprintf("r%d", i))),
		)
	}

	target := CompactionTarget{Provider: provider, Model: model}
	tokens := CountRequestTokensFor("sys", nil, msgs, target)
	if tokens <= budget.Threshold() {
		t.Fatalf("fixture should exceed threshold with replayable reasoning: %d <= %d", tokens, budget.Threshold())
	}

	plan := PlanCompactionFor(msgs, "sys", nil, budget, map[llm.CallID]struct{}{}, nil, target)
	if plan.Empty() {
		t.Fatalf("replayable provider must still trigger compaction when reasoning + history exceeds threshold (before=%d threshold=%d)",
			plan.Before, budget.Threshold())
	}
}

// phantomReasoningProvider simulates a multi-step local/xai reasoning provider
// whose wire requests have reasoning stripped by PrepareHistoryFor, while its
// responses contain large chain-of-thought ReasoningBlocks.
type phantomReasoningProvider struct {
	name          string
	model         string
	window        int
	maxOut        int
	replayableFn  func(from, to string) bool
	steps         int
	step          int
	reasoningText string
	maxWireTokens int
}

func (p *phantomReasoningProvider) Name() string { return p.name }
func (p *phantomReasoningProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          p.name,
		Model:             model,
		ContextWindow:     p.window,
		MaxOutputTokens:   p.maxOut,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsReasoning: true,
	}, true
}
func (p *phantomReasoningProvider) ReplayableOn(from, to string) bool {
	return p.replayableFn(from, to)
}
func (p *phantomReasoningProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	wireTokens := CountRequestTokens(req.System, req.Tools, req.Messages)
	if wireTokens > p.maxWireTokens {
		p.maxWireTokens = wireTokens
	}
	p.step++
	var resp llm.Response
	if p.step < p.steps {
		id := llm.CallID(fmt.Sprintf("call_%d", p.step))
		resp = llm.Response{
			Message: llm.Message{
				Role:       llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{Provider: p.name, Model: p.model},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: p.reasoningText},
					llm.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{}`)},
				},
			},
			StopReason: llm.StopToolUse,
			// Report exact wire tokens so Calibrator settles at ratio 1.0000.
			Usage: llm.Usage{InputTokens: wireTokens, OutputTokens: 200},
		}
	} else {
		resp = llm.Response{
			Message: llm.Message{
				Role:       llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{Provider: p.name, Model: p.model},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: p.reasoningText},
					llm.TextBlock{Text: "all done"},
				},
			},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: wireTokens, OutputTokens: 50},
		}
	}
	return &oneShotStream{resp: resp}, nil
}

type oneShotStream struct {
	resp llm.Response
	done bool
}

func (s *oneShotStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	s.done = true
	return llm.Chunk{Kind: llm.ChunkText, Text: ""}, io.EOF
}
func (s *oneShotStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *oneShotStream) Close() error                    { return nil }

// TestReproPhantomReasoningCompactionReplayability reproduces the 6-step local/xai reasoning
// scenario where large chain-of-thought blocks would exceed Budget.Threshold()
// if counted, even though PrepareHistoryFor strips them on the wire.
func TestReproPhantomReasoningCompactionReplayability(t *testing.T) {
	for _, tc := range []struct {
		name         string
		providerName string
		model        string
		replayableFn func(from, to string) bool
	}{
		{"local", "local", "qwen3-32b", local.ReplayableOn},
		{"xai", "xai", "grok-4.6", xai.ReplayableOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			log := session.NewLog()
			reg := tools.NewRegistry(b)
			if err := reg.Register(tools.Tool{
				Schema: llm.ToolSchema{
					Name:        "echo",
					Description: "echo a short result",
					InputSchema: []byte(`{"type":"object"}`),
				},
				Handler: func(context.Context, tools.Call) tools.Result {
					return tools.Result{Text: bigOutput(10, "step")}
				},
			}); err != nil {
				t.Fatal(err)
			}

			// Window 6656, MaxTokens 1024, Overhead 512 -> Threshold = 5120.
			// Each step produces ~3000 tokens of reasoning (which is stripped on
			// the wire), so by step 3+ raw unstripped tokens far exceed 5120
			// while actual wire tokens remain ~1600 (~31% of threshold).
			prov := &phantomReasoningProvider{
				name:          tc.providerName,
				model:         tc.model,
				window:        6656,
				maxOut:        1024,
				replayableFn:  tc.replayableFn,
				steps:         6,
				reasoningText: strings.Repeat("thinking carefully about the code and verifying invariants ", 200),
			}

			loop, err := NewLoop(Config{
				Provider:        prov,
				Model:           tc.model,
				SystemPrompt:    "you are a coding assistant",
				MaxSteps:        10,
				MaxTokens:       1024,
				AssertInvariant: true,
				SessionID:       "test-session",
			}, b, log, reg)
			if err != nil {
				t.Fatalf("NewLoop: %v", err)
			}

			out, err := loop.Run(context.Background(), userMsg("run 6 reasoning steps"))
			if err != nil {
				t.Fatalf("Loop.Run: %v", err)
			}
			if out.Steps != 6 {
				t.Fatalf("Steps = %d, want 6", out.Steps)
			}
			if out.ContextOverflowed {
				t.Fatalf("Outcome.ContextOverflowed = true, want false (maxWireTokens=%d, threshold=%d)",
					prov.maxWireTokens, loop.Budget().Threshold())
			}
			if got := compactionEvents(log); got != 0 {
				t.Fatalf("ToolResultCompacted events = %d, want 0 (maxWireTokens=%d, threshold=%d)",
					got, prov.maxWireTokens, loop.Budget().Threshold())
			}
			if got := overflowEvents(log); got != 0 {
				t.Fatalf("ContextOverflow events = %d, want 0 (maxWireTokens=%d, threshold=%d)",
					got, prov.maxWireTokens, loop.Budget().Threshold())
			}

			// Confirm the test fixture actually exercised phantom reasoning:
			// raw unstripped tokens must exceed Threshold while wire tokens stay under it.
			msgs, err := log.DeriveMessages()
			if err != nil {
				t.Fatal(err)
			}
			rawTokens := CountRequestTokens("you are a coding assistant", loop.schemas(), msgs)
			if rawTokens <= loop.Budget().Threshold() {
				t.Fatalf("fixture did not exceed threshold with raw reasoning tokens: raw=%d <= threshold=%d",
					rawTokens, loop.Budget().Threshold())
			}
			if prov.maxWireTokens >= loop.Budget().Threshold() {
				t.Fatalf("fixture wire tokens unexpectedly exceeded threshold: wire=%d >= threshold=%d",
					prov.maxWireTokens, loop.Budget().Threshold())
			}
		})
	}
}
