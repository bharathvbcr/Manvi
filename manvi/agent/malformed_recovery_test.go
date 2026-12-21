package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func zeroUsageMalformedTurn(name, reason string) replay.Turn {
	return replay.Turn{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{},
		Malformed:  []llm.MalformedCall{{ID: "call_m", Name: name, Reason: reason}},
	}
}

func TestReportMalformedSetsOriginHarnessAndProjectsAsHarnessMessage(t *testing.T) {
	h := build(t, []replay.Turn{
		malformedTurn("echo", "truncated json"),
		textTurn("done"),
	}, nil)

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}

	var sawHarnessEvent bool
	for _, e := range h.log.Events() {
		if e.Type != session.UserMessage {
			continue
		}
		var data session.MessageData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(data.Message.Text(), "could not read") {
			continue
		}
		if data.Origin != session.OriginHarness {
			t.Fatalf("malformed feedback Origin = %q, want %q", data.Origin, session.OriginHarness)
		}
		projected := ui.Project(e)
		if len(projected) != 1 || projected[0].Kind != ui.KindHarnessMessage {
			t.Fatalf("ui.Project = %+v, want single KindHarnessMessage", projected)
		}
		sawHarnessEvent = true
	}
	if !sawHarnessEvent {
		t.Fatal("expected malformed feedback UserMessage event in session log")
	}
}

func TestAllMalformedWithoutUsageSkipsNullRetryAndSendsFeedbackImmediately(t *testing.T) {
	resp := llm.Response{
		Message:   llm.Message{Role: llm.RoleAssistant},
		Usage:     llm.Usage{},
		Malformed: []llm.MalformedCall{{ID: "c1", Name: "echo", Reason: "bad json"}},
	}
	if isNullResponse(resp) {
		t.Fatal("isNullResponse returned true for an all-malformed response with zero usage")
	}

	h := build(t, []replay.Turn{
		zeroUsageMalformedTurn("echo", "bad json"),
		textTurn("fixed"),
	}, nil)

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Steps != 2 {
		t.Fatalf("Steps = %d, want 2 (no null-response retry)", out.Steps)
	}
	if out.Malformed != 1 {
		t.Fatalf("Malformed = %d, want 1", out.Malformed)
	}

	var malformedLogged, feedbackSent bool
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.NullResponseRetried:
			t.Fatal("retryNullResponse must not run for an all-malformed response")
		case session.MalformedToolCall:
			malformedLogged = true
		case session.UserMessage:
			var data session.MessageData
			if json.Unmarshal(e.Data, &data) == nil &&
				data.Origin == session.OriginHarness &&
				strings.Contains(data.Message.Text(), "could not read") {
				feedbackSent = true
			}
		}
	}
	if !malformedLogged {
		t.Error("expected session.MalformedToolCall to be logged")
	}
	if !feedbackSent {
		t.Error("expected malformed feedback to be appended on the first step")
	}
}

func TestConsecutiveMalformedStepsChargeStallEscalateEffortAndStopAtCap(t *testing.T) {
	turns := make([]replay.Turn, 0, maxMalformedRetries+2)
	for i := 0; i < maxMalformedRetries+2; i++ {
		turns = append(turns, zeroUsageMalformedTurn("echo", "truncated arguments"))
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 500
	})

	out, err := h.loop.Run(context.Background(), userMessage("go"))
	if err != nil {
		t.Fatal(err)
	}

	if !out.MalformedExhausted {
		t.Fatal("expected Outcome.MalformedExhausted to be true")
	}
	if out.TruncatedBySteps {
		t.Fatal("expected loop to exit via MalformedExhausted, not MaxSteps")
	}
	if out.Steps != maxMalformedRetries {
		t.Fatalf("Steps = %d, want %d", out.Steps, maxMalformedRetries)
	}
	if out.Malformed != maxMalformedRetries {
		t.Fatalf("Malformed = %d, want %d", out.Malformed, maxMalformedRetries)
	}
	if out.BudgetSpent != maxMalformedRetries*StallCost {
		t.Fatalf("BudgetSpent = %d, want %d", out.BudgetSpent, maxMalformedRetries*StallCost)
	}
	if out.NoProgressSteps != maxMalformedRetries {
		t.Fatalf("NoProgressSteps = %d, want %d", out.NoProgressSteps, maxMalformedRetries)
	}

	gotEfforts := efforts(h)
	// Effort rises from the second consecutive malformed-only step (the lane's
	// circling threshold), not the first transient one; the turn stops at the cap.
	wantEfforts := []string{"low", "low", "medium"}
	if len(gotEfforts) != len(wantEfforts) {
		t.Fatalf("efforts = %v, want %v", gotEfforts, wantEfforts)
	}
	for i, want := range wantEfforts {
		if gotEfforts[i] != want {
			t.Errorf("request[%d] effort = %q, want %q", i, gotEfforts[i], want)
		}
	}
	if out.EffortFrom != "low" || out.EffortTo != "high" || out.EffortRaised != 2 {
		t.Fatalf("effort = %q -> %q raised %d, want low -> high raised 2",
			out.EffortFrom, out.EffortTo, out.EffortRaised)
	}

	// Verify balanced step/turn boundaries and that all 3 malformed calls were logged.
	var stepStarts, stepEnds, turnStarts, turnEnds, malformedEvents, harnessMsgs int
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.StepStart:
			stepStarts++
		case session.StepEnd:
			stepEnds++
		case session.TurnStart:
			turnStarts++
		case session.TurnEnd:
			turnEnds++
		case session.MalformedToolCall:
			malformedEvents++
		case session.UserMessage:
			var data session.MessageData
			if json.Unmarshal(e.Data, &data) == nil && data.Origin == session.OriginHarness {
				harnessMsgs++
			}
		}
	}
	if stepStarts != maxMalformedRetries || stepEnds != maxMalformedRetries {
		t.Errorf("unbalanced steps: starts=%d ends=%d", stepStarts, stepEnds)
	}
	if turnStarts != 1 || turnEnds != 1 {
		t.Errorf("unbalanced turns: starts=%d ends=%d", turnStarts, turnEnds)
	}
	if malformedEvents != maxMalformedRetries {
		t.Errorf("MalformedToolCall events = %d, want %d", malformedEvents, maxMalformedRetries)
	}
	// Only the first two retries should append harness feedback; the 3rd exits cleanly.
	if harnessMsgs != maxMalformedRetries-1 {
		t.Errorf("harness feedback messages = %d, want %d", harnessMsgs, maxMalformedRetries-1)
	}
}

func TestMalformedRetryCounterResetsOnValidCallsAndMixedResponsesPreserveBehavior(t *testing.T) {
	mixedTurn := replay.Turn{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "ok1", Name: "echo", Arguments: json.RawMessage(`{"v":1}`)},
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 20},
		Malformed:  []llm.MalformedCall{{ID: "bad1", Name: "echo", Reason: "cut off"}},
	}

	h := build(t, []replay.Turn{
		zeroUsageMalformedTurn("echo", "bad 1"),
		zeroUsageMalformedTurn("echo", "bad 2"),
		mixedTurn, // valid call runs and resets consecutive malformed-only counter
		zeroUsageMalformedTurn("echo", "bad 3"),
		zeroUsageMalformedTurn("echo", "bad 4"),
		textTurn("recovered"),
	}, func(c *Config) {
		c.MaxSteps = 50
	})
	registerEcho(t, h)

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.MalformedExhausted {
		t.Fatal("counter should have reset on mixed valid+malformed turn")
	}
	if out.Steps != 6 {
		t.Fatalf("Steps = %d, want 6", out.Steps)
	}
	if out.ToolCalls != 1 {
		t.Fatalf("ToolCalls = %d, want 1", out.ToolCalls)
	}
	if out.Malformed != 5 {
		t.Fatalf("Malformed = %d, want 5", out.Malformed)
	}
	// 4 malformed-only steps * StallCost + 1 mixed step (progressed, cost 1) + 1 text step (cost 1).
	if wantBudget := 4*StallCost + 2; out.BudgetSpent != wantBudget {
		t.Fatalf("BudgetSpent = %d, want %d", out.BudgetSpent, wantBudget)
	}
	if out.NoProgressSteps != 4 {
		t.Fatalf("NoProgressSteps = %d, want 4", out.NoProgressSteps)
	}
	if out.Final.Text() != "recovered" {
		t.Fatalf("Final = %q, want recovered", out.Final.Text())
	}
}

type openAICompatTestProvider struct {
	*openaicompat.Adapter
	cap llm.Capability
}

func (p *openAICompatTestProvider) Name() string { return p.cap.Provider }
func (p *openAICompatTestProvider) Capability(model string) (llm.Capability, bool) {
	return p.cap, model == p.cap.Model
}
func (p *openAICompatTestProvider) Capabilities() []llm.Capability { return []llm.Capability{p.cap} }

func TestOpenAICompatMalformedRecoveryCoalescesUserTurnsAndPreservesInvariant(t *testing.T) {
	var reqCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// Enforce strict chat-template rule: no two consecutive role: "user" messages.
		for i := 1; i < len(body.Messages); i++ {
			if body.Messages[i].Role == "user" && body.Messages[i-1].Role == "user" {
				http.Error(w, "conversation roles must alternate user/assistant", http.StatusBadRequest)
				return
			}
		}

		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if n == 1 {
			// All-malformed tool call without SSE usage frame.
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"v\\\":\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"finish_reason\":\"length\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"recovered cleanly\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()

	provider := &openAICompatTestProvider{
		Adapter: openaicompat.New(openaicompat.Options{
			Name:     "local",
			BaseURL:  server.URL,
			Validate: func(req llm.Request) error { return nil },
			Header:   func() (http.Header, error) { return http.Header{}, nil },
		}),
		cap: llm.Capability{
			Provider: "local", Model: "mistral", ContextWindow: 32768,
			MaxOutputTokens: 4096, SupportsTools: true, SupportsStreaming: true,
		},
	}
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "echo"},
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	loop, err := NewLoop(Config{
		Provider: provider, Registry: models, Model: "mistral",
		SystemPrompt: "you are helpful", MaxSteps: 10,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("run echo"))
	if err != nil {
		t.Fatalf("recovery failed on strict chat template: %v", err)
	}
	if out.Steps != 2 || out.Malformed != 1 || out.MalformedExhausted {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	if out.Final.Text() != "recovered cleanly" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "recovered cleanly")
	}
}

func TestRepeatedSchemaValidationFailuresNarrowToolsEscalateEffortAndExhaust(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("s1", "strict_core", `{"depth":"abc"}`),
		toolTurn("s2", "strict_core", `{"depth":"1.5"}`),
		toolTurn("s3", "strict_core", `{"depth":99}`),
		toolTurn("s4", "strict_core", `{"depth":99}`),
		textTurn("unreachable"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "strict_core",
			Description: "core tool with strict schema",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["depth"],
				"additionalProperties": false,
				"properties": {
					"depth": {"type": "integer", "minimum": 1, "maximum": 10}
				}
			}`),
		},
		Group: tools.GroupCore,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "extra_git",
			Description: "non-core tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Group:    tools.GroupGit,
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "git ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if !out.MalformedExhausted {
		t.Fatalf("expected MalformedExhausted=true, got %+v", out)
	}
	if out.MalformedExhaustedReason != malformedReasonConsecutive {
		t.Fatalf("MalformedExhaustedReason = %q, want %q", out.MalformedExhaustedReason, malformedReasonConsecutive)
	}
	if !out.ToolSurfaceNarrowed {
		t.Fatalf("expected ToolSurfaceNarrowed=true after 2nd consecutive schema failure")
	}
	if !h.loop.turnCoreToolsOnly.Load() {
		t.Fatalf("expected turnCoreToolsOnly to be active")
	}
	if out.Steps != maxMalformedRetries {
		t.Fatalf("Steps = %d, want %d", out.Steps, maxMalformedRetries)
	}
	if out.EffortRaised < 1 {
		t.Fatalf("EffortRaised = %d, want >= 1", out.EffortRaised)
	}
	gotEfforts := efforts(h)
	wantEfforts := []string{"low", "low", "medium"}
	if len(gotEfforts) != len(wantEfforts) {
		t.Fatalf("efforts = %v, want %v", gotEfforts, wantEfforts)
	}
	for i, want := range wantEfforts {
		if gotEfforts[i] != want {
			t.Errorf("request[%d] effort = %q, want %q", i, gotEfforts[i], want)
		}
	}
	reqs := h.provider.Requests()
	if len(reqs) != maxMalformedRetries {
		t.Fatalf("requests = %d, want %d", len(reqs), maxMalformedRetries)
	}
	if len(reqs[0].Tools) != 2 || len(reqs[1].Tools) != 2 {
		t.Errorf("expected 2 tools before narrowing, got step1=%d step2=%d", len(reqs[0].Tools), len(reqs[1].Tools))
	}
	if len(reqs[2].Tools) != 1 || reqs[2].Tools[0].Name != "strict_core" {
		t.Errorf("expected step 3 to be narrowed to core tool strict_core, got %+v", reqs[2].Tools)
	}
}

func TestOrdinaryRuntimeToolErrorsDoNotAdvanceMalformedRecovery(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("r1", "read_item", `{"path":"missing1.go"}`),
		toolTurn("r2", "read_item", `{"path":"missing2.go"}`),
		toolTurn("r3", "read_item", `{"path":"missing3.go"}`),
		toolTurn("r4", "read_item", `{"path":"missing4.go"}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "read_item",
			Description: "read an item",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"additionalProperties": false,
				"properties": {"path": {"type": "string"}}
			}`),
		},
		Group: tools.GroupCore,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var a struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(call.Arguments, &a)
			return tools.Errorf("file not found: %s", a.Path)
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "extra_git",
			Description: "non-core tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Group:    tools.GroupGit,
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "git ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.MalformedExhausted {
		t.Fatalf("ordinary runtime tool errors must not trigger MalformedExhausted")
	}
	if out.ToolSurfaceNarrowed {
		t.Fatalf("ordinary runtime tool errors must not narrow tool surface")
	}
	if out.Steps != 5 {
		t.Fatalf("Steps = %d, want 5", out.Steps)
	}
	if out.Final.Text() != "done" {
		t.Fatalf("Final = %q, want done", out.Final.Text())
	}
	for _, e := range h.log.Events() {
		if e.Type == session.MalformedRecovery {
			t.Fatalf("unexpected MalformedRecovery event for ordinary runtime tool errors: %s", string(e.Data))
		}
	}
}

func TestSchemaErrorNarrowingRetainsRetriedExtendedToolAndNotifies(t *testing.T) {
	turns := []replay.Turn{
		toolTurn("m1", "mcp_call_tool", `{"server_name":"demo","tool_name":"search","depth":"abc"}`),
		toolTurn("m2", "mcp_call_tool", `{"server_name":"demo","tool_name":"search","depth":"1.5"}`),
		toolTurn("m3", "mcp_call_tool", `{"server_name":"demo","tool_name":"search","depth":3}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "core_read",
			Description: "core tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Group: tools.GroupCore,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "core ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	var mcpSucceeded bool
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "mcp_call_tool",
			Description: "extended MCP tool with strict schema",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["server_name", "tool_name", "depth"],
				"additionalProperties": false,
				"properties": {
					"server_name": {"type": "string"},
					"tool_name": {"type": "string"},
					"depth": {"type": "integer", "minimum": 1, "maximum": 10}
				}
			}`),
		},
		Group:    tools.GroupMCP,
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			mcpSucceeded = true
			return tools.Result{Text: "mcp ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "extra_git",
			Description: "unrelated extended git tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Group:    tools.GroupGit,
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "git ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("call mcp"))
	if err != nil {
		t.Fatal(err)
	}
	if out.MalformedExhausted {
		t.Fatalf("expected MalformedExhausted=false, got %+v", out)
	}
	if !out.ToolSurfaceNarrowed {
		t.Fatalf("expected ToolSurfaceNarrowed=true after 2nd consecutive schema error")
	}
	if !mcpSucceeded {
		t.Fatalf("expected step 3 valid mcp_call_tool call to succeed")
	}
	if out.Final.Text() != "done" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "done")
	}

	reqs := h.provider.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if len(reqs[0].Tools) != 3 || len(reqs[1].Tools) != 3 {
		t.Fatalf("expected 3 tools before narrowing, got step1=%d step2=%d", len(reqs[0].Tools), len(reqs[1].Tools))
	}
	step3Names := make(map[string]bool, len(reqs[2].Tools))
	for _, s := range reqs[2].Tools {
		step3Names[s.Name] = true
	}
	if !step3Names["core_read"] || !step3Names["mcp_call_tool"] || step3Names["extra_git"] || len(step3Names) != 2 {
		t.Fatalf("step 3 tools = %v, want {core_read, mcp_call_tool} without extra_git", step3Names)
	}

	var sawNarrowingNoticeInReq bool
	for _, m := range reqs[2].Messages {
		if m.Role == llm.RoleUser &&
			strings.Contains(m.Text(), "narrowed to core tools") &&
			strings.Contains(m.Text(), "mcp_call_tool") {
			sawNarrowingNoticeInReq = true
			break
		}
	}
	if !sawNarrowingNoticeInReq {
		t.Fatalf("expected step 3 messages to include a narrowing notice mentioning mcp_call_tool, got: %+v", reqs[2].Messages)
	}

	var sawHarnessNotice, sawRecoveryEvent bool
	for _, e := range h.log.Events() {
		switch e.Type {
		case session.UserMessage:
			var data session.MessageData
			if json.Unmarshal(e.Data, &data) == nil &&
				data.Origin == session.OriginHarness &&
				strings.Contains(data.Message.Text(), "narrowed to core tools") &&
				strings.Contains(data.Message.Text(), "mcp_call_tool") {
				sawHarnessNotice = true
			}
		case session.MalformedRecovery:
			var data session.MalformedRecoveryData
			if json.Unmarshal(e.Data, &data) == nil && data.Action == malformedActionNarrow {
				if data.BeforeTools != 3 || data.AfterTools != 2 {
					t.Fatalf("MalformedRecovery counts = before:%d after:%d, want before:3 after:2", data.BeforeTools, data.AfterTools)
				}
				sawRecoveryEvent = true
			}
		}
	}
	if !sawHarnessNotice {
		t.Fatal("expected harness-origin UserMessage narrowing notice in session log")
	}
	if !sawRecoveryEvent {
		t.Fatal("expected session.MalformedRecovery event with Action=narrow_core_tools")
	}
}

func TestSchemaErrorNarrowingResetsPinnedToolsOnNextTurn(t *testing.T) {
	turns := []replay.Turn{
		// Turn 1: two schema errors narrow and pin mcp_call_tool, then step 3 succeeds.
		toolTurn("m1", "mcp_call_tool", `{"depth":"bad"}`),
		toolTurn("m2", "mcp_call_tool", `{"depth":"bad2"}`),
		toolTurn("m3", "mcp_call_tool", `{"depth":2}`),
		textTurn("turn 1 done"),
		// Turn 2: fresh turn should restore full tool surface and clear pinned tools.
		textTurn("turn 2 done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	for _, tl := range []tools.Tool{
		{
			Schema: llm.ToolSchema{
				Name:        "core_read",
				Description: "core tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:   tools.GroupCore,
			Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "mcp_call_tool",
				Description: "strict mcp tool",
				InputSchema: json.RawMessage(`{"type":"object","required":["depth"],"additionalProperties":false,"properties":{"depth":{"type":"integer"}}}`),
			},
			Group:    tools.GroupMCP,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "extra_git",
				Description: "extra git tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:    tools.GroupGit,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
	} {
		if err := h.tools.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	out1, err := h.loop.Run(context.Background(), userMsg("turn 1"))
	if err != nil {
		t.Fatal(err)
	}
	if !out1.ToolSurfaceNarrowed || out1.MalformedExhausted {
		t.Fatalf("unexpected turn 1 outcome: %+v", out1)
	}
	if got := h.loop.turnPinnedToolNames(); len(got) != 1 || got[0] != "mcp_call_tool" {
		t.Fatalf("turn 1 pinned tools = %v, want [mcp_call_tool]", got)
	}

	out2, err := h.loop.Run(context.Background(), userMsg("turn 2"))
	if err != nil {
		t.Fatal(err)
	}
	if out2.ToolSurfaceNarrowed {
		t.Fatalf("expected turn 2 ToolSurfaceNarrowed=false")
	}
	if got := h.loop.turnPinnedToolNames(); len(got) != 0 {
		t.Fatalf("turn 2 pinned tools = %v, want empty", got)
	}
	reqs := h.provider.Requests()
	if len(reqs) != 5 {
		t.Fatalf("requests = %d, want 5", len(reqs))
	}
	if len(reqs[4].Tools) != 3 {
		t.Fatalf("expected turn 2 to restore all 3 tools, got %d", len(reqs[4].Tools))
	}
}

func TestMalformedWireNarrowingRetainsRetriedExtendedToolAndNotifies(t *testing.T) {
	turns := []replay.Turn{
		malformedSyntaxTurn("mcp_call_tool", "truncated json 1"),
		malformedSyntaxTurn("mcp_call_tool", "truncated json 2"),
		toolTurn("m3", "mcp_call_tool", `{"server_name":"demo","tool_name":"search","depth":3}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "core_read",
			Description: "core tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Group: tools.GroupCore,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "core ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	var mcpSucceeded bool
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "mcp_call_tool",
			Description: "extended MCP tool",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["server_name", "tool_name", "depth"],
				"additionalProperties": false,
				"properties": {
					"server_name": {"type": "string"},
					"tool_name": {"type": "string"},
					"depth": {"type": "integer", "minimum": 1, "maximum": 10}
				}
			}`),
		},
		Group:    tools.GroupMCP,
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			mcpSucceeded = true
			return tools.Result{Text: "mcp ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "extra_git",
			Description: "unrelated extended git tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Group:    tools.GroupGit,
		Extended: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "git ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("call mcp"))
	if err != nil {
		t.Fatal(err)
	}
	if out.MalformedExhausted {
		t.Fatalf("expected MalformedExhausted=false, got %+v", out)
	}
	if !out.ToolSurfaceNarrowed {
		t.Fatalf("expected ToolSurfaceNarrowed=true after 2nd consecutive wire-malformed call")
	}
	if !mcpSucceeded {
		t.Fatalf("expected step 3 valid mcp_call_tool call to succeed")
	}
	if out.Final.Text() != "done" {
		t.Fatalf("Final = %q, want %q", out.Final.Text(), "done")
	}

	reqs := h.provider.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	if len(reqs[0].Tools) != 3 || len(reqs[1].Tools) != 3 {
		t.Fatalf("expected 3 tools before narrowing, got step1=%d step2=%d", len(reqs[0].Tools), len(reqs[1].Tools))
	}
	step3Names := make(map[string]bool, len(reqs[2].Tools))
	for _, s := range reqs[2].Tools {
		step3Names[s.Name] = true
	}
	if !step3Names["core_read"] || !step3Names["mcp_call_tool"] || step3Names["extra_git"] || len(step3Names) != 2 {
		t.Fatalf("step 3 tools = %v, want {core_read, mcp_call_tool} without extra_git", step3Names)
	}

	var sawNarrowingNoticeInReq bool
	for _, m := range reqs[2].Messages {
		if m.Role == llm.RoleUser &&
			strings.Contains(m.Text(), "narrowed to core tools") &&
			strings.Contains(m.Text(), "Retained retried tool(s): mcp_call_tool.") {
			sawNarrowingNoticeInReq = true
			break
		}
	}
	if !sawNarrowingNoticeInReq {
		t.Fatalf("expected step 3 messages to include a narrowing notice mentioning mcp_call_tool, got: %+v", reqs[2].Messages)
	}

	var sawRecoveryEvent bool
	for _, e := range h.log.Events() {
		if e.Type == session.MalformedRecovery {
			var data session.MalformedRecoveryData
			if json.Unmarshal(e.Data, &data) == nil && data.Action == malformedActionNarrow {
				if data.BeforeTools != 3 || data.AfterTools != 2 {
					t.Fatalf("MalformedRecovery counts = before:%d after:%d, want before:3 after:2", data.BeforeTools, data.AfterTools)
				}
				sawRecoveryEvent = true
			}
		}
	}
	if !sawRecoveryEvent {
		t.Fatal("expected session.MalformedRecovery event with Action=narrow_core_tools")
	}
}

func TestMixedSchemaErrorAndWireMalformedStreakPinsBothExtendedTools(t *testing.T) {
	turns := []replay.Turn{
		// Step 1: SchemaError on extended tool mcp_call_tool.
		toolTurn("m1", "mcp_call_tool", `{"depth":"not_an_int"}`),
		// Step 2: wire-malformed call on extended tool extra_search.
		malformedSyntaxTurn("extra_search", "truncated json"),
		// Step 3: valid call to extra_search succeeds because both extended tools stayed pinned.
		toolTurn("m3", "extra_search", `{"q":"hello"}`),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	var searchSucceeded bool
	for _, tl := range []tools.Tool{
		{
			Schema: llm.ToolSchema{
				Name:        "core_read",
				Description: "core tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:   tools.GroupCore,
			Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "mcp_call_tool",
				Description: "strict mcp tool",
				InputSchema: json.RawMessage(`{"type":"object","required":["depth"],"additionalProperties":false,"properties":{"depth":{"type":"integer"}}}`),
			},
			Group:    tools.GroupMCP,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "mcp ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "extra_search",
				Description: "extended search tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
			},
			Group:    tools.GroupGit,
			Extended: true,
			Handler: func(context.Context, tools.Call) tools.Result {
				searchSucceeded = true
				return tools.Result{Text: "search ok"}
			},
		},
		{
			Schema: llm.ToolSchema{
				Name:        "extra_git",
				Description: "unrelated extended git tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:    tools.GroupGit,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "git ok"} },
		},
	} {
		if err := h.tools.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	out, err := h.loop.Run(context.Background(), userMsg("run mixed"))
	if err != nil {
		t.Fatal(err)
	}
	if out.MalformedExhausted {
		t.Fatalf("expected MalformedExhausted=false, got %+v", out)
	}
	if !out.ToolSurfaceNarrowed {
		t.Fatalf("expected ToolSurfaceNarrowed=true")
	}
	if !searchSucceeded {
		t.Fatalf("expected step 3 extra_search call to succeed")
	}

	reqs := h.provider.Requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	step3Names := make(map[string]bool, len(reqs[2].Tools))
	for _, s := range reqs[2].Tools {
		step3Names[s.Name] = true
	}
	if !step3Names["core_read"] || !step3Names["mcp_call_tool"] || !step3Names["extra_search"] || step3Names["extra_git"] || len(step3Names) != 3 {
		t.Fatalf("step 3 tools = %v, want {core_read, mcp_call_tool, extra_search} without extra_git", step3Names)
	}

	var sawBothInNotice bool
	for _, m := range reqs[2].Messages {
		if m.Role == llm.RoleUser &&
			strings.Contains(m.Text(), "narrowed to core tools") &&
			strings.Contains(m.Text(), "Retained retried tool(s): extra_search, mcp_call_tool.") {
			sawBothInNotice = true
			break
		}
	}
	if !sawBothInNotice {
		t.Fatalf("expected narrowing notice to list both extra_search and mcp_call_tool, got: %+v", reqs[2].Messages)
	}
}

func TestMalformedEmptyWhitespaceAndUnknownNamesNotRetainedOrNoticed(t *testing.T) {
	turns := []replay.Turn{
		{
			Message:    llm.Message{Role: llm.RoleAssistant},
			StopReason: llm.StopToolUse,
			Usage:      llm.Usage{InputTokens: 20, OutputTokens: 10},
			Malformed: []llm.MalformedCall{
				{ID: "c1", Name: "", Reason: "missing name"},
				{ID: "c2", Name: "   ", Reason: "whitespace name"},
			},
		},
		malformedSyntaxTurn("ghost_unregistered_tool", "unknown tool truncated"),
		textTurn("done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	for _, tl := range []tools.Tool{
		{
			Schema: llm.ToolSchema{
				Name:        "core_read",
				Description: "core tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:   tools.GroupCore,
			Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "extra_git",
				Description: "extended git tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:    tools.GroupGit,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
	} {
		if err := h.tools.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	out, err := h.loop.Run(context.Background(), userMsg("try unknown"))
	if err != nil {
		t.Fatal(err)
	}
	if !out.ToolSurfaceNarrowed {
		t.Fatalf("expected ToolSurfaceNarrowed=true")
	}

	reqs := h.provider.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	if len(reqs[2].Tools) != 1 || reqs[2].Tools[0].Name != "core_read" {
		t.Fatalf("step 3 tools = %+v, want only [core_read]", reqs[2].Tools)
	}
	var sawNotice bool
	for _, m := range reqs[2].Messages {
		if m.Role == llm.RoleUser && strings.Contains(m.Text(), "narrowed to core tools") {
			sawNotice = true
			if strings.Contains(m.Text(), "Retained retried tool(s):") {
				t.Fatalf("narrowing notice must not list retained tools for empty/unknown names: %q", m.Text())
			}
			if strings.Contains(m.Text(), "Retained retried tool(s): ghost_unregistered_tool") {
				t.Fatalf("narrowing notice must not claim unknown tool was retained: %q", m.Text())
			}
		}
	}
	if !sawNotice {
		t.Fatalf("expected narrowing notice in step 3 messages, got: %+v", reqs[2].Messages)
	}
}

func TestMalformedWireNarrowingResetsPinnedToolsOnNextTurn(t *testing.T) {
	turns := []replay.Turn{
		// Turn 1: two wire-malformed calls narrow and pin mcp_call_tool, then step 3 succeeds.
		malformedSyntaxTurn("mcp_call_tool", "truncated json 1"),
		malformedSyntaxTurn("mcp_call_tool", "truncated json 2"),
		toolTurn("m3", "mcp_call_tool", `{"depth":2}`),
		textTurn("turn 1 done"),
		// Turn 2: fresh turn should restore full tool surface and clear pinned tools.
		textTurn("turn 2 done"),
	}
	h := buildOn(t, localLadder(), turns, func(c *Config) {
		c.Effort, c.EffortCeiling, c.MaxSteps = "low", "high", 50
	})
	for _, tl := range []tools.Tool{
		{
			Schema: llm.ToolSchema{
				Name:        "core_read",
				Description: "core tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:   tools.GroupCore,
			Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "mcp_call_tool",
				Description: "extended mcp tool",
				InputSchema: json.RawMessage(`{"type":"object","required":["depth"],"additionalProperties":false,"properties":{"depth":{"type":"integer"}}}`),
			},
			Group:    tools.GroupMCP,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
		{
			Schema: llm.ToolSchema{
				Name:        "extra_git",
				Description: "extra git tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			Group:    tools.GroupGit,
			Extended: true,
			Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
		},
	} {
		if err := h.tools.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	out1, err := h.loop.Run(context.Background(), userMsg("turn 1"))
	if err != nil {
		t.Fatal(err)
	}
	if !out1.ToolSurfaceNarrowed || out1.MalformedExhausted {
		t.Fatalf("unexpected turn 1 outcome: %+v", out1)
	}
	if got := h.loop.turnPinnedToolNames(); len(got) != 1 || got[0] != "mcp_call_tool" {
		t.Fatalf("turn 1 pinned tools = %v, want [mcp_call_tool]", got)
	}

	out2, err := h.loop.Run(context.Background(), userMsg("turn 2"))
	if err != nil {
		t.Fatal(err)
	}
	if out2.ToolSurfaceNarrowed {
		t.Fatalf("expected turn 2 ToolSurfaceNarrowed=false")
	}
	if got := h.loop.turnPinnedToolNames(); len(got) != 0 {
		t.Fatalf("turn 2 pinned tools = %v, want empty", got)
	}
	reqs := h.provider.Requests()
	if len(reqs) != 5 {
		t.Fatalf("requests = %d, want 5", len(reqs))
	}
	if len(reqs[4].Tools) != 3 {
		t.Fatalf("expected turn 2 to restore all 3 tools, got %d", len(reqs[4].Tools))
	}
}

func TestMalformedControllerResetsRetryToolsOnValidStep(t *testing.T) {
	ctrl := newMalformedController(3, 6)

	// Step 1: malformed-only on tool_a (with whitespace and empty entries).
	d := ctrl.observe(0, 1, []string{"  tool_a  ", "", "   "}, false, false)
	if d.narrowTools || d.exhausted {
		t.Fatalf("step 1 decision = %+v, want neither narrow nor exhausted", d)
	}
	if got := ctrl.pinnedTools(); len(got) != 1 || got[0] != "tool_a" {
		t.Fatalf("step 1 pinnedTools = %v, want [tool_a]", got)
	}

	// Step 2: valid step with zero malformed calls resets retryTools.
	d = ctrl.observe(1, 0, nil, false, false)
	if d.consecutive != 0 {
		t.Fatalf("step 2 consecutive = %d, want 0", d.consecutive)
	}
	if got := ctrl.pinnedTools(); len(got) != 0 {
		t.Fatalf("step 2 pinnedTools = %v, want empty after valid step", got)
	}

	// Step 3: malformed-only on tool_b, then step 4: mixed valid + malformed resets retryTools.
	ctrl.observe(0, 1, []string{"tool_b"}, false, false)
	d = ctrl.observe(1, 1, []string{"tool_c"}, false, false)
	if d.consecutive != 0 {
		t.Fatalf("step 4 consecutive = %d, want 0", d.consecutive)
	}
	if got := ctrl.pinnedTools(); len(got) != 0 {
		t.Fatalf("step 4 pinnedTools = %v, want empty after mixed step", got)
	}

	// Step 5 & 6: new consecutive streak on tool_d and tool_e should pin only those two.
	ctrl.observe(0, 1, []string{"tool_e"}, false, false)
	d = ctrl.observe(0, 1, []string{"tool_d", "tool_e"}, false, false)
	if !d.narrowTools {
		t.Fatalf("step 6 decision = %+v, want narrowTools=true", d)
	}
	got := ctrl.pinnedTools()
	if len(got) != 2 || got[0] != "tool_d" || got[1] != "tool_e" {
		t.Fatalf("step 6 pinnedTools = %v, want [tool_d tool_e]", got)
	}
}
