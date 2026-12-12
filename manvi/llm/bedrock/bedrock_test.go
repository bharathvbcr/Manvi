package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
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

func TestApplyAnthropicEventParsesCacheTokens(t *testing.T) {
	s := &eventStream{
		model:     DefaultModel,
		toolCalls: make(map[int]*pendingToolCall),
	}
	s.applyAnthropicEvent([]byte(`{
		"type": "message_start",
		"message": {
			"usage": {
				"input_tokens": 50,
				"output_tokens": 0,
				"cache_read_input_tokens": 900,
				"cache_creation_input_tokens": 150
			}
		}
	}`))
	if s.usage.CacheReadTokens != 900 || s.usage.CacheWriteTokens != 150 {
		t.Fatalf("after message_start: usage = %+v, want CacheRead=900 CacheWrite=150", s.usage)
	}

	s.applyAnthropicEvent([]byte(`{
		"type": "message_delta",
		"delta": {"stop_reason": "end_turn"},
		"usage": {
			"output_tokens": 25,
			"cache_read_input_tokens": 950,
			"cache_creation_input_tokens": 175
		}
	}`))
	if s.usage.OutputTokens != 25 || s.usage.CacheReadTokens != 950 || s.usage.CacheWriteTokens != 175 {
		t.Fatalf("after message_delta: usage = %+v, want Output=25 CacheRead=950 CacheWrite=175", s.usage)
	}

	resp, err := s.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	// Whole-prompt InputTokens = uncached (50) + cache read (950) + cache write (175) = 1175.
	if resp.Usage.InputTokens != 1175 || resp.Usage.OutputTokens != 25 ||
		resp.Usage.CacheReadTokens != 950 || resp.Usage.CacheWriteTokens != 175 {
		t.Fatalf("Response().Usage = %+v, want Input=1175 Output=25 CacheRead=950 CacheWrite=175", resp.Usage)
	}
}

func TestStreamWithCacheTokens(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":2000,"cache_creation_input_tokens":400}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cached"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}`,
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
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		_, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if resp.Usage.InputTokens != 2500 || resp.Usage.OutputTokens != 30 ||
		resp.Usage.CacheReadTokens != 2000 || resp.Usage.CacheWriteTokens != 400 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
}
