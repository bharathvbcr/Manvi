package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type scriptedProvider struct {
	mu       sync.Mutex
	window   int
	maxOut   int
	requests []llm.Request
	respond  func(call int, req llm.Request) (llm.Response, error)
}

func (p *scriptedProvider) Name() string { return "local" }

func (p *scriptedProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Model:           model,
		ContextWindow:   p.window,
		MaxOutputTokens: p.maxOut,
	}, true
}

func (p *scriptedProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	call := len(p.requests) + 1
	p.requests = append(p.requests, req)
	p.mu.Unlock()

	resp, err := p.respond(call, req)
	if err != nil {
		return nil, err
	}
	return &eofStream{resp: resp}, nil
}

type eofStream struct {
	resp llm.Response
}

func (s *eofStream) Next() (llm.Chunk, error)        { return llm.Chunk{}, io.EOF }
func (s *eofStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *eofStream) Close() error                    { return nil }

func assertNoOrphanedToolBlocks(t *testing.T, msgs []llm.Message) {
	t.Helper()
	openCalls := map[llm.CallID]bool{}
	for i, m := range msgs {
		for _, b := range m.Content {
			switch blk := b.(type) {
			case llm.ToolCallBlock:
				openCalls[blk.ID] = true
			case llm.ToolResultBlock:
				if !openCalls[blk.ToolCallID] {
					t.Fatalf("message %d has orphaned ToolResultBlock for %q", i, blk.ToolCallID)
				}
				delete(openCalls, blk.ToolCallID)
			}
		}
	}
	if len(openCalls) > 0 {
		t.Fatalf("unanswered ToolCallBlock(s) remained after eviction: %v", openCalls)
	}
}

// Acceptance Criterion 1:
// A 5-message turn with two large tool results (~20,806 tokens on a 16,384-token
// budget) compacts via Tier 2 below budget.Threshold() and completes Loop.Run
// without HTTP 400.
func TestTier2ProtectedTailTwoLargeToolResultsFitsAndCompletesWithout400(t *testing.T) {
	// 16,384 window, 4,096 reserved output, 2,048 template overhead => threshold = 10,240.
	const window = 16384
	const maxOut = 4096

	// Each large file ~10,300 estimated tokens (~41,200 chars), so two tool
	// results in a 5-message history total ~20,800 tokens inside ProtectedTail.
	bigFileA := bigOutput(650, "fileA")
	bigFileB := bigOutput(650, "fileB")

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "read_file",
			Description: "Read a file",
			InputSchema: []byte(`{"type":"object","properties":{"name":{"type":"string"}}}`),
		},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var args struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(call.Arguments, &args)
			if args.Name == "a" {
				return tools.Result{Text: bigFileA}
			}
			return tools.Result{Text: bigFileB}
		},
	}); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{
		window: window,
		maxOut: maxOut,
		respond: func(call int, req llm.Request) (llm.Response, error) {
			tokens := CountRequestTokens(req.System, req.Tools, req.Messages)
			if tokens > 10240 {
				return llm.Response{}, &transport.Error{
					Provider: "local",
					Status:   http.StatusBadRequest,
					Body:     fmt.Sprintf("context_length_exceeded: %d tokens exceeds limit", tokens),
				}
			}
			switch call {
			case 1:
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"name":"a"}`)},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 20},
				}, nil
			case 2:
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{"name":"b"}`)},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 20},
				}, nil
			default:
				return llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "inspected both files"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 10},
				}, nil
			}
		},
	}

	loop, err := NewLoop(Config{
		Provider:        prov,
		Model:           "local-16k",
		SystemPrompt:    "you are a coding assistant",
		MaxSteps:        6,
		MaxTokens:       maxOut,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	// Also verify the pure planner directly on the 5-message ~20,806-token fixture.
	fiveMsgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect files A and B"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: []byte(`{"name":"a"}`)}}},
		toolResultMsg("c1", bigFileA),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c2", Name: "read_file", Arguments: []byte(`{"name":"b"}`)}}},
		toolResultMsg("c2", bigFileB),
	}
	budget := loop.Budget()
	plan := PlanCompactionCalibrated(fiveMsgs, "you are a coding assistant", nil, budget, nil, nil)
	if plan.Before < 18000 {
		t.Fatalf("fixture before=%d, expected ~20k tokens", plan.Before)
	}
	if plan.After > budget.Threshold() || plan.Insufficient {
		t.Fatalf("Tier 2 failed to fit 5-message turn: after=%d threshold=%d insufficient=%v",
			plan.After, budget.Threshold(), plan.Insufficient)
	}
	for _, step := range plan.Steps {
		if !strings.Contains(step.Text, "omitted to fit the context window") {
			t.Fatalf("Tier 2 step for %s missing CompactionMarker: %q", step.ToolCallID, step.Text)
		}
	}

	// Now verify Loop.Run completes cleanly without HTTP 400.
	out, err := loop.Run(context.Background(), userMsg("inspect files A and B"))
	if err != nil {
		t.Fatalf("Loop.Run failed: %v", err)
	}
	if out.ContextOverflowed {
		t.Fatalf("out.ContextOverflowed = true, want false")
	}
	if len(prov.requests) != 3 {
		t.Fatalf("provider calls = %d, want 3 (no HTTP 400 retries needed)", len(prov.requests))
	}
}

// Tier 2 protects the newest tool result when compacting older protected-tail
// results alone already brings history under budget.Threshold().
func TestTier2LeavesNewestToolResultIntactWhenOlderTailResultIsEnough(t *testing.T) {
	budget := Budget{ContextWindow: 16384, ReservedOutput: 4096, Overhead: 2048} // threshold=10240
	olderHuge := bigOutput(800, "older")                                         // ~10,500 tokens
	newestSmall := bigOutput(60, "newest")                                       // ~800 tokens

	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "check files"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c1", Name: "Read", Arguments: []byte(`{}`)}}},
		toolResultMsg("c1", olderHuge),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c2", Name: "Read", Arguments: []byte(`{}`)}}},
		toolResultMsg("c2", newestSmall),
	}

	plan := PlanCompactionCalibrated(msgs, "sys", nil, budget, nil, nil)
	if plan.Before <= budget.Threshold() {
		t.Fatalf("fixture not over threshold: before=%d threshold=%d", plan.Before, budget.Threshold())
	}
	if plan.Insufficient || plan.After > budget.Threshold() {
		t.Fatalf("expected Tier 2a to fit: after=%d threshold=%d insufficient=%v", plan.After, budget.Threshold(), plan.Insufficient)
	}
	if len(plan.Steps) != 1 || plan.Steps[0].ToolCallID != "c1" {
		t.Fatalf("expected only older tail result c1 to be compacted (leaving newest c2 intact), got %+v", plan.Steps)
	}
}

// Acceptance Criteria 2 & 3:
// An 81-message turn (40 exchanges with 120-character stubs totaling ~11,903
// tokens on a 10,240 threshold) evicts older exchanges via Tier 3, logs a
// durable eviction event, sends a request under 10,240 tokens, preserves
// exchange boundaries, and RestoreLog + DeriveMessages reproduces the exact
// wire message slice.
func TestTier3EvictsOlderExchangesDurablyAndReplaysIdentically(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)

	var sentReq llm.Request
	prov := &scriptedProvider{
		window: 16384,
		maxOut: 4096, // threshold = 16384 - 4096 - 2048 = 10240
		respond: func(_ int, req llm.Request) (llm.Response, error) {
			sentReq = req
			return llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 5000, OutputTokens: 10},
			}, nil
		},
	}

	loop, err := NewLoop(Config{
		Provider:        prov,
		Model:           "local-16k",
		SystemPrompt:    "you are a coding assistant",
		MaxSteps:        4,
		MaxTokens:       4096,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	// Build an 81-message single-turn history: 1 opening user message +
	// 40 (Assistant(ToolCall), User(ToolResult)) exchanges where each tool
	// result is already at the 120-character tight floor and assistant prose +
	// args push the total to ~11,900 tokens (> 10,240 threshold).
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "debug the intermittent test failure across all packages"}}},
	}); err != nil {
		t.Fatal(err)
	}
	stub := CompactToolResultText(bigOutput(30, "stub"), compactFloorTight)
	note := strings.Repeat("checking intermediate state and narrowing down the root cause in module diagnostics. ", 14)
	for i := 1; i <= 40; i++ {
		id := llm.CallID(fmt.Sprintf("call_%02d", i))
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: fmt.Sprintf("step %02d: %s", i, note)},
					llm.ToolCallBlock{ID: id, Name: "Grep", Arguments: json.RawMessage(`{"pattern":"err"}`)},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		resEv, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id,
			Text:       stub,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Mark every result as already compacted to tight floor so Tier 1 & 2
		// have nothing to shorten and Tier 3 must evict exchanges.
		if _, err := log.Append(session.ToolResultCompacted, session.CompactionData{
			ToolCallID: id,
			ResultSeq:  resEv.Seq,
			Text:       stub,
			FromBytes:  len(stub),
			ToBytes:    len(stub),
		}); err != nil {
			t.Fatal(err)
		}
	}

	beforeMsgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if len(beforeMsgs) != 81 {
		t.Fatalf("len(beforeMsgs) = %d, want 81", len(beforeMsgs))
	}
	beforeTokens := CountRequestTokens(loop.cfg.SystemPrompt, nil, beforeMsgs)
	if beforeTokens <= loop.Budget().Threshold() {
		t.Fatalf("fixture not over threshold: before=%d threshold=%d", beforeTokens, loop.Budget().Threshold())
	}

	// Run compact directly and verify durable eviction + wire request.
	compacted, err := loop.compact(beforeMsgs)
	if err != nil {
		t.Fatalf("compact failed: %v", err)
	}
	afterTokens := CountRequestTokens(loop.cfg.SystemPrompt, nil, compacted)
	if afterTokens >= loop.Budget().Threshold() {
		t.Fatalf("after Tier 3 eviction tokens = %d, want < %d", afterTokens, loop.Budget().Threshold())
	}
	if loop.overflowed {
		t.Fatal("loop.overflowed = true after successful Tier 3 eviction, want false")
	}

	// Verify durable HistoryEvicted event was logged.
	evictionEvents := 0
	for _, ev := range log.Events() {
		if ev.Type == session.HistoryEvicted {
			evictionEvents++
		}
	}
	if evictionEvents != 1 {
		t.Fatalf("HistoryEvicted events = %d, want 1", evictionEvents)
	}

	// Verify opening task, eviction notice, newest exchange, and no orphaned tool blocks.
	if got := compacted[0].Content[0].(llm.TextBlock).Text; !strings.Contains(got, "debug the intermittent") {
		t.Fatalf("opening user task lost: %q", got)
	}
	if got := compacted[1].Content[0].(llm.TextBlock).Text; !strings.Contains(got, "earlier conversation omitted") {
		t.Fatalf("expected explicit eviction notice at index 1, got %q", got)
	}
	assertNoOrphanedToolBlocks(t, compacted)
	if err := session.AssertModelVisible(log, compacted); err != nil {
		t.Fatalf("AssertModelVisible failed: %v", err)
	}

	// Send via step to confirm the wire request matches RestoreLog + DeriveMessages.
	prep, err := loop.prepareHistory(compacted)
	if err != nil {
		t.Fatalf("prepareHistory failed: %v", err)
	}
	if _, err := loop.step(context.Background(), prep); err != nil {
		t.Fatalf("step failed: %v", err)
	}
	restored, err := session.RestoreLog(log.Events())
	if err != nil {
		t.Fatalf("RestoreLog failed: %v", err)
	}
	replayed, err := restored.DeriveMessages()
	if err != nil {
		t.Fatalf("restored.DeriveMessages failed: %v", err)
	}
	if !reflect.DeepEqual(compacted, replayed) {
		t.Fatalf("post-eviction messages differ from RestoreLog+DeriveMessages:\nlive=%d replayed=%d", len(compacted), len(replayed))
	}
	preparedReplayed, _ := llm.PrepareHistoryFor(replayed, prov, "local-16k")
	if !reflect.DeepEqual(sentReq.Messages, preparedReplayed) {
		t.Fatalf("wire messages differ from PrepareHistoryFor(RestoreLog+DeriveMessages):\nwire=%d replayed=%d", len(sentReq.Messages), len(preparedReplayed))
	}
}

// Acceptance Criterion 4:
// A simulated HTTP 400 context_length_exceeded response triggers bounded
// emergency compaction and succeeds on retry, while an unrecoverable overflow
// aborts cleanly with out.ContextOverflowed == true.
func TestBoundedOverflowRetryRecoversAndUnrecoverableAbortsWithFlag(t *testing.T) {
	t.Run("recoverable HTTP 400 tightens calibrator, compacts, and succeeds on retry", func(t *testing.T) {
		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)

		// Pre-populate history that Manvi estimates under threshold (~5000 tokens
		// on a 10,240 threshold), but the server tokenizer rejects on attempt 1
		// with HTTP 400 context_length_exceeded, and accepts once compacted < 3500 tokens.
		if _, err := log.Append(session.TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "initial task"}}},
		}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 4; i++ {
			id := llm.CallID(fmt.Sprintf("c%d", i))
			if _, err := log.Append(session.AssistantMessage, session.MessageData{
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: id, Name: "Read", Arguments: json.RawMessage(`{}`)},
				}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := log.Append(session.ToolResult, session.ToolResultData{
				ToolCallID: id,
				Text:       bigOutput(80, fmt.Sprintf("f%d", i)),
			}); err != nil {
				t.Fatal(err)
			}
		}

		prov := &scriptedProvider{
			window: 16384,
			maxOut: 4096, // threshold = 10240
			respond: func(call int, req llm.Request) (llm.Response, error) {
				toks := CountRequestTokens(req.System, req.Tools, req.Messages)
				if call == 1 {
					return llm.Response{}, &transport.Error{
						Provider: "local",
						Status:   http.StatusBadRequest,
						Body:     `{"error":{"code":"context_length_exceeded","message":"prompt exceeds n_ctx"}}`,
					}
				}
				if toks >= 4000 {
					return llm.Response{}, &transport.Error{
						Provider: "local",
						Status:   http.StatusBadRequest,
						Body:     "context_length_exceeded: still too large",
					}
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: toks, OutputTokens: 8},
				}, nil
			},
		}

		loop, err := NewLoop(Config{
			Provider:        prov,
			Model:           "local-16k",
			SystemPrompt:    "sys",
			MaxSteps:        4,
			MaxTokens:       4096,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("continue"))
		if err != nil {
			t.Fatalf("expected recovery to succeed, got error: %v", err)
		}
		if len(prov.requests) < 2 || len(prov.requests) > 3 {
			t.Fatalf("provider calls = %d, want 2 or 3 (1 initial + <=2 retries)", len(prov.requests))
		}
		if loop.calib.Ratio() <= 1.0 {
			t.Fatalf("expected calibrator to tighten above 1.0, got %.2f", loop.calib.Ratio())
		}
		if out.ContextOverflowed {
			t.Fatal("out.ContextOverflowed = true after clean recovery, want false")
		}
	})

	t.Run("unrecoverable HTTP 400 aborts cleanly with ContextOverflowed=true", func(t *testing.T) {
		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)

		prov := &scriptedProvider{
			window: 8192,
			maxOut: 256,
			respond: func(_ int, _ llm.Request) (llm.Response, error) {
				return llm.Response{}, &transport.Error{
					Provider: "local",
					Status:   http.StatusBadRequest,
					Body:     "context_length_exceeded: system prompt exceeds context window",
				}
			},
		}

		loop, err := NewLoop(Config{
			Provider:        prov,
			Model:           "local-8k",
			SystemPrompt:    strings.Repeat("system instructions. ", hugeSystem/21+1),
			MaxSteps:        4,
			MaxTokens:       256,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("hello"))
		if err == nil {
			t.Fatal("expected unrecoverable overflow to return an error")
		}
		if !out.ContextOverflowed {
			t.Fatal("out.ContextOverflowed = false on aborted overflow turn, want true")
		}
		// Nothing to compact or evict, so should abort without futile retries.
		if len(prov.requests) != 1 {
			t.Fatalf("provider calls = %d, want 1", len(prov.requests))
		}
		overflows := 0
		for _, ev := range log.Events() {
			if ev.Type == session.ContextOverflow {
				overflows++
			}
		}
		if overflows == 0 {
			t.Fatal("expected session.ContextOverflow event to be logged")
		}
	})

	t.Run("retries are bounded to at most 2 per step", func(t *testing.T) {
		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)

		if _, err := log.Append(session.TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "task"}}},
		}); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 12; i++ {
			id := llm.CallID(fmt.Sprintf("r%d", i))
			if _, err := log.Append(session.AssistantMessage, session.MessageData{
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: id, Name: "Read", Arguments: json.RawMessage(`{}`)},
				}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := log.Append(session.ToolResult, session.ToolResultData{
				ToolCallID: id,
				Text:       bigOutput(40, fmt.Sprintf("r%d", i)),
			}); err != nil {
				t.Fatal(err)
			}
		}

		prov := &scriptedProvider{
			window: 16384,
			maxOut: 4096,
			respond: func(_ int, _ llm.Request) (llm.Response, error) {
				return llm.Response{}, &transport.Error{
					Provider: "local",
					Status:   http.StatusBadRequest,
					Body:     "context_length_exceeded: always rejected",
				}
			},
		}

		loop, err := NewLoop(Config{
			Provider:        prov,
			Model:           "local-16k",
			SystemPrompt:    "sys",
			MaxSteps:        4,
			MaxTokens:       4096,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("go"))
		if err == nil {
			t.Fatal("expected error after exhausting bounded retries")
		}
		if !out.ContextOverflowed {
			t.Fatal("out.ContextOverflowed = false after exhausting overflow retries, want true")
		}
		if len(prov.requests) > 1+maxOverflowRetries {
			t.Fatalf("provider calls = %d, exceeds 1 + maxOverflowRetries (%d)", len(prov.requests), 1+maxOverflowRetries)
		}
	})
}

type textOnlyScriptedProvider struct {
	*scriptedProvider
}

func (p *textOnlyScriptedProvider) RequiresTextOnlyToolHistory(context.Context, string) bool {
	return true
}

// TestTextOnlyToolHistoryTier2AndOverflowRecovery verifies that a text-fallback
// local provider (RequiresTextOnlyToolHistory == true) compacts oversized
// protected anchor-unit tool results in Tier 2 and recovers from HTTP 400
// context-length refusals via Loop.recoverFromOverflow.
func TestTextOnlyToolHistoryTier2AndOverflowRecovery(t *testing.T) {
	t.Run("Tier 2 compacts oversized anchor-unit tool results without HTTP 400", func(t *testing.T) {
		const window = 16384
		const maxOut = 4096

		bigFileA := bigOutput(650, "fileA")
		bigFileB := bigOutput(650, "fileB")

		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)

		// Pre-populate a 5-message single-turn history (~20k tokens on a 10,240
		// threshold) where both tool results live inside ProtectedTail (so Tier 1
		// has zero eligible candidates and Tier 3 cannot evict the anchor unit).
		if _, err := log.Append(session.TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect files A and B"}}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"name":"a"}`)},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: "c1",
			Text:       bigFileA,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{"name":"b"}`)},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: "c2",
			Text:       bigFileB,
		}); err != nil {
			t.Fatal(err)
		}

		base := &scriptedProvider{
			window: window,
			maxOut: maxOut,
			respond: func(_ int, req llm.Request) (llm.Response, error) {
				tokens := CountRequestTokens(req.System, req.Tools, req.Messages)
				if tokens > 10240 {
					return llm.Response{}, &transport.Error{
						Provider: "local",
						Status:   http.StatusBadRequest,
						Body:     fmt.Sprintf("context_length_exceeded: %d tokens exceeds limit", tokens),
					}
				}
				return llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "inspected both files"}},
					},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 10},
				}, nil
			},
		}
		prov := &textOnlyScriptedProvider{scriptedProvider: base}

		loop, err := NewLoop(Config{
			Provider:        prov,
			Model:           "local-16k-text-tools",
			SystemPrompt:    "you are a coding assistant",
			MaxSteps:        6,
			MaxTokens:       maxOut,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("summarize both files"))
		if err != nil {
			t.Fatalf("Loop.Run failed: %v", err)
		}
		if out.ContextOverflowed {
			t.Fatal("out.ContextOverflowed = true, want false")
		}
		if len(base.requests) != 1 {
			t.Fatalf("provider calls = %d, want 1 (Tier 2 must fit before sending)", len(base.requests))
		}
		if got := compactionEvents(log); got == 0 {
			t.Fatal("expected Tier 2 ToolResultCompacted events, got 0")
		}
		for _, ev := range log.Events() {
			if ev.Type == session.HistoryEvicted {
				t.Fatal("unexpected HistoryEvicted event; Tier 2 should fit without eviction")
			}
		}

		// Wire request must carry lowered <tool_response> text with the
		// compaction marker and zero native ToolCallBlock/ToolResultBlock.
		sawCompactedLowered := false
		for msgIdx, msg := range base.requests[0].Messages {
			for _, block := range msg.Content {
				switch b := block.(type) {
				case llm.ToolCallBlock, llm.ToolResultBlock:
					t.Errorf("wire message %d still carried native tool block %T", msgIdx, b)
				case llm.TextBlock:
					if strings.Contains(b.Text, "<tool_response>") && strings.Contains(b.Text, "omitted to fit") {
						sawCompactedLowered = true
					}
				}
			}
		}
		if !sawCompactedLowered {
			t.Error("expected compacted <tool_response> in wire request")
		}
	})

	t.Run("recoverFromOverflow shortens oversized anchor-unit tool result and retries", func(t *testing.T) {
		b := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(b)

		// Single protected anchor unit: user -> assistant(ToolCall) -> ToolResult.
		// Tier 3 cannot evict it, so recovery depends on Tier 2 seeing the
		// structured ToolResultBlock.
		if _, err := log.Append(session.TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.UserMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "analyze output"}}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "anchor_c1", Name: "Read", Arguments: json.RawMessage(`{"path":"big.log"}`)},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: "anchor_c1",
			Text:       bigOutput(220, "anchor_payload"),
		}); err != nil {
			t.Fatal(err)
		}

		base := &scriptedProvider{
			window: 16384,
			maxOut: 4096,
			respond: func(call int, req llm.Request) (llm.Response, error) {
				tokens := CountRequestTokens(req.System, req.Tools, req.Messages)
				if call == 1 {
					return llm.Response{}, &transport.Error{
						Provider: "local",
						Status:   http.StatusBadRequest,
						Body:     "context_length_exceeded: request exceeds 4096 context window",
					}
				}
				return llm.Response{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "recovered"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: tokens, OutputTokens: 10},
				}, nil
			},
		}
		prov := &textOnlyScriptedProvider{scriptedProvider: base}

		loop, err := NewLoop(Config{
			Provider:        prov,
			Model:           "local-16k-text-tools",
			SystemPrompt:    "sys",
			MaxSteps:        4,
			MaxTokens:       4096,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}

		out, err := loop.Run(context.Background(), userMsg("summarize"))
		if err != nil {
			t.Fatalf("Loop.Run failed to recover from overflow on text-fallback provider: %v", err)
		}
		if out.ContextOverflowed {
			t.Fatal("out.ContextOverflowed = true after successful recovery, want false")
		}
		if len(base.requests) != 2 {
			t.Fatalf("provider calls = %d, want 2 (initial 400 + compacted retry)", len(base.requests))
		}
		if got := compactionEvents(log); got == 0 {
			t.Fatal("expected ToolResultCompacted event during overflow recovery, got 0")
		}

		// Retry request must be lowered and carry the shortened <tool_response>.
		sawCompactedLowered := false
		for msgIdx, msg := range base.requests[1].Messages {
			for _, block := range msg.Content {
				switch b := block.(type) {
				case llm.ToolCallBlock, llm.ToolResultBlock:
					t.Errorf("retry wire message %d still carried native tool block %T", msgIdx, b)
				case llm.TextBlock:
					if strings.Contains(b.Text, "<tool_response>") && strings.Contains(b.Text, "omitted to fit") {
						sawCompactedLowered = true
					}
				}
			}
		}
		if !sawCompactedLowered {
			t.Error("expected retry request to contain compacted lowered <tool_response>")
		}
	})
}
