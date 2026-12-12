package bedrock

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func encodeConverseEvent(t *testing.T, eventType string, payload any) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal event %s: %v", eventType, err)
	}
	msg := eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue(eventType)},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
		},
		Payload: raw,
	}
	var buf bytes.Buffer
	if err := eventstream.NewEncoder().Encode(&buf, msg); err != nil {
		t.Fatalf("encode eventstream %s: %v", eventType, err)
	}
	return buf.Bytes()
}

func TestCapabilityAndGlobalNormalization(t *testing.T) {
	cap, ok := Capability(DefaultModel)
	if !ok {
		t.Fatalf("expected default model %q in catalogue", DefaultModel)
	}
	if cap.Provider != Name || !cap.SupportsTools || !cap.SupportsStreaming {
		t.Fatalf("unexpected capability: %+v", cap)
	}
	globalModel := "global.anthropic.claude-3-7-sonnet-20250219-v1:0"
	if norm := normalizeModelID(globalModel); norm != DefaultModel {
		t.Fatalf("normalizeModelID(%q) = %q, want %q", globalModel, norm, DefaultModel)
	}
	gCap, ok := Capability(globalModel)
	if !ok {
		t.Fatalf("expected global inference profile %q to be accepted", globalModel)
	}
	if !gCap.SupportsReasoning || gCap.MaxOutputTokens != 64000 || len(gCap.EffortLevels) != 3 {
		t.Fatalf("expected global profile to inherit catalogue capabilities, got %+v", gCap)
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

func TestConverseStreamFlexAndEffortSerialization(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.Header().Set("x-amzn-requestid", "req-flex-123")
		_, _ = w.Write(encodeConverseEvent(t, "messageStart", map[string]any{"role": "assistant"}))
		_, _ = w.Write(encodeConverseEvent(t, "contentBlockDelta", map[string]any{
			"contentBlockIndex": 0,
			"delta": map[string]any{
				"reasoningContent": map[string]any{"text": "thinking..."},
			},
		}))
		_, _ = w.Write(encodeConverseEvent(t, "contentBlockDelta", map[string]any{
			"contentBlockIndex": 1,
			"delta":             map[string]any{"text": "Hello "},
		}))
		_, _ = w.Write(encodeConverseEvent(t, "contentBlockDelta", map[string]any{
			"contentBlockIndex": 1,
			"delta":             map[string]any{"text": "Bedrock Flex"},
		}))
		_, _ = w.Write(encodeConverseEvent(t, "messageStop", map[string]any{
			"stopReason": "end_turn",
		}))
		_, _ = w.Write(encodeConverseEvent(t, "metadata", map[string]any{
			"usage": map[string]any{
				"inputTokens":           50,
				"outputTokens":          20,
				"totalTokens":           70,
				"cacheReadInputTokens":  900,
				"cacheWriteInputTokens": 150,
			},
		}))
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
		Model:       "global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		ServiceTier: llm.ServiceTierFlex,
		Effort:      "high",
		MaxTokens:   20000,
		System:      "You are a code reviewer.",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review this PR"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var textChunks, reasoningChunks []string
	for {
		ch, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		switch ch.Kind {
		case llm.ChunkText:
			textChunks = append(textChunks, ch.Text)
		case llm.ChunkReasoning:
			reasoningChunks = append(reasoningChunks, ch.Text)
		}
	}

	if got := strings.Join(textChunks, ""); got != "Hello Bedrock Flex" {
		t.Fatalf("streamed text = %q, want %q", got, "Hello Bedrock Flex")
	}
	if got := strings.Join(reasoningChunks, ""); got != "thinking..." {
		t.Fatalf("streamed reasoning = %q, want %q", got, "thinking...")
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIAEXAMPLE/") {
		t.Fatalf("unexpected SigV4 Authorization header: %q", gotAuth)
	}
	if !strings.HasSuffix(gotPath, "/converse-stream") {
		t.Fatalf("path = %q, want suffix /converse-stream", gotPath)
	}

	// Verify ServiceTier = flex.
	tierObj, _ := gotBody["serviceTier"].(map[string]any)
	if tierObj["type"] != "flex" {
		t.Fatalf("serviceTier = %#v, want type=flex", gotBody["serviceTier"])
	}

	// Verify Effort and Anthropic thinking in additionalModelRequestFields.
	addFields, _ := gotBody["additionalModelRequestFields"].(map[string]any)
	outCfg, _ := addFields["output_config"].(map[string]any)
	if outCfg["effort"] != "high" {
		t.Fatalf("additionalModelRequestFields.output_config = %#v, want effort=high", outCfg)
	}
	thinkingCfg, _ := addFields["thinking"].(map[string]any)
	if thinkingCfg["type"] != "enabled" || thinkingCfg["budget_tokens"] != float64(16384) {
		t.Fatalf("additionalModelRequestFields.thinking = %#v, want type=enabled budget_tokens=16384", thinkingCfg)
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if resp.StopReason != llm.StopEndTurn {
		t.Fatalf("StopReason = %q, want %q", resp.StopReason, llm.StopEndTurn)
	}
	// Whole prompt = 50 uncached + 900 cache read + 150 cache write = 1100.
	if resp.Usage.InputTokens != 1100 || resp.Usage.OutputTokens != 20 || resp.Usage.CacheReadTokens != 900 || resp.Usage.CacheWriteTokens != 150 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if resp.Usage.ServiceTier != llm.ServiceTierFlex {
		t.Fatalf("Usage.ServiceTier = %q, want %q", resp.Usage.ServiceTier, llm.ServiceTierFlex)
	}

	// Verify Flex pricing is 50% of standard.
	p, ok := adapter.PriceOf("global.anthropic.claude-3-7-sonnet-20250219-v1:0")
	if !ok {
		t.Fatal("missing price for global profile")
	}
	charge, err := p.Charge(resp.Usage)
	if err != nil {
		t.Fatalf("Charge failed: %v", err)
	}
	// Flex: 50*1500 + 900*150 + 150*1875 + 20*7500 = 75000 + 135000 + 281250 + 150000 = 641250
	if charge != 641_250 {
		t.Fatalf("Flex Charge = %d, want 641250", charge)
	}
}

func TestBearerTokenFallback(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "bedrock-bearer-secret-token")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")

	var gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		_, _ = w.Write(encodeConverseEvent(t, "contentBlockDelta", map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": "bearer ok"},
		}))
		_, _ = w.Write(encodeConverseEvent(t, "messageStop", map[string]any{"stopReason": "end_turn"}))
		_, _ = w.Write(encodeConverseEvent(t, "metadata", map[string]any{
			"usage": map[string]any{"inputTokens": 5, "outputTokens": 2, "totalTokens": 7},
		}))
	}))
	defer srv.Close()

	adapter := New(Config{
		Region:     "us-east-1",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream with bearer token failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
	}
	if gotAuth != "Bearer bedrock-bearer-secret-token" {
		t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer bedrock-bearer-secret-token")
	}
}

func TestStreamAttemptGateOnRetriesAndDenial(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n == 1 {
			w.Header().Set("x-amzn-requestid", "req-retry-1")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"transient overload"}`))
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.Header().Set("x-amzn-requestid", "req-retry-2")
		_, _ = w.Write(encodeConverseEvent(t, "contentBlockDelta", map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": "ok"},
		}))
		_, _ = w.Write(encodeConverseEvent(t, "messageStop", map[string]any{"stopReason": "end_turn"}))
		_, _ = w.Write(encodeConverseEvent(t, "metadata", map[string]any{
			"usage": map[string]any{"inputTokens": 10, "outputTokens": 2, "totalTokens": 12},
		}))
	}))
	defer srv.Close()

	adapter := New(Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
		MaxAttempts:     3,
		MaxDelay:        5 * time.Millisecond,
	}, nil)

	var mu sync.Mutex
	var gatedAttempts []int
	var results []transport.AttemptResult
	ctx := transport.WithAttemptGate(context.Background(), func(_ context.Context, info transport.AttemptInfo) (func(transport.AttemptResult) error, error) {
		mu.Lock()
		gatedAttempts = append(gatedAttempts, info.Number)
		mu.Unlock()
		return func(r transport.AttemptResult) error {
			mu.Lock()
			results = append(results, r)
			mu.Unlock()
			return nil
		}, nil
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
	if len(results) != 2 || results[0].State != transport.AttemptRejected || results[0].Status != http.StatusServiceUnavailable ||
		results[1].State != transport.AttemptAccepted || results[1].Status != http.StatusOK {
		t.Fatalf("unexpected attempt results: %+v", results)
	}

	// Now verify denial aborts immediately before HTTP I/O without retrying.
	attempts.Store(0)
	var gateCalls atomic.Int32
	deniedCtx := transport.WithAttemptGate(context.Background(), func(_ context.Context, _ transport.AttemptInfo) (func(transport.AttemptResult) error, error) {
		gateCalls.Add(1)
		return nil, budget.ErrExhausted
	})
	_, err = adapter.Stream(deniedCtx, llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "deny me"}}},
		},
	})
	if !errors.Is(err, budget.ErrExhausted) {
		t.Fatalf("expected budget.ErrExhausted, got %v", err)
	}
	if attempts.Load() != 0 {
		t.Fatalf("HTTP attempts = %d, want 0 after gate denial", attempts.Load())
	}
	if gateCalls.Load() != 1 {
		t.Fatalf("gateCalls = %d, want 1 (must not retry gate denials)", gateCalls.Load())
	}
}

func TestAdapterSatisfiesContractsAndPricer(t *testing.T) {
	adapter := New(Config{Region: "us-east-1"}, nil)

	var gated transport.AttemptGatedProvider = adapter
	if !gated.AttemptGateSupported() {
		t.Fatal("AttemptGateSupported() = false, want true")
	}
	var _ llm.BatchProvider = adapter
	var _ budget.UnbilledRejector = adapter
	var _ budget.MaxTokensReporter = adapter

	var pricer budget.Pricer = adapter
	for _, model := range []string{
		"anthropic.claude-3-7-sonnet-20250219-v1:0",
		"us.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"eu.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"apac.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"global.anthropic.claude-3-7-sonnet-20250219-v1:0",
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
		if _, err := p.RatesForTier(llm.ServiceTierFlex, 100); err != nil {
			t.Fatalf("PriceOf(%q) missing flex tier rates: %v", model, err)
		}
		if _, err := p.RatesForTier(llm.ServiceTierBatch, 100); err != nil {
			t.Fatalf("PriceOf(%q) missing batch tier rates: %v", model, err)
		}
	}

	if _, ok := pricer.PriceOf("anthropic.claude-unknown-99-v1:0"); ok {
		t.Fatal("PriceOf(unknown) = true, want false (fail closed)")
	}
	if _, ok := pricer.PriceOf("us.meta.llama3-70b-instruct-v1:0"); ok {
		t.Fatal("PriceOf(unpriced non-Claude model) = true, want false (fail closed)")
	}
}

func TestBatchLifecycleS3AndBedrockAndBudgetSettlement(t *testing.T) {
	var mu sync.Mutex
	s3Objects := map[string][]byte{}
	var createdJobReq map[string]any
	const jobARN = "arn:aws:bedrock:us-east-1:123456789012:model-invocation-job/job-42"

	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			s3Objects[key] = body
			mu.Unlock()
			w.Header().Set("ETag", `"etag-1"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if r.URL.Query().Get("list-type") == "2" {
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
  <Name>review-bucket</Name>
  <Prefix>outputs/</Prefix>
  <KeyCount>1</KeyCount>
  <IsTruncated>false</IsTruncated>
  <Contents>
    <Key>outputs/batch-input.jsonl.out</Key>
    <Size>256</Size>
  </Contents>
</ListBucketResult>`)
				return
			}
			mu.Lock()
			data, ok := s3Objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/jsonl")
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer s3Srv.Close()

	// Pre-seed the simulated Bedrock Batch output object in S3.
	s3Objects["review-bucket/outputs/batch-input.jsonl.out"] = []byte(
		`{"recordId":"pr-1","modelOutput":{"content":[{"type":"text","text":"LGTM 1"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":20}}}` + "\n" +
			`{"recordId":"pr-2","modelOutput":{"content":[{"type":"text","text":"LGTM 2"}],"stop_reason":"end_turn","usage":{"input_tokens":200,"output_tokens":40}}}` + "\n",
	)

	brSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/model-invocation-job":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &createdJobReq)
			_ = json.NewEncoder(w).Encode(map[string]any{"jobArn": jobARN})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/model-invocation-job/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jobArn":     jobARN,
				"jobName":    "pr-review-batch",
				"modelId":    DefaultModel,
				"roleArn":    "arn:aws:iam::123456789012:role/BedrockBatchRole",
				"status":     "Completed",
				"submitTime": "2026-12-12T10:00:00Z",
				"inputDataConfig": map[string]any{
					"s3InputDataConfig": map[string]any{"s3Uri": "s3://review-bucket/inputs/batch-input.jsonl"},
				},
				"outputDataConfig": map[string]any{
					"s3OutputDataConfig": map[string]any{"s3Uri": "s3://review-bucket/outputs/"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer brSrv.Close()

	adapter := New(Config{
		Region:          "us-east-1",
		BedrockEndpoint: brSrv.URL,
		S3Endpoint:      s3Srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      s3Srv.Client(),
	}, nil)

	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}

	job, err := metered.SubmitBatch(context.Background(), llm.BatchRequest{
		Model:     DefaultModel,
		JobName:   "pr-review-batch",
		InputURI:  "s3://review-bucket/inputs/batch-input.jsonl",
		OutputURI: "s3://review-bucket/outputs/",
		RoleARN:   "arn:aws:iam::123456789012:role/BedrockBatchRole",
		Items: []llm.BatchItem{
			{
				RecordID: "pr-1",
				Request: llm.Request{
					Model:     DefaultModel,
					Effort:    "medium",
					MaxTokens: 8192,
					Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review 1"}}}},
				},
			},
			{
				RecordID: "pr-2",
				Request: llm.Request{
					Model:     DefaultModel,
					MaxTokens: 4096,
					Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review 2"}}}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("SubmitBatch failed: %v", err)
	}
	if job.ID != jobARN || job.Status != llm.BatchStatusSubmitted {
		t.Fatalf("unexpected submitted job: %+v", job)
	}

	// Verify S3 uploaded JSONL contains effort & thinking on record pr-1.
	mu.Lock()
	uploaded := s3Objects["review-bucket/inputs/batch-input.jsonl"]
	mu.Unlock()
	if len(uploaded) == 0 {
		t.Fatal("expected JSONL input uploaded to S3")
	}
	sc := bufio.NewScanner(bytes.NewReader(uploaded))
	if !sc.Scan() {
		t.Fatal("missing first JSONL line")
	}
	var rec1 map[string]any
	if err := json.Unmarshal(sc.Bytes(), &rec1); err != nil {
		t.Fatalf("unmarshal uploaded JSONL line 1: %v", err)
	}
	if rec1["recordId"] != "pr-1" {
		t.Fatalf("recordId = %v, want pr-1", rec1["recordId"])
	}
	mi, _ := rec1["modelInput"].(map[string]any)
	outCfg, _ := mi["output_config"].(map[string]any)
	if outCfg["effort"] != "medium" {
		t.Fatalf("batch modelInput.output_config = %#v, want effort=medium", outCfg)
	}
	thinking, _ := mi["thinking"].(map[string]any)
	if thinking["type"] != "enabled" || thinking["budget_tokens"] != float64(4096) {
		t.Fatalf("batch modelInput.thinking = %#v, want type=enabled budget_tokens=4096", thinking)
	}

	// Poll status via GetBatch.
	polled, err := metered.GetBatch(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("GetBatch failed: %v", err)
	}
	if polled.Status != llm.BatchStatusCompleted {
		t.Fatalf("GetBatch status = %q, want %q", polled.Status, llm.BatchStatusCompleted)
	}

	// Fetch results and verify batch spend settled in budget.Ledger.
	res, err := metered.FetchBatchResults(context.Background(), polled)
	if err != nil {
		t.Fatalf("FetchBatchResults failed: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(res.Items))
	}
	if res.Usage.InputTokens != 300 || res.Usage.OutputTokens != 60 || res.Usage.ServiceTier != llm.ServiceTierBatch {
		t.Fatalf("unexpected aggregated batch usage: %+v", res.Usage)
	}
	// Batch rates for Claude 3.7 Sonnet: input=1500, output=7500.
	// 300*1500 + 60*7500 = 450000 + 450000 = 900000 nano-USD.
	const wantBatchCost = int64(900_000)
	if res.Usage.SettledCostNanoUSD != wantBatchCost {
		t.Fatalf("SettledCostNanoUSD = %d, want %d", res.Usage.SettledCostNanoUSD, wantBatchCost)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("ledger.Snapshot: %v", err)
	}
	if snap.SpentNanoUSD != wantBatchCost || len(snap.InFlight) != 0 {
		t.Fatalf("ledger snapshot = spent:%d in_flight:%d, want spent:%d in_flight:0",
			snap.SpentNanoUSD, len(snap.InFlight), wantBatchCost)
	}
}

func TestBedrockBudgetProviderFailClosedUnknownModelAndUnpricedTier(t *testing.T) {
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

	// "priority" tier is not published in pricing_catalog.json -> must fail closed before network I/O.
	_, err = metered.Stream(context.Background(), llm.Request{
		Model:       DefaultModel,
		ServiceTier: llm.ServiceTierPriority,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "unpriced service tier") {
		t.Fatalf("expected fail-closed unpriced service tier error, got %v", err)
	}
}
