package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/openaicompat"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type resumeTestProvider struct {
	*openaicompat.Adapter
}

func (p resumeTestProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          p.Name(),
		Model:             model,
		ContextWindow:     32768,
		MaxOutputTokens:   4096,
		SupportsTools:     true,
		SupportsStreaming: true,
	}, true
}

// TestConsecutiveResumeProcessesMintDistinctSessionScopedCallIDs verifies that
// two consecutive `manvi run --resume` invocations over the same saved session
// produce distinct, session- and turn-scoped synthetic IDs for both streamed
// no-ID tool calls and text-fallback tool calls.
func TestConsecutiveResumeProcessesMintDistinctSessionScopedCallIDs(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	var callNum atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch n {
		case 1:
			// Process 1, Turn 1, Step 1: streamed tool call with no wire ID.
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"echo","arguments":"{\"msg\":\"turn1\"}"}}]}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n\n")+"\n\n")
		case 2:
			// Process 1, Turn 1, Step 2: final answer.
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"choices":[{"delta":{"content":"turn 1 done"}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			}, "\n\n")+"\n\n")
		case 3:
			// Process 2 (--resume), Turn 2, Step 1: streamed tool call with no wire ID.
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"echo","arguments":"{\"msg\":\"turn2\"}"}}]}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}, "\n\n")+"\n\n")
		case 4:
			// Process 2 (--resume), Turn 2, Step 2: text-fallback tool call.
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"choices":[{"delta":{"content":"<tool_call>{\"name\":\"echo\",\"arguments\":{\"msg\":\"turn2_fb\"}}</tool_call>"}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			}, "\n\n")+"\n\n")
		default:
			// Process 2 (--resume), Turn 2, Step 3: final answer.
			_, _ = io.WriteString(w, strings.Join([]string{
				`data: {"choices":[{"delta":{"content":"turn 2 done"}}]}`,
				`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			}, "\n\n")+"\n\n")
		}
	}))
	defer server.Close()

	makeProvider := func() (llm.Provider, *llm.Registry) {
		p := resumeTestProvider{openaicompat.New(openaicompat.Options{
			Name:             "local",
			BaseURL:          server.URL,
			TextToolFallback: true,
			Validate:         func(llm.Request) error { return nil },
			Header:           func() (http.Header, error) { return http.Header{}, nil },
		})}
		reg := llm.NewRegistry()
		if err := reg.Register(p); err != nil {
			t.Fatalf("register provider: %v", err)
		}
		return p, reg
	}

	makeTools := func() *tools.Registry {
		tr := tools.NewRegistry(bus.New())
		if err := tr.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "echo",
				Description: "echo a message",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"msg":{"type":"string"}}}`),
			},
			Handler: func(_ context.Context, call tools.Call) tools.Result {
				return tools.Result{Text: "echoed:" + string(call.Arguments)}
			},
		}); err != nil {
			t.Fatalf("register echo tool: %v", err)
		}
		return tr
	}

	// --- Process 1: fresh session ---
	var notes1 bytes.Buffer
	store1 := sessiontest.NewStore(t, sessionsDir())
	sessionID, log1, err := openSession(&notes1, store1, runOptions{})
	if err != nil {
		t.Fatalf("openSession (process 1): %v", err)
	}
	p1, reg1 := makeProvider()
	loop1, err := newTurnLoop(t.Context(), turnFace{maxSteps: 10}, turnDeps{
		provider:  p1,
		models:    reg1,
		model:     "qwen",
		sessionID: sessionID,
		log:       log1,
		tools:     makeTools(),
	})
	if err != nil {
		t.Fatalf("newTurnLoop (process 1): %v", err)
	}
	if _, err := loop1.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "first turn"}},
	}); err != nil {
		t.Fatalf("loop1.Run: %v", err)
	}
	if err := saveSession(&notes1, store1, sessionID, log1); err != nil {
		t.Fatalf("saveSession (process 1): %v", err)
	}

	// --- Process 2: resumed session via --resume ---
	var notes2 bytes.Buffer
	store2 := sessiontest.NewStore(t, sessionsDir())
	resumedID, log2, err := openSession(&notes2, store2, runOptions{resume: sessionID})
	if err != nil {
		t.Fatalf("openSession --resume (process 2): %v", err)
	}
	if resumedID != sessionID {
		t.Fatalf("resumedID = %q, want %q", resumedID, sessionID)
	}
	p2, reg2 := makeProvider()
	loop2, err := newTurnLoop(t.Context(), turnFace{maxSteps: 10}, turnDeps{
		provider:  p2,
		models:    reg2,
		model:     "qwen",
		sessionID: resumedID,
		log:       log2,
		tools:     makeTools(),
	})
	if err != nil {
		t.Fatalf("newTurnLoop (process 2): %v", err)
	}
	if _, err := loop2.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "second turn"}},
	}); err != nil {
		t.Fatalf("loop2.Run: %v", err)
	}
	if err := saveSession(&notes2, store2, resumedID, log2); err != nil {
		t.Fatalf("saveSession (process 2): %v", err)
	}

	// Inspect all derived tool calls across both turns.
	msgs, err := log2.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	var callIDs []llm.CallID
	seen := map[llm.CallID]bool{}
	for _, msg := range msgs {
		for _, b := range msg.Content {
			if tc, ok := b.(llm.ToolCallBlock); ok {
				if seen[tc.ID] {
					t.Fatalf("duplicate synthetic tool call id across resumed turns: %q", tc.ID)
				}
				seen[tc.ID] = true
				callIDs = append(callIDs, tc.ID)
			}
		}
	}

	want := []llm.CallID{
		llm.CallID("call_local_" + sessionID + "_t1_s1_1"),
		llm.CallID("call_local_" + sessionID + "_t2_s1_1"),
		llm.CallID("call_fallback_" + sessionID + "_t2_s2_1"),
	}
	if len(callIDs) != len(want) {
		t.Fatalf("got %d tool calls %v, want %v", len(callIDs), callIDs, want)
	}
	for i := range want {
		if callIDs[i] != want[i] {
			t.Errorf("call %d id = %q, want %q", i, callIDs[i], want[i])
		}
	}
}
