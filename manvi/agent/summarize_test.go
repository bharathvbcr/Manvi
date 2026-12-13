package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// scriptedSummaryProvider records incoming summary requests and returns
// scripted responses, errors, or delays.
type scriptedSummaryProvider struct {
	name     string
	cap      llm.Capability
	requests []llm.Request
	respond  func(ctx context.Context, req llm.Request, call int) (llm.Response, error)
}

func (p *scriptedSummaryProvider) Name() string { return p.name }

func (p *scriptedSummaryProvider) Capability(model string) (llm.Capability, bool) {
	c := p.cap
	if c.Model == "" {
		c.Model = model
	}
	if c.Provider == "" {
		c.Provider = p.name
	}
	return c, true
}

func (p *scriptedSummaryProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	call := len(p.requests)
	resp, err := p.respond(ctx, req, call)
	if err != nil {
		return nil, err
	}
	return &summaryTestStream{resp: resp}, nil
}

type summaryTestStream struct {
	resp llm.Response
	done bool
}

func (s *summaryTestStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, errors.New("unexpected Next after EOF")
	}
	s.done = true
	return llm.Chunk{}, io.EOF
}

func (s *summaryTestStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *summaryTestStream) Close() error                    { return nil }

// build40ExchangeLog seeds a session log with 40 completed exchanges (81
// messages: 1 user prompt + 40*(assistant tool call + compact tool result))
// whose prose and already-compacted tool results total ~11,900 tokens on a
// 16,384-token window (threshold = 10,240 with 4,096 reserved + 2,048 overhead).
func build40ExchangeLog(t *testing.T) (*session.Log, int) {
	t.Helper()
	log := session.NewLog()
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "Debug the distributed cache invalidation race across all 40 modules."}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// ~295 tokens per exchange × 40 exchanges ≈ 11,800–12,000 tokens.
	assistantProse := strings.Repeat("Investigated module dependency graph, lock ordering, and invalidation path for cache coherence. ", 11)
	shortResult := "ok: checked module lines 1-80, found stale invalidation token reference"

	for i := 1; i <= 40; i++ {
		callID := llm.CallID(fmt.Sprintf("call_%02d", i))
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: fmt.Sprintf("Exchange %02d: %s", i, assistantProse)},
					llm.ToolCallBlock{ID: callID, Name: "Read", Arguments: []byte(fmt.Sprintf(`{"path":"pkg/mod_%02d.go"}`, i))},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: callID,
			Text:       fmt.Sprintf("[%02d] %s", i, shortResult),
		}); err != nil {
			t.Fatal(err)
		}
	}

	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 81 {
		t.Fatalf("fixture messages = %d, want 81", len(msgs))
	}
	return log, CountRequestTokens("you are a coding assistant", nil, msgs)
}

// AC 1 & AC 4: A 40-exchange session (81 messages, >10,240 threshold on a 16k
// window) produces one durable HistorySummary event, reduces the projected
// request below budget.Target(), meters summary usage in Outcome.Usage, passes
// AssertInvariant, and replays identically via session.RestoreLog.
func TestRollingSummarizationOn40ExchangeSession(t *testing.T) {
	log, initialTokens := build40ExchangeLog(t)

	c := llm.Capability{
		Provider: "local", Model: "qwen-27b",
		ContextWindow: 16384, MaxOutputTokens: 4096,
		SupportsTools: true, SupportsStreaming: true,
	}
	budget := Budget{ContextWindow: 16384, ReservedOutput: 4096, Overhead: 2048}
	if budget.Threshold() != 10240 {
		t.Fatalf("budget.Threshold() = %d, want 10240", budget.Threshold())
	}
	if initialTokens <= budget.Threshold() {
		t.Fatalf("fixture tokens = %d <= threshold %d", initialTokens, budget.Threshold())
	}

	summaryProv := &scriptedSummaryProvider{
		name: "local-summary",
		cap: llm.Capability{
			Provider: "local-summary", Model: "qwen-3b",
			ContextWindow: 16384, MaxOutputTokens: 1024,
		},
		respond: func(_ context.Context, req llm.Request, _ int) (llm.Response, error) {
			if req.Model != "qwen-3b" {
				t.Errorf("summary request model = %q, want qwen-3b", req.Model)
			}
			if req.MaxTokens <= 0 || req.MaxTokens > 512 {
				t.Errorf("summary request MaxTokens = %d, want in (0, 512]", req.MaxTokens)
			}
			return llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{
						Text: "- Goal: debug distributed cache invalidation race.\n- Checked pkg/mod_01.go through pkg/mod_37.go.\n- Remaining: finish verifying tail modules and apply fix.",
					}},
				},
				Usage:      llm.Usage{InputTokens: 600, OutputTokens: 45},
				StopReason: llm.StopEndTurn,
			}, nil
		},
	}

	mainTurn := textTurn("Fixed the cache invalidation race.")
	mainTurn.Usage = llm.Usage{InputTokens: 1800, OutputTokens: 20}
	rec := &recordingProvider{
		Provider: replay.New(replay.Fixture{
			Provider:     "local",
			Capabilities: []llm.Capability{c},
			Turns:        []replay.Turn{mainTurn},
		}),
	}

	b := bus.New()
	reg := tools.NewRegistry(b)
	loop, err := NewLoop(Config{
		Provider:         rec,
		Model:            "qwen-27b",
		SummaryProvider:  summaryProv,
		SummaryModel:     "qwen-3b",
		SummaryMaxTokens: 512,
		SystemPrompt:     "you are a coding assistant",
		MaxSteps:         5,
		MaxTokens:        4096,
		AssertInvariant:  true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	// Start a new turn on top of the 40-exchange history.
	out, err := loop.Run(context.Background(), userMsg("Continue and apply the fix."))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.ContextOverflowed {
		t.Fatalf("Outcome.ContextOverflowed = true, want false after summarization")
	}
	if len(summaryProv.requests) != 1 {
		t.Fatalf("summary calls = %d, want 1", len(summaryProv.requests))
	}
	if len(rec.requests) != 1 {
		t.Fatalf("main provider calls = %d, want 1", len(rec.requests))
	}

	// Projected request sent to provider must be below budget.Target().
	sentReq := rec.requests[0]
	sentTokens := CountRequestTokens(sentReq.System, sentReq.Tools, sentReq.Messages)
	if sentTokens >= budget.Target() {
		t.Fatalf("sent request tokens = %d, want < budget.Target() (%d)", sentTokens, budget.Target())
	}

	// Verify exactly one durable HistorySummary event with prompt and usage.
	var summaries []session.HistorySummaryData
	for _, ev := range log.Events() {
		if ev.Type != session.HistorySummary {
			continue
		}
		var d session.HistorySummaryData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		summaries = append(summaries, d)
	}
	if len(summaries) != 1 {
		t.Fatalf("HistorySummary events = %d, want 1", len(summaries))
	}
	if summaries[0].Prompt == "" {
		t.Error("HistorySummaryData.Prompt is empty; summary prompt must be logged")
	}
	if summaries[0].Usage.InputTokens != 600 || summaries[0].Usage.OutputTokens != 45 {
		t.Errorf("HistorySummaryData.Usage = %+v, want {In:600 Out:45}", summaries[0].Usage)
	}
	if summaries[0].Fallback {
		t.Error("expected LLM summary, got Fallback=true")
	}

	// Summary usage must be metered in turn Outcome.Usage.
	if out.Usage.InputTokens != 1800+600 || out.Usage.OutputTokens != 20+45 {
		t.Errorf("Outcome.Usage = %+v, want InputTokens=2400 OutputTokens=65", out.Usage)
	}

	// AC 4: RestoreLog replays the HistorySummary and yields the exact history
	// sent to the provider (excluding the assistant reply appended after the request).
	eventsBeforeReply := log.Events()
	var cut []session.Event
	for _, ev := range eventsBeforeReply {
		if ev.Type == session.AssistantMessage && ev.Turn == log.Turn() {
			break
		}
		cut = append(cut, ev)
	}
	restored, err := session.RestoreLog(cut)
	if err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}
	replayed, err := restored.DeriveMessages()
	if err != nil {
		t.Fatalf("restored.DeriveMessages: %v", err)
	}
	if !reflect.DeepEqual(replayed, sentReq.Messages) {
		t.Fatalf("RestoreLog projection differs from sent request:\ngot:  %#v\nwant: %#v", replayed, sentReq.Messages)
	}
}

// AC 2: A 5-message turn with two oversized tool results shrinks those results
// inside ProtectedTail without invoking summarization and completes cleanly.
func TestFiveMessageTurnWithTwoOversizedToolResultsCompactsWithoutSummary(t *testing.T) {
	c := llm.Capability{
		Provider: "local", Model: "local-16k",
		ContextWindow: 16384, MaxOutputTokens: 4096,
		SupportsTools: true, SupportsStreaming: true,
	}
	log := session.NewLog()
	hugeA := bigOutput(1500, "fileA")
	hugeB := bigOutput(1500, "fileB")

	// Seed 5 messages: User, Asst(c1), ToolResult(c1), Asst(c2), ToolResult(c2).
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: userMsg("compare fileA and fileB"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c1", Name: "Read", Arguments: []byte(`{"path":"a"}`)},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c1", Text: hugeA}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c2", Name: "Read", Arguments: []byte(`{"path":"b"}`)},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c2", Text: hugeB}); err != nil {
		t.Fatal(err)
	}

	summaryCalled := false
	summaryProv := &scriptedSummaryProvider{
		name: "local",
		cap:  c,
		respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
			summaryCalled = true
			return llm.Response{}, errors.New("summarizer should not be called")
		},
	}

	b := bus.New()
	reg := tools.NewRegistry(b)
	loop, err := NewLoop(Config{
		Provider:        replay.New(replay.Fixture{Provider: "local", Capabilities: []llm.Capability{c}}),
		SummaryProvider: summaryProv,
		Model:           "local-16k",
		SystemPrompt:    "you are a coding assistant",
		MaxSteps:        5,
		MaxTokens:       4096,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 {
		t.Fatalf("len(msgs) = %d, want 5", len(msgs))
	}

	compacted, err := loop.compactContext(context.Background(), msgs)
	if err != nil {
		t.Fatalf("compactContext: %v", err)
	}
	if summaryCalled {
		t.Fatal("summarizer was called even though ProtectedTail tool-result compaction could fit the turn")
	}
	afterTokens := CountRequestTokens("you are a coding assistant", nil, compacted)
	if afterTokens > loop.Budget().Threshold() {
		t.Fatalf("afterTokens = %d > threshold %d", afterTokens, loop.Budget().Threshold())
	}
	if loop.overflowed {
		t.Fatal("loop.overflowed = true, want false")
	}
	for _, ev := range log.Events() {
		if ev.Type == session.HistorySummary {
			t.Fatal("unexpected HistorySummary event when Pass 2 tool compaction sufficed")
		}
	}
}

// AC 3: If the summary provider fails or times out, Loop.compact falls back
// cleanly without crashing or looping, and logs ContextOverflow if history
// still exceeds the threshold.
func TestSummaryProviderFailureAndTimeoutFallbackCleanly(t *testing.T) {
	t.Run("provider error falls back to deterministic summary", func(t *testing.T) {
		log, _ := build40ExchangeLog(t)
		c := llm.Capability{
			Provider: "local", Model: "qwen-27b",
			ContextWindow: 16384, MaxOutputTokens: 4096,
		}
		summaryProv := &scriptedSummaryProvider{
			name: "local",
			cap:  c,
			respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
				return llm.Response{}, errors.New("upstream 503 unavailable")
			},
		}
		b := bus.New()
		loop, err := NewLoop(Config{
			Provider:        replay.New(replay.Fixture{Provider: "local", Capabilities: []llm.Capability{c}}),
			SummaryProvider: summaryProv,
			Model:           "qwen-27b",
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        5,
			MaxTokens:       4096,
		}, b, log, tools.NewRegistry(b))
		if err != nil {
			t.Fatal(err)
		}

		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		outMsgs, err := loop.compactContext(context.Background(), msgs)
		if err != nil {
			t.Fatalf("compactContext returned error on summary failure: %v", err)
		}
		if len(summaryProv.requests) != 1 {
			t.Fatalf("summary attempts = %d, want 1 (must not loop)", len(summaryProv.requests))
		}
		after := CountRequestTokens("you are a coding assistant", nil, outMsgs)
		if after > loop.Budget().Threshold() {
			t.Fatalf("fallback left tokens = %d > threshold %d", after, loop.Budget().Threshold())
		}
		foundFallback := false
		for _, ev := range log.Events() {
			if ev.Type == session.HistorySummary {
				var d session.HistorySummaryData
				if err := json.Unmarshal(ev.Data, &d); err == nil && d.Fallback {
					foundFallback = true
				}
			}
		}
		if !foundFallback {
			t.Fatal("expected HistorySummary with Fallback=true")
		}
	})

	t.Run("summary timeout falls back and logs ContextOverflow if still over threshold", func(t *testing.T) {
		log := session.NewLog()
		// 2 messages where suffix alone is still larger than threshold: fallback
		// succeeds cleanly, and ContextOverflow is logged because after > threshold.
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: userMsg(strings.Repeat("older user context line.\n", 400)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: strings.Repeat("huge recent assistant prose.\n", 800)}},
			},
		}); err != nil {
			t.Fatal(err)
		}

		c := llm.Capability{
			Provider: "local", Model: "qwen-27b",
			ContextWindow: 8192, MaxOutputTokens: 2048,
		}
		summaryProv := &scriptedSummaryProvider{
			name: "local",
			cap:  c,
			respond: func(ctx context.Context, _ llm.Request, _ int) (llm.Response, error) {
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		}
		b := bus.New()
		loop, err := NewLoop(Config{
			Provider:        replay.New(replay.Fixture{Provider: "local", Capabilities: []llm.Capability{c}}),
			SummaryProvider: summaryProv,
			SummaryTimeout:  20 * time.Millisecond,
			Model:           "qwen-27b",
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        5,
			MaxTokens:       2048,
		}, b, log, tools.NewRegistry(b))
		if err != nil {
			t.Fatal(err)
		}

		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loop.compactContext(context.Background(), msgs); err != nil {
			t.Fatalf("compactContext: %v", err)
		}
		if !loop.overflowed {
			t.Fatal("loop.overflowed = false, want true when history still exceeds threshold")
		}
		overflows := 0
		for _, ev := range log.Events() {
			if ev.Type == session.ContextOverflow {
				overflows++
			}
		}
		if overflows != 1 {
			t.Fatalf("ContextOverflow events = %d, want 1", overflows)
		}
	})
}

// AC 5 & Req 6: Bounded HTTP 400 context-length retry in Loop.Run recovers on
// retry when emergency summarization shrinks history, and sets
// out.ContextOverflowed == true when a failed overflow turn aborts.
func TestLoopRunBoundedHTTP400ContextLengthRetryAndOverflowFlag(t *testing.T) {
	t.Run("recovers on retry after HTTP 400 context length error", func(t *testing.T) {
		log := session.NewLog()
		// Seed 4 exchanges that stay under heuristic threshold (so PreStep does
		// not summarize), then have the server return HTTP 400 on attempt 1.
		if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("start")}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 4; i++ {
			id := llm.CallID(fmt.Sprintf("c%d", i))
			if _, err := log.Append(session.AssistantMessage, session.MessageData{
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: id, Name: "Read", Arguments: []byte(`{"path":"x.go"}`)},
				}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := log.Append(session.ToolResult, session.ToolResultData{
				ToolCallID: id, Text: fmt.Sprintf("result %d", i),
			}); err != nil {
				t.Fatal(err)
			}
		}

		c := llm.Capability{
			Provider: "local", Model: "qwen-27b",
			ContextWindow: 32768, MaxOutputTokens: 4096,
			SupportsTools: true, SupportsStreaming: true,
		}
		mainCalls := 0
		mainProv := &scriptedSummaryProvider{
			name: "local",
			cap:  c,
			respond: func(_ context.Context, req llm.Request, call int) (llm.Response, error) {
				mainCalls++
				if call == 1 {
					return llm.Response{}, &transport.Error{
						Provider: "local",
						Status:   http.StatusBadRequest,
						Body:     `{"error":{"message":"This model's maximum context length is 8192 tokens."}}`,
					}
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered after emergency summary"}}},
					Usage:      llm.Usage{InputTokens: 400, OutputTokens: 15},
					StopReason: llm.StopEndTurn,
				}, nil
			},
		}
		summaryProv := &scriptedSummaryProvider{
			name: "local-sum",
			cap:  c,
			respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Emergency checkpoint of c1-c4."}}},
					Usage:      llm.Usage{InputTokens: 200, OutputTokens: 12},
					StopReason: llm.StopEndTurn,
				}, nil
			},
		}

		b := bus.New()
		loop, err := NewLoop(Config{
			Provider:        mainProv,
			SummaryProvider: summaryProv,
			Model:           "qwen-27b",
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        5,
			MaxTokens:       4096,
			AssertInvariant: true,
		}, b, log, tools.NewRegistry(b))
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("finish up"))
		if err != nil {
			t.Fatalf("loop.Run failed instead of recovering: %v", err)
		}
		if mainCalls != 2 {
			t.Fatalf("mainCalls = %d, want 2 (1 failed + 1 recovered retry)", mainCalls)
		}
		if len(summaryProv.requests) != 1 {
			t.Fatalf("summary calls = %d, want 1", len(summaryProv.requests))
		}
		if out.Final.Text() != "recovered after emergency summary" {
			t.Fatalf("final text = %q", out.Final.Text())
		}
	})

	t.Run("failed overflow turn aborts after 1 retry and sets ContextOverflowed=true", func(t *testing.T) {
		log := session.NewLog()
		if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg("turn 1")}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "reply 1"}}},
		}); err != nil {
			t.Fatal(err)
		}

		c := llm.Capability{
			Provider: "local", Model: "qwen-27b",
			ContextWindow: 32768, MaxOutputTokens: 4096,
			SupportsTools: true, SupportsStreaming: true,
		}
		mainCalls := 0
		mainProv := &scriptedSummaryProvider{
			name: "local",
			cap:  c,
			respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
				mainCalls++
				return llm.Response{}, &transport.Error{
					Provider: "local",
					Status:   http.StatusBadRequest,
					Body:     `{"error":{"message":"prompt is too long: 9000 tokens > 8192 maximum"}}`,
				}
			},
		}
		summaryProv := &scriptedSummaryProvider{
			name: "local-sum",
			cap:  c,
			respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Emergency summary."}}},
					StopReason: llm.StopEndTurn,
				}, nil
			},
		}

		b := bus.New()
		loop, err := NewLoop(Config{
			Provider:        mainProv,
			SummaryProvider: summaryProv,
			Model:           "qwen-27b",
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        5,
			MaxTokens:       4096,
		}, b, log, tools.NewRegistry(b))
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("still too large"))
		if err == nil {
			t.Fatal("expected error when server rejects both initial and retry requests")
		}
		if mainCalls != 2 {
			t.Fatalf("mainCalls = %d, want 2 (bounded to 1 retry)", mainCalls)
		}
		if !out.ContextOverflowed {
			t.Fatal("Outcome.ContextOverflowed = false on failed overflow turn, want true")
		}
	})
}

// Req 3: Clean exchange boundary splitting never separates a ToolCallBlock from
// its ToolResultBlock.
func TestCleanSummaryBoundaryNeverSplitsToolCallFromResult(t *testing.T) {
	msgs := []llm.Message{
		userMsg("start"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c1", Name: "Read", Arguments: []byte(`{}`)}}},
		toolResultMsg("c1", "res1"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c2", Name: "Read", Arguments: []byte(`{}`)}}},
		toolResultMsg("c2", "res2"),
	}
	if isCleanSummaryBoundary(msgs, 0) {
		t.Error("index 0 must not be a split boundary")
	}
	if !isCleanSummaryBoundary(msgs, 1) {
		t.Error("index 1 (between initial user and assistant c1) should be a clean boundary")
	}
	if isCleanSummaryBoundary(msgs, 2) {
		t.Error("index 2 splits ToolCall c1 from ToolResult c1")
	}
	if !isCleanSummaryBoundary(msgs, 3) {
		t.Error("index 3 (between ToolResult c1 and Assistant c2) should be a clean boundary")
	}
	if isCleanSummaryBoundary(msgs, 4) {
		t.Error("index 4 splits ToolCall c2 from ToolResult c2")
	}
}

// Guard: Client-side summarization must be skipped under ServerSideClearing and
// mid-tool-round under ServerSideEditing.
func TestSummarizationSkippedUnderServerSideClearingAndMidToolRound(t *testing.T) {
	t.Run("ServerSideClearing skips summarization", func(t *testing.T) {
		log, _ := build40ExchangeLog(t)
		c := llm.Capability{
			Provider: "anthropic", Model: "claude-sonnet-4-6",
			ContextWindow: 16384, MaxOutputTokens: 4096,
			SupportsTools: true, SupportsStreaming: true,
		}
		summaryCalled := false
		summaryProv := &scriptedSummaryProvider{
			name: "anthropic",
			cap:  c,
			respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
				summaryCalled = true
				return llm.Response{}, errors.New("must not run")
			},
		}
		b := bus.New()
		reg := tools.NewRegistry(b)
		if err := reg.Register(tools.Tool{
			Schema:  llm.ToolSchema{Name: "Read", Description: "read", InputSchema: []byte(`{"type":"object"}`)},
			Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		}); err != nil {
			t.Fatal(err)
		}
		loop, err := NewLoop(Config{
			Provider:        replay.New(replay.Fixture{Provider: "anthropic", Capabilities: []llm.Capability{c}}),
			SummaryProvider: summaryProv,
			Model:           "claude-sonnet-4-6",
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        5,
			MaxTokens:       4096,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loop.compactContext(context.Background(), msgs); err != nil {
			t.Fatal(err)
		}
		if summaryCalled {
			t.Fatal("summarizer ran under ServerSideClearing")
		}
	})

	t.Run("ServerSideEditing mid-tool-round skips summarization", func(t *testing.T) {
		log, _ := build40ExchangeLog(t) // ends with a ToolResult message
		c := llm.Capability{
			Provider: "anthropic", Model: "claude-sonnet-4-6",
			ContextWindow: 16384, MaxOutputTokens: 4096,
		}
		summaryCalled := false
		summaryProv := &scriptedSummaryProvider{
			name: "anthropic",
			cap:  c,
			respond: func(_ context.Context, _ llm.Request, _ int) (llm.Response, error) {
				summaryCalled = true
				return llm.Response{}, errors.New("must not run")
			},
		}
		b := bus.New()
		loop, err := NewLoop(Config{
			Provider:        replay.New(replay.Fixture{Provider: "anthropic", Capabilities: []llm.Capability{c}}),
			SummaryProvider: summaryProv,
			Model:           "claude-sonnet-4-6",
			ChatOnly:        true, // ServerSideClearing=false, ServerSideEditing=true
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        5,
			MaxTokens:       4096,
		}, b, log, tools.NewRegistry(b))
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := loop.compactContext(context.Background(), msgs); err != nil {
			t.Fatal(err)
		}
		if summaryCalled {
			t.Fatal("summarizer ran mid-tool-round under ServerSideEditing")
		}
	})
}

// Extreme overflow: buildSummaryPrompt bounds input to fit inside the summary
// model's context window, and formatAndCapSummary enforces the output token cap.
func TestSummaryInputTruncationAndOutputTokenCap(t *testing.T) {
	hugePrefix := []llm.Message{
		userMsg(strings.Repeat("extreme overflow history line.\n", 5000)),
	}
	promptText := buildSummaryPrompt(hugePrefix, 4096, 512)
	// maxInputTokens = 4096 - 512 - 1024 = 2560 -> maxInputChars = 7680 (+ header).
	if len(promptText) > 9000 {
		t.Fatalf("buildSummaryPrompt len = %d, expected bounded to fit 4096-token summary window", len(promptText))
	}

	oversizedSummary := strings.Repeat("verbose summary sentence that ignores max_tokens. ", 400)
	capped := formatAndCapSummary(oversizedSummary, 256, nil)
	if !strings.HasPrefix(capped, summaryHeader) {
		t.Fatalf("capped summary missing header: %q", capped[:min(80, len(capped))])
	}
	if len(capped) > 1200 {
		t.Fatalf("capped summary len = %d, expected strictly bounded for 256-token cap", len(capped))
	}
}
