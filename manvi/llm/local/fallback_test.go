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

// TestCompletionOnlyOllamaModelUsesTextToolFallbackWithoutWireTools verifies
// that an Ollama model reporting ["completion"] succeeds when Config.SupportsTools
// is true, omits the wire "tools" array, injects tool schemas into the system
// prompt, and recovers <tool_call> blocks via TextToolFallback.
func TestCompletionOnlyOllamaModelUsesTextToolFallbackWithoutWireTools(t *testing.T) {
	const model = "gemma-chat:9b"
	text := "<tool_call>{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}</tool_call>"
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": text}, "finish_reason": "stop"}}})

	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": model}},
			})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"gemma.context_length": 65536},
				"parameters":   "num_ctx 32768",
				"capabilities": []string{"completion"},
			})
		case "/v1/chat/completions":
			if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Simulate an Ollama release that returns HTTP 400 if "tools" is sent
			// for a model without native tool support.
			if _, hasTools := received["tools"]; hasTools {
				http.Error(w, `{"error":"model does not support tools"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, noCredential)
	stream, err := a.Stream(t.Context(), llm.Request{
		Model:  model,
		System: "You are helpful.",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
		},
		Tools: []llm.ToolSchema{{
			Name:        "read_file",
			Description: "Read a file from disk.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		}},
	})
	if err != nil {
		t.Fatalf("Stream failed for completion-only Ollama model: %v", err)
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
	if _, hasTools := received["tools"]; hasTools {
		t.Fatalf("outbound JSON unexpectedly included wire tools: %v", received["tools"])
	}
	msgs, _ := received["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("expected system + user messages, got %d", len(msgs))
	}
	sysMsg, _ := msgs[0].(map[string]any)
	sysContent, _ := sysMsg["content"].(string)
	if sysMsg["role"] != "system" || !containsAll(sysContent, "You are helpful.", "<tool_call>", "read_file", "Read a file from disk.") {
		t.Fatalf("system message missing injected tool schema: %q", sysContent)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("recovered tool calls = %+v, want 1 read_file call", calls)
	}
	if resp.Decoding.FallbackFormat == "" {
		t.Fatal("expected non-empty FallbackFormat for text-recovered tool call")
	}

	// Operator Config.SupportsTools: false must still disable both native and
	// text-fallback tools.
	disabled := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: false}, noCredential)
	if _, err := disabled.Stream(t.Context(), llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file"}},
	}); err == nil {
		t.Fatal("Stream accepted tools despite Config.SupportsTools=false")
	}
}

// TestNativeToolsOllamaModelSendsWireTools verifies that an Ollama model
// reporting ["completion", "tools"] sends the native wire tools array and does
// not inject fallback tool instructions into the system prompt.
func TestNativeToolsOllamaModelSendsWireTools(t *testing.T) {
	const model = "qwen3:8b"
	frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{
		"delta": map[string]any{"content": "ok"}, "finish_reason": "stop"}}})

	var received map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": model}}})
		case "/api/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_info":   map[string]any{"qwen3.context_length": 65536},
				"capabilities": []string{"completion", "tools"},
			})
		case "/v1/chat/completions":
			_ = json.NewDecoder(r.Body).Decode(&received)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, noCredential)
	stream, err := a.Stream(t.Context(), llm.Request{
		Model:    model,
		System:   "Base system.",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	_ = stream.Close()

	wireTools, ok := received["tools"].([]any)
	if !ok || len(wireTools) != 1 {
		t.Fatalf("wire tools = %#v, want 1 native wire tool", received["tools"])
	}
	msgs, _ := received["messages"].([]any)
	sysMsg, _ := msgs[0].(map[string]any)
	if sysMsg["content"] != "Base system." {
		t.Fatalf("system prompt was modified for native-tools model: %q", sysMsg["content"])
	}
}

// TestEmbeddingOllamaModelRejectsToolRequests verifies that an embedding-only
// Ollama model is unusable, reports Embedding() == true, and rejects tool
// requests in Adapter.Stream.
func TestEmbeddingOllamaModelRejectsToolRequests(t *testing.T) {
	const model = "nomic-embed-text:latest"
	srv := ollamaServer(t, model, 8192, []string{"embedding"})

	a := New(Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, noCredential)
	dims := a.Dimensions(t.Context(), model)
	if !dims.Embedding() {
		t.Fatalf("dims.Embedding() = false, want true for [embedding]")
	}
	if (ServedModel{ID: model, Dimensions: dims}).Usable() {
		t.Fatal("ServedModel.Usable() = true, want false for embedding model")
	}
	if _, err := a.Stream(t.Context(), llm.Request{
		Model:    model,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file"}},
	}); err == nil {
		t.Fatal("Adapter.Stream accepted tool request for embedding-only model")
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !stringContains(s, sub) {
			return false
		}
	}
	return true
}

func stringContains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
