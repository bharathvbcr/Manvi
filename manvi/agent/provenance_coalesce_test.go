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
// llm.PrepareHistoryFor strips reasoning on every step, matching llm/local.
type localReplayProvider struct {
	*replay.Provider
}

func (localReplayProvider) ReplayableOn(fromModel, toModel string) bool {
	return local.ReplayableOn(fromModel, toModel)
}

func TestLocalFortyStepRunCoalescesProvenanceDropsOnSave(t *testing.T) {
	const totalSteps = 40
	const model = "qwen3-32b"

	turns := make([]replay.Turn, 0, totalSteps)
	for step := 1; step < totalSteps; step++ {
		callID := llm.CallID(fmt.Sprintf("call_%02d", step))
		args := json.RawMessage(fmt.Sprintf(`{"step":%d}`, step))
		turns = append(turns, replay.Turn{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: fmt.Sprintf("thinking step %d", step)},
					llm.ToolCallBlock{ID: callID, Name: "ping", Arguments: args},
				},
				Provenance: &llm.AssistantProvenance{Provider: local.Name, Model: model},
			},
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{InputTokens: 50, OutputTokens: 20},
		})
	}
	turns = append(turns, replay.Turn{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "final thought"},
				llm.TextBlock{Text: "all 40 steps complete"},
			},
			Provenance: &llm.AssistantProvenance{Provider: local.Name, Model: model},
		},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 50, OutputTokens: 20},
	})

	b := bus.New()
	log := session.NewLog()
	var observedDrops []session.DropData
	log.Observe(func(e session.Event) {
		if e.Type != session.ProvenanceDropped {
			return
		}
		var d session.DropData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Errorf("decoding observed ProvenanceDropped: %v", err)
			return
		}
		observedDrops = append(observedDrops, d)
	})

	registry := tools.NewRegistry(b)
	if err := registry.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "ping",
			Description: "returns pong",
		},
		ReadOnly: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			return tools.Result{Text: "pong " + string(call.Arguments)}
		},
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}

	provider := localReplayProvider{
		Provider: replay.New(replay.Fixture{
			Provider: local.Name,
			Capabilities: []llm.Capability{{
				Provider: local.Name, Model: model,
				ContextWindow: 200000, MaxOutputTokens: 8192,
				SupportsTools: true, SupportsStreaming: true,
			}},
			Turns: turns,
		}),
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           model,
		SystemPrompt:    "you are a builder",
		MaxSteps:        totalSteps + 1,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, registry)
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

	// Live observers must still receive every per-step ProvenanceDropped event
	// (steps 2..40 -> 39 events, carrying 1..39 Drop entries respectively).
	if len(observedDrops) != totalSteps-1 {
		t.Fatalf("live observer received %d ProvenanceDropped events, want %d", len(observedDrops), totalSteps-1)
	}
	totalObservedEntries := 0
	for i, d := range observedDrops {
		wantLen := i + 1
		if len(d.Drops) != wantLen {
			t.Fatalf("observed ProvenanceDropped[%d] had %d drops, want %d", i, len(d.Drops), wantLen)
		}
		totalObservedEntries += len(d.Drops)
	}
	if totalObservedEntries != (totalSteps-1)*totalSteps/2 {
		t.Fatalf("total observed drop entries = %d, want %d", totalObservedEntries, (totalSteps-1)*totalSteps/2)
	}

	// Saving and reloading must persist only 1 coalesced ProvenanceDropped event
	// with 39 llm.Drop entries.
	store := session.NewStore(t.TempDir())
	id := "0123456789abcdef"
	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Store.Save: %v", err)
	}
	reloaded, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Store.Load: %v", err)
	}

	var savedDrops []session.DropData
	for _, e := range reloaded.Events() {
		if e.Type != session.ProvenanceDropped {
			continue
		}
		var d session.DropData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatalf("decoding saved ProvenanceDropped: %v", err)
		}
		savedDrops = append(savedDrops, d)
	}
	if len(savedDrops) != 1 {
		t.Fatalf("saved session has %d ProvenanceDropped events, want 1", len(savedDrops))
	}
	if len(savedDrops[0].Drops) != totalSteps-1 {
		t.Fatalf("saved coalesced ProvenanceDropped has %d entries, want %d", len(savedDrops[0].Drops), totalSteps-1)
	}
}
