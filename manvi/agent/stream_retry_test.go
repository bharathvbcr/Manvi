package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// scriptedAttempt describes one provider.Stream invocation in tests.
type scriptedAttempt struct {
	chunks       []llm.Chunk
	streamErr    error
	partialUsage llm.Usage
	hasPartial   bool
	response     llm.Response
}

type scriptedStreamProvider struct {
	mu                    sync.Mutex
	name                  string
	midConversationSystem bool
	attempts              []scriptedAttempt
	calls                 int
	requests              []llm.Request
}

func (p *scriptedStreamProvider) Name() string {
	if p.name != "" {
		return p.name
	}
	return "scripted"
}

func (p *scriptedStreamProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:              p.Name(),
		Model:                 model,
		ContextWindow:         32768,
		MaxOutputTokens:       4096,
		SupportsTools:         true,
		SupportsStreaming:     true,
		MidConversationSystem: p.midConversationSystem,
	}, true
}

func (p *scriptedStreamProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	idx := p.calls
	p.calls++
	if idx >= len(p.attempts) {
		return nil, errors.New("scripted provider ran out of attempts")
	}
	a := p.attempts[idx]
	return &scriptedStream{attempt: a}, nil
}

func (p *scriptedStreamProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type scriptedStream struct {
	attempt scriptedAttempt
	pos     int
}

func (s *scriptedStream) Next() (llm.Chunk, error) {
	if s.pos < len(s.attempt.chunks) {
		c := s.attempt.chunks[s.pos]
		s.pos++
		return c, nil
	}
	if s.attempt.streamErr != nil {
		return llm.Chunk{}, s.attempt.streamErr
	}
	return llm.Chunk{}, io.EOF
}

func (s *scriptedStream) Response() (llm.Response, error) {
	if s.attempt.streamErr != nil {
		return llm.Response{}, s.attempt.streamErr
	}
	return s.attempt.response, nil
}

func (s *scriptedStream) UsageSoFar() (llm.Usage, bool) {
	return s.attempt.partialUsage, s.attempt.hasPartial
}

func (s *scriptedStream) Close() error { return nil }

func newScriptedLoop(t *testing.T, prov *scriptedStreamProvider, mutate func(*Config)) (*Loop, *session.Log, *tools.Registry) {
	t.Helper()
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Provider:     prov,
		Registry:     models,
		Model:        "m",
		SystemPrompt: "sys",
		MaxSteps:     20,
		Price: func(u llm.Usage) (int64, error) {
			return int64(u.InputTokens*10 + u.OutputTokens*30), nil
		},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	loop, err := NewLoop(cfg, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	loop.streamRetrySleep = func(ctx context.Context, _ time.Duration) error {
		return ctx.Err()
	}
	loop.streamRetryRand = func() float64 { return 0.5 }
	return loop, log, reg
}

func registerSimpleReadTool(t *testing.T, reg *tools.Registry) {
	t.Helper()
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "read",
			Description: "read a file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "file contents"}
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func assertBalancedBoundaries(t *testing.T, events []session.Event) {
	t.Helper()
	turnOpen, stepOpen := 0, 0
	for _, e := range events {
		switch e.Type {
		case session.TurnStart:
			turnOpen++
		case session.TurnEnd:
			turnOpen--
		case session.StepStart:
			stepOpen++
		case session.StepEnd:
			stepOpen--
		}
		if turnOpen < 0 || stepOpen < 0 {
			t.Fatalf("unbalanced boundaries at seq %d (%s): turnOpen=%d stepOpen=%d", e.Seq, e.Type, turnOpen, stepOpen)
		}
	}
	if turnOpen != 0 || stepOpen != 0 {
		t.Fatalf("dangling boundaries at end of log: turnOpen=%d stepOpen=%d", turnOpen, stepOpen)
	}
}

func TestStreamRetryRecoversFromTruncatedStream(t *testing.T) {
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			// Step 1: tool call succeeds.
			{
				response: llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{}`)},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
				},
			},
			// Step 2 attempt 1: streams partial text then drops with TruncatedStream.
			{
				chunks: []llm.Chunk{
					{Kind: llm.ChunkText, Text: "partial discarded "},
					{Kind: llm.ChunkText, Text: "fragment"},
				},
				streamErr:    transport.TruncatedStream("local", "[DONE]"),
				partialUsage: llm.Usage{InputTokens: 120, OutputTokens: 15},
				hasPartial:   true,
			},
			// Step 2 attempt 2: retries cleanly and succeeds.
			{
				chunks: []llm.Chunk{
					{Kind: llm.ChunkText, Text: "final clean answer"},
				},
				response: llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "final clean answer"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 40},
				},
			},
		},
	}

	loop, log, reg := newScriptedLoop(t, prov, nil)
	registerSimpleReadTool(t, reg)

	var projected []ui.Event
	log.Observe(func(e session.Event) {
		projected = append(projected, ui.Project(e)...)
	})

	out, err := loop.Run(context.Background(), userMsg("check the file"))
	if err != nil {
		t.Fatalf("expected recovery from TruncatedStream, got error: %v", err)
	}
	if out.Steps != 2 {
		t.Fatalf("Steps = %d, want 2", out.Steps)
	}
	if got := out.Final.Text(); got != "final clean answer" {
		t.Fatalf("Final = %q, want %q", got, "final clean answer")
	}
	if prov.callCount() != 3 {
		t.Fatalf("provider calls = %d, want 3", prov.callCount())
	}

	// Partial usage from the failed attempt is recorded once in turn totals.
	wantIn := 100 + 120 + 120
	wantOut := 10 + 15 + 40
	if out.Usage.InputTokens != wantIn || out.Usage.OutputTokens != wantOut {
		t.Fatalf("Usage = (%d in, %d out), want (%d in, %d out)",
			out.Usage.InputTokens, out.Usage.OutputTokens, wantIn, wantOut)
	}
	wantCost := int64(wantIn*10 + wantOut*30)
	if out.CostNanoUSD != wantCost {
		t.Fatalf("CostNanoUSD = %d, want %d", out.CostNanoUSD, wantCost)
	}

	// StepEnd records sum to Outcome totals.
	var stepIn, stepOut int
	var stepCost int64
	var retryEvents []session.StreamRetryData
	for _, e := range log.Events() {
		switch e.Type {
		case session.StepEnd:
			var d session.StepEndData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			stepIn += d.Usage.InputTokens
			stepOut += d.Usage.OutputTokens
			stepCost += d.CostNanoUSD
		case session.StreamRetried:
			var d session.StreamRetryData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			retryEvents = append(retryEvents, d)
		}
	}
	if stepIn != wantIn || stepOut != wantOut || stepCost != wantCost {
		t.Fatalf("StepEnd sums = (%d in, %d out, %d cost), want (%d, %d, %d)",
			stepIn, stepOut, stepCost, wantIn, wantOut, wantCost)
	}
	if len(retryEvents) != 1 {
		t.Fatalf("StreamRetried events = %d, want 1", len(retryEvents))
	}
	if retryEvents[0].Step != 2 || retryEvents[0].Attempt != 1 || retryEvents[0].Of != DefaultMaxStreamRetriesPerStep ||
		retryEvents[0].TurnAttempt != 1 || retryEvents[0].TurnOf != DefaultMaxStreamRetriesPerTurn {
		t.Fatalf("unexpected StreamRetryData: %+v", retryEvents[0])
	}

	// Live UI received partial chunks, a retry notice, and the replacement chunks in order.
	sawPartial, sawNotice, sawFinal := false, false, false
	for _, ev := range projected {
		if ev.Kind == ui.KindText && strings.Contains(ev.Text, "partial discarded") {
			sawPartial = true
		}
		if ev.Kind == ui.KindNotice && strings.Contains(ev.Text, "discarded partial output") {
			if !sawPartial {
				t.Error("retry notice arrived before partial chunk")
			}
			sawNotice = true
		}
		if ev.Kind == ui.KindText && ev.Text == "final clean answer" {
			if !sawNotice {
				t.Error("replacement text arrived before retry notice")
			}
			sawFinal = true
		}
	}
	if !sawPartial || !sawNotice || !sawFinal {
		t.Fatalf("live UI sequence incomplete: partial=%v notice=%v final=%v", sawPartial, sawNotice, sawFinal)
	}

	// DeriveMessages produces clean alternating history with no partial fragments.
	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("DeriveMessages len = %d, want 4", len(msgs))
	}
	wantRoles := []llm.Role{llm.RoleUser, llm.RoleAssistant, llm.RoleUser, llm.RoleAssistant}
	for i, wantRole := range wantRoles {
		if msgs[i].Role != wantRole {
			t.Errorf("msgs[%d].Role = %q, want %q", i, msgs[i].Role, wantRole)
		}
		if strings.Contains(msgs[i].Text(), "partial discarded") {
			t.Errorf("msgs[%d] leaked partial stream fragment: %q", i, msgs[i].Text())
		}
	}
	if msgs[3].Text() != "final clean answer" {
		t.Errorf("msgs[3].Text() = %q, want %q", msgs[3].Text(), "final clean answer")
	}
	assertBalancedBoundaries(t, log.Events())
}

func TestStreamRetryRecoversFromErrStalled(t *testing.T) {
	for _, tc := range []struct {
		name             string
		beforeFirstToken bool
		wantSubstring    string
	}{
		{"inter-token stall", false, "between tokens"},
		{"before first token stall", true, "before first token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &scriptedStreamProvider{
				attempts: []scriptedAttempt{
					{
						chunks:       []llm.Chunk{{Kind: llm.ChunkText, Text: "stalled..."}},
						streamErr:    &transport.ErrStalled{Idle: 2 * time.Minute, BeforeFirstToken: tc.beforeFirstToken},
						partialUsage: llm.Usage{InputTokens: 80, OutputTokens: 5},
						hasPartial:   true,
					},
					{
						chunks: []llm.Chunk{{Kind: llm.ChunkText, Text: "recovered after stall"}},
						response: llm.Response{
							Message: llm.Message{
								Role:    llm.RoleAssistant,
								Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered after stall"}},
							},
							StopReason: llm.StopEndTurn,
							Usage:      llm.Usage{InputTokens: 80, OutputTokens: 20},
						},
					},
				},
			}
			loop, log, _ := newScriptedLoop(t, prov, nil)
			out, err := loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Fatalf("expected recovery from ErrStalled, got: %v", err)
			}
			if out.Final.Text() != "recovered after stall" {
				t.Fatalf("Final = %q", out.Final.Text())
			}
			if out.Usage.InputTokens != 160 || out.Usage.OutputTokens != 25 {
				t.Fatalf("Usage = %+v, want 160 in / 25 out", out.Usage)
			}
			found := false
			for _, e := range log.Events() {
				if e.Type == session.StreamRetried {
					var d session.StreamRetryData
					if err := json.Unmarshal(e.Data, &d); err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(d.Reason, tc.wantSubstring) {
						t.Errorf("Reason = %q, want substring %q", d.Reason, tc.wantSubstring)
					}
					found = true
				}
			}
			if !found {
				t.Fatal("expected session.StreamRetried event")
			}
			assertBalancedBoundaries(t, log.Events())
		})
	}
}

func TestStreamRetryPerStepBudgetExhaustion(t *testing.T) {
	lastErr := transport.TruncatedStream("local", "third drop")
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			{
				streamErr:    transport.TruncatedStream("local", "first drop"),
				partialUsage: llm.Usage{InputTokens: 50, OutputTokens: 4},
				hasPartial:   true,
			},
			{
				streamErr:    transport.TruncatedStream("local", "second drop"),
				partialUsage: llm.Usage{InputTokens: 50, OutputTokens: 6},
				hasPartial:   true,
			},
			{
				streamErr:    lastErr,
				partialUsage: llm.Usage{InputTokens: 50, OutputTokens: 8},
				hasPartial:   true,
			},
		},
	}
	loop, log, _ := newScriptedLoop(t, prov, func(c *Config) {
		c.MaxStreamRetriesPerStep = 2
		c.MaxStreamRetriesPerTurn = 5
	})

	out, err := loop.Run(context.Background(), userMsg("go"))
	if !errors.Is(err, lastErr) {
		t.Fatalf("err = %v, want %v", err, lastErr)
	}
	if prov.callCount() != 3 {
		t.Fatalf("provider calls = %d, want 3 (1 initial + 2 retries)", prov.callCount())
	}
	if out.Usage.InputTokens != 150 || out.Usage.OutputTokens != 18 {
		t.Fatalf("Usage = (%d in, %d out), want (150, 18)", out.Usage.InputTokens, out.Usage.OutputTokens)
	}
	var retried int
	for _, e := range log.Events() {
		if e.Type == session.StreamRetried {
			retried++
		}
	}
	if retried != 2 {
		t.Fatalf("StreamRetried events = %d, want 2", retried)
	}
	assertBalancedBoundaries(t, log.Events())
}

func TestStreamRetryPerTurnBudgetExhaustion(t *testing.T) {
	terminalErr := &transport.ErrStalled{Idle: 2 * time.Minute}
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			// Step 1 attempt 1: fails, uses turn retry 1 of 2.
			{
				streamErr:    transport.TruncatedStream("local", "[DONE]"),
				partialUsage: llm.Usage{InputTokens: 40, OutputTokens: 2},
				hasPartial:   true,
			},
			// Step 1 attempt 2: succeeds with tool call.
			{
				response: llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{}`)},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 40, OutputTokens: 10},
				},
			},
			// Step 2 attempt 1: fails, uses turn retry 2 of 2.
			{
				streamErr:    &transport.ErrStalled{Idle: 2 * time.Minute},
				partialUsage: llm.Usage{InputTokens: 60, OutputTokens: 3},
				hasPartial:   true,
			},
			// Step 2 attempt 2: fails; per-step cap still has 1 left, but per-turn cap (2) is exhausted!
			{
				streamErr:    terminalErr,
				partialUsage: llm.Usage{InputTokens: 60, OutputTokens: 5},
				hasPartial:   true,
			},
		},
	}
	loop, log, reg := newScriptedLoop(t, prov, func(c *Config) {
		c.MaxStreamRetriesPerStep = 2
		c.MaxStreamRetriesPerTurn = 2
	})
	registerSimpleReadTool(t, reg)

	out, err := loop.Run(context.Background(), userMsg("go"))
	if !errors.Is(err, terminalErr) {
		t.Fatalf("err = %v, want %v", err, terminalErr)
	}
	if prov.callCount() != 4 {
		t.Fatalf("provider calls = %d, want 4", prov.callCount())
	}
	if out.Usage.InputTokens != 200 || out.Usage.OutputTokens != 20 {
		t.Fatalf("Usage = (%d in, %d out), want (200, 20)", out.Usage.InputTokens, out.Usage.OutputTokens)
	}
	assertBalancedBoundaries(t, log.Events())
}

func TestStreamRetryContextCancelDuringBackoff(t *testing.T) {
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			{
				streamErr:    transport.TruncatedStream("local", "[DONE]"),
				partialUsage: llm.Usage{InputTokens: 30, OutputTokens: 5},
				hasPartial:   true,
			},
			{
				response: llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "should not run"}}},
					StopReason: llm.StopEndTurn,
				},
			},
		},
	}
	loop, log, _ := newScriptedLoop(t, prov, func(c *Config) {
		c.StreamRetryBaseDelay = 5 * time.Second
		c.StreamRetryMaxDelay = 10 * time.Second
	})
	// Use the real timer-based backoff sleep to verify cancellation exits immediately.
	loop.streamRetrySleep = nil

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log.Observe(func(e session.Event) {
		if e.Type == session.StreamRetried {
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancel()
			}()
		}
	})

	start := time.Now()
	_, err := loop.Run(ctx, userMsg("go"))
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("backoff took %s after cancel, expected immediate exit", elapsed)
	}
	if prov.callCount() != 1 {
		t.Fatalf("provider calls = %d, want 1 (must not issue another call after cancel)", prov.callCount())
	}
	assertBalancedBoundaries(t, log.Events())
}

func TestStreamRetryNonRetryableErrorsPassThrough(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "non-retryable in-stream 400",
			err:  transport.StreamFailure("local", "bad request", 400, false),
		},
		{
			name: "pre-stream 503 not inStream",
			err:  &transport.Error{Provider: "local", Status: 503, Body: "overloaded"},
		},
		{
			name: "plain error",
			err:  errors.New("unexpected failure"),
		},
		{
			name: "context canceled",
			err:  context.Canceled,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prov := &scriptedStreamProvider{
				attempts: []scriptedAttempt{
					{streamErr: tc.err},
					{
						response: llm.Response{
							Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "unexpected retry"}}},
							StopReason: llm.StopEndTurn,
						},
					},
				},
			}
			loop, log, _ := newScriptedLoop(t, prov, nil)
			_, err := loop.Run(context.Background(), userMsg("go"))
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if prov.callCount() != 1 {
				t.Fatalf("provider calls = %d, want 1", prov.callCount())
			}
			for _, e := range log.Events() {
				if e.Type == session.StreamRetried {
					t.Fatalf("unexpected StreamRetried event for non-retryable error %q", tc.name)
				}
			}
			assertBalancedBoundaries(t, log.Events())
		})
	}
}

func TestStreamRetryBudgetSeparateFromNullRetries(t *testing.T) {
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			// Exhaust stream retries on step 1? Use 1 stream retry, then null responses.
			{streamErr: transport.TruncatedStream("local", "[DONE]")},
			{streamErr: transport.TruncatedStream("local", "[DONE]")},
			// Now 3 null responses (full maxNullRetries budget) followed by a real answer.
			{response: llm.Response{Message: llm.Message{Role: llm.RoleAssistant}, StopReason: llm.StopEndTurn}},
			{response: llm.Response{Message: llm.Message{Role: llm.RoleAssistant}, StopReason: llm.StopEndTurn}},
			{response: llm.Response{Message: llm.Message{Role: llm.RoleAssistant}, StopReason: llm.StopEndTurn}},
			{
				response: llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "finally done"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 50, OutputTokens: 10},
				},
			},
		},
	}
	loop, _, _ := newScriptedLoop(t, prov, func(c *Config) {
		c.MaxStreamRetriesPerStep = 2
		c.MaxStreamRetriesPerTurn = 2
	})
	out, err := loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Final.Text() != "finally done" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "finally done")
	}
	if prov.callCount() != 6 {
		t.Fatalf("provider calls = %d, want 6", prov.callCount())
	}
}

func TestStreamRetryBackoffAndJitter(t *testing.T) {
	prov := &scriptedStreamProvider{}
	loop, _, _ := newScriptedLoop(t, prov, func(c *Config) {
		c.StreamRetryBaseDelay = 100 * time.Millisecond
		c.StreamRetryMaxDelay = 300 * time.Millisecond
		c.StreamRetryJitter = 0.2
	})

	// rand01 = 0.5 produces exact nominal exponential backoff (zero net jitter).
	loop.streamRetryRand = func() float64 { return 0.5 }
	if got := loop.streamRetryDelay(1); got != 100*time.Millisecond {
		t.Fatalf("attempt 1 delay = %s, want 100ms", got)
	}
	if got := loop.streamRetryDelay(2); got != 200*time.Millisecond {
		t.Fatalf("attempt 2 delay = %s, want 200ms", got)
	}
	if got := loop.streamRetryDelay(3); got != 300*time.Millisecond {
		t.Fatalf("attempt 3 delay = %s, want 300ms (capped)", got)
	}

	// rand01 = 0.0 -> lower bound (delay * 0.9), rand01 = 1.0 -> upper bound (delay * 1.1).
	loop.streamRetryRand = func() float64 { return 0.0 }
	if got := loop.streamRetryDelay(1); got != 90*time.Millisecond {
		t.Fatalf("attempt 1 low jitter = %s, want 90ms", got)
	}
	loop.streamRetryRand = func() float64 { return 1.0 }
	if got := loop.streamRetryDelay(1); got != 110*time.Millisecond {
		t.Fatalf("attempt 1 high jitter = %s, want 110ms", got)
	}
}

func TestStreamRetryPreservesWireNoticeOnRetry(t *testing.T) {
	prov := &scriptedStreamProvider{
		name:                  "anthropic",
		midConversationSystem: true,
		attempts: []scriptedAttempt{
			// Turn 1: establishes the frozen wire frame with "initial instructions".
			{
				response: llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 1 ok"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 50, OutputTokens: 10},
				},
			},
			// Turn 2 attempt 1: freezeRequest logs WireNotice for "updated instructions",
			// then the stream fails mid-response.
			{
				chunks:    []llm.Chunk{{Kind: llm.ChunkText, Text: "partial"}},
				streamErr: transport.TruncatedStream("anthropic", "[DONE]"),
			},
			// Turn 2 attempt 2: retried call must carry the exact same NoticeMessage.
			{
				chunks: []llm.Chunk{{Kind: llm.ChunkText, Text: "turn 2 ok"}},
				response: llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 2 ok"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 70, OutputTokens: 15},
				},
			},
		},
	}

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	registerSimpleReadTool(t, reg)
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatal(err)
	}

	runTurn := func(sysPrompt, prompt string) {
		t.Helper()
		loop, err := NewLoop(Config{
			Provider:        prov,
			Registry:        models,
			Model:           "claude-sonnet-4-6",
			SystemPrompt:    sysPrompt,
			MaxSteps:        5,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}
		loop.streamRetrySleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		loop.streamRetryRand = func() float64 { return 0.5 }
		if _, err := loop.Run(context.Background(), userMsg(prompt)); err != nil {
			t.Fatalf("turn %q failed: %v", prompt, err)
		}
	}

	runTurn("initial instructions", "first")
	runTurn("updated instructions", "second")

	if prov.callCount() != 3 {
		t.Fatalf("provider calls = %d, want 3", prov.callCount())
	}

	attempt1 := prov.requests[1]
	attempt2 := prov.requests[2]

	// Locate the WireNotice event logged during turn 2.
	var notices []session.NoticeData
	for _, ev := range log.Events() {
		if ev.Type == session.WireNotice {
			var d session.NoticeData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			notices = append(notices, d)
		}
	}
	if len(notices) != 1 {
		t.Fatalf("WireNotice count = %d, want 1", len(notices))
	}
	wantNotice := session.NoticeMessage(notices[0])

	if len(attempt1.Messages) == 0 || attempt1.Messages[len(attempt1.Messages)-1].Role != llm.RoleSystem {
		t.Fatalf("attempt 1 missing trailing NoticeMessage: %+v", attempt1.Messages)
	}
	if got := attempt1.Messages[len(attempt1.Messages)-1].Text(); got != wantNotice.Text() {
		t.Fatalf("attempt 1 notice = %q, want %q", got, wantNotice.Text())
	}
	if len(attempt2.Messages) != len(attempt1.Messages) {
		t.Fatalf("attempt 2 message count = %d, want %d (same as attempt 1)", len(attempt2.Messages), len(attempt1.Messages))
	}
	last2 := attempt2.Messages[len(attempt2.Messages)-1]
	if last2.Role != llm.RoleSystem || last2.Text() != wantNotice.Text() {
		t.Fatalf("attempt 2 trailing message = (%s, %q), want (%s, %q)",
			last2.Role, last2.Text(), wantNotice.Role, wantNotice.Text())
	}
}

func TestStreamRetryLLMRequestListenerRunsOnceAndReRunsOnOverflow(t *testing.T) {
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			// Attempt 1: mid-stream retryable error (should NOT re-run LLMRequest listener).
			{
				chunks:    []llm.Chunk{{Kind: llm.ChunkText, Text: "dropped"}},
				streamErr: transport.TruncatedStream("scripted", "[DONE]"),
			},
			// Attempt 2: server context-length overflow (triggers recoverFromOverflow,
			// which SHOULD re-assemble and re-run LLMRequest listener).
			{
				streamErr: transport.StreamFailure("scripted", "scripted: stream error (context_length_exceeded): maximum context length is 4096 tokens", 0, false),
			},
			// Attempt 3: succeeds after overflow compaction.
			{
				chunks: []llm.Chunk{{Kind: llm.ChunkText, Text: "recovered"}},
				response: llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 400, OutputTokens: 20},
				},
			},
		},
	}

	b := bus.New()
	log := session.NewLog()
	seedOversizedHistory(t, log, 6)
	reg := tools.NewRegistry(b)
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatal(err)
	}

	listenerCalls := 0
	if _, err := bus.OnWaterfall(b, func(ev LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
		listenerCalls++
		return next(ev)
	}); err != nil {
		t.Fatal(err)
	}

	loop, err := NewLoop(Config{
		Provider:     prov,
		Registry:     models,
		Model:        "m",
		SystemPrompt: "sys",
		MaxSteps:     5,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	loop.streamRetrySleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	loop.streamRetryRand = func() float64 { return 0.5 }

	out, err := loop.Run(context.Background(), userMsg("continue"))
	if err != nil {
		t.Fatalf("expected recovery after retry + overflow, got: %v", err)
	}
	if out.Final.Text() != "recovered" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "recovered")
	}
	if prov.callCount() != 3 {
		t.Fatalf("provider calls = %d, want 3", prov.callCount())
	}
	// Listener runs once for initial assembly (reused on attempt 2 after stream retry),
	// and a second time after overflow compaction before attempt 3.
	if listenerCalls != 2 {
		t.Fatalf("LLMRequest listener calls = %d, want 2 (once before retry, once after overflow compaction)", listenerCalls)
	}
}

func TestStreamRetryKeepsFailedChunksInLogAndOutOfSettledView(t *testing.T) {
	prov := &scriptedStreamProvider{
		attempts: []scriptedAttempt{
			{
				chunks: []llm.Chunk{
					{Kind: llm.ChunkText, Text: "discarded partial 1"},
					{Kind: llm.ChunkReasoning, Text: "discarded thought"},
				},
				streamErr: transport.TruncatedStream("local", "[DONE]"),
			},
			{
				chunks: []llm.Chunk{
					{Kind: llm.ChunkText, Text: "clean final reply"},
				},
				response: llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "clean final reply"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 50, OutputTokens: 12},
				},
			},
		},
	}

	loop, log, _ := newScriptedLoop(t, prov, nil)

	var liveChunks []string
	log.Observe(func(e session.Event) {
		for _, ev := range ui.Project(e) {
			if ev.Kind == ui.KindText || ev.Kind == ui.KindReasoning || ev.Kind == ui.KindNotice {
				liveChunks = append(liveChunks, string(ev.Kind)+":"+ev.Text)
			}
		}
	})

	out, err := loop.Run(context.Background(), userMsg("hello"))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Final.Text() != "clean final reply" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "clean final reply")
	}

	// Live observers still received discarded partial chunks before the retry notice.
	if len(liveChunks) < 4 || !strings.Contains(liveChunks[0], "discarded partial 1") {
		t.Fatalf("expected live observers to see partial chunks before retry, got %v", liveChunks)
	}

	chunkTexts := func(events []session.Event) (texts []string, sawRetried bool) {
		for _, e := range events {
			if e.Type == session.StreamRetried {
				sawRetried = true
			}
			if e.Type == session.AssistantChunk {
				var c llm.Chunk
				if err := json.Unmarshal(e.Data, &c); err != nil {
					t.Fatal(err)
				}
				texts = append(texts, c.Text)
			}
		}
		return texts, sawRetried
	}

	// The log is append-only: the failed attempt's chunks stay in it.
	logged, sawRetried := chunkTexts(log.Events())
	if !sawRetried {
		t.Fatal("expected session.StreamRetried in log.Events()")
	}
	if len(logged) != 3 || logged[0] != "discarded partial 1" || logged[2] != "clean final reply" {
		t.Fatalf("logged AssistantChunk texts = %v, want both failed-attempt chunks then the replacement", logged)
	}

	// The settled view drops them and keeps the retry and the replacement.
	settled, sawRetried := chunkTexts(session.WithoutSupersededChunks(log.Events()))
	if !sawRetried {
		t.Fatal("settled view dropped session.StreamRetried")
	}
	if len(settled) != 1 || settled[0] != "clean final reply" {
		t.Fatalf("settled AssistantChunk texts = %v, want [clean final reply]", settled)
	}
	for _, text := range settled {
		if strings.Contains(text, "discarded") {
			t.Fatalf("settled view leaked discarded partial chunk: %q", text)
		}
	}
}

func newRealAdapterLoop(t *testing.T, prov llm.Provider, model string) (*Loop, *session.Log) {
	t.Helper()
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatal(err)
	}
	loop, err := NewLoop(Config{
		Provider:             prov,
		Registry:             models,
		Model:                model,
		SystemPrompt:         "sys",
		MaxSteps:             10,
		StreamRetryBaseDelay: time.Millisecond,
		StreamRetryMaxDelay:  time.Millisecond,
		StreamRetryJitter:    0,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	loop.streamRetrySleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	loop.streamRetryRand = func() float64 { return 0.5 }
	return loop, log
}

func countStreamRetried(log *session.Log) int {
	n := 0
	for _, e := range log.Events() {
		if e.Type == session.StreamRetried {
			n++
		}
	}
	return n
}

func TestAgentLoopRetriesRealProviderMidStreamFailures(t *testing.T) {
	t.Run("anthropic mid-stream overloaded_error", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if attempts.Add(1) == 1 {
				_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":12}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`)
				return
			}
			_, _ = io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":12}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"recovered anthropic"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}

event: message_stop
data: {"type":"message_stop"}

`)
		}))
		t.Cleanup(srv.Close)

		prov := anthropic.New(srv.URL, adaptertest.Secret("sk-ant-test"))
		loop, log := newRealAdapterLoop(t, prov, "claude-opus-5-5")
		out, err := loop.Run(context.Background(), userMsg("hi"))
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if out.Final.Text() != "recovered anthropic" {
			t.Fatalf("Final = %q, want %q", out.Final.Text(), "recovered anthropic")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if got := countStreamRetried(log); got != 1 {
			t.Fatalf("StreamRetried events = %d, want 1", got)
		}
	})

	t.Run("gemini mid-stream transient error frame", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if attempts.Add(1) == 1 {
				_, _ = io.WriteString(w, `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"partial"}]}}

event: error
data: {"event_type":"error","error":{"message":"gemini-3.7-flash is currently experiencing high demand","code":"invalid_request"}}

`)
				return
			}
			_, _ = io.WriteString(w, `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"recovered gemini"}]}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":10,"total_output_tokens":4}}}

event: done
data: [DONE]

`)
		}))
		t.Cleanup(srv.Close)

		prov := gemini.New(srv.URL, adaptertest.Secret("gem-key"))
		loop, log := newRealAdapterLoop(t, prov, "gemini-3.7-flash")
		out, err := loop.Run(context.Background(), userMsg("hi"))
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if out.Final.Text() != "recovered gemini" {
			t.Fatalf("Final = %q, want %q", out.Final.Text(), "recovered gemini")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if got := countStreamRetried(log); got != 1 {
			t.Fatalf("StreamRetried events = %d, want 1", got)
		}
	})

	t.Run("openaicompat mid-stream abrupt connection drop", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if attempts.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("ResponseWriter does not implement http.Hijacker")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					return
				}
				// Send chunked HTTP/1.1 response with one SSE chunk and close
				// without the terminating 0-length chunk -> io.ErrUnexpectedEOF.
				chunkPayload := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"}}]}\n\n"
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
				_, _ = buf.WriteString("4c\r\n" + chunkPayload + "\r\n")
				_ = buf.Flush()
				_ = conn.Close()
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"recovered openai\"}}]}\n\n"+
				"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n"+
				"data: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)

		prov := &openAICompatTestProvider{
			Adapter: openaicompat.New(openaicompat.Options{
				Name:     "local",
				BaseURL:  srv.URL,
				Validate: func(llm.Request) error { return nil },
				Header:   func() (http.Header, error) { return http.Header{}, nil },
			}),
			cap: llm.Capability{
				Provider:          "local",
				Model:             "m",
				ContextWindow:     32768,
				MaxOutputTokens:   4096,
				SupportsStreaming: true,
			},
		}
		loop, log := newRealAdapterLoop(t, prov, "m")
		out, err := loop.Run(context.Background(), userMsg("hi"))
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if out.Final.Text() != "recovered openai" {
			t.Fatalf("Final = %q, want %q", out.Final.Text(), "recovered openai")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
		if got := countStreamRetried(log); got != 1 {
			t.Fatalf("StreamRetried events = %d, want 1", got)
		}
	})
}
