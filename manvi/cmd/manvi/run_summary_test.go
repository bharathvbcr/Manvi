package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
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
	// Clean run omits zero-valued decoding fields on the wire.
	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatalf("unmarshal raw map: %v", err)
	}
	for _, field := range []string{
		"malformed_calls", "malformed_exhausted", "tool_surface_narrowed",
		"fallback_parses", "arguments_repaired", "duplicate_ids_refused",
		"reasoning_reclassified", "prefill_disproved", "unknown_kinds", "panicked",
	} {
		if _, exists := raw[field]; exists {
			t.Errorf("expected zero-valued decoding field %q to be omitted on clean run, got %v", field, raw[field])
		}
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

func TestRunSummaryDecodingTelemetryAggregation(t *testing.T) {
	t.Run("aggregates session log events and outcome counters", func(t *testing.T) {
		log := session.NewLog()
		if _, err := log.Append(session.MalformedToolCall, session.MalformedCallData{Tool: "read_file", Reason: "bad_json"}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.MalformedToolCall, session.MalformedCallData{Tool: "edit_file", Reason: ""}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.MalformedToolCall, session.MalformedCallData{Tool: "read_file", Reason: "bad_json"}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.MalformedRecovery, session.MalformedRecoveryData{Action: "narrow_tool_surface"}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.MalformedRecovery, session.MalformedRecoveryData{Action: "exhausted", Reason: "consecutive"}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.DecodingCompensated, session.DecodingData{
			FallbackFormat:        "xml_tag",
			ArgumentsRepaired:     true,
			DuplicateIDsRefused:   true,
			ReasoningReclassified: true,
			UnknownKinds:          []string{"foo", "bar"},
			UnknownKindsMore:      2,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.DecodingCompensated, session.DecodingData{
			FallbackFormat:    "xml_tag",
			ArgumentsRepaired: true,
			PrefillDisproved:  true,
			UnknownKinds:      []string{"bar", "baz"},
		}); err != nil {
			t.Fatal(err)
		}

		outcome := agent.Outcome{
			Steps:     3,
			ToolCalls: 2,
			Malformed: 1, // fewer than 3 log events; max must win
			Panicked:  2,
		}
		usageEv := usageEvent(devcouncil.SubAgentUsage{Model: "local/qwen", InputTokens: 100, OutputTokens: 25}, nil)
		summary := runSummaryEvent(outcome, log.Events(), usageEv, "local/qwen")

		var buf bytes.Buffer
		ui.NewJSONSink(&buf, nil).Emit(summary)

		var got ui.Event
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.MalformedCalls != 3 {
			t.Errorf("MalformedCalls = %d, want 3", got.MalformedCalls)
		}
		if !got.MalformedExhausted || got.MalformedExhaustedReason != "consecutive" {
			t.Errorf("MalformedExhausted = %v (%q), want true (consecutive)", got.MalformedExhausted, got.MalformedExhaustedReason)
		}
		if !got.ToolSurfaceNarrowed {
			t.Errorf("ToolSurfaceNarrowed = false, want true")
		}
		if got.MalformedReasons["bad_json"] != 2 || got.MalformedReasons["malformed"] != 1 {
			t.Errorf("MalformedReasons = %v, want {bad_json:2, malformed:1}", got.MalformedReasons)
		}
		if got.FallbackParses != 2 || got.FallbackFormats["xml_tag"] != 2 {
			t.Errorf("FallbackParses=%d FallbackFormats=%v, want 2 / {xml_tag:2}", got.FallbackParses, got.FallbackFormats)
		}
		if got.ArgumentsRepaired != 2 {
			t.Errorf("ArgumentsRepaired = %d, want 2", got.ArgumentsRepaired)
		}
		if got.DuplicateIDsRefused != 1 {
			t.Errorf("DuplicateIDsRefused = %d, want 1", got.DuplicateIDsRefused)
		}
		if got.ReasoningReclassified != 1 {
			t.Errorf("ReasoningReclassified = %d, want 1", got.ReasoningReclassified)
		}
		if got.PrefillDisproved != 1 {
			t.Errorf("PrefillDisproved = %d, want 1", got.PrefillDisproved)
		}
		if got.UnknownKinds != 5 { // 3 unique (foo, bar, baz) + 2 more
			t.Errorf("UnknownKinds = %d, want 5", got.UnknownKinds)
		}
		if got.Panicked != 2 {
			t.Errorf("Panicked = %d, want 2", got.Panicked)
		}
	})

	t.Run("backfills from outcome.Decoding when log has no DecodingCompensated events", func(t *testing.T) {
		outcome := agent.Outcome{
			Steps:     1,
			ToolCalls: 1,
			Malformed: 2,
			Decoding: llm.DecodingReport{
				FallbackFormat:        "json_fence",
				ArgumentsRepaired:     true,
				DuplicateIDsRefused:   true,
				ReasoningReclassified: true,
				PrefillDisproved:      true,
				UnknownKinds:          []string{"mystery"},
				UnknownKindsMore:      1,
			},
		}
		summary := runSummaryEvent(outcome, nil, ui.Event{}, "local/qwen")
		if summary.MalformedCalls != 2 || summary.FallbackParses != 1 || summary.FallbackFormats["json_fence"] != 1 ||
			summary.ArgumentsRepaired != 1 || summary.DuplicateIDsRefused != 1 ||
			summary.ReasoningReclassified != 1 || summary.PrefillDisproved != 1 || summary.UnknownKinds != 2 {
			t.Fatalf("unexpected backfill summary: %+v", summary)
		}
	})
}

func TestErroredTurnEmitsUsageWithSubAgentSpendAndRunSummary(t *testing.T) {
	t.Run("emitTurnUsage and runSummaryEvent include sub-agent spend on partial outcome", func(t *testing.T) {
		meter := &subAgentMeter{}
		meter.add(devcouncil.SubAgentUsage{
			Model:        "anthropic/claude-haiku-4-5",
			InputTokens:  250,
			OutputTokens: 40,
			CostNanoUSD:  5_000_000,
		})
		own := devcouncil.SubAgentUsage{
			Model:        "anthropic/claude-sonnet-4-6",
			InputTokens:  100,
			OutputTokens: 20,
			CostNanoUSD:  3_000_000,
		}
		outcome := agent.Outcome{
			Steps:     2,
			ToolCalls: 1,
			Malformed: 1,
			Decoding:  llm.DecodingReport{ArgumentsRepaired: true},
		}

		var outBuf, notesBuf bytes.Buffer
		sink := ui.NewJSONSink(&outBuf, nil)
		usageEv := emitTurnUsage(sink, &notesBuf, own, meter)
		sink.Emit(runSummaryEvent(outcome, nil, usageEv, "anthropic/claude-sonnet-4-6"))

		lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 NDJSON lines (turn.usage + run.summary), got %d:\n%s", len(lines), outBuf.String())
		}
		var gotUsage, gotSummary ui.Event
		if err := json.Unmarshal([]byte(lines[0]), &gotUsage); err != nil {
			t.Fatalf("unmarshal usage: %v", err)
		}
		if err := json.Unmarshal([]byte(lines[1]), &gotSummary); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		if gotUsage.Kind != ui.KindUsage || gotUsage.InputTokens != 350 || gotUsage.OutputTokens != 60 || len(gotUsage.ByModel) != 2 {
			t.Fatalf("unexpected usage event: %+v", gotUsage)
		}
		if gotSummary.Kind != ui.KindRunSummary || gotSummary.Steps != 2 || gotSummary.InputTokens != 350 ||
			gotSummary.OutputTokens != 60 || gotSummary.CostNanoUSD != 8_000_000 ||
			gotSummary.MalformedCalls != 1 || gotSummary.ArgumentsRepaired != 1 {
			t.Fatalf("unexpected run.summary event: %+v", gotSummary)
		}
		if !strings.Contains(notesBuf.String(), "250 in / 40 out was spent by sub-agents") {
			t.Errorf("expected sub-agent spend note on stderr, got %q", notesBuf.String())
		}
	})

	t.Run("runHeadless emits usage and run.summary before returning loop.Run error", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{"id": "mock-model", "object": "model", "max_model_len": 32768}},
				})
			case "/v1/chat/completions":
				if calls.Add(1) == 1 {
					// Step 1: emit a tool call with usage so partial Outcome has Steps=1, ToolCalls=1, tokens>0.
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					flusher, _ := w.(http.Flusher)
					writeChunk := func(payload map[string]any) {
						b, _ := json.Marshal(payload)
						_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
						if flusher != nil {
							flusher.Flush()
						}
					}
					writeChunk(map[string]any{
						"id": "c1", "object": "chat.completion.chunk", "model": "mock-model",
						"choices": []map[string]any{{
							"index": 0,
							"delta": map[string]any{
								"role": "assistant",
								"tool_calls": []map[string]any{{
									"index": 0, "id": "call_1", "type": "function",
									"function": map[string]any{"name": "list_files", "arguments": `{}`},
								}},
							},
						}},
					})
					writeChunk(map[string]any{
						"id": "c1", "object": "chat.completion.chunk", "model": "mock-model",
						"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
						"usage":   map[string]any{"prompt_tokens": 111, "completion_tokens": 22},
					})
					_, _ = w.Write([]byte("data: [DONE]\n\n"))
					if flusher != nil {
						flusher.Flush()
					}
					return
				}
				// Step 2: fail with non-retryable 400 so loop.Run returns an error alongside partial Outcome.
				http.Error(w, `{"error":{"message":"simulated provider error"}}`, http.StatusBadRequest)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		t.Setenv("MANVI_STATE_DIR", t.TempDir())
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.Set(flags.Human, flags.LLMDefaultProvider, "local"); err != nil {
			t.Fatal(err)
		}
		if err := reg.Set(flags.Human, flags.LLMLocalBaseURL, srv.URL+"/v1"); err != nil {
			t.Fatal(err)
		}
		if err := reg.Set(flags.Human, flags.LLMLocalModel, "mock-model"); err != nil {
			t.Fatal(err)
		}

		var outBuf, notesBuf bytes.Buffer
		runErr := runHeadless(&outBuf, &notesBuf, reg, []string{"--json", "-p", "list files"})
		if runErr == nil || !strings.Contains(runErr.Error(), "the turn failed:") {
			t.Fatalf("expected turn failure error, got %v", runErr)
		}

		var sawUsage, sawSummary bool
		var gotUsage, gotSummary ui.Event
		for _, line := range strings.Split(strings.TrimSpace(outBuf.String()), "\n") {
			var ev ui.Event
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				continue
			}
			switch ev.Kind {
			case ui.KindUsage:
				sawUsage = true
				gotUsage = ev
			case ui.KindRunSummary:
				sawSummary = true
				gotSummary = ev
			}
		}
		if !sawUsage {
			t.Fatalf("expected turn.usage event on errored turn; stream:\n%s", outBuf.String())
		}
		if !sawSummary {
			t.Fatalf("expected run.summary event on errored turn; stream:\n%s", outBuf.String())
		}
		if gotUsage.InputTokens != 111 || gotUsage.OutputTokens != 22 {
			t.Errorf("turn.usage tokens = (%d, %d), want (111, 22)", gotUsage.InputTokens, gotUsage.OutputTokens)
		}
		if gotSummary.Steps < 1 || gotSummary.ToolCalls != 1 || gotSummary.InputTokens != 111 || gotSummary.OutputTokens != 22 {
			t.Errorf("unexpected run.summary on errored turn: %+v", gotSummary)
		}
	})
}
