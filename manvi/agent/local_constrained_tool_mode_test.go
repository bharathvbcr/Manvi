package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func hasWireToolRole(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "tool" {
			return true
		}
	}
	return false
}

func hasWireLoweredToolText(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		role, _ := mm["role"].(string)
		content, _ := mm["content"].(string)
		if role == "assistant" && strings.Contains(content, "<tool_call>") {
			return true
		}
		if role == "user" && strings.Contains(content, "<tool_response>") {
			return true
		}
	}
	return false
}

func systemHasFallbackToolPrompt(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		if mm["role"] == "system" {
			if content, _ := mm["content"].(string); strings.Contains(content, "<tool_call>") {
				return true
			}
		}
	}
	return false
}

// TestLoopLocalConstrainedCompileFailureKeepsNativeHistory verifies that when a
// native-capable llama.cpp model with MANVI_EXP_LOCAL_CONSTRAINED_TOOLS enabled
// offers a tool whose JSON Schema cannot be compiled (e.g., $ref), Loop.assembleRequest
// skips Stage 2 lowering and sends native wire tools with structured role:"tool"
// history and response_format.
func TestLoopLocalConstrainedCompileFailureKeepsNativeHistory(t *testing.T) {
	t.Setenv(local.ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"

	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
		case "/props":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			bodies = append(bodies, body)
			callNum := len(bodies)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			if callNum == 1 {
				_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"complex_tool","arguments":"{\"x\":\"hello\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"{\"ok\":true}"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	provider := local.New(local.Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "complex_tool",
			Description: "Uses unsupported $ref schema",
			InputSchema: json.RawMessage(`{"type":"object","$defs":{"foo":{"type":"string"}},"properties":{"x":{"$ref":"#/$defs/foo"}}}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "tool output"}
		},
	}); err != nil {
		t.Fatalf("reg.Register: %v", err)
	}

	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}
	if _, err := bus.OnWaterfall(b, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
		e.Request.ResponseFormat = rf
		return next(e)
	}); err != nil {
		t.Fatalf("OnWaterfall: %v", err)
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           model,
		SystemPrompt:    "Be helpful.",
		MaxSteps:        5,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	out, err := loop.Run(context.Background(), userMsg("run complex_tool"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.Final.Text() != `{"ok":true}` {
		t.Fatalf("Final.Text() = %q, want {\"ok\":true}", out.Final.Text())
	}
	if len(bodies) != 2 {
		t.Fatalf("got %d requests, want 2", len(bodies))
	}
	for i, body := range bodies {
		if _, ok := body["grammar"]; ok {
			t.Fatalf("step %d unexpectedly sent grammar", i+1)
		}
		if _, ok := body["tools"]; !ok {
			t.Fatalf("step %d missing native wire tools", i+1)
		}
		if _, ok := body["response_format"]; !ok {
			t.Fatalf("step %d missing response_format", i+1)
		}
		if hasWireLoweredToolText(body) {
			t.Fatalf("step %d sent lowered <tool_call>/<tool_response> alongside native tools: %+v", i+1, body["messages"])
		}
	}
	if !hasWireToolRole(bodies[1]) {
		t.Fatalf("step 2 missing structured role:tool history: %+v", bodies[1]["messages"])
	}
}

// TestLoopLocalConstrainedWaterfallNoToolCallsAndClearToolsSkipsLowering verifies
// that when a bus.Waterfall listener sets NoToolCalls or clears request.Tools
// after earlier tool calls, Loop.assembleRequest runs the request-aware check
// after bus.Waterfall, skips lowering, and keeps structured role:"tool" history.
func TestLoopLocalConstrainedWaterfallNoToolCallsAndClearToolsSkipsLowering(t *testing.T) {
	t.Setenv(local.ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"

	for _, tc := range []struct {
		name   string
		mutate func(req *llm.Request)
	}{
		{
			name: "NoToolCalls",
			mutate: func(req *llm.Request) {
				req.NoToolCalls = true
			},
		},
		{
			name: "ClearedTools",
			mutate: func(req *llm.Request) {
				req.Tools = nil
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					mu.Lock()
					bodies = append(bodies, body)
					callNum := len(bodies)
					mu.Unlock()
					w.Header().Set("Content-Type", "text/event-stream")
					if callNum == 1 {
						// Step 1 runs in constrained text-fallback mode.
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"<tool_call>\n{\"name\":\"echo\",\"arguments\":{\"msg\":\"hi\"}}\n</tool_call>"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
						return
					}
					_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"final answer"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			provider := local.New(local.Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			b := bus.New()
			log := session.NewLog()
			reg := tools.NewRegistry(b)
			if err := reg.Register(tools.Tool{
				Schema: llm.ToolSchema{
					Name:        "echo",
					Description: "Echo a message",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}},"required":["msg"],"additionalProperties":false}`),
				},
				Handler: func(context.Context, tools.Call) tools.Result {
					return tools.Result{Text: "echoed"}
				},
			}); err != nil {
				t.Fatalf("reg.Register: %v", err)
			}

			stepNum := 0
			if _, err := bus.OnWaterfall(b, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
				stepNum++
				if stepNum == 2 {
					tc.mutate(&e.Request)
				}
				return next(e)
			}); err != nil {
				t.Fatalf("OnWaterfall: %v", err)
			}

			loop, err := NewLoop(Config{
				Provider:        provider,
				Model:           model,
				SystemPrompt:    "Be helpful.",
				MaxSteps:        5,
				MaxTokens:       1024,
				AssertInvariant: true,
			}, b, log, reg)
			if err != nil {
				t.Fatalf("NewLoop: %v", err)
			}

			out, err := loop.Run(context.Background(), userMsg("echo hi"))
			if err != nil {
				t.Fatalf("loop.Run: %v", err)
			}
			if out.Final.Text() != "final answer" {
				t.Fatalf("Final.Text() = %q, want final answer", out.Final.Text())
			}
			if len(bodies) != 2 {
				t.Fatalf("got %d requests, want 2", len(bodies))
			}
			// Step 1 ran constrained with grammar.
			if _, ok := bodies[0]["grammar"]; !ok {
				t.Fatalf("step 1 missing grammar")
			}
			// Step 2 skipped lowering and kept structured role:"tool" history without grammar.
			if _, ok := bodies[1]["grammar"]; ok {
				t.Fatalf("step 2 unexpectedly carried grammar")
			}
			if !hasWireToolRole(bodies[1]) {
				t.Fatalf("step 2 missing structured role:tool history: %+v", bodies[1]["messages"])
			}
			if hasWireLoweredToolText(bodies[1]) {
				t.Fatalf("step 2 unexpectedly lowered tool history: %+v", bodies[1]["messages"])
			}
		})
	}
}

// TestLoopLocalMidSessionGrammarRejectionKeepsRetryConsistentThenSwitchesToNative
// drives a 3-step Loop session where step 1 succeeds with a grammar, step 2 hits
// an HTTP 400 or 422 grammar rejection with already-lowered history (retrying in
// ToolModeTextFallback with formatFallbackToolsPrompt and no grammar/tools), and
// step 3 switches cleanly to ToolModeNative with structured role:"tool" history.
func TestLoopLocalMidSessionGrammarRejectionKeepsRetryConsistentThenSwitchesToNative(t *testing.T) {
	t.Setenv(local.ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"` + model + `"}]}`))
				case "/props":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":32768}}`))
				case "/v1/chat/completions":
					raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
					var body map[string]any
					_ = json.Unmarshal(raw, &body)
					mu.Lock()
					bodies = append(bodies, body)
					callNum := len(bodies)
					mu.Unlock()
					switch callNum {
					case 1:
						// Step 1 succeeds with grammar and returns a text <tool_call>.
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"<tool_call>\n{\"name\":\"echo\",\"arguments\":{\"msg\":\"one\"}}\n</tool_call>"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
					case 2:
						// Step 2 initial attempt carries grammar + lowered history; server rejects grammar.
						http.Error(w, `{"error":"failed to parse grammar"}`, status)
					case 3:
						// Step 2 retry stays in ToolModeTextFallback (without grammar) and emits another <tool_call>.
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"<tool_call>\n{\"name\":\"echo\",\"arguments\":{\"msg\":\"two\"}}\n</tool_call>"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
					default:
						// Step 3 runs in ToolModeNative with structured history and finishes.
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"content":"all done"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			provider := local.New(local.Config{BaseURL: srv.URL + "/v1", SupportsTools: true}, nil)
			b := bus.New()
			log := session.NewLog()
			reg := tools.NewRegistry(b)
			if err := reg.Register(tools.Tool{
				Schema: llm.ToolSchema{
					Name:        "echo",
					Description: "Echo a message",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}},"required":["msg"],"additionalProperties":false}`),
				},
				Handler: func(_ context.Context, call tools.Call) tools.Result {
					return tools.Result{Text: "ok:" + string(call.Arguments)}
				},
			}); err != nil {
				t.Fatalf("reg.Register: %v", err)
			}

			loop, err := NewLoop(Config{
				Provider:        provider,
				Model:           model,
				SystemPrompt:    "Be helpful.",
				MaxSteps:        5,
				MaxTokens:       1024,
				AssertInvariant: true,
			}, b, log, reg)
			if err != nil {
				t.Fatalf("NewLoop: %v", err)
			}

			out, err := loop.Run(context.Background(), userMsg("run echo twice"))
			if err != nil {
				t.Fatalf("loop.Run: %v", err)
			}
			if out.Final.Text() != "all done" {
				t.Fatalf("Final.Text() = %q, want all done", out.Final.Text())
			}
			if len(bodies) != 4 {
				t.Fatalf("got %d HTTP requests, want 4 (step1, step2-rejected, step2-retry, step3-native)", len(bodies))
			}

			// Step 2 retry (index 2): no grammar, no native wire tools, system has <tool_call> instructions, lowered history matches.
			retryBody := bodies[2]
			if _, ok := retryBody["grammar"]; ok {
				t.Fatalf("step 2 retry unexpectedly sent grammar")
			}
			if _, ok := retryBody["tools"]; ok {
				t.Fatalf("step 2 retry mixed native wire tools with lowered history")
			}
			if !systemHasFallbackToolPrompt(retryBody) {
				t.Fatalf("step 2 retry missing formatFallbackToolsPrompt in system message")
			}
			if !hasWireLoweredToolText(retryBody) {
				t.Fatalf("step 2 retry missing lowered tool history")
			}

			// Step 3 (index 3): latched rejection switches cleanly to ToolModeNative with structured role:"tool" history.
			nativeBody := bodies[3]
			if _, ok := nativeBody["grammar"]; ok {
				t.Fatalf("step 3 unexpectedly sent grammar")
			}
			if _, ok := nativeBody["tools"]; !ok {
				t.Fatalf("step 3 missing native wire tools")
			}
			if systemHasFallbackToolPrompt(nativeBody) {
				t.Fatalf("step 3 unexpectedly included text-fallback prompt in ToolModeNative")
			}
			if !hasWireToolRole(nativeBody) {
				t.Fatalf("step 3 missing structured role:tool history: %+v", nativeBody["messages"])
			}
			if hasWireLoweredToolText(nativeBody) {
				t.Fatalf("step 3 unexpectedly sent lowered tool text in ToolModeNative: %+v", nativeBody["messages"])
			}
		})
	}
}
