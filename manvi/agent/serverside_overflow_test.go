package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// When the server clears tool results the loop plans nothing, but it must still
// say so when clearing cannot be enough: the history that is left after the
// server keeps only its most recent tool uses is still over Manvi's budget. That
// is the signal the client-side planner gave as Insufficient, recorded as a
// ContextOverflow event and flagged on the loop, and it must not go quiet just
// because the provider changed who shrinks the history.

// serverSideOverflowLoop builds an Anthropic loop with a tool offered, over a log of n
// tool rounds whose results are each lines lines of output, ending in a user
// turn. The window is small so a few rounds are over budget.
func serverSideOverflowLoop(t *testing.T, n, lines int) (*Loop, *session.Log, []llm.Message) {
	t.Helper()
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "echo", Description: "echo", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	provider := windowed{Provider: anthropic.New("http://unused", adaptertest.Secret("k")), window: 8192}
	loop, err := NewLoop(Config{
		Provider: provider, Model: "claude-opus-5-5", SystemPrompt: "p", MaxSteps: 4, MaxTokens: 1024,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	appendMsg := func(role llm.Role, typ session.Type, blocks ...llm.ContentBlock) {
		if _, err := log.Append(typ, session.MessageData{Message: llm.Message{Role: role, Content: blocks}}); err != nil {
			t.Fatal(err)
		}
	}
	appendMsg(llm.RoleUser, session.UserMessage, llm.TextBlock{Text: "go"})
	for i := 0; i < n; i++ {
		id := llm.CallID(fmt.Sprintf("toolu_%d", i))
		appendMsg(llm.RoleAssistant, session.AssistantMessage, llm.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{}`)})
		if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: id, Text: bigOutput(lines, fmt.Sprintf("r%d", i))}); err != nil {
			t.Fatal(err)
		}
	}
	appendMsg(llm.RoleUser, session.UserMessage, llm.TextBlock{Text: "continue"})
	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	return loop, log, msgs
}

func overflowEvents(log *session.Log) int {
	n := 0
	for _, e := range log.Events() {
		if e.Type == session.ContextOverflow {
			n++
		}
	}
	return n
}

// When neither server-side clearing nor client-side compaction/eviction can
// bring history under budget (e.g. an oversized uncompactable user prompt),
// proactive fallback still runs client-side compaction and records the overflow.
func TestServerSideClearingThatCannotFitIsRecordedAsAnOverflow(t *testing.T) {
	loop, log, msgs := serverSideOverflowLoop(t, 3, 600)
	if !ServerSideClearing(loop.cfg.Provider, loop.schemas()) {
		t.Fatal("the fixture's request does not take the server-side path")
	}
	// Append an oversized uncompactable user message so history still exceeds
	// budget even after client-side compaction and eviction shrink the tool results.
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.TextBlock{Text: bigOutput(800, "uncompactable-user")},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	var err error
	msgs, err = log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if got := CountRequestTokens(loop.cfg.SystemPrompt, loop.schemas(), msgs); got <= loop.Budget().Threshold() {
		t.Fatalf("the fixture is not over budget (%d <= %d)", got, loop.Budget().Threshold())
	}
	if _, err := loop.compact(msgs); err != nil {
		t.Fatal(err)
	}
	if overflowEvents(log) != 1 || !loop.overflowed {
		t.Errorf("overflow events=%d flagged=%v, want one event and the flag set", overflowEvents(log), loop.overflowed)
	}
	if n := compactionEvents(log); n == 0 {
		t.Errorf("expected proactive client-side compaction attempts before reporting overflow, got %d", n)
	}
}

// Many small results are over budget together but the server can clear all but
// three of them, which fits: no overflow is reported, and no edit is made.
func TestServerSideClearingThatFitsReportsNothing(t *testing.T) {
	loop, log, msgs := serverSideOverflowLoop(t, 40, 30)
	if got := CountRequestTokens(loop.cfg.SystemPrompt, loop.schemas(), msgs); got <= loop.Budget().Threshold() {
		t.Fatalf("the fixture is not over budget (%d <= %d); it would pass without exercising clearing", got, loop.Budget().Threshold())
	}
	if _, err := loop.compact(msgs); err != nil {
		t.Fatal(err)
	}
	if overflowEvents(log) != 0 || loop.overflowed {
		t.Errorf("overflow events=%d flagged=%v for a history the server can clear under budget", overflowEvents(log), loop.overflowed)
	}
	if compactionEvents(log) != 0 {
		t.Error("a client-side edit was made on the server-side path")
	}
}

// A history already under budget is never reported.
func TestAnUnderBudgetServerSideHistoryReportsNothing(t *testing.T) {
	loop, log, msgs := serverSideOverflowLoop(t, 2, 5)
	if _, err := loop.compact(msgs); err != nil {
		t.Fatal(err)
	}
	if overflowEvents(log) != 0 || loop.overflowed {
		t.Error("an under-budget history was reported as an overflow")
	}
}

// The keep the loop assumes the server applies is the keep the adapter asks for.
func TestTheLoopAssumesTheKeepTheAdapterAsksFor(t *testing.T) {
	edit := anthropic.ContextEditsFor("claude-opus-5-5", 1024)[0]
	if edit.Keep == nil || edit.Keep.Type != "tool_uses" || edit.Keep.Value != serverKeepToolUses {
		t.Errorf("adapter keep = %+v, loop assumes %d tool uses", edit.Keep, serverKeepToolUses)
	}
}

// serverSideScriptedProvider wraps a scriptedProvider so it identifies as
// Anthropic (enabling ServerSideEditing and, when tools are present,
// ServerSideClearing) while letting tests script HTTP 400 overflow refusals.
type serverSideScriptedProvider struct {
	*scriptedProvider
}

func (p *serverSideScriptedProvider) Name() string {
	return anthropic.Name
}

func (p *serverSideScriptedProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          anthropic.Name,
		Model:             model,
		ContextWindow:     p.window,
		MaxOutputTokens:   p.maxOut,
		SupportsTools:     true,
		SupportsStreaming: true,
	}, true
}

func hasSignedReasoning(msgs []llm.Message) bool {
	for _, m := range msgs {
		for _, b := range m.Content {
			if rb, ok := b.(llm.ReasoningBlock); ok && rb.Signature != "" {
				return true
			}
		}
	}
	return false
}

// Three oversized tool results exceed budget even after server-side clearing
// (which keeps 3 tool uses). Proactive fallback must compact/evict them under
// budget, strip stale signed thinking blocks, and succeed on the first request
// without an HTTP 400 round-trip or a ContextOverflow event.
func TestServerSideClearingProactiveFallbackShrinksUnclearableHistory(t *testing.T) {
	t.Run("loop.compact shrinks oversized history under budget", func(t *testing.T) {
		loop, log, msgs := serverSideOverflowLoop(t, 3, 600)
		if !ServerSideClearing(loop.cfg.Provider, loop.schemas()) {
			t.Fatal("the fixture's request does not take the server-side path")
		}
		if got := EstimateAfterServerClearing(loop.cfg.SystemPrompt, loop.schemas(), msgs); got <= loop.Budget().Threshold() {
			t.Fatalf("fixture EstimateAfterServerClearing = %d <= threshold %d", got, loop.Budget().Threshold())
		}
		compacted, err := loop.compact(msgs)
		if err != nil {
			t.Fatal(err)
		}
		if got := CountRequestTokens(loop.cfg.SystemPrompt, loop.schemas(), compacted); got > loop.Budget().Threshold() {
			t.Errorf("compacted tokens = %d > threshold %d; want history shrunk under budget", got, loop.Budget().Threshold())
		}
		if compactionEvents(log) == 0 {
			t.Error("expected client-side ToolResultCompacted events on unclearable ServerSideClearing history, got 0")
		}
		if overflowEvents(log) != 0 || loop.overflowed {
			t.Errorf("overflow events=%d flagged=%v, want 0 and false after proactive fallback succeeded", overflowEvents(log), loop.overflowed)
		}
	})

	t.Run("Loop.Run succeeds on first request with AssertInvariant and strips stale thinking", func(t *testing.T) {
		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)
		if err := reg.Register(tools.Tool{
			Schema:  llm.ToolSchema{Name: "echo", Description: "echo", InputSchema: []byte(`{"type":"object"}`)},
			Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		}); err != nil {
			t.Fatal(err)
		}

		appendMsg := func(role llm.Role, typ session.Type, blocks ...llm.ContentBlock) {
			if _, err := log.Append(typ, session.MessageData{Message: llm.Message{Role: role, Content: blocks}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := log.Append(session.TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		appendMsg(llm.RoleUser, session.UserMessage, llm.TextBlock{Text: "go"})
		for i := 0; i < 3; i++ {
			id := llm.CallID(fmt.Sprintf("toolu_%d", i))
			appendMsg(llm.RoleAssistant, session.AssistantMessage,
				llm.ReasoningBlock{Text: "thinking", Signature: fmt.Sprintf("sig_%d", i)},
				llm.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{}`)},
			)
			if _, err := log.Append(session.ToolResult, session.ToolResultData{
				ToolCallID: id,
				Text:       bigOutput(600, fmt.Sprintf("r%d", i)),
			}); err != nil {
				t.Fatal(err)
			}
		}

		base := &scriptedProvider{
			window: 8192,
			maxOut: 1024,
			respond: func(_ int, req llm.Request) (llm.Response, error) {
				tokens := CountRequestTokens(req.System, req.Tools, req.Messages)
				if tokens > 6144 {
					return llm.Response{}, &transport.Error{
						Provider: anthropic.Name,
						Status:   http.StatusBadRequest,
						Body:     fmt.Sprintf("prompt is too long: %d tokens > 6144 maximum", tokens),
					}
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 10},
				}, nil
			},
		}
		prov := &serverSideScriptedProvider{scriptedProvider: base}
		loop, err := NewLoop(Config{
			Provider:        prov,
			Model:           "claude-opus-5-5",
			SystemPrompt:    "p",
			MaxSteps:        4,
			MaxTokens:       1024,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("continue"))
		if err != nil {
			t.Fatalf("Loop.Run failed: %v", err)
		}
		if len(base.requests) != 1 {
			t.Fatalf("provider calls = %d, want 1 (proactive fallback must avoid HTTP 400 round-trip)", len(base.requests))
		}
		if out.ContextOverflowed || overflowEvents(log) != 0 {
			t.Errorf("ContextOverflowed=%v overflowEvents=%d, want false and 0", out.ContextOverflowed, overflowEvents(log))
		}
		if compactionEvents(log) == 0 {
			t.Error("expected client-side ToolResultCompacted events, got 0")
		}
		// Signed reasoning blocks after the first compacted tool result must be stripped.
		if hasSignedReasoning(base.requests[0].Messages[2:]) {
			t.Error("stale signed reasoning blocks remained on the wire after proactive client-side compaction")
		}
	})
}

// An unexpected HTTP 400 context-length refusal on a ServerSideClearing turn
// (e.g. when token estimation under-counts or server-side clearing was
// insufficient) must recover via Loop.recoverFromOverflow instead of aborting.
func TestServerSideClearingRecoversFromHTTP400Overflow(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "echo", Description: "echo", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}

	appendMsg := func(role llm.Role, typ session.Type, blocks ...llm.ContentBlock) {
		if _, err := log.Append(typ, session.MessageData{Message: llm.Message{Role: role, Content: blocks}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	appendMsg(llm.RoleUser, session.UserMessage, llm.TextBlock{Text: "start"})
	for i := 0; i < 6; i++ {
		id := llm.CallID(fmt.Sprintf("toolu_%d", i))
		appendMsg(llm.RoleAssistant, session.AssistantMessage,
			llm.ReasoningBlock{Text: "step reasoning", Signature: fmt.Sprintf("sig_%d", i)},
			llm.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{}`)},
		)
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       bigOutput(80, fmt.Sprintf("r%d", i)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	base := &scriptedProvider{
		window: 32768,
		maxOut: 1024,
		respond: func(call int, req llm.Request) (llm.Response, error) {
			tokens := CountRequestTokens(req.System, req.Tools, req.Messages)
			if call == 1 {
				return llm.Response{}, &transport.Error{
					Provider: anthropic.Name,
					Status:   http.StatusBadRequest,
					Body:     "prompt is too long: 35000 tokens > 4096 maximum",
				}
			}
			return llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 10},
			}, nil
		},
	}
	prov := &serverSideScriptedProvider{scriptedProvider: base}
	loop, err := NewLoop(Config{
		Provider:        prov,
		Model:           "claude-opus-5-5",
		SystemPrompt:    "p",
		MaxSteps:        4,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !ServerSideClearing(loop.cfg.Provider, loop.schemas()) {
		t.Fatal("fixture did not enable ServerSideClearing")
	}

	out, err := loop.Run(context.Background(), userMsg("continue"))
	if err != nil {
		t.Fatalf("Loop.Run failed to recover from HTTP 400 overflow: %v", err)
	}
	if len(base.requests) != 2 {
		t.Fatalf("provider calls = %d, want 2 (initial 400 + recovered retry)", len(base.requests))
	}
	if compactionEvents(log) == 0 {
		t.Error("expected client-side ToolResultCompacted events during HTTP 400 recovery, got 0")
	}
	if firstTok, retryTok := CountRequestTokens(base.requests[0].System, base.requests[0].Tools, base.requests[0].Messages),
		CountRequestTokens(base.requests[1].System, base.requests[1].Tools, base.requests[1].Messages); retryTok >= firstTok {
		t.Errorf("retry tokens = %d >= initial tokens = %d; expected smaller payload after recovery", retryTok, firstTok)
	}
	if hasSignedReasoning(base.requests[1].Messages[2:]) {
		t.Error("stale signed reasoning blocks remained on retry after reactive compaction")
	}
	if out.ContextOverflowed || overflowEvents(log) != 0 {
		t.Errorf("ContextOverflowed=%v overflowEvents=%d, want false and 0 after recovery", out.ContextOverflowed, overflowEvents(log))
	}
}

// A mid-tool-round ServerSideEditing step without tools stays reactive-only
// during proactive compactPrepared (preserving signed thinking when no 400
// occurs), but must still recover via Loop.recoverFromOverflow on HTTP 400.
func TestMidRoundServerSideEditingRecoversFromHTTP400Overflow(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b) // No tools => ServerSideEditing=true, ServerSideClearing=false.

	appendMsg := func(role llm.Role, typ session.Type, blocks ...llm.ContentBlock) {
		if _, err := log.Append(typ, session.MessageData{Message: llm.Message{Role: role, Content: blocks}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	appendMsg(llm.RoleUser, session.UserMessage, llm.TextBlock{Text: "start"})
	for i := 0; i < 4; i++ {
		id := llm.CallID(fmt.Sprintf("toolu_prior_%d", i))
		appendMsg(llm.RoleAssistant, session.AssistantMessage,
			llm.ReasoningBlock{Text: "prior thought", Signature: fmt.Sprintf("sig_prior_%d", i)},
			llm.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{}`)},
		)
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       bigOutput(80, fmt.Sprintf("prior%d", i)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	var step2Calls int
	base := &scriptedProvider{
		window: 32768,
		maxOut: 1024,
		respond: func(call int, req llm.Request) (llm.Response, error) {
			tokens := CountRequestTokens(req.System, req.Tools, req.Messages)
			if call == 1 {
				// Step 1 emits a tool call on a ChatOnly loop; Loop records an
				// error ToolResult so step 2 enters mid-tool-round (!AtTurnBoundary)
				// with zero tools.
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ReasoningBlock{Text: "mid-round thought", Signature: "sig_mid"},
							llm.ToolCallBlock{ID: "toolu_mid", Name: "echo", Arguments: json.RawMessage(`{}`)},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 15},
				}, nil
			}
			step2Calls++
			if step2Calls == 1 {
				if AtTurnBoundary(req.Messages) {
					return llm.Response{}, fmt.Errorf("fixture error: step 2 request was unexpectedly at a turn boundary")
				}
				return llm.Response{}, &transport.Error{
					Provider: anthropic.Name,
					Status:   http.StatusBadRequest,
					Body:     "prompt is too long: 35000 tokens > 4096 maximum",
				}
			}
			return llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "mid-round recovered"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 10},
			}, nil
		},
	}
	prov := &serverSideScriptedProvider{scriptedProvider: base}
	loop, err := NewLoop(Config{
		Provider:        prov,
		Model:           "claude-opus-5-5",
		SystemPrompt:    "p",
		MaxSteps:        4,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !ServerSideEditing(loop.cfg.Provider) || ServerSideClearing(loop.cfg.Provider, loop.schemas()) {
		t.Fatal("fixture must have ServerSideEditing=true and ServerSideClearing=false")
	}

	out, err := loop.Run(context.Background(), userMsg("continue"))
	if err != nil {
		t.Fatalf("Loop.Run failed to recover mid-round ServerSideEditing from HTTP 400: %v", err)
	}
	if len(base.requests) != 3 {
		t.Fatalf("provider calls = %d, want 3 (step 1 tool call, step 2 400, step 2 recovered retry)", len(base.requests))
	}
	if compactionEvents(log) == 0 {
		t.Error("expected client-side ToolResultCompacted events during mid-round HTTP 400 recovery, got 0")
	}
	if hasSignedReasoning(base.requests[2].Messages[2:]) {
		t.Error("stale signed reasoning blocks remained on mid-round retry after reactive compaction")
	}
	if out.ContextOverflowed || overflowEvents(log) != 0 {
		t.Errorf("ContextOverflowed=%v overflowEvents=%d, want false and 0 after recovery", out.ContextOverflowed, overflowEvents(log))
	}
}
