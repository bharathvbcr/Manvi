package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

type countingProvider struct {
	llm.Provider
	calls         int
	contextWindow int
}

func (p *countingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.calls++
	return p.Provider.Stream(ctx, req)
}

func (p *countingProvider) Capability(model string) (llm.Capability, bool) {
	if p.contextWindow > 0 {
		return llm.Capability{ContextWindow: p.contextWindow}, true
	}
	return p.Provider.Capability(model)
}

func countEventType(log *session.Log, typ session.Type) int {
	n := 0
	for _, e := range log.Events() {
		if e.Type == typ {
			n++
		}
	}
	return n
}

// A turn cancelled while a tool is running leaves the log balanced and usable:
// the next Run on the same log (the TUI's very next prompt) must succeed and
// stay balanced, whichever await point the cancel landed on. It must also stop
// before entering step 2 (no phantom step boundaries, PreStep/LLMRequest calls,
// compaction, or extra Provider.Stream calls).
func TestACancelDuringToolDispatchLeavesTheLogBalancedAndReusable(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "slow", `{}`),
		textTurn("second turn works"),
	}, func(c *Config) {
		c.MaxTokens = 1000
	})
	cp := &countingProvider{Provider: h.provider, contextWindow: 5000}
	h.loop.cfg.Provider = cp

	// Seed prior history just below the compaction threshold on step 1, with
	// an older tool result outside ProtectedTail so step 2 would compact it if
	// enterStep ran after cancellation.
	seedAssistant := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "seed-1", Name: "slow", Arguments: json.RawMessage(`{}`)},
		},
	}
	if _, err := h.log.Append(session.UserMessage, session.MessageData{Message: userMsg("seed")}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.log.Append(session.AssistantMessage, session.MessageData{Message: seedAssistant}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID: "seed-1",
		Text:       strings.Repeat("prior tool output line\n", 80),
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := h.log.Append(session.UserMessage, session.MessageData{Message: userMsg("ok")}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	preSteps := 0
	if _, err := bus.OnWaterfall(h.bus, func(e PreStep, next bus.Next[PreStep]) PreStep {
		preSteps++
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	llmRequests := 0
	if _, err := bus.OnWaterfall(h.bus, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
		llmRequests++
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "slow"},
		Handler: func(c context.Context, _ tools.Call) tools.Result {
			close(started)
			<-c.Done()
			return tools.Result{Text: strings.Repeat("interrupted output line\n", 400), IsError: true}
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

	ts, te, ss, se := boundaryCounts(h.log)
	if ts != 1 || te != 1 || ss != 1 || se != 1 {
		t.Fatalf("boundaries after cancel = turn %d/%d step %d/%d, want 1/1 and 1/1", ts, te, ss, se)
	}
	if preSteps != 1 {
		t.Fatalf("PreStep ran %d times, want 1", preSteps)
	}
	if llmRequests != 1 {
		t.Fatalf("LLMRequest ran %d times, want 1", llmRequests)
	}
	if cp.calls != 1 {
		t.Fatalf("Provider.Stream called %d times, want 1", cp.calls)
	}
	if compactions := countEventType(h.log, session.ToolResultCompacted); compactions != 0 {
		t.Fatalf("compaction events = %d, want 0 after cancellation", compactions)
	}
	if toolResults := countEventType(h.log, session.ToolResult); toolResults != 2 {
		t.Fatalf("ToolResult events = %d, want 2 (1 seeded + 1 interrupted call)", toolResults)
	}
	requireBalanced(t, h.log)

	// Restore default window so the follow-up turn runs cleanly.
	cp.contextWindow = 0
	if _, err := h.loop.Run(context.Background(), userMsg("again")); err != nil {
		t.Fatalf("the turn after a mid-dispatch cancel failed: %v", err)
	}
	requireBalanced(t, h.log)
}

func TestACancelOnFinalMaxStepReturnsCanceledWithoutTruncatedBySteps(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := build(t, []replay.Turn{
		toolTurn("call-1", "slow", `{}`),
		textTurn("never called"),
	}, func(c *Config) {
		c.MaxSteps = 1
	})
	cp := &countingProvider{Provider: h.provider}
	h.loop.cfg.Provider = cp
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "slow"},
		Handler: func(context.Context, tools.Call) tools.Result {
			cancel()
			return tools.Result{Text: "interrupted", IsError: true}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run must return context.Canceled, got %v", err)
	}
	if out.TruncatedBySteps {
		t.Fatal("TruncatedBySteps = true, want false when context is already canceled")
	}
	if cp.calls != 1 {
		t.Fatalf("Provider.Stream called %d times, want 1", cp.calls)
	}
	ts, te, ss, se := boundaryCounts(h.log)
	if ts != 1 || te != 1 || ss != 1 || se != 1 {
		t.Fatalf("boundaries = turn %d/%d step %d/%d, want 1/1 and 1/1", ts, te, ss, se)
	}
}

func TestAPreCanceledContextExitsBeforeOpeningAnyStep(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("never called")}, nil)
	cp := &countingProvider{Provider: h.provider}
	h.loop.cfg.Provider = cp

	preSteps := 0
	if _, err := bus.OnWaterfall(h.bus, func(e PreStep, next bus.Next[PreStep]) PreStep {
		preSteps++
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	llmRequests := 0
	if _, err := bus.OnWaterfall(h.bus, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
		llmRequests++
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := h.loop.Run(ctx, userMsg("go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run must return context.Canceled, got %v", err)
	}
	ts, te, ss, se := boundaryCounts(h.log)
	if ts != 1 || te != 1 || ss != 0 || se != 0 {
		t.Fatalf("boundaries = turn %d/%d step %d/%d, want 1/1 and 0/0", ts, te, ss, se)
	}
	if preSteps != 0 || llmRequests != 0 || cp.calls != 0 {
		t.Fatalf("preSteps=%d llmRequests=%d streamCalls=%d, want all 0", preSteps, llmRequests, cp.calls)
	}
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
