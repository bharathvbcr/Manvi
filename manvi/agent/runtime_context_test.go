package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestParseContextLimitFromError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
		ok   bool
	}{
		{
			name: "llama.cpp JSON n_ctx",
			err: &transport.Error{
				Provider: "local", Status: http.StatusBadRequest,
				Body: `{"error":{"code":400,"message":"request exceeds available context","n_ctx":8192,"n_prompt_tokens":14000}}`,
			},
			want: 8192, ok: true,
		},
		{
			name: "vLLM maximum context length prose",
			err: &transport.Error{
				Provider: "local", Status: http.StatusBadRequest,
				Body: "This model's maximum context length is 16384 tokens. However, your messages resulted in 25000 tokens.",
			},
			want: 16384, ok: true,
		},
		{
			name: "Ollama num_ctx parenthesized",
			err: &transport.Error{
				Provider: "local", Status: http.StatusInternalServerError,
				Body: "prompt exceeds num_ctx (8192 tokens)",
			},
			want: 8192, ok: true,
		},
		{
			name: "Anthropic maximum format",
			err: &transport.Error{
				Provider: "anthropic", Status: http.StatusBadRequest,
				Body: "prompt is too long: 15000 tokens > 8192 maximum",
			},
			want: 8192, ok: true,
		},
		{
			name: "in-stream error with available context size",
			err:  transport.StreamFailure("local", "local: stream error: request exceeds the available context size (8192 tokens)", 0, false),
			want: 8192, ok: true,
		},
		{
			name: "no explicit limit",
			err: &transport.Error{
				Provider: "local", Status: http.StatusBadRequest,
				Body: `{"error":{"code":"context_length_exceeded","message":"prompt exceeds n_ctx"}}`,
			},
			want: 0, ok: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseContextLimitFromError(tc.err)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("parseContextLimitFromError = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestIsContextLengthErrorCoversHTTP500AndInStream(t *testing.T) {
	http500Overflow := &transport.Error{
		Provider: "local",
		Status:   http.StatusInternalServerError,
		Body:     `{"error":{"message":"request exceeds the available context size (8192)"}}`,
	}
	if !isContextLengthError(http500Overflow) {
		t.Fatal("expected HTTP 500 context-length error to be recognized")
	}

	http500Other := &transport.Error{
		Provider: "local",
		Status:   http.StatusInternalServerError,
		Body:     `{"error":{"message":"worker segfaulted"}}`,
	}
	if isContextLengthError(http500Other) {
		t.Fatal("expected non-overflow HTTP 500 to be ignored by isContextLengthError")
	}

	inStreamOverflow := transport.StreamFailure("local", "local: stream error (context_length_exceeded): prompt too long", 0, false)
	if !isContextLengthError(inStreamOverflow) {
		t.Fatal("expected in-stream *transport.Error context-length failure to be recognized")
	}

	inStreamTransient := transport.StreamFailure("local", "local: stream error: server overloaded", 0, true)
	if isContextLengthError(inStreamTransient) {
		t.Fatal("expected non-overflow in-stream error to be ignored")
	}
}

// seedOversizedHistory populates log with several large tool-result exchanges so
// total history sits around ~12,000 tokens: far below a 128K declared window
// (so Turn 1 does not compact proactively), yet far above an 8K runtime limit
// (> 2.5x mismatch where CalibrationMax = 2.5 previously failed to recover).
func seedOversizedHistory(t *testing.T, log *session.Log, exchanges int) {
	t.Helper()
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "initial task"}}},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= exchanges; i++ {
		id := llm.CallID(fmt.Sprintf("seed-%d", i))
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: id, Name: "Read", Arguments: json.RawMessage(`{}`)},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       bigOutput(120, fmt.Sprintf("f%d", i)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := log.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}
}

// Acceptance Criteria 1, 2, 3, and 4:
//   - Turn 1 against a local server with a 128K declared window and an 8K
//     runtime limit (> 2.5x mismatch) recovers from the overflow, persists the
//     discovered ceiling to session.Log, does not decay it on later steps when
//     Calibrator.Observe runs, and finishes cleanly.
//   - Turn 2 initialized with a fresh Loop on the same session.Log loads the
//     persisted ceiling in NewLoop and compacts proactively before sending an
//     oversized prompt (0 overflows on Turn 2).
//   - Switching to a different model in the same session ignores the prior
//     model's persisted ceiling.
func TestRuntimeContextCeilingPersistsAcrossTurnsAndScoping(t *testing.T) {
	for _, errMode := range []string{"http500_explicit", "instream_explicit", "http400_inferred"} {
		t.Run(errMode, func(t *testing.T) {
			b := bus.New()
			log := session.NewLog()
			reg := tools.NewRegistry(b)
			if err := reg.Register(tools.Tool{
				Schema:   llm.ToolSchema{Name: "Read", Description: "read file"},
				ReadOnly: true,
				Handler: func(_ context.Context, call tools.Call) tools.Result {
					return tools.Result{Text: bigOutput(90, string(call.ID))}
				},
			}); err != nil {
				t.Fatal(err)
			}

			seedOversizedHistory(t, log, 6)

			const declaredWindow = 131072 // 128K declared
			const runtimeLimit = 8192     // 8K actual (>16x mismatch!)

			var turn1Overflows int
			var turn1Step2Called bool
			prov := &scriptedProvider{
				window: declaredWindow,
				maxOut: 2048,
				respond: func(call int, req llm.Request) (llm.Response, error) {
					toks := CountRequestTokens(req.System, req.Tools, req.Messages)
					if toks > runtimeLimit {
						turn1Overflows++
						switch errMode {
						case "http500_explicit":
							return llm.Response{}, &transport.Error{
								Provider: "local",
								Status:   http.StatusInternalServerError,
								Body:     fmt.Sprintf(`{"error":{"message":"request (%d tokens) exceeds the available context size (%d tokens)","n_ctx":%d}}`, toks, runtimeLimit, runtimeLimit),
							}
						case "instream_explicit":
							return llm.Response{}, transport.StreamFailure(
								"local",
								fmt.Sprintf("local: stream error: request exceeds the available context size (%d tokens)", runtimeLimit),
								0, false,
							)
						default:
							return llm.Response{}, &transport.Error{
								Provider: "local",
								Status:   http.StatusBadRequest,
								Body:     `{"error":{"code":"context_length_exceeded","message":"prompt exceeds n_ctx"}}`,
							}
						}
					}
					// First successful step asks for a large tool result so step 2
					// exercises Calibrator.Observe followed by proactive compaction.
					if !turn1Step2Called {
						turn1Step2Called = true
						return llm.Response{
							Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
								llm.ToolCallBlock{ID: "t1-read", Name: "Read", Arguments: json.RawMessage(`{}`)},
							}},
							StopReason: llm.StopToolUse,
							Usage:      llm.Usage{InputTokens: toks, OutputTokens: 16},
						}, nil
					}
					return llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 1 done"}}},
						StopReason: llm.StopEndTurn,
						Usage:      llm.Usage{InputTokens: toks, OutputTokens: 16},
					}, nil
				},
			}

			// Turn 1
			loop1, err := NewLoop(Config{
				Provider:        prov,
				Model:           "qwen-128k",
				SystemPrompt:    "sys",
				MaxSteps:        6,
				MaxTokens:       2048,
				AssertInvariant: true,
			}, b, log, reg)
			if err != nil {
				t.Fatal(err)
			}
			out1, err := loop1.Run(context.Background(), userMsg("work on turn 1"))
			if err != nil {
				t.Fatalf("Turn 1 failed: %v", err)
			}
			if out1.ContextOverflowed {
				t.Fatal("Turn 1 out.ContextOverflowed = true after clean recovery, want false")
			}
			if turn1Overflows == 0 {
				t.Fatal("fixture error: Turn 1 should have experienced an initial overflow")
			}

			// Verify persisted ceiling in session.Log.
			persisted, ok, err := log.EffectiveContextWindow("local", "qwen-128k")
			if err != nil || !ok || persisted.ContextWindow <= 0 || persisted.ContextWindow >= declaredWindow {
				t.Fatalf("persisted EffectiveContextWindow = (%+v, %v, %v), want positive ceiling < %d",
					persisted, ok, err, declaredWindow)
			}

			// Add more large history before Turn 2 so Turn 2 would overflow 8K if
			// it failed to replay the persisted ceiling.
			seedOversizedHistory(t, log, 4)

			// Turn 2: fresh Loop on the same session.Log.
			var turn2Overflows int
			prov2 := &scriptedProvider{
				window: declaredWindow,
				maxOut: 2048,
				respond: func(_ int, req llm.Request) (llm.Response, error) {
					toks := CountRequestTokens(req.System, req.Tools, req.Messages)
					if toks > runtimeLimit {
						turn2Overflows++
						return llm.Response{}, &transport.Error{
							Provider: "local",
							Status:   http.StatusBadRequest,
							Body:     "context_length_exceeded",
						}
					}
					return llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 2 done"}}},
						StopReason: llm.StopEndTurn,
						Usage:      llm.Usage{InputTokens: toks, OutputTokens: 8},
					}, nil
				},
			}
			b2 := bus.New()
			loop2, err := NewLoop(Config{
				Provider:        prov2,
				Model:           "qwen-128k",
				SystemPrompt:    "sys",
				MaxSteps:        4,
				MaxTokens:       2048,
				AssertInvariant: true,
			}, b2, log, tools.NewRegistry(b2))
			if err != nil {
				t.Fatal(err)
			}
			if loop2.Budget().ContextWindow != persisted.ContextWindow {
				t.Fatalf("Turn 2 Budget().ContextWindow = %d, want replayed %d",
					loop2.Budget().ContextWindow, persisted.ContextWindow)
			}
			out2, err := loop2.Run(context.Background(), userMsg("continue on turn 2"))
			if err != nil {
				t.Fatalf("Turn 2 failed: %v", err)
			}
			if turn2Overflows != 0 {
				t.Fatalf("Turn 2 experienced %d overflow(s), want 0 (proactive compaction from replayed ceiling)", turn2Overflows)
			}
			if out2.ContextOverflowed {
				t.Fatal("Turn 2 out.ContextOverflowed = true, want false")
			}

			// Switching to a different model in the same session must ignore the
			// prior model's persisted ceiling.
			b3 := bus.New()
			loop3, err := NewLoop(Config{
				Provider:     prov2,
				Model:        "different-model-128k",
				SystemPrompt: "sys",
				MaxSteps:     4,
				MaxTokens:    2048,
			}, b3, log, tools.NewRegistry(b3))
			if err != nil {
				t.Fatal(err)
			}
			if loop3.Budget().ContextWindow != declaredWindow {
				t.Fatalf("switched model Budget().ContextWindow = %d, want declared %d",
					loop3.Budget().ContextWindow, declaredWindow)
			}
		})
	}
}

type probingProvider struct {
	*scriptedProvider
	probedWindow atomic.Int64
}

func (p *probingProvider) ProbeRuntimeContext(_ context.Context, _ string) (int, bool) {
	w := int(p.probedWindow.Load())
	if w <= 0 {
		return 0, false
	}
	return w, true
}

// Scenario 2: Local server restarted with a larger context window mid-session
// (16K -> 64K). A fresh server capability probe (or explicit operator override)
// refreshes the persisted ceiling so the session uses 64K instead of staying
// stuck at 16K.
func TestServerRestartWithLargerWindowRefreshesPersistedCeiling(t *testing.T) {
	log := session.NewLog()
	// Persist 16K from Turn 1.
	if _, err := log.Append(session.ContextWindowDiscovered, session.ContextWindowData{
		Provider:      "local",
		Model:         "qwen-local",
		ContextWindow: 16384,
		Source:        "overflow_parsed",
	}); err != nil {
		t.Fatal(err)
	}

	prov := &probingProvider{
		scriptedProvider: &scriptedProvider{window: 131072, maxOut: 4096},
	}
	prov.probedWindow.Store(65536)

	b := bus.New()
	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        "qwen-local",
		SystemPrompt: "sys",
		MaxSteps:     4,
		MaxTokens:    4096,
	}, b, log, tools.NewRegistry(b))
	if err != nil {
		t.Fatal(err)
	}

	if got := loop.Budget().ContextWindow; got != 65536 {
		t.Fatalf("Budget().ContextWindow after server restart probe = %d, want 65536", got)
	}
	persisted, ok, err := log.EffectiveContextWindow("local", "qwen-local")
	if err != nil || !ok || persisted.ContextWindow != 65536 || persisted.Source != "probe" {
		t.Fatalf("persisted EffectiveContextWindow = (%+v, %v, %v), want 65536/probe", persisted, ok, err)
	}

	// Explicit operator override also refreshes the persisted ceiling even if
	// probe returns nothing.
	prov.probedWindow.Store(0)
	b2 := bus.New()
	loop2, err := NewLoop(Config{
		Provider:              prov,
		Model:                 "qwen-local",
		SystemPrompt:          "sys",
		MaxSteps:              4,
		MaxTokens:             4096,
		ContextWindowOverride: 98304,
	}, b2, log, tools.NewRegistry(b2))
	if err != nil {
		t.Fatal(err)
	}
	if got := loop2.Budget().ContextWindow; got != 98304 {
		t.Fatalf("Budget().ContextWindow with ContextWindowOverride = %d, want 98304", got)
	}
	persisted2, ok, err := log.EffectiveContextWindow("local", "qwen-local")
	if err != nil || !ok || persisted2.ContextWindow != 98304 || persisted2.Source != "override" {
		t.Fatalf("persisted EffectiveContextWindow after override = (%+v, %v, %v), want 98304/override", persisted2, ok, err)
	}

	// Sanity check: string error bodies without transport.Error never trigger recovery.
	if isContextLengthError(fmt.Errorf("%s", strings.Repeat("context_length_exceeded ", 2))) {
		t.Fatal("plain non-transport error should not match isContextLengthError")
	}
}

// TestRecoverFromOverflowOnSmallWindowsLowEstimate verifies that overflow
// recovery succeeds on mocked 4096-token and 2048-token limits even when the
// raw token estimate is <= 1638 tokens (where the old minThreshold = 4096 clamp
// plus CalibrationMax = 2.5 prevented compaction from ever triggering).
func TestRecoverFromOverflowOnSmallWindowsLowEstimate(t *testing.T) {
	cases := []struct {
		name         string
		runtimeLimit int
		explicit     bool
	}{
		{name: "4096_explicit", runtimeLimit: 4096, explicit: true},
		{name: "4096_inferred", runtimeLimit: 4096, explicit: false},
		{name: "2048_explicit", runtimeLimit: 2048, explicit: true},
		{name: "2048_inferred", runtimeLimit: 2048, explicit: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			log := session.NewLog()
			reg := tools.NewRegistry(b)

			// Seed history totaling ~1300-1500 raw tokens (<= 1638) with
			// multiple tool results so compaction has eligible content to trim.
			if _, err := log.Append(session.TurnStart, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := log.Append(session.UserMessage, session.MessageData{
				Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "initial task"}}},
			}); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 5; i++ {
				id := llm.CallID(fmt.Sprintf("small-seed-%d", i))
				if _, err := log.Append(session.AssistantMessage, session.MessageData{
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: id, Name: "Read", Arguments: json.RawMessage(`{}`)},
					}},
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := log.Append(session.ToolResult, session.ToolResultData{
					ToolCallID: id,
					Text:       bigOutput(20, fmt.Sprintf("s%d", i)),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := log.Append(session.TurnEnd, nil); err != nil {
				t.Fatal(err)
			}

			var firstRawTokens int
			var overflows int
			prov := &scriptedProvider{
				window: 8192,
				maxOut: tc.runtimeLimit / 2,
				respond: func(_ int, req llm.Request) (llm.Response, error) {
					toks := CountRequestTokens(req.System, req.Tools, req.Messages)
					if firstRawTokens == 0 {
						firstRawTokens = toks
					}
					// Simulate a server whose tokenizer / chat template rejects
					// the initial uncompacted prompt at runtimeLimit and accepts
					// once history is compacted below firstRawTokens.
					if overflows == 0 || toks >= firstRawTokens {
						overflows++
						if tc.explicit {
							return llm.Response{}, &transport.Error{
								Provider: "local",
								Status:   http.StatusBadRequest,
								Body:     fmt.Sprintf(`{"error":{"code":400,"message":"request exceeds available context","n_ctx":%d}}`, tc.runtimeLimit),
							}
						}
						return llm.Response{}, &transport.Error{
							Provider: "local",
							Status:   http.StatusBadRequest,
							Body:     `{"error":{"code":"context_length_exceeded","message":"prompt exceeds n_ctx"}}`,
						}
					}
					return llm.Response{
						Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered cleanly"}}},
						StopReason: llm.StopEndTurn,
						Usage:      llm.Usage{InputTokens: toks, OutputTokens: 8},
					}, nil
				},
			}

			loop, err := NewLoop(Config{
				Provider:        prov,
				Model:           "small-local",
				SystemPrompt:    "sys",
				MaxSteps:        4,
				MaxTokens:       tc.runtimeLimit / 2,
				AssertInvariant: true,
			}, b, log, reg)
			if err != nil {
				t.Fatal(err)
			}

			out, err := loop.Run(context.Background(), userMsg("continue"))
			if err != nil {
				t.Fatalf("loop.Run failed to recover on %s: %v", tc.name, err)
			}
			if out.ContextOverflowed {
				t.Fatalf("Outcome.ContextOverflowed = true on %s, want false", tc.name)
			}
			if firstRawTokens <= 0 || firstRawTokens > 1638 {
				t.Fatalf("fixture raw tokens = %d, want in (0, 1638]", firstRawTokens)
			}
			if overflows != 1 {
				t.Fatalf("overflows = %d, want 1", overflows)
			}
			persisted, ok, err := log.EffectiveContextWindow("local", "small-local")
			if err != nil || !ok {
				t.Fatalf("EffectiveContextWindow = (%+v, %v, %v), want persisted ceiling", persisted, ok, err)
			}
			if tc.explicit && persisted.ContextWindow != tc.runtimeLimit {
				t.Errorf("persisted ContextWindow = %d, want %d", persisted.ContextWindow, tc.runtimeLimit)
			}
			if !tc.explicit && persisted.ContextWindow >= 4096 {
				t.Errorf("inferred ContextWindow = %d, want < 4096", persisted.ContextWindow)
			}
		})
	}
}

func TestReactiveOverflowCompactionFromMidStreamProviderErrors(t *testing.T) {
	t.Run("anthropic mid-stream context-length error frame triggers compaction", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if attempts.Add(1) == 1 {
				_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":12000}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

event: error
data: {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 15000 tokens > 8192 maximum"}}

`)
				return
			}
			_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":2000}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"compacted anthropic ok"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`)
		}))
		t.Cleanup(srv.Close)

		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)
		seedOversizedHistory(t, log, 6)

		prov := anthropic.New(srv.URL, adaptertest.Secret("sk-ant-test"))
		models := llm.NewRegistry()
		if err := models.Register(prov); err != nil {
			t.Fatal(err)
		}
		loop, err := NewLoop(Config{
			Provider:     prov,
			Registry:     models,
			Model:        "claude-opus-5-5",
			SystemPrompt: "sys",
			MaxSteps:     4,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("continue"))
		if err != nil {
			t.Fatalf("loop.Run failed: %v", err)
		}
		if out.Final.Text() != "compacted anthropic ok" {
			t.Fatalf("Final = %q, want %q", out.Final.Text(), "compacted anthropic ok")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("gemini mid-stream context-length error frame triggers compaction", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if attempts.Add(1) == 1 {
				_, _ = io.WriteString(w, `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"partial"}]}}

event: error
data: {"event_type":"error","error":{"message":"prompt is too long: 15000 tokens > 8192 maximum","code":"invalid_request"}}

`)
				return
			}
			_, _ = io.WriteString(w, `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"compacted gemini ok"}]}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":2000,"total_output_tokens":5}}}

event: done
data: [DONE]

`)
		}))
		t.Cleanup(srv.Close)

		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)
		seedOversizedHistory(t, log, 6)

		prov := gemini.New(srv.URL, adaptertest.Secret("gem-key"))
		models := llm.NewRegistry()
		if err := models.Register(prov); err != nil {
			t.Fatal(err)
		}
		loop, err := NewLoop(Config{
			Provider:     prov,
			Registry:     models,
			Model:        "gemini-3.7-flash",
			SystemPrompt: "sys",
			MaxSteps:     4,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("continue"))
		if err != nil {
			t.Fatalf("loop.Run failed: %v", err)
		}
		if out.Final.Text() != "compacted gemini ok" {
			t.Fatalf("Final = %q, want %q", out.Final.Text(), "compacted gemini ok")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})
}
