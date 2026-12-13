package local

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// TestLocalRecoversATextToolCall: a local server is only as good as the
// tool-call parser it was launched with, so text recovery stays on here even
// though the hosted providers sharing the wire have it off.
func TestLocalRecoversATextToolCall(t *testing.T) {
	text := "<tool_call>{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}</tool_call>"
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
	}))
	t.Cleanup(srv.Close)

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true, AssumeModelServed: true}, noCredential)
	stream, err := a.Stream(t.Context(), llm.Request{
		Model: "qwen-local",
		Tools: []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls()) != 1 || resp.Decoding.FallbackFormat == "" {
		t.Fatalf("calls=%d format=%q; local lost its text recovery", len(resp.Message.ToolCalls()), resp.Decoding.FallbackFormat)
	}
}

// TestLocalOllamaRecoversTextToolCallWithoutAssumeModelServed verifies that an
// explicitly configured Ollama chat model reporting ["completion"] without
// "tools" passes capability validation and recovers <tool_call> payloads via
// TextToolFallback without needing AssumeModelServed, while embedding models
// and operator-disabled tool settings remain rejected.
func TestLocalOllamaRecoversTextToolCallWithoutAssumeModelServed(t *testing.T) {
	const (
		chatModel  = "qwen-completion-only:7b"
		embedModel = "nomic-embed-text:latest"
	)
	text := "<tool_call>{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}</tool_call>"
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})

	var chatCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": chatModel, "object": "model"},
					{"id": embedModel, "object": "model"},
				},
			})
		case "/api/show":
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Model {
			case chatModel:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model_info":   map[string]any{"qwen2.context_length": 32768},
					"capabilities": []string{"completion"},
				})
			case embedModel:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model_info":   map[string]any{"nomic.context_length": 8192},
					"capabilities": []string{"embedding"},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/v1/chat/completions":
			chatCalls++
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, noCredential)
	stream, err := a.Stream(t.Context(), llm.Request{
		Model: chatModel,
		Tools: []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("Stream failed for completion-only Ollama model with TextToolFallback: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Message.ToolCalls()) != 1 || resp.Decoding.FallbackFormat == "" {
		t.Fatalf("calls=%d format=%q; expected TextToolFallback to recover the tool call", len(resp.Message.ToolCalls()), resp.Decoding.FallbackFormat)
	}
	if chatCalls != 1 {
		t.Fatalf("chatCalls = %d, want 1", chatCalls)
	}

	// Confirmed embedding model must still be rejected before hitting /v1/chat/completions.
	if _, err := a.Stream(t.Context(), llm.Request{
		Model: embedModel,
		Tools: []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}); err == nil {
		t.Fatal("Stream accepted a tool request for a confirmed embedding model")
	}

	// Operator-disabled tools must still be rejected before hitting /v1/chat/completions.
	disabled := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: false}, noCredential)
	if _, err := disabled.Stream(t.Context(), llm.Request{
		Model: chatModel,
		Tools: []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}); err == nil {
		t.Fatal("Stream accepted a tool request when Config.SupportsTools is false")
	}
	if chatCalls != 1 {
		t.Fatalf("chatCalls = %d, want 1; rejected requests must not reach /v1/chat/completions", chatCalls)
	}
}
