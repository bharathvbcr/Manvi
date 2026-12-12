package budget_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

func TestHostAuthorizerForwardsServiceTier(t *testing.T) {
	var reserveTier, settleTier string
	auth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		switch op {
		case budget.OpBudgetReserve:
			reserveTier, _ = m["service_tier"].(string)
			return json.Unmarshal([]byte(`{"attempt_id":11,"reserved_nano_usd":1000}`), result)
		case budget.OpBudgetSettle:
			settleTier, _ = m["service_tier"].(string)
			return json.Unmarshal([]byte(`{"cost_nano_usd":500}`), result)
		default:
			return nil
		}
	}, time.Second)

	id, err := auth.Reserve(context.Background(), budget.ReserveRequest{
		Provider:     "bedrock",
		Model:        "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:  llm.ServiceTierFlex,
		PromptTokens: 100,
		OutputTokens: 50,
	})
	if err != nil || id != 11 {
		t.Fatalf("Reserve = (%d, %v), want (11, nil)", id, err)
	}
	u := llm.Usage{InputTokens: 100, OutputTokens: 50, ServiceTier: llm.ServiceTierFlex}
	cost, err := auth.Settle(context.Background(), budget.SettleRequest{
		AttemptID:     id,
		Provider:      "bedrock",
		Model:         "anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier:   llm.ServiceTierFlex,
		Usage:         u,
		ChargeNanoUSD: 500,
	})
	if err != nil || cost != 500 {
		t.Fatalf("Settle = (%d, %v), want (500, nil)", cost, err)
	}
	if reserveTier != "flex" || settleTier != "flex" {
		t.Fatalf("forwarded tiers = (%q, %q), want (\"flex\", \"flex\")", reserveTier, settleTier)
	}
	if got, ok := auth.SettledCost("anthropic.claude-3-7-sonnet-20250219-v1:0", u); !ok || got != 500 {
		t.Fatalf("SettledCost(flex) = (%d, %v), want (500, true)", got, ok)
	}
	// Different tier must not collide in SettledCost cache.
	if _, ok := auth.SettledCost("anthropic.claude-3-7-sonnet-20250219-v1:0", llm.Usage{InputTokens: 100, OutputTokens: 50}); ok {
		t.Fatal("SettledCost(default) collided with flex tier")
	}
}

func TestBudgetProviderFailsClosedOnUnpricedServiceTier(t *testing.T) {
	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	l, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 1_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	// Anthropic models in pricing_catalog.json have no flex tier_rates, so requesting flex must fail closed before HTTP.
	p := &budget.Provider{
		Inner:  anthropic.New(server.URL, adaptertest.Secret("sk-ant-test")),
		Ledger: l,
	}
	_, err = p.Stream(context.Background(), llm.Request{
		Model:       "claude-haiku-5-5",
		ServiceTier: llm.ServiceTierFlex,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil {
		t.Fatal("expected fail-closed error for unpriced service tier, got nil")
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("httpCalls = %d, want 0 (must fail closed before HTTP)", httpCalls.Load())
	}
}

func TestLedgerImplementsAuthorizer(t *testing.T) {
	var _ budget.Authorizer = (*budget.Ledger)(nil)
	var _ budget.Authorizer = (*budget.HostAuthorizer)(nil)
	var _ budget.CostReporter = (*budget.HostAuthorizer)(nil)
	var _ budget.CostReporter = (*budget.Provider)(nil)
}

func TestXAIAdapterSupportsAttemptGateAndMaxTokens(t *testing.T) {
	adapter := xai.New("http://127.0.0.1:1/v1", adaptertest.Secret("xai-test-key"))
	var gated transport.AttemptGatedProvider = adapter
	if !gated.AttemptGateSupported() {
		t.Fatal("xai.Adapter.AttemptGateSupported() = false, want true")
	}
	var reporter budget.MaxTokensReporter = adapter
	if got := reporter.AppliedMaxTokens(llm.Request{Model: "grok-4.6"}); got != xai.DefaultMaxTokens {
		t.Fatalf("AppliedMaxTokens(default) = %d, want %d", got, xai.DefaultMaxTokens)
	}
	if got := reporter.AppliedMaxTokens(llm.Request{Model: "grok-4.6", MaxTokens: 512}); got != 512 {
		t.Fatalf("AppliedMaxTokens(512) = %d, want 512", got)
	}
}

func TestHostAuthorizerMetersXAIAndSettlesHostCost(t *testing.T) {
	const xaiSSE = "" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"chatcmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200,\"total_tokens\":1200}}\n\n" +
		"data: [DONE]\n\n"

	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, xaiSSE)
	}))
	defer server.Close()

	var mu sync.Mutex
	var ops []string
	const hostComputedCost int64 = 6_000_000 // $0.006 from GitPulse models.dev
	auth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		mu.Lock()
		ops = append(ops, op)
		mu.Unlock()
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		switch op {
		case budget.OpBudgetReserve:
			var p map[string]any
			_ = json.Unmarshal(raw, &p)
			if p["provider"] != "xai" || p["model"] != "grok-4.6" {
				t.Errorf("unexpected reserve params: %s", string(raw))
			}
			return json.Unmarshal([]byte(`{"attempt_id":7,"reserved_nano_usd":50000000}`), result)
		case budget.OpBudgetTransportResult:
			return nil
		case budget.OpBudgetSettle:
			return json.Unmarshal([]byte(`{"cost_nano_usd":6000000}`), result)
		default:
			t.Errorf("unexpected host op %q", op)
			return nil
		}
	}, time.Second)

	p := &budget.Provider{
		Inner:      xai.New(server.URL, adaptertest.Secret("xai-test-key")),
		Authorizer: auth,
	}
	req := llm.Request{
		Model:    "grok-4.6",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	}
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	resp := drain(t, stream)
	if err := stream.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if httpCalls.Load() != 1 {
		t.Fatalf("httpCalls = %d, want 1", httpCalls.Load())
	}
	cost, ok := p.SettledCost("grok-4.6", resp.Usage)
	if !ok || cost != hostComputedCost {
		t.Fatalf("SettledCost = (%d, %v), want (%d, true)", cost, ok, hostComputedCost)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ops) != 3 || ops[0] != budget.OpBudgetReserve || ops[1] != budget.OpBudgetTransportResult || ops[2] != budget.OpBudgetSettle {
		t.Fatalf("ops = %v, want [budget.reserve budget.transport_result budget.settle]", ops)
	}
}

func TestHostAuthorizerRefusesBeforeNetworkIOOnCapExhausted(t *testing.T) {
	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	auth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		return &budget.HostRPCError{
			Code:    budget.ErrCodeBudgetExhausted,
			Message: "Daily AI spend cap reached ($25.00 / $25.00).",
		}
	}, time.Second)

	for _, tc := range []struct {
		name  string
		inner llm.Provider
		model string
	}{
		{"anthropic", anthropic.New(server.URL, adaptertest.Secret("sk-ant-test")), "claude-haiku-5-5"},
		{"gemini", gemini.New(server.URL, adaptertest.Secret("gem-test")), "gemini-3.8-flash"},
		{"xai", xai.New(server.URL, adaptertest.Secret("xai-test")), "grok-4.6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &budget.Provider{Inner: tc.inner, Authorizer: auth}
			req := llm.Request{
				Model:     tc.model,
				MaxTokens: 128,
				Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			}
			_, err := p.Stream(context.Background(), req)
			if !errors.Is(err, budget.ErrExhausted) {
				t.Fatalf("Stream error = %v, want budget.ErrExhausted", err)
			}
			if httpCalls.Load() != 0 {
				t.Fatalf("httpCalls = %d, want 0 (must abort before network I/O)", httpCalls.Load())
			}
		})
	}
}

func TestHostAuthorizerFailsClosedOnTimeout(t *testing.T) {
	var httpCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
	}))
	defer server.Close()

	auth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		<-ctx.Done()
		return ctx.Err()
	}, 30*time.Millisecond)

	p := &budget.Provider{
		Inner:      xai.New(server.URL, adaptertest.Secret("xai-test")),
		Authorizer: auth,
	}
	_, err := p.Stream(context.Background(), llm.Request{
		Model:    "grok-4.6",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stream error = %v, want context.DeadlineExceeded", err)
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("httpCalls = %d, want 0", httpCalls.Load())
	}
}

func TestHostAuthorizerRetainsOnEarlyClose(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	var retained atomic.Bool
	auth := budget.NewHostAuthorizer(func(ctx context.Context, op string, params any, result any) error {
		switch op {
		case budget.OpBudgetReserve:
			return json.Unmarshal([]byte(`{"attempt_id":42,"reserved_nano_usd":10000000}`), result)
		case budget.OpBudgetTransportResult:
			return nil
		case budget.OpBudgetRetain:
			retained.Store(true)
			return json.Unmarshal([]byte(`{"retained_nano_usd":10000000}`), result)
		default:
			return nil
		}
	}, time.Second)

	p := &budget.Provider{
		Inner:      xai.New(server.URL, adaptertest.Secret("xai-test")),
		Authorizer: auth,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := p.Stream(ctx, llm.Request{
		Model:    "grok-4.6",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	cancel()
	_ = stream.Close()
	if !retained.Load() {
		t.Fatal("expected budget.retain RPC on early stream close")
	}
}
