package harnessrun

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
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

func TestDefaultLocalConfigReadsSeedSamplingAndPenalties(t *testing.T) {
	reg, err := BuildFlagRegistry(map[string]string{
		flags.LLMLocalBaseURL:           "http://127.0.0.1:11434/v1",
		flags.LLMLocalContextWindow:     "32768",
		flags.LLMLocalMaxOutputTokens:   "4096",
		flags.LLMLocalSeed:              "42",
		flags.LLMLocalTemperature:       "0.6",
		flags.LLMLocalTopP:              "0.95",
		flags.LLMLocalMinP:              "0.05",
		flags.LLMLocalTopK:              "20",
		flags.LLMLocalRepetitionPenalty: "1.1",
		flags.LLMLocalPresencePenalty:   "0.2",
		flags.LLMLocalFrequencyPenalty:  "-0.2",
		flags.LLMLocalStop:              "END, <|eot|>",
		flags.LLMLocalStallTimeout:      "90s",
	})
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}
	cfg, err := DefaultLocalConfig(reg)
	if err != nil {
		t.Fatalf("DefaultLocalConfig: %v", err)
	}
	if cfg.Seed == nil || *cfg.Seed != 42 {
		t.Fatalf("Seed = %v, want 42", cfg.Seed)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0.6 {
		t.Fatalf("Temperature = %v, want 0.6", cfg.Temperature)
	}
	if cfg.TopP == nil || *cfg.TopP != 0.95 {
		t.Fatalf("TopP = %v, want 0.95", cfg.TopP)
	}
	if cfg.MinP == nil || *cfg.MinP != 0.05 {
		t.Fatalf("MinP = %v, want 0.05", cfg.MinP)
	}
	if cfg.TopK == nil || *cfg.TopK != 20 {
		t.Fatalf("TopK = %v, want 20", cfg.TopK)
	}
	if cfg.RepetitionPenalty == nil || *cfg.RepetitionPenalty != 1.1 {
		t.Fatalf("RepetitionPenalty = %v, want 1.1", cfg.RepetitionPenalty)
	}
	if cfg.PresencePenalty == nil || *cfg.PresencePenalty != 0.2 {
		t.Fatalf("PresencePenalty = %v, want 0.2", cfg.PresencePenalty)
	}
	if cfg.FrequencyPenalty == nil || *cfg.FrequencyPenalty != -0.2 {
		t.Fatalf("FrequencyPenalty = %v, want -0.2", cfg.FrequencyPenalty)
	}
	if cfg.StallTimeout != 90*time.Second {
		t.Fatalf("StallTimeout = %v, want 90s", cfg.StallTimeout)
	}
	if !slices.Equal(cfg.Stop, []string{"END", "<|eot|>"}) {
		t.Fatalf("Stop = %v, want [END <|eot|>]", cfg.Stop)
	}

	// Verify invalid sampling values are rejected.
	badTempReg, err := BuildFlagRegistry(map[string]string{
		flags.LLMLocalTemperature: "3.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DefaultLocalConfig(badTempReg); err == nil {
		t.Fatal("expected out-of-range temperature to be rejected")
	}

	badSeedReg, err := BuildFlagRegistry(map[string]string{
		flags.LLMLocalSeed: "not-an-int",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DefaultLocalConfig(badSeedReg); err == nil {
		t.Fatal("expected non-integer seed to be rejected")
	}

	badCapReg, err := BuildFlagRegistry(map[string]string{
		flags.LLMLocalContextWindow:   "4096",
		flags.LLMLocalMaxOutputTokens: "8192",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DefaultLocalConfig(badCapReg); err == nil {
		t.Fatal("expected max_output_tokens > context_window to be rejected")
	}
}
