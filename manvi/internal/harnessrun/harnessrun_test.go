package harnessrun

import (
	"context"
	"io"
	"slices"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBuildRunEnvValidatesEffortAndCeiling(t *testing.T) {
	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:          "replay",
			Model:             "m",
			ContextWindow:     32768,
			MaxOutputTokens:   4096,
			SupportsTools:     true,
			SupportsReasoning: true,
			EffortLevels:      []string{"low", "medium", "high"},
		}},
	})
	pipe := tools.NewRegistry(bus.New())

	env, err := BuildRunEnv(context.Background(), io.Discard, reg, pipe, RunEnvHooks{
		ProviderOverride:      provider,
		ModelOverride:         "m",
		EffortOverride:        "low",
		EffortCeilingOverride: "high",
	})
	if err != nil {
		t.Fatalf("valid effort/ceiling rejected: %v", err)
	}
	if env.Model != "m" || env.Effort != "low" || env.EffortCeiling != "high" {
		t.Fatalf("unexpected RunEnv: %+v", env)
	}

	if _, err := BuildRunEnv(context.Background(), io.Discard, reg, pipe, RunEnvHooks{
		ProviderOverride: provider,
		ModelOverride:    "m",
		EffortOverride:   "bogus-effort",
	}); err == nil {
		t.Fatal("expected unsupported effort to be rejected by capability.Validate")
	}

	if _, err := BuildRunEnv(context.Background(), io.Discard, reg, pipe, RunEnvHooks{
		ProviderOverride:      provider,
		ModelOverride:         "m",
		EffortOverride:        "high",
		EffortCeilingOverride: "low",
	}); err == nil {
		t.Fatal("expected ceiling below initial effort to be rejected by agent.PlanEffort")
	}
}

func TestNewTurnLoopInvokesAttachBusHook(t *testing.T) {
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "m",
			ContextWindow:   32768,
			MaxOutputTokens: 4096,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{{
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
		}},
	})
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	log := session.NewLog()
	pipe := tools.NewRegistry(bus.New())

	preSteps := 0
	stoppings := 0
	loop, err := NewTurnLoop(TurnFace{
		MaxSteps: 5,
		AttachBus: func(b *bus.Bus) error {
			if _, err := bus.OnWaterfall(b, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
				preSteps++
				return next(e)
			}); err != nil {
				return err
			}
			_, err := bus.OnSerial(b, func(_ context.Context, _ *agent.TurnStopping) error {
				stoppings++
				return nil
			})
			return err
		},
	}, TurnDeps{
		Provider: provider,
		Models:   models,
		Model:    "m",
		Log:      log,
		Tools:    pipe,
	})
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}

	outcome, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if outcome.Steps != 1 {
		t.Fatalf("outcome.Steps = %d, want 1", outcome.Steps)
	}
	if preSteps != 1 || stoppings != 1 {
		t.Fatalf("bus hooks: preSteps=%d stoppings=%d, want 1 and 1", preSteps, stoppings)
	}
}

// TestProviderNamesAreSorted pins the order the unknown-provider refusal lists
// adapters in, which cmd/manvi printed sorted before construction moved here.
func TestProviderNamesAreSorted(t *testing.T) {
	names := ProviderNames()
	if !slices.IsSorted(names) {
		t.Fatalf("ProviderNames() = %v, want sorted", names)
	}
	for _, name := range names {
		if !KnownProvider(name) {
			t.Errorf("KnownProvider(%q) = false for a listed provider", name)
		}
	}
	if KnownProvider("not-a-provider") {
		t.Error("KnownProvider accepted an unlisted name")
	}
}
