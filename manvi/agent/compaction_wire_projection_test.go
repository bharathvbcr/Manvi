package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type replayingProvider struct {
	*replay.Provider
	replayable func(fromModel, toModel string) bool
}

func (p replayingProvider) ReplayableOn(fromModel, toModel string) bool {
	return p.replayable(fromModel, toModel)
}

func provenanceDroppedEvents(log *session.Log) int {
	n := 0
	for _, e := range log.Events() {
		if e.Type == session.ProvenanceDropped {
			n++
		}
	}
	return n
}

func reasoningToolTurn(provider, model, callID, toolName, reasoning string) replay.Turn {
	return replay.Turn{
		Chunks: []llm.Chunk{
			{Kind: llm.ChunkReasoning, Text: reasoning},
			{Kind: llm.ChunkToolCallStart, ToolCallID: llm.CallID(callID), ToolName: toolName},
		},
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: reasoning},
				llm.ToolCallBlock{ID: llm.CallID(callID), Name: toolName, Arguments: json.RawMessage(`{}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: provider, Model: model},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 400, OutputTokens: 300},
	}
}

func reasoningTextTurn(provider, model, reasoning, text string) replay.Turn {
	return replay.Turn{
		Chunks: []llm.Chunk{
			{Kind: llm.ChunkReasoning, Text: reasoning},
			{Kind: llm.ChunkText, Text: text},
		},
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: reasoning},
				llm.TextBlock{Text: text},
			},
			Provenance: &llm.AssistantProvenance{Provider: provider, Model: model},
		},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 500, OutputTokens: 200},
	}
}

// TestReproPhantomReasoningCompaction verifies that a 6-step local reasoning
// session with large non-replayable ReasoningBlock payloads and modest tool
// results does not prematurely compact tool results, does not report false
// context overflow, and records exactly one ProvenanceDropped event per step
// that strips reasoning (never doubled by compaction planning).
func TestReproPhantomReasoningCompaction(t *testing.T) {
	const (
		providerName = "local"
		modelName    = "qwen3-local"
		steps        = 6
	)
	bigThinking := strings.Repeat("thinking step by step through the repository layout and design choices. ", 160) // ~11.5 KiB (~2800+ est tokens)

	turns := make([]replay.Turn, 0, steps)
	for i := 1; i < steps; i++ {
		turns = append(turns, reasoningToolTurn(providerName, modelName, fmt.Sprintf("call_%d", i), "inspect", bigThinking))
	}
	turns = append(turns, reasoningTextTurn(providerName, modelName, bigThinking, "all done"))

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result {
			return tools.Result{Text: bigOutput(6, string(c.ID))}
		},
	}); err != nil {
		t.Fatal(err)
	}

	raw := replay.New(replay.Fixture{
		Provider: providerName,
		Capabilities: []llm.Capability{{
			Provider: providerName, Model: modelName,
			ContextWindow: 9000, MaxOutputTokens: 1024,
			SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: turns,
	})
	provider := replayingProvider{Provider: raw, replayable: local.ReplayableOn}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "you are a careful coding assistant",
		MaxSteps:        10,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("inspect the workspace"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != steps {
		t.Fatalf("steps = %d, want %d", out.Steps, steps)
	}
	if got := compactionEvents(log); got != 0 {
		t.Errorf("ToolResultCompacted events = %d, want 0 (non-replayable reasoning must not trigger compaction)", got)
	}
	if got := overflowEvents(log); got != 0 {
		t.Errorf("ContextOverflow events = %d, want 0", got)
	}
	if out.ContextOverflowed {
		t.Errorf("Outcome.ContextOverflowed = true, want false")
	}
	// Step 1 has no prior assistant messages; steps 2..6 each strip prior
	// non-replayable reasoning blocks once in assembleRequest.
	if got := provenanceDroppedEvents(log); got != steps-1 {
		t.Errorf("ProvenanceDropped events = %d, want %d (one per step that strips reasoning)", got, steps-1)
	}
}

// TestXAINonReplayableReasoningDoesNotTriggerPrematureCompaction verifies that
// xAI's non-replayable reasoning blocks are excluded from compaction planning.
func TestXAINonReplayableReasoningDoesNotTriggerPrematureCompaction(t *testing.T) {
	const (
		providerName = "xai"
		modelName    = "grok-4"
		steps        = 6
	)
	bigThinking := strings.Repeat("xai internal reasoning trace over tool output and file diffs. ", 180)

	turns := make([]replay.Turn, 0, steps)
	for i := 1; i < steps; i++ {
		turns = append(turns, reasoningToolTurn(providerName, modelName, fmt.Sprintf("xai_%d", i), "inspect", bigThinking))
	}
	turns = append(turns, reasoningTextTurn(providerName, modelName, bigThinking, "finished"))

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result {
			return tools.Result{Text: bigOutput(6, string(c.ID))}
		},
	}); err != nil {
		t.Fatal(err)
	}

	raw := replay.New(replay.Fixture{
		Provider: providerName,
		Capabilities: []llm.Capability{{
			Provider: providerName, Model: modelName,
			ContextWindow: 9000, MaxOutputTokens: 1024,
			SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: turns,
	})
	provider := replayingProvider{Provider: raw, replayable: xai.ReplayableOn}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "you are a careful coding assistant",
		MaxSteps:        10,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("check the files"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != steps {
		t.Fatalf("steps = %d, want %d", out.Steps, steps)
	}
	if got := compactionEvents(log); got != 0 {
		t.Errorf("ToolResultCompacted events = %d, want 0", got)
	}
	if got := overflowEvents(log); got != 0 {
		t.Errorf("ContextOverflow events = %d, want 0", got)
	}
	if out.ContextOverflowed {
		t.Errorf("Outcome.ContextOverflowed = true, want false")
	}
	if got := provenanceDroppedEvents(log); got != steps-1 {
		t.Errorf("ProvenanceDropped events = %d, want %d", got, steps-1)
	}
}

// TestReplayableReasoningStillCountsTowardCompactionBudget verifies that when a
// provider reports ReplayableOn == true, reasoning blocks remain in the wire
// projection and still count toward Budget.Threshold().
func TestReplayableReasoningStillCountsTowardCompactionBudget(t *testing.T) {
	const (
		providerName = "replayable"
		modelName    = "reasoner-v1"
		steps        = 6
	)
	bigThinking := strings.Repeat("replayable reasoning tokens that remain on the wire each step. ", 160)

	turns := make([]replay.Turn, 0, steps)
	for i := 1; i < steps; i++ {
		turns = append(turns, reasoningToolTurn(providerName, modelName, fmt.Sprintf("rep_%d", i), "inspect", bigThinking))
	}
	turns = append(turns, reasoningTextTurn(providerName, modelName, bigThinking, "done"))

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result {
			return tools.Result{Text: bigOutput(25, string(c.ID))}
		},
	}); err != nil {
		t.Fatal(err)
	}

	raw := replay.New(replay.Fixture{
		Provider: providerName,
		Capabilities: []llm.Capability{{
			Provider: providerName, Model: modelName,
			ContextWindow: 9000, MaxOutputTokens: 1024,
			SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: turns,
	})
	provider := replayingProvider{
		Provider:   raw,
		replayable: func(_, _ string) bool { return true },
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "you are a careful coding assistant",
		MaxSteps:        10,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("inspect with replayable reasoning"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != steps {
		t.Fatalf("steps = %d, want %d", out.Steps, steps)
	}
	if got := compactionEvents(log); got == 0 {
		t.Errorf("ToolResultCompacted events = 0, want > 0 when replayable reasoning pushes total over budget")
	}
	if got := provenanceDroppedEvents(log); got != 0 {
		t.Errorf("ProvenanceDropped events = %d, want 0 for replayable provider", got)
	}
}

// TestEmptiedReasoningOnlyAssistantMessageCompactsCorrectResult verifies that
// when a local session contains a truncated reasoning-only assistant message
// (which PrepareHistoryFor drops completely) alongside genuine tool-result
// growth and reused call IDs, compaction resolves l.log.ResultSeqs cleanly and
// compacts the right tool result occurrence.
func TestEmptiedReasoningOnlyAssistantMessageCompactsCorrectResult(t *testing.T) {
	const (
		providerName = "local"
		modelName    = "qwen3-local"
	)

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}

	appendMsg := func(typ session.Type, msg llm.Message) {
		if _, err := log.Append(typ, session.MessageData{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed history:
	// 1. Initial user message.
	appendMsg(session.UserMessage, userMsg("start"))

	// 2. First tool round with call ID "call_dup" (occurrence 1) — large result, eligible for compaction.
	appendMsg(session.AssistantMessage, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "initial thought"},
			llm.ToolCallBlock{ID: "call_dup", Name: "inspect", Arguments: json.RawMessage(`{}`)},
		},
		Provenance: &llm.AssistantProvenance{Provider: providerName, Model: modelName},
	})
	if _, err := log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID: "call_dup",
		Text:       bigOutput(120, "dup_first"),
	}); err != nil {
		t.Fatal(err)
	}

	// 3. A truncated reasoning-only assistant message (hit max_tokens inside <think>).
	// PrepareHistoryFor drops this message entirely (Emptied: true).
	appendMsg(session.AssistantMessage, llm.Message{
		Role:       llm.RoleAssistant,
		Content:    []llm.ContentBlock{llm.ReasoningBlock{Text: strings.Repeat("truncated thinking ", 100)}},
		Provenance: &llm.AssistantProvenance{Provider: providerName, Model: modelName},
	})

	// 4. Several more tool rounds (including a reused "call_dup" occurrence 2 in the
	// protected tail) so total wire tokens exceed Budget.Threshold().
	for i := 0; i < 4; i++ {
		id := llm.CallID(fmt.Sprintf("call_%d", i))
		if i == 3 {
			id = "call_dup" // occurrence 2, inside the protected tail
		}
		appendMsg(session.AssistantMessage, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: id, Name: "inspect", Arguments: json.RawMessage(`{}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: providerName, Model: modelName},
		})
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       bigOutput(100, fmt.Sprintf("round_%d", i)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	raw := replay.New(replay.Fixture{
		Provider: providerName,
		Capabilities: []llm.Capability{{
			Provider: providerName, Model: modelName,
			ContextWindow: 9000, MaxOutputTokens: 1024,
			SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{reasoningTextTurn(providerName, modelName, "final thought", "continued cleanly")},
	})
	provider := replayingProvider{Provider: raw, replayable: local.ReplayableOn}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "you are a careful coding assistant",
		MaxSteps:        4,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("keep going"))
	if err != nil {
		t.Fatalf("loop.Run failed with emptied reasoning-only message: %v", err)
	}
	if out.Final.Text() != "continued cleanly" {
		t.Fatalf("final text = %q, want %q", out.Final.Text(), "continued cleanly")
	}

	// Verify compaction ran and targeted occurrence 1 of "call_dup", not occurrence 2.
	done, err := log.CompactedResults()
	if err != nil {
		t.Fatal(err)
	}
	if len(done) == 0 {
		t.Fatal("expected at least one tool result to be compacted")
	}
	sawFirst := false
	for _, k := range done {
		if k.ID == "call_dup" && k.Occurrence == 1 {
			sawFirst = true
		}
		if k.ID == "call_dup" && k.Occurrence == 2 {
			t.Errorf("protected occurrence 2 of call_dup was compacted")
		}
	}
	if !sawFirst {
		t.Errorf("expected occurrence 1 of call_dup to be compacted; compacted keys = %+v", done)
	}
}

// TestReportServerSideOverflowIgnoresNonReplayableForeignReasoning verifies that
// on a server-side clearing provider (Anthropic with tools offered),
// reportServerSideOverflow projects out non-replayable reasoning from a foreign
// provider so it does not emit a false ContextOverflow event.
func TestReportServerSideOverflowIgnoresNonReplayableForeignReasoning(t *testing.T) {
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
		Provider:     provider,
		Model:        "claude-opus-5-5",
		SystemPrompt: "p",
		MaxSteps:     4,
		MaxTokens:    1024,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	if !ServerSideClearing(loop.cfg.Provider, loop.wireSchemas(t.Context())) {
		t.Fatal("expected server-side clearing path for Anthropic with tools")
	}

	appendMsg := func(typ session.Type, msg llm.Message) {
		if _, err := log.Append(typ, session.MessageData{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}

	// Build a history that came from a foreign provider ("local") with huge
	// non-replayable reasoning blocks and tiny tool results. Even after
	// server-side tool clearing, the unstripped reasoning blocks alone exceed
	// Budget.Threshold(), while the wire-projected history is well under budget.
	foreignReasoning := strings.Repeat("foreign provider reasoning trace that anthropic will strip. ", 400)
	appendMsg(session.UserMessage, userMsg("handoff task"))
	for i := 0; i < 3; i++ {
		id := llm.CallID(fmt.Sprintf("foreign_%d", i))
		appendMsg(session.AssistantMessage, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: foreignReasoning},
				llm.ToolCallBlock{ID: id, Name: "echo", Arguments: json.RawMessage(`{}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-local"},
		})
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       "small result",
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendMsg(session.UserMessage, userMsg("continue on anthropic"))

	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}

	// Confirm the fixture actually exercises the bug: unstripped history exceeds
	// threshold even after EstimateAfterServerClearing.
	if got := EstimateAfterServerClearing(loop.cfg.SystemPrompt, loop.wireSchemas(t.Context()), msgs); got <= loop.Budget().Threshold() {
		t.Fatalf("unstripped EstimateAfterServerClearing = %d <= threshold %d; fixture would not exercise projection",
			got, loop.Budget().Threshold())
	}

	if _, err := loop.compact(msgs); err != nil {
		t.Fatalf("loop.compact: %v", err)
	}
	if got := overflowEvents(log); got != 0 || loop.overflowed {
		t.Errorf("overflow events=%d flagged=%v, want 0 and false (foreign reasoning is stripped before wire)", got, loop.overflowed)
	}
	if got := compactionEvents(log); got != 0 {
		t.Errorf("ToolResultCompacted events = %d, want 0", got)
	}
	if got := provenanceDroppedEvents(log); got != 0 {
		t.Errorf("ProvenanceDropped events = %d, want 0 (compact must remain read-only)", got)
	}
}

type textOnlyReplayingProvider struct {
	*replay.Provider
	replayable func(fromModel, toModel string) bool
	requests   []llm.Request
}

func (p *textOnlyReplayingProvider) ReplayableOn(fromModel, toModel string) bool {
	return p.replayable(fromModel, toModel)
}

func (p *textOnlyReplayingProvider) RequiresTextOnlyToolHistory(context.Context, string) bool {
	return true
}

func (p *textOnlyReplayingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	return p.Provider.Stream(ctx, req)
}

// TestTextOnlyToolHistoryRunsTier1CompactionBeforeEviction verifies that a
// local session with RequiresTextOnlyToolHistory == true keeps tool blocks
// structured through compaction planning so Tier 1 compacts old tool results
// before Tier 3 eviction, lowers tool blocks only on the wire, logs
// ProvenanceDropped once per step, and satisfies AssertModelVisibleFor.
func TestTextOnlyToolHistoryRunsTier1CompactionBeforeEviction(t *testing.T) {
	const (
		providerName = "local"
		modelName    = "qwen2.5-coder-text-fallback"
	)

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}

	appendMsg := func(typ session.Type, msg llm.Message) {
		if _, err := log.Append(typ, session.MessageData{Message: msg}); err != nil {
			t.Fatal(err)
		}
	}

	appendMsg(session.UserMessage, userMsg("start"))
	for i := 0; i < 6; i++ {
		id := llm.CallID(fmt.Sprintf("call_%d", i))
		appendMsg(session.AssistantMessage, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: fmt.Sprintf("step %d private reasoning", i)},
				llm.ToolCallBlock{ID: id, Name: "inspect", Arguments: json.RawMessage(`{}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: providerName, Model: modelName},
		})
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       bigOutput(120, fmt.Sprintf("payload_%d", i)),
		}); err != nil {
			t.Fatal(err)
		}
	}

	provider := &textOnlyReplayingProvider{
		Provider: replay.New(replay.Fixture{
			Provider: providerName,
			Capabilities: []llm.Capability{{
				Provider: providerName, Model: modelName,
				ContextWindow: 9000, MaxOutputTokens: 1024,
				SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: []replay.Turn{reasoningTextTurn(providerName, modelName, "final thought", "all compacted")},
		}),
		replayable: local.ReplayableOn,
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "you are a careful coding assistant",
		MaxSteps:        4,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("continue"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != 1 {
		t.Fatalf("steps = %d, want 1", out.Steps)
	}
	if out.ContextOverflowed {
		t.Fatal("out.ContextOverflowed = true, want false")
	}
	if got := compactionEvents(log); got == 0 {
		t.Fatal("expected Tier 1 ToolResultCompacted events on text-fallback provider, got 0")
	}
	evictions := 0
	for _, ev := range log.Events() {
		if ev.Type == session.HistoryEvicted {
			evictions++
		}
	}
	if evictions != 0 {
		t.Fatalf("HistoryEvicted events = %d, want 0 (Tier 1 must run before Tier 3 eviction)", evictions)
	}
	if got := provenanceDroppedEvents(log); got != 1 {
		t.Fatalf("ProvenanceDropped events = %d, want 1", got)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("sent requests = %d, want 1", len(provider.requests))
	}

	sawLoweredCall := false
	sawCompactedLoweredResult := false
	for msgIdx, msg := range provider.requests[0].Messages {
		for _, block := range msg.Content {
			switch b := block.(type) {
			case llm.ReasoningBlock:
				t.Errorf("wire message %d still carried ReasoningBlock", msgIdx)
			case llm.ToolCallBlock:
				t.Errorf("wire message %d still carried native ToolCallBlock on text-fallback provider", msgIdx)
			case llm.ToolResultBlock:
				t.Errorf("wire message %d still carried native ToolResultBlock on text-fallback provider", msgIdx)
			case llm.TextBlock:
				if strings.Contains(b.Text, "<tool_call>") {
					sawLoweredCall = true
				}
				if strings.Contains(b.Text, "<tool_response>") && strings.Contains(b.Text, "omitted to fit") {
					sawCompactedLoweredResult = true
				}
			}
		}
	}
	if !sawLoweredCall {
		t.Error("expected wire request to contain lowered <tool_call> text blocks")
	}
	if !sawCompactedLoweredResult {
		t.Error("expected wire request to contain compacted <tool_response> text blocks")
	}
}

// TestTokenCacheAccountsForTextOnlyToolOverheadAndInvalidatesOnModeSwitch
// verifies that CompactionTarget.TextOnlyToolHistory accounts for
// <tool_call>/<tool_response> wrapper token overhead and that TokenCache
// invalidates cached message token counts when switching between native and
// text-fallback tool modes.
func TestTokenCacheAccountsForTextOnlyToolOverheadAndInvalidatesOnModeSwitch(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "check file"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
		}},
	}

	nativeTarget := CompactionTarget{TextOnlyToolHistory: false}
	textOnlyTarget := CompactionTarget{TextOnlyToolHistory: true}

	nativeStateless := CountRequestTokensFor("sys", nil, msgs, nativeTarget)
	textOnlyStateless := CountRequestTokensFor("sys", nil, msgs, textOnlyTarget)
	if textOnlyStateless <= nativeStateless {
		t.Fatalf("text-fallback token estimate (%d) must exceed native estimate (%d) due to <tool_call>/<tool_response> wrappers",
			textOnlyStateless, nativeStateless)
	}

	// Verify TokenCache matches stateless counts and invalidates on mode switch.
	var cache TokenCache
	if got := cache.CountRequestTokensFor("sys", nil, msgs, nativeTarget); got != nativeStateless {
		t.Fatalf("cache native = %d, want %d", got, nativeStateless)
	}
	if got := cache.CountRequestTokensFor("sys", nil, msgs, textOnlyTarget); got != textOnlyStateless {
		t.Fatalf("cache after switching to text-fallback = %d, want %d (cache must invalidate on mode change)", got, textOnlyStateless)
	}
	if got := cache.CountRequestTokensFor("sys", nil, msgs, nativeTarget); got != nativeStateless {
		t.Fatalf("cache after switching back to native = %d, want %d (cache must invalidate on mode change)", got, nativeStateless)
	}
}

// TestLoopTextOnlyToolHistoryCachesPrefixAndMatchesLastEstimate runs a
// multi-step Loop turn on a text-only tool history + non-replayable provider
// with preserved AssistantProvenance and an adjacent RoleUser coalescing
// boundary, verifying bounded O(N) onCountMessageBlocks calls and zero drift
// between PlanCompactionFor and loop.lastEstimate.
func TestLoopTextOnlyToolHistoryCachesPrefixAndMatchesLastEstimate(t *testing.T) {
	const (
		providerName = "local"
		modelName    = "qwen2.5-coder-text-fallback"
	)

	var msgCounts int
	prevMsgHook := onCountMessageBlocks
	onCountMessageBlocks = func(llm.Message) { msgCounts++ }
	t.Cleanup(func() { onCountMessageBlocks = prevMsgHook })

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result {
			return tools.Result{Text: "output for " + string(c.ID)}
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed a prior tool call + tool result in the log so the new user message
	// from loop.Run sits immediately after a ToolResultBlock RoleUser message
	// and coalesces with it during lowerToolHistory.
	if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("prior task")}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "prior private thought"},
			llm.ToolCallBlock{ID: "prior_1", Name: "inspect", Arguments: json.RawMessage(`{"k":"v"}`)},
		},
		Provenance: &llm.AssistantProvenance{Provider: providerName, Model: modelName},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID: "prior_1",
		Text:       "prior tool result",
	}); err != nil {
		t.Fatal(err)
	}

	provider := &textOnlyReplayingProvider{
		Provider: replay.New(replay.Fixture{
			Provider: providerName,
			Capabilities: []llm.Capability{{
				Provider: providerName, Model: modelName,
				ContextWindow: 64000, MaxOutputTokens: 1024,
				SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: []replay.Turn{
				reasoningToolTurn(providerName, modelName, "call_1", "inspect", "step 1 private reasoning"),
				reasoningToolTurn(providerName, modelName, "call_2", "inspect", "step 2 private reasoning"),
				reasoningTextTurn(providerName, modelName, "step 3 private reasoning", "all done"),
			},
		}),
		replayable: local.ReplayableOn,
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "you are a careful coding assistant",
		MaxSteps:        6,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("continue with two tool calls"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != 3 {
		t.Fatalf("Steps = %d, want 3", out.Steps)
	}

	// Un-lowered history grows 4 -> 6 -> 8 messages (8 unique messages in l.tokenCache).
	// Lowered wire history coalesces prior_1 tool result + new user message, so it
	// grows 3 -> 5 -> 7 messages (7 unique messages in l.wireTokenCache).
	// Total bounded counts = 8 + 7 = 15 (vs 4+3 + 6+5 + 8+7 = 33 without caching).
	const wantCounts = 8 + 7
	if msgCounts != wantCounts {
		t.Errorf("onCountMessageBlocks calls = %d, want %d (once per unique un-lowered + lowered message)", msgCounts, wantCounts)
	}

	// Verify zero drift between PlanCompactionFor on the final step's un-lowered
	// prepared messages and loop.lastEstimate computed on the lowered wire request.
	derived, err := log.DeriveMessagesView()
	if err != nil {
		t.Fatalf("DeriveMessagesView: %v", err)
	}
	// Trim the final assistant response appended after step 3's streamResponse.
	preFinalStep := derived[:len(derived)-1]
	prepared, err := loop.prepareHistoryContext(context.Background(), preFinalStep)
	if err != nil {
		t.Fatalf("prepareHistoryContext: %v", err)
	}
	lastReq := provider.requests[len(provider.requests)-1]
	target := CompactionTarget{
		Provider:            provider,
		Model:               modelName,
		TextOnlyToolHistory: true,
	}
	plan := PlanCompactionFor(prepared.messages, lastReq.System, lastReq.Tools, Budget{ContextWindow: 64000, ReservedOutput: 1024}, nil, nil, target)
	if loop.lastEstimate != plan.Before {
		t.Errorf("loop.lastEstimate = %d, PlanCompactionFor.Before = %d (want zero drift)", loop.lastEstimate, plan.Before)
	}
}

type modelSelectiveTextOnlyProvider struct {
	*replay.Provider
	textOnlyModel string
	requests      []llm.Request
}

func (p *modelSelectiveTextOnlyProvider) ReplayableOn(_, _ string) bool { return false }

func (p *modelSelectiveTextOnlyProvider) RequiresTextOnlyToolHistory(_ context.Context, model string) bool {
	return model == p.textOnlyModel
}

func (p *modelSelectiveTextOnlyProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	return p.Provider.Stream(ctx, req)
}

// TestStreamResponseWaterfallModelOverrideUsesWireCache verifies that when an
// LLMRequest bus waterfall overrides request.Model to a text-only model,
// streamResponse evaluates RequiresTextOnlyToolHistory against request.Model
// and isolates the wire request in wireTokenCache without invalidating
// tokenCache.
func TestStreamResponseWaterfallModelOverrideUsesWireCache(t *testing.T) {
	const (
		providerName  = "local"
		nativeModel   = "native-model"
		textOnlyModel = "text-only-model"
	)

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "inspect", Description: "inspect", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}

	// Waterfall overrides request.Model to textOnlyModel and lowers messages.
	if _, err := bus.OnWaterfall(b, func(ev LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
		ev.Request.Model = textOnlyModel
		lowered := make([]llm.Message, len(ev.Request.Messages))
		for i, m := range ev.Request.Messages {
			lowered[i] = llm.LowerMessageToolBlocks(m)
		}
		ev.Request.Messages = lowered
		return next(ev)
	}); err != nil {
		t.Fatal(err)
	}

	prov := &modelSelectiveTextOnlyProvider{
		Provider: replay.New(replay.Fixture{
			Provider: providerName,
			Capabilities: []llm.Capability{
				{Provider: providerName, Model: nativeModel, ContextWindow: 64000, MaxOutputTokens: 1024, SupportsTools: true, SupportsStreaming: true},
				{Provider: providerName, Model: textOnlyModel, ContextWindow: 64000, MaxOutputTokens: 1024, SupportsTools: true, SupportsStreaming: true},
			},
			Turns: []replay.Turn{
				reasoningToolTurn(providerName, nativeModel, "c1", "inspect", "thought 1"),
				reasoningTextTurn(providerName, nativeModel, "thought 2", "done"),
			},
		}),
		textOnlyModel: textOnlyModel,
	}

	var msgCounts int
	prevMsgHook := onCountMessageBlocks
	onCountMessageBlocks = func(llm.Message) { msgCounts++ }
	t.Cleanup(func() { onCountMessageBlocks = prevMsgHook })

	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        nativeModel,
		SystemPrompt: "helper",
		MaxSteps:     4,
		MaxTokens:    1024,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("hello"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != 2 {
		t.Fatalf("Steps = %d, want 2", out.Steps)
	}
	// Step 1: 1 un-lowered + 1 lowered = 2.
	// Step 2: 2 new un-lowered (prefix hit on msg 0) + 2 new lowered (prefix hit on msg 0) = 4.
	// Total = 6 (vs 1 + 1 + 3 + 3 = 8 if wire request thrashed tokenCache).
	if msgCounts != 6 {
		t.Errorf("onCountMessageBlocks calls = %d, want 6", msgCounts)
	}
	if len(loop.wireTokenCache.msgs) != 3 {
		t.Errorf("wireTokenCache entries = %d, want 3", len(loop.wireTokenCache.msgs))
	}
}
