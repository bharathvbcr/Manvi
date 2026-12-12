package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// localReplayProvider wraps replay.Provider with local.ReplayableOn so
// llm.PrepareHistoryFor exercises the exact same fail-closed reasoning-strip
// path as llm/local.
type localReplayProvider struct {
	*replay.Provider
	seenRequests []llm.Request
}

func (p *localReplayProvider) ReplayableOn(fromModel, toModel string) bool {
	return local.ReplayableOn(fromModel, toModel)
}

func (p *localReplayProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.seenRequests = append(p.seenRequests, req)
	return p.Provider.Stream(ctx, req)
}

func TestProvenanceDedup40StepLocalReasoningRun(t *testing.T) {
	const totalSteps = 40
	const modelName = "qwen3-32b"

	turns := make([]replay.Turn, 0, totalSteps)
	for step := 1; step < totalSteps; step++ {
		callID := llm.CallID(fmt.Sprintf("call-%d", step))
		turns = append(turns, replay.Turn{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: fmt.Sprintf("step %d reasoning", step)},
					llm.ToolCallBlock{ID: callID, Name: "noop", Arguments: json.RawMessage(fmt.Sprintf(`{"step":%d}`, step))},
				},
				Provenance: &llm.AssistantProvenance{Provider: "local", Model: modelName},
			},
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{InputTokens: 50, OutputTokens: 20},
		})
	}
	turns = append(turns, replay.Turn{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "final reasoning"},
				llm.TextBlock{Text: "all done"},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: modelName},
		},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 50, OutputTokens: 10},
	})

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "noop", Description: "no-op tool for testing"},
		ReadOnly: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			return tools.Result{Text: "ok " + string(call.Arguments)}
		},
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}

	provider := &localReplayProvider{
		Provider: replay.New(replay.Fixture{
			Provider: "local",
			Capabilities: []llm.Capability{{
				Provider: "local", Model: modelName,
				ContextWindow: 200000, MaxOutputTokens: 8192,
				SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: turns,
		}),
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           modelName,
		SystemPrompt:    "test",
		MaxSteps:        totalSteps,
		MaxTokens:       1024,
		AssertInvariant: true,
		SessionID:       "test-session",
	}, b, log, reg)
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	out, err := loop.Run(context.Background(), userMsg("run 40 steps"))
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}
	if out.Steps != totalSteps {
		t.Fatalf("steps = %d, want %d", out.Steps, totalSteps)
	}

	// Verify PrepareHistoryFor still stripped all reasoning blocks on every
	// outbound request.
	if len(provider.seenRequests) != totalSteps {
		t.Fatalf("seenRequests = %d, want %d", len(provider.seenRequests), totalSteps)
	}
	for reqIdx, req := range provider.seenRequests {
		for msgIdx, msg := range req.Messages {
			for _, block := range msg.Content {
				if block.Kind() == llm.KindReasoning {
					t.Fatalf("request %d message %d still carried a reasoning block", reqIdx, msgIdx)
				}
			}
		}
	}

	// Verify persisted ProvenanceDropped entries are linear (at most 39) instead
	// of quadratic (780).
	dropEvents := 0
	totalDrops := 0
	for _, e := range log.Events() {
		if e.Type != session.ProvenanceDropped {
			continue
		}
		var data session.DropData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatalf("unmarshal event %d: %v", e.Seq, err)
		}
		if data.Reason != "" {
			continue
		}
		dropEvents++
		totalDrops += len(data.Drops)
	}
	if dropEvents != totalSteps-1 {
		t.Fatalf("ProvenanceDropped events = %d, want %d", dropEvents, totalSteps-1)
	}
	if totalDrops > totalSteps-1 {
		t.Fatalf("persisted llm.Drop entries = %d, want at most %d (linear, not 780 quadratic)", totalDrops, totalSteps-1)
	}
	if totalDrops != totalSteps-1 {
		t.Fatalf("persisted llm.Drop entries = %d, want %d", totalDrops, totalSteps-1)
	}
}
