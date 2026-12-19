package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func openAICompatSSE(t *testing.T, content, finishReason string) string {
	t.Helper()
	b, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("marshal content: %v", err)
	}
	return "data: {\"choices\":[{\"delta\":{\"content\":" + string(b) + "}}]}\n\n" +
		"data: {\"choices\":[{\"finish_reason\":\"" + finishReason + "\"}],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":64}}\n\n" +
		"data: [DONE]\n\n"
}

func driveOpenAICompatFallback(
	t *testing.T,
	bodies []string,
	setupTools func(reg *tools.Registry),
) (requests []string, log *session.Log, out Outcome, err error) {
	t.Helper()
	var mu sync.Mutex
	var idx int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20)) // a request is a prompt; 16 MiB is past any this test sends
		mu.Lock()
		requests = append(requests, string(raw))
		i := idx
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		idx++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, bodies[i])
	}))
	t.Cleanup(srv.Close)

	provider := local.New(local.Config{
		BaseURL:           srv.URL,
		AssumeModelServed: true,
		SupportsTools:     true,
	}, nil)

	b := bus.New()
	log = session.NewLog()
	reg := tools.NewRegistry(b)
	if setupTools != nil {
		setupTools(reg)
	}

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           "local-model",
		SystemPrompt:    "p",
		MaxSteps:        5,
		MaxTokens:       2048,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	out, err = loop.Run(context.Background(), userMsg("please do the task"))
	return requests, log, out, err
}

// 1. Unterminated <tool_call> under StopMaxTokens -> reportMalformed with output-cap message.
func TestOpenAICompatFallbackUnterminatedCallTriggersOutputCapReportMalformed(t *testing.T) {
	bodies := []string{
		openAICompatSSE(t, `Writing now. <tool_call>{"name":"write_file","arguments":{"path":"a.go","content":"cut`, "length"),
		openAICompatSSE(t, `Done.`, "stop"),
	}

	reqs, log, out, err := driveOpenAICompatFallback(t, bodies, func(reg *tools.Registry) {
		countingTool(t, reg, tools.Tool{Schema: llm.ToolSchema{Name: "write_file"}})
	})
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}
	if out.Malformed != 1 {
		t.Errorf("out.Malformed = %d, want 1", out.Malformed)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (turn should continue after malformed report)", len(reqs))
	}
	if !strings.Contains(reqs[1], "could not read") || !strings.Contains(reqs[1], "output limit") {
		t.Errorf("second request did not include output-cap malformed prompt:\n%s", reqs[1])
	}
	if strings.Contains(reqs[1], "<tool_call>") {
		t.Errorf("raw <tool_call> markup leaked into second request:\n%s", reqs[1])
	}
	if out.Final.Text() != "Done." {
		t.Errorf("Final.Text() = %q, want %q", out.Final.Text(), "Done.")
	}
	var loggedMalformed int
	for _, ev := range log.Events() {
		if ev.Type == session.MalformedToolCall {
			loggedMalformed++
		}
	}
	if loggedMalformed != 1 {
		t.Errorf("logged MalformedToolCall events = %d, want 1", loggedMalformed)
	}
}

// 2. Closed <tool_call> with broken JSON, scalar arguments, or unclosed XML -> reportMalformed.
func TestOpenAICompatFallbackClosedBrokenCallTriggersReportMalformed(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"broken json", `<tool_call>{"name":"read_file","arguments":{broken}</tool_call>`},
		{"scalar arguments", `<tool_call>{"name":"read_file","arguments":42}</tool_call>`},
		{"unclosed xml parameter", `<tool_call><function=read_file><parameter=path>a.go</tool_call>`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bodies := []string{
				openAICompatSSE(t, tc.content, "stop"),
				openAICompatSSE(t, "Recovered.", "stop"),
			}
			reqs, _, out, err := driveOpenAICompatFallback(t, bodies, func(reg *tools.Registry) {
				countingTool(t, reg, tools.Tool{Schema: llm.ToolSchema{Name: "read_file"}})
			})
			if err != nil {
				t.Fatalf("Loop.Run: %v", err)
			}
			if out.Malformed != 1 {
				t.Errorf("out.Malformed = %d, want 1", out.Malformed)
			}
			if len(reqs) != 2 {
				t.Fatalf("requests = %d, want 2", len(reqs))
			}
			if !strings.Contains(reqs[1], "could not read") || !strings.Contains(reqs[1], "Send the call again in full.") {
				t.Errorf("second request did not include malformed retry prompt:\n%s", reqs[1])
			}
		})
	}
}

// 3. Offered tool with "arguments": null or "parameters": null executes on first attempt with {}.
func TestOpenAICompatFallbackNullArgumentsExecuteWithEmptyObject(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"arguments null", `<tool_call>{"name":"status","arguments":null}</tool_call>`},
		{"parameters null", `<tool_call>{"name":"status","parameters":null}</tool_call>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran atomic.Int32
			var gotArgs string
			bodies := []string{
				openAICompatSSE(t, tc.content, "stop"),
				openAICompatSSE(t, "Status checked.", "stop"),
			}
			_, _, out, err := driveOpenAICompatFallback(t, bodies, func(reg *tools.Registry) {
				if err := reg.Register(tools.Tool{
					Schema: llm.ToolSchema{Name: "status"},
					Handler: func(_ context.Context, call tools.Call) tools.Result {
						ran.Add(1)
						gotArgs = string(call.Arguments)
						return tools.Result{Text: "ok"}
					},
				}); err != nil {
					t.Fatal(err)
				}
			})
			if err != nil {
				t.Fatalf("Loop.Run: %v", err)
			}
			if out.Malformed != 0 {
				t.Errorf("out.Malformed = %d, want 0", out.Malformed)
			}
			if ran.Load() != 1 {
				t.Fatalf("status handler ran %d times, want 1", ran.Load())
			}
			if gotArgs != "{}" {
				t.Errorf("arguments = %q, want {}", gotArgs)
			}
		})
	}
}

// 4. Syntactically valid <tool_call> for a registered inactive tool returns InactiveNote instead of closing the turn.
func TestOpenAICompatFallbackInactiveToolReceivesInactiveNote(t *testing.T) {
	var specialRan *atomic.Int32
	bodies := []string{
		openAICompatSSE(t, `<tool_call>{"name":"specialized_tool","arguments":{}}</tool_call>`, "stop"),
		openAICompatSSE(t, `I will activate it first.`, "stop"),
	}
	reqs, _, out, err := driveOpenAICompatFallback(t, bodies, func(reg *tools.Registry) {
		if err := reg.Register(tools.Tool{
			Schema: llm.ToolSchema{Name: tools.ActivateToolName},
			Group:  tools.GroupCore,
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: "activated"}
			},
		}); err != nil {
			t.Fatal(err)
		}
		specialRan = countingTool(t, reg, tools.Tool{
			Schema:   llm.ToolSchema{Name: "specialized_tool"},
			Group:    "specialized",
			Extended: true,
		})
		reg.EnableDynamic(tools.ActivateToolName)
	})
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}
	if specialRan.Load() != 0 {
		t.Fatalf("inactive tool handler ran %d times, want 0", specialRan.Load())
	}
	if out.Malformed != 0 {
		t.Errorf("out.Malformed = %d, want 0", out.Malformed)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (turn should continue with InactiveNote rather than closing)", len(reqs))
	}
	if !strings.Contains(reqs[1], tools.ActivateToolName) || !strings.Contains(reqs[1], "specialized") {
		t.Errorf("second request did not carry InactiveNote for specialized_tool:\n%s", reqs[1])
	}
}

// 5. Mixed response with one valid <tool_call> and one malformed <tool_call> dispatches the valid call and reports the broken one.
func TestOpenAICompatFallbackMixedValidAndMalformedDispatchesAndContinues(t *testing.T) {
	var readRan *atomic.Int32
	bodies := []string{
		openAICompatSSE(t,
			`<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`+
				`<tool_call>{"name":"write_file","arguments":{"path":"b.go","content":"cut`,
			"length"),
		openAICompatSSE(t, `Retried and finished.`, "stop"),
	}
	reqs, _, out, err := driveOpenAICompatFallback(t, bodies, func(reg *tools.Registry) {
		readRan = countingTool(t, reg, tools.Tool{Schema: llm.ToolSchema{Name: "read_file"}})
		countingTool(t, reg, tools.Tool{Schema: llm.ToolSchema{Name: "write_file"}})
	})
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}
	if readRan.Load() != 1 {
		t.Fatalf("valid sibling read_file ran %d times, want 1", readRan.Load())
	}
	if out.Malformed != 1 {
		t.Errorf("out.Malformed = %d, want 1", out.Malformed)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if !strings.Contains(reqs[1], "ran read_file") {
		t.Errorf("second request missing tool result from valid sibling:\n%s", reqs[1])
	}
	if !strings.Contains(reqs[1], "could not read") || !strings.Contains(reqs[1], "output limit") {
		t.Errorf("second request missing malformed report for truncated sibling:\n%s", reqs[1])
	}
}

// 6. Unterminated fenced JSON call under StopMaxTokens -> reportMalformed with output-cap message and no leaked fence markup.
func TestOpenAICompatFallbackUnterminatedFencedCallTriggersOutputCapReportMalformed(t *testing.T) {
	bodies := []string{
		openAICompatSSE(t, "Writing now.\n```json\n{\"name\":\"write_file\",\"arguments\":{\"path\":\"a.go\",\"content\":\"cut", "length"),
		openAICompatSSE(t, "Done.", "stop"),
	}

	reqs, log, out, err := driveOpenAICompatFallback(t, bodies, func(reg *tools.Registry) {
		countingTool(t, reg, tools.Tool{Schema: llm.ToolSchema{Name: "write_file"}})
	})
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}
	if out.Malformed != 1 {
		t.Errorf("out.Malformed = %d, want 1", out.Malformed)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (turn should continue after malformed report)", len(reqs))
	}
	if !strings.Contains(reqs[1], "could not read") || !strings.Contains(reqs[1], "output limit") {
		t.Errorf("second request did not include output-cap malformed prompt:\n%s", reqs[1])
	}
	if strings.Contains(reqs[1], "```") {
		t.Errorf("raw fence markup leaked into second request:\n%s", reqs[1])
	}
	if out.Final.Text() != "Done." {
		t.Errorf("Final.Text() = %q, want %q", out.Final.Text(), "Done.")
	}
	var loggedMalformed int
	for _, ev := range log.Events() {
		if ev.Type == session.MalformedToolCall {
			loggedMalformed++
		}
	}
	if loggedMalformed != 1 {
		t.Errorf("logged MalformedToolCall events = %d, want 1", loggedMalformed)
	}
}

func TestLoopConstrainedLlamaCPPDefersToolHistoryLoweringToWireEncoding(t *testing.T) {
	t.Setenv(local.ConstrainedToolsEnvVar, "1")
	const model = "qwen-local"

	t.Run("mid-session grammar rejection restores native tool roles without violating invariant", func(t *testing.T) {
		var mu sync.Mutex
		var chatBodies []map[string]any
		var chatCalls atomic.Int64

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"`+model+`"}]}`)
			case "/props":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"default_generation_settings":{"n_ctx":32768}}`)
			case "/v1/chat/completions":
				n := chatCalls.Add(1)
				raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				mu.Lock()
				chatBodies = append(chatBodies, body)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, openAICompatSSE(t, "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>", "stop"))
					return
				}
				if _, hasGrammar := body["grammar"]; hasGrammar {
					http.Error(w, `{"error":"failed to parse grammar"}`, http.StatusUnprocessableEntity)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if n == 3 {
					_, _ = io.WriteString(w, openAICompatSSE(t, "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}\n</tool_call>", "stop"))
					return
				}
				_, _ = io.WriteString(w, openAICompatSSE(t, "All done.", "stop"))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		provider := local.New(local.Config{
			BaseURL:       srv.URL + "/v1",
			SupportsTools: true,
		}, nil)

		b := bus.New()
		var sawStructuredInWaterfall atomic.Bool
		if _, err := bus.OnWaterfall(b, func(ev LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
			for _, m := range ev.Request.Messages {
				for _, blk := range m.Content {
					if _, ok := blk.(llm.ToolResultBlock); ok {
						sawStructuredInWaterfall.Store(true)
					}
				}
			}
			return next(ev)
		}); err != nil {
			t.Fatalf("OnWaterfall: %v", err)
		}

		log := session.NewLog()
		reg := tools.NewRegistry(b)
		countingTool(t, reg, tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "read_file",
				Description: "Read a file",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
			},
		})

		loop, err := NewLoop(Config{
			Provider:        provider,
			Model:           model,
			SystemPrompt:    "Be concise.",
			MaxSteps:        5,
			MaxTokens:       2048,
			AssertInvariant: true,
		}, b, log, reg)
		if err != nil {
			t.Fatalf("NewLoop: %v", err)
		}

		out, err := loop.Run(context.Background(), userMsg("read a.go"))
		if err != nil {
			t.Fatalf("Loop.Run: %v", err)
		}
		if out.Final.Text() != "All done." {
			t.Fatalf("Final.Text() = %q, want %q", out.Final.Text(), "All done.")
		}
		if !sawStructuredInWaterfall.Load() {
			t.Fatal("bus.Waterfall did not observe structured ToolResultBlock on step 2")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(chatBodies) != 4 {
			t.Fatalf("chat requests = %d, want 4 (step 1 + step 2 grammar reject + step 2 text-fallback retry + step 3 native)", len(chatBodies))
		}
		// Step 2 retry (index 2) stays consistent with Stage-2 lowered history: no grammar, no native wire tools.
		retryBody := chatBodies[2]
		if _, ok := retryBody["grammar"]; ok {
			t.Fatalf("step 2 retry unexpectedly carried grammar")
		}
		if _, ok := retryBody["tools"]; ok {
			t.Fatalf("step 2 retry mixed native wire tools with lowered history")
		}
		// Step 3 (index 3) must carry native wire tools and native role:"tool" history with no lowered tags.
		nativeBody := chatBodies[3]
		if _, ok := nativeBody["grammar"]; ok {
			t.Fatalf("step 3 unexpectedly carried grammar")
		}
		if _, ok := nativeBody["tools"]; !ok {
			t.Fatalf("step 3 missing native wire tools")
		}
		rawNative, _ := json.Marshal(nativeBody)
		if strings.Contains(string(rawNative), "<tool_call>") || strings.Contains(string(rawNative), "<tool_response>") {
			t.Fatalf("step 3 leaked lowered tool tags:\n%s", rawNative)
		}
		msgs, _ := nativeBody["messages"].([]any)
		var sawToolRole, sawAssistantCall bool
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if mm["role"] == "assistant" && mm["tool_calls"] != nil {
				sawAssistantCall = true
			}
			if mm["role"] == "tool" {
				sawToolRole = true
			}
		}
		if !sawAssistantCall || !sawToolRole {
			t.Fatalf("step 3 missing native tool roles: assistantCall=%v toolRole=%v msgs=%+v", sawAssistantCall, sawToolRole, msgs)
		}
	})
}
