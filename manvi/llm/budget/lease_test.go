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
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

type leaseTestProvider struct {
	client     *transport.Client
	price      budget.Prices
	cap        llm.Capability
	usage      llm.Usage
	rejectCode int
	calls      *atomic.Int32
}

func newLeaseTestProvider(t *testing.T, usage llm.Usage, rejectCode int) *leaseTestProvider {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if rejectCode > 0 {
			w.WriteHeader(rejectCode)
			_, _ = w.Write([]byte("rejected"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	client := transport.New("bedrock", srv.URL, nil)
	client.Retry = transport.RetryPolicy{MaxAttempts: 1}

	return &leaseTestProvider{
		client: client,
		price: budget.Prices{
			Rates:             budget.Rates{Input: 1_000, Output: 5_000, CacheWrite: 1_250, CacheRead: 100},
			ReasoningInOutput: true,
		},
		cap: llm.Capability{
			Provider:        "bedrock",
			Model:           "us.anthropic.claude-haiku-4-5-20251001-v1:0",
			ContextWindow:   200_000,
			MaxOutputTokens: 64_000,
		},
		usage:      usage,
		rejectCode: rejectCode,
		calls:      &calls,
	}
}

func (p *leaseTestProvider) Name() string                                   { return "bedrock" }
func (p *leaseTestProvider) Capability(model string) (llm.Capability, bool) { return p.cap, true }
func (p *leaseTestProvider) PriceOf(model string) (budget.Prices, bool)     { return p.price, true }
func (p *leaseTestProvider) RejectionUnbilled(status int) bool              { return status == 429 || status == 403 }
func (p *leaseTestProvider) AttemptGateSupported() bool                     { return true }

func (p *leaseTestProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	resp, err := p.client.Post(ctx, "/converse-stream", map[string]string{"model": req.Model})
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()
	return &leaseTestStream{usage: p.usage}, nil
}

type leaseTestStream struct {
	usage llm.Usage
	done  bool
}

func (s *leaseTestStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	s.done = true
	return llm.Chunk{Kind: llm.ChunkText, Text: "ok"}, nil
}

func (s *leaseTestStream) Response() (llm.Response, error) {
	return llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}},
		StopReason: llm.StopEndTurn,
		Usage:      s.usage,
	}, nil
}

func (s *leaseTestStream) Close() error { return nil }

func TestLeaseCapHaltsAttemptsWhenReservationsReachBrokerLimit(t *testing.T) {
	// Charge per settled call = 5000*1000 + 1000*5000 = 10,000,000 nano-USD ($0.01).
	// Reservation per call with tiny JSON body (~55 bytes) + 4096 overhead = ~4151 tokens:
	// 4151 * 1250 + 200 * 5000 = ~6,188,750 nano-USD.
	// With a 15,000,000 nano-USD ($0.015) broker lease cap:
	// - First call reserves ~6.19M, settles at 10M (remaining = 5M).
	// - Second call needs ~6.19M > 5M remaining -> halted before reaching server!
	inner := newLeaseTestProvider(t, llm.Usage{InputTokens: 5_000, OutputTokens: 1_000}, 0)
	lease := budget.NewLeaseCap(15_000_000)
	provider := &budget.Provider{Inner: inner, LeaseCap: lease}

	req := llm.Request{
		Model:     "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		MaxTokens: 200,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	}

	stream, err := provider.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("first Stream failed unexpectedly: %v", err)
	}
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	if _, err := stream.Response(); err != nil {
		t.Fatalf("Response: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if got := lease.Committed(); got != 10_000_000 {
		t.Fatalf("lease.Committed() = %d, want 10000000", got)
	}
	if got := lease.Remaining(); got != 5_000_000 {
		t.Fatalf("lease.Remaining() = %d, want 5000000", got)
	}

	// Second call must be refused by LeaseCap without reaching the HTTP server.
	_, err = provider.Stream(context.Background(), req)
	if !errors.Is(err, budget.ErrExhausted) || !budget.IsLeaseCapExceeded(err) {
		t.Fatalf("second Stream error = %v, want ErrLeaseCapExceeded wrapping ErrExhausted", err)
	}
	if got := inner.calls.Load(); got != 1 {
		t.Fatalf("inner server calls = %d, want 1 (second attempt should have been halted)", got)
	}
}

func TestLeaseCapReleasesUnbilledRejectionsAndWorksWithLedger(t *testing.T) {
	inner := newLeaseTestProvider(t, llm.Usage{InputTokens: 1_000, OutputTokens: 100}, 429)

	ledgerPath := filepath.Join(t.TempDir(), "bedrock.json")
	ledger, err := budget.Open(context.Background(), ledgerPath, 100_000_000)
	if err != nil {
		t.Fatalf("Open ledger: %v", err)
	}
	lease := budget.NewLeaseCap(10_000_000)
	provider := &budget.Provider{Inner: inner, Ledger: ledger, LeaseCap: lease}

	req := llm.Request{
		Model:     "us.anthropic.claude-haiku-4-5-20251001-v1:0",
		MaxTokens: 200,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}}},
	}

	if _, err := provider.Stream(context.Background(), req); err == nil {
		t.Fatal("expected 429 rejection error")
	}
	if got := lease.Committed(); got != 0 {
		t.Fatalf("unbilled 429 rejection should release lease reservation; committed = %d", got)
	}
	if got := lease.Remaining(); got != 10_000_000 {
		t.Fatalf("lease.Remaining() = %d, want 10000000", got)
	}
}
