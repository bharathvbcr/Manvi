package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// A turn cancelled while a tool is running leaves the log balanced and usable:
// the next Run on the same log (the TUI's very next prompt) must succeed and
// stay balanced, whichever await point the cancel landed on.
func TestACancelDuringToolDispatchLeavesTheLogBalancedAndReusable(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "slow", `{}`),
		textTurn("second turn works"),
	}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "slow"},
		Handler: func(c context.Context, _ tools.Call) tools.Result {
			close(started)
			<-c.Done()
			return tools.Result{Text: "interrupted", IsError: true}
		},
	}); err != nil {
		t.Fatal(err)
	}
	go func() {
		<-started
		cancel()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := h.loop.Run(ctx, userMsg("go"))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run must return context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the cancel")
	}
	requireBalanced(t, h.log)
	if _, err := h.loop.Run(context.Background(), userMsg("again")); err != nil {
		t.Fatalf("the turn after a mid-dispatch cancel failed: %v", err)
	}
	requireBalanced(t, h.log)
}

// hangingProvider streams one chunk and then blocks in Next until its context
// ends, so a cancel lands while the stream is live rather than before it.
type hangingProvider struct {
	llm.Provider
	streaming chan struct{}
}

type hangingStream struct {
	ctx       context.Context
	streaming chan struct{}
	sent      bool
}

func (p *hangingProvider) Stream(ctx context.Context, _ llm.Request) (llm.Stream, error) {
	return &hangingStream{ctx: ctx, streaming: p.streaming}, nil
}

func (s *hangingStream) Next() (llm.Chunk, error) {
	if !s.sent {
		s.sent = true
		return llm.Chunk{Kind: llm.ChunkText, Text: "partial"}, nil
	}
	close(s.streaming)
	<-s.ctx.Done()
	return llm.Chunk{}, s.ctx.Err()
}
func (s *hangingStream) Response() (llm.Response, error) { return llm.Response{}, s.ctx.Err() }
func (s *hangingStream) Close() error                    { return nil }

func TestACancelMidStreamLeavesTheLogBalancedAndReusable(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("second turn works")}, nil)
	hp := &hangingProvider{Provider: h.provider, streaming: make(chan struct{})}
	h.loop.cfg.Provider = hp
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-hp.streaming
		cancel()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := h.loop.Run(ctx, userMsg("go"))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run must return the cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after a mid-stream cancel")
	}
	requireBalanced(t, h.log)
	h.loop.cfg.Provider = h.provider
	if _, err := h.loop.Run(context.Background(), userMsg("again")); err != nil {
		t.Fatalf("the turn after a mid-stream cancel failed: %v", err)
	}
	requireBalanced(t, h.log)
}

// The projected stream is what NDJSON consumers delimit turns by: after a
// failed turn and a following good one, turn.start and turn.end counts agree.
func TestAFailedTurnProjectsEqualTurnStartAndEndCounts(t *testing.T) {
	loop, log := loopOver(t, []replay.Turn{{Err: "boom"}, answerTurn("second turn works")})
	if _, err := loop.Run(context.Background(), goPrompt()); err == nil {
		t.Fatal("the provider error was swallowed")
	}
	if _, err := loop.Run(context.Background(), goPrompt()); err != nil {
		t.Fatal(err)
	}
	starts, ends := 0, 0
	for _, e := range log.Events() {
		for _, ev := range ui.Project(e) {
			switch ev.Kind {
			case ui.KindTurnStart:
				starts++
			case ui.KindTurnEnd:
				ends++
			}
		}
	}
	if starts != 2 || ends != 2 {
		t.Fatalf("projected turn.start/turn.end = %d/%d, want 2/2", starts, ends)
	}
}

type countingProvider struct {
	llm.Provider
	streams atomic.Int32
}

func (p *countingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.streams.Add(1)
	return p.Provider.Stream(ctx, req)
}

func TestCancelDuringFirstOfTwoToolCallsSkipsSecondCompactionAndPhantomStep(t *testing.T) {
	twoCallTurn := replay.Turn{
		Chunks: []llm.Chunk{
			{Kind: llm.ChunkToolCallStart, ToolCallID: "call-1", ToolName: "first"},
			{Kind: llm.ChunkToolCallStart, ToolCallID: "call-2", ToolName: "second"},
		},
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "call-1", Name: "first", Arguments: json.RawMessage(`{}`)},
				llm.ToolCallBlock{ID: "call-2", Name: "second", Arguments: json.RawMessage(`{}`)},
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 10},
	}

	smallCap := llm.Capability{
		Provider: "replay", Model: "test-model",
		ContextWindow: 4096, MaxOutputTokens: 512,
		SupportsTools: true, SupportsStreaming: true,
	}
	var cp *countingProvider
	h := buildOn(t, smallCap, []replay.Turn{
		twoCallTurn,
		textTurn("second turn works"),
	}, func(c *Config) {
		c.MaxTokens = 512
		cp = &countingProvider{Provider: c.Provider}
		c.Provider = cp
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var secondRan atomic.Int32
	// Large output pushes history toward the small context window so a phantom
	// step 2 would otherwise trigger compaction or overflow. The PostExecute
	// output cap logs it head-cut; a phantom step is still caught by the
	// Provider.Stream count and the step/start and step/end counts below.
	largeOutput := strings.Repeat("x", 16000)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "first", Description: "first"},
		Handler: func(context.Context, tools.Call) tools.Result {
			cancel()
			return tools.Result{Text: largeOutput}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "second", Description: "second"},
		Handler: func(context.Context, tools.Call) tools.Result {
			secondRan.Add(1)
			return tools.Result{Text: "should not run"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if secondRan.Load() != 0 {
		t.Fatalf("second tool ran %d times after cancel, want 0", secondRan.Load())
	}
	if out.ToolCalls != 1 {
		t.Fatalf("out.ToolCalls = %d, want 1", out.ToolCalls)
	}
	if got := cp.streams.Load(); got != 1 {
		t.Fatalf("Provider.Stream calls = %d, want 1", got)
	}

	var stepStarts, stepEnds, compacted, overflows, toolCalls, toolResults int
	var gotReal, gotUnwound bool
	for _, ev := range h.log.Events() {
		switch ev.Type {
		case session.StepStart:
			stepStarts++
		case session.StepEnd:
			stepEnds++
		case session.ToolResultCompacted:
			compacted++
		case session.ContextOverflow:
			overflows++
		case session.ToolCall:
			toolCalls++
		case session.ToolResult:
			toolResults++
			var d session.ToolResultData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatalf("decode tool result: %v", err)
			}
			// The first call's own output, as the PostExecute output cap
			// (PR #115) left it: 16000 bytes is over the cap on this window,
			// so it is logged head-cut with the omission notice.
			if d.ToolCallID == "call-1" && !d.IsError && strings.HasPrefix(d.Text, largeOutput[:64]) &&
				(d.Text == largeOutput || strings.Contains(d.Text, "output truncated")) {
				gotReal = true
			}
			if d.ToolCallID == "call-2" && d.Text == unwoundCallText && d.IsError {
				gotUnwound = true
			}
		}
	}
	if stepStarts != 1 || stepEnds != 1 {
		t.Fatalf("step start/end = %d/%d, want 1/1", stepStarts, stepEnds)
	}
	if compacted != 0 || overflows != 0 {
		t.Fatalf("compacted=%d overflows=%d, want 0/0", compacted, overflows)
	}
	if toolCalls != 1 || toolResults != 2 {
		t.Fatalf("toolCalls=%d toolResults=%d, want 1/2", toolCalls, toolResults)
	}
	if !gotReal || !gotUnwound {
		t.Fatalf("tool results gotReal=%v gotUnwound=%v, want both true", gotReal, gotUnwound)
	}
	requireBalanced(t, h.log)

	// A subsequent turn on the same log must succeed and stay balanced.
	if _, err := h.loop.Run(context.Background(), userMsg("next turn")); err != nil {
		t.Fatalf("subsequent Run failed: %v", err)
	}
	requireBalanced(t, h.log)
}

func TestCancelOnFinalBudgetedStepReturnsCanceledInsteadOfTruncatedBySteps(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := build(t, []replay.Turn{
		toolTurn("call-1", "write", `{"path":"a.go"}`),
		textTurn("never reached"),
	}, func(c *Config) {
		c.MaxSteps = 1
		c.EndOfTurnCheck = true
	})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "write", Description: "write"},
		Handler: func(context.Context, tools.Call) tools.Result {
			cancel()
			return tools.Result{Text: "wrote", Wrote: []string{"a.go"}}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if out.TruncatedBySteps {
		t.Fatal("out.TruncatedBySteps = true, want false on cancellation")
	}
	if !out.Mutated || out.Sensor != SensorDegraded {
		t.Fatalf("mutated=%v sensor=%q, want mutated=true sensor=%q", out.Mutated, out.Sensor, SensorDegraded)
	}
	requireBalanced(t, h.log)
}

func TestCancelDuringCloseOrBounceAndPreStepReturnsCanceled(t *testing.T) {
	t.Run("closeOrBounce", func(t *testing.T) {
		h := build(t, []replay.Turn{textTurn("done"), textTurn("bounce")}, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
			cancel()
			e.Inject = "please continue"
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		out, err := h.loop.Run(ctx, userMsg("go"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v, want context.Canceled", err)
		}
		if out.Steps != 1 || out.Bounces != 0 {
			t.Fatalf("steps=%d bounces=%d, want 1/0", out.Steps, out.Bounces)
		}
		for _, ev := range h.log.Events() {
			if ev.Type == session.ToolResultCompacted {
				t.Fatal("unexpected ToolResultCompacted event on cancelled turn")
			}
		}
		requireBalanced(t, h.log)
	})

	t.Run("PreStep listener cancels context", func(t *testing.T) {
		h := build(t, []replay.Turn{textTurn("never reached")}, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if _, err := bus.OnWaterfall(h.bus, func(e PreStep, next bus.Next[PreStep]) PreStep {
			cancel()
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}

		_, err := h.loop.Run(ctx, userMsg("go"))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v, want context.Canceled", err)
		}
		ts, te, ss, se := boundaryCounts(h.log)
		if ts != 1 || te != 1 || ss != 0 || se != 0 {
			t.Fatalf("boundaries turn=%d/%d step=%d/%d, want 1/1 and 0/0", ts, te, ss, se)
		}
		for _, ev := range h.log.Events() {
			if ev.Type == session.ToolResultCompacted {
				t.Fatal("unexpected ToolResultCompacted event on cancelled PreStep")
			}
		}
		requireBalanced(t, h.log)
	})

	t.Run("PreStep compaction listener skips compact on cancelled context", func(t *testing.T) {
		smallCap := llm.Capability{
			Provider: "replay", Model: "test-model",
			ContextWindow: 4096, MaxOutputTokens: 512,
			SupportsTools: true, SupportsStreaming: true,
		}
		h := buildOn(t, smallCap, []replay.Turn{textTurn("never")}, func(c *Config) {
			c.MaxTokens = 512
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		pre, err := bus.Waterfall(h.bus, PreStep{
			Ctx:      ctx,
			Turn:     1,
			Step:     1,
			Messages: history(20, 40),
		})
		if err != nil {
			t.Fatalf("waterfall: %v", err)
		}
		if !errors.Is(pre.Reject, context.Canceled) {
			t.Fatalf("pre.Reject = %v, want context.Canceled", pre.Reject)
		}
		for _, ev := range h.log.Events() {
			if ev.Type == session.ToolResultCompacted || ev.Type == session.ContextOverflow {
				t.Fatalf("unexpected %s event on cancelled PreStep", ev.Type)
			}
		}
	})
}

func TestCancelDuringBatchSkipsUnstartedSlotsAndOnShown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Six calls exceed batchConcurrency (4) so at least two slots wait on sem
	// or have not been spawned yet when the first slot cancels ctx.
	h := build(t, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[
			{"tool":"canceler"},
			{"tool":"probe","args":{"n":1}},
			{"tool":"probe","args":{"n":2}},
			{"tool":"probe","args":{"n":3}},
			{"tool":"probe","args":{"n":4}},
			{"tool":"probe","args":{"n":5}}
		]}`),
		textTurn("never reached"),
	}, nil)
	withBatch(t, h)

	var onShownCalled atomic.Int32
	registerBatchable(t, h, "canceler", func(context.Context, tools.Call) tools.Result {
		cancel()
		return tools.Result{
			Text:    "cancelled",
			OnShown: func() { onShownCalled.Add(1) },
		}
	})
	var probeRan atomic.Int32
	registerBatchable(t, h, "probe", func(c context.Context, _ tools.Call) tools.Result {
		probeRan.Add(1)
		return tools.Result{
			Text:    "ok",
			OnShown: func() { onShownCalled.Add(1) },
		}
	})

	out, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if onShownCalled.Load() != 0 {
		t.Fatalf("OnShown called %d times on cancelled batch, want 0", onShownCalled.Load())
	}
	// out.ToolCalls counts the outer batch call (1) plus only inner slots that ran.
	wantToolCalls := 1 + 1 + int(probeRan.Load())
	if out.ToolCalls != wantToolCalls {
		t.Fatalf("out.ToolCalls = %d, want %d (1 batch + 1 canceler + %d probes that ran)",
			out.ToolCalls, wantToolCalls, probeRan.Load())
	}
	requireBalanced(t, h.log)
}

func TestCancelDuringFirstToolNearCompactionThreshold(t *testing.T) {
	twoCalls := replay.Turn{
		Chunks: []llm.Chunk{
			{Kind: llm.ChunkToolCallStart, ToolCallID: "call-1", ToolName: "first"},
			{Kind: llm.ChunkToolCallStart, ToolCallID: "call-2", ToolName: "second"},
		},
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "call-1", Name: "first", Arguments: json.RawMessage(`{}`)},
				llm.ToolCallBlock{ID: "call-2", Name: "second", Arguments: json.RawMessage(`{}`)},
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
	}
	h := overflowLoop(t, 200, []replay.Turn{twoCalls, textTurn("done")})
	// Seed prior history under the compaction threshold on step 1, so step 1
	// does not compact, while adding first's large result would cross the
	// threshold if the loop entered step 2.
	logHistory(t, h, overflowMessages(10000, false))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	secondCalls := 0
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "first"},
		Handler: func(context.Context, tools.Call) tools.Result {
			cancel()
			return tools.Result{Text: strings.Repeat("partial output line\n", 600)}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "second"},
		Handler: func(context.Context, tools.Call) tools.Result {
			secondCalls++
			return tools.Result{Text: "should not run"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	cp := &countingProvider{Provider: h.loop.cfg.Provider}
	h.loop.cfg.Provider = cp

	_, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if secondCalls != 0 {
		t.Fatalf("second tool ran %d times after cancel, want 0", secondCalls)
	}
	if got := cp.streams.Load(); got != 1 {
		t.Fatalf("Provider.Stream calls = %d, want 1", got)
	}
	if got := countEvents(h, session.StepStart); got != 1 {
		t.Fatalf("StepStart events = %d, want 1", got)
	}
	if got := countEvents(h, session.ToolResultCompacted); got != 0 {
		t.Fatalf("ToolResultCompacted events = %d, want 0", got)
	}
	requireBalanced(t, h.log)
	results := requireEveryCallAnsweredOnce(t, h.log, 3)
	if !results["call-2"].IsError || answerText(results["call-2"]) != unwoundCallText {
		t.Fatalf("call-2 result = %+v, want unwoundCallText error", results["call-2"])
	}
}

func TestCancelDuringToolOnFinalBudgetedStep(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := build(t, []replay.Turn{
		toolTurn("call-1", "work", `{}`),
		textTurn("done"),
	}, func(c *Config) {
		c.MaxSteps = 1
	})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "work"},
		Handler: func(context.Context, tools.Call) tools.Result {
			cancel()
			return tools.Result{Text: "partial"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
	if out.TruncatedBySteps {
		t.Fatal("TruncatedBySteps = true, want false on cancelled final step")
	}
	requireBalanced(t, h.log)
}
