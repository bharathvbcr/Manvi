package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// A conversation driven by several Loops over one log, as the TUI and the serve
// chat path drive it: a Loop per turn, each assembling its own system prompt and
// tool set. The thinking block of each response is signed against the system
// prompt, the tools and every earlier message, so what matters is the bytes
// each request sends (shared/model-migration.md, "Breaking change 3").
type convo struct {
	t    *testing.T
	log  *session.Log
	reg  *tools.Registry
	url  string
	mu   sync.Mutex
	raw  [][]byte
	reqs []wireRequest
	bus  *bus.Bus
}

func echoTool(name, description string, ran *int) tools.Tool {
	return tools.Tool{
		Schema: llm.ToolSchema{Name: name, Description: description,
			InputSchema: []byte(`{"type":"object","properties":{"v":{"type":"integer"}}}`)},
		Handler: func(context.Context, tools.Call) tools.Result {
			if ran != nil {
				*ran++
			}
			return tools.Result{Text: "done"}
		},
	}
}

// newConvo starts a fixture Anthropic server that serves script[i] for the i-th
// request of the whole conversation (the last repeats).
func newConvo(t *testing.T, script []string, log *session.Log) *convo {
	t.Helper()
	c := &convo{t: t, log: log}
	if c.log == nil {
		c.log = session.NewLog()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		c.mu.Lock()
		i := len(c.raw)
		c.raw = append(c.raw, body)
		c.mu.Unlock()
		if i >= len(script) {
			i = len(script) - 1
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, script[i])
	}))
	t.Cleanup(srv.Close)
	c.url = srv.URL
	c.bus = bus.New()
	c.reg = tools.NewRegistry(c.bus)
	return c
}

// turn runs one Loop over the conversation's log. tune may adjust the Config
// and receives the Loop's bus, which is where a listener narrows the request.
func (c *convo) turn(system, prompt string, tune func(*Config, *bus.Bus)) error {
	c.t.Helper()
	b := bus.New()
	cfg := Config{
		Provider: anthropic.New(c.url, adaptertest.Secret("sk-FIXTURE-not-a-real-key")),
		Model:    "claude-opus-5-5", SystemPrompt: system,
		MaxSteps: 16, MaxTokens: 1024, AssertInvariant: true,
		SessionID: "test-session",
	}
	if tune != nil {
		tune(&cfg, b)
	}
	loop, err := NewLoop(cfg, b, c.log, c.reg)
	if err != nil {
		c.t.Fatal(err)
	}
	_, err = loop.Run(context.Background(), llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: prompt}}})
	return err
}

// requests is every request the server saw, decoded.
func (c *convo) requests() []wireRequest {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]wireRequest, 0, len(c.raw))
	for _, raw := range c.raw {
		var req wireRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			c.t.Fatalf("request is not JSON: %v\n%s", err, raw)
		}
		out = append(out, req)
	}
	return out
}

// twoTurnScript is a tool round and an answer per turn, each response opening
// with signed reasoning.
func twoTurnScript() []string {
	return []string{
		thinkingToolStep(0), thinkingAnswer("sig-a"),
		thinkingToolStep(2), thinkingAnswer("sig-b"),
		thinkingToolStep(4), thinkingAnswer("sig-c"),
	}
}

func roleOf(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var m struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m.Role
}

func systemMessages(t *testing.T, req wireRequest) []string {
	t.Helper()
	var out []string
	for _, raw := range req.Messages {
		if roleOf(t, raw) != "system" {
			continue
		}
		var m struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		var text string
		for _, c := range m.Content {
			text += c.Text
		}
		out = append(out, text)
	}
	return out
}

// assertFrameStable fails unless every request sends the same system and the
// same tool set, and returns how many requests it compared.
func assertFrameStable(t *testing.T, reqs []wireRequest) {
	t.Helper()
	for i, req := range reqs {
		if !bytes.Equal(req.System, reqs[0].System) {
			t.Errorf("request %d system differs from request 0:\n%s\n%s", i, req.System, reqs[0].System)
		}
		if !bytes.Equal(req.Tools, reqs[0].Tools) {
			t.Errorf("request %d tools differ from request 0:\n%s\n%s", i, req.Tools, reqs[0].Tools)
		}
	}
}

// AC1 and AC2: two Loops with different assembled prompts. The top-level system
// is the first prompt on every request; the change reaches the model as one
// role:system message after the second turn's user message, and it stays in the
// same place on every later request, so every replayed thinking block sees the
// prefix it was signed against.
func TestWireFrameFreezesSystemAcrossLoops(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []struct{ system, prompt string }{
		{"prompt one", "first"}, {"prompt two, with a new lesson", "second"}, {"prompt two, with a new lesson", "third"},
	} {
		if err := c.turn(turn.system, turn.prompt, nil); err != nil {
			t.Fatalf("turn %q: %v", turn.prompt, err)
		}
	}
	reqs := c.requests()
	if len(reqs) != 6 {
		t.Fatalf("requests = %d, want 6", len(reqs))
	}
	if n := assertPrefixesPreserved(t, reqs); n < 5 {
		t.Fatalf("only %d replays were checked", n)
	}
	assertFrameStable(t, reqs)
	if !strings.Contains(string(reqs[0].System), "prompt one") {
		t.Errorf("system = %s, want the first prompt", reqs[0].System)
	}
	last := reqs[len(reqs)-1]
	notices := systemMessages(t, last)
	if len(notices) != 1 || !strings.Contains(notices[0], "prompt two, with a new lesson") {
		t.Fatalf("system messages on the last request = %q, want exactly the one that delivered the change", notices)
	}
	// It sits right after turn two's user message and follows a user message.
	for i, raw := range last.Messages {
		if roleOf(t, raw) == "system" && (i == 0 || roleOf(t, last.Messages[i-1]) != "user") {
			t.Errorf("system message at %d does not follow a user message", i)
		}
	}
	if got := systemMessages(t, reqs[1]); len(got) != 0 {
		t.Errorf("the first turn sent system messages %q before anything changed", got)
	}
}

// A conversation resumed from its log keeps the frame: a new Loop over a log
// rebuilt from its events freezes to what the original conversation sent.
func TestWireFrameSurvivesResume(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("prompt one", "first", nil); err != nil {
		t.Fatal(err)
	}
	restored, err := session.RestoreLog(c.log.Events())
	if err != nil {
		t.Fatal(err)
	}
	c.log = restored
	if err := c.turn("prompt two", "second", nil); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	assertFrameStable(t, reqs)
	if n := assertPrefixesPreserved(t, reqs); n < 3 {
		t.Fatalf("only %d replays were checked", n)
	}
}

// A log written before the frame existed: what its conversation last sent
// top-level is the prompt its last system/prompt event recorded, and its blocks
// were signed under that. The frame adopts it, and the new prompt is a notice.
func TestWireFrameAdoptsTheLastPromptOfALegacyLog(t *testing.T) {
	log := session.NewLog()
	for _, e := range []struct {
		t session.Type
		p any
	}{
		{session.SystemPrompt, session.SystemPromptData{Text: "old one"}},
		{session.SystemPrompt, session.SystemPromptData{Text: "old two"}},
		{session.UserMessage, session.MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}}},
		{session.AssistantMessage, session.MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ReasoningBlock{Text: "t", Signature: "sig-old"}, llm.TextBlock{Text: "hello"}}}}},
	} {
		if _, err := log.Append(e.t, e.p); err != nil {
			t.Fatal(err)
		}
	}
	c := newConvo(t, twoTurnScript(), log)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("brand new", "again", nil); err != nil {
		t.Fatal(err)
	}
	req := c.requests()[0]
	if !strings.Contains(string(req.System), "old two") {
		t.Errorf("system = %s, want the prompt the legacy conversation last sent", req.System)
	}
	if got := systemMessages(t, req); len(got) != 1 || !strings.Contains(got[0], "brand new") {
		t.Errorf("system messages = %q, want one delivering the new prompt", got)
	}
	// What the log never recorded is the tools its blocks were signed under, so the
	// adopted frame is a boundary and the old reasoning is not replayed (ft-9a5710b6
	// item 3).
	if got := signedBlocks(t, req); len(got) != 0 {
		t.Errorf("the legacy reasoning block was replayed behind a frame nobody recorded: %v", got)
	}
}

// AC3: narrowing a step is not a change of the tool set on the wire. A listener
// that narrows the request leaves tools byte-identical; the model is told which
// tools are available; a call to a withheld tool is refused and nothing runs.
func TestWireFrameNarrowingDoesNotChangeTools(t *testing.T) {
	script := []string{
		thinkingToolStep(0), thinkingAnswer("sig-a"),
		wireStart + wireThinkingBlock(0, "plan", "sig-n") + wireToolCall(1, "toolu_n", "danger", `"{}"`, true) + wireFinish("tool_use"),
		thinkingAnswer("sig-b"),
	}
	c := newConvo(t, script, nil)
	var echoRan, dangerRan int
	if err := c.reg.Register(echoTool("echo", "echo", &echoRan)); err != nil {
		t.Fatal(err)
	}
	if err := c.reg.Register(echoTool("danger", "danger", &dangerRan)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "first", nil); err != nil {
		t.Fatal(err)
	}
	narrow := func(_ *Config, b *bus.Bus) {
		if _, err := bus.OnWaterfall(b, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
			var kept []llm.ToolSchema
			for _, s := range e.Request.Tools {
				if s.Name == "echo" {
					kept = append(kept, s)
				}
			}
			e.Request.Tools = kept
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.turn("p", "second", narrow); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	assertFrameStable(t, reqs)
	if n := assertPrefixesPreserved(t, reqs); n < 3 {
		t.Fatalf("only %d replays were checked", n)
	}
	if dangerRan != 0 {
		t.Errorf("a withheld tool ran %d times", dangerRan)
	}
	notices := systemMessages(t, reqs[len(reqs)-1])
	if len(notices) != 1 || !strings.Contains(notices[0], "echo") || strings.Contains(notices[0], "danger") {
		t.Errorf("system messages = %q, want one naming only echo as available", notices)
	}
}

// Offering nothing is tool_choice none over the same tools, not an empty list.
func TestWireFrameChatOnlyTurnKeepsToolsAndForbidsCalls(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "second", func(cfg *Config, _ *bus.Bus) { cfg.ChatOnly = true }); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	raw := c.raw[len(c.raw)-1]
	c.mu.Unlock()
	var body struct {
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if string(body.ToolChoice) != `{"type":"none"}` {
		t.Errorf("tool_choice = %s, want none", body.ToolChoice)
	}
	assertFrameStable(t, c.requests())
}

// A tool the conversation did not declare grows the frame at the turn boundary.
// The tools sit at the front of the prefix, so the signed reasoning before the
// boundary is stripped (a leading run) and the reason is in the log; reasoning
// produced afterwards is replayed against the new frame. A tool whose
// definition changed keeps the declared definition.
func TestWireFrameGrowthStripsOnlyTheLeadingRun(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.reg.Register(echoTool("late", "added after the first turn", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "second", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "third", nil); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	if !strings.Contains(string(reqs[2].Tools), `"late"`) {
		t.Fatalf("the late tool was never declared: %s", reqs[2].Tools)
	}
	for i := 2; i < len(reqs); i++ {
		for _, blk := range signedBlocks(t, reqs[i]) {
			if blk.signature == "sig-0" || blk.signature == "sig-a" {
				t.Errorf("request %d replays %s, which was signed before the tool set grew", i, blk.signature)
			}
		}
	}
	if n := assertPrefixesPreserved(t, reqs[2:]); n < 2 {
		t.Fatalf("only %d replays after the boundary were checked", n)
	}
	var grew []string
	for _, e := range c.log.Events() {
		if e.Type != session.WireFrame {
			continue
		}
		var d session.FrameData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		grew = append(grew, d.Why+":"+strings.Join(d.Added, ","))
	}
	if strings.Join(grew, " ") != "opened: tools_added:late" {
		t.Errorf("frames = %v, want opened then tools_added:late", grew)
	}
}

func TestWireFrameKeepsTheDeclaredDefinitionOfATool(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "version one", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("p", "first", nil); err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(c.bus)
	if err := reg.Register(echoTool("echo", "version two, reworded", nil)); err != nil {
		t.Fatal(err)
	}
	c.reg = reg
	if err := c.turn("p", "second", nil); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	assertFrameStable(t, reqs)
	if n := assertPrefixesPreserved(t, reqs); n < 3 {
		t.Fatalf("only %d replays were checked", n)
	}
}

// Controls. A provider that does not bind thinking, and a model that does not
// take system messages, keep sending what each Loop assembled.
func TestWireFrameLeavesOtherTargetsAlone(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
	}{
		{"unbound provider", "openai-compatible", "claude-opus-5-5"},
		{"model without system messages", "", "claude-sonnet-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newConvo(t, twoTurnScript(), nil)
			if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
				t.Fatal(err)
			}
			tune := func(cfg *Config, _ *bus.Bus) {
				cfg.Model = tc.model
				if tc.provider != "" {
					cfg.Provider = windowed{Provider: cfg.Provider, window: 1_000_000, name: tc.provider}
				}
			}
			if err := c.turn("prompt one", "first", tune); err != nil {
				t.Fatal(err)
			}
			if err := c.turn("prompt two", "second", tune); err != nil {
				t.Fatal(err)
			}
			reqs := c.requests()
			if !strings.Contains(string(reqs[len(reqs)-1].System), "prompt two") {
				t.Errorf("system = %s, want the Loop's own prompt", reqs[len(reqs)-1].System)
			}
			for i, req := range reqs {
				if got := systemMessages(t, req); len(got) != 0 {
					t.Errorf("request %d sent system messages %q", i, got)
				}
			}
			for _, e := range c.log.Events() {
				if e.Type == session.WireFrame || e.Type == session.WireNotice {
					t.Errorf("a %s event was recorded", e.Type)
				}
			}
		})
	}
}

// A conversation that moved to a target without system messages is sent its
// history without the notices the earlier target took.
func TestWireNoticesAreNotSentToATargetThatCannotCarryThem(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("one", "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("two", "second", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("two", "third", func(cfg *Config, _ *bus.Bus) { cfg.Model = "claude-sonnet-5" }); err != nil {
		t.Fatal(err)
	}
	reqs := c.requests()
	last := reqs[len(reqs)-1]
	if got := systemMessages(t, last); len(got) != 0 {
		t.Errorf("sent %q to a model that does not take system messages", got)
	}
}

// A listener that edits System in the LLMRequest waterfall changed what the
// model should be told. Top-level system is frozen, so the edit is delivered as
// a notice, once, and it is what the log holds.
func TestListenerSystemEditIsDeliveredAsANotice(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	edit := func(_ *Config, b *bus.Bus) {
		if _, err := bus.OnWaterfall(b, func(e LLMRequest, next bus.Next[LLMRequest]) LLMRequest {
			e.Request.System += " Also: answer briefly."
			return next(e)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, turn := range []struct {
		prompt string
		tune   func(*Config, *bus.Bus)
	}{{"one", nil}, {"two", edit}, {"three", edit}} {
		if err := c.turn("base prompt", turn.prompt, turn.tune); err != nil {
			t.Fatalf("%s: %v", turn.prompt, err)
		}
	}
	reqs := c.requests()
	assertFrameStable(t, reqs)
	var got []string
	for _, req := range reqs {
		got = systemMessages(t, req)
	}
	if len(got) != 1 || !strings.Contains(got[0], "base prompt Also: answer briefly.") {
		t.Fatalf("last request system messages = %q, want the one notice carrying the edited prompt", got)
	}
	if n := len(advNotices(c.log)); n != 1 {
		t.Errorf("%d notices, want 1: the same edit on the next turn is already delivered", n)
	}
}

// The request that carried a notice fails, so no assistant turn answered it. The
// next turn must succeed, must not send user, system, user, and must say again
// what the lost notice said: the model never held it.
func TestNoticeOfAFailedRequestIsSaidAgain(t *testing.T) {
	c := newConvo(t, twoTurnScript(), nil)
	if err := c.reg.Register(echoTool("echo", "echo", nil)); err != nil {
		t.Fatal(err)
	}
	advServe(t, c, twoTurnScript(), map[int]int{2: 400})
	if err := c.turn("prompt one", "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.turn("prompt two", "second", nil); err == nil {
		t.Fatal("the fixture refusal did not fail the turn")
	}
	if err := c.turn("prompt two", "third", nil); err != nil {
		t.Fatalf("the turn after a failed request must succeed: %v", err)
	}
	reqs := c.requests()
	last := reqs[len(reqs)-1]
	if p := advPlacementProblems(t, last); len(p) != 0 {
		t.Errorf("placement: %v", p)
	}
	got := systemMessages(t, last)
	if len(got) != 1 || !strings.Contains(got[0], "prompt two") {
		t.Errorf("system messages = %q, want the one notice that says prompt two again", got)
	}
}

func registerDynamicTools(t *testing.T, reg *tools.Registry, activateReadOnly bool) (activations, readOnlySpecial, mutatingSpecial *int) {
	t.Helper()
	activations, readOnlySpecial, mutatingSpecial = new(int), new(int), new(int)
	if err := reg.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: tools.ActivateToolName, Description: "activate", InputSchema: []byte(`{"type":"object"}`)},
		ReadOnly: activateReadOnly,
		Group:    tools.GroupCore,
		Handler: func(context.Context, tools.Call) tools.Result {
			*activations++
			if _, err := reg.Activate("specialized"); err != nil {
				return tools.Errorf("activation failed: %v", err)
			}
			return tools.Result{Text: "activated"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		name     string
		readOnly bool
		counter  *int
	}{
		{"specialized_read", true, readOnlySpecial},
		{"specialized_write", false, mutatingSpecial},
	} {
		tool := echoTool(spec.name, spec.name, spec.counter)
		tool.Group = "specialized"
		tool.Extended = true
		tool.ReadOnly = spec.readOnly
		if err := reg.Register(tool); err != nil {
			t.Fatal(err)
		}
	}
	reg.EnableDynamic(tools.ActivateToolName)
	return activations, readOnlySpecial, mutatingSpecial
}

func loggedToolResult(t *testing.T, log *session.Log, callID string) session.ToolResultData {
	t.Helper()
	for _, e := range log.Events() {
		if e.Type != session.ToolResult {
			continue
		}
		var d session.ToolResultData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if string(d.ToolCallID) == callID {
			return d
		}
	}
	t.Fatalf("no tool result logged for %q", callID)
	return session.ToolResultData{}
}

func assertZeroStaleDrops(t *testing.T, log *session.Log) {
	t.Helper()
	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	_, drops, err := log.StripStale(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(drops) != 0 {
		t.Errorf("StripStale dropped %d thinking block(s), want 0: %+v", len(drops), drops)
	}
}

func TestWireFrameDynamicActivationNextStep(t *testing.T) {
	script := []string{
		wireStart + wireThinkingBlock(0, "activate first", "sig-1") +
			wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) + wireFinish("tool_use"),
		wireStart + wireThinkingBlock(0, "use specialized", "sig-2") +
			wireToolCall(1, "toolu_spec", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
		thinkingAnswer("sig-3"),
	}
	c := newConvo(t, script, nil)
	activations, readSpec, _ := registerDynamicTools(t, c.reg, true)

	if err := c.turn("dynamic prompt", "run specialized", nil); err != nil {
		t.Fatal(err)
	}
	if *activations != 1 || *readSpec != 1 {
		t.Fatalf("activations=%d specialized_read=%d, want 1 and 1", *activations, *readSpec)
	}
	if res := loggedToolResult(t, c.log, "toolu_spec"); res.IsError {
		t.Fatalf("activated tool returned error: %+v", res)
	}

	reqs := c.requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	assertFrameStable(t, reqs)
	if got := wireToolNames(t, reqs[0].Tools); !slices.Equal(got, []string{tools.ActivateToolName, "specialized_read", "specialized_write"}) {
		t.Fatalf("declared tools = %v, want all eligible tools sorted", got)
	}
	if n := assertPrefixesPreserved(t, reqs); n < 1 {
		t.Fatalf("only %d replays were checked", n)
	}
	if got := signedBlocks(t, reqs[2]); len(got) != 2 || got[0].signature != "sig-1" || got[1].signature != "sig-2" {
		t.Errorf("request 2 signed blocks = %+v, want sig-1 and sig-2 preserved", got)
	}
	assertZeroStaleDrops(t, c.log)

	notices := advNotices(c.log)
	if len(notices) != 2 {
		t.Fatalf("notices = %d, want 2 (initial narrow + post-activation widen): %+v", len(notices), notices)
	}
	if !slices.Equal(notices[0].Offered, []string{tools.ActivateToolName}) {
		t.Errorf("first notice offered = %v, want [%s]", notices[0].Offered, tools.ActivateToolName)
	}
	if !slices.Equal(notices[1].Offered, []string{tools.ActivateToolName, "specialized_read", "specialized_write"}) {
		t.Errorf("second notice offered = %v, want widened active set", notices[1].Offered)
	}
	var frames int
	for _, e := range c.log.Events() {
		if e.Type == session.WireFrame {
			frames++
		}
	}
	if frames != 1 {
		t.Errorf("wire/frame count = %d, want 1 (no frame growth)", frames)
	}
}

func TestWireFrameDynamicActivationSameResponse(t *testing.T) {
	script := []string{
		wireStart + wireThinkingBlock(0, "activate and use", "sig-1") +
			wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) +
			wireToolCall(2, "toolu_spec", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
		thinkingAnswer("sig-2"),
	}
	c := newConvo(t, script, nil)
	activations, readSpec, _ := registerDynamicTools(t, c.reg, true)

	if err := c.turn("dynamic prompt", "activate and run", nil); err != nil {
		t.Fatal(err)
	}
	if *activations != 1 || *readSpec != 1 {
		t.Fatalf("activations=%d specialized_read=%d, want 1 and 1", *activations, *readSpec)
	}
	if res := loggedToolResult(t, c.log, "toolu_spec"); res.IsError {
		t.Fatalf("same-response activated tool returned error: %+v", res)
	}

	reqs := c.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	assertFrameStable(t, reqs)
	assertPrefixesPreserved(t, reqs)
	if got := signedBlocks(t, reqs[1]); len(got) != 1 || got[0].signature != "sig-1" {
		t.Errorf("request 1 signed blocks = %+v, want sig-1 preserved", got)
	}
	assertZeroStaleDrops(t, c.log)
	notices := advNotices(c.log)
	if len(notices) != 2 {
		t.Fatalf("notices = %d, want 2: %+v", len(notices), notices)
	}
	if !slices.Contains(notices[1].Offered, "specialized_read") {
		t.Errorf("second notice offered = %v, want specialized_read included", notices[1].Offered)
	}
}

func TestWireFrameDynamicFiltersRespectLoopFlags(t *testing.T) {
	t.Run("ReadOnly", func(t *testing.T) {
		script := []string{
			wireStart + wireThinkingBlock(0, "try both", "sig-1") +
				wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) +
				wireToolCall(2, "toolu_read", "specialized_read", `"{}"`, true) +
				wireToolCall(3, "toolu_write", "specialized_write", `"{}"`, true) + wireFinish("tool_use"),
			thinkingAnswer("sig-2"),
		}
		c := newConvo(t, script, nil)
		activations, readSpec, writeSpec := registerDynamicTools(t, c.reg, true)
		if err := c.turn("p", "go", func(cfg *Config, _ *bus.Bus) { cfg.ReadOnly = true }); err != nil {
			t.Fatal(err)
		}
		if *activations != 1 || *readSpec != 1 || *writeSpec != 0 {
			t.Fatalf("activations=%d read=%d write=%d, want 1, 1, 0", *activations, *readSpec, *writeSpec)
		}
		if got := wireToolNames(t, c.requests()[0].Tools); !slices.Equal(got, []string{tools.ActivateToolName, "specialized_read"}) {
			t.Fatalf("ReadOnly declared tools = %v, want only read-only tools", got)
		}
		if res := loggedToolResult(t, c.log, "toolu_read"); res.IsError {
			t.Fatalf("specialized_read returned error: %+v", res)
		}
		if res := loggedToolResult(t, c.log, "toolu_write"); !res.IsError {
			t.Fatalf("specialized_write was not refused: %+v", res)
		}
		assertFrameStable(t, c.requests())
		assertZeroStaleDrops(t, c.log)
	})

	t.Run("CoreToolsOnly", func(t *testing.T) {
		script := []string{
			wireStart + wireThinkingBlock(0, "try extended", "sig-1") +
				wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) +
				wireToolCall(2, "toolu_read", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
			thinkingAnswer("sig-2"),
		}
		c := newConvo(t, script, nil)
		activations, readSpec, writeSpec := registerDynamicTools(t, c.reg, true)
		if err := c.turn("p", "go", func(cfg *Config, _ *bus.Bus) { cfg.CoreToolsOnly = true }); err != nil {
			t.Fatal(err)
		}
		if *activations != 1 || *readSpec != 0 || *writeSpec != 0 {
			t.Fatalf("activations=%d read=%d write=%d, want 1, 0, 0", *activations, *readSpec, *writeSpec)
		}
		if got := wireToolNames(t, c.requests()[0].Tools); !slices.Equal(got, []string{tools.ActivateToolName}) {
			t.Fatalf("CoreToolsOnly declared tools = %v, want only core tool", got)
		}
		if res := loggedToolResult(t, c.log, "toolu_read"); !res.IsError {
			t.Fatalf("extended tool was not refused: %+v", res)
		}
		assertFrameStable(t, c.requests())
	})

	t.Run("ChatOnly", func(t *testing.T) {
		script := []string{
			wireStart + wireThinkingBlock(0, "try tool", "sig-1") +
				wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) +
				wireToolCall(2, "toolu_read", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
			thinkingAnswer("sig-2"),
		}
		c := newConvo(t, script, nil)
		activations, readSpec, _ := registerDynamicTools(t, c.reg, true)
		if err := c.turn("p", "go", func(cfg *Config, _ *bus.Bus) { cfg.ChatOnly = true }); err != nil {
			t.Fatal(err)
		}
		if *activations != 0 || *readSpec != 0 {
			t.Fatalf("activations=%d read=%d, want 0, 0", *activations, *readSpec)
		}
		if raw := c.requests()[0].Tools; len(raw) != 0 && string(raw) != "null" && string(raw) != "[]" {
			t.Fatalf("ChatOnly declared tools = %s, want none", raw)
		}
	})
}

func TestWireFrameDynamicSurvivesResume(t *testing.T) {
	script := []string{
		wireStart + wireThinkingBlock(0, "activate", "sig-1") +
			wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) + wireFinish("tool_use"),
		wireStart + wireThinkingBlock(0, "use", "sig-2") +
			wireToolCall(1, "toolu_spec1", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
		thinkingAnswer("sig-3"),
		wireStart + wireThinkingBlock(0, "use again", "sig-4") +
			wireToolCall(1, "toolu_spec2", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
		thinkingAnswer("sig-5"),
	}
	c := newConvo(t, script, nil)
	_, readSpec, _ := registerDynamicTools(t, c.reg, true)

	if err := c.turn("p", "first", nil); err != nil {
		t.Fatal(err)
	}
	restored, err := session.RestoreLog(c.log.Events())
	if err != nil {
		t.Fatal(err)
	}
	c.log = restored
	if err := c.turn("p", "second", nil); err != nil {
		t.Fatal(err)
	}
	if *readSpec != 2 {
		t.Fatalf("specialized_read ran %d times, want 2", *readSpec)
	}
	reqs := c.requests()
	assertFrameStable(t, reqs)
	if n := assertPrefixesPreserved(t, reqs); n < 4 {
		t.Fatalf("only %d replays were checked", n)
	}
	assertZeroStaleDrops(t, c.log)
	var frames int
	for _, e := range c.log.Events() {
		if e.Type == session.WireFrame {
			frames++
		}
	}
	if frames != 1 {
		t.Errorf("wire/frame count = %d, want 1 across resume", frames)
	}
}

func TestWireFrameDynamicRefusesInactiveBeforeActivation(t *testing.T) {
	script := []string{
		wireStart + wireThinkingBlock(0, "skip activation", "sig-1") +
			wireToolCall(1, "toolu_spec", "specialized_read", `"{}"`, true) + wireFinish("tool_use"),
		thinkingAnswer("sig-2"),
	}
	c := newConvo(t, script, nil)
	_, readSpec, _ := registerDynamicTools(t, c.reg, true)

	if err := c.turn("p", "call inactive", nil); err != nil {
		t.Fatal(err)
	}
	if *readSpec != 0 {
		t.Fatalf("inactive tool ran %d times, want 0", *readSpec)
	}
	res := loggedToolResult(t, c.log, "toolu_spec")
	if !res.IsError || !strings.Contains(res.Text, tools.ActivateToolName) {
		t.Fatalf("result = %+v, want error hinting %s", res, tools.ActivateToolName)
	}
}
