package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Every other test in this package exercises the check in isolation. This one
// runs a real agent loop with the real listener attached, because a green build
// is not evidence that the pieces meet: the checkpoint could fire on a bus
// nothing listens to, the verdict could stop at the event and never reach the
// outcome, and each half would still pass its own tests.

func replayLoop(t *testing.T, turns []replay.Turn) (*agent.Loop, *bus.Bus, *session.Log, *tools.Registry) {
	t.Helper()
	b := bus.New()
	log := session.NewLog()
	registry := tools.NewRegistry(b)
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider: "replay", Model: "m",
			ContextWindow: 200000, MaxOutputTokens: 8192,
			SupportsTools: true, SupportsStreaming: true,
		}},
		Turns: turns,
	})
	loop, err := agent.NewLoop(agent.Config{
		Provider: provider, Model: "m",
		SystemPrompt: "you are a builder", MaxSteps: 12, MaxTokens: 1024,
		AssertInvariant: true,
	}, b, log, registry)
	if err != nil {
		t.Fatal(err)
	}
	return loop, b, log, registry
}

func replayText(text string) replay.Turn {
	return replay.Turn{
		Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: text}},
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
	}
}

func replayToolCall(id, name, args string) replay.Turn {
	return replay.Turn{
		Chunks: []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: llm.CallID(id), ToolName: name}},
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: llm.CallID(id), Name: name, Arguments: json.RawMessage(args)},
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 8},
	}
}

func registerFakeWrite(t *testing.T, registry *tools.Registry) {
	t.Helper()
	if err := registry.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "write", Description: "write a file"},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var args struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(call.Arguments, &args)
			return tools.Result{Text: "wrote " + args.Path, Wrote: []string{args.Path}}
		},
	}); err != nil {
		t.Fatal(err)
	}
}

// By default (no TurnStoppingPolicy attached), a failing check reports
// findings in session.VerifyReport and ends the turn without bouncing.
func TestSensorEndToEndDefaultReportsWithoutBouncing(t *testing.T) {
	loop, b, log, registry := replayLoop(t, []replay.Turn{
		replayToolCall("c1", "write", `{"path":"a.go"}`),
		replayText("done"),
	})
	registerFakeWrite(t, registry)

	verifier := &fakeVerifier{
		report: devcouncil.PathReport{
			Verdict:  devcouncil.VerdictFailed,
			Findings: []string{"a.go: the error is discarded"},
			Examined: []string{"a.go"},
		},
	}
	if err := attachSensor(b, &sensor{native: verifier, log: log}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "fix a.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Sensor != agent.SensorFailed {
		t.Fatalf("Outcome.Sensor = %q, want failed", out.Sensor)
	}
	if out.Bounces != 0 {
		t.Fatalf("default sensor bounced %d time(s), want 0", out.Bounces)
	}
	got := reports(t, log)
	if len(got) != 1 || got[0].Verdict != "failed" || len(got[0].Findings) != 1 {
		t.Fatalf("reports = %+v", got)
	}
}

// With an operator-configured post_turn policy, a failing check bounces the
// turn, the model gets the findings as a harness message, and the verdict
// reaches the outcome — where the run summary reads it.
func TestSensorEndToEndBouncesAndReportsThroughTheLoop(t *testing.T) {
	loop, b, log, registry := replayLoop(t, []replay.Turn{
		replayToolCall("c1", "write", `{"path":"a.go"}`),
		replayText("done"),
		replayText("fixed it"),
	})
	registerFakeWrite(t, registry)

	// Fails the first look and passes the second: the shape the bounce exists
	// for. A check that always failed would test the cap, which is
	// TestSensorEndToEndStopsAtTheBounceCap's job.
	verifier := &fakeVerifier{
		queue: []devcouncil.PathReport{
			{
				Verdict:  devcouncil.VerdictFailed,
				Findings: []string{"a.go: the error is discarded"},
				Examined: []string{"a.go"},
			},
			{Verdict: devcouncil.VerdictPassed, Examined: []string{"a.go"}},
		},
	}
	if err := attachSensor(b, &sensor{
		native: verifier,
		log:    log,
		policy: postTurnPolicyFromSpec(&harness.PostTurnPolicy{MaxBounces: agent.MaxCheckpointBounces}, nil),
	}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "fix a.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// The last verdict wins: the turn was sent back, the model fixed it, and
	// the second look passed.
	if out.Sensor != agent.SensorPassed {
		t.Fatalf("Outcome.Sensor = %q, want passed after the fix", out.Sensor)
	}
	if out.Bounces == 0 {
		t.Fatal("the failing check did not send the turn back")
	}
	if len(out.Wrote) != 1 || out.Wrote[0] != "a.go" {
		t.Fatalf("Outcome.Wrote = %v, want the written path", out.Wrote)
	}
	if len(verifier.gotPaths) != 1 || verifier.gotPaths[0] != "a.go" {
		t.Fatalf("the verifier was handed %v, want the path the turn wrote", verifier.gotPaths)
	}

	// The finding reached the model, marked as the harness speaking.
	var injected bool
	for _, e := range log.Events() {
		if e.Type != session.UserMessage {
			continue
		}
		var d session.MessageData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Origin == session.OriginHarness &&
			strings.Contains(d.Message.Text(), "the error is discarded") {
			injected = true
		}
	}
	if !injected {
		t.Fatal("the finding never reached the model as a harness message")
	}

	// And the run summary accounts for the extra work: a turn the operator
	// asked one question of and paid two model calls for says why.
	var said bool
	for _, n := range outcomeNotices(out, 500) {
		if strings.Contains(n.Text, "sent this turn back") {
			said = true
		}
	}
	if !said {
		t.Fatal("the run summary did not mention that the turn was sent back")
	}
}

// A passing check is silent and costs the turn nothing: no bounce, no notice.
func TestSensorEndToEndIsSilentOnAPass(t *testing.T) {
	loop, b, log, registry := replayLoop(t, []replay.Turn{
		replayToolCall("c1", "write", `{"path":"a.go"}`),
		replayText("done"),
	})
	registerFakeWrite(t, registry)

	if err := attachSensor(b, &sensor{
		native: &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}},
		log:    log,
	}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "fix a.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Sensor != agent.SensorPassed {
		t.Fatalf("Outcome.Sensor = %q, want passed", out.Sensor)
	}
	if out.Bounces != 0 {
		t.Fatalf("a passing check bounced the turn %d time(s)", out.Bounces)
	}
	for _, n := range outcomeNotices(out, 500) {
		if strings.Contains(n.Text, "end-of-turn check") {
			t.Fatalf("a clean turn was annotated: %q", n.Text)
		}
	}
}

// A question is not verified and not bounced, and the log says the check was
// not owed rather than leaving a reader to assume it ran.
func TestSensorEndToEndSkipsAQuestion(t *testing.T) {
	loop, b, log, _ := replayLoop(t, []replay.Turn{replayText("it reads a file")})

	if err := attachSensor(b, &sensor{native: &fakeVerifier{}, log: log}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "what does a.go do"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Sensor != agent.SensorSkipped {
		t.Fatalf("Outcome.Sensor = %q, want skipped", out.Sensor)
	}
	if out.Bounces != 0 {
		t.Fatal("a read-only turn was bounced")
	}
	if got := reports(t, log); len(got) != 1 || got[0].Verdict != "skipped" {
		t.Fatalf("reports = %+v, want one record saying the check was not owed", got)
	}
}

// The bounce cap holds end to end: a check that never passes ends the turn with
// the objection standing, said out loud, rather than riding the step ceiling.
func TestSensorEndToEndStopsAtTheBounceCap(t *testing.T) {
	turns := []replay.Turn{replayToolCall("c1", "write", `{"path":"a.go"}`)}
	for range 6 {
		turns = append(turns, replayText("done"))
	}
	loop, b, log, registry := replayLoop(t, turns)
	registerFakeWrite(t, registry)

	if err := attachSensor(b, &sensor{
		native: &fakeVerifier{report: devcouncil.PathReport{
			Verdict: devcouncil.VerdictFailed, Findings: []string{"still broken"},
		}},
		log:    log,
		policy: postTurnPolicyFromSpec(&harness.PostTurnPolicy{MaxBounces: agent.MaxCheckpointBounces}, nil),
	}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "fix a.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != agent.MaxCheckpointBounces {
		t.Fatalf("bounces = %d, want the cap of %d", out.Bounces, agent.MaxCheckpointBounces)
	}
	if !out.BouncesExhausted {
		t.Fatal("the turn ended with the check still failing and did not say so")
	}
	var said bool
	for _, n := range outcomeNotices(out, 500) {
		if strings.Contains(n.Text, "still not satisfied") {
			said = true
		}
	}
	if !said {
		t.Fatal("the run summary did not report that the check was never satisfied")
	}
}

// A truncated reasoning-only turn with the sensor attached must bounce at most
// once: sensor.check handles bounce 0 with the empty-aware prompt and
// closeOrBounce must not issue a second empty bounce on step 2.
func TestSensorAndLoopDoNotDoubleBounceTruncatedEmptyTurn(t *testing.T) {
	truncatedEmpty := replay.Turn{
		Chunks:     []llm.Chunk{{Kind: llm.ChunkReasoning, Text: "looping in thought"}},
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ReasoningBlock{Text: "looping in thought"}}},
		StopReason: llm.StopMaxTokens,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 4096},
	}
	loop, b, log, _ := replayLoop(t, []replay.Turn{truncatedEmpty, truncatedEmpty})

	if err := attachSensor(b, &sensor{
		native: &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed}},
		log:    log,
	}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "solve it"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1 (must not double-bounce between sensor.check and closeOrBounce)", out.Bounces)
	}
	if out.Steps != 2 {
		t.Fatalf("Steps = %d, want 2", out.Steps)
	}
	if !out.FinalEmpty || !out.FinalTruncated {
		t.Fatalf("FinalEmpty=%v FinalTruncated=%v, want both true", out.FinalEmpty, out.FinalTruncated)
	}
}

type localWireMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type localWireReq struct {
	Messages []localWireMsg `json:"messages"`
}

func localSensorHarness(t *testing.T, sseSteps []string, verifier pathVerifier) (*agent.Loop, *session.Log, *tools.Registry, func() []localWireReq) {
	t.Helper()
	var mu sync.Mutex
	var seen []localWireReq

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []map[string]string{{"id": "qwen-think", "object": "model"}},
		})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body localWireReq
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		step := len(seen)
		seen = append(seen, body)
		mu.Unlock()
		if step >= len(sseSteps) {
			http.Error(w, fmt.Sprintf("unexpected step %d", step), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, sseSteps[step])
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	adapter := local.New(local.Config{
		BaseURL:           srv.URL + "/v1",
		SupportsTools:     true,
		SupportsReasoning: true,
		ContextWindow:     32768,
		MaxOutputTokens:   1024,
	}, func() (credentials.Secret, error) {
		return credentials.Secret{}, &credentials.ErrMissing{Provider: local.Name, EnvVars: []string{"LOCAL_API_KEY"}}
	})

	b := bus.New()
	log := session.NewLog()
	registry := tools.NewRegistry(b)
	loop, err := agent.NewLoop(agent.Config{
		Provider: adapter, Model: "qwen-think",
		SystemPrompt: "you are a builder", MaxSteps: 8, MaxTokens: 1024,
		AssertInvariant: true, EndOfTurnCheck: true,
	}, b, log, registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := attachSensor(b, &sensor{native: verifier, log: log}); err != nil {
		t.Fatal(err)
	}
	return loop, log, registry, func() []localWireReq {
		mu.Lock()
		defer mu.Unlock()
		return append([]localWireReq(nil), seen...)
	}
}

func wireRoles(req localWireReq) []string {
	roles := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		roles[i] = m.Role
	}
	return roles
}

func TestSensorLocalNonTruncatedReasoningOnlyBouncesAndCoalescesWireUser(t *testing.T) {
	steps := []string{
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking through it\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":8}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"the answer is 42\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":5}}\n\n",
	}
	loop, log, _, getReqs := localSensorHarness(t, steps, &fakeVerifier{})

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "what is the answer?"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1", out.Bounces)
	}
	if out.FinalEmpty {
		t.Fatal("FinalEmpty = true after model recovered with visible text")
	}
	if out.Sensor != agent.SensorSkipped {
		t.Fatalf("Sensor = %q, want skipped on final non-mutating answer", out.Sensor)
	}

	gotReports := reports(t, log)
	if len(gotReports) < 2 || gotReports[0].Source != "empty response" || gotReports[0].Verdict != string(agent.SensorFailed) {
		t.Fatalf("reports = %+v, want initial failed empty response report", gotReports)
	}

	reqs := getReqs()
	if len(reqs) != 2 {
		t.Fatalf("sent %d requests, want 2", len(reqs))
	}
	if got := wireRoles(reqs[1]); !slices.Equal(got, []string{"system", "user", "assistant", "user"}) {
		t.Fatalf("step 2 roles = %v, want [system user assistant user]", got)
	}
	if reqs[1].Messages[1].Content != "what is the answer?" {
		t.Fatalf("step 2 original user content = %q", reqs[1].Messages[1].Content)
	}
	if strings.TrimSpace(reqs[1].Messages[2].Content) == "" {
		t.Fatalf("step 2 assistant placeholder content is empty")
	}
	if !strings.Contains(reqs[1].Messages[3].Content, "visible answer") {
		t.Fatalf("step 2 bounce user content = %q", reqs[1].Messages[3].Content)
	}
}

func TestSensorLocalTruncatedReasoningOnlyBouncesWithEmptyAwarePromptAndCoalesces(t *testing.T) {
	steps := []string{
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"deep reasoning cut off\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1024}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"brief answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":4}}\n\n",
	}
	loop, log, _, getReqs := localSensorHarness(t, steps, &fakeVerifier{})

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "explain briefly"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1", out.Bounces)
	}
	if out.FinalEmpty || out.FinalTruncated {
		t.Fatalf("unexpected final flags: empty=%v truncated=%v", out.FinalEmpty, out.FinalTruncated)
	}

	gotReports := reports(t, log)
	if len(gotReports) < 2 || gotReports[0].Source != "empty output cap" {
		t.Fatalf("reports = %+v, want initial empty output cap report", gotReports)
	}

	reqs := getReqs()
	if len(reqs) != 2 {
		t.Fatalf("sent %d requests, want 2", len(reqs))
	}
	if got := wireRoles(reqs[1]); !slices.Equal(got, []string{"system", "user", "assistant", "user"}) {
		t.Fatalf("step 2 roles = %v, want [system user assistant user]", got)
	}
	if reqs[1].Messages[1].Content != "explain briefly" {
		t.Fatalf("step 2 original user content = %q", reqs[1].Messages[1].Content)
	}
	if strings.TrimSpace(reqs[1].Messages[2].Content) == "" {
		t.Fatalf("step 2 assistant placeholder content is empty")
	}
	step2User := reqs[1].Messages[3].Content
	if !strings.Contains(step2User, "output limit") || strings.Contains(step2User, "already said") {
		t.Fatalf("step 2 user content should be empty-aware and not reference prior text: %q", step2User)
	}
}

func TestSensorLocalTruncatedWithVisibleTextKeepsContinuationPromptAndRoles(t *testing.T) {
	steps := []string{
		"data: {\"choices\":[{\"delta\":{\"content\":\"partial answer\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"length\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":1024}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\" finished.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":3}}\n\n",
	}
	loop, log, _, getReqs := localSensorHarness(t, steps, &fakeVerifier{})

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "write a summary"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1", out.Bounces)
	}
	gotReports := reports(t, log)
	if len(gotReports) < 2 || gotReports[0].Source != "output cap" {
		t.Fatalf("reports = %+v, want initial output cap report", gotReports)
	}

	reqs := getReqs()
	if len(reqs) != 2 {
		t.Fatalf("sent %d requests, want 2", len(reqs))
	}
	if got := wireRoles(reqs[1]); !slices.Equal(got, []string{"system", "user", "assistant", "user"}) {
		t.Fatalf("step 2 roles = %v, want [system user assistant user]", got)
	}
	if !strings.Contains(reqs[1].Messages[3].Content, "Do not restate what you already said") {
		t.Fatalf("expected existing continuation prompt, got %q", reqs[1].Messages[3].Content)
	}
}

func TestSensorLocalPersistentlyEmptyStopsAfterOneBounceWithErrNoAnswer(t *testing.T) {
	reasoningOnly := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"still thinking\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n"
	loop, _, _, getReqs := localSensorHarness(t, []string{reasoningOnly, reasoningOnly}, &fakeVerifier{})

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1", out.Bounces)
	}
	if !out.FinalEmpty {
		t.Fatal("FinalEmpty = false, want true")
	}
	if status := outcomeStatus(out); !errors.Is(status, errNoAnswer) {
		t.Fatalf("outcomeStatus = %v, want errNoAnswer", status)
	}
	if len(getReqs()) != 2 {
		t.Fatalf("sent %d requests, want 2", len(getReqs()))
	}
}

func TestSensorLocalMutatedTurnEmptyFinalResponseBouncesBeforeVerification(t *testing.T) {
	steps := []string{
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"write\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":12}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"checked the edit\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":6}}\n\n",
		"data: {\"choices\":[{\"delta\":{\"content\":\"updated a.go\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":30,\"completion_tokens\":4}}\n\n",
	}
	verifier := &fakeVerifier{report: devcouncil.PathReport{Verdict: devcouncil.VerdictPassed, Examined: []string{"a.go"}}}
	loop, log, registry, _ := localSensorHarness(t, steps, verifier)
	registerFakeWrite(t, registry)

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "edit a.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 1 {
		t.Fatalf("Bounces = %d, want 1", out.Bounces)
	}
	if out.Sensor != agent.SensorPassed {
		t.Fatalf("Sensor = %q, want passed after recovery and verification", out.Sensor)
	}
	if verifier.calls != 1 {
		t.Fatalf("verifier calls = %d, want 1 (only after recovery bounce)", verifier.calls)
	}
	gotReports := reports(t, log)
	if len(gotReports) != 2 || gotReports[0].Source != "empty response" || gotReports[1].Verdict != string(agent.SensorPassed) {
		t.Fatalf("reports = %+v, want empty response then passed", gotReports)
	}
}

func TestSensorEndToEndAllowsEmptyBounceAfterVerificationBounce(t *testing.T) {
	reasoningOnly := replay.Turn{
		Chunks:     []llm.Chunk{{Kind: llm.ChunkReasoning, Text: "rechecking the fix"}},
		Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ReasoningBlock{Text: "rechecking the fix"}}},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 6},
	}
	loop, b, log, registry := replayLoop(t, []replay.Turn{
		replayToolCall("c1", "write", `{"path":"a.go"}`),
		replayText("done"),
		reasoningOnly,
		replayText("fixed a.go"),
	})
	registerFakeWrite(t, registry)

	verifier := &fakeVerifier{
		queue: []devcouncil.PathReport{
			{
				Verdict:  devcouncil.VerdictFailed,
				Findings: []string{"a.go: the error is discarded"},
				Examined: []string{"a.go"},
			},
			{Verdict: devcouncil.VerdictPassed, Examined: []string{"a.go"}},
		},
	}
	if err := attachSensor(b, &sensor{
		native: verifier,
		log:    log,
		policy: postTurnPolicyFromSpec(&harness.PostTurnPolicy{MaxBounces: agent.MaxCheckpointBounces}, nil),
	}); err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "fix a.go"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Bounces != 2 {
		t.Fatalf("Bounces = %d, want 2 (verification bounce + empty recovery bounce)", out.Bounces)
	}
	if out.FinalEmpty {
		t.Fatal("FinalEmpty = true after recovery")
	}
	if out.Sensor != agent.SensorPassed {
		t.Fatalf("Sensor = %q, want passed after recovery and re-verification", out.Sensor)
	}
	if verifier.calls != 2 {
		t.Fatalf("verifier calls = %d, want 2 (initial fail and final pass, skipped on empty step)", verifier.calls)
	}
	gotReports := reports(t, log)
	if len(gotReports) != 3 || gotReports[0].Verdict != string(agent.SensorFailed) ||
		gotReports[1].Source != "empty response" || gotReports[2].Verdict != string(agent.SensorPassed) {
		t.Fatalf("reports = %+v, want [failed, empty response, passed]", gotReports)
	}
}
