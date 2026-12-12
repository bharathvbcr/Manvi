package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func TestCapabilityAndValidation(t *testing.T) {
	cap, ok := Capability(DefaultModel)
	if !ok {
		t.Fatalf("expected default model %q in catalogue", DefaultModel)
	}
	if cap.Provider != Name || !cap.SupportsTools || !cap.SupportsStreaming {
		t.Fatalf("unexpected capability: %+v", cap)
	}
	if _, ok := Capability("eu.anthropic.claude-3-7-sonnet-20250219-v1:0"); !ok {
		t.Fatal("expected cross-region inference profile ID to be accepted")
	}
	if _, ok := Capability("not a valid model"); ok {
		t.Fatal("expected invalid model ID with spaces to be rejected")
	}
	if !IsValidRegion("us-east-1") || !IsValidRegion("eu-central-1") {
		t.Fatal("expected valid AWS regions to pass")
	}
	if IsValidRegion("US_EAST_1") || IsValidRegion("bad region") || IsValidRegion("") {
		t.Fatal("expected invalid AWS regions to be rejected")
	}
}

func TestStreamWithSigV4AndEventStream(t *testing.T) {
	var gotAuth, gotAmzDate, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAmzDate = r.Header.Get("X-Amz-Date")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":12,"output_tokens":0}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello "}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Bedrock"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
			`{"type":"message_stop"}`,
		}
		for _, ev := range events {
			env, _ := json.Marshal(map[string]string{
				"bytes": base64.StdEncoding.EncodeToString([]byte(ev)),
			})
			_, _ = w.Write(encodeEventStreamFrame(env))
		}
	}))
	defer srv.Close()

	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) },
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var chunks []string
	for {
		ch, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		if ch.Kind == llm.ChunkText {
			chunks = append(chunks, ch.Text)
		}
	}
	if got := strings.Join(chunks, ""); got != "Hello Bedrock" {
		t.Fatalf("streamed text = %q, want %q", got, "Hello Bedrock")
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/20261211/us-east-1/bedrock/aws4_request,") {
		t.Fatalf("unexpected Authorization header: %q", gotAuth)
	}
	if gotAmzDate != "20261211T120000Z" {
		t.Fatalf("unexpected X-Amz-Date: %q", gotAmzDate)
	}
	if !strings.Contains(gotPath, "/invoke-with-response-stream") {
		t.Fatalf("unexpected path: %q", gotPath)
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if resp.StopReason != llm.StopEndTurn {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopEndTurn)
	}
	if resp.Usage.InputTokens != 12 || resp.Usage.OutputTokens != 4 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}

func TestEveryModelHasValidPricesAndAttemptGate(t *testing.T) {
	adapter := New(Config{Region: "us-east-1"}, nil)
	if !adapter.AttemptGateSupported() {
		t.Fatal("bedrock.Adapter must support the transport attempt gate")
	}
	for _, model := range Models() {
		p, ok := adapter.PriceOf(model)
		if !ok {
			t.Errorf("%s has no price entry", model)
			continue
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%s has invalid prices: %v", model, err)
		}
	}
	// Regional profiles (explicit and derived via prefix) must resolve cleanly.
	for _, model := range []string{
		"eu.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"apac.anthropic.claude-3-5-haiku-20241022-v1:0",
		"global.anthropic.claude-3-7-sonnet-20250219-v1:0",
	} {
		p, ok := adapter.PriceOf(model)
		if !ok {
			t.Errorf("regional profile %s has no price entry", model)
			continue
		}
		if err := p.Validate(); err != nil {
			t.Errorf("regional profile %s has invalid prices: %v", model, err)
		}
	}
	if _, ok := adapter.PriceOf("bedrock.unknown-model"); ok {
		t.Error("unknown model must not be priced")
	}
}

func TestBedrockCacheTokensAttemptGateAndPerAttemptSigV4Retry(t *testing.T) {
	var attempts atomic.Int32
	var dates []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		dates = append(dates, r.Header.Get("X-Amz-Date"))
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"throttled"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":500,"cache_creation_input_tokens":200,"cache_creation":{"ephemeral_1h_input_tokens":50}}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cached"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}`,
			`{"type":"message_stop"}`,
		}
		for _, ev := range events {
			env, _ := json.Marshal(map[string]string{
				"bytes": base64.StdEncoding.EncodeToString([]byte(ev)),
			})
			_, _ = w.Write(encodeEventStreamFrame(env))
		}
	}))
	defer srv.Close()

	var tick atomic.Int64
	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
		Now: func() time.Time {
			sec := tick.Add(1)
			return time.Date(2026, 12, 11, 12, 0, int(sec), 0, time.UTC)
		},
	}, nil)
	adapter.client.Retry.BaseDelay = time.Millisecond
	adapter.client.Retry.MaxDelay = 5 * time.Millisecond

	// Verify attempt gate fires once per HTTP attempt (2 attempts total).
	var gatedAttempts atomic.Int32
	ctx := transport.WithAttemptGate(context.Background(), func(_ context.Context, _ transport.AttemptInfo) (func(transport.AttemptResult) error, error) {
		gatedAttempts.Add(1)
		return func(transport.AttemptResult) error { return nil }, nil
	})

	stream, err := adapter.Stream(ctx, llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	for {
		if _, err := stream.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	_ = stream.Close()

	if attempts.Load() != 2 || gatedAttempts.Load() != 2 {
		t.Fatalf("attempts=%d gated=%d, want 2/2", attempts.Load(), gatedAttempts.Load())
	}
	if len(dates) != 2 || dates[0] == dates[1] {
		t.Fatalf("expected fresh SigV4 X-Amz-Date per attempt, got %v", dates)
	}
	// Total input = 100 uncached + 500 cache_read + 200 cache_write = 800.
	if resp.Usage.InputTokens != 800 || resp.Usage.OutputTokens != 25 ||
		resp.Usage.CacheReadTokens != 500 || resp.Usage.CacheWriteTokens != 200 ||
		resp.Usage.CacheWrite1hTokens != 50 {
		t.Fatalf("unexpected cache usage: %+v", resp.Usage)
	}

	// Verify budget.Provider admits and settles Bedrock under a spend cap.
	ledgerPath := filepath.Join(t.TempDir(), "budget.json")
	ledger, err := budget.OpenWithLimits(context.Background(), ledgerPath, budget.Limits{DailyNanoUSD: 10_000_000_000})
	if err != nil {
		t.Fatalf("OpenWithLimits: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}
	s2, err := metered.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "metered"}}},
		},
	})
	if err != nil {
		t.Fatalf("metered Bedrock Stream failed: %v", err)
	}
	for {
		if _, err := s2.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("metered Next failed: %v", err)
		}
	}
	r2, err := s2.Response()
	if err != nil {
		t.Fatalf("metered Response failed: %v", err)
	}
	_ = s2.Close()
	if r2.Usage.SettledCostNanoUSD <= 0 {
		t.Fatalf("expected positive settled cost for Bedrock under budget.Provider, got %+v", r2.Usage)
	}
}
