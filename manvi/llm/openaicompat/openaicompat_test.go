package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestOpenAICompatStreamingText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		events := []string{
			`data: {"choices":[{"delta":{"content":"Hello"}}]}`,
			`data: {"choices":[{"delta":{"content":" world!"}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: {"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		Name:     "test-provider",
		BaseURL:  server.URL,
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "test-model",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var chunks []llm.Chunk
	for {
		chunk, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		chunks = append(chunks, chunk)
	}

	if len(chunks) != 2 {
		t.Fatalf("expected 2 text chunks, got %d", len(chunks))
	}
	if chunks[0].Text != "Hello" || chunks[1].Text != " world!" {
		t.Errorf("unexpected chunks: %+v", chunks)
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if resp.Message.Text() != "Hello world!" {
		t.Errorf("expected 'Hello world!', got %q", resp.Message.Text())
	}
	if resp.StopReason != llm.StopEndTurn {
		t.Errorf("expected StopEndTurn, got %s", resp.StopReason)
	}
	if resp.Usage.InputTokens != 10 || resp.Usage.OutputTokens != 5 {
		t.Errorf("unexpected usage: %+v", resp.Usage)
	}
}

func TestOpenAICompatThinkTagExtraction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		events := []string{
			`data: {"choices":[{"delta":{"content":"<think>I should calculate 2+2"}}]}`,
			`data: {"choices":[{"delta":{"content":" which is 4</think>The answer is 4."}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		Name:     "local",
		BaseURL:  server.URL,
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "qwen-coder-r1",
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var textChunks, reasoningChunks []llm.Chunk
	for {
		chunk, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		if chunk.Kind == llm.ChunkReasoning {
			reasoningChunks = append(reasoningChunks, chunk)
		} else if chunk.Kind == llm.ChunkText {
			textChunks = append(textChunks, chunk)
		}
	}

	if len(reasoningChunks) == 0 {
		t.Fatal("expected reasoning chunks from <think> tags, got none")
	}
	if len(textChunks) == 0 {
		t.Fatal("expected text chunks, got none")
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}

	if resp.Message.Text() != "The answer is 4." {
		t.Errorf("expected visible text 'The answer is 4.', got %q", resp.Message.Text())
	}

	// Verify reasoning block in response message
	foundReasoning := false
	for _, b := range resp.Message.Content {
		if rb, ok := b.(llm.ReasoningBlock); ok {
			foundReasoning = true
			if !strings.Contains(rb.Text, "I should calculate 2+2 which is 4") {
				t.Errorf("unexpected reasoning text: %q", rb.Text)
			}
		}
	}
	if !foundReasoning {
		t.Fatal("expected ReasoningBlock in Message.Content, found none")
	}
}

func TestOpenAICompatToolCallWithMarkdownSanitizationAndSyntheticID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		// Model sends empty id and markdown-wrapped json with trailing comma
		events := []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"devcouncil_read_file","arguments":"` + "```json\\n{\\\"path\\\": \\\"main.go\\\",}\\n```" + `"}}]}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		Name:     "local",
		BaseURL:  server.URL,
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "local-coder",
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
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

	if resp.StopReason != llm.StopToolUse {
		t.Errorf("expected StopToolUse, got %s", resp.StopReason)
	}

	calls := resp.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(calls))
	}
	call := calls[0]
	if call.Name != "devcouncil_read_file" {
		t.Errorf("expected devcouncil_read_file, got %s", call.Name)
	}
	if call.ID == "" {
		t.Error("expected non-empty synthetic tool call ID")
	}

	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		t.Fatalf("tool call arguments are not valid json: %v (raw: %s)", err, string(call.Arguments))
	}
	if args["path"] != "main.go" {
		t.Errorf("expected path 'main.go', got %v", args["path"])
	}
}

func TestOpenAICompatSamplingParametersInWirePayload(t *testing.T) {
	var receivedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Bounded: a stub that reads whatever the client sends spends the
		// test process's memory at the client's discretion.
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&receivedBody)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	adapter := New(Options{
		Name:     "local",
		BaseURL:  server.URL,
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	temp := 0.2
	topP := 0.9
	minP := 0.05
	repPen := 1.1
	req := llm.Request{
		Model:             "qwen",
		Temperature:       &temp,
		TopP:              &topP,
		MinP:              &minP,
		RepetitionPenalty: &repPen,
		Stop:              []string{"<|im_end|>"},
	}

	stream, err := adapter.Stream(context.Background(), req)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		}
	}

	if receivedBody["temperature"] != 0.2 {
		t.Errorf("expected temperature 0.2, got %v", receivedBody["temperature"])
	}
	if receivedBody["top_p"] != 0.9 {
		t.Errorf("expected top_p 0.9, got %v", receivedBody["top_p"])
	}
	if receivedBody["min_p"] != 0.05 {
		t.Errorf("expected min_p 0.05, got %v", receivedBody["min_p"])
	}
	if receivedBody["repetition_penalty"] != 1.1 {
		t.Errorf("expected repetition_penalty 1.1, got %v", receivedBody["repetition_penalty"])
	}
	if _, present := receivedBody["keep_alive"]; present {
		t.Errorf("empty keep_alive was sent: %v", receivedBody["keep_alive"])
	}
}

func TestKeepAliveIsOmittedUnlessSet(t *testing.T) {
	adapter := New(Options{
		Name:     "local",
		BaseURL:  "http://127.0.0.1:11434/v1",
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})
	empty, err := adapter.buildRequest(llm.Request{Model: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "keep_alive") {
		t.Fatalf("empty keep_alive was encoded: %s", raw)
	}
	set, err := adapter.buildRequest(llm.Request{Model: "qwen", KeepAlive: "10m"})
	if err != nil {
		t.Fatal(err)
	}
	if set.KeepAlive != "10m" {
		t.Fatalf("keep_alive = %q", set.KeepAlive)
	}
	raw, err = json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"keep_alive":"10m"`) {
		t.Fatalf("keep_alive missing from %s", raw)
	}
}

func TestOllamaNumCtxIsGatedByOption(t *testing.T) {
	// Default SendOllamaNumCtx is false (xAI and standard OpenAI-compatible
	// adapters): options.num_ctx must never be emitted even if req.NumCtx > 0.
	plain := New(Options{
		Name:     "xai",
		BaseURL:  "https://api.x.ai/v1",
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})
	wire, err := plain.buildRequest(llm.Request{Model: "grok", NumCtx: 32768})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"options"`) || strings.Contains(string(raw), "num_ctx") {
		t.Fatalf("non-Ollama adapter emitted options/num_ctx: %s", raw)
	}

	// With SendOllamaNumCtx enabled, options.num_ctx is omitted when NumCtx <= 0
	// and emitted when NumCtx > 0.
	ollama := New(Options{
		Name:             "local",
		BaseURL:          "http://127.0.0.1:11434/v1",
		SendOllamaNumCtx: true,
		Validate:         func(req llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})
	unset, err := ollama.buildRequest(llm.Request{Model: "qwen"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(unset)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"options"`) || strings.Contains(string(raw), "num_ctx") {
		t.Fatalf("zero NumCtx emitted options/num_ctx: %s", raw)
	}
	set, err := ollama.buildRequest(llm.Request{Model: "qwen", NumCtx: 32768})
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"options":{"num_ctx":32768}`) {
		t.Fatalf("options.num_ctx missing from %s", raw)
	}
}

func TestOpenAICompatFragmentedThinkTagStreaming(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		// Split <think> and </think> across multiple SSE deltas
		events := []string{
			`data: {"choices":[{"delta":{"content":"<thi"}}]}`,
			`data: {"choices":[{"delta":{"content":"nk>Step 1: plan."}}]}`,
			`data: {"choices":[{"delta":{"content":" Step 2: verify.</thi"}}]}`,
			`data: {"choices":[{"delta":{"content":"nk>Done."}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		Name:     "local",
		BaseURL:  server.URL,
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{Model: "qwen-coder"})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var textParts, reasoningParts []string
	for {
		chunk, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
		if chunk.Kind == llm.ChunkReasoning {
			reasoningParts = append(reasoningParts, chunk.Text)
		} else if chunk.Kind == llm.ChunkText {
			textParts = append(textParts, chunk.Text)
		}
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}

	joinedReasoning := strings.Join(reasoningParts, "")
	if !strings.Contains(joinedReasoning, "Step 1: plan. Step 2: verify.") {
		t.Errorf("expected full reasoning, got %q", joinedReasoning)
	}
	if strings.Contains(resp.Message.Text(), "<think>") || strings.Contains(resp.Message.Text(), "</think>") {
		t.Errorf("think tags leaked into visible text: %q", resp.Message.Text())
	}
	if resp.Message.Text() != "Done." {
		t.Errorf("expected text 'Done.', got %q", resp.Message.Text())
	}
}

func TestOpenAICompatFallbackHermesToolCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		// Model outputs Hermes format inside content instead of tool_calls array
		events := []string{
			`data: {"choices":[{"delta":{"content":"I will read the file now.\n<tool_call>\n{\"name\": \"devcouncil_read_file\", \"arguments\": {\"path\": \"README.md\"}}\n</tool_call>"}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		TextToolFallback: true,
		Name:             "local",
		BaseURL:          server.URL,
		Validate:         func(req llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "qwen-coder",
		Tools: []llm.ToolSchema{{Name: "devcouncil_read_file"}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		}
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}

	if resp.StopReason != llm.StopToolUse {
		t.Errorf("expected StopToolUse, got %s", resp.StopReason)
	}

	calls := resp.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call extracted, got %d", len(calls))
	}
	if calls[0].Name != "devcouncil_read_file" {
		t.Errorf("expected devcouncil_read_file, got %s", calls[0].Name)
	}
	if !strings.Contains(string(calls[0].Arguments), "README.md") {
		t.Errorf("expected README.md in arguments, got %s", string(calls[0].Arguments))
	}
	if resp.Message.Text() != "I will read the file now." {
		t.Errorf("expected cleaned text, got %q", resp.Message.Text())
	}
}

func TestOpenAICompatFallbackMarkdownToolCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		events := []string{
			`data: {"choices":[{"delta":{"content":"Writing the patch:\n` + "```json\\n{\\n  \\\"name\\\": \\\"devcouncil_patch_file\\\",\\n  \\\"arguments\\\": {\\n    \\\"path\\\": \\\"foo.go\\\",\\n    \\\"target_content\\\": \\\"a\\\",\\n    \\\"replacement_content\\\": \\\"b\\\"\\n  }\\n}\\n```" + `"}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		TextToolFallback: true,
		Name:             "local",
		BaseURL:          server.URL,
		Validate:         func(req llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})

	// The offered set is the authority on what may be recovered, so the fixture
	// declares the tool it expects back. The point this test makes — that a
	// recovered name needs no "devcouncil_" prefix — is unchanged: any offered
	// name is accepted, whatever its shape.
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "qwen-coder",
		Tools: []llm.ToolSchema{{Name: "devcouncil_patch_file"}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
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

	if resp.StopReason != llm.StopToolUse {
		t.Errorf("expected StopToolUse, got %s", resp.StopReason)
	}

	calls := resp.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call extracted, got %d", len(calls))
	}
	if calls[0].Name != "devcouncil_patch_file" {
		t.Errorf("expected devcouncil_patch_file, got %s", calls[0].Name)
	}
	if resp.Message.Text() != "Writing the patch:" {
		t.Errorf("expected cleaned text, got %q", resp.Message.Text())
	}
}

func TestOpenAICompatFallbackArbitraryToolNameAndPythonLiterals(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		events := []string{
			`data: {"choices":[{"delta":{"content":"Invoking custom tool:\n` + "```json\\n{\\n  \\\"name\\\": \\\"read_custom_file\\\",\\n  \\\"arguments\\\": {\\n    \\\"path\\\": \\\"config.yaml\\\",\\n    \\\"enabled\\\": True,\\n    \\\"limit\\\": None,\\n    \\\"tags\\\": [\\\"v1\\\", \\\"v2\\\",]\\n  }\\n}\\n```" + `"}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		TextToolFallback: true,
		Name:             "local",
		BaseURL:          server.URL,
		Validate:         func(req llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})

	// The offered set is the authority on what may be recovered, so the fixture
	// declares the tool it expects back. The point this test makes — that a
	// recovered name needs no "devcouncil_" prefix — is unchanged: any offered
	// name is accepted, whatever its shape.
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "qwen-27b",
		Tools: []llm.ToolSchema{{Name: "read_custom_file"}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		}
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}

	if resp.StopReason != llm.StopToolUse {
		t.Errorf("expected StopToolUse, got %s", resp.StopReason)
	}

	calls := resp.Message.ToolCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 tool call extracted, got %d", len(calls))
	}
	if calls[0].Name != "read_custom_file" {
		t.Errorf("expected read_custom_file, got %s", calls[0].Name)
	}

	var parsed struct {
		Path    string   `json:"path"`
		Enabled bool     `json:"enabled"`
		Limit   *int     `json:"limit"`
		Tags    []string `json:"tags"`
	}
	if err := json.Unmarshal(calls[0].Arguments, &parsed); err != nil {
		t.Fatalf("failed to decode repaired JSON arguments: %v (raw: %s)", err, string(calls[0].Arguments))
	}
	if !parsed.Enabled || parsed.Limit != nil || len(parsed.Tags) != 2 || parsed.Tags[1] != "v2" {
		t.Errorf("unexpected parsed arguments: %+v", parsed)
	}
}

func TestOpenAICompatMultipleFallbackToolCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		events := []string{
			`data: {"choices":[{"delta":{"content":"Reading two files:\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"a.go\"}}\n</tool_call>\n<tool_call>\n{\"name\": \"read_file\", \"arguments\": {\"path\": \"b.go\"}}\n</tool_call>"}}]}`,
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		TextToolFallback: true,
		Name:             "local",
		BaseURL:          server.URL,
		Validate:         func(req llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})

	// The request carries the tool it is about to recover a call to. A real
	// request always does, and the offered set is what the recovery is checked
	// against — a call naming a tool that was never offered is prose, not a
	// call, so a fixture that omits Tools would be testing a request no caller
	// makes.
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: "qwen-27b",
		Tools: []llm.ToolSchema{{Name: "read_file"}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		}
	}

	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}

	calls := resp.Message.ToolCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 tool calls extracted, got %d", len(calls))
	}
	if calls[0].Name != "read_file" || !strings.Contains(string(calls[0].Arguments), "a.go") {
		t.Errorf("unexpected first tool call: %+v", calls[0])
	}
	if calls[1].Name != "read_file" || !strings.Contains(string(calls[1].Arguments), "b.go") {
		t.Errorf("unexpected second tool call: %+v", calls[1])
	}
}

func TestSanitizeJSONArgumentsAdversarial(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "already valid",
			input:    `{"a": 1, "b": "hello"}`,
			expected: `{"a": 1, "b": "hello"}`,
		},
		{
			name:     "markdown code block",
			input:    "```json\n{\"a\": 1, \"b\": 2}\n```",
			expected: `{"a": 1, "b": 2}`,
		},
		{
			name:     "trailing commas",
			input:    `{"a": 1, "items": [1, 2, ], }`,
			expected: `{"a": 1, "items": [1, 2 ] }`,
		},
		{
			name:     "python literals",
			input:    `{"active": True, "missing": None, "off": False}`,
			expected: `{"active": true, "missing": null, "off": false}`,
		},
		{
			name:     "python literals not replaced inside string values",
			input:    `{"name": "True is True", "flag": True}`,
			expected: `{"name": "True is True", "flag": true}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeJSONArguments(tc.input)
			if !json.Valid(got) {
				t.Fatalf("sanitizeJSONArguments produced invalid JSON: %s", string(got))
			}
			var gotObj, expObj any
			if err := json.Unmarshal(got, &gotObj); err != nil {
				t.Fatalf("unmarshal got: %v", err)
			}
			if err := json.Unmarshal([]byte(tc.expected), &expObj); err != nil {
				t.Fatalf("unmarshal expected: %v", err)
			}
		})
	}
}

// TestAStringErrorFieldDoesNotAbandonTheStream is the regression test for a
// lost turn.
//
// OpenAI documents `error` as an object with a message. Several local servers
// send a bare string instead. The strict struct could not decode that, the
// chunk was reported as undecodable, and the whole stream was abandoned — a
// real ten-minute agent turn died that way, on a message the server was only
// reporting in passing.
func TestAStringErrorFieldDoesNotAbandonTheStream(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame string
		want  string
	}{
		{"bare string", `data: {"error":"model is overloaded"}`, "model is overloaded"},
		{"documented object", `data: {"error":{"message":"bad request","code":400}}`, "bad request"},
		{"object with no message", `data: {"error":{"code":500}}`, "code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.frame + "\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer server.Close()

			adapter := New(Options{
				Name:     "test-provider",
				BaseURL:  server.URL,
				Validate: func(req llm.Request) error { return nil },
				Header:   func() (http.Header, error) { return http.Header{}, nil },
			})

			// An error chunk that is the first thing on the wire is now judged
			// when the stream opens (see preflight), so it may surface from
			// Stream itself rather than from Next; either is the error
			// surfacing, and the assertions below hold for both.
			var failure error
			stream, err := adapter.Stream(context.Background(), llm.Request{
				Model: "m",
				Messages: []llm.Message{{
					Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}},
				}},
			})
			if err != nil {
				failure = err
			} else {
				defer func() { _ = stream.Close() }()
				for {
					_, err := stream.Next()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						failure = err
						break
					}
				}
			}
			if failure == nil {
				t.Fatal("an error frame must surface as an error")
			}
			if !strings.Contains(failure.Error(), tc.want) {
				t.Fatalf("the error must carry what the server said; got %q, want it to mention %q",
					failure, tc.want)
			}
			if strings.Contains(failure.Error(), "undecodable") {
				t.Fatalf("the shape was understood, so it must not be reported as undecodable: %v", failure)
			}
		})
	}
}

func TestBuildRequestCoalescesConsecutiveUserMessages(t *testing.T) {
	adapter := New(Options{
		Name:     "local",
		BaseURL:  "http://127.0.0.1:0",
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	req := llm.Request{
		Model:  "mistral-small",
		System: "system prompt",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "first prompt"}}},
			// Empty assistant message omitted by toWireMessages leaves adjacent user messages.
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "malformed feedback 1"}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "malformed feedback 2"}}},
		},
	}

	wire, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	if len(wire.Messages) != 2 {
		t.Fatalf("expected 2 wire messages (system + coalesced user), got %d: %+v", len(wire.Messages), wire.Messages)
	}
	if wire.Messages[0].Role != "system" || wire.Messages[0].Content != "system prompt" {
		t.Errorf("unexpected system message: %+v", wire.Messages[0])
	}
	wantUser := "first prompt\n\nmalformed feedback 1\n\nmalformed feedback 2"
	if wire.Messages[1].Role != "user" || wire.Messages[1].Content != wantUser {
		t.Errorf("user message = %+v, want role=user content=%q", wire.Messages[1], wantUser)
	}
}

func TestBuildRequestDoesNotMergeNonUserRoles(t *testing.T) {
	adapter := New(Options{
		Name:     "local",
		BaseURL:  "http://127.0.0.1:0",
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	req := llm.Request{
		Model:  "llama3",
		System: "sys",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c1", Name: "echo", Arguments: json.RawMessage(`{"x":1}`)},
				llm.ToolCallBlock{ID: "c2", Name: "echo", Arguments: json.RawMessage(`{"x":2}`)},
			}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: "r1"}}},
				llm.ToolResultBlock{ToolCallID: "c2", Content: []llm.ContentBlock{llm.TextBlock{Text: "r2"}}},
			}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "feedback after tool"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "part 1"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "part 2"}}},
		},
	}

	wire, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	wantRoles := []string{"system", "user", "assistant", "tool", "tool", "user", "assistant", "assistant"}
	if len(wire.Messages) != len(wantRoles) {
		t.Fatalf("got %d wire messages (%+v), want %d", len(wire.Messages), wire.Messages, len(wantRoles))
	}
	for i, want := range wantRoles {
		if wire.Messages[i].Role != want {
			t.Errorf("message[%d].Role = %q, want %q", i, wire.Messages[i].Role, want)
		}
	}
	if wire.Messages[3].ToolCallID != "c1" || wire.Messages[3].Content != "r1" {
		t.Errorf("tool message[3] = %+v", wire.Messages[3])
	}
	if wire.Messages[4].ToolCallID != "c2" || wire.Messages[4].Content != "r2" {
		t.Errorf("tool message[4] = %+v", wire.Messages[4])
	}
	if wire.Messages[5].Content != "feedback after tool" {
		t.Errorf("user message[5] = %+v", wire.Messages[5])
	}
}

func TestBuildRequestEncodesMergedUserTextBlocksWithSeparator(t *testing.T) {
	adapter := New(Options{
		Name:     "local",
		BaseURL:  "http://127.0.0.1:0",
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	req := llm.Request{
		Model:  "qwen3",
		System: "sys",
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "fix the bug"},
					llm.TextBlock{Text: "Your previous response produced no visible answer."},
				},
			},
		},
	}

	wire, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	if len(wire.Messages) != 2 {
		t.Fatalf("got %d wire messages, want 2", len(wire.Messages))
	}
	want := "fix the bug\n\nYour previous response produced no visible answer."
	if wire.Messages[1].Role != "user" || wire.Messages[1].Content != want {
		t.Fatalf("user message = %+v, want role=user content=%q", wire.Messages[1], want)
	}
}

func TestBuildRequestPreservesAlternatingRolesWithAssistantPlaceholder(t *testing.T) {
	adapter := New(Options{
		Name:     "local",
		BaseURL:  "http://127.0.0.1:0",
		Validate: func(req llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})

	req := llm.Request{
		Model:  "mistral-small",
		System: "system prompt",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "write the file"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "[malformed tool call: write_file]"}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Your last message contained tool call(s) this harness could not read:\n  - write_file: truncated json\n\nSend the call again in full."}}},
		},
	}

	wire, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	wantRoles := []string{"system", "user", "assistant", "user"}
	if len(wire.Messages) != len(wantRoles) {
		t.Fatalf("got %d wire messages (%+v), want %d", len(wire.Messages), wire.Messages, len(wantRoles))
	}
	for i, want := range wantRoles {
		if wire.Messages[i].Role != want {
			t.Errorf("wire.Messages[%d].Role = %q, want %q", i, wire.Messages[i].Role, want)
		}
	}
	if wire.Messages[1].Content != "write the file" {
		t.Errorf("wire.Messages[1].Content = %q, want %q", wire.Messages[1].Content, "write the file")
	}
	if wire.Messages[2].Content != "[malformed tool call: write_file]" {
		t.Errorf("wire.Messages[2].Content = %q, want placeholder", wire.Messages[2].Content)
	}
	if !strings.Contains(wire.Messages[3].Content, "could not read") {
		t.Errorf("wire.Messages[3].Content = %q, want malformed feedback", wire.Messages[3].Content)
	}
}

func TestOpenAICompatToolModeTextFallbackOmitsWireToolsAndInjectsDeterministicPrompt(t *testing.T) {
	adapter := New(Options{
		Name:             "local",
		BaseURL:          "http://127.0.0.1:11434/v1",
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
		TextToolFallback: true,
		ResolveToolMode: func(context.Context, llm.Request) ToolMode {
			return ToolModeTextFallback
		},
	})

	req := llm.Request{
		Model:  "chat-only",
		System: "You are a coding assistant.",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect main.go"}}},
		},
		Tools: []llm.ToolSchema{
			{
				Name:        "read_file",
				Description: "Read a file.",
				InputSchema: json.RawMessage("{\n  \"type\": \"object\",\n  \"properties\": {\n    \"path\": {\"type\": \"string\"}\n  }\n}"),
			},
			{
				Name: "list_dir",
			},
		},
	}

	first, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	second, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("second buildRequest failed: %v", err)
	}
	if len(first.Tools) != 0 {
		t.Fatalf("wire Tools = %+v, want empty in ToolModeTextFallback", first.Tools)
	}
	rawJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), `"tools"`) {
		t.Fatalf("serialized wireRequest must omit tools key: %s", rawJSON)
	}
	if len(first.Messages) < 1 || first.Messages[0].Role != "system" {
		t.Fatalf("expected leading system message, got %+v", first.Messages)
	}
	sys := first.Messages[0].Content
	if sys != second.Messages[0].Content {
		t.Fatalf("system prompt is not deterministic across turns:\nfirst:\n%s\nsecond:\n%s", sys, second.Messages[0].Content)
	}
	for _, want := range []string{
		"You are a coding assistant.",
		"<tool_call>",
		"<tool_response>",
		"read_file: Read a file.",
		`parameters: {"type":"object","properties":{"path":{"type":"string"}}}`,
		"- list_dir\n  parameters: {\"type\":\"object\",\"properties\":{}}",
	} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt missing %q:\n%s", want, sys)
		}
	}

	// Without an existing System prompt, a system message is still created.
	noSysReq := req
	noSysReq.System = ""
	noSysWire, err := adapter.buildRequest(noSysReq)
	if err != nil {
		t.Fatalf("buildRequest without System failed: %v", err)
	}
	if len(noSysWire.Messages) < 2 || noSysWire.Messages[0].Role != "system" || !strings.Contains(noSysWire.Messages[0].Content, "read_file") {
		t.Fatalf("expected injected system message when req.System is empty, got %+v", noSysWire.Messages)
	}
}

func TestOpenAICompatHostedProviderNeverOmitsWireTools(t *testing.T) {
	// Hosted providers (e.g. xAI) keep TextToolFallback: false and must never
	// omit the wire tools array even if ResolveToolMode were set.
	adapter := New(Options{
		Name:             "xai",
		BaseURL:          "https://api.x.ai/v1",
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
		TextToolFallback: false,
		ResolveToolMode: func(context.Context, llm.Request) ToolMode {
			return ToolModeTextFallback
		},
	})

	wire, err := adapter.buildRequest(llm.Request{
		Model:    "grok-3",
		System:   "Base prompt.",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	if len(wire.Tools) != 1 || wire.Tools[0].Function.Name != "read_file" {
		t.Fatalf("hosted provider omitted wire tools: %+v", wire.Tools)
	}
	if wire.Messages[0].Content != "Base prompt." {
		t.Fatalf("hosted provider modified system prompt: %q", wire.Messages[0].Content)
	}
}

func TestOpenAICompatToolModeTextFallbackStreamRecoversAndValidatesTools(t *testing.T) {
	var receivedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&receivedBody)
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			"data: {\"choices\":[{\"delta\":{\"content\":\"```json\\n{\\\"name\\\":\\\"read_file\\\",\\\"arguments\\\":{\\\"path\\\":\\\"main.go\\\"}}\\n```\"},\"finish_reason\":\"stop\"}]}",
			"data: [DONE]",
		}
		for _, e := range events {
			_, _ = w.Write([]byte(e + "\n\n"))
		}
	}))
	defer server.Close()

	adapter := New(Options{
		Name:             "local",
		BaseURL:          server.URL,
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
		TextToolFallback: true,
		ResolveToolMode: func(context.Context, llm.Request) ToolMode {
			return ToolModeTextFallback
		},
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "chat-only",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("Next failed: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response failed: %v", err)
	}
	if _, hasTools := receivedBody["tools"]; hasTools {
		t.Fatalf("outbound stream request included wire tools: %v", receivedBody["tools"])
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("calls = %+v, want 1 validated read_file call", calls)
	}
	if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
		t.Fatalf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
	}
}

type textOnlyToolCompatProvider struct {
	*Adapter
}

func (p textOnlyToolCompatProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{Provider: p.Name(), Model: model, SupportsTools: true}, true
}

func (textOnlyToolCompatProvider) RequiresTextOnlyToolHistory(context.Context, string) bool {
	return true
}

func TestOpenAICompatToolModeTextFallbackMultiTurnEmitsNoNativeToolFields(t *testing.T) {
	adapter := New(Options{
		Name:             "local",
		BaseURL:          "http://127.0.0.1:11434/v1",
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
		TextToolFallback: true,
		ResolveToolMode: func(context.Context, llm.Request) ToolMode {
			return ToolModeTextFallback
		},
	})

	rawHistory := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}},
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)},
			},
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "chat-only"},
		},
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main"}}},
			},
		},
	}

	prepared, drops := llm.PrepareHistoryFor(rawHistory, textOnlyToolCompatProvider{Adapter: adapter}, "chat-only")
	if len(drops) != 0 {
		t.Fatalf("unexpected drops: %+v", drops)
	}

	wire, err := adapter.buildRequest(llm.Request{
		Model:    "chat-only",
		System:   "You are a coding assistant.",
		Messages: prepared,
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("buildRequest failed: %v", err)
	}
	rawJSON, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{`"tools"`, `"tool_calls"`, `"tool_call_id"`, `"role":"tool"`} {
		if strings.Contains(string(rawJSON), forbidden) {
			t.Fatalf("multi-turn text-fallback wire JSON leaked native tool field %s:\n%s", forbidden, rawJSON)
		}
	}
	if len(wire.Messages) != 4 {
		t.Fatalf("expected 4 wire messages, got %d: %+v", len(wire.Messages), wire.Messages)
	}
	if wire.Messages[2].Role != "assistant" || !strings.Contains(wire.Messages[2].Content, "<tool_call>") {
		t.Fatalf("wire.Messages[2] = %+v, want lowered assistant <tool_call>", wire.Messages[2])
	}
	if wire.Messages[3].Role != "user" || !strings.Contains(wire.Messages[3].Content, "<tool_response>") {
		t.Fatalf("wire.Messages[3] = %+v, want lowered user <tool_response>", wire.Messages[3])
	}
}

func TestOpenAICompatToolModeTextFallbackRejectsUnloweredToolBlocks(t *testing.T) {
	adapter := New(Options{
		Name:             "local",
		BaseURL:          "http://127.0.0.1:11434/v1",
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
		TextToolFallback: true,
		ResolveToolMode: func(context.Context, llm.Request) ToolMode {
			return ToolModeTextFallback
		},
	})

	t.Run("unlowered ToolCallBlock", func(t *testing.T) {
		_, err := adapter.buildRequest(llm.Request{
			Model: "chat-only",
			Messages: []llm.Message{
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)},
				}},
			},
			Tools: []llm.ToolSchema{{Name: "read_file"}},
		})
		if err == nil {
			t.Fatal("buildRequest silently accepted unlowered ToolCallBlock in ToolModeTextFallback")
		}
		if !strings.Contains(err.Error(), "PrepareHistoryFor") {
			t.Fatalf("error = %q, want guidance mentioning PrepareHistoryFor", err)
		}
	})

	t.Run("unlowered ToolResultBlock", func(t *testing.T) {
		_, err := adapter.buildRequest(llm.Request{
			Model: "chat-only",
			Messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}},
				}},
			},
			Tools: []llm.ToolSchema{{Name: "read_file"}},
		})
		if err == nil {
			t.Fatal("buildRequest silently accepted unlowered ToolResultBlock in ToolModeTextFallback")
		}
		if !strings.Contains(err.Error(), "PrepareHistoryFor") {
			t.Fatalf("error = %q, want guidance mentioning PrepareHistoryFor", err)
		}
	})
}

func TestOpenAICompatToolModeTextFallbackLowersStructuredToolBlocksWithoutMutatingInput(t *testing.T) {
	adapter := New(Options{
		Name:                 "local",
		BaseURL:              "http://127.0.0.1:11434/v1",
		Validate:             func(llm.Request) error { return nil },
		Header:               func() (http.Header, error) { return http.Header{}, nil },
		TextToolFallback:     true,
		SendConstrainedTools: true,
		ResolveToolMode: func(context.Context, llm.Request) ToolMode {
			return ToolModeTextFallback
		},
	})

	t.Run("lowers ToolCallBlock and ToolResultBlock and coalesces adjacent user messages", func(t *testing.T) {
		messages := []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}},
			{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)},
				},
			},
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main"}}},
				},
			},
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "now summarize it"},
				},
			},
		}

		wire, err := adapter.buildRequest(llm.Request{
			Model:    "chat-only",
			System:   "You are helpful.",
			Messages: messages,
			Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
			Grammar:  `root ::= "ok"`,
		})
		if err != nil {
			t.Fatalf("buildRequest failed: %v", err)
		}

		// Caller's structured messages slice must remain unmodified.
		if _, ok := messages[1].Content[0].(llm.ToolCallBlock); !ok {
			t.Fatalf("messages[1].Content[0] was mutated to %T, want llm.ToolCallBlock", messages[1].Content[0])
		}
		if _, ok := messages[2].Content[0].(llm.ToolResultBlock); !ok {
			t.Fatalf("messages[2].Content[0] was mutated to %T, want llm.ToolResultBlock", messages[2].Content[0])
		}

		rawJSON, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{`"tools"`, `"tool_calls"`, `"tool_call_id"`, `"role":"tool"`} {
			if strings.Contains(string(rawJSON), forbidden) {
				t.Fatalf("wire JSON leaked native tool field %s:\n%s", forbidden, rawJSON)
			}
		}

		// Expect system + user("read main.go") + assistant(<tool_call>) + coalesced user(<tool_response>\n\nnow summarize it).
		if len(wire.Messages) != 4 {
			t.Fatalf("expected 4 wire messages after coalescing, got %d: %+v", len(wire.Messages), wire.Messages)
		}
		if wire.Messages[2].Role != "assistant" || !strings.Contains(wire.Messages[2].Content, "<tool_call>") {
			t.Fatalf("wire.Messages[2] = %+v, want lowered assistant <tool_call>", wire.Messages[2])
		}
		if wire.Messages[3].Role != "user" {
			t.Fatalf("wire.Messages[3].Role = %q, want user", wire.Messages[3].Role)
		}
		wantCoalesced := "<tool_response>\npackage main\n</tool_response>\n\nnow summarize it"
		if wire.Messages[3].Content != wantCoalesced {
			t.Fatalf("wire.Messages[3].Content = %q, want %q", wire.Messages[3].Content, wantCoalesced)
		}
	})

	t.Run("non-text inner content in ToolResultBlock is still rejected", func(t *testing.T) {
		_, err := adapter.buildRequest(llm.Request{
			Model: "chat-only",
			Messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{
						ToolCallID: "call_1",
						Content:    []llm.ContentBlock{llm.ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}}},
					},
				}},
			},
			Tools:   []llm.ToolSchema{{Name: "read_file"}},
			Grammar: `root ::= "ok"`,
		})
		if err == nil {
			t.Fatal("buildRequest unexpectedly accepted non-text ToolResultBlock content")
		}
	})
}

func TestOpenAICompatGrammarRejectionRetryPreservesStructuredToolHistory(t *testing.T) {
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				bodies = append(bodies, body)
				if _, hasGrammar := body["grammar"]; hasGrammar {
					http.Error(w, `{"error":"failed to parse grammar"}`, status)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()

			var rejected atomic.Bool
			adapter := New(Options{
				Name:                 "local",
				BaseURL:              srv.URL,
				Validate:             func(llm.Request) error { return nil },
				Header:               func() (http.Header, error) { return http.Header{}, nil },
				TextToolFallback:     true,
				SendConstrainedTools: true,
				ResolveToolMode: func(_ context.Context, req llm.Request) ToolMode {
					if !rejected.Load() && strings.TrimSpace(req.Grammar) != "" {
						return ToolModeTextFallback
					}
					return ToolModeNative
				},
				OnGrammarRejected: func(_ context.Context, _ llm.Request, _ int) {
					rejected.Store(true)
				},
			})

			req := llm.Request{
				Model:  "qwen-local",
				System: "Be concise.",
				Messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
					{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
						},
					},
					{
						Role: llm.RoleUser,
						Content: []llm.ContentBlock{
							llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main"}}},
						},
					},
				},
				Tools:          []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
				Grammar:        `root ::= "ok"`,
				ResponseFormat: rf,
			}

			st, err := adapter.Stream(context.Background(), req)
			if err != nil {
				t.Fatalf("Stream failed: %v", err)
			}
			defer func() { _ = st.Close() }()
			for {
				_, nextErr := st.Next()
				if errors.Is(nextErr, io.EOF) {
					break
				}
				if nextErr != nil {
					t.Fatalf("Next failed: %v", nextErr)
				}
			}
			resp, err := st.Response()
			if err != nil {
				t.Fatalf("Response failed: %v", err)
			}
			if len(bodies) != 2 {
				t.Fatalf("sent %d requests, want 2 (initial + retry)", len(bodies))
			}

			// Attempt 1: ToolModeTextFallback with grammar and lowered tool history.
			if _, ok := bodies[0]["grammar"]; !ok {
				t.Fatalf("attempt 1 missing grammar")
			}
			if _, ok := bodies[0]["tools"]; ok {
				t.Fatalf("attempt 1 unexpectedly carried wire tools")
			}
			if _, ok := bodies[0]["response_format"]; ok {
				t.Fatalf("attempt 1 unexpectedly carried response_format")
			}

			// Attempt 2 (retry): ToolModeNative with wire tools, response_format, and native tool roles.
			if _, ok := bodies[1]["grammar"]; ok {
				t.Fatalf("retry unexpectedly carried grammar")
			}
			if _, ok := bodies[1]["tools"]; !ok {
				t.Fatalf("retry missing native wire tools")
			}
			if _, ok := bodies[1]["response_format"]; !ok {
				t.Fatalf("retry missing response_format")
			}
			if resp.Decoding.ResponseFormatOmitted != "" {
				t.Fatalf("ResponseFormatOmitted = %q, want empty on native retry", resp.Decoding.ResponseFormatOmitted)
			}

			rawRetry, _ := json.Marshal(bodies[1])
			if strings.Contains(string(rawRetry), "<tool_call>") || strings.Contains(string(rawRetry), "<tool_response>") {
				t.Fatalf("retry payload leaked lowered tool tags:\n%s", rawRetry)
			}
			msgs, _ := bodies[1]["messages"].([]any)
			var sawAssistantCall, sawToolRole bool
			for _, m := range msgs {
				mm, _ := m.(map[string]any)
				if mm["role"] == "assistant" && mm["tool_calls"] != nil {
					sawAssistantCall = true
				}
				if mm["role"] == "tool" && mm["tool_call_id"] == "call_1" {
					sawToolRole = true
				}
			}
			if !sawAssistantCall || !sawToolRole {
				t.Fatalf("retry did not rebuild native tool history: assistantCall=%v toolRole=%v msgs=%+v", sawAssistantCall, sawToolRole, msgs)
			}

			// Caller's req.Messages must still be structured.
			if _, ok := req.Messages[1].Content[0].(llm.ToolCallBlock); !ok {
				t.Fatalf("req.Messages[1] mutated to %T", req.Messages[1].Content[0])
			}
			if _, ok := req.Messages[2].Content[0].(llm.ToolResultBlock); !ok {
				t.Fatalf("req.Messages[2] mutated to %T", req.Messages[2].Content[0])
			}
		})
	}
}

func TestHasLoweredToolHistory(t *testing.T) {
	toolCallBlock := llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}
	toolResultBlock := llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main"}}}
	quotedCallText := llm.TextBlock{Text: "Example syntax: <tool_call>{\"name\":\"read_file\",\"arguments\":{}}</tool_call>"}
	quotedRespText := llm.TextBlock{Text: "I saw <tool_response>{\"ok\":true}</tool_response> in the logs."}

	tests := []struct {
		name     string
		messages []llm.Message
		want     bool
	}{
		{
			name:     "empty history",
			messages: nil,
			want:     false,
		},
		{
			name: "plain text without tags",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
			},
			want: false,
		},
		{
			name: "pre-lowered assistant tool_call without structured blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{quotedCallText}},
			},
			want: true,
		},
		{
			name: "pre-lowered user tool_response without structured blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{quotedRespText}},
			},
			want: true,
		},
		{
			name: "pre-lowered multi-turn history without structured blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{quotedCallText}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{quotedRespText}},
			},
			want: true,
		},
		{
			name: "user quoted tool_response before structured tool blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{quotedRespText}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{toolCallBlock}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{toolResultBlock}},
			},
			want: false,
		},
		{
			name: "assistant quoted tool_call before structured tool blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "explain format"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{quotedCallText}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "now read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{toolCallBlock}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{toolResultBlock}},
			},
			want: false,
		},
		{
			name: "assistant quoted tool_call after structured tool blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{toolCallBlock}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{toolResultBlock}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{quotedCallText}},
			},
			want: false,
		},
		{
			name: "user quoted tool_response after structured tool blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{toolCallBlock}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{toolResultBlock}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{quotedRespText}},
			},
			want: false,
		},
		{
			name: "quoted tool_call in same assistant message as structured ToolCallBlock",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{quotedCallText, toolCallBlock}},
			},
			want: false,
		},
		{
			name: "quoted tool_response in same user message as structured ToolResultBlock",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{quotedRespText, toolResultBlock}},
			},
			want: false,
		},
		{
			name: "structured tool blocks without quoted tags",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{toolCallBlock}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{toolResultBlock}},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasLoweredToolHistory(tc.messages); got != tc.want {
				t.Fatalf("hasLoweredToolHistory() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestOpenAICompatGrammarRejectionRetryWithQuotedToolTagsInStructuredHistory(t *testing.T) {
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	cases := []struct {
		name     string
		messages []llm.Message
	}{
		{
			name: "prose_before_structured_blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Why did logs show <tool_response>{\"err\":1}</tool_response>? Please inspect a.go."}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.TextBlock{Text: "Checking; note that <tool_call>{\"name\":\"read_file\"}</tool_call> is the text format."},
					llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main"}}},
				}},
			},
		},
		{
			name: "prose_after_structured_blocks",
			messages: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main"}}},
				}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.TextBlock{Text: "Found <tool_call>{\"name\":\"read_file\"}</tool_call> in comments."},
				}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{
					llm.TextBlock{Text: "Also check <tool_response>{\"ok\":true}</tool_response> handling."},
				}},
			},
		},
	}

	for _, tc := range cases {
		for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
			t.Run(tc.name+"/"+http.StatusText(status), func(t *testing.T) {
				var bodies []map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					bodies = append(bodies, body)
					if _, hasGrammar := body["grammar"]; hasGrammar {
						http.Error(w, `{"error":"failed to parse grammar"}`, status)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"{\\\"ok\\\":true}\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				}))
				defer srv.Close()

				var rejected atomic.Bool
				adapter := New(Options{
					Name:                 "local",
					BaseURL:              srv.URL,
					Validate:             func(llm.Request) error { return nil },
					Header:               func() (http.Header, error) { return http.Header{}, nil },
					TextToolFallback:     true,
					SendConstrainedTools: true,
					ResolveToolMode: func(_ context.Context, req llm.Request) ToolMode {
						if !rejected.Load() && strings.TrimSpace(req.Grammar) != "" {
							return ToolModeTextFallback
						}
						return ToolModeNative
					},
					OnGrammarRejected: func(_ context.Context, _ llm.Request, _ int) {
						rejected.Store(true)
					},
				})

				req := llm.Request{
					Model:          "qwen-local",
					System:         "Be concise.",
					Messages:       tc.messages,
					Tools:          []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
					Grammar:        `root ::= "ok"`,
					ResponseFormat: rf,
				}

				st, err := adapter.Stream(context.Background(), req)
				if err != nil {
					t.Fatalf("Stream failed: %v", err)
				}
				defer func() { _ = st.Close() }()
				for {
					_, nextErr := st.Next()
					if errors.Is(nextErr, io.EOF) {
						break
					}
					if nextErr != nil {
						t.Fatalf("Next failed: %v", nextErr)
					}
				}
				resp, err := st.Response()
				if err != nil {
					t.Fatalf("Response failed: %v", err)
				}
				if len(bodies) != 2 {
					t.Fatalf("sent %d requests, want 2 (initial + retry)", len(bodies))
				}

				// Attempt 1: ToolModeTextFallback with grammar.
				if _, ok := bodies[0]["grammar"]; !ok {
					t.Fatalf("attempt 1 missing grammar")
				}
				if _, ok := bodies[0]["tools"]; ok {
					t.Fatalf("attempt 1 unexpectedly carried wire tools")
				}

				// Attempt 2 (retry): ToolModeNative with wire tools, response_format, and native tool roles.
				if _, ok := bodies[1]["grammar"]; ok {
					t.Fatalf("retry unexpectedly carried grammar")
				}
				if _, ok := bodies[1]["tools"]; !ok {
					t.Fatalf("retry missing native wire tools")
				}
				if _, ok := bodies[1]["response_format"]; !ok {
					t.Fatalf("retry missing response_format")
				}
				if resp.Decoding.ResponseFormatOmitted != "" {
					t.Fatalf("ResponseFormatOmitted = %q, want empty on native retry", resp.Decoding.ResponseFormatOmitted)
				}
				msgs, _ := bodies[1]["messages"].([]any)
				var sawAssistantCall, sawToolRole bool
				for _, m := range msgs {
					mm, _ := m.(map[string]any)
					if mm["role"] == "assistant" && mm["tool_calls"] != nil {
						sawAssistantCall = true
					}
					if mm["role"] == "tool" && mm["tool_call_id"] == "call_1" {
						sawToolRole = true
					}
				}
				if !sawAssistantCall || !sawToolRole {
					t.Fatalf("retry did not rebuild native tool history: assistantCall=%v toolRole=%v msgs=%+v", sawAssistantCall, sawToolRole, msgs)
				}
			})
		}
	}
}

func TestOpenAICompatGrammarRejectionRetryKeepsPreLoweredHistoryInTextFallback(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				bodies = append(bodies, body)
				if _, hasGrammar := body["grammar"]; hasGrammar {
					http.Error(w, `{"error":"failed to parse grammar"}`, status)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()

			var rejected atomic.Bool
			adapter := New(Options{
				Name:                 "local",
				BaseURL:              srv.URL,
				Validate:             func(llm.Request) error { return nil },
				Header:               func() (http.Header, error) { return http.Header{}, nil },
				TextToolFallback:     true,
				SendConstrainedTools: true,
				ResolveToolMode: func(_ context.Context, req llm.Request) ToolMode {
					if !rejected.Load() && strings.TrimSpace(req.Grammar) != "" {
						return ToolModeTextFallback
					}
					return ToolModeNative
				},
				OnGrammarRejected: func(_ context.Context, _ llm.Request, _ int) {
					rejected.Store(true)
				},
			})

			req := llm.Request{
				Model:  "qwen-local",
				System: "Be concise.",
				Messages: []llm.Message{
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
					{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>"}}},
					{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "<tool_response>\npackage main\n</tool_response>"}}},
				},
				Tools:   []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}},
				Grammar: `root ::= "ok"`,
			}

			st, err := adapter.Stream(context.Background(), req)
			if err != nil {
				t.Fatalf("Stream failed: %v", err)
			}
			defer func() { _ = st.Close() }()
			for {
				_, nextErr := st.Next()
				if errors.Is(nextErr, io.EOF) {
					break
				}
				if nextErr != nil {
					t.Fatalf("Next failed: %v", nextErr)
				}
			}
			if len(bodies) != 2 {
				t.Fatalf("sent %d requests, want 2 (initial + retry)", len(bodies))
			}
			if _, ok := bodies[1]["grammar"]; ok {
				t.Fatalf("retry unexpectedly carried grammar")
			}
			if _, ok := bodies[1]["tools"]; ok {
				t.Fatalf("retry unexpectedly switched pre-lowered history to native wire tools")
			}
			msgs, _ := bodies[1]["messages"].([]any)
			if len(msgs) == 0 {
				t.Fatalf("retry had no messages")
			}
			sysMsg, _ := msgs[0].(map[string]any)
			if sysContent, _ := sysMsg["content"].(string); sysMsg["role"] != "system" || !strings.Contains(sysContent, "<tool_call>") {
				t.Fatalf("retry missing formatFallbackToolsPrompt in system message: %+v", sysMsg)
			}
		})
	}
}

func TestOpenAICompatNoToolCallsWireRequest(t *testing.T) {
	frozenTools := []llm.ToolSchema{
		{
			Name:        "read_file",
			Description: "Read a file.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		},
	}

	newNativeAdapter := func() *Adapter {
		return New(Options{
			Name:             "local",
			BaseURL:          "http://127.0.0.1:11434/v1",
			Validate:         func(llm.Request) error { return nil },
			Header:           func() (http.Header, error) { return http.Header{}, nil },
			TextToolFallback: true,
			ResolveToolMode: func(context.Context, llm.Request) ToolMode {
				return ToolModeNative
			},
		})
	}

	newTextFallbackAdapter := func() *Adapter {
		return New(Options{
			Name:             "local",
			BaseURL:          "http://127.0.0.1:11434/v1",
			Validate:         func(llm.Request) error { return nil },
			Header:           func() (http.Header, error) { return http.Header{}, nil },
			TextToolFallback: true,
			ResolveToolMode: func(context.Context, llm.Request) ToolMode {
				return ToolModeTextFallback
			},
		})
	}

	t.Run("native mode with NoToolCalls keeps tools and sets tool_choice none", func(t *testing.T) {
		wire, err := newNativeAdapter().buildRequest(llm.Request{
			Model:       "qwen3",
			System:      "Base prompt.",
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "summarize"}}}},
			Tools:       frozenTools,
			NoToolCalls: true,
		})
		if err != nil {
			t.Fatalf("buildRequest failed: %v", err)
		}
		if len(wire.Tools) != 1 || wire.Tools[0].Function.Name != "read_file" {
			t.Fatalf("expected frozen tools preserved for prefix caching, got %+v", wire.Tools)
		}
		if wire.ToolChoice != "none" {
			t.Fatalf("ToolChoice = %q, want %q", wire.ToolChoice, "none")
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["tool_choice"] != "none" {
			t.Fatalf("wire tool_choice = %v, want %q", payload["tool_choice"], "none")
		}
		if _, ok := payload["tools"]; !ok {
			t.Fatalf("wire payload omitted tools: %s", raw)
		}
	})

	t.Run("native mode with NoToolCalls and empty tools omits tool_choice", func(t *testing.T) {
		wire, err := newNativeAdapter().buildRequest(llm.Request{
			Model:       "qwen3",
			System:      "Base prompt.",
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "summarize"}}}},
			NoToolCalls: true,
		})
		if err != nil {
			t.Fatalf("buildRequest failed: %v", err)
		}
		if len(wire.Tools) != 0 {
			t.Fatalf("expected no tools, got %+v", wire.Tools)
		}
		if wire.ToolChoice != "" {
			t.Fatalf("ToolChoice = %q, want empty", wire.ToolChoice)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"tool_choice"`) {
			t.Fatalf("wire payload must omit tool_choice when tools are empty: %s", raw)
		}
		if strings.Contains(string(raw), `"tools"`) {
			t.Fatalf("wire payload must omit tools when empty: %s", raw)
		}
	})

	t.Run("text-fallback mode with NoToolCalls suppresses fallback prompt and omits tool_choice", func(t *testing.T) {
		adapter := newTextFallbackAdapter()

		wire, err := adapter.buildRequest(llm.Request{
			Model:       "chat-only",
			System:      "Base prompt.",
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "summarize"}}}},
			Tools:       frozenTools,
			NoToolCalls: true,
		})
		if err != nil {
			t.Fatalf("buildRequest failed: %v", err)
		}
		if len(wire.Tools) != 0 {
			t.Fatalf("expected no wire tools, got %+v", wire.Tools)
		}
		if wire.ToolChoice != "" {
			t.Fatalf("ToolChoice = %q, want empty in text-fallback mode", wire.ToolChoice)
		}
		if len(wire.Messages) != 2 || wire.Messages[0].Role != "system" || wire.Messages[0].Content != "Base prompt." {
			t.Fatalf("system prompt unexpectedly modified: %+v", wire.Messages)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"tool_choice"`) || strings.Contains(string(raw), `"tools"`) {
			t.Fatalf("text-fallback NoToolCalls wire payload leaked tool fields: %s", raw)
		}

		// Without req.System, no synthetic system message should be added.
		noSysWire, err := adapter.buildRequest(llm.Request{
			Model:       "chat-only",
			Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "summarize"}}}},
			Tools:       frozenTools,
			NoToolCalls: true,
		})
		if err != nil {
			t.Fatalf("buildRequest without System failed: %v", err)
		}
		if len(noSysWire.Messages) != 1 || noSysWire.Messages[0].Role != "user" {
			t.Fatalf("expected only user message when System is empty and NoToolCalls is true, got %+v", noSysWire.Messages)
		}
	})

	t.Run("normal turn with NoToolCalls false omits tool_choice and keeps tools", func(t *testing.T) {
		wire, err := newNativeAdapter().buildRequest(llm.Request{
			Model:    "qwen3",
			System:   "Base prompt.",
			Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}}},
			Tools:    frozenTools,
		})
		if err != nil {
			t.Fatalf("buildRequest failed: %v", err)
		}
		if len(wire.Tools) != 1 {
			t.Fatalf("expected 1 wire tool, got %d", len(wire.Tools))
		}
		if wire.ToolChoice != "" {
			t.Fatalf("ToolChoice = %q, want empty on normal turn", wire.ToolChoice)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"tool_choice"`) {
			t.Fatalf("normal turn wire payload must omit tool_choice: %s", raw)
		}
	})
}

func TestOpenAICompatNoToolCallsStreamPreservesProse(t *testing.T) {
	frozenTools := []llm.ToolSchema{
		{
			Name:        "read_file",
			Description: "Read a file.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		},
	}

	proseWithQuotedCalls := "Example call:\n<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}\n</tool_call>\nMalformed example:\n<tool_call>{broken</tool_call>\nAnd fenced:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}\n```"

	for _, tc := range []struct {
		name           string
		mode           ToolMode
		wantWireTools  bool
		wantToolChoice string
	}{
		{
			name:           "native mode",
			mode:           ToolModeNative,
			wantWireTools:  true,
			wantToolChoice: "none",
		},
		{
			name:           "text-fallback mode",
			mode:           ToolModeTextFallback,
			wantWireTools:  false,
			wantToolChoice: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receivedBody map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&receivedBody)
				w.Header().Set("Content-Type", "text/event-stream")
				chunkPayload, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{
							"delta":         map[string]any{"content": proseWithQuotedCalls},
							"finish_reason": "stop",
						},
					},
				})
				_, _ = w.Write([]byte("data: " + string(chunkPayload) + "\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer server.Close()

			adapter := New(Options{
				Name:             "local",
				BaseURL:          server.URL,
				Validate:         func(llm.Request) error { return nil },
				Header:           func() (http.Header, error) { return http.Header{}, nil },
				TextToolFallback: true,
				ResolveToolMode: func(context.Context, llm.Request) ToolMode {
					return tc.mode
				},
			})

			st, err := adapter.Stream(context.Background(), llm.Request{
				Model:       "local-coder",
				System:      "Base prompt.",
				Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "explain the format"}}}},
				Tools:       frozenTools,
				NoToolCalls: true,
			})
			if err != nil {
				t.Fatalf("Stream failed: %v", err)
			}
			defer func() { _ = st.Close() }()

			for {
				if _, err := st.Next(); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatalf("Next failed: %v", err)
				}
			}

			resp, err := st.Response()
			if err != nil {
				t.Fatalf("Response failed: %v", err)
			}

			_, hasTools := receivedBody["tools"]
			if hasTools != tc.wantWireTools {
				t.Fatalf("outbound tools present = %v, want %v", hasTools, tc.wantWireTools)
			}
			gotChoice, _ := receivedBody["tool_choice"].(string)
			if gotChoice != tc.wantToolChoice {
				t.Fatalf("outbound tool_choice = %q, want %q", gotChoice, tc.wantToolChoice)
			}
			if resp.Message.Text() != proseWithQuotedCalls {
				t.Fatalf("prose was modified on NoToolCalls turn:\ngot:  %q\nwant: %q", resp.Message.Text(), proseWithQuotedCalls)
			}
			if calls := resp.Message.ToolCalls(); len(calls) != 0 {
				t.Fatalf("expected 0 tool calls on NoToolCalls turn, got %+v", calls)
			}
			if resp.Decoding.FallbackFormat != "" {
				t.Fatalf("FallbackFormat = %q, want empty", resp.Decoding.FallbackFormat)
			}
			if len(resp.Malformed) != 0 {
				t.Fatalf("Malformed = %+v, want empty", resp.Malformed)
			}
			if resp.StopReason != llm.StopEndTurn {
				t.Fatalf("StopReason = %s, want %s", resp.StopReason, llm.StopEndTurn)
			}
		})
	}
}
