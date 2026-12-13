package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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

func TestGlobalProfileNormalizationAndCapabilities(t *testing.T) {
	const globalSonnet37 = "global.anthropic.claude-3-7-sonnet-20250219-v1:0"
	if got := normalizeModelID(globalSonnet37); got != "anthropic.claude-3-7-sonnet-20250219-v1:0" {
		t.Fatalf("normalizeModelID(%q) = %q, want %q", globalSonnet37, got, "anthropic.claude-3-7-sonnet-20250219-v1:0")
	}
	cap, ok := Capability(globalSonnet37)
	if !ok {
		t.Fatalf("Capability(%q) = false, want true", globalSonnet37)
	}
	if !cap.SupportsReasoning || cap.MaxOutputTokens != 64000 || len(cap.EffortLevels) != 3 {
		t.Fatalf("unexpected global capability: %+v", cap)
	}

	for _, model := range []string{
		"global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"global.anthropic.claude-3-5-sonnet-20241022-v2:0",
		"global.anthropic.claude-3-5-haiku-20241022-v1:0",
		"global.anthropic.claude-sonnet-4-20250514-v1:0",
		"global.anthropic.claude-opus-4-20250514-v1:0",
		"global.anthropic.claude-haiku-4-5-20251001-v1:0",
	} {
		p, ok := PriceOf(model)
		if !ok {
			t.Fatalf("PriceOf(%q) = false, want true", model)
		}
		if _, ok := p.TierRates[llm.ServiceTierFlex]; !ok {
			t.Fatalf("PriceOf(%q) missing flex tier rates", model)
		}
		if _, ok := p.TierRates[llm.ServiceTierBatch]; !ok {
			t.Fatalf("PriceOf(%q) missing batch tier rates", model)
		}
	}
}

func TestConverseStreamFlexTierAndEffortSerialization(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		frames := []struct {
			eventType string
			payload   string
		}{
			{"messageStart", `{"role":"assistant"}`},
			{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"checking diff..."}}}`},
			{"contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"Looks good."}}`},
			{"contentBlockStart", `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"toolu_1","name":"read_file"}}}`},
			{"contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"path\":\"a.go\"}"}}}`},
			{"contentBlockStop", `{"contentBlockIndex":2}`},
			{"messageStop", `{"stopReason":"tool_use"}`},
			{"metadata", `{"usage":{"inputTokens":100,"outputTokens":40,"cacheReadInputTokens":20,"cacheWriteInputTokens":10},"serviceTier":{"type":"flex"}}`},
		}
		for _, f := range frames {
			_, _ = w.Write(encodeEventStreamFrameWithHeaders(map[string]string{
				":message-type": "event",
				":event-type":   f.eventType,
				":content-type": "application/json",
			}, []byte(f.payload)))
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
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}

	const model = "global.anthropic.claude-3-7-sonnet-20250219-v1:0"
	stream, err := metered.Stream(context.Background(), llm.Request{
		Model:       model,
		System:      "You are a reviewer.",
		Effort:      "high",
		ServiceTier: llm.ServiceTierFlex,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Review PR"}}},
		},
		Tools: []llm.ToolSchema{
			{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var reasoning, text, toolArgs strings.Builder
	var sawToolStart, sawDone bool
	for {
		ch, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		switch ch.Kind {
		case llm.ChunkReasoning:
			reasoning.WriteString(ch.Text)
		case llm.ChunkText:
			text.WriteString(ch.Text)
		case llm.ChunkToolCallStart:
			sawToolStart = true
		case llm.ChunkToolCallDelta:
			toolArgs.WriteString(ch.ArgumentsRaw)
		case llm.ChunkDone:
			sawDone = true
		}
	}

	if !strings.HasSuffix(gotPath, "/converse-stream") {
		t.Fatalf("path = %q, want suffix /converse-stream", gotPath)
	}
	svcTier, _ := gotBody["serviceTier"].(map[string]any)
	if svcTier["type"] != "flex" {
		t.Fatalf("serviceTier = %#v, want {\"type\":\"flex\"}", gotBody["serviceTier"])
	}
	extra, _ := gotBody["additionalModelRequestFields"].(map[string]any)
	thinking, _ := extra["thinking"].(map[string]any)
	outputCfg, _ := extra["output_config"].(map[string]any)
	if thinking["type"] != "adaptive" || outputCfg["effort"] != "high" {
		t.Fatalf("additionalModelRequestFields = %#v, want thinking=adaptive and output_config.effort=high", extra)
	}
	if reasoning.String() != "checking diff..." || text.String() != "Looks good." || !sawToolStart || toolArgs.String() != `{"path":"a.go"}` || !sawDone {
		t.Fatalf("unexpected chunks: reasoning=%q text=%q toolStart=%v toolArgs=%q done=%v",
			reasoning.String(), text.String(), sawToolStart, toolArgs.String(), sawDone)
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
	}
	if resp.Usage.ServiceTier != llm.ServiceTierFlex {
		t.Fatalf("Usage.ServiceTier = %q, want %q", resp.Usage.ServiceTier, llm.ServiceTierFlex)
	}
	// Whole prompt = 100 uncached + 20 cache read + 10 cache write = 130.
	if resp.Usage.InputTokens != 130 || resp.Usage.OutputTokens != 40 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	// Flex rates for claude-3-7-sonnet: input=2250, cache_read=225, cache_write=2813, output=11250
	// 100*2250 + 20*225 + 10*2813 + 40*11250 = 225000 + 4500 + 28130 + 450000 = 707630
	if resp.Usage.SettledCostNanoUSD != 707_630 {
		t.Fatalf("SettledCostNanoUSD = %d, want 707630", resp.Usage.SettledCostNanoUSD)
	}
}

func TestConverseNonStreamingAndBedrockBodyEffort(t *testing.T) {
	var gotPath, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAccept = r.Header.Get("Accept")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"output":{"message":{"role":"assistant","content":[
				{"reasoningContent":{"reasoningText":{"text":"step 1"}}},
				{"text":"done"}
			]}},
			"stopReason":"end_turn",
			"usage":{"inputTokens":25,"outputTokens":10},
			"serviceTier":{"type":"flex"}
		}`))
	}))
	defer srv.Close()

	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
	}, nil)

	req := llm.Request{
		Model:       "global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		Effort:      "medium",
		ServiceTier: llm.ServiceTierFlex,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}
	resp, err := adapter.Converse(context.Background(), req)
	if err != nil {
		t.Fatalf("Converse failed: %v", err)
	}
	if !strings.HasSuffix(gotPath, "/converse") || gotAccept != "application/json" {
		t.Fatalf("path=%q accept=%q, want /converse and application/json", gotPath, gotAccept)
	}
	if resp.Usage.ServiceTier != llm.ServiceTierFlex || resp.Usage.InputTokens != 25 || resp.Usage.OutputTokens != 10 {
		t.Fatalf("unexpected converse usage: %+v", resp.Usage)
	}

	// Verify bedrockBody (used by InvokeModel and Batch JSONL) serializes Effort and thinking.
	rawBody, err := encodeAnthropicBedrockBody(req, 4096)
	if err != nil {
		t.Fatalf("encodeAnthropicBedrockBody: %v", err)
	}
	var bodyMap map[string]any
	if err := json.Unmarshal(rawBody, &bodyMap); err != nil {
		t.Fatalf("unmarshal bedrockBody: %v", err)
	}
	thinking, _ := bodyMap["thinking"].(map[string]any)
	outputCfg, _ := bodyMap["output_config"].(map[string]any)
	if thinking["type"] != "adaptive" || outputCfg["effort"] != "medium" {
		t.Fatalf("bedrockBody missing thinking/output_config: %s", string(rawBody))
	}
}
