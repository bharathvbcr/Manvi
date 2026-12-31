package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestAccountingProxyOpenAINonStreamingAndSamplingInjection(t *testing.T) {
	var (
		mu       sync.Mutex
		gotBody  map[string]any
		gotAuth  string
		gotPath  string
		gotQuery string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		_ = json.Unmarshal(raw, &gotBody)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-1",
			"object": "chat.completion",
			"choices": [{
				"index": 0,
				"message": {
					"role": "assistant",
					"content": null,
					"tool_calls": [
						{"id": "call_1", "type": "function", "function": {"name": "read_file", "arguments": "{}"}},
						{"id": "call_2", "type": "function", "function": {"name": "run_cmd", "arguments": "{}"}}
					]
				},
				"finish_reason": "tool_calls"
			}],
			"usage": {"prompt_tokens": 310, "completion_tokens": 45, "total_tokens": 355}
		}`))
	}))
	defer upstream.Close()

	t.Setenv("OPENAI_API_KEY", "sk-must-never-be-injected")
	temp := 0.2
	seed := 42
	topP := 0.85
	proxy, err := startAccountingProxy(context.Background(), accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
		MaxSteps:        5,
		Temperature:     &temp,
		Seed:            &seed,
		TopP:            &topP,
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if !strings.HasPrefix(proxy.URL(), "http://127.0.0.1:") || !strings.HasSuffix(proxy.URL(), "/v1") {
		t.Fatalf("proxy.URL() = %q, want loopback http://127.0.0.1:<port>/v1", proxy.URL())
	}

	reqBody := `{"model":"qwen2.5","messages":[{"role":"user","content":"hi"}],"temperature":0.9}`
	resp, err := http.Post(proxy.URL()+"/chat/completions?foo=bar", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST through proxy: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/v1/chat/completions" || gotQuery != "foo=bar" {
		t.Fatalf("upstream path/query = %q?%q, want /v1/chat/completions?foo=bar", gotPath, gotQuery)
	}
	if strings.Contains(gotAuth, "sk-must-never-be-injected") {
		t.Fatalf("proxy leaked host OPENAI_API_KEY into Authorization header: %q", gotAuth)
	}
	if gotBody["temperature"] != 0.2 {
		t.Errorf("temperature = %v, want 0.2", gotBody["temperature"])
	}
	if gotBody["seed"] != float64(42) {
		t.Errorf("seed = %v, want 42", gotBody["seed"])
	}
	if gotBody["top_p"] != 0.85 {
		t.Errorf("top_p = %v, want 0.85", gotBody["top_p"])
	}

	snap := proxy.Snapshot()
	if snap.Steps != 1 {
		t.Errorf("Steps = %d, want 1", snap.Steps)
	}
	if snap.PromptTokens != 310 || !snap.SawPromptTokens {
		t.Errorf("PromptTokens = %d (saw=%v), want 310 (true)", snap.PromptTokens, snap.SawPromptTokens)
	}
	if snap.OutputTokens != 45 || !snap.SawOutputTokens {
		t.Errorf("OutputTokens = %d (saw=%v), want 45 (true)", snap.OutputTokens, snap.SawOutputTokens)
	}
	if snap.ToolCalls != 2 {
		t.Errorf("ToolCalls = %d, want 2", snap.ToolCalls)
	}
	if snap.ToolErrors != 0 {
		t.Errorf("ToolErrors = %d, want 0", snap.ToolErrors)
	}
}

func TestAccountingProxyOpenAIStreamingAndToolErrorDeduplication(t *testing.T) {
	var (
		mu                sync.Mutex
		sawIncludeUsage   bool
		upstreamCallCount int
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)

		mu.Lock()
		upstreamCallCount++
		callNum := upstreamCallCount
		if so, ok := body["stream_options"].(map[string]any); ok {
			if inc, ok := so["include_usage"].(bool); ok && inc {
				sawIncludeUsage = true
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		if callNum == 1 {
			// Streamed tool call split across 2 delta chunks with the same index/id.
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_a\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"cmd\\\"\"}}]}}]}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\":\\\"false\\\"}\"}}]}}]}\n\n")
			_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30}}\n\n")
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Fixed.\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"c2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":200,\"completion_tokens\":15}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	proxy, err := startAccountingProxy(context.Background(), accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
		MaxSteps:        5,
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// Turn 1: streaming request without stream_options -> proxy must inject stream_options.include_usage=true.
	r1, err := http.Post(proxy.URL()+"/chat/completions", "application/json", strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"go"}]}`))
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	_, _ = io.ReadAll(io.LimitReader(r1.Body, 1<<20))
	_ = r1.Body.Close()

	// Turn 2: history contains tool result with error status.
	turn2Body := `{"model":"m","stream":true,"messages":[
		{"role":"user","content":"go"},
		{"role":"assistant","tool_calls":[{"id":"call_a","type":"function","function":{"name":"bash","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_a","is_error":true,"content":"command failed"}
	]}`
	r2, err := http.Post(proxy.URL()+"/chat/completions", "application/json", strings.NewReader(turn2Body))
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	_, _ = io.ReadAll(io.LimitReader(r2.Body, 1<<20))
	_ = r2.Body.Close()

	// Turn 3: repeats call_a error in history plus a new JSON error tool result call_b.
	turn3Body := `{"model":"m","stream":true,"messages":[
		{"role":"user","content":"go"},
		{"role":"tool","tool_call_id":"call_a","is_error":true,"content":"command failed"},
		{"role":"tool","tool_call_id":"call_b","content":"{\"status\":\"error\",\"error\":\"permission denied\"}"}
	]}`
	r3, err := http.Post(proxy.URL()+"/chat/completions", "application/json", strings.NewReader(turn3Body))
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	_, _ = io.ReadAll(io.LimitReader(r3.Body, 1<<20))
	_ = r3.Body.Close()

	mu.Lock()
	inc := sawIncludeUsage
	mu.Unlock()
	if !inc {
		t.Fatalf("proxy did not inject stream_options.include_usage=true on OpenAI streaming request")
	}

	snap := proxy.Snapshot()
	if snap.Steps != 3 {
		t.Errorf("Steps = %d, want 3", snap.Steps)
	}
	if snap.PromptTokens != 520 || !snap.SawPromptTokens {
		t.Errorf("PromptTokens = %d (saw=%v), want 520 (120+200+200)", snap.PromptTokens, snap.SawPromptTokens)
	}
	if snap.OutputTokens != 60 || !snap.SawOutputTokens {
		t.Errorf("OutputTokens = %d (saw=%v), want 60 (30+15+15)", snap.OutputTokens, snap.SawOutputTokens)
	}
	if snap.ToolCalls != 1 {
		t.Errorf("ToolCalls = %d, want 1 (chunked delta deduplicated)", snap.ToolCalls)
	}
	if snap.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d, want 2 (call_a deduplicated across turns + call_b)", snap.ToolErrors)
	}
}

func TestAccountingProxyOpenAIResponsesAndAnthropicMessages(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "resp_1",
				"output": [
					{"type": "function_call", "id": "fc_1", "call_id": "call_r1", "name": "edit", "arguments": "{}"}
				],
				"usage": {"input_tokens": 150, "output_tokens": 25}
			}`))
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":210,\"output_tokens\":1}}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"read\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":40}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	proxy, err := startAccountingProxy(context.Background(), accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
		MaxSteps:        10,
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// OpenAI /v1/responses with a function_call_output error in input.
	resp1, err := http.Post(proxy.URL()+"/responses", "application/json", strings.NewReader(`{
		"model": "gpt-5",
		"input": [{"type": "function_call_output", "call_id": "call_prev", "status": "error", "output": "boom"}]
	}`))
	if err != nil {
		t.Fatalf("POST /responses: %v", err)
	}
	_, _ = io.ReadAll(io.LimitReader(resp1.Body, 1<<20))
	_ = resp1.Body.Close()

	// Anthropic /v1/messages SSE with a tool_result is_error:true in messages.
	resp2, err := http.Post(proxy.URL()+"/messages", "application/json", strings.NewReader(`{
		"model": "claude-sonnet",
		"stream": true,
		"messages": [{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "toolu_prev", "is_error": true, "content": "failed"}]}]
	}`))
	if err != nil {
		t.Fatalf("POST /messages: %v", err)
	}
	// The upstream reply is short enough to carry a length. Passed on, it would
	// let a client finish reading before the proxy has counted the reply.
	if resp2.ContentLength != -1 {
		t.Errorf("ContentLength = %d, want -1: the body must end only once the reply is counted", resp2.ContentLength)
	}
	_, _ = io.ReadAll(io.LimitReader(resp2.Body, 1<<20))
	_ = resp2.Body.Close()

	snap := proxy.Snapshot()
	if snap.Steps != 2 {
		t.Errorf("Steps = %d, want 2", snap.Steps)
	}
	if snap.PromptTokens != 360 || !snap.SawPromptTokens {
		t.Errorf("PromptTokens = %d (saw=%v), want 360 (150+210)", snap.PromptTokens, snap.SawPromptTokens)
	}
	if snap.OutputTokens != 65 || !snap.SawOutputTokens {
		t.Errorf("OutputTokens = %d (saw=%v), want 65 (25+40)", snap.OutputTokens, snap.SawOutputTokens)
	}
	if snap.ToolCalls != 2 {
		t.Errorf("ToolCalls = %d, want 2 (1 responses + 1 anthropic)", snap.ToolCalls)
	}
	if snap.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d, want 2 (1 responses + 1 anthropic)", snap.ToolErrors)
	}
}

func TestAccountingProxyMaxStepsCapAndMissingUsagePreserved(t *testing.T) {
	var upstreamLLMCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"}]}`))
			return
		}
		upstreamLLMCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// Intentionally omit usage block to verify proxy does not fabricate zeros.
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	proxy, err := startAccountingProxy(context.Background(), accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
		MaxSteps:        2,
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// Non-LLM request (/v1/models) must not consume steps.
	mResp, err := http.Get(proxy.URL() + "/models")
	if err != nil {
		t.Fatalf("GET /models: %v", err)
	}
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /models status = %d, want 200", mResp.StatusCode)
	}

	for i := 1; i <= 2; i++ {
		resp, err := http.Post(proxy.URL()+"/chat/completions", "application/json", strings.NewReader(`{"model":"m","messages":[]}`))
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("step %d status = %d, want 200", i, resp.StatusCode)
		}
	}

	// Step 3 must be rejected locally with a status clients do not retry, and never reach upstream.
	resp3, err := http.Post(proxy.URL()+"/chat/completions", "application/json", strings.NewReader(`{"model":"m","messages":[]}`))
	if err != nil {
		t.Fatalf("step 3: %v", err)
	}
	_, _ = io.ReadAll(io.LimitReader(resp3.Body, 1<<20))
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("step 3 status = %d, want 403", resp3.StatusCode)
	}
	if got := upstreamLLMCalls.Load(); got != 2 {
		t.Fatalf("upstreamLLMCalls = %d, want 2 (step 3 must be blocked)", got)
	}

	out := newMissingDriverOutcome()
	out.Finished = true
	out.StopReason = "end_turn"
	out.WallS = 900 // what a client spends on retries after the limit
	proxy.MergeInto(&out)
	if out.WallS > 60 {
		t.Errorf("WallS = %v, want the time up to the limit", out.WallS)
	}
	if out.Steps != 2 || out.StepsMissing {
		t.Errorf("Steps = %d (missing=%v), want 2 (false)", out.Steps, out.StepsMissing)
	}
	if !out.PromptTokensMissing || !out.OutputTokensMissing {
		t.Errorf("missing usage must remain missing: promptMissing=%v outputMissing=%v", out.PromptTokensMissing, out.OutputTokensMissing)
	}
	if out.StopReason != "max_steps" || out.Finished {
		t.Errorf("MaxStepsHit outcome = (stop=%q, finished=%v), want (max_steps, false)", out.StopReason, out.Finished)
	}
}

func TestGenericCLIDriversRouteThroughAccountingProxyWithPlainTextStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		msgs, _ := body["messages"].([]any)
		w.Header().Set("Content-Type", "application/json")
		if len(msgs) <= 1 {
			_, _ = w.Write([]byte(`{
				"id": "chatcmpl-1",
				"choices": [{
					"index": 0,
					"message": {
						"role": "assistant",
						"tool_calls": [{"id": "tc-1", "type": "function", "function": {"name": "bash", "arguments": "{}"}}]
					},
					"finish_reason": "tool_calls"
				}],
				"usage": {"prompt_tokens": 100, "completion_tokens": 20}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"id": "chatcmpl-2",
			"choices": [{
				"index": 0,
				"message": {"role": "assistant", "content": "All done."},
				"finish_reason": "stop"
			}],
			"usage": {"prompt_tokens": 150, "completion_tokens": 30}
		}`))
	}))
	defer upstream.Close()

	peers := []struct {
		name      string
		helpMatch string
		goodHelp  string
	}{
		{
			name:      "aider",
			helpMatch: `[ "$1" = "--help" ]`,
			goodHelp:  "usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG\n",
		},
		{
			name:      "opencode",
			helpMatch: `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			goodHelp:  "Usage: opencode run --model <id> --base-url <url> -- <prompt>\n",
		},
		{
			name:      "pi",
			helpMatch: `[ "$1" = "--help" ]`,
			goodHelp:  "Usage: pi --print --provider <name> --model <id>\n",
		},
		{
			name:      "openhands",
			helpMatch: `[ "$1" = "--help" ]`,
			goodHelp:  "Usage: openhands --headless --override-with-envs --model <id> --base-url <url> --task <prompt>\n",
		},
		{
			name:      "swe-agent",
			helpMatch: `[ "$1" = "run" ] && [ "$2" = "--help" ]`,
			goodHelp:  "sweagent run --config config/default.yaml --agent.model.name \"gpt-4o\" \\\n    --env.deployment.type=modal --env.repo.path /path/to/repo \\\n    --problem_statement.path=/path/to/problem_statement.md\n",
		},
	}

	temp := 0.0
	seed := 7
	topP := 1.0

	for _, tc := range peers {
		t.Run(tc.name, func(t *testing.T) {
			// Mock peer CLI prints only plain text (no telemetry) and makes two HTTP calls to $OPENAI_BASE_URL.
			script := "if [ \"$1\" = \"--version\" ]; then echo '" + tc.name + " 1.0.0'; exit 0; fi\n" +
				"if " + tc.helpMatch + "; then printf '%s' '" + tc.goodHelp + "'; exit 0; fi\n" +
				"python3 -c '\n" +
				"import os, urllib.request\n" +
				"base = os.environ[\"OPENAI_BASE_URL\"].rstrip(\"/\")\n" +
				"req1 = urllib.request.Request(base + \"/chat/completions\", data=b\"{\\\"model\\\":\\\"m\\\",\\\"messages\\\":[{\\\"role\\\":\\\"user\\\",\\\"content\\\":\\\"hi\\\"}]}\", headers={\"Content-Type\":\"application/json\"})\n" +
				"urllib.request.urlopen(req1).read()\n" +
				"req2 = urllib.request.Request(base + \"/chat/completions\", data=b\"{\\\"model\\\":\\\"m\\\",\\\"messages\\\":[{\\\"role\\\":\\\"user\\\",\\\"content\\\":\\\"hi\\\"},{\\\"role\\\":\\\"tool\\\",\\\"tool_call_id\\\":\\\"tc-1\\\",\\\"is_error\\\":true,\\\"content\\\":\\\"err\\\"}]}\", headers={\"Content-Type\":\"application/json\"})\n" +
				"urllib.request.urlopen(req2).read()\n" +
				"'\n" +
				"echo 'plain text output with no telemetry'\n"
			bin := writeScript(t, tc.name+"-proxy-e2e", script)
			drv, err := ResolveDriver(tc.name, DriverFactoryConfig{Binaries: map[string]string{tc.name: bin}})
			if err != nil {
				t.Fatalf("ResolveDriver(%s): %v", tc.name, err)
			}
			out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
				Task:          Task{Instruction: "Solve the task"},
				SandboxDir:    t.TempDir(),
				PrivateTmpDir: t.TempDir(),
				Provider:      "local",
				Model:         "qwen2.5-0.5b-instruct",
				BaseURL:       upstream.URL + "/v1",
				MaxSteps:      5,
				Temperature:   &temp,
				Seed:          &seed,
				TopP:          &topP,
				Timeout:       10 * time.Second,
			})
			if err != nil {
				t.Fatalf("RunEpisode(%s): %v", tc.name, err)
			}
			if !out.Finished || out.ExitCode != 0 {
				t.Fatalf("RunEpisode(%s) failed: %+v", tc.name, out)
			}
			if out.PromptTokensMissing || out.PromptTokens != 250 {
				t.Errorf("%s PromptTokens = %d (missing=%v), want 250 (false)", tc.name, out.PromptTokens, out.PromptTokensMissing)
			}
			if out.OutputTokensMissing || out.OutputTokens != 50 {
				t.Errorf("%s OutputTokens = %d (missing=%v), want 50 (false)", tc.name, out.OutputTokens, out.OutputTokensMissing)
			}
			if out.StepsMissing || out.Steps != 2 {
				t.Errorf("%s Steps = %d (missing=%v), want 2 (false)", tc.name, out.Steps, out.StepsMissing)
			}
			if out.ToolCallsMissing || out.ToolCalls != 1 {
				t.Errorf("%s ToolCalls = %d (missing=%v), want 1 (false)", tc.name, out.ToolCalls, out.ToolCallsMissing)
			}
			if out.ToolErrorsMissing || out.ToolErrors != 1 {
				t.Errorf("%s ToolErrors = %d (missing=%v), want 1 (false)", tc.name, out.ToolErrors, out.ToolErrorsMissing)
			}

			// Verify serialized EpisodeRow JSON has non-null fields for all 5 metrics.
			row := EpisodeRow{
				Task:                "t",
				Harness:             tc.name,
				Steps:               out.Steps,
				StepsMissing:        out.StepsMissing,
				ToolCalls:           out.ToolCalls,
				ToolCallsMissing:    out.ToolCallsMissing,
				PromptTokens:        out.PromptTokens,
				PromptTokensMissing: out.PromptTokensMissing,
				OutputTokens:        out.OutputTokens,
				OutputTokensMissing: out.OutputTokensMissing,
				ToolErrors:          out.ToolErrors,
				ToolErrorsMissing:   out.ToolErrorsMissing,
			}
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatalf("marshal EpisodeRow: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal EpisodeRow: %v", err)
			}
			for _, field := range []string{"prompt_tokens", "output_tokens", "steps", "tool_calls", "tool_errors"} {
				if decoded[field] == nil {
					t.Errorf("%s EpisodeRow JSON field %q is null: %s", tc.name, field, string(raw))
				}
			}
		})
	}
}

func TestAccountingProxyContextCancellationClosesCleanly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	ctx, cancel := context.WithCancel(context.Background())
	proxy, err := startAccountingProxy(ctx, accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	proxyURL := proxy.URL()
	cancel()
	if err := proxy.Close(); err != nil {
		t.Fatalf("proxy.Close(): %v", err)
	}
	// Listener must be closed and refuse new connections.
	client := &http.Client{Timeout: 500 * time.Millisecond}
	resp, err := client.Post(proxyURL+"/chat/completions", "application/json", bytes.NewReader([]byte(`{}`)))
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected connection failure after proxy shutdown, got status %d", resp.StatusCode)
	}
}

func TestClaudeAndCodexDriversWireLocalBaseURLThroughAccountingProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binaries need POSIX /bin/sh")
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/messages" {
			_, _ = w.Write([]byte(`{"id":"msg_1","content":[{"type":"tool_use","id":"tu_1","name":"bash"}],"usage":{"input_tokens":77,"output_tokens":13}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl_1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":88,"completion_tokens":22}}`))
	}))
	defer upstream.Close()

	t.Run("CodexDriver", func(t *testing.T) {
		script := "python3 -c '\n" +
			"import os, urllib.request\n" +
			"base = os.environ[\"OPENAI_BASE_URL\"].rstrip(\"/\")\n" +
			"req = urllib.request.Request(base + \"/chat/completions\", data=b\"{\\\"model\\\":\\\"m\\\",\\\"messages\\\":[]}\", headers={\"Content-Type\":\"application/json\"})\n" +
			"urllib.request.urlopen(req).read()\n" +
			"'\n" +
			"exit 1\n"
		bin := writeScript(t, "fake-codex-proxy", script)
		drv := &CodexDriver{Binary: bin}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Instruction: "hi"},
			SandboxDir: t.TempDir(),
			Provider:   "local",
			Model:      "qwen2.5",
			BaseURL:    upstream.URL + "/v1",
			MaxSteps:   5,
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("CodexDriver.RunEpisode: %v", err)
		}
		if out.PromptTokensMissing || out.PromptTokens != 88 || out.OutputTokensMissing || out.OutputTokens != 22 || out.Steps != 1 {
			t.Fatalf("CodexDriver proxy metrics = (prompt=%d missing=%v, out=%d missing=%v, steps=%d), want (88, 22, 1)",
				out.PromptTokens, out.PromptTokensMissing, out.OutputTokens, out.OutputTokensMissing, out.Steps)
		}
	})

	t.Run("ClaudeDriver", func(t *testing.T) {
		if _, err := exec.LookPath("node"); err != nil {
			t.Skip("node not on PATH")
		}
		script := `#!/usr/bin/env node
if (process.argv.includes("--version")) {
  console.log("2.1.328 (Claude Code)");
  process.exit(0);
}
const base = (process.env.ANTHROPIC_BASE_URL || "").replace(/\/+$/, "");
if (!base) process.exit(2);
fetch(base + "/v1/messages", { // the path the real Claude Code requests
  method: "POST",
  headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ model: "m", messages: [] }),
}).then((r) => r.text()).then(() => process.exit(1)).catch(() => process.exit(3));
`
		bin := filepath.Join(t.TempDir(), "fake-claude-proxy")
		if err := execfiletest.WriteFile(bin, []byte(script)); err != nil {
			t.Fatalf("write fake claude: %v", err)
		}
		drv := &ClaudeDriver{Binary: bin}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Instruction: "hi"},
			SandboxDir: t.TempDir(),
			Provider:   "local",
			Model:      "qwen2.5",
			BaseURL:    upstream.URL + "/v1",
			MaxSteps:   5,
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("ClaudeDriver.RunEpisode: %v", err)
		}
		if out.PromptTokensMissing || out.PromptTokens != 77 || out.OutputTokensMissing || out.OutputTokens != 13 || out.ToolCalls != 1 || out.Steps != 1 {
			t.Fatalf("ClaudeDriver proxy metrics = (prompt=%d missing=%v, out=%d missing=%v, calls=%d, steps=%d, errs=%v), want (77, 13, 1, 1)",
				out.PromptTokens, out.PromptTokensMissing, out.OutputTokens, out.OutputTokensMissing, out.ToolCalls, out.Steps, out.Errors)
		}
	})
}

// Claude Code's rows showed a twenty-eighth of the prompt tokens it really used.
func TestAnthropicCachedPromptTokensAreCounted(t *testing.T) {
	var res responseMetrics
	extractUsageMap(map[string]any{"input_tokens": 80.0, "cache_read_input_tokens": 12000.0, "cache_creation_input_tokens": 20.0, "output_tokens": 5.0}, &res)
	if res.promptTokens != 12100 {
		t.Errorf("promptTokens = %d, want 12100", res.promptTokens)
	}
}

// SWE-agent sends a failed tool call back as plain text. A zero would claim it had none.
func TestToolErrorsNobodyCouldSeeAreNotRecordedAsZero(t *testing.T) {
	out := newMissingDriverOutcome()
	(&accountingProxy{steps: 3, toolCalls: 2}).MergeInto(&out)
	if !out.ToolErrorsMissing {
		t.Error("tool errors recorded as 0 though the format has no error mark")
	}
	out = newMissingDriverOutcome()
	(&accountingProxy{steps: 3, toolCalls: 2, sawAnthropic: true}).MergeInto(&out)
	if out.ToolErrorsMissing {
		t.Error("the Anthropic format marks errors, so none is a count of 0")
	}
}

func TestAccountingProxyUniformWireToolErrorRubric(t *testing.T) {
	var step int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step++
		switch r.URL.Path {
		case "/v1/chat/completions":
			if step == 1 {
				// 1 valid call, 1 malformed JSON args, 1 unknown tool name.
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{
					"id":"c1",
					"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[
						{"id":"tc1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"calc.py\"}"}},
						{"id":"tc2","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}},
						{"id":"tc3","type":"function","function":{"name":"nonexistent_tool","arguments":"{}"}}
					]}}]
				}`))
				return
			}
			// HTTP 400 protocol rejection for malformed tool schema/call.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid tool_calls arguments JSON"}}`))
		case "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"r1",
				"output":[
					{"type":"function_call","id":"fc1","name":"read_file","arguments":"{\"path\":\"notes.txt\"}"},
					{"type":"function_call","id":"fc2","name":"read_file","arguments":"{bad-json"}
				]
			}`))
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu1\",\"name\":\"read_file\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\"}}\n\n")
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	proxy, err := startAccountingProxy(context.Background(), accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
		MaxSteps:        10,
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	post := func(path, body string) {
		t.Helper()
		resp, err := http.Post(proxy.URL()+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}

	// Step 1: OpenAI Chat with declared tool "read_file" + plain-text tool result error in history.
	post("/chat/completions", `{
		"model":"m",
		"tools":[{"type":"function","function":{"name":"read_file"}}],
		"messages":[
			{"role":"user","content":"go"},
			{"role":"tool","tool_call_id":"prev_err","content":"Error: file not found"},
			{"role":"tool","tool_call_id":"prev_ok","content":"def double(x): return x * 2"}
		]
	}`)
	// Step 2: OpenAI Chat 400 tool protocol rejection.
	post("/chat/completions", `{"model":"m","messages":[{"role":"user","content":"retry"}]}`)
	// Step 3: OpenAI Responses with 1 valid + 1 malformed JSON arguments.
	post("/responses", `{"model":"m","tools":[{"type":"function","name":"read_file"}],"input":[]}`)
	// Step 4: Anthropic Messages SSE with malformed streamed input_json_delta.
	post("/messages", `{"model":"m","stream":true,"tools":[{"name":"read_file"}],"messages":[]}`)

	snap := proxy.Snapshot()
	if !snap.SawToolDefinitions {
		t.Errorf("SawToolDefinitions = false, want true")
	}
	// ToolCalls: 3 (OpenAI Chat) + 2 (OpenAI Responses) + 1 (Anthropic SSE) = 6.
	if snap.ToolCalls != 6 {
		t.Errorf("ToolCalls = %d, want 6", snap.ToolCalls)
	}
	// ToolErrors: 1 (prev_err plain text) + 2 (Chat malformed+unknown) + 1 (HTTP 400 reject) + 1 (Responses malformed) + 1 (Anthropic SSE malformed) = 6.
	if snap.ToolErrors != 6 {
		t.Errorf("ToolErrors = %d, want 6", snap.ToolErrors)
	}
}

