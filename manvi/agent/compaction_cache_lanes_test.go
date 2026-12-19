package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type nonReplayableScriptedProvider struct {
	*scriptedProvider
}

func (p *nonReplayableScriptedProvider) ReplayableOn(string, string) bool {
	return false
}

// TestLoopTextOnlyToolHistoryCachesPrefixLinearlyAndSingleImageDecode drives a
// 5-step Loop.Run on a text-only tool-history model with an image in the
// opening user message and verifies:
//   - unmodified prefix messages are counted once per lane (linear in unique
//     messages rather than quadratic in steps),
//   - images are decoded once across both compaction and wire lanes, and
//   - Stage 1 compaction token estimates match Stage 2 wire lastEstimate.
func TestLoopTextOnlyToolHistoryCachesPrefixLinearlyAndSingleImageDecode(t *testing.T) {
	imgBytes := pngOf(t, 200, 200)

	var msgCounts int
	var imgDecodes int
	prevMsgHook := onCountMessageBlocks
	prevImgHook := onDecodeImageTokens
	onCountMessageBlocks = func(llm.Message) { msgCounts++ }
	onDecodeImageTokens = func(llm.ImageBlock) { imgDecodes++ }
	t.Cleanup(func() {
		onCountMessageBlocks = prevMsgHook
		onDecodeImageTokens = prevImgHook
	})

	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "inspect_tool",
			Description: "inspects a target",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"step":{"type":"integer"}}}`),
		},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			if strings.Contains(string(call.Arguments), "2") {
				return tools.Result{Text: "permission denied", IsError: true}
			}
			return tools.Result{Text: "ok output\n"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const totalSteps = 5
	prov := &textOnlyScriptedProvider{
		scriptedProvider: &scriptedProvider{
			window: 128000,
			maxOut: 4096,
			respond: func(call int, _ llm.Request) (llm.Response, error) {
				if call < totalSteps {
					// Pretty-printed JSON arguments exercise JSON compaction parity.
					args := fmt.Sprintf("{\n  \"step\": %d,\n  \"label\": \"item-%d\"\n}", call, call)
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.TextBlock{Text: fmt.Sprintf("checking step %d", call)},
								llm.ToolCallBlock{
									ID:        llm.CallID(fmt.Sprintf("tc-%d", call)),
									Name:      "inspect_tool",
									Arguments: json.RawMessage(args),
								},
							},
						},
						Usage: llm.Usage{InputTokens: 100 * call, OutputTokens: 15},
					}, nil
				}
				return llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "completed all checks"}},
					},
					Usage: llm.Usage{InputTokens: 100 * call, OutputTokens: 10},
				}, nil
			},
		},
	}

	log := session.NewLog()
	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        "local-text-only",
		SystemPrompt: "you are a coding assistant",
		MaxSteps:     8,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.TextBlock{Text: "inspect this screenshot across 5 steps"},
			llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Steps != totalSteps {
		t.Fatalf("Steps = %d, want %d", out.Steps, totalSteps)
	}

	// 5 steps produce 1 + 2*(5-1) = 9 unique messages in history.
	// With separate compaction and wire lanes sharing one image cache:
	//   - each unique message is counted once in Stage 1 (9) and once in Stage 2 (9) = 18
	//     (before the fix, alternating lanes thrash every message twice per step: 2*(1+3+5+7+9) = 50),
	//   - the image is decoded once across both lanes.
	const wantUniqueMsgs = 1 + 2*(totalSteps-1)
	const wantMsgCounts = 2 * wantUniqueMsgs
	if msgCounts != wantMsgCounts {
		t.Errorf("onCountMessageBlocks fired %d times across %d-step text-only turn, want %d (once per unique message per lane)",
			msgCounts, totalSteps, wantMsgCounts)
	}
	if imgDecodes != 1 {
		t.Errorf("image decoded %d times across %d-step text-only turn, want 1", imgDecodes, totalSteps)
	}

	// Verify Stage 1 un-lowered estimate matches Stage 2 lowered lastEstimate with zero drift.
	derived, err := log.DeriveMessagesView()
	if err != nil {
		t.Fatal(err)
	}
	// Drop the final assistant message appended after the last request.
	stage1Msgs := derived[:len(derived)-1]
	lastReq := prov.requests[len(prov.requests)-1]
	stage1Target := CompactionTarget{
		Provider:            prov,
		Model:               "local-text-only",
		TextOnlyToolHistory: true,
	}
	stage1Est := CountRequestTokensFor(lastReq.System, lastReq.Tools, stage1Msgs, stage1Target)
	if stage1Est != loop.lastEstimate {
		t.Errorf("Stage 1 un-lowered estimate (%d) != Stage 2 wire lastEstimate (%d)", stage1Est, loop.lastEstimate)
	}
}

// TestLoopNonReplayableAssistantProvenanceDoesNotThrashCache verifies that a
// native-tool model whose assistant reasoning is non-replayable does not
// invalidate cached assistant messages in streamResponse on e.replayable.
func TestLoopNonReplayableAssistantProvenanceDoesNotThrashCache(t *testing.T) {
	var msgCounts int
	prevMsgHook := onCountMessageBlocks
	onCountMessageBlocks = func(llm.Message) { msgCounts++ }
	t.Cleanup(func() {
		onCountMessageBlocks = prevMsgHook
	})

	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "ping",
			Description: "pings",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "pong"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const totalSteps = 4
	prov := &nonReplayableScriptedProvider{
		scriptedProvider: &scriptedProvider{
			window: 128000,
			maxOut: 4096,
			respond: func(call int, _ llm.Request) (llm.Response, error) {
				provMeta := &llm.AssistantProvenance{Provider: "scripted", Model: "qwen-thinking"}
				if call < totalSteps {
					return llm.Response{
						Message: llm.Message{
							Role:       llm.RoleAssistant,
							Provenance: provMeta,
							Content: []llm.ContentBlock{
								llm.ReasoningBlock{Text: fmt.Sprintf("private thought step %d", call)},
								llm.ToolCallBlock{
									ID:        llm.CallID(fmt.Sprintf("p-%d", call)),
									Name:      "ping",
									Arguments: json.RawMessage(`{}`),
								},
							},
						},
						Usage: llm.Usage{InputTokens: 100 * call, OutputTokens: 10},
					}, nil
				}
				return llm.Response{
					Message: llm.Message{
						Role:       llm.RoleAssistant,
						Provenance: provMeta,
						Content: []llm.ContentBlock{
							llm.ReasoningBlock{Text: "final thought"},
							llm.TextBlock{Text: "done"},
						},
					},
					Usage: llm.Usage{InputTokens: 100 * call, OutputTokens: 10},
				}, nil
			},
		},
	}

	log := session.NewLog()
	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        "qwen-thinking",
		SystemPrompt: "assistant",
		MaxSteps:     6,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "run pings"}},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Steps != totalSteps {
		t.Fatalf("Steps = %d, want %d", out.Steps, totalSteps)
	}

	// 4 steps produce 1 + 2*(4-1) = 7 unique messages. Because streamResponse
	// supplies the active (Provider, Model) target, e.replayable matches across
	// compactPrepared and streamResponse so each unique message is counted once.
	const wantMsgCounts = 1 + 2*(totalSteps-1)
	if msgCounts != wantMsgCounts {
		t.Errorf("onCountMessageBlocks fired %d times across %d-step non-replayable turn, want %d",
			msgCounts, totalSteps, wantMsgCounts)
	}
}

// TestTextOnlyCountParityWithLowerToolHistoryAndIsErrorInvalidation verifies
// exact token-count parity between Stage 1 un-lowered messages with
// TextOnlyToolHistory=true and Stage 2 LowerToolHistoryContext output, and
// verifies that toggling ToolResultBlock.IsError invalidates TokenCache.
func TestTextOnlyCountParityWithLowerToolHistoryAndIsErrorInvalidation(t *testing.T) {
	imgBytes := pngOf(t, 120, 80)
	textOnlyProv := &textOnlyScriptedProvider{scriptedProvider: &scriptedProvider{window: 128000, maxOut: 4096}}

	cases := []struct {
		name string
		msgs []llm.Message
	}{
		{
			name: "normal tool call and result",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
				}},
			},
		},
		{
			name: "pretty-printed empty and malformed JSON arguments with surrounding assistant text",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "run tools"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.TextBlock{Text: "calling first tool"},
					llm.ToolCallBlock{ID: "c1", Name: "edit", Arguments: json.RawMessage("{\n  \"path\": \"a.go\",\n  \"old\": \"x\",\n  \"new\": \"y\"\n}")},
					llm.TextBlock{Text: "and second tool"},
					llm.ToolCallBlock{ID: "c2", Name: "noop", Arguments: nil},
					llm.ToolCallBlock{ID: "c3", Name: "broken", Arguments: json.RawMessage(`{not valid json`)},
					llm.TextBlock{Text: "\nalready has leading newline"},
				}},
			},
		},
		{
			name: "error tool results empty and non-empty with and without trailing newline",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "try command"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "sh", Arguments: json.RawMessage(`{"cmd":"false"}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "c1", IsError: true, Content: nil},
					llm.ToolResultBlock{ToolCallID: "c2", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "exit status 1"}}},
					llm.ToolResultBlock{ToolCallID: "c3", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "exit status 2\n"}}},
				}},
			},
		},
		{
			name: "adjacent text-only user messages merged after lowering",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"p":"a"}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: "contents"}}},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "follow-up user note"}}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "second follow-up"}}},
			},
		},
		{
			name: "tool result with image does not merge with following user text",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "screenshot"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "snap", Arguments: json.RawMessage(`{}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{
						ToolCallID: "c1",
						Content: []llm.ContentBlock{
							llm.TextBlock{Text: "captured"},
							llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
						},
					},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "what do you see?"}}},
			},
		},
	}

	toolSchemas := []llm.ToolSchema{
		{Name: "read_file", Description: "reads a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	stage1Target := CompactionTarget{Provider: textOnlyProv, Model: "local-m", TextOnlyToolHistory: true}
	wireTarget := CompactionTarget{Provider: textOnlyProv, Model: "local-m", TextOnlyToolHistory: false}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replay := llm.FilterReplayHistoryFor(tc.msgs, textOnlyProv, "local-m")
			lowered, _ := replay.LowerToolHistoryContext(context.Background(), textOnlyProv, "local-m")

			wantWire := CountRequestTokensFor("system prompt", toolSchemas, lowered, wireTarget)
			gotStateless := CountRequestTokensFor("system prompt", toolSchemas, replay.Messages, stage1Target)
			if gotStateless != wantWire {
				t.Errorf("stateless Stage 1 count = %d, want Stage 2 lowered count = %d", gotStateless, wantWire)
			}

			var cache TokenCache
			gotCached := cache.CountRequestTokensFor("system prompt", toolSchemas, replay.Messages, stage1Target)
			if gotCached != wantWire {
				t.Errorf("cached Stage 1 count = %d, want Stage 2 lowered count = %d", gotCached, wantWire)
			}
			// Second call must hit cache and remain equal.
			if gotCached2 := cache.CountRequestTokensFor("system prompt", toolSchemas, replay.Messages, stage1Target); gotCached2 != wantWire {
				t.Errorf("second cached Stage 1 count = %d, want %d", gotCached2, wantWire)
			}
		})
	}

	t.Run("IsError toggle invalidates single-block and multi-block cache entries", func(t *testing.T) {
		var cache TokenCache
		// Single-block ToolResultBlock (cbToolResultText fast path).
		singleOK := []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c1", IsError: false, Content: []llm.ContentBlock{llm.TextBlock{Text: "failed to open file"}}},
			},
		}}
		singleErr := []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "failed to open file"}}},
			},
		}}

		tokOK := cache.CountRequestTokensFor("sys", nil, singleOK, stage1Target)
		wantOK := CountRequestTokensFor("sys", nil, singleOK, stage1Target)
		if tokOK != wantOK {
			t.Fatalf("singleOK cached = %d, want %d", tokOK, wantOK)
		}
		tokErr := cache.CountRequestTokensFor("sys", nil, singleErr, stage1Target)
		wantErr := CountRequestTokensFor("sys", nil, singleErr, stage1Target)
		if tokErr != wantErr {
			t.Fatalf("singleErr cached = %d, want %d (IsError toggle did not invalidate cache)", tokErr, wantErr)
		}
		if tokErr <= tokOK {
			t.Fatalf("expected IsError=true count (%d) > IsError=false count (%d) due to ERROR: prefix", tokErr, tokOK)
		}

		// Multi-block message containing both cbToolResultText and cbToolResult.
		multiOK := []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c1", IsError: false, Content: []llm.ContentBlock{llm.TextBlock{Text: "first"}}},
				llm.ToolResultBlock{ToolCallID: "c2", IsError: false, Content: []llm.ContentBlock{
					llm.TextBlock{Text: "second"},
					llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
				}},
			},
		}}
		multiErr := []llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "first"}}},
				llm.ToolResultBlock{ToolCallID: "c2", IsError: true, Content: []llm.ContentBlock{
					llm.TextBlock{Text: "second"},
					llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
				}},
			},
		}}

		mTokOK := cache.CountRequestTokensFor("sys", nil, multiOK, stage1Target)
		if want := CountRequestTokensFor("sys", nil, multiOK, stage1Target); mTokOK != want {
			t.Fatalf("multiOK cached = %d, want %d", mTokOK, want)
		}
		mTokErr := cache.CountRequestTokensFor("sys", nil, multiErr, stage1Target)
		wantMultiErr := CountRequestTokensFor("sys", nil, multiErr, stage1Target)
		if mTokErr != wantMultiErr {
			t.Fatalf("multiErr cached = %d, want %d (multi-block IsError toggle did not invalidate cache)", mTokErr, wantMultiErr)
		}
		if mTokErr <= mTokOK {
			t.Fatalf("expected multiErr count (%d) > multiOK count (%d)", mTokErr, mTokOK)
		}
	})
}

// TestTextOnlyCalibratorAndOverflowRecoveryDomainParity drives a multi-step
// text-only Loop.Run with error tool results, pretty-printed JSON arguments,
// and merged adjacent user turns. It proves:
//   - Calibrator.Ratio() stays unbiased relative to true server InputTokens,
//   - recoverFromOverflow tightens Calibrator in the exact same token domain
//     that compactPrepared plans against, and recovers cleanly.
func TestTextOnlyCalibratorAndOverflowRecoveryDomainParity(t *testing.T) {
	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "check",
			Description: "checks state",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`),
		},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			if strings.Contains(string(call.Arguments), "1") {
				return tools.Result{Text: bigOutput(260, "err-body"), IsError: true}
			}
			return tools.Result{Text: "ok result"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-seed a prior user message so the next user message in Run creates an
	// adjacent user turn that LowerToolHistoryContext merges.
	log := session.NewLog()
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "context note before turn"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}

	overflowInjected := false
	var prov *textOnlyScriptedProvider
	prov = &textOnlyScriptedProvider{
		scriptedProvider: &scriptedProvider{
			window: 32768,
			maxOut: 4096,
			respond: func(call int, req llm.Request) (llm.Response, error) {
				wireTarget := CompactionTarget{Provider: prov, Model: req.Model}
				exactTokens := CountRequestTokensFor(req.System, req.Tools, req.Messages, wireTarget)
				switch call {
				case 1:
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.ToolCallBlock{
									ID:        "c1",
									Name:      "check",
									Arguments: json.RawMessage("{\n  \"n\": 1,\n  \"verbose\": true\n}"),
								},
							},
						},
						Usage: llm.Usage{InputTokens: exactTokens, OutputTokens: 12},
					}, nil
				case 2:
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.ToolCallBlock{
									ID:        "c2",
									Name:      "check",
									Arguments: json.RawMessage("{\n  \"n\": 2,\n  \"verbose\": false\n}"),
								},
							},
						},
						Usage: llm.Usage{InputTokens: exactTokens, OutputTokens: 12},
					}, nil
				case 3:
					// Simulate a runtime context-length refusal with an explicit
					// server limit below the current prompt so recoverFromOverflow
					// tightens Calibrator and runs compactPrepared.
					if !overflowInjected {
						overflowInjected = true
						return llm.Response{}, &transport.Error{
							Status: http.StatusBadRequest,
							Body:   `{"error":{"message":"exceeds the available context size","n_ctx":4096}}`,
						}
					}
					fallthrough
				default:
					return llm.Response{
						Message: llm.Message{
							Role:    llm.RoleAssistant,
							Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered and finished"}},
						},
						Usage: llm.Usage{InputTokens: exactTokens, OutputTokens: 10},
					}, nil
				}
			},
		},
	}

	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        "local-qwen",
		SystemPrompt: "you are a coding assistant",
		MaxSteps:     6,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "run checks and handle overflow"}},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !overflowInjected {
		t.Fatal("expected simulated context overflow to trigger")
	}
	if got := out.Final.Text(); got != "recovered and finished" {
		t.Fatalf("final response = %q, want %q", got, "recovered and finished")
	}

	// Verify Stage 1 estimate on the final pre-response history equals Stage 2 lastEstimate.
	derived, err := log.DeriveMessagesView()
	if err != nil {
		t.Fatal(err)
	}
	stage1Msgs := derived[:len(derived)-1]
	lastReq := prov.requests[len(prov.requests)-1]
	stage1Est := CountRequestTokensFor(lastReq.System, lastReq.Tools, stage1Msgs, CompactionTarget{
		Provider:            prov,
		Model:               "local-qwen",
		TextOnlyToolHistory: true,
	})
	if stage1Est != loop.lastEstimate {
		t.Errorf("Stage 1 estimate (%d) != Stage 2 lastEstimate (%d)", stage1Est, loop.lastEstimate)
	}

	// Verify Calibrator stays unbiased on steps 1-2 (before overflow tighten) by
	// checking a clean 2-step turn without overflow.
	cleanLog := session.NewLog()
	if _, err := cleanLog.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cleanLog.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "prior user note"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cleanLog.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}
	var cleanProv *textOnlyScriptedProvider
	cleanProv = &textOnlyScriptedProvider{
		scriptedProvider: &scriptedProvider{
			window: 32768,
			maxOut: 4096,
			respond: func(call int, req llm.Request) (llm.Response, error) {
				wireTarget := CompactionTarget{Provider: cleanProv, Model: req.Model}
				exactTokens := CountRequestTokensFor(req.System, req.Tools, req.Messages, wireTarget)
				if call == 1 {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.ToolCallBlock{
									ID:        "c1",
									Name:      "check",
									Arguments: json.RawMessage("{\n  \"n\": 1\n}"),
								},
							},
						},
						Usage: llm.Usage{InputTokens: exactTokens, OutputTokens: 10},
					}, nil
				}
				return llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}},
					},
					Usage: llm.Usage{InputTokens: exactTokens, OutputTokens: 10},
				}, nil
			},
		},
	}
	cleanLoop, err := NewLoop(Config{
		Provider:     cleanProv,
		Model:        "local-qwen",
		SystemPrompt: "you are a coding assistant",
		MaxSteps:     4,
	}, bus.New(), cleanLog, reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cleanLoop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "run check"}},
	}); err != nil {
		t.Fatalf("clean Run failed: %v", err)
	}
	if math.Abs(cleanLoop.calib.Ratio()-1.0) > 1e-9 {
		t.Errorf("Calibrator.Ratio() = %v, want 1.0 (unbiased)", cleanLoop.calib.Ratio())
	}
	cleanDerived, err := cleanLog.DeriveMessagesView()
	if err != nil {
		t.Fatal(err)
	}
	cleanLastReq := cleanProv.requests[len(cleanProv.requests)-1]
	cleanStage1Est := CountRequestTokensFor(cleanLastReq.System, cleanLastReq.Tools, cleanDerived[:len(cleanDerived)-1], CompactionTarget{
		Provider:            cleanProv,
		Model:               "local-qwen",
		TextOnlyToolHistory: true,
	})
	if cleanStage1Est != cleanLoop.lastEstimate {
		t.Errorf("clean Stage 1 estimate (%d) != Stage 2 lastEstimate (%d)", cleanStage1Est, cleanLoop.lastEstimate)
	}
}
