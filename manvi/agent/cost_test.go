package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// costTurns is a two-step turn whose steps straddle a pricing threshold: each
// prompt is under 150 tokens, their sum is over it.
func costTurns() []replay.Turn {
	first := toolTurn("c1", "read", `{}`)
	first.Usage = llm.Usage{InputTokens: 100, OutputTokens: 10, CacheReadTokens: 40, CacheWriteTokens: 30}
	second := textTurn("done")
	second.Usage = llm.Usage{InputTokens: 120, OutputTokens: 20, CacheReadTokens: 70, CacheWriteTokens: 5}
	return []replay.Turn{first, second}
}

func registerRead(t *testing.T, h *harness) {
	t.Helper()
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "read"}, ReadOnly: true,
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "x"} },
	}); err != nil {
		t.Fatal(err)
	}
}

// TestATurnCarriesItsCacheWrites. The loop summed input, output, reasoning and
// cache reads and dropped cache writes, so a turn that wrote 35 tokens to the
// provider's cache reported none — and cache writes are the dearest input
// tokens there are.
func TestATurnCarriesItsCacheWrites(t *testing.T) {
	h := build(t, costTurns(), nil)
	registerRead(t, h)
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Usage.CacheWriteTokens != 35 || out.Usage.CacheReadTokens != 110 {
		t.Errorf("usage = %+v, want 35 cache writes and 110 cache reads", out.Usage)
	}
}

// TestATurnIsPricedOneStepAtATime. A price table can switch rates on the size
// of one request's prompt. Pricing the turn's summed usage instead would put
// two short requests on the long-prompt rate, so the loop prices each response
// as it arrives and adds the charges.
func TestATurnIsPricedOneStepAtATime(t *testing.T) {
	var priced []llm.Usage
	price := func(u llm.Usage) (int64, error) {
		priced = append(priced, u)
		rate := int64(1)
		if u.InputTokens > 150 {
			rate = 10 // the long-prompt rate a summed usage would wrongly trip
		}
		return int64(u.InputTokens+u.OutputTokens) * rate, nil
	}
	h := build(t, costTurns(), func(c *Config) { c.Price = price })
	registerRead(t, h)
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(priced) != 2 {
		t.Fatalf("priced %d usages, want one per step", len(priced))
	}
	if want := int64(110 + 140); out.CostNanoUSD != want || out.UnpricedSteps != 0 {
		t.Errorf("cost = %d with %d unpriced, want %d with none", out.CostNanoUSD, out.UnpricedSteps, want)
	}
}

// TestAStepThatCannotBePricedIsCountedNotZeroed. A step the table cannot price
// adds nothing to the cost, and a cost that silently omitted it would read as
// the whole bill. The count is what lets a reader say "at least".
func TestAStepThatCannotBePricedIsCountedNotZeroed(t *testing.T) {
	calls := 0
	price := func(u llm.Usage) (int64, error) {
		calls++
		if calls == 2 {
			return 0, errors.New("no price")
		}
		return 7, nil
	}
	h := build(t, costTurns(), func(c *Config) { c.Price = price })
	registerRead(t, h)
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.CostNanoUSD != 7 || out.UnpricedSteps != 1 {
		t.Errorf("cost = %d with %d unpriced, want 7 with 1", out.CostNanoUSD, out.UnpricedSteps)
	}

	unpriced := build(t, costTurns(), nil)
	registerRead(t, unpriced)
	out, err = unpriced.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.CostNanoUSD != 0 || out.UnpricedSteps != 2 {
		t.Errorf("with no price table: cost = %d with %d unpriced, want 0 with every step unpriced",
			out.CostNanoUSD, out.UnpricedSteps)
	}
}

// stepEnds decodes the payload of every step/end in the log. A step/end with no
// payload fails the test: the loop must say what each step spent, even when the
// answer is nothing.
func stepEnds(t *testing.T, h *harness) []session.StepEndData {
	t.Helper()
	var out []session.StepEndData
	for _, e := range h.log.Events() {
		if e.Type != session.StepEnd {
			continue
		}
		if len(e.Data) == 0 {
			t.Fatalf("step/end seq %d carries no payload; per-step usage was dropped", e.Seq)
		}
		var d session.StepEndData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatalf("step/end seq %d: %v", e.Seq, err)
		}
		out = append(out, d)
	}
	return out
}

// TestEachStepEndCarriesItsOwnUsageAndCharge. Per-step usage was computed to
// fill the turn's Outcome and then lost: the log kept only the sum, so a run
// that blew its budget could not say which step did it.
func TestEachStepEndCarriesItsOwnUsageAndCharge(t *testing.T) {
	price := func(u llm.Usage) (int64, error) { return int64(u.InputTokens + u.OutputTokens), nil }
	turns := costTurns()
	h := build(t, turns, func(c *Config) { c.Price = price })
	registerRead(t, h)
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	ends := stepEnds(t, h)
	if len(ends) != 2 {
		t.Fatalf("%d step/end events, want 2", len(ends))
	}
	var sum int64
	for i, d := range ends {
		if d.Usage != turns[i].Usage {
			t.Errorf("step %d usage = %+v, want the fixture's %+v", i+1, d.Usage, turns[i].Usage)
		}
		if !d.Priced {
			t.Errorf("step %d not marked priced", i+1)
		}
		sum += d.CostNanoUSD
	}
	if ends[0].CostNanoUSD != 110 || ends[1].CostNanoUSD != 140 {
		t.Errorf("charges = %d, %d; want 110, 140", ends[0].CostNanoUSD, ends[1].CostNanoUSD)
	}
	if sum != out.CostNanoUSD {
		t.Errorf("step charges sum to %d, outcome says %d; the one pricing path must agree with itself", sum, out.CostNanoUSD)
	}
}

// TestAnUnpricedStepEndSaysSo. A zero charge and an unpriced step are different
// facts, and the record keeps them apart.
func TestAnUnpricedStepEndSaysSo(t *testing.T) {
	calls := 0
	price := func(llm.Usage) (int64, error) {
		calls++
		if calls == 2 {
			return 0, errors.New("no price")
		}
		return 7, nil
	}
	h := build(t, costTurns(), func(c *Config) { c.Price = price })
	registerRead(t, h)
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	ends := stepEnds(t, h)
	if len(ends) != 2 || !ends[0].Priced || ends[0].CostNanoUSD != 7 {
		t.Fatalf("steps = %+v, want the first priced at 7", ends)
	}
	if ends[1].Priced || ends[1].CostNanoUSD != 0 {
		t.Errorf("second step = %+v, want unpriced with no charge", ends[1])
	}

	bare := build(t, costTurns(), nil)
	registerRead(t, bare)
	if _, err := bare.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	for i, d := range stepEnds(t, bare) {
		if d.Priced {
			t.Errorf("step %d priced with no price table", i+1)
		}
	}
}

// TestAStepClosedByAnEarlyExitCarriesZeroUsage. closeOpenBoundaries ends a step
// whose response never arrived; its usage is zero and it is not priced, and
// the log still holds a well-formed step/end.
func TestAStepClosedByAnEarlyExitCarriesZeroUsage(t *testing.T) {
	h := build(t, []replay.Turn{{Err: "boom"}}, func(c *Config) {
		c.Price = func(llm.Usage) (int64, error) { return 5, nil }
	})
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err == nil {
		t.Fatal("the provider error was swallowed")
	}
	ends := stepEnds(t, h)
	if len(ends) != 1 {
		t.Fatalf("%d step/end events, want the one closeOpenBoundaries wrote", len(ends))
	}
	if ends[0] != (session.StepEndData{NoResponse: true}) {
		t.Errorf("step/end = %+v, want zero usage, no charge, marked no-response", ends[0])
	}
}

// TestUsageDoesNotLeakIntoTheNextStep. The stash is per step: a step that ends
// without a response must not inherit the previous step's numbers.
func TestUsageDoesNotLeakIntoTheNextStep(t *testing.T) {
	first := toolTurn("c1", "read", `{}`)
	first.Usage = llm.Usage{InputTokens: 100, OutputTokens: 10}
	h := build(t, []replay.Turn{first, {Err: "boom"}}, func(c *Config) {
		c.Price = func(llm.Usage) (int64, error) { return 5, nil }
	})
	registerRead(t, h)
	if _, err := h.loop.Run(context.Background(), userMsg("go")); err == nil {
		t.Fatal("the provider error was swallowed")
	}
	ends := stepEnds(t, h)
	if len(ends) != 2 {
		t.Fatalf("%d step/end events, want 2", len(ends))
	}
	if ends[1] != (session.StepEndData{NoResponse: true}) {
		t.Errorf("second step/end = %+v, want it empty rather than the first step's usage", ends[1])
	}
}

// TestDraftIsTheFirstRequestTheTurnWouldSend. A fan-out is admitted on the size
// of this request, so it must carry what the first real request carries — the
// system prompt, the tool schemas the turn is offered, the user's instruction —
// and must not run or record anything.
func TestDraftIsTheFirstRequestTheTurnWouldSend(t *testing.T) {
	h := build(t, costTurns(), func(c *Config) { c.ReadOnly = true })
	registerRead(t, h)
	if err := h.tools.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "write"},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "x"} },
	}); err != nil {
		t.Fatal(err)
	}
	req := h.loop.Draft(t.Context(), userMsg("go"))
	if req.Model != "test-model" || req.System != "you are a builder" || req.MaxTokens != 1024 {
		t.Errorf("draft = %+v; want the loop's model, system prompt and output bound", req)
	}
	if len(req.Messages) != 1 || req.Messages[0].Text() != "go" {
		t.Errorf("draft messages = %+v; want the one user instruction", req.Messages)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "read" {
		t.Errorf("draft tools = %+v; a read-only turn is offered only the read-only tool", req.Tools)
	}
	if n := h.log.Len(); n != 0 {
		t.Errorf("drafting recorded %d events; it must record nothing", n)
	}
}

type stubStream struct {
	chunks      []llm.Chunk
	nextIdx     int
	nextErr     error
	response    llm.Response
	responseErr error
	closeErr    error
	partial     llm.Usage
	hasPartial  bool
}

func (s *stubStream) Next() (llm.Chunk, error) {
	if s.nextIdx < len(s.chunks) {
		c := s.chunks[s.nextIdx]
		s.nextIdx++
		return c, nil
	}
	if s.nextErr != nil {
		return llm.Chunk{}, s.nextErr
	}
	return llm.Chunk{}, io.EOF
}

func (s *stubStream) Response() (llm.Response, error) {
	return s.response, s.responseErr
}

func (s *stubStream) Close() error {
	return s.closeErr
}

func (s *stubStream) UsageSoFar() (llm.Usage, bool) {
	return s.partial, s.hasPartial
}

type stubStreamProvider struct {
	stream llm.Stream
}

func (*stubStreamProvider) Name() string { return "stub" }

func (*stubStreamProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 100_000, MaxOutputTokens: 1024}, true
}

func (p *stubStreamProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return p.stream, nil
}

// TestPartialUsageRecordedWhenStreamFailsAfterPromptTokens verifies that a
// stream failing after reporting prompt tokens records non-zero usage and cost
// in Outcome and session.StepEnd without setting Outcome.Final.
func TestPartialUsageRecordedWhenStreamFailsAfterPromptTokens(t *testing.T) {
	partial := llm.Usage{InputTokens: 250, CacheReadTokens: 100}
	price := func(u llm.Usage) (int64, error) {
		return int64(u.InputTokens)*10 + int64(u.OutputTokens)*20, nil
	}

	for _, tc := range []struct {
		name   string
		stream *stubStream
	}{
		{
			name: "Next fails after prompt tokens",
			stream: &stubStream{
				chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: "half"}},
				nextErr:    errors.New("stream reset"),
				partial:    partial,
				hasPartial: true,
			},
		},
		{
			name: "Response fails after prompt tokens",
			stream: &stubStream{
				responseErr: errors.New("truncated stream"),
				partial:     partial,
				hasPartial:  true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := build(t, nil, func(c *Config) {
				c.Provider = &stubStreamProvider{stream: tc.stream}
				c.Price = price
			})
			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err == nil {
				t.Fatal("expected stream error, got nil")
			}
			if out.Usage != partial {
				t.Errorf("out.Usage = %+v, want %+v", out.Usage, partial)
			}
			if wantCost := int64(2500); out.CostNanoUSD != wantCost || out.UnpricedSteps != 0 {
				t.Errorf("out.CostNanoUSD = %d (unpriced=%d), want %d (unpriced=0)", out.CostNanoUSD, out.UnpricedSteps, wantCost)
			}
			if len(out.Final.Content) != 0 {
				t.Errorf("out.Final = %+v, want empty on failed stream", out.Final)
			}
			ends := stepEnds(t, h)
			if len(ends) != 1 {
				t.Fatalf("got %d step/end events, want 1", len(ends))
			}
			// Provider, Model and the request estimate are the calibration fields every
			// StepEnd carries; the estimate depends on the prompt size, so it is read back.
			wantEnd := session.StepEndData{Usage: partial, CostNanoUSD: 2500, Priced: true, NoResponse: false,
				EstimatedInputTokens: ends[0].EstimatedInputTokens, Provider: "stub", Model: "test-model"}
			if ends[0] != wantEnd {
				t.Errorf("step/end = %+v, want %+v", ends[0], wantEnd)
			}
		})
	}
}

// TestSettledUsagePreservedWhenAssistantMessageAppendFails verifies that a
// failure appending session.AssistantMessage still folds the settled usage and
// cost into Outcome and session.StepEnd.
func TestSettledUsagePreservedWhenAssistantMessageAppendFails(t *testing.T) {
	settled := llm.Usage{InputTokens: 150, OutputTokens: 40}
	price := func(u llm.Usage) (int64, error) {
		return int64(u.InputTokens)*10 + int64(u.OutputTokens)*20, nil
	}
	// Malformed json.RawMessage causes json.Marshal inside log.Append(AssistantMessage)
	// to fail while leaving the log able to record the closing StepEnd event.
	stream := &stubStream{
		response: llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage("{invalid")},
				},
			},
			StopReason: llm.StopToolUse,
			Usage:      settled,
		},
	}
	h := build(t, nil, func(c *Config) {
		c.Provider = &stubStreamProvider{stream: stream}
		c.Price = price
	})
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err == nil {
		t.Fatal("expected assistant message append error, got nil")
	}
	if out.Usage != settled {
		t.Errorf("out.Usage = %+v, want %+v", out.Usage, settled)
	}
	const wantCost = 150*10 + 40*20
	if out.CostNanoUSD != wantCost || out.UnpricedSteps != 0 {
		t.Errorf("out.CostNanoUSD = %d (unpriced=%d), want %d (unpriced=0)", out.CostNanoUSD, out.UnpricedSteps, wantCost)
	}
	ends := stepEnds(t, h)
	if len(ends) != 1 {
		t.Fatalf("got %d step/end events, want 1", len(ends))
	}
	wantEnd := session.StepEndData{Usage: settled, CostNanoUSD: wantCost, Priced: true, NoResponse: false,
		EstimatedInputTokens: ends[0].EstimatedInputTokens, Provider: "stub", Model: "test-model"}
	if ends[0] != wantEnd {
		t.Errorf("step/end = %+v, want %+v", ends[0], wantEnd)
	}
}

// TestStreamCloseErrorIsJoinedOnSuccessAndFailure verifies that stream.Close()
// errors propagate from Loop.Run on both success and failure paths without
// losing usage accounting.
func TestStreamCloseErrorIsJoinedOnSuccessAndFailure(t *testing.T) {
	price := func(u llm.Usage) (int64, error) { return int64(u.InputTokens + u.OutputTokens), nil }
	closeErr := errors.New("budget ledger lock timeout")

	t.Run("on success", func(t *testing.T) {
		settled := llm.Usage{InputTokens: 80, OutputTokens: 20}
		stream := &stubStream{
			response: llm.Response{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
				Usage:      settled,
			},
			closeErr: closeErr,
		}
		h := build(t, nil, func(c *Config) {
			c.Provider = &stubStreamProvider{stream: stream}
			c.Price = price
		})
		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if !errors.Is(err, closeErr) {
			t.Fatalf("Run error = %v, want joined %v", err, closeErr)
		}
		if out.Usage != settled || out.CostNanoUSD != 100 {
			t.Errorf("out usage/cost = %+v / %d, want %+v / 100", out.Usage, out.CostNanoUSD, settled)
		}
		ends := stepEnds(t, h)
		if len(ends) != 1 || ends[0] != (session.StepEndData{Usage: settled, CostNanoUSD: 100, Priced: true,
			EstimatedInputTokens: ends[0].EstimatedInputTokens, Provider: "stub", Model: "test-model"}) {
			t.Errorf("step/end = %+v, want settled usage and cost", ends)
		}
	})

	t.Run("on failure", func(t *testing.T) {
		streamErr := errors.New("connection reset")
		partial := llm.Usage{InputTokens: 60}
		stream := &stubStream{
			nextErr:    streamErr,
			closeErr:   closeErr,
			partial:    partial,
			hasPartial: true,
		}
		h := build(t, nil, func(c *Config) {
			c.Provider = &stubStreamProvider{stream: stream}
			c.Price = price
		})
		out, err := h.loop.Run(context.Background(), userMsg("go"))
		if !errors.Is(err, streamErr) || !errors.Is(err, closeErr) {
			t.Fatalf("Run error = %v, want both %v and %v", err, streamErr, closeErr)
		}
		if out.Usage != partial || out.CostNanoUSD != 60 {
			t.Errorf("out usage/cost = %+v / %d, want %+v / 60", out.Usage, out.CostNanoUSD, partial)
		}
		ends := stepEnds(t, h)
		if len(ends) != 1 || ends[0] != (session.StepEndData{Usage: partial, CostNanoUSD: 60, Priced: true,
			EstimatedInputTokens: ends[0].EstimatedInputTokens, Provider: "stub", Model: "test-model"}) {
			t.Errorf("step/end = %+v, want partial usage and cost", ends)
		}
	})
}

// TestStreamFailingBeforePromptTokensStillWritesNoResponse confirms that a
// stream failing before any provider reports usage preserves StepEndData{NoResponse: true}.
func TestStreamFailingBeforePromptTokensStillWritesNoResponse(t *testing.T) {
	streamErr := errors.New("eof before message_start")
	stream := &stubStream{
		nextErr:    streamErr,
		hasPartial: false,
	}
	h := build(t, nil, func(c *Config) {
		c.Provider = &stubStreamProvider{stream: stream}
		c.Price = func(llm.Usage) (int64, error) { return 5, nil }
	})
	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if !errors.Is(err, streamErr) {
		t.Fatalf("Run error = %v, want %v", err, streamErr)
	}
	if out.Usage != (llm.Usage{}) || out.CostNanoUSD != 0 || out.UnpricedSteps != 0 {
		t.Errorf("out = %+v, want zero usage, zero cost, zero unpriced steps", out)
	}
	ends := stepEnds(t, h)
	if len(ends) != 1 || ends[0] != (session.StepEndData{NoResponse: true}) {
		t.Errorf("step/end = %+v, want single StepEndData{NoResponse: true}", ends)
	}
}

// TestSettledUsageRecordedWhenDeepNestedAssistantMessageRejected verifies that
// a settled response whose session.AssistantMessage append is rejected by the
// privacy nesting limit (depth > 128) still records accurate Outcome totals and
// a StepEnd with NoResponse: false across priced, unpriced, and zero-usage
// steps, without appending orphan ToolResult events.
func TestSettledUsageRecordedWhenDeepNestedAssistantMessageRejected(t *testing.T) {
	const depth = 130
	deepArgs := json.RawMessage(strings.Repeat(`{"a":`, depth) + `1` + strings.Repeat(`}`, depth))
	settled := llm.Usage{InputTokens: 180, OutputTokens: 35, CacheReadTokens: 25, CacheWriteTokens: 10}
	priceOK := func(u llm.Usage) (int64, error) {
		return int64(u.InputTokens)*10 + int64(u.OutputTokens)*20, nil
	}
	priceErr := func(llm.Usage) (int64, error) {
		return 0, errors.New("model not in price table")
	}

	tests := []struct {
		name         string
		usage        llm.Usage
		price        func(llm.Usage) (int64, error)
		wantCost     int64
		wantUnpriced int
		wantPriced   bool
	}{
		{
			name:         "priced step",
			usage:        settled,
			price:        priceOK,
			wantCost:     180*10 + 35*20,
			wantUnpriced: 0,
			wantPriced:   true,
		},
		{
			name:         "unpriced step without price table",
			usage:        settled,
			price:        nil,
			wantCost:     0,
			wantUnpriced: 1,
			wantPriced:   false,
		},
		{
			name:         "unpriced step when pricer fails",
			usage:        settled,
			price:        priceErr,
			wantCost:     0,
			wantUnpriced: 1,
			wantPriced:   false,
		},
		{
			name:         "zero-usage settled step without price table",
			usage:        llm.Usage{},
			price:        nil,
			wantCost:     0,
			wantUnpriced: 1,
			wantPriced:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stream := &stubStream{
				response: llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: deepArgs},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      tc.usage,
				},
			}
			h := build(t, nil, func(c *Config) {
				c.Provider = &stubStreamProvider{stream: stream}
				c.Price = tc.price
			})
			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err == nil {
				t.Fatal("expected deep JSON nesting append error, got nil")
			}
			if !strings.Contains(err.Error(), "payload nesting exceeds 128") {
				t.Fatalf("Run error = %v, want payload nesting limit error", err)
			}
			if out.Usage != tc.usage {
				t.Errorf("out.Usage = %+v, want %+v", out.Usage, tc.usage)
			}
			if out.CostNanoUSD != tc.wantCost || out.UnpricedSteps != tc.wantUnpriced {
				t.Errorf("out.CostNanoUSD = %d (unpriced=%d), want %d (unpriced=%d)",
					out.CostNanoUSD, out.UnpricedSteps, tc.wantCost, tc.wantUnpriced)
			}
			if out.Steps != 0 || len(out.Final.Content) != 0 {
				t.Errorf("out.Steps = %d, out.Final = %+v; want 0 and empty when AssistantMessage append fails",
					out.Steps, out.Final)
			}

			for _, ev := range h.log.Events() {
				if ev.Type == session.AssistantMessage {
					t.Errorf("unexpected AssistantMessage event %d in log after rejected append", ev.Seq)
				}
				if ev.Type == session.ToolResult {
					t.Errorf("unexpected orphan ToolResult event %d in log after rejected AssistantMessage append", ev.Seq)
				}
			}

			ends := stepEnds(t, h)
			if len(ends) != 1 {
				t.Fatalf("got %d step/end events, want 1", len(ends))
			}
			wantEnd := session.StepEndData{
				Usage:                tc.usage,
				CostNanoUSD:          tc.wantCost,
				Priced:               tc.wantPriced,
				NoResponse:           false,
				EstimatedInputTokens: ends[0].EstimatedInputTokens,
				Provider:             "stub",
				Model:                "test-model",
			}
			if ends[0] != wantEnd {
				t.Errorf("step/end = %+v, want %+v", ends[0], wantEnd)
			}
		})
	}
}
