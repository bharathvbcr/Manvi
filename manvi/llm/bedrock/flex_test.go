package bedrock

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

func TestGlobalProfileNormalizationAndCapability(t *testing.T) {
	models := []string{
		"global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"global.anthropic.claude-sonnet-4-20250514-v1:0",
		"global.anthropic.claude-opus-4-20250514-v1:0",
		"global.anthropic.claude-haiku-4-5-20251001-v1:0",
	}
	for _, m := range models {
		p, ok := PriceOf(m)
		if !ok {
			t.Fatalf("PriceOf(%q) = false, want true", m)
		}
		if p.TierRates.Flex.Input <= 0 || p.TierRates.Batch.Input <= 0 {
			t.Fatalf("PriceOf(%q) missing flex/batch tier rates: %+v", m, p.TierRates)
		}
		cap, ok := Capability(m)
		if !ok {
			t.Fatalf("Capability(%q) = false, want true", m)
		}
		if cap.Model != m {
			t.Fatalf("Capability(%q).Model = %q, want %q", m, cap.Model, m)
		}
	}

	cap37, ok := Capability("global.anthropic.claude-3-7-sonnet-20250219-v1:0")
	if !ok || !cap37.SupportsReasoning || len(cap37.EffortLevels) == 0 {
		t.Fatalf("expected global claude-3-7-sonnet to inherit reasoning capability and effort levels, got %+v", cap37)
	}
	if err := cap37.Validate(llm.Request{Model: cap37.Model, Effort: "high"}); err != nil {
		t.Fatalf("expected Effort=high to validate for global claude-3-7-sonnet: %v", err)
	}
}

func TestEffortThinkingSerialization(t *testing.T) {
	raw, err := EncodeAnthropicBedrockBody(llm.Request{
		Model:  "global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		Effort: "medium",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review this diff"}}},
		},
	}, 8192)
	if err != nil {
		t.Fatalf("EncodeAnthropicBedrockBody: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal encoded body: %v", err)
	}
	thinking, ok := body["thinking"].(map[string]any)
	if !ok {
		t.Fatalf("expected thinking object in encoded body, got %v", body["thinking"])
	}
	if thinking["type"] != "enabled" {
		t.Fatalf("thinking.type = %v, want enabled", thinking["type"])
	}
	if int(thinking["budget_tokens"].(float64)) != 4096 {
		t.Fatalf("thinking.budget_tokens = %v, want 4096", thinking["budget_tokens"])
	}

	// Verify budget_tokens is clamped below max_tokens for high effort when max_tokens is small.
	rawClamped, err := EncodeAnthropicBedrockBody(llm.Request{
		Model:  "global.anthropic.claude-3-7-sonnet-20250219-v1:0",
		Effort: "high",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	}, 8192)
	if err != nil {
		t.Fatalf("EncodeAnthropicBedrockBody clamped: %v", err)
	}
	var clampedBody map[string]any
	if err := json.Unmarshal(rawClamped, &clampedBody); err != nil {
		t.Fatalf("unmarshal clamped body: %v", err)
	}
	clampedThinking := clampedBody["thinking"].(map[string]any)
	if got := int(clampedThinking["budget_tokens"].(float64)); got >= 8192 || got < 1024 {
		t.Fatalf("clamped budget_tokens = %d, want in [1024, 8192)", got)
	}

	// Verify thinking is omitted when Effort is empty.
	rawNoEffort, err := EncodeAnthropicBedrockBody(llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	}, 8192)
	if err != nil {
		t.Fatalf("EncodeAnthropicBedrockBody no effort: %v", err)
	}
	var noEffortBody map[string]any
	if err := json.Unmarshal(rawNoEffort, &noEffortBody); err != nil {
		t.Fatalf("unmarshal no-effort body: %v", err)
	}
	if _, exists := noEffortBody["thinking"]; exists {
		t.Fatalf("expected thinking omitted when Effort is empty, got %v", noEffortBody["thinking"])
	}
}

func TestEventStreamHeaderParsing(t *testing.T) {
	frame := encodeEventStreamFrameWithHeaders(map[string]string{
		":message-type": "event",
		":event-type":   "contentBlockDelta",
		":content-type": "application/json",
	}, []byte(`{"delta":{"text":"hello"}}`))

	msg, err := readEventStreamMessage(bytes.NewReader(frame))
	if err != nil {
		t.Fatalf("readEventStreamMessage: %v", err)
	}
	if msg.Headers[":message-type"] != "event" || msg.Headers[":event-type"] != "contentBlockDelta" || msg.Headers[":content-type"] != "application/json" {
		t.Fatalf("unexpected headers: %+v", msg.Headers)
	}
	if string(msg.Payload) != `{"delta":{"text":"hello"}}` {
		t.Fatalf("unexpected payload: %q", string(msg.Payload))
	}
}

func TestConverseStreamFlexAndBudgetSettlement(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20)) // a request is a prompt; 16 MiB is past any this test sends
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		frames := []struct {
			event   string
			payload string
		}{
			{"messageStart", `{"role":"assistant"}`},
			{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"checking diff..."}}}`},
			{"contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"Looks good."}}`},
			{"contentBlockStart", `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"call_1","name":"approve"}}}`},
			{"contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"ok\":true}"}}}`},
			{"messageStop", `{"stopReason":"tool_use"}`},
			{"metadata", `{"usage":{"inputTokens":100,"outputTokens":40,"cacheReadInputTokens":200,"cacheWriteInputTokens":0},"serviceTier":{"type":"flex"}}`},
		}
		for _, f := range frames {
			_, _ = w.Write(encodeEventStreamFrameWithHeaders(map[string]string{
				":message-type": "event",
				":event-type":   f.event,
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
		Now:             func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
	}, nil)

	ledger, err := budget.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.json"), 10_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}

	model := "global.anthropic.claude-3-7-sonnet-20250219-v1:0"
	stream, err := metered.Stream(context.Background(), llm.Request{
		Model:       model,
		System:      "You are a code reviewer.",
		Effort:      "low",
		ServiceTier: llm.ServiceTierFlex,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Review PR #42"}}},
		},
		Tools: []llm.ToolSchema{
			{Name: "approve", Description: "Approve PR", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var reasoning, text strings.Builder
	for {
		ch, err := stream.Next()
		if err == io.EOF {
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
		}
	}

	if !strings.HasSuffix(gotPath, "/converse-stream") {
		t.Fatalf("request path = %q, want suffix /converse-stream", gotPath)
	}
	tierObj, ok := gotBody["serviceTier"].(map[string]any)
	if !ok || tierObj["type"] != "flex" {
		t.Fatalf("serviceTier = %v, want {type: flex}", gotBody["serviceTier"])
	}
	addFields, ok := gotBody["additionalModelRequestFields"].(map[string]any)
	if !ok {
		t.Fatalf("missing additionalModelRequestFields: %+v", gotBody)
	}
	thinkingObj, ok := addFields["thinking"].(map[string]any)
	if !ok || thinkingObj["type"] != "enabled" || int(thinkingObj["budget_tokens"].(float64)) != 1024 {
		t.Fatalf("unexpected thinking config: %+v", addFields["thinking"])
	}

	if reasoning.String() != "checking diff..." || text.String() != "Looks good." {
		t.Fatalf("streamed reasoning=%q text=%q", reasoning.String(), text.String())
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
	// Flex rates for claude-3-7-sonnet: input=2250, cache_read=225, output=11250
	// 100*2250 + 200*225 + 40*11250 = 225000 + 45000 + 450000 = 720000
	const wantCharge int64 = 720_000
	if resp.Usage.SettledCostNanoUSD != wantCharge {
		t.Fatalf("SettledCostNanoUSD = %d, want %d", resp.Usage.SettledCostNanoUSD, wantCharge)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.SpentNanoUSD != wantCharge || len(snap.InFlight) != 0 {
		t.Fatalf("ledger snapshot spent=%d in_flight=%d, want %d and 0", snap.SpentNanoUSD, len(snap.InFlight), wantCharge)
	}
}

func TestStreamRejectsBatchServiceTier(t *testing.T) {
	adapter := New(Config{Region: "us-east-1"}, nil)
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:       DefaultModel,
		ServiceTier: llm.ServiceTierBatch,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "batch/bedrock") {
		t.Fatalf("expected error directing batch requests to batch/bedrock, got %v", err)
	}
}
