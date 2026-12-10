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

func openAICompatSSE(content, finishReason string) string {
	encoded, err := json.Marshal(content)
	if err != nil {
		panic(err)
	}
	return `data: {"choices":[{"delta":{"content":` + string(encoded) + `},"finish_reason":"` + finishReason + `"}]}` + "\n\n" +
		"data: [DONE]\n\n"
}

func newLocalFallbackProvider(url string) llm.Provider {
	return local.New(local.Config{BaseURL: url, AssumeModelServed: true, SupportsTools: true}, nil)
}

// Scenario 1: A multi-call <tool_call> response cut off by StopMaxTokens on a
// local OpenAI-compatible server must execute ZERO sibling calls, log
// session.MalformedToolCall, keep session history valid without orphan
// ToolCallBlock/ToolResult entries, and prompt the model to retry one call at a
// time.
func TestFallbackMultiCallTruncatedByMaxTokensWithholdsPartialBatch(t *testing.T) {
	step1 := openAICompatSSE(
		`Checking the file and editing it.`+
			`<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`+
			`<tool_call>{"name":"edit_file","arguments":{"path":"a.go","content":"half`,
		"length",
	)
	step2 := openAICompatSSE(
		`<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`,
		"stop",
	)
	step3 := openAICompatSSE("All done.", "stop")

	var mu sync.Mutex
	var reqs []string
	bodies := []string{step1, step2, step3}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		i := len(reqs)
		reqs = append(reqs, string(raw))
		mu.Unlock()
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, bodies[i])
	}))
	t.Cleanup(srv.Close)

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)

	var readRuns, editRuns atomic.Int32
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "read_file", Description: "read", InputSchema: []byte(`{"type":"object","properties":{"path":{"type":"string"}}}`)},
		Handler: func(context.Context, tools.Call) tools.Result {
			readRuns.Add(1)
			return tools.Result{Text: "file contents"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "edit_file", Description: "edit", InputSchema: []byte(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}}}`)},
		Handler: func(context.Context, tools.Call) tools.Result {
			editRuns.Add(1)
			return tools.Result{Text: "edited"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	loop, err := NewLoop(Config{
		Provider:        newLocalFallbackProvider(srv.URL),
		Model:           "local-model",
		SystemPrompt:    "p",
		MaxSteps:        8,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "read and edit a.go"}},
	})
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}

	if out.Malformed != 1 {
		t.Errorf("Malformed = %d, want 1", out.Malformed)
	}
	if readRuns.Load() != 1 {
		t.Errorf("readRuns = %d, want 1 (only from step 2 retry, zero on truncated step 1)", readRuns.Load())
	}
	if editRuns.Load() != 0 {
		t.Errorf("editRuns = %d, want 0", editRuns.Load())
	}
	if out.Final.Text() != "All done." {
		t.Errorf("Final = %q, want %q", out.Final.Text(), "All done.")
	}

	// Verify session log has MalformedToolCall and zero orphan ToolCall/ToolResult
	// entries from step 1.
	var malformedEvents int
	for _, ev := range log.Events() {
		if ev.Type == session.MalformedToolCall {
			malformedEvents++
		}
	}
	if malformedEvents != 1 {
		t.Errorf("MalformedToolCall events = %d, want 1", malformedEvents)
	}
	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	if len(msgs) < 3 {
		t.Fatalf("expected at least 3 derived messages, got %d", len(msgs))
	}
	// Step 1 assistant message must NOT carry withheld ToolCallBlocks.
	if calls := msgs[1].ToolCalls(); len(calls) != 0 {
		t.Errorf("step 1 persisted assistant message still has %d undispatched ToolCallBlock(s): %+v", len(calls), calls)
	}
	if strings.Contains(msgs[1].Text(), "<tool_call>") {
		t.Errorf("step 1 persisted assistant message leaked raw <tool_call> markup: %q", msgs[1].Text())
	}
	// Step 2 request must prompt the model about output limit and one call at a time.
	mu.Lock()
	req2 := reqs[1]
	mu.Unlock()
	if !strings.Contains(req2, "output limit") || !strings.Contains(req2, "Make one call at a time") {
		t.Errorf("step 2 request did not prompt model to retry one call at a time:\n%s", req2)
	}
}

// Scenario 2: A closed <tool_call> with broken JSON or scalar arguments fails
// llm.SettleCall and triggers Loop.reportMalformed so the model can recover.
func TestFallbackClosedMalformedTriggersReportMalformed(t *testing.T) {
	step1 := openAICompatSSE(`<tool_call>{"name":"read_file","arguments":42}</tool_call>`, "stop")
	step2 := openAICompatSSE("Recovered.", "stop")

	reqs, out, err := driveWire(t, newLocalFallbackProvider, "local-model", []string{step1, step2}, tools.Result{Text: "ok"})
	if err != nil {
		t.Fatalf("driveWire: %v", err)
	}
	if out.Malformed != 1 {
		t.Errorf("Malformed = %d, want 1", out.Malformed)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if !strings.Contains(reqs[1], "could not read") || !strings.Contains(reqs[1], "not a JSON object") {
		t.Errorf("step 2 request missing malformed call report:\n%s", reqs[1])
	}
}

// Scenario 3: A syntactically valid <tool_call> naming a registered inactive
// dynamic tool settles as CallComplete and reaches Loop.runCall, which refuses
// execution and returns InactiveNote.
func TestFallbackInactiveToolReachesRunCallForInactiveNote(t *testing.T) {
	step1 := openAICompatSSE(`<tool_call>{"name":"specialized_tool","arguments":{"k":"v"}}</tool_call>`, "stop")
	step2 := openAICompatSSE("I will activate it first.", "stop")

	var mu sync.Mutex
	var reqs []string
	bodies := []string{step1, step2}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		mu.Lock()
		i := len(reqs)
		reqs = append(reqs, string(raw))
		mu.Unlock()
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, bodies[i])
	}))
	t.Cleanup(srv.Close)

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)

	var specializedRuns atomic.Int32
	if err := reg.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: tools.ActivateToolName, Description: "activate", InputSchema: []byte(`{"type":"object"}`)},
		ReadOnly: true,
		Group:    tools.GroupCore,
		Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "activated"} },
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "specialized_tool", Description: "specialized", InputSchema: []byte(`{"type":"object"}`)},
		Extended: true,
		Group:    "specialized",
		Handler: func(context.Context, tools.Call) tools.Result {
			specializedRuns.Add(1)
			return tools.Result{Text: "ran"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	reg.EnableDynamic(tools.ActivateToolName)

	loop, err := NewLoop(Config{
		Provider:        newLocalFallbackProvider(srv.URL),
		Model:           "local-model",
		SystemPrompt:    "p",
		MaxSteps:        8,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "use specialized tool"}},
	})
	if err != nil {
		t.Fatalf("Loop.Run: %v", err)
	}
	if out.Malformed != 0 {
		t.Errorf("Malformed = %d, want 0 (syntactically valid call)", out.Malformed)
	}
	if specializedRuns.Load() != 0 {
		t.Errorf("specializedRuns = %d, want 0 (inactive tool must not run)", specializedRuns.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	if !strings.Contains(reqs[1], "not currently active") || !strings.Contains(reqs[1], tools.ActivateToolName) {
		t.Errorf("step 2 request did not surface InactiveNote:\n%s", reqs[1])
	}
}
