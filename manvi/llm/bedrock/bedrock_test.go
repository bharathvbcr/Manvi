package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestAdapterSatisfiesAttemptGatedAndPricer(t *testing.T) {
	adapter := New(Config{Region: "us-east-1"}, nil)

	var gated transport.AttemptGatedProvider = adapter
	if !gated.AttemptGateSupported() {
		t.Fatal("AttemptGateSupported() = false, want true")
	}

	var pricer budget.Pricer = adapter
	for _, model := range []string{
		"anthropic.claude-3-7-sonnet-20250219-v1:0",
		"us.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"eu.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"apac.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"anthropic.claude-3-5-sonnet-20241022-v2:0",
		"us.anthropic.claude-3-5-haiku-20241022-v1:0",
	} {
		p, ok := pricer.PriceOf(model)
		if !ok {
			t.Fatalf("PriceOf(%q) = false, want true", model)
		}
		if p.Rates.Input <= 0 || p.Rates.Output <= 0 {
			t.Fatalf("PriceOf(%q) returned non-positive rates: %+v", model, p)
		}
	}

	// Unknown Bedrock models must fail closed (return false).
	if _, ok := pricer.PriceOf("anthropic.claude-unknown-99-v1:0"); ok {
		t.Fatal("PriceOf(unknown) = true, want false (fail closed)")
	}
	if _, ok := pricer.PriceOf("us.meta.llama3-70b-instruct-v1:0"); ok {
		t.Fatal("PriceOf(unpriced non-Claude model) = true, want false (fail closed)")
	}
}

func TestEventStreamCacheTokensAndWholePrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":50,"cache_read_input_tokens":900,"cache_creation_input_tokens":150,"output_tokens":0}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cached"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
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
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "us.anthropic.claude-3-7-sonnet-20250219-v1:0",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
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
	// Whole prompt = 50 uncached + 900 cache read + 150 cache write = 1100.
	if resp.Usage.InputTokens != 1100 || resp.Usage.CacheReadTokens != 900 || resp.Usage.CacheWriteTokens != 150 || resp.Usage.OutputTokens != 20 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	p, ok := adapter.PriceOf("us.anthropic.claude-3-7-sonnet-20250219-v1:0")
	if !ok {
		t.Fatal("missing price")
	}
	charge, err := p.Charge(resp.Usage)
	if err != nil {
		t.Fatalf("Charge failed: %v", err)
	}
	// 50*3000 + 900*300 + 150*3750 + 20*15000 = 150000 + 270000 + 562500 + 300000 = 1282500
	if charge != 1_282_500 {
		t.Fatalf("Charge = %d, want 1282500", charge)
	}
}

func TestStreamAttemptGateAndSigV4ResignOnRetry(t *testing.T) {
	var attempts atomic.Int32
	var seenDates []string
	var seenAuths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		seenDates = append(seenDates, r.Header.Get("X-Amz-Date"))
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"transient overload"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":0}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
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

	var clockTick atomic.Int32
	baseTime := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
		Now: func() time.Time {
			step := clockTick.Add(1)
			return baseTime.Add(time.Duration(step) * time.Minute)
		},
	}, nil)
	adapter.client.Retry = transport.RetryPolicy{
		MaxAttempts: 2,
		BaseDelay:   time.Millisecond,
		MaxDelay:    time.Millisecond,
	}

	var gatedAttempts []int
	ctx := transport.WithAttemptGate(context.Background(), func(_ context.Context, info transport.AttemptInfo) (func(transport.AttemptResult) error, error) {
		gatedAttempts = append(gatedAttempts, info.Number)
		return func(transport.AttemptResult) error { return nil }, nil
	})

	stream, err := adapter.Stream(ctx, llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "retry me"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	_ = stream.Close()

	if len(gatedAttempts) != 2 || gatedAttempts[0] != 1 || gatedAttempts[1] != 2 {
		t.Fatalf("gatedAttempts = %v, want [1 2]", gatedAttempts)
	}
	if len(seenDates) != 2 || seenDates[0] == seenDates[1] {
		t.Fatalf("expected fresh X-Amz-Date on retry, got %v", seenDates)
	}
	if len(seenAuths) != 2 || seenAuths[0] == seenAuths[1] {
		t.Fatalf("expected fresh SigV4 Authorization on retry, got %v", seenAuths)
	}
}

func TestBedrockBudgetProviderFailClosedUnknownModel(t *testing.T) {
	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        "http://127.0.0.1:1",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
	}, nil)
	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}
	_, err = metered.Stream(context.Background(), llm.Request{
		Model: "anthropic.claude-unpriced-99-v1:0",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "no price") {
		t.Fatalf("expected fail-closed no price error, got %v", err)
	}
}

func TestEncodeAnthropicBedrockBodyCacheControlAndServiceTier(t *testing.T) {
	baseReq := llm.Request{
		Model:  DefaultModel,
		System: "You are an expert code reviewer.",
		Tools: []llm.ToolSchema{
			{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Name: "list_dir", Description: "List directory", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 1"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "reply 1"}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 2"}}},
		},
	}

	for _, tc := range []struct {
		name     string
		tier     string
		wantTier string
	}{
		{name: "empty default", tier: "", wantTier: ""},
		{name: "standard omitted", tier: llm.ServiceTierStandard, wantTier: ""},
		{name: "flex emitted", tier: llm.ServiceTierFlex, wantTier: "flex"},
		{name: "priority emitted", tier: llm.ServiceTierPriority, wantTier: "priority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := baseReq
			req.ServiceTier = tc.tier
			raw, err := encodeAnthropicBedrockBody(req, 1024)
			if err != nil {
				t.Fatalf("encodeAnthropicBedrockBody: %v", err)
			}
			var decoded struct {
				ServiceTier string `json:"serviceTier"`
				System      []struct {
					Type         string            `json:"type"`
					Text         string            `json:"text"`
					CacheControl map[string]string `json:"cache_control"`
				} `json:"system"`
				Tools []struct {
					Name         string            `json:"name"`
					CacheControl map[string]string `json:"cache_control"`
				} `json:"tools"`
				Messages []struct {
					Role    string           `json:"role"`
					Content []map[string]any `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			if decoded.ServiceTier != tc.wantTier {
				t.Fatalf("serviceTier = %q, want %q", decoded.ServiceTier, tc.wantTier)
			}
			if len(decoded.System) != 1 || decoded.System[0].Type != "text" || decoded.System[0].Text != req.System || decoded.System[0].CacheControl["type"] != "ephemeral" {
				t.Fatalf("unexpected system blocks: %+v", decoded.System)
			}
			if len(decoded.Tools) != 2 || decoded.Tools[0].CacheControl != nil || decoded.Tools[1].CacheControl["type"] != "ephemeral" {
				t.Fatalf("expected cache_control on last tool only, got: %+v", decoded.Tools)
			}
			if cc, _ := decoded.Messages[0].Content[0]["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
				t.Fatalf("expected rolling cache_control on previous user message: %+v", decoded.Messages[0])
			}
			if _, has := decoded.Messages[1].Content[0]["cache_control"]; has {
				t.Fatalf("unexpected cache_control on assistant message: %+v", decoded.Messages[1])
			}
			if cc, _ := decoded.Messages[2].Content[0]["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
				t.Fatalf("expected rolling cache_control on final message: %+v", decoded.Messages[2])
			}
		})
	}
}

func TestStreamRejectsBatchServiceTier(t *testing.T) {
	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        "http://127.0.0.1:1",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
	}, nil)
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:       DefaultModel,
		ServiceTier: "batch",
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "bedrockbatch") {
		t.Fatalf("expected error directing caller to bedrockbatch, got %v", err)
	}
}

func TestRejectionUnbilledRefundsAndRetainsThroughBudgetProvider(t *testing.T) {
	unbilled := []int{400, 401, 403, 404, 413, 429, 529}
	retained := []int{500, 504}

	for _, status := range unbilled {
		t.Run("refund_"+http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"rejected"}`))
			}))
			defer srv.Close()

			adapter := New(Config{
				Region:          "us-east-1",
				Endpoint:        srv.URL,
				AccessKeyID:     "AKIAEXAMPLE",
				SecretAccessKey: "secret-example-key",
				HTTPClient:      srv.Client(),
			}, nil)
			adapter.client.Retry.MaxAttempts = 1

			ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
			if err != nil {
				t.Fatal(err)
			}
			metered := &budget.Provider{Inner: adapter, Ledger: ledger}
			_, err = metered.Stream(context.Background(), llm.Request{
				Model:     DefaultModel,
				MaxTokens: 100,
				Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			})
			if err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			snap, err := ledger.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if snap.RetainedNanoUSD != 0 || snap.RetainedAttempts != 0 || snap.RefusedAttempts != 1 || len(snap.InFlight) != 0 {
				t.Fatalf("HTTP %d was not refunded: %+v", status, snap)
			}
		})
	}

	for _, status := range retained {
		t.Run("retain_"+http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"server failure"}`))
			}))
			defer srv.Close()

			adapter := New(Config{
				Region:          "us-east-1",
				Endpoint:        srv.URL,
				AccessKeyID:     "AKIAEXAMPLE",
				SecretAccessKey: "secret-example-key",
				HTTPClient:      srv.Client(),
			}, nil)
			adapter.client.Retry.MaxAttempts = 1

			ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
			if err != nil {
				t.Fatal(err)
			}
			metered := &budget.Provider{Inner: adapter, Ledger: ledger}
			_, err = metered.Stream(context.Background(), llm.Request{
				Model:     DefaultModel,
				MaxTokens: 100,
				Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			})
			if err == nil {
				t.Fatalf("expected error for HTTP %d", status)
			}
			snap, err := ledger.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if snap.RetainedNanoUSD <= 0 || snap.RetainedAttempts != 1 || snap.RefusedAttempts != 0 || len(snap.InFlight) != 0 {
				t.Fatalf("HTTP %d should retain reservation: %+v", status, snap)
			}
		})
	}
}

func TestEventStreamUsageSoFarTightensBudgetPartialBoundOnCancel(t *testing.T) {
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":40,"output_tokens":0}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`,
		}
		for _, ev := range events {
			env, _ := json.Marshal(map[string]string{
				"bytes": base64.StdEncoding.EncodeToString([]byte(ev)),
			})
			_, _ = w.Write(encodeEventStreamFrame(env))
		}
		if flusher != nil {
			flusher.Flush()
		}
		<-gate
	}))
	defer func() {
		close(gate)
		srv.Close()
	}()

	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
	}, nil)

	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := metered.Stream(ctx, llm.Request{
		Model:     DefaultModel,
		MaxTokens: 100,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	// Read first text chunk, which processes message_start first.
	ch, err := stream.Next()
	if err != nil || ch.Kind != llm.ChunkText || ch.Text != "partial" {
		t.Fatalf("Next = (%+v, %v), want partial text", ch, err)
	}

	reporter, ok := stream.(llm.UsageReporter)
	if !ok {
		t.Fatal("budgetStream does not implement llm.UsageReporter")
	}
	u, seen := reporter.UsageSoFar()
	if !seen || u.InputTokens != 50 || u.CacheReadTokens != 40 {
		t.Fatalf("UsageSoFar = (%+v, %v), want InputTokens=50 CacheReadTokens=40 seen=true", u, seen)
	}

	// Record worst-case reservation before cancellation.
	snapBefore, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	reservedBefore := snapBefore.InFlightNanoUSD()

	// Cancel mid-stream and close.
	cancel()
	_ = stream.Close()

	snapAfter, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Exact tightened bound: 10 uncached * 3000 + 40 cache_read * 300 + 100 max_tokens * 15000 = 30000 + 12000 + 1500000 = 1542000.
	const wantBound int64 = 10*3000 + 40*300 + 100*15000
	if snapAfter.RetainedNanoUSD != wantBound {
		t.Fatalf("RetainedNanoUSD = %d, want tightened bound %d (worst-case reservation was %d)",
			snapAfter.RetainedNanoUSD, wantBound, reservedBefore)
	}
	if snapAfter.RetainedNanoUSD >= reservedBefore {
		t.Fatalf("expected tightened bound %d < initial reservation %d", snapAfter.RetainedNanoUSD, reservedBefore)
	}
}

func TestBedrockFlexTierReservationAndSettlement(t *testing.T) {
	var gotServiceTier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ServiceTier string `json:"serviceTier"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotServiceTier = body.ServiceTier

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":400,"output_tokens":0}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"flex ok"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}`,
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
	}, nil)

	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}
	stream, err := metered.Stream(context.Background(), llm.Request{
		Model:       DefaultModel,
		ServiceTier: llm.ServiceTierFlex,
		MaxTokens:   100,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream flex: %v", err)
	}
	for {
		if _, err := stream.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	_ = stream.Close()

	if gotServiceTier != "flex" {
		t.Fatalf("wire serviceTier = %q, want flex", gotServiceTier)
	}
	// Flex rates for claude-3-7-sonnet: input=2400, cache_read=240, output=12000.
	// 100*2400 + 400*240 + 50*12000 = 240000 + 96000 + 600000 = 936000.
	const wantFlexCost int64 = 936_000
	if resp.Usage.SettledCostNanoUSD != wantFlexCost {
		t.Fatalf("SettledCostNanoUSD = %d, want %d", resp.Usage.SettledCostNanoUSD, wantFlexCost)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.SpentNanoUSD != wantFlexCost || snap.Settled != 1 {
		t.Fatalf("ledger snapshot = %+v, want SpentNanoUSD=%d Settled=1", snap, wantFlexCost)
	}
}
