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
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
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

func TestUnpricedProviderOrModelIsRefusedBeforeSending(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	// Gemini routes through the gate but publishes no prices.
	unpriced := &budget.Provider{Inner: gemini.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000_000_000)}
	req := request()
	req.Model = "gemini-3.7-flash"
	if _, err := unpriced.Stream(context.Background(), req); err == nil {
		t.Fatal("unpriced provider accepted")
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

type pricedOpenAICompat struct {
	*openaicompat.Adapter
}

func (*pricedOpenAICompat) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 100_000, MaxOutputTokens: 100}, true
}

func (*pricedOpenAICompat) AttemptGateSupported() bool { return true }

func (*pricedOpenAICompat) PriceOf(string) (budget.Prices, bool) {
	return budget.Prices{Rates: budget.Rates{Input: 10, Output: 20, CacheWrite: 10, CacheRead: 2}}, true
}

func TestBudgetStreamForwardsUsageSoFar(t *testing.T) {
	// Compile-time check that budget.UsageReporter is aliased to llm.UsageReporter.
	var _ = func(u *llm.UsageReporter) *budget.UsageReporter { return u }

	t.Run("anthropic", func(t *testing.T) {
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

		p := &budget.Provider{Inner: anthropic.New(server.URL, adaptertest.Secret("fixture-key")), Ledger: ledger(t, 1_000_000_000)}
		stream, err := p.Stream(context.Background(), request())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()

		for {
			if _, err := stream.Next(); err != nil {
				break
			}
		}
		reporter, ok := stream.(llm.UsageReporter)
		if !ok {
			t.Fatal("budgetStream does not implement llm.UsageReporter")
		}
		u, ok := reporter.UsageSoFar()
		if !ok || u.InputTokens != 1000 || u.CacheReadTokens != 800 {
			t.Fatalf("UsageSoFar() = (%+v, %v), want InputTokens=1000 CacheReadTokens=800, true", u, ok)
		}
	})

	t.Run("openaicompat", func(t *testing.T) {
		const cut = `data: {"choices":[{"delta":{"content":"The"}}],"usage":{"prompt_tokens":77,"completion_tokens":1}}` + "\n\n"
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, cut)
		}))
		defer server.Close()

		inner := &pricedOpenAICompat{Adapter: openaicompat.New(openaicompat.Options{
			Name:             "test-oai",
			BaseURL:          server.URL,
			DefaultMaxTokens: 100,
			Validate:         func(llm.Request) error { return nil },
			Header:           func() (http.Header, error) { return http.Header{}, nil },
		})}
		p := &budget.Provider{Inner: inner, Ledger: ledger(t, 1_000_000_000)}
		req := request()
		req.Model = "oai-model"
		stream, err := p.Stream(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()

		for {
			if _, err := stream.Next(); err != nil {
				break
			}
		}
		reporter, ok := stream.(llm.UsageReporter)
		if !ok {
			t.Fatal("budgetStream does not implement llm.UsageReporter")
		}
		u, ok := reporter.UsageSoFar()
		if !ok || u.InputTokens != 77 || u.OutputTokens != 1 {
			t.Fatalf("UsageSoFar() = (%+v, %v), want InputTokens=77 OutputTokens=1, true", u, ok)
		}
	})

	t.Run("inner without UsageReporter returns false", func(t *testing.T) {
		p := &budget.Provider{Inner: &deadlineProbe{}, Ledger: ledger(t, 1_000_000_000)}
		stream, err := p.Stream(context.Background(), request())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()

		reporter, ok := stream.(llm.UsageReporter)
		if !ok {
			t.Fatal("budgetStream does not implement llm.UsageReporter")
		}
		if u, ok := reporter.UsageSoFar(); ok || u != (llm.Usage{}) {
			t.Fatalf("UsageSoFar() = (%+v, %v), want zero usage and false", u, ok)
		}
	})
}

func TestSettledTurnAttachesAuthoritativeChargeAndMetadata(t *testing.T) {
	// Haiku 5.5 long prompt (>100k tokens): 120,000 total input (80,000 uncached +
	// 30,000 cache read + 10,000 cache write), 4,000 output, 2 web search requests.
	const haikuLongSearchSSE = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":80000,"cache_read_input_tokens":30000,"cache_creation_input_tokens":10000}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4000,"server_tool_use":{"web_search_requests":2}}}

event: message_stop
data: {"type":"message_stop"}

`
	// LongRates for claude-haiku-5-5: input 500, output 2500, cache_write 625, cache_read 50, search 10_000_000.
	const wantCharge int64 = 80_000*500 + 10_000*625 + 30_000*50 + 4_000*2_500 + 2*10_000_000

	l := ledger(t, 1_000_000_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, haikuLongSearchSSE)
	}))
	defer server.Close()

	p := &budget.Provider{
		Inner:  anthropic.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		TaskID: "task-provider-fallback",
	}
	req := llm.Request{
		Model:     "claude-haiku-5-5",
		MaxTokens: 4096,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "search"}}}},
	}
	ctx := budget.WithTaskID(context.Background(), "task-haiku-long-search")
	stream, err := p.Stream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	resp := drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}

	s := snapshot(t, l)
	if s.SpentNanoUSD != wantCharge {
		t.Fatalf("ledger SpentNanoUSD = %d, want %d", s.SpentNanoUSD, wantCharge)
	}
	if resp.Usage.SettledCostNanoUSD != s.SpentNanoUSD {
		t.Fatalf("SettledCostNanoUSD = %d, want ledger SpentNanoUSD %d", resp.Usage.SettledCostNanoUSD, s.SpentNanoUSD)
	}
	if resp.Usage.PricingSource != budget.PricingSourceManviBudget {
		t.Fatalf("PricingSource = %q, want %q", resp.Usage.PricingSource, budget.PricingSourceManviBudget)
	}
	if resp.Usage.WebSearchRequests != 2 {
		t.Fatalf("WebSearchRequests = %d, want 2", resp.Usage.WebSearchRequests)
	}
	if resp.Usage.TaskID != "task-haiku-long-search" {
		t.Fatalf("TaskID = %q, want %q", resp.Usage.TaskID, "task-haiku-long-search")
	}
}

type tieredProbe struct {
	client *transport.Client
	prices budget.Prices
	stream func() llm.Stream
}

func (*tieredProbe) Name() string { return "tiered-probe" }
func (*tieredProbe) Capability(m string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:        "tiered-probe",
		Model:           m,
		ContextWindow:   100_000,
		MaxOutputTokens: 1_000,
		ServiceTiers:    []string{llm.ServiceTierStandard, llm.ServiceTierFlex, llm.ServiceTierPriority},
	}, true
}
func (*tieredProbe) AttemptGateSupported() bool { return true }
func (p *tieredProbe) PriceOf(string) (budget.Prices, bool) {
	return p.prices, true
}
func (p *tieredProbe) PriceOfTier(_ string, tier string) (budget.Prices, bool) {
	return p.prices.ForTier(tier)
}
func (p *tieredProbe) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	resp, err := p.client.Post(ctx, "/invoke", map[string]string{"tier": req.ServiceTier})
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()
	return p.stream(), nil
}

type staticUsageStream struct {
	usage llm.Usage
	done  bool
}

func (s *staticUsageStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	s.done = true
	return llm.Chunk{Kind: llm.ChunkDone}, nil
}
func (s *staticUsageStream) Response() (llm.Response, error) {
	return llm.Response{StopReason: llm.StopEndTurn, Usage: s.usage}, nil
}
func (s *staticUsageStream) Close() error { return nil }

func TestTieredPricerReservesSettlesAndFailsClosedOnMissingTier(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := transport.New("tiered-probe", srv.URL, func() (http.Header, error) { return http.Header{}, nil })
	client.HTTP = srv.Client()

	inner := &tieredProbe{
		client: client,
		prices: budget.Prices{
			Rates: budget.Rates{Input: 3000, Output: 15000, CacheWrite: 3750, CacheRead: 300},
			TierRates: budget.TierRates{
				Flex: budget.Rates{Input: 2400, Output: 12000, CacheWrite: 3000, CacheRead: 240},
			},
		},
		stream: func() llm.Stream {
			return &staticUsageStream{usage: llm.Usage{InputTokens: 100, OutputTokens: 20}}
		},
	}

	l := ledger(t, 1_000_000_000)
	p := &budget.Provider{Inner: inner, Ledger: l}

	// 1. Missing tier ("priority") must fail closed at admission.
	_, err := p.Stream(context.Background(), llm.Request{
		Model:       "tiered-model",
		ServiceTier: llm.ServiceTierPriority,
		MaxTokens:   100,
	})
	if err == nil {
		t.Fatal("expected fail-closed refusal for tier without rates")
	}

	// 2. Flex tier reserves and settles at discounted flex rates.
	stream, err := p.Stream(context.Background(), llm.Request{
		Model:       "tiered-model",
		ServiceTier: llm.ServiceTierFlex,
		MaxTokens:   100,
	})
	if err != nil {
		t.Fatalf("Stream flex: %v", err)
	}
	resp := drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	// 100*2400 + 20*12000 = 240000 + 240000 = 480000.
	const wantFlex int64 = 480_000
	if resp.Usage.SettledCostNanoUSD != wantFlex {
		t.Fatalf("SettledCostNanoUSD = %d, want %d", resp.Usage.SettledCostNanoUSD, wantFlex)
	}
	if s := snapshot(t, l); s.SpentNanoUSD != wantFlex || s.Settled != 1 {
		t.Fatalf("snapshot = %+v, want SpentNanoUSD=%d Settled=1", s, wantFlex)
	}
}
