package bedrock

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestAdapterStreamSigV4AndToolUse(t *testing.T) {
	var gotAuth, gotDate, gotSHA, gotToken, gotPath string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotDate = r.Header.Get("X-Amz-Date")
		gotSHA = r.Header.Get("X-Amz-Content-Sha256")
		gotToken = r.Header.Get("X-Amz-Security-Token")
		gotPath = r.URL.Path

		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id": "msg_123",
			"type": "message",
			"role": "assistant",
			"stop_reason": "tool_use",
			"content": [
				{"type": "text", "text": "Checking files."},
				{"type": "tool_use", "id": "toolu_1", "name": "read_file", "input": {"path": "README.md"}}
			],
			"usage": {"input_tokens": 42, "output_tokens": 17}
		}`)
	}))
	defer srv.Close()

	env := map[string]string{
		"AWS_ACCESS_KEY_ID":     "AKIAIOSFODNN7EXAMPLE",
		"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		"AWS_SESSION_TOKEN":     "FwoGZXIvYXdzEBA",
	}
	fixedNow := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	adapter := New(Config{
		Region:   "us-west-2",
		Endpoint: srv.URL,
		Getenv:   func(k string) string { return env[k] },
		Now:      func() time.Time { return fixedNow },
	}, nil)

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:  "us.anthropic.claude-sonnet-4-6-v1",
		System: "Be concise.",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Hello"}}},
		},
		Tools: []llm.ToolSchema{
			{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var gotText strings.Builder
	for {
		ch, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		if ch.Kind == llm.ChunkText {
			gotText.WriteString(ch.Text)
		}
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260401/us-west-2/bedrock/aws4_request") {
		t.Fatalf("unexpected Authorization header: %q", gotAuth)
	}
	if gotDate != "20260401T120000Z" {
		t.Fatalf("unexpected X-Amz-Date: %q", gotDate)
	}
	if len(gotSHA) != 64 {
		t.Fatalf("expected 64-char sha256 hex, got %q", gotSHA)
	}
	if gotToken != "FwoGZXIvYXdzEBA" {
		t.Fatalf("unexpected X-Amz-Security-Token: %q", gotToken)
	}
	if gotPath != "/model/us.anthropic.claude-sonnet-4-6-v1/invoke" {
		t.Fatalf("unexpected path: %q", gotPath)
	}
	if gotBody["anthropic_version"] != AnthropicVersion {
		t.Fatalf("unexpected anthropic_version: %v", gotBody["anthropic_version"])
	}
	if gotText.String() != "Checking files." {
		t.Fatalf("unexpected streamed text: %q", gotText.String())
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("expected StopToolUse, got %q", resp.StopReason)
	}
	if len(resp.Message.ToolCalls()) != 1 || resp.Message.ToolCalls()[0].Name != "read_file" {
		t.Fatalf("unexpected tool calls: %+v", resp.Message.ToolCalls())
	}
	if resp.Usage.InputTokens != 42 || resp.Usage.OutputTokens != 17 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}
	if resp.Message.Provenance == nil || resp.Message.Provenance.Provider != Name {
		t.Fatalf("unexpected provenance: %+v", resp.Message.Provenance)
	}
}

func TestAdapterBearerTokenAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_b","type":"message","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":5,"output_tokens":2}}`)
	}))
	defer srv.Close()

	adapter := New(Config{
		Region:   "us-east-1",
		Endpoint: srv.URL,
		Getenv:   func(string) string { return "" },
	}, func() (credentials.Secret, error) {
		return credentials.NewSecret("brtk_test_secret", "AWS_BEARER_TOKEN_BEDROCK"), nil
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "ping"}}}},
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
	if gotAuth != "Bearer brtk_test_secret" {
		t.Fatalf("expected Bearer auth header, got %q", gotAuth)
	}
}
