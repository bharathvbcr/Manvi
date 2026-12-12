package budget_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

const model = "claude-opus-5-5"

func request() llm.Request {
	return llm.Request{Model: model, MaxTokens: 100, Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "test"}}}}}
}

// turnSSE is one answered turn: 1000 prompt tokens of which 800 were read
// from cache, 50 output tokens.
const turnSSE = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":200,"cache_read_input_tokens":800}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}

event: message_stop
data: {"type":"message_stop"}

`

// turnCost is turnSSE priced at Opus 5.5 rates: 200 fresh at 4000, 800 cached
// at 200, 50 output at 20000.
const turnCost = 200*4_000 + 800*200 + 50*20_000

func ledger(t *testing.T, limit int64) *budget.Ledger {
	t.Helper()
	l, err := budget.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), limit)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func snapshot(t *testing.T, l *budget.Ledger) budget.Snapshot {
	t.Helper()
	s, err := l.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func drain(t *testing.T, s llm.Stream) llm.Response {
	t.Helper()
	for {
		_, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.Response()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBudgetedAnthropicSettlesOnlyTheAttemptThatAnswered(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, turnSSE)
	}))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if calls.Load() != 2 || s.Settled != 1 || s.SpentNanoUSD != turnCost || s.RetainedAttempts != 1 || s.RetainedNanoUSD <= 0 || len(s.InFlight) != 0 {
		t.Fatalf("calls=%d snapshot=%+v, want one retained 503 and one settled turn of %d", calls.Load(), s, turnCost)
	}
}

func TestExhaustedBudgetRefusesBeforeAnythingIsSent(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000)}
	if _, err := p.Stream(context.Background(), request()); !errors.Is(err, budget.ErrExhausted) {
		t.Fatalf("error = %v, want ErrExhausted", err)
	}
	if calls.Load() != 0 {
		t.Fatal("a request the budget could not cover reached the server")
	}
}

func TestCancellationAfterAdmissionRetainsTheReservation(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-release }))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	_, err := p.Stream(ctx, request())
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if s := snapshot(t, l); s.RetainedAttempts != 1 || s.RetainedNanoUSD <= 0 || len(s.InFlight) != 0 {
		t.Fatalf("a cancelled sent attempt was refunded: %+v", s)
	}
}

func TestStreamClosedBeforeItsResponseRetainsTheReservation(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, turnSSE)
	}))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if s := snapshot(t, l); s.RetainedAttempts != 1 || s.Settled != 0 || len(s.InFlight) != 0 {
		t.Fatalf("an abandoned stream was not retained: %+v", s)
	}
}

func TestCancelledStreamDoesNotSettleUsage(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, turnSSE)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	stream, err := p.Stream(ctx, request())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := stream.Response(); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if s := snapshot(t, l); s.Settled != 0 || s.RetainedAttempts != 1 {
		t.Fatalf("cancelled stream settled usage: %+v", s)
	}
}

func TestUngatedProviderIsRefusedBeforeItConsumesATurn(t *testing.T) {
	inner := replay.New(replay.Fixture{Turns: []replay.Turn{{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "fixture"}}}}}})
	p := &budget.Provider{Inner: inner, Ledger: ledger(t, 1_000_000_000)}
	if _, err := p.Stream(context.Background(), request()); err == nil {
		t.Fatal("ungated provider accepted")
	}
	stream, err := inner.Stream(context.Background(), request())
	if err != nil {
		t.Fatal("budget wrapper already consumed the provider's turn: ", err)
	}
	defer func() { _ = stream.Close() }()
}

// unpricedGatedProvider declares AttemptGateSupported and model limits but
// omits budget.Pricer, exercising the unpriced-provider refusal independently
// of any real adapter's pricing table.
type unpricedGatedProvider struct{ calls atomic.Int32 }

func (*unpricedGatedProvider) Name() string { return "unpriced-stub" }
func (*unpricedGatedProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 100_000, MaxOutputTokens: 1_000}, true
}
func (*unpricedGatedProvider) AttemptGateSupported() bool { return true }
func (u *unpricedGatedProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	u.calls.Add(1)
	return nil, errors.New("unexpected Stream call on unpriced stub")
}

func TestUnpricedProviderOrModelIsRefusedBeforeSending(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()

	stub := &unpricedGatedProvider{}
	unpriced := &budget.Provider{Inner: stub, Ledger: ledger(t, 1_000_000_000)}
	if _, err := unpriced.Stream(context.Background(), request()); err == nil {
		t.Fatal("unpriced provider accepted")
	}
	if stub.calls.Load() != 0 {
		t.Fatal("unpriced provider Stream was called")
	}

	unpricedGemini := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000_000_000)}
	req := request()
	req.Model = "gemini-3.7-flash"
	if _, err := unpricedGemini.Stream(context.Background(), req); err == nil {
		t.Fatal("unpriced gemini model accepted")
	}

	unpricedXAI := &budget.Provider{Inner: xai.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000_000_000)}
	req = request()
	req.Model = "grok-4"
	if _, err := unpricedXAI.Stream(context.Background(), req); err == nil {
		t.Fatal("xai provider accepted")
	}

	unknown := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000_000_000)}
	req = request()
	req.Model = "claude-not-a-model"
	if _, err := unknown.Stream(context.Background(), req); err == nil {
		t.Fatal("unpriced model accepted")
	}
	if calls.Load() != 0 {
		t.Fatal("an unmeterable request reached the server")
	}
}

func TestProviderRequiresAContext(t *testing.T) {
	p := &budget.Provider{Inner: anthropic.New("", adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000_000_000)}
	var none context.Context
	if _, err := p.Stream(none, request()); err == nil {
		t.Fatal("missing context admitted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Stream(ctx, request()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// deadlineProbe is a gated, priced provider that records the context it is
// handed and makes no HTTP attempt.
type deadlineProbe struct{ hasDeadline bool }

func (*deadlineProbe) Name() string { return "probe" }
func (*deadlineProbe) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 1_000, MaxOutputTokens: 100}, true
}
func (*deadlineProbe) AttemptGateSupported() bool { return true }
func (*deadlineProbe) PriceOf(string) (budget.Prices, bool) {
	return budget.Prices{Rates: budget.Rates{Input: 1, Output: 1, CacheWrite: 1, CacheRead: 1}}, true
}
func (d *deadlineProbe) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_, d.hasDeadline = ctx.Deadline()
	return replay.New(replay.Fixture{Turns: []replay.Turn{{Message: llm.Message{Role: llm.RoleAssistant}}}}).Stream(ctx, req)
}

// A long reasoning turn routinely streams for minutes. The metering wrapper
// must not put a deadline on a stream the caller did not.
func TestMeteringImposesNoDeadlineOnTheStream(t *testing.T) {
	probe := &deadlineProbe{}
	p := &budget.Provider{Inner: probe, Ledger: ledger(t, 1_000_000_000)}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if probe.hasDeadline {
		t.Fatal("the budget wrapper bounded the stream with a deadline of its own")
	}
}

func TestMeteringKeepsTheInnerReplayRule(t *testing.T) {
	var p llm.Provider = &budget.Provider{Inner: anthropic.New("", adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1)}
	r, ok := p.(llm.ReasoningReplayer)
	if !ok {
		t.Fatal("the metered provider hides the inner provider's replay rule")
	}
	// A reasoning sibling is replayable under the anthropic rule (a switch is not
	// an edit; llm/anthropic.ReplayableOn says why) where the wrapper's own
	// same-model fallback would say no, so this pair tells the forwarded rule
	// from the fallback. A model that does not reason is not.
	if !r.ReplayableOn(model, model) || !r.ReplayableOn(model, "claude-sonnet-5-5") ||
		r.ReplayableOn(model, "claude-haiku-4-5") || r.ReplayableOn("", "") {
		t.Fatal("the metered provider answers differently from the anthropic rule")
	}
}

func TestARateLimitedAttemptIsNotCountedAsSpend(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("retry-after", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, turnSSE)
	}))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s := snapshot(t, l)
	if calls.Load() != 2 || s.RefusedAttempts != 1 || s.RetainedAttempts != 0 || s.CommittedNanoUSD() != turnCost {
		t.Fatalf("calls=%d snapshot=%+v; a 429 is refused before the model runs and must cost nothing", calls.Load(), s)
	}
}

// A turn cut off after message_start has a known prompt. Retaining its whole
// reservation — priced from the request's byte length at the cache-write rate
// — overstated a cached turn by two orders of magnitude.
func TestACutShortTurnIsBoundedByItsReportedPrompt(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	const cut = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":200,"cache_read_input_tokens":800}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, cut)
	}))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := stream.Next(); err != nil {
			break
		}
	}
	if _, err := stream.Response(); err == nil {
		t.Fatal("a truncated stream produced a response")
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// 200 fresh at 4000 + 800 cached at 200, plus all 100 allowed output tokens at 20000.
	const bound = 200*4_000 + 800*200 + 100*20_000
	if s := snapshot(t, l); s.RetainedNanoUSD != bound || s.RetainedAttempts != 1 || s.Settled != 0 {
		t.Fatalf("retained %+v, want the prompt-bounded %d", s, bound)
	}
}

// A stream that ends with no terminal event and no usage settles at the
// worst-case reservation: never zero, and never as a success.
func TestATruncatedStreamWithNoUsageKeepsTheWorstCaseReservation(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	const cut = `event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half an ans"}}

`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, cut)
	}))
	defer server.Close()
	p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	var streamErr error
	for {
		if _, streamErr = stream.Next(); streamErr != nil {
			break
		}
	}
	if streamErr == nil || errors.Is(streamErr, io.EOF) {
		t.Fatalf("truncation surfaced as %v, want a failure", streamErr)
	}
	if _, err := stream.Response(); err == nil {
		t.Fatal("a truncated stream produced a response")
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s := snapshot(t, l)
	if s.SpentNanoUSD != 0 || s.Settled != 0 || s.RetainedAttempts != 1 || s.RetainedNanoUSD <= 0 || len(s.InFlight) != 0 {
		t.Fatalf("snapshot = %+v, want the whole reservation retained and nothing settled", s)
	}
}

// An in-stream overloaded_error before any content is retried like the 529 it
// stands for, and the ledger keeps exactly one retained attempt for the
// refused one and settles only the attempt that answered.
func TestAnInStreamOverloadIsRetriedAndMeteredPerAttempt(t *testing.T) {
	l := ledger(t, 1_000_000_000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, turnSSE)
	}))
	defer server.Close()
	inner := anthropic.New(server.URL, adaptertest.Secret("fixture-key"))
	p := &budget.Provider{Inner: inner, Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if calls.Load() != 2 || s.Settled != 1 || s.SpentNanoUSD != turnCost || s.RetainedAttempts != 1 || len(s.InFlight) != 0 {
		t.Fatalf("calls=%d snapshot=%+v, want one retained refusal and one settled turn of %d", calls.Load(), s, turnCost)
	}
}

// twoPostProvider makes two gated POSTs before it returns a stream: the shape
// of an adapter that spends one request on a side call (a probe, a continuation
// fetch) before the request whose answer it streams. Both are accepted by the
// server, so both hold a reservation that only the budget wrapper can resolve.
type twoPostProvider struct {
	client *transport.Client
}

func (*twoPostProvider) Name() string { return "probe" }
func (*twoPostProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 100_000, MaxOutputTokens: 100}, true
}
func (*twoPostProvider) AttemptGateSupported() bool { return true }
func (*twoPostProvider) PriceOf(string) (budget.Prices, bool) {
	return budget.Prices{Rates: budget.Rates{Input: 1, Output: 1, CacheWrite: 1, CacheRead: 1}}, true
}
func (p *twoPostProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	for range 2 {
		resp, err := p.client.Post(ctx, "/v1/call", map[string]string{"k": "v"})
		if err != nil {
			return nil, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	return replay.New(replay.Fixture{Turns: []replay.Turn{{Message: llm.Message{Role: llm.RoleAssistant}, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}}}).Stream(ctx, req)
}

func TestSettlementKeepsEveryAdmittedAttemptOfAStreamCall(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		_, _ = io.WriteString(w, "{}")
	}))
	defer server.Close()
	l := ledger(t, 1_000_000_000)
	inner := &twoPostProvider{client: transport.New("probe", server.URL, func() (http.Header, error) { return http.Header{}, nil })}
	p := &budget.Provider{Inner: inner, Ledger: l}
	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	s := snapshot(t, l)
	if posts.Load() != 2 {
		t.Fatalf("setup: %d POSTs, want 2", posts.Load())
	}
	if len(s.InFlight) != 0 || s.Settled != 1 || s.RetainedAttempts != 1 || s.RetainedNanoUSD <= 0 {
		t.Fatalf("an earlier admitted attempt was left in flight: %+v", s)
	}
}

// geminiTurnSSE is one answered Gemini Interactions turn: 1000 input tokens of
// which 800 were read from cache, 40 output tokens, and 10 separate thought
// tokens.
const geminiTurnSSE = `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"done"}]}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":1000,"total_cached_tokens":800,"total_output_tokens":40,"total_thought_tokens":10}}}

event: done
data: [DONE]

`

func geminiRequest(modelName string) llm.Request {
	return llm.Request{
		Model:     modelName,
		MaxTokens: 100,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "test"}}}},
	}
}

func TestBudgetedGeminiAdmitsAndSettlesVerifiedModels(t *testing.T) {
	cases := []struct {
		model    string
		wantCost int64
	}{
		// 200 uncached*750 + 800 cached*75 + (40 output + 10 thought)*3750
		{model: "gemini-3.8-flash", wantCost: 200*750 + 800*75 + 50*3_750},
		// 200 uncached*1500 + 800 cached*75 + (40 output + 10 thought)*7500
		{model: "gemini-4-hydrogen", wantCost: 200*1_500 + 800*75 + 50*7_500},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			l := ledger(t, 1_000_000_000)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, geminiTurnSSE)
			}))
			defer server.Close()
			p := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
			stream, err := p.Stream(context.Background(), geminiRequest(tc.model))
			if err != nil {
				t.Fatal(err)
			}
			drain(t, stream)
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			s := snapshot(t, l)
			if s.Settled != 1 || s.SpentNanoUSD != tc.wantCost || s.RetainedAttempts != 0 || s.RetainedNanoUSD != 0 || len(s.InFlight) != 0 {
				t.Fatalf("snapshot = %+v, want settled=1 spent=%d retained=0", s, tc.wantCost)
			}
		})
	}
}

func TestBudgetedGeminiUnbilledRejectionsRefundReservations(t *testing.T) {
	const flashTurnCost = 200*750 + 800*75 + 50*3_750

	t.Run("429 refunded before retry succeeds", func(t *testing.T) {
		l := ledger(t, 1_000_000_000)
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.Header().Set("retry-after", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, geminiTurnSSE)
		}))
		defer server.Close()
		p := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
		stream, err := p.Stream(context.Background(), geminiRequest("gemini-3.8-flash"))
		if err != nil {
			t.Fatal(err)
		}
		drain(t, stream)
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		s := snapshot(t, l)
		if calls.Load() != 2 || s.RefusedAttempts != 1 || s.RetainedAttempts != 0 || s.RetainedNanoUSD != 0 || s.CommittedNanoUSD() != flashTurnCost {
			t.Fatalf("calls=%d snapshot=%+v; want 429 refunded and turn settled at %d", calls.Load(), s, flashTurnCost)
		}
	})

	t.Run("400 refunded without retaining", func(t *testing.T) {
		l := ledger(t, 1_000_000_000)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid_request","message":"bad input"}}`)
		}))
		defer server.Close()
		p := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
		if _, err := p.Stream(context.Background(), geminiRequest("gemini-3.8-flash")); err == nil {
			t.Fatal("HTTP 400 succeeded")
		}
		s := snapshot(t, l)
		if s.RefusedAttempts != 1 || s.RetainedAttempts != 0 || s.RetainedNanoUSD != 0 || s.SpentNanoUSD != 0 || len(s.InFlight) != 0 {
			t.Fatalf("snapshot = %+v; want 400 refunded with zero retained spend", s)
		}
	})

	t.Run("503 retains reservation", func(t *testing.T) {
		l := ledger(t, 1_000_000_000)
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, geminiTurnSSE)
		}))
		defer server.Close()
		p := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
		stream, err := p.Stream(context.Background(), geminiRequest("gemini-3.8-flash"))
		if err != nil {
			t.Fatal(err)
		}
		drain(t, stream)
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		s := snapshot(t, l)
		if calls.Load() != 2 || s.RefusedAttempts != 0 || s.RetainedAttempts != 1 || s.RetainedNanoUSD <= 0 || s.SpentNanoUSD != flashTurnCost {
			t.Fatalf("calls=%d snapshot=%+v; want 503 retained and turn settled at %d", calls.Load(), s, flashTurnCost)
		}
	})
}

func TestBudgetedGeminiPartialUsageBoundsFailedStream(t *testing.T) {
	t.Run("failed interaction with usage bounds retained spend", func(t *testing.T) {
		l := ledger(t, 1_000_000_000)
		const failedSSE = `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"half"}]}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"failed","usage":{"total_input_tokens":1000,"total_cached_tokens":800,"total_output_tokens":10}}}

event: done
data: [DONE]

`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, failedSSE)
		}))
		defer server.Close()
		p := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
		stream, err := p.Stream(context.Background(), geminiRequest("gemini-3.8-flash"))
		if err != nil {
			t.Fatal(err)
		}
		for {
			if _, err := stream.Next(); err != nil {
				break
			}
		}
		if _, err := stream.Response(); err == nil {
			t.Fatal("failed interaction produced a response")
		}
		if err := stream.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		// 200 uncached*750 + 800 cached*75 + 100 allowed output*3750.
		const wantBound = 200*750 + 800*75 + 100*3_750
		if s := snapshot(t, l); s.RetainedNanoUSD != wantBound || s.RetainedAttempts != 1 || s.Settled != 0 {
			t.Fatalf("snapshot = %+v, want prompt-bounded %d", s, wantBound)
		}
	})

	t.Run("truncated stream without usage keeps full reservation", func(t *testing.T) {
		l := ledger(t, 1_000_000_000)
		const cutSSE = `event: interaction.created
data: {"event_type":"interaction.created","interaction":{"status":"in_progress"}}

event: step.delta
data: {"event_type":"step.delta","step":{"type":"model_output","content":[{"type":"text","text":"half"}]}}

`
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, cutSSE)
		}))
		defer server.Close()
		p := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: l}
		stream, err := p.Stream(context.Background(), geminiRequest("gemini-3.8-flash"))
		if err != nil {
			t.Fatal(err)
		}
		for {
			if _, err := stream.Next(); err != nil {
				break
			}
		}
		if _, err := stream.Response(); err == nil {
			t.Fatal("truncated stream produced a response")
		}
		if err := stream.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		s := snapshot(t, l)
		if s.Settled != 0 || s.RetainedAttempts != 1 || s.RetainedNanoUSD <= 0 || len(s.InFlight) != 0 {
			t.Fatalf("snapshot = %+v, want full worst-case reservation retained", s)
		}
	})
}
