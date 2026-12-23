package harnessrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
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
	loop, err := NewTurnLoop(t.Context(), TurnFace{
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

type recordingInboxProvider struct {
	*replay.Provider
	requests            []llm.Request
	prepareHistoryCalls atomic.Int64
}

// ReplayableOn counts the calls made from llm.FilterReplayHistoryFor, the
// replay filter that agent's prepareHistoryContext runs once per call. The
// compaction planner asks ReplayableOn too, so only that caller is counted.
// (RequiresTextOnlyToolHistory used to be the probe; since history preparation
// was split into replay filtering and late tool lowering, prepareHistoryContext
// no longer asks it, and its count no longer moves with the prepare count.)
func (p *recordingInboxProvider) ReplayableOn(fromModel, toModel string) bool {
	if calledFrom("/llm.FilterReplayHistoryFor") {
		p.prepareHistoryCalls.Add(1)
	}
	return local.ReplayableOn(fromModel, toModel)
}

func (p *recordingInboxProvider) RequiresTextOnlyToolHistory(_ context.Context, _ string) bool {
	return false
}

// calledFrom reports whether a function whose full name ends in suffix is on
// the caller's stack.
func calledFrom(suffix string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, suffix) {
			return true
		}
		if !more {
			return false
		}
	}
}

func (p *recordingInboxProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	return p.Provider.Stream(ctx, req)
}

func seedLargeToolResultHistory(t *testing.T, log *session.Log, toolResultBytes int) {
	t.Helper()
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "initial task"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "call_old", Name: "inspect", Arguments: []byte(`{}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-local"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	line := "src/pkg/module.go:42: verbose diagnostic output line from tool execution\n"
	repeats := (toolResultBytes / len(line)) + 1
	if _, err := log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID: "call_old",
		Text:       strings.Repeat(line, repeats),
	}); err != nil {
		t.Fatal(err)
	}
	// Add 3 assistant/user exchanges (6 messages) so call_old sits outside ProtectedTail.
	for i := 0; i < 3; i++ {
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: fmt.Sprintf("step note %d", i)}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{
				Role:    llm.RoleUser,
				Content: []llm.ContentBlock{llm.TextBlock{Text: fmt.Sprintf("follow-up %d", i)}},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func countEventsByType(log *session.Log, typ session.Type) int {
	n := 0
	for _, ev := range log.Events() {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func TestNewTurnLoopDrainsInboxBeforeCompaction(t *testing.T) {
	log := session.NewLog()
	// ~8 KB tool result keeps pre-inbox history under the ~2928-token threshold
	// (6000 window - 1024 output - 2048 template overhead).
	seedLargeToolResultHistory(t, log, 8000)

	provider := &recordingInboxProvider{
		Provider: replay.New(replay.Fixture{
			Provider: "local",
			Capabilities: []llm.Capability{{
				Provider:        "local",
				Model:           "qwen3-local",
				ContextWindow:   6000,
				MaxOutputTokens: 1024,
				SupportsTools:   true,
			}},
			Turns: []replay.Turn{{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "acknowledged"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 1200, OutputTokens: 20},
			}},
		}),
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}

	inbox := make(chan string, 2)
	// ~2000 estimated tokens of parent steering pushes combined history (~3600)
	// over the ~2928-token threshold while pre-inbox history (~1600) stays under.
	parentSteering := strings.TrimSpace("focus on the parser fix: " + strings.Repeat("constraint detail for child sub-agent steering. ", 260))
	inbox <- parentSteering

	pipe := tools.NewRegistry(bus.New())
	loop, err := NewTurnLoop(t.Context(), TurnFace{
		MaxSteps:  4,
		MaxTokens: 1024,
	}, TurnDeps{
		Provider:        provider,
		Models:          models,
		Model:           "qwen3-local",
		SystemPrompt:    "you are a sub-agent",
		AssertInvariant: true,
		Log:             log,
		Tools:           pipe,
		Inbox:           inbox,
	})
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Steps != 1 {
		t.Fatalf("out.Steps = %d, want 1", out.Steps)
	}
	if got := countEventsByType(log, session.ToolResultCompacted); got == 0 {
		t.Fatalf("ToolResultCompacted events = 0, want >= 1 when inbox pushes history over budget")
	}
	if len(provider.requests) != 1 {
		t.Fatalf("sent requests = %d, want 1", len(provider.requests))
	}

	// Verify the sent wire request contains both the parent message and the
	// compacted older tool result (shorter than the original 8000 bytes).
	var sawParent, sawCompactedToolResult bool
	for _, msg := range provider.requests[0].Messages {
		for _, block := range msg.Content {
			switch b := block.(type) {
			case llm.TextBlock:
				if strings.Contains(b.Text, "[Message from parent agent]: "+parentSteering) {
					sawParent = true
				}
			case llm.ToolResultBlock:
				if b.ToolCallID == "call_old" {
					var totalLen int
					for _, inner := range b.Content {
						if tb, ok := inner.(llm.TextBlock); ok {
							totalLen += len(tb.Text)
						}
					}
					if totalLen < 4000 {
						sawCompactedToolResult = true
					}
				}
			}
		}
	}
	if !sawParent {
		t.Error("wire request did not include drained parent steering message")
	}
	if !sawCompactedToolResult {
		t.Error("wire request sent uncompacted older tool result instead of compacting before send")
	}
}

func TestNewTurnLoopInboxDrainsFIFOAndPreparesOnce(t *testing.T) {
	log := session.NewLog()
	// One assistant message with Provenance lets ReplayableOn count exact
	// prepareHistoryContext invocations on a non-compacting inbox step.
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "non-replayable local thought"},
				llm.TextBlock{Text: "working"},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3-local"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	provider := &recordingInboxProvider{
		Provider: replay.New(replay.Fixture{
			Provider: "local",
			Capabilities: []llm.Capability{{
				Provider:        "local",
				Model:           "qwen3-local",
				ContextWindow:   32768,
				MaxOutputTokens: 1024,
				SupportsTools:   true,
			}},
			Turns: []replay.Turn{{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
			}},
		}),
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}

	inbox := make(chan string, 4)
	inbox <- "   "
	inbox <- "first steering note"
	inbox <- "  second steering note  "
	close(inbox)

	pipe := tools.NewRegistry(bus.New())
	loop, err := NewTurnLoop(t.Context(), TurnFace{
		MaxSteps:  4,
		MaxTokens: 1024,
	}, TurnDeps{
		Provider: provider,
		Models:   models,
		Model:    "qwen3-local",
		Log:      log,
		Tools:    pipe,
		Inbox:    inbox,
	})
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}

	if _, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "next"}},
	}); err != nil {
		t.Fatalf("loop.Run: %v", err)
	}

	// The history holds one replay-filtered assistant message, so the replay
	// filter asks ReplayableOn once per prepareHistoryContext call; 1 confirms
	// enterStep reused *pre.prepared instead of preparing again.
	if got := provider.prepareHistoryCalls.Load(); got != 1 {
		t.Fatalf("prepareHistoryContext calls = %d, want 1 (reused pre.prepared)", got)
	}

	// Verify both parent messages landed in FIFO order and whitespace-only was skipped.
	if len(provider.requests) != 1 {
		t.Fatalf("sent requests = %d, want 1", len(provider.requests))
	}
	var wireTexts []string
	for _, msg := range provider.requests[0].Messages {
		for _, block := range msg.Content {
			if tb, ok := block.(llm.TextBlock); ok {
				if strings.HasPrefix(tb.Text, "[Message from parent agent]: ") {
					wireTexts = append(wireTexts, tb.Text)
				}
			}
			if block.Kind() == llm.KindReasoning {
				t.Error("wire request leaked non-replayable reasoning block")
			}
		}
	}
	wantTexts := []string{
		"[Message from parent agent]: first steering note",
		"[Message from parent agent]: second steering note",
	}
	if !slices.Equal(wireTexts, wantTexts) {
		t.Fatalf("drained parent messages = %q, want %q", wireTexts, wantTexts)
	}
}

func TestNewTurnLoopEmptyInboxPreservesAttachBusOrder(t *testing.T) {
	log := session.NewLog()
	provider := &recordingInboxProvider{
		Provider: replay.New(replay.Fixture{
			Provider: "local",
			Capabilities: []llm.Capability{{
				Provider:        "local",
				Model:           "qwen3-local",
				ContextWindow:   32768,
				MaxOutputTokens: 1024,
				SupportsTools:   true,
			}},
			Turns: []replay.Turn{{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 20, OutputTokens: 5},
			}},
		}),
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}

	inbox := make(chan string, 1) // empty
	var attachBusPreStepCount int
	pipe := tools.NewRegistry(bus.New())
	loop, err := NewTurnLoop(t.Context(), TurnFace{
		MaxSteps:  4,
		MaxTokens: 1024,
		AttachBus: func(b *bus.Bus) error {
			_, err := bus.OnWaterfall(b, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
				attachBusPreStepCount++
				return next(e)
			})
			return err
		},
	}, TurnDeps{
		Provider: provider,
		Models:   models,
		Model:    "qwen3-local",
		Log:      log,
		Tools:    pipe,
		Inbox:    inbox,
	})
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}
	if _, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
	}); err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if attachBusPreStepCount != 1 {
		t.Fatalf("AttachBus PreStep count = %d, want 1", attachBusPreStepCount)
	}
}

func TestNewTurnLoopFailureWithInboxReturnsError(t *testing.T) {
	inbox := make(chan string, 1)
	inbox <- "pending"

	// Missing Model causes agent.NewLoop to fail after inbox attachment.
	if _, err := NewTurnLoop(t.Context(), TurnFace{MaxSteps: 4}, TurnDeps{
		Log:   session.NewLog(),
		Tools: tools.NewRegistry(bus.New()),
		Inbox: inbox,
	}); err == nil {
		t.Fatal("expected NewTurnLoop to fail when agent.NewLoop fails")
	}

	// Nil log with non-nil inbox must fail during inbox attachment.
	if _, err := NewTurnLoop(t.Context(), TurnFace{MaxSteps: 4}, TurnDeps{
		Tools: tools.NewRegistry(bus.New()),
		Inbox: inbox,
	}); err == nil {
		t.Fatal("expected NewTurnLoop to fail when Inbox is set with nil Log")
	}

	// AttachBus failure after agent.NewLoop must also return error cleanly.
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "m",
			ContextWindow:   32768,
			MaxOutputTokens: 1024,
		}},
	})
	attachErr := errors.New("sensor failed")
	if _, err := NewTurnLoop(t.Context(), TurnFace{
		MaxSteps: 4,
		AttachBus: func(*bus.Bus) error {
			return attachErr
		},
	}, TurnDeps{
		Provider: provider,
		Model:    "m",
		Log:      session.NewLog(),
		Tools:    tools.NewRegistry(bus.New()),
		Inbox:    inbox,
	}); !errors.Is(err, attachErr) {
		t.Fatalf("NewTurnLoop err = %v, want %v", err, attachErr)
	}
}

type failingInboxLog struct {
	appendErr error
	deriveErr error
}

func (f failingInboxLog) Append(_ session.Type, _ any) (session.Event, error) {
	if f.appendErr != nil {
		return session.Event{}, f.appendErr
	}
	return session.Event{}, nil
}

func (f failingInboxLog) DeriveMessagesView() ([]llm.Message, error) {
	if f.deriveErr != nil {
		return nil, f.deriveErr
	}
	return nil, nil
}

func TestAttachInboxConsumerRejectsBeforeCompactionOnLogError(t *testing.T) {
	cases := []struct {
		name string
		log  failingInboxLog
		want error
	}{
		{name: "append error", log: failingInboxLog{appendErr: errors.New("append failed")}, want: errors.New("append failed")},
		{name: "derive error", log: failingInboxLog{deriveErr: errors.New("derive failed")}, want: errors.New("derive failed")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			inbox := make(chan string, 1)
			inbox <- "parent correction"

			dispose, err := attachInboxConsumer(b, inbox, tc.log)
			if err != nil {
				t.Fatalf("attachInboxConsumer: %v", err)
			}

			compactionRan := false
			if _, err := bus.OnWaterfall(b, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
				compactionRan = true
				return next(e)
			}); err != nil {
				t.Fatal(err)
			}

			res, err := bus.Waterfall(b, agent.PreStep{Ctx: context.Background(), Turn: 1, Step: 1})
			if err != nil {
				t.Fatalf("bus.Waterfall: %v", err)
			}
			if res.Reject == nil || res.Reject.Error() != tc.want.Error() {
				t.Fatalf("PreStep.Reject = %v, want %q", res.Reject, tc.want.Error())
			}
			if compactionRan {
				t.Fatal("downstream compaction listener ran after inbox listener rejected step")
			}

			// Verify dispose detaches the inbox listener without leaking.
			if err := dispose(); err != nil {
				t.Fatalf("dispose: %v", err)
			}
			if got := bus.Listeners[agent.PreStep](b); got != 1 {
				t.Fatalf("remaining PreStep listeners after dispose = %d, want 1", got)
			}
		})
	}
}
