package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestRunSummaryEventContractAndJSONSink(t *testing.T) {
	log := session.NewLog()
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c1", Text: "ok", IsError: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c2", Text: "boom", IsError: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c3", Text: "denied", IsError: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.MalformedToolCall, session.MalformedCallData{Reason: "truncated_json"}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.DecodingCompensated, session.DecodingData{
		FallbackFormat:    "xml_tool_call",
		ArgumentsRepaired: true,
	}); err != nil {
		t.Fatal(err)
	}

	toolErrors := countTurnToolErrors(log.Events())
	if toolErrors != 2 {
		t.Fatalf("countTurnToolErrors = %d, want 2", toolErrors)
	}

	own := devcouncil.SubAgentUsage{
		Model:         "anthropic/claude-sonnet-4-6",
		InputTokens:   300,
		OutputTokens:  75,
		CostNanoUSD:   9_000_000,
		UnpricedSteps: 0,
	}
	delegated := []devcouncil.SubAgentUsage{{
		Model:         "anthropic/claude-haiku-4-5",
		InputTokens:   120,
		OutputTokens:  20,
		CostNanoUSD:   3_000_000,
		UnpricedSteps: 1,
	}}
	usageEv := usageEvent(own, delegated)
	outcome := agent.Outcome{
		Steps:     4,
		ToolCalls: 3,
		Malformed: 1,
		Decoding: llm.DecodingReport{
			FallbackFormat:    "xml_tool_call",
			ArgumentsRepaired: true,
		},
	}

	summary := runSummaryEvent(outcome, log.Events(), usageEv, "anthropic/claude-sonnet-4-6")

	var buf bytes.Buffer
	sink := ui.NewJSONSink(&buf, nil)
	sink.Emit(summary)

	line := strings.TrimSpace(buf.String())
	var got ui.Event
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("unmarshal run.summary: %v\nline: %s", err, line)
	}
	if got.Kind != ui.KindRunSummary {
		t.Errorf("Kind = %q, want %q", got.Kind, ui.KindRunSummary)
	}
	if !got.Kind.WireOnly() {
		t.Errorf("KindRunSummary must be WireOnly()")
	}
	if got.SchemaVersion != ui.RunSummarySchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, ui.RunSummarySchemaVersion)
	}
	if got.Steps != 4 {
		t.Errorf("Steps = %d, want 4", got.Steps)
	}
	if got.ToolCalls != 3 {
		t.Errorf("ToolCalls = %d, want 3", got.ToolCalls)
	}
	if got.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d, want 2", got.ToolErrors)
	}
	if got.InputTokens != 420 {
		t.Errorf("InputTokens = %d, want 420", got.InputTokens)
	}
	if got.OutputTokens != 95 {
		t.Errorf("OutputTokens = %d, want 95", got.OutputTokens)
	}
	if got.CostNanoUSD != 12_000_000 {
		t.Errorf("CostNanoUSD = %d, want 12000000", got.CostNanoUSD)
	}
	if got.UnpricedSteps != 1 {
		t.Errorf("UnpricedSteps = %d, want 1", got.UnpricedSteps)
	}
	if got.Model != "anthropic/claude-sonnet-4-6" {
		t.Errorf("Model = %q, want anthropic/claude-sonnet-4-6", got.Model)
	}
	if got.MalformedCalls != 1 {
		t.Errorf("MalformedCalls = %d, want 1", got.MalformedCalls)
	}
	if got.FallbackParses != 1 || got.FallbackFormats["xml_tool_call"] != 1 {
		t.Errorf("FallbackParses=%d FallbackFormats=%v, want 1 / xml_tool_call:1", got.FallbackParses, got.FallbackFormats)
	}
	if got.ArgumentsRepaired != 1 {
		t.Errorf("ArgumentsRepaired = %d, want 1", got.ArgumentsRepaired)
	}
	if got.MalformedReasons["truncated_json"] != 1 {
		t.Errorf("MalformedReasons = %v, want truncated_json:1", got.MalformedReasons)
	}
}

func TestHeadlessJSONEmitsUsageAndRunSummaryOnErroredTurn(t *testing.T) {
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")

	// Step 1 emits a fallback XML tool call with usage tokens; Step 2 fails
	// with HTTP 400 (non-retryable) so loop.Run returns a non-nil error.
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{
			"id": "mock-model", "object": "model", "max_model_len": 32768,
		}}})
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunk1 := `data: {"id":"c1","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{"role":"assistant","content":"<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}\n</tool_call>"},"finish_reason":null}]}` + "\n\n"
			chunk2 := `data: {"id":"c1","object":"chat.completion.chunk","model":"mock-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":180,"completion_tokens":45,"total_tokens":225}}` + "\n\n"
			_, _ = w.Write([]byte(chunk1))
			_, _ = w.Write([]byte(chunk2))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"simulated provider error"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	isolatedUserConfig(t)
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.LoadConfig(map[string]string{
		flags.LLMDefaultProvider: local.Name,
		flags.LLMLocalModel:      "mock-model",
		flags.LLMLocalBaseURL:    srv.URL + "/v1",
	}); err != nil {
		t.Fatal(err)
	}

	var out, notes bytes.Buffer
	runErr := runHeadless(&out, &notes, reg, []string{"-p", "inspect main.go", "--json"})
	if runErr == nil {
		t.Fatalf("expected runHeadless to return error on provider 400, got nil (out=%s)", out.String())
	}

	var sawUsage, sawSummary bool
	var usageEv, summaryEv ui.Event
	scanner := bufio.NewScanner(strings.NewReader(out.String()))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev ui.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Kind {
		case ui.KindUsage:
			sawUsage = true
			usageEv = ev
		case ui.KindRunSummary:
			sawSummary = true
			summaryEv = ev
		}
	}
	if !sawUsage {
		t.Fatalf("expected turn.usage event on errored turn, got stream:\n%s", out.String())
	}
	if !sawSummary {
		t.Fatalf("expected run.summary event on errored turn, got stream:\n%s", out.String())
	}
	if usageEv.InputTokens != 180 || usageEv.OutputTokens != 45 {
		t.Errorf("turn.usage tokens = %d/%d, want 180/45", usageEv.InputTokens, usageEv.OutputTokens)
	}
	if summaryEv.InputTokens != 180 || summaryEv.OutputTokens != 45 {
		t.Errorf("run.summary tokens = %d/%d, want 180/45", summaryEv.InputTokens, summaryEv.OutputTokens)
	}
	if summaryEv.Steps < 1 || summaryEv.ToolCalls < 1 {
		t.Errorf("run.summary steps=%d tool_calls=%d, want >=1 each", summaryEv.Steps, summaryEv.ToolCalls)
	}
	if summaryEv.FallbackParses < 1 {
		t.Errorf("run.summary fallback_parses=%d, want >=1 for XML fallback tool call", summaryEv.FallbackParses)
	}
}
