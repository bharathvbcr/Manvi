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
