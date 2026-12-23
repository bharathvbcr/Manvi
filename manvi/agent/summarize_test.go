package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func textMessage(role llm.Role, text string) llm.Message {
	return llm.Message{Role: role, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}
}

func reply(text string) replay.Turn {
	return replay.Turn{
		Message:    textMessage(llm.RoleAssistant, text),
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
	}
}

// summaryLoop is a loop over a conversation that sits far under its window: a
// prompt, one large tool result and an answer.
func summaryLoop(t *testing.T, turns ...replay.Turn) (*Loop, *replay.Provider, *session.Log) {
	t.Helper()
	p := replay.New(replay.Fixture{
		Capabilities: []llm.Capability{{Provider: "replay", Model: "m", ContextWindow: 200000, MaxOutputTokens: 32000, SupportsTools: true, SupportsStreaming: true}},
		Turns:        turns,
	})
	log := session.NewLog()
	if _, err := log.Append(session.UserMessage, session.MessageData{Message: textMessage(llm.RoleUser, "fix the parser")}); err != nil {
		t.Fatal(err)
	}
	appendResult(t, log, "c1", strings.Repeat("a line of the file\n", 500))
	if _, err := log.Append(session.AssistantMessage, session.MessageData{Message: textMessage(llm.RoleAssistant, "fixed it")}); err != nil {
		t.Fatal(err)
	}
	return summaryLoopOn(t, p, log), p, log
}

func summaryLoopOn(t *testing.T, p llm.Provider, log *session.Log) *Loop {
	t.Helper()
	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "grep", Description: "grep", InputSchema: []byte(`{"type":"object"}`)},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	loop, err := NewLoop(Config{Provider: p, Model: "m", SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024, AssertInvariant: true}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	return loop
}

func loggedHistory(t *testing.T, log *session.Log) []llm.Message {
	t.Helper()
	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

func eventCount(log *session.Log, typ session.Type) int {
	n := 0
	for _, e := range log.Events() {
		if e.Type == typ {
			n++
		}
	}
	return n
}

func TestSummarizeReplacesTheConversation(t *testing.T) {
	loop, p, log := summaryLoop(t, reply("SUMMARY ONE"))
	report, out, err := loop.Summarize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if report.Text != "SUMMARY ONE" || report.Messages != 4 || report.After >= report.Before {
		t.Errorf("report = %+v, want 4 messages and a smaller context", report)
	}
	if out.Usage.InputTokens != 100 || out.Usage.OutputTokens != 10 {
		t.Errorf("usage = %+v, want what the request spent", out.Usage)
	}

	req := p.Requests()[0]
	if !req.NoToolCalls || req.System != "sys" || len(req.Tools) != 1 {
		t.Errorf("request NoToolCalls=%v system=%q tools=%d, want the turn's prompt and tools with calls off", req.NoToolCalls, req.System, len(req.Tools))
	}
	if n := len(req.Messages); n != 5 || req.Messages[0].Text() != "fix the parser" || req.Messages[n-1].Text() != summaryInstruction {
		t.Errorf("request carries %d messages, want the whole conversation and the instruction", n)
	}
	if req.MaxTokens != maxSummaryTokens {
		t.Errorf("MaxTokens = %d, want %d", req.MaxTokens, maxSummaryTokens)
	}

	msgs := loggedHistory(t, log)
	if len(msgs) != 1 || msgs[0].Role != llm.RoleUser || !strings.Contains(msgs[0].Text(), "SUMMARY ONE") {
		t.Fatalf("history after = %+v, want the summary alone", msgs)
	}
	for _, pair := range [][2]session.Type{{session.TurnStart, session.TurnEnd}, {session.StepStart, session.StepEnd}} {
		if a, b := eventCount(log, pair[0]), eventCount(log, pair[1]); a != 1 || b != 1 {
			t.Errorf("%s/%s = %d/%d, want one of each", pair[0], pair[1], a, b)
		}
	}
}

func TestSummarizeAgainFoldsInTheEarlierSummary(t *testing.T) {
	loop, p, log := summaryLoop(t, reply("SUMMARY ONE"), reply(strings.Repeat("more work was done. ", 50)), reply("SUMMARY TWO"))
	if _, _, err := loop.Summarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loop.Summarize(t.Context()); !errors.Is(err, ErrNothingToSummarize) {
		t.Fatalf("summarizing a bare summary: err = %v, want ErrNothingToSummarize", err)
	}
	if _, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go on")); err != nil {
		t.Fatal(err)
	}
	report, _, err := loop.Summarize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if report.Messages != 6 {
		t.Errorf("Messages = %d, want the 4 behind the first summary and 2 since", report.Messages)
	}
	if first := p.Requests()[2].Messages[0].Text(); !strings.Contains(first, "SUMMARY ONE") {
		t.Errorf("the second request opens with %q, want the first summary", first)
	}
	msgs := loggedHistory(t, log)
	if len(msgs) != 1 || !strings.Contains(msgs[0].Text(), "SUMMARY TWO") || strings.Contains(msgs[0].Text(), "SUMMARY ONE") {
		t.Fatalf("history = %+v, want only the second summary", msgs)
	}
}

// TestAFailedSummaryKeepsTheConversation: nothing is replaced unless a whole and
// smaller summary came back.
func TestAFailedSummaryKeepsTheConversation(t *testing.T) {
	with := func(edit func(*replay.Turn)) replay.Turn {
		turn := reply("SUMMARY")
		edit(&turn)
		return turn
	}
	cases := map[string]struct {
		turn replay.Turn
		want string
	}{
		"cut off":               {with(func(r *replay.Turn) { r.StopReason = llm.StopMaxTokens }), "cut off"},
		"cut off, reported end": {with(func(r *replay.Turn) { r.Usage.OutputTokens = maxSummaryTokens }), "cut off"},
		"refused":               {with(func(r *replay.Turn) { r.StopReason = llm.StopRefusal }), "refusal"},
		"empty":                 {with(func(r *replay.Turn) { r.Message = textMessage(llm.RoleAssistant, "  \n") }), "empty"},
		"tool call": {with(func(r *replay.Turn) {
			r.Message.Content = append(r.Message.Content, llm.ToolCallBlock{ID: "x", Name: "grep", Arguments: []byte(`{}`)})
		}), "called a tool"},
		"larger": {with(func(r *replay.Turn) {
			r.Message = textMessage(llm.RoleAssistant, strings.Repeat("word and more. ", 20000))
		}), "no smaller"},
		"provider error": {replay.Turn{Err: "server fell over"}, "server fell over"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			loop, _, log := summaryLoop(t, tc.turn, reply("still here"))
			_, out, err := loop.Summarize(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if tc.turn.Err == "" && out.Usage.OutputTokens == 0 {
				t.Error("the refused reply's cost was not reported")
			}
			if got := len(loggedHistory(t, log)); got != 4 || eventCount(log, session.HistoryEvicted) != 0 {
				t.Fatalf("history has %d messages, want the 4 it had", got)
			}
			if a, b := eventCount(log, session.TurnStart), eventCount(log, session.TurnEnd); a != b {
				t.Errorf("turn/start=%d turn/end=%d, want the turn closed", a, b)
			}
			if _, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go on")); err != nil {
				t.Errorf("the next turn failed: %v", err)
			}
		})
	}
}

func TestSummarizeAnEmptyConversationAsksNothing(t *testing.T) {
	p := replay.New(replay.Fixture{Capabilities: []llm.Capability{{Provider: "replay", Model: "m", ContextWindow: 32768}}})
	log := session.NewLog()
	if _, _, err := summaryLoopOn(t, p, log).Summarize(t.Context()); !errors.Is(err, ErrNothingToSummarize) {
		t.Fatalf("err = %v, want ErrNothingToSummarize", err)
	}
	if len(p.Requests()) != 0 || eventCount(log, session.TurnStart) != 0 {
		t.Fatal("an empty conversation still opened a turn or asked the model")
	}
}

// TestAutomaticEvictionKeepsTheSummary: a summary is the only copy of what it
// replaced, and eviction used to fold any earlier notice into its own marker.
func TestAutomaticEvictionKeepsTheSummary(t *testing.T) {
	loop, _, log := summaryLoop(t, reply("SUMMARY ONE"))
	if _, _, err := loop.Summarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := range 12 {
		for _, m := range []llm.Message{
			textMessage(llm.RoleUser, fmt.Sprintf("prompt %d %s", i, strings.Repeat("words ", 200))),
			textMessage(llm.RoleAssistant, fmt.Sprintf("answer %d %s", i, strings.Repeat("words ", 200))),
		} {
			typ := session.UserMessage
			if m.Role == llm.RoleAssistant {
				typ = session.AssistantMessage
			}
			if _, err := log.Append(typ, session.MessageData{Message: m}); err != nil {
				t.Fatal(err)
			}
		}
	}
	spans, err := log.DeriveMessageSpans()
	if err != nil {
		t.Fatal(err)
	}
	plan := PlanEvictionFor(spans, "sys", nil, Budget{ContextWindow: 4096, ReservedOutput: 1024, Overhead: 512}, nil, CompactionTarget{})
	if plan.Empty() {
		t.Fatal("nothing was evicted, so this proves nothing")
	}
	if err := plan.Apply(log); err != nil {
		t.Fatal(err)
	}
	if first := loggedHistory(t, log)[0].Text(); !strings.Contains(first, "SUMMARY ONE") {
		t.Fatalf("history opens with %q after eviction, want the summary", first)
	}
}

// TestSignedReasoningSurvivesASummaryOnTheWire runs the real Anthropic encoder:
// a tool turn, a summary, and another tool turn. The second turn's reasoning has
// to be replayed inside that turn, behind exactly the bytes it was signed under.
func TestSignedReasoningSurvivesASummaryOnTheWire(t *testing.T) {
	script := []string{
		thinkingToolStep(1), thinkingAnswer("sig-a"),
		wireStart + wireTextBlock(0, "SUMMARY ONE") + wireFinish("end_turn"),
		thinkingToolStep(2), thinkingAnswer("sig-b"),
	}
	var mu sync.Mutex
	var raw [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		mu.Lock()
		i := len(raw)
		raw = append(raw, body)
		mu.Unlock()
		if i >= len(script) {
			http.Error(w, "script exhausted", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, script[i])
	}))
	t.Cleanup(srv.Close)

	log := session.NewLog()
	provider := anthropic.New(srv.URL, adaptertest.Secret("sk-FIXTURE-not-a-real-key"))
	// Each turn is a loop of its own, as the TUI builds them, and the second
	// holds a changed system prompt.
	build := func(system string) *Loop {
		b := bus.New()
		reg := tools.NewRegistry(b)
		if err := reg.Register(tools.Tool{
			Schema: llm.ToolSchema{Name: "echo", Description: "echo", InputSchema: []byte(`{"type":"object","properties":{"v":{"type":"integer"}}}`)},
			Handler: func(context.Context, tools.Call) tools.Result {
				return tools.Result{Text: strings.Repeat("result ", 300)}
			},
		}); err != nil {
			t.Fatal(err)
		}
		loop, err := NewLoop(Config{Provider: provider, Model: "claude-opus-5-6", SystemPrompt: system, MaxSteps: 8, MaxTokens: 1024, AssertInvariant: true}, b, log, reg)
		if err != nil {
			t.Fatal(err)
		}
		return loop
	}
	if _, err := build("p").Run(t.Context(), textMessage(llm.RoleUser, "first")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := build("p2").Summarize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := build("p2").Run(t.Context(), textMessage(llm.RoleUser, "second")); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(raw) != len(script) {
		t.Fatalf("%d requests, want %d", len(raw), len(script))
	}
	var reqs []wireRequest
	for _, body := range raw {
		reqs = append(reqs, decodeWire(t, body))
	}
	if n := assertPrefixesPreserved(t, reqs[:3]); n == 0 {
		t.Error("the summary request replayed no reasoning, so its prefix was never checked")
	}
	last := signedBlocks(t, reqs[4])
	if len(last) != 1 || last[0].signature != "sig-2" {
		t.Fatalf("signed blocks in the turn after the summary = %+v, want sig-2 alone", last)
	}
	assertPrefixesPreserved(t, reqs[3:])
	if body := string(raw[3]); strings.Contains(body, "sig-1") || !strings.Contains(body, "SUMMARY ONE") || !strings.Contains(body, "p2") {
		t.Errorf("the turn after the summary carries the old conversation, or not the current prompt:\n%.600s", body)
	}
	if strings.Contains(string(raw[3]), "instructions for this conversation have been updated") {
		t.Error("the changed prompt went out as a notice; the frame should have been reopened with it")
	}
}
