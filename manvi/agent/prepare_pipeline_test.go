package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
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

type recordingReplayingProvider struct {
	*replay.Provider
	replayable func(fromModel, toModel string) bool
	requests   []llm.Request
}

func (p *recordingReplayingProvider) ReplayableOn(fromModel, toModel string) bool {
	return p.replayable(fromModel, toModel)
}

func (p *recordingReplayingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	return p.Provider.Stream(ctx, req)
}

// TestUnifiedPipelinePreparesOncePerNonCompactingStep verifies that on both
// local and xAI sessions with large non-replayable reasoning blocks, the
// unified pipeline invokes llm.PrepareHistoryFor exactly once per step (not
// twice), triggers zero compaction or false ContextOverflow, and logs
// session.ProvenanceDropped once per step that strips reasoning.
func TestUnifiedPipelinePreparesOncePerNonCompactingStep(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		model      string
		replayable func(string, string) bool
	}{
		{name: "local", provider: "local", model: "qwen3-local", replayable: local.ReplayableOn},
		{name: "xai", provider: "xai", model: "grok-4", replayable: xai.ReplayableOn},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const steps = 6
			bigThinking := strings.Repeat("detailed reasoning trace that must be stripped once before budgeting. ", 180)

			turns := make([]replay.Turn, 0, steps)
			for i := 1; i < steps; i++ {
				turns = append(turns, reasoningToolTurn(tc.provider, tc.model, fmt.Sprintf("call_%d", i), "inspect", bigThinking))
			}
			turns = append(turns, reasoningTextTurn(tc.provider, tc.model, bigThinking, "done"))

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

			provider := &recordingReplayingProvider{
				Provider: replay.New(replay.Fixture{
					Provider: tc.provider,
					Capabilities: []llm.Capability{{
						Provider: tc.provider, Model: tc.model,
						ContextWindow: 9000, MaxOutputTokens: 1024,
						SupportsTools: true, SupportsStreaming: true,
					}},
					Turns: turns,
				}),
				replayable: tc.replayable,
			}

			loop, err := NewLoop(Config{
				Provider:        provider,
				Model:           tc.model,
				SystemPrompt:    "you are a careful coding assistant",
				MaxSteps:        10,
				MaxTokens:       1024,
				AssertInvariant: true,
			}, b, log, reg)
			if err != nil {
				t.Fatal(err)
			}

			var prepareCalls atomic.Int64
			loop.prepareHistoryFor = func(msgs []llm.Message, p llm.Provider, m string) ([]llm.Message, []llm.Drop) {
				prepareCalls.Add(1)
				return llm.PrepareHistoryFor(msgs, p, m)
			}

			out, err := loop.Run(context.Background(), userMsg("inspect workspace"))
			if err != nil {
				t.Fatalf("loop.Run: %v", err)
			}
			if out.Steps != steps {
				t.Fatalf("steps = %d, want %d", out.Steps, steps)
			}
			if got := prepareCalls.Load(); got != steps {
				t.Errorf("llm.PrepareHistoryFor calls = %d, want %d (exactly once per non-compacting step)", got, steps)
			}
			if got := compactionEvents(log); got != 0 {
				t.Errorf("ToolResultCompacted events = %d, want 0", got)
			}
			if got := overflowEvents(log); got != 0 || out.ContextOverflowed {
				t.Errorf("overflow events = %d, ContextOverflowed = %v; want 0 and false", got, out.ContextOverflowed)
			}
			if got := provenanceDroppedEvents(log); got != steps-1 {
				t.Errorf("ProvenanceDropped events = %d, want %d", got, steps-1)
			}
			for reqIdx, req := range provider.requests {
				for msgIdx, msg := range req.Messages {
					for _, block := range msg.Content {
						if block.Kind() == llm.KindReasoning {
							t.Errorf("request %d message %d still carried a reasoning block", reqIdx, msgIdx)
						}
					}
				}
			}
		})
	}
}

// TestUnifiedPipelineCompactingStepRederivesAndRecordsDropsOnce verifies that
// when a step triggers compaction, history preparation runs once before
// compaction planning and once after re-derivation, passes AssertModelVisible,
// sends compacted tool results without reasoning blocks, and records
// session.ProvenanceDropped once (never duplicated across the re-derivation).
func TestUnifiedPipelineCompactingStepRederivesAndRecordsDropsOnce(t *testing.T) {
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

	appendMsg(session.UserMessage, userMsg("start"))
	for i := 0; i < 6; i++ {
		id := llm.CallID(fmt.Sprintf("call_%d", i))
		appendMsg(session.AssistantMessage, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: fmt.Sprintf("step %d non-replayable reasoning", i)},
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

	provider := &recordingReplayingProvider{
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

	var prepareCalls atomic.Int64
	loop.prepareHistoryFor = func(msgs []llm.Message, p llm.Provider, m string) ([]llm.Message, []llm.Drop) {
		prepareCalls.Add(1)
		return llm.PrepareHistoryFor(msgs, p, m)
	}

	out, err := loop.Run(context.Background(), userMsg("continue"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != 1 {
		t.Fatalf("steps = %d, want 1", out.Steps)
	}
	if got := compactionEvents(log); got == 0 {
		t.Fatal("expected at least one ToolResultCompacted event")
	}
	// One prepareHistory before compaction planning + one after re-derivation.
	if got := prepareCalls.Load(); got != 2 {
		t.Errorf("llm.PrepareHistoryFor calls = %d, want 2 on a compacting step", got)
	}
	// Drops must be recorded once from the final prepared slice, never duplicated.
	if got := provenanceDroppedEvents(log); got != 1 {
		t.Errorf("ProvenanceDropped events = %d, want 1", got)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("sent requests = %d, want 1", len(provider.requests))
	}
	sawCompacted := false
	for msgIdx, msg := range provider.requests[0].Messages {
		for _, block := range msg.Content {
			if block.Kind() == llm.KindReasoning {
				t.Errorf("sent message %d still carried a reasoning block after compaction", msgIdx)
			}
			if tr, ok := block.(llm.ToolResultBlock); ok {
				for _, inner := range tr.Content {
					if tb, ok := inner.(llm.TextBlock); ok && strings.Contains(tb.Text, "omitted to fit") {
						sawCompacted = true
					}
				}
			}
		}
	}
	if !sawCompacted {
		t.Error("expected sent request to carry compacted tool results")
	}
}

// TestUnifiedPipelineServerSideClearingPreparesOncePerStep verifies that on a
// server-side clearing provider (Anthropic with tools), reportServerSideOverflow
// and assembleRequest share a single prepareHistory pass per step.
func TestUnifiedPipelineServerSideClearingPreparesOncePerStep(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "echo", Description: "echo", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}

	anth := windowed{Provider: anthropic.New("http://unused", adaptertest.Secret("k")), window: 8192}
	loop, err := NewLoop(Config{
		Provider:     anth,
		Model:        "claude-opus-5-5",
		SystemPrompt: "p",
		MaxSteps:     4,
		MaxTokens:    1024,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !ServerSideClearing(loop.cfg.Provider, loop.wireSchemas(t.Context())) {
		t.Fatal("expected ServerSideClearing for anthropic with tools")
	}

	var prepareCalls atomic.Int64
	loop.prepareHistoryFor = func(msgs []llm.Message, p llm.Provider, m string) ([]llm.Message, []llm.Drop) {
		prepareCalls.Add(1)
		return llm.PrepareHistoryFor(msgs, p, m)
	}

	if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("handoff")}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: strings.Repeat("foreign reasoning ", 400)},
			llm.TextBlock{Text: "prior reply"},
		},
		Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-local"},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("continue")}); err != nil {
		t.Fatal(err)
	}

	prep, err := loop.enterStep(context.Background(), 1, 1)
	if err != nil {
		t.Fatalf("enterStep: %v", err)
	}
	if _, err := loop.assembleRequest(context.Background(), prep); err != nil {
		t.Fatalf("assembleRequest: %v", err)
	}
	if got := prepareCalls.Load(); got != 1 {
		t.Errorf("llm.PrepareHistoryFor calls = %d, want 1 across enterStep + assembleRequest", got)
	}
	if got := provenanceDroppedEvents(log); got != 1 {
		t.Errorf("ProvenanceDropped events = %d, want 1", got)
	}
	if got := overflowEvents(log); got != 0 || loop.overflowed {
		t.Errorf("overflow events = %d, overflowed = %v; want 0 and false", got, loop.overflowed)
	}
}

// TestPreStepRejectionLeavesBalancedLogAndNoDrops verifies that a PreStep
// listener rejecting a step leaves StepStart/StepEnd balanced and emits no
// ProvenanceDropped events.
func TestPreStepRejectionLeavesBalancedLogAndNoDrops(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)

	if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("prior")}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "non-replayable thought"},
			llm.TextBlock{Text: "prior answer"},
		},
		Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-local"},
	}}); err != nil {
		t.Fatal(err)
	}

	raw := replay.New(replay.Fixture{
		Provider: "local",
		Capabilities: []llm.Capability{{
			Provider: "local", Model: "qwen3-local",
			ContextWindow: 9000, MaxOutputTokens: 1024,
			SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: []replay.Turn{textTurn("never reached")},
	})
	provider := replayingProvider{Provider: raw, replayable: local.ReplayableOn}

	loop, err := NewLoop(Config{
		Provider:  provider,
		Model:     "qwen3-local",
		MaxSteps:  4,
		MaxTokens: 1024,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := bus.OnWaterfall(b, func(e PreStep, next bus.Next[PreStep]) PreStep {
		e.Reject = errors.New("policy rejected")
		return e
	}); err != nil {
		t.Fatal(err)
	}

	_, err = loop.Run(context.Background(), userMsg("blocked"))
	if err == nil || !strings.Contains(err.Error(), "policy rejected") {
		t.Fatalf("Run err = %v, want policy rejected", err)
	}
	ts, te, ss, se := boundaryCounts(log)
	if ts != 1 || te != 1 || ss != 0 || se != 0 {
		t.Fatalf("boundaries turn=%d/%d step=%d/%d, want 1/1 and 0/0", ts, te, ss, se)
	}
	if got := provenanceDroppedEvents(log); got != 0 {
		t.Errorf("ProvenanceDropped events = %d, want 0 on rejected step", got)
	}
}

// TestDownstreamPreStepMutationRepreparesBeforeWire verifies that if a PreStep
// listener registered after NewLoop replaces e.Messages with unstripped
// messages, enterStep re-runs prepareHistory so non-replayable reasoning never
// leaks onto the wire.
func TestDownstreamPreStepMutationRepreparesBeforeWire(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)

	if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("prior")}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "non-replayable thought"},
			llm.TextBlock{Text: "prior answer"},
		},
		Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-local"},
	}}); err != nil {
		t.Fatal(err)
	}

	provider := &recordingReplayingProvider{
		Provider: replay.New(replay.Fixture{
			Provider: "local",
			Capabilities: []llm.Capability{{
				Provider: "local", Model: "qwen3-local",
				ContextWindow: 9000, MaxOutputTokens: 1024,
				SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: []replay.Turn{textTurn("ok")},
		}),
		replayable: local.ReplayableOn,
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           "qwen3-local",
		MaxSteps:        4,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	// Register a downstream PreStep listener that replaces e.Messages with a
	// freshly derived (unstripped) slice from the log.
	if _, err := bus.OnWaterfall(b, func(e PreStep, next bus.Next[PreStep]) PreStep {
		rawMsgs, derr := log.DeriveMessages()
		if derr != nil {
			e.Reject = derr
			return e
		}
		e.Messages = rawMsgs
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if len(provider.requests) != 1 {
		t.Fatalf("sent requests = %d, want 1", len(provider.requests))
	}
	for msgIdx, msg := range provider.requests[0].Messages {
		for _, block := range msg.Content {
			if block.Kind() == llm.KindReasoning {
				t.Errorf("request message %d leaked a reasoning block after downstream PreStep replacement", msgIdx)
			}
		}
	}
}
