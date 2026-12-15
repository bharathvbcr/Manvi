package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestTruncatedNonEmptyTurnContinuesAutomaticallyWithoutListener verifies that
// a step stopping at the output cap with partial visible text bounces with
// TruncatedBouncePrompt when no TurnStopping listener is attached (e.g.,
// managed local sessions with EndOfTurnCheck: false), logs the prompt with
// OriginHarness, does not insert an unnecessary assistant placeholder, and
// completes cleanly once the follow-up finishes.
func TestTruncatedNonEmptyTurnContinuesAutomaticallyWithoutListener(t *testing.T) {
	h := build(t, []replay.Turn{
		cutOffTurn("The fix requires updating closeOrBounce so that"),
		textTurn("it continues truncated answers cleanly."),
	}, func(c *Config) {
		c.EndOfTurnCheck = false
		c.AssertInvariant = true
	})

	out, err := h.loop.Run(context.Background(), userMsg("explain the fix"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.FinalTruncated {
		t.Error("FinalTruncated = true after continuation completed cleanly")
	}
	if !out.TruncatedByTokens {
		t.Error("TruncatedByTokens = false; step 1 hit the output cap")
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1", out.Bounces)
	}
	if out.BouncesExhausted {
		t.Error("BouncesExhausted = true, want false")
	}
	if out.Steps != 2 {
		t.Fatalf("Steps = %d, want 2", out.Steps)
	}
	if got := out.Final.Text(); got != "it continues truncated answers cleanly." {
		t.Fatalf("Final.Text() = %q, want %q", got, "it continues truncated answers cleanly.")
	}

	var harnessUsers, harnessAssistants int
	for _, ev := range h.log.Events() {
		switch ev.Type {
		case session.UserMessage:
			var data session.MessageData
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data.Origin == session.OriginHarness {
				harnessUsers++
				if data.Message.Text() != TruncatedBouncePrompt() {
					t.Errorf("harness UserMessage = %q, want %q", data.Message.Text(), TruncatedBouncePrompt())
				}
			}
		case session.AssistantMessage:
			var data session.MessageData
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatal(err)
			}
			if data.Origin == session.OriginHarness {
				harnessAssistants++
			}
		}
	}
	if harnessUsers != 1 {
		t.Fatalf("harness UserMessage count = %d, want 1", harnessUsers)
	}
	if harnessAssistants != 0 {
		t.Fatalf("harness AssistantMessage count = %d, want 0 when visible text was already produced", harnessAssistants)
	}

	reqs := h.provider.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	step2 := reqs[1].Messages
	if len(step2) != 3 ||
		step2[0].Role != llm.RoleUser ||
		step2[1].Role != llm.RoleAssistant ||
		step2[2].Role != llm.RoleUser {
		t.Fatalf("step 2 messages = %+v, want [user, assistant, user]", step2)
	}
	if step2[2].Text() != TruncatedBouncePrompt() {
		t.Fatalf("step 2 continuation prompt = %q, want %q", step2[2].Text(), TruncatedBouncePrompt())
	}
}

// TestPersistentTruncatedNonEmptyTurnExhaustsBounceBudget verifies that
// repeated truncated non-empty turns without a listener are bounded by
// MaxCheckpointBounces and exit with BouncesExhausted == true.
func TestPersistentTruncatedNonEmptyTurnExhaustsBounceBudget(t *testing.T) {
	cut := cutOffTurn("still cut off mid-sentence")
	turns := make([]replay.Turn, 0, MaxCheckpointBounces+3)
	for range MaxCheckpointBounces + 3 {
		turns = append(turns, cut)
	}
	h := build(t, turns, func(c *Config) {
		c.EndOfTurnCheck = false
		c.MaxSteps = 10
		c.AssertInvariant = true
	})

	out, err := h.loop.Run(context.Background(), userMsg("write a long essay"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Bounces != MaxCheckpointBounces {
		t.Fatalf("Bounces = %d, want %d", out.Bounces, MaxCheckpointBounces)
	}
	if out.Steps != MaxCheckpointBounces+1 {
		t.Fatalf("Steps = %d, want %d", out.Steps, MaxCheckpointBounces+1)
	}
	if !out.BouncesExhausted {
		t.Fatal("BouncesExhausted = false, want true")
	}
	if !out.FinalTruncated {
		t.Fatal("FinalTruncated = false, want true")
	}
}

// TestReasoningOnlyBounceLogsHarnessAssistantPlaceholderAndPreservesAlternation
// verifies that both non-truncated and truncated reasoning-only bounces append
// a sendable OriginHarness AssistantMessage before the bounce UserMessage so
// PrepareHistoryFor preserves strict user/assistant/user alternation and
// session.AssertModelVisible succeeds.
func TestReasoningOnlyBounceLogsHarnessAssistantPlaceholderAndPreservesAlternation(t *testing.T) {
	cases := []struct {
		name            string
		turn            replay.Turn
		wantPlaceholder string
		wantPrompt      string
	}{
		{
			name:            "non-truncated reasoning-only",
			turn:            reasoningOnlyTurn("thinking through the problem"),
			wantPlaceholder: emptyAssistantPlaceholder(false),
			wantPrompt:      EmptyBouncePrompt(false),
		},
		{
			name: "truncated reasoning-only",
			turn: replay.Turn{
				Chunks: []llm.Chunk{{Kind: llm.ChunkReasoning, Text: "exhausted cap in reasoning"}},
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.ReasoningBlock{Text: "exhausted cap in reasoning"}},
					Provenance: &llm.AssistantProvenance{
						Provider: "local",
						Model:    "test-model",
					},
				},
				StopReason: llm.StopMaxTokens,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 4096},
			},
			wantPlaceholder: emptyAssistantPlaceholder(true),
			wantPrompt:      EmptyBouncePrompt(true),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := replay.New(replay.Fixture{
				Provider:     "local",
				Capabilities: []llm.Capability{caps("test-model")},
				Turns: []replay.Turn{
					tc.turn,
					textTurn("final visible answer"),
				},
			})
			log := session.NewLog()
			b := bus.New()
			loop, err := NewLoop(Config{
				Provider:        nonReplayableProvider{Provider: provider},
				Model:           "test-model",
				MaxSteps:        5,
				AssertInvariant: true,
			}, b, log, tools.NewRegistry(b))
			if err != nil {
				t.Fatalf("new loop: %v", err)
			}

			out, err := loop.Run(context.Background(), userMsg("solve this"))
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			if out.Bounces != 1 {
				t.Fatalf("Bounces = %d, want 1", out.Bounces)
			}
			if out.FinalEmpty || out.FinalTruncated {
				t.Fatalf("FinalEmpty=%v FinalTruncated=%v, want both false", out.FinalEmpty, out.FinalTruncated)
			}

			var placeholderSeq, bounceUserSeq int
			var placeholderText, bounceUserText string
			for _, ev := range log.Events() {
				switch ev.Type {
				case session.AssistantMessage:
					var data session.MessageData
					if err := json.Unmarshal(ev.Data, &data); err != nil {
						t.Fatal(err)
					}
					if data.Origin == session.OriginHarness {
						placeholderSeq = ev.Seq
						placeholderText = data.Message.Text()
					}
				case session.UserMessage:
					var data session.MessageData
					if err := json.Unmarshal(ev.Data, &data); err != nil {
						t.Fatal(err)
					}
					if data.Origin == session.OriginHarness {
						bounceUserSeq = ev.Seq
						bounceUserText = data.Message.Text()
					}
				}
			}
			if placeholderSeq == 0 {
				t.Fatal("missing OriginHarness AssistantMessage placeholder in session log")
			}
			if bounceUserSeq == 0 || placeholderSeq >= bounceUserSeq {
				t.Fatalf("expected placeholder (seq %d) before bounce UserMessage (seq %d)", placeholderSeq, bounceUserSeq)
			}
			if placeholderText != tc.wantPlaceholder {
				t.Errorf("placeholder = %q, want %q", placeholderText, tc.wantPlaceholder)
			}
			if bounceUserText != tc.wantPrompt {
				t.Errorf("bounce user prompt = %q, want %q", bounceUserText, tc.wantPrompt)
			}

			reqs := provider.Requests()
			if len(reqs) != 2 {
				t.Fatalf("requests = %d, want 2", len(reqs))
			}
			step2 := reqs[1].Messages
			if len(step2) != 3 ||
				step2[0].Role != llm.RoleUser ||
				step2[1].Role != llm.RoleAssistant ||
				step2[2].Role != llm.RoleUser {
				t.Fatalf("step 2 messages = %+v, want [user, assistant, user]", step2)
			}
			if step2[0].Text() != "solve this" || step2[1].Text() != tc.wantPlaceholder || step2[2].Text() != tc.wantPrompt {
				t.Fatalf("step 2 texts = [%q, %q, %q]", step2[0].Text(), step2[1].Text(), step2[2].Text())
			}
			if err := session.AssertModelVisible(log, step2); err != nil {
				t.Fatalf("AssertModelVisible failed: %v", err)
			}
		})
	}
}

// TestTurnStoppingListenerPrecedenceAndPlaceholderGuard verifies that an
// explicit TurnStopping listener injection overrides both built-in empty and
// truncated fallbacks, and still receives the harness-origin assistant
// placeholder when the model response carried only reasoning blocks.
func TestTurnStoppingListenerPrecedenceAndPlaceholderGuard(t *testing.T) {
	t.Run("listener overrides truncated fallback", func(t *testing.T) {
		h := build(t, []replay.Turn{
			cutOffTurn("partial answer"),
			textTurn("completed answer"),
		}, func(c *Config) {
			c.AssertInvariant = true
		})

		custom := "custom listener continuation prompt"
		if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
			if e.Truncated && e.Bounce == 0 {
				e.Inject = custom
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(context.Background(), userMsg("explain"))
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if out.Bounces != 1 {
			t.Fatalf("Bounces = %d, want 1", out.Bounces)
		}
		reqs := h.provider.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		lastMsg := reqs[1].Messages[len(reqs[1].Messages)-1]
		if lastMsg.Text() != custom {
			t.Fatalf("step 2 inject = %q, want listener prompt %q", lastMsg.Text(), custom)
		}
	})

	t.Run("listener on reasoning-only turn gets assistant placeholder", func(t *testing.T) {
		provider := replay.New(replay.Fixture{
			Provider:     "local",
			Capabilities: []llm.Capability{caps("test-model")},
			Turns: []replay.Turn{
				reasoningOnlyTurn("silent thoughts"),
				textTurn("visible reply"),
			},
		})
		log := session.NewLog()
		b := bus.New()
		loop, err := NewLoop(Config{
			Provider:        nonReplayableProvider{Provider: provider},
			Model:           "test-model",
			MaxSteps:        5,
			AssertInvariant: true,
		}, b, log, tools.NewRegistry(b))
		if err != nil {
			t.Fatal(err)
		}

		custom := "listener wants a visible answer"
		if _, err := bus.OnSerial(b, func(_ context.Context, e *TurnStopping) error {
			if e.Empty && e.Bounce == 0 {
				e.Inject = custom
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("answer me"))
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if out.Bounces != 1 {
			t.Fatalf("Bounces = %d, want 1", out.Bounces)
		}
		reqs := provider.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		step2 := reqs[1].Messages
		if len(step2) != 3 ||
			step2[0].Role != llm.RoleUser ||
			step2[1].Role != llm.RoleAssistant ||
			step2[2].Role != llm.RoleUser {
			t.Fatalf("step 2 messages = %+v, want [user, assistant, user]", step2)
		}
		if step2[0].Text() != "answer me" {
			t.Errorf("step 2 msg[0] = %q, want %q", step2[0].Text(), "answer me")
		}
		if strings.TrimSpace(step2[1].Text()) == "" {
			t.Error("step 2 assistant placeholder is empty")
		}
		if step2[2].Text() != custom {
			t.Errorf("step 2 msg[2] = %q, want listener prompt %q", step2[2].Text(), custom)
		}
	})
}

// TestCancelledContextSkipsPlaceholderAndBounceMessages verifies that when
// ctx.Err() != nil during the checkpoint, closeOrBounce short-circuits without
// appending any OriginHarness AssistantMessage placeholder or bounce UserMessage.
func TestCancelledContextSkipsPlaceholderAndBounceMessages(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := build(t, []replay.Turn{
		reasoningOnlyTurn("thinking before cancel"),
		textTurn("should never be requested"),
	}, nil)

	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		e.Inject = "bounce that should be aborted by cancel"
		cancel()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	_, err := h.loop.Run(ctx, userMsg("do work"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := len(h.provider.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (no follow-up call after cancel)", got)
	}
	for _, ev := range h.log.Events() {
		if ev.Type != session.AssistantMessage && ev.Type != session.UserMessage {
			continue
		}
		var data session.MessageData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.Origin == session.OriginHarness {
			t.Fatalf("unexpected OriginHarness %s appended after cancellation: %q", ev.Type, data.Message.Text())
		}
	}
}
