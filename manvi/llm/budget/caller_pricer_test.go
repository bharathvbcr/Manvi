package budget_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

type mapPricer map[string]budget.Prices

func (m mapPricer) PriceOf(model string) (budget.Prices, bool) {
	p, ok := m[model]
	return p, ok
}

const geminiTurnSSE = `event: interaction.created
data: {"event_type":"interaction.created"}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"done"}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":500,"total_cached_tokens":300,"total_output_tokens":40,"total_thought_tokens":10}}}

event: done
data: [DONE]

`

const xaiTurnSSE = `data: {"choices":[{"delta":{"content":"done"}}]}

data: {"choices":[{"delta":{},"finish_reason":"stop"}]}

data: {"choices":[],"usage":{"prompt_tokens":400,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":100}}}

data: [DONE]

`

func TestCallerSuppliedPricerMetersGemini(t *testing.T) {
	prices := budget.Prices{
		Rates: budget.Rates{Input: 500, Output: 2_000, CacheWrite: 500, CacheRead: 100},
	}
	pricer := mapPricer{
		"gemini-3.8-flash": prices,
		"gemini-3.7-flash": prices,
	}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, geminiTurnSSE)
	}))
	defer server.Close()

	l := ledger(t, 1_000_000_000)
	p := &budget.Provider{
		Inner:  gemini.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		Pricer: pricer,
	}

	// gemini-3.8-flash has MaxOutputTokens: 65_536 so MaxTokens: 0 is admitted.
	req38 := llm.Request{
		Model:    "gemini-3.8-flash",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	stream, err := p.Stream(context.Background(), req38)
	if err != nil {
		t.Fatalf("gemini-3.8-flash Stream failed: %v", err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	// 200 uncached input * 500 + 300 cached * 100 + (40 output + 10 thought) * 2000 = 100_000 + 30_000 + 100_000 = 230_000
	const wantCost = 200*500 + 300*100 + (40+10)*2_000
	s := snapshot(t, l)
	if calls.Load() != 1 || s.Settled != 1 || s.SpentNanoUSD != wantCost || len(s.InFlight) != 0 {
		t.Fatalf("calls=%d snapshot=%+v, want 1 settled turn costing %d", calls.Load(), s, wantCost)
	}

	// gemini-3.7-flash has ContextWindow > 0 and MaxOutputTokens == 0:
	// refused when MaxTokens is unset, admitted when req.MaxTokens > 0.
	req37NoCap := llm.Request{
		Model:    "gemini-3.7-flash",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	if _, err := p.Stream(context.Background(), req37NoCap); err == nil {
		t.Fatal("gemini-3.7-flash with MaxTokens == 0 was admitted without an output bound")
	}
	if calls.Load() != 1 {
		t.Fatal("unbounded gemini-3.7-flash request reached the server")
	}

	req37Capped := req37NoCap
	req37Capped.MaxTokens = 256
	stream2, err := p.Stream(context.Background(), req37Capped)
	if err != nil {
		t.Fatalf("gemini-3.7-flash with MaxTokens=256 failed: %v", err)
	}
	drain(t, stream2)
	if err := stream2.Close(); err != nil {
		t.Fatal(err)
	}
	s = snapshot(t, l)
	if calls.Load() != 2 || s.Settled != 2 || s.SpentNanoUSD != 2*wantCost || len(s.InFlight) != 0 {
		t.Fatalf("calls=%d snapshot=%+v, want 2 settled turns costing %d", calls.Load(), s, 2*wantCost)
	}
}

func TestCallerSuppliedPricerMetersXAI(t *testing.T) {
	prices := budget.Prices{
		Rates:             budget.Rates{Input: 1_000, Output: 5_000, CacheWrite: 1_000, CacheRead: 250},
		ReasoningInOutput: true,
	}
	pricer := mapPricer{"grok-4.6": prices}

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, xaiTurnSSE)
	}))
	defer server.Close()

	l := ledger(t, 1_000_000_000)
	p := &budget.Provider{
		Inner:  xai.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		Pricer: pricer,
	}

	// grok-4.6 has MaxOutputTokens == 0, so budget.Provider uses AppliedMaxTokens (8192 default).
	reqDefault := llm.Request{
		Model:    "grok-4.6",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	estDefault, err := p.Estimate(reqDefault)
	if err != nil {
		t.Fatalf("Estimate with default max tokens failed: %v", err)
	}
	reqExplicit := reqDefault
	reqExplicit.MaxTokens = 128
	estExplicit, err := p.Estimate(reqExplicit)
	if err != nil {
		t.Fatalf("Estimate with explicit max tokens failed: %v", err)
	}
	if estDefault <= estExplicit {
		t.Fatalf("default estimate %d <= explicit(128) estimate %d; want AppliedMaxTokens(8192) > 128", estDefault, estExplicit)
	}

	stream, err := p.Stream(context.Background(), reqDefault)
	if err != nil {
		t.Fatalf("grok-4.6 Stream failed: %v", err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	// 300 uncached * 1000 + 100 cached * 250 + 30 output * 5000 = 300_000 + 25_000 + 150_000 = 475_000
	const wantCost = 300*1_000 + 100*250 + 30*5_000
	s := snapshot(t, l)
	if calls.Load() != 1 || s.Settled != 1 || s.SpentNanoUSD != wantCost || len(s.InFlight) != 0 {
		t.Fatalf("calls=%d snapshot=%+v, want 1 settled turn costing %d", calls.Load(), s, wantCost)
	}
}

func TestCallerSuppliedPricerOverridesInnerAndForwardsPriceOf(t *testing.T) {
	custom := budget.Prices{
		Rates: budget.Rates{Input: 10, Output: 20, CacheWrite: 15, CacheRead: 5},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, turnSSE)
	}))
	defer server.Close()

	l := ledger(t, 1_000_000_000)
	p := &budget.Provider{
		Inner:  anthropic.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		Pricer: mapPricer{model: custom},
	}

	got, ok := p.PriceOf(model)
	if !ok || got != custom {
		t.Fatalf("PriceOf(%s) = %+v, %v; want custom %+v", model, got, ok, custom)
	}

	stream, err := p.Stream(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	// turnSSE: 200 fresh * 10 + 800 cached * 5 + 50 output * 20 = 2000 + 4000 + 1000 = 7000
	const wantCost = 200*10 + 800*5 + 50*20
	if s := snapshot(t, l); s.SpentNanoUSD != wantCost || s.Settled != 1 {
		t.Fatalf("snapshot = %+v, want spent %d from custom pricer", s, wantCost)
	}
}

func TestCallerSuppliedInvalidPricesFailClosedBeforeSending(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer server.Close()

	badCases := map[string]budget.Prices{
		"zero input":     {Rates: budget.Rates{Input: 0, Output: 100, CacheWrite: 100, CacheRead: 50}},
		"negative rate":  {Rates: budget.Rates{Input: -1, Output: 100, CacheWrite: 100, CacheRead: 50}},
		"zero cache":     {Rates: budget.Rates{Input: 100, Output: 100, CacheWrite: 0, CacheRead: 50}},
		"negative extra": {Rates: budget.Rates{Input: 100, Output: 100, CacheWrite: 100, CacheRead: 50}, SearchRequest: -1},
	}
	for name, prices := range badCases {
		t.Run(name, func(t *testing.T) {
			p := &budget.Provider{
				Inner:  gemini.New(server.URL, adaptertest.Secret("fixture-key")),
				Ledger: ledger(t, 1_000_000_000),
				Pricer: mapPricer{"gemini-3.8-flash": prices},
			}
			req := llm.Request{
				Model:    "gemini-3.8-flash",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			}
			if _, err := p.Estimate(req); err == nil {
				t.Fatalf("Estimate admitted invalid prices (%s)", name)
			}
			if _, err := p.Stream(context.Background(), req); err == nil {
				t.Fatalf("Stream admitted invalid prices (%s)", name)
			}
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("%d HTTP requests sent despite invalid caller prices", calls.Load())
	}
}

func TestUnpricedXAIAndLocalAdapterAreRefusedBeforeSending(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer server.Close()

	// xAI without Pricer must fail closed before sending.
	unpricedXAI := &budget.Provider{
		Inner:  xai.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: ledger(t, 1_000_000_000),
	}
	xaiReq := llm.Request{
		Model:    "grok-4.6",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	if _, err := unpricedXAI.Stream(context.Background(), xaiReq); err == nil {
		t.Fatal("unpriced xai.Adapter was admitted")
	}

	// local.Adapter must remain rejected even when caller supplies a valid Pricer.
	localAdapter := local.New(local.Config{
		BaseURL:         server.URL,
		ContextWindow:   32_768,
		MaxOutputTokens: 4_096,
	}, nil)
	meteredLocal := &budget.Provider{
		Inner:  localAdapter,
		Ledger: ledger(t, 1_000_000_000),
		Pricer: mapPricer{"local-model": {Rates: budget.Rates{Input: 100, Output: 100, CacheWrite: 100, CacheRead: 50}}},
	}
	localReq := llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	if _, err := meteredLocal.Stream(context.Background(), localReq); err == nil {
		t.Fatal("local.Adapter was admitted by budget.Provider")
	}
	if calls.Load() != 0 {
		t.Fatalf("%d HTTP requests sent for refused adapters", calls.Load())
	}
}

func TestGeminiUnbilledRejectionRefundsReservation(t *testing.T) {
	prices := budget.Prices{
		Rates: budget.Rates{Input: 500, Output: 2_000, CacheWrite: 500, CacheRead: 100},
	}
	l := ledger(t, 1_000_000_000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("retry-after", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"message":"rate limited","status":"RESOURCE_EXHAUSTED"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, geminiTurnSSE)
	}))
	defer server.Close()

	p := &budget.Provider{
		Inner:  gemini.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		Pricer: mapPricer{"gemini-3.8-flash": prices},
	}
	req := llm.Request{
		Model:    "gemini-3.8-flash",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}

	const wantCost = 200*500 + 300*100 + (40+10)*2_000
	s := snapshot(t, l)
	if calls.Load() != 2 || s.RefusedAttempts != 1 || s.RetainedAttempts != 0 || s.RetainedNanoUSD != 0 || s.CommittedNanoUSD() != wantCost {
		t.Fatalf("calls=%d snapshot=%+v; want 429 refunded and turn settled at %d", calls.Load(), s, wantCost)
	}
}

func TestXAIUnbilledRejectionRefundsReservation(t *testing.T) {
	prices := budget.Prices{
		Rates:             budget.Rates{Input: 1_000, Output: 5_000, CacheWrite: 1_000, CacheRead: 250},
		ReasoningInOutput: true,
	}
	l := ledger(t, 1_000_000_000)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("retry-after", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited","type":"rate_limit_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, xaiTurnSSE)
	}))
	defer server.Close()

	p := &budget.Provider{
		Inner:  xai.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		Pricer: mapPricer{"grok-4.6": prices},
	}
	req := llm.Request{
		Model:    "grok-4.6",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}

	const wantCost = 300*1_000 + 100*250 + 30*5_000
	s := snapshot(t, l)
	if calls.Load() != 2 || s.RefusedAttempts != 1 || s.RetainedAttempts != 0 || s.RetainedNanoUSD != 0 || s.CommittedNanoUSD() != wantCost {
		t.Fatalf("calls=%d snapshot=%+v; want 429 refunded and turn settled at %d", calls.Load(), s, wantCost)
	}
}

func TestGeminiInterruptedStreamTightensReservationViaUsageSoFar(t *testing.T) {
	prices := budget.Prices{
		Rates: budget.Rates{Input: 500, Output: 2_000, CacheWrite: 500, CacheRead: 100},
	}
	// Stream reports prompt usage on an interaction frame and then ends with a failed status.
	const failedWithUsage = `event: interaction.created
data: {"event_type":"interaction.created"}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"partial"}}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"status":"failed","usage":{"total_input_tokens":500,"total_cached_tokens":300,"total_output_tokens":10}}}

`
	l := ledger(t, 1_000_000_000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, failedWithUsage)
	}))
	defer server.Close()

	p := &budget.Provider{
		Inner:  gemini.New(server.URL, adaptertest.Secret("fixture-key")),
		Ledger: l,
		Pricer: mapPricer{"gemini-3.8-flash": prices},
	}
	req := llm.Request{
		Model:     "gemini-3.8-flash",
		MaxTokens: 100,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	stream, err := p.Stream(context.Background(), req)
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
		t.Fatal(err)
	}

	// 200 uncached * 500 + 300 cached * 100 + 100 allowed output * 2000 = 100_000 + 30_000 + 200_000 = 330_000
	const wantBound = 200*500 + 300*100 + 100*2_000
	s := snapshot(t, l)
	if s.Settled != 0 || s.RetainedAttempts != 1 || s.RetainedNanoUSD != wantBound || len(s.InFlight) != 0 {
		t.Fatalf("snapshot = %+v, want prompt-bounded retention %d", s, wantBound)
	}
}
