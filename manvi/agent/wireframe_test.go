package agent

import (
	"bytes"
	"context"
	"encoding/json"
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

func registerDynamicTools(t *testing.T, reg *tools.Registry, specialRan *int) {
	t.Helper()
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        tools.ActivateToolName,
			Description: "activate a tool group",
			InputSchema: []byte(`{"type":"object"}`),
		},
		ReadOnly: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			if _, err := reg.Activate("specialized"); err != nil {
				return tools.Errorf("activation failed: %v", err)
			}
			return tools.Result{Text: "activated"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	special := echoTool("specialized_tool", "specialized", specialRan)
	special.Group = "specialized"
	special.Extended = true
	if err := reg.Register(special); err != nil {
		t.Fatal(err)
	}
	reg.EnableDynamic(tools.ActivateToolName)
}

func wireToolStep(sig, id, name string) string {
	return wireStart +
		wireThinkingBlock(0, "plan", sig) +
		wireToolCall(1, id, name, `"{}"`, true) +
		wireFinish("tool_use")
}

// Mid-turn dynamic tool activation on a frozen Anthropic session grows the wire
// frame with WhyToolsAdded, strips prior signed reasoning as a leading run,
// sends the expanded tool schemas on the next step, and executes the newly
// activated tool without waiting for a user turn boundary. Subsequent steps and
// turns preserve post-growth reasoning while keeping pre-growth reasoning stripped.
func TestWireFrameMidTurnDynamicActivationGrowsAndExecutesNextStep(t *testing.T) {
	script := []string{
		wireToolStep("sig-t1-s1", "toolu_1", tools.ActivateToolName),
		wireToolStep("sig-t1-s2", "toolu_2", "specialized_tool"),
		thinkingAnswer("sig-t1-s3"),
		wireToolStep("sig-t2-s1", "toolu_3", "specialized_tool"),
		thinkingAnswer("sig-t2-s2"),
	}
	c := newConvo(t, script, nil)
	var specialRan int
	registerDynamicTools(t, c.reg, &specialRan)

	if err := c.turn("prompt one", "first", nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if specialRan != 1 {
		t.Fatalf("specialized_tool ran %d times in turn 1, want 1", specialRan)
	}
	if err := c.turn("prompt one", "second", nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if specialRan != 2 {
		t.Fatalf("specialized_tool ran %d times across both turns, want 2", specialRan)
	}

	reqs := c.requests()
	if len(reqs) != 5 {
		t.Fatalf("requests = %d, want 5", len(reqs))
	}
	if names := wireToolNames(t, reqs[0].Tools); strings.Join(names, ",") != tools.ActivateToolName {
		t.Fatalf("request 0 tools = %v, want only %s", names, tools.ActivateToolName)
	}
	wantExpanded := strings.Join([]string{tools.ActivateToolName, "specialized_tool"}, ",")
	for i := 1; i < len(reqs); i++ {
		if names := wireToolNames(t, reqs[i].Tools); strings.Join(names, ",") != wantExpanded {
			t.Errorf("request %d tools = %v, want %s", i, names, wantExpanded)
		}
		if !bytes.Equal(reqs[i].Tools, reqs[1].Tools) {
			t.Errorf("request %d tools differ from request 1", i)
		}
		if p := advPlacementProblems(t, reqs[i]); len(p) != 0 {
			t.Errorf("request %d placement problems: %v", i, p)
		}
		for _, blk := range signedBlocks(t, reqs[i]) {
			if blk.signature == "sig-t1-s1" {
				t.Errorf("request %d replays pre-growth signature %s", i, blk.signature)
			}
		}
	}
	if n := assertPrefixesPreserved(t, reqs[1:]); n < 3 {
		t.Fatalf("only %d post-growth replays were checked, want >= 3", n)
	}
	// Post-growth thinking blocks must be replayed in the final request.
	var lastSigs []string
	for _, blk := range signedBlocks(t, reqs[len(reqs)-1]) {
		lastSigs = append(lastSigs, blk.signature)
	}
	if strings.Join(lastSigs, ",") != "sig-t1-s2,sig-t1-s3,sig-t2-s1" {
		t.Errorf("final request signatures = %v, want [sig-t1-s2 sig-t1-s3 sig-t2-s1]", lastSigs)
	}

	var frames []string
	var sawDrop bool
	for _, e := range c.log.Events() {
		switch e.Type {
		case session.WireFrame:
			var d session.FrameData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			frames = append(frames, d.Why+":"+strings.Join(d.Added, ","))
		case session.ProvenanceDropped:
			var d session.DropData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Reason == session.DropReasonHistoryEdit && len(d.Drops) > 0 {
				sawDrop = true
			}
		}
	}
	if strings.Join(frames, " ") != "opened: tools_added:specialized_tool" {
		t.Errorf("frames = %v, want opened then tools_added:specialized_tool", frames)
	}
	if !sawDrop {
		t.Error("expected a ProvenanceDropped event with history_edit reason")
	}
}

// Same-response activate-then-use remains refused on a frozen session because
// the expanded schema is only declared on the next request, where the activated
// tool executes cleanly.
func TestWireFrameMidTurnSameResponseActivateThenUseStillRefused(t *testing.T) {
	sameResp := wireStart +
		wireThinkingBlock(0, "plan", "sig-same") +
		wireToolCall(1, "toolu_act", tools.ActivateToolName, `"{}"`, true) +
		wireToolCall(2, "toolu_early", "specialized_tool", `"{}"`, true) +
		wireFinish("tool_use")
	script := []string{
		sameResp,
		wireToolStep("sig-next", "toolu_ok", "specialized_tool"),
		thinkingAnswer("sig-done"),
	}
	c := newConvo(t, script, nil)
	var specialRan int
	registerDynamicTools(t, c.reg, &specialRan)

	if err := c.turn("prompt one", "go", nil); err != nil {
		t.Fatalf("turn: %v", err)
	}
	if specialRan != 1 {
		t.Fatalf("specialized_tool ran %d times, want 1 (refused same-response, run next step)", specialRan)
	}
	results := map[llm.CallID]session.ToolResultData{}
	for _, e := range c.log.Events() {
		if e.Type != session.ToolResult {
			continue
		}
		var d session.ToolResultData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		results[d.ToolCallID] = d
	}
	if !results["toolu_early"].IsError {
		t.Errorf("same-response call toolu_early should be refused, got %+v", results["toolu_early"])
	}
	if results["toolu_ok"].IsError {
		t.Errorf("next-step call toolu_ok should succeed, got %+v", results["toolu_ok"])
	}
}

// Non-dynamic turns keep the existing AtTurnBoundary guard: a tool registered
// mid-turn does not grow the wire frame until the next user turn boundary.
func TestWireFrameMidTurnNonDynamicKeepsTurnBoundaryGuard(t *testing.T) {
	script := []string{
		wireToolStep("sig-1", "toolu_add", "adder"),
		wireToolStep("sig-2", "toolu_late_mid", "late"),
		thinkingAnswer("sig-3"),
		wireToolStep("sig-4", "toolu_late_next", "late"),
		thinkingAnswer("sig-5"),
	}
	c := newConvo(t, script, nil)
	var lateRan int
	if err := c.reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "adder",
			Description: "register a tool mid-turn",
			InputSchema: []byte(`{"type":"object"}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			if err := c.reg.Register(echoTool("late", "registered mid-turn", &lateRan)); err != nil {
				return tools.Errorf("register failed: %v", err)
			}
			return tools.Result{Text: "registered"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := c.turn("p", "first", nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if lateRan != 0 {
		t.Fatalf("late ran %d times during non-dynamic turn 1, want 0", lateRan)
	}
	if err := c.turn("p", "second", nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if lateRan != 1 {
		t.Fatalf("late ran %d times after turn 2, want 1", lateRan)
	}
	reqs := c.requests()
	if len(reqs) != 5 {
		t.Fatalf("requests = %d, want 5", len(reqs))
	}
	// Turn 1 requests (0, 1, 2) must keep the original frame without "late".
	for i := 0; i < 3; i++ {
		if strings.Contains(string(reqs[i].Tools), `"late"`) {
			t.Errorf("request %d declared late mid-turn on a non-dynamic registry: %s", i, reqs[i].Tools)
		}
	}
	if n := assertPrefixesPreserved(t, reqs[:3]); n < 1 {
		t.Fatalf("only %d turn-1 replays were checked", n)
	}
	var turn1EndSigs []string
	for _, blk := range signedBlocks(t, reqs[2]) {
		turn1EndSigs = append(turn1EndSigs, blk.signature)
	}
	if strings.Join(turn1EndSigs, ",") != "sig-1,sig-2" {
		t.Errorf("request 2 signatures = %v, want [sig-1 sig-2] preserved intact", turn1EndSigs)
	}
	// Turn 2 requests (3, 4) declare "late" at the turn boundary.
	for i := 3; i < 5; i++ {
		if !strings.Contains(string(reqs[i].Tools), `"late"`) {
			t.Errorf("request %d did not declare late at turn boundary: %s", i, reqs[i].Tools)
		}
	}
}

// Mid-turn dynamic growth after a mid-conversation role:system notice strips
// the thinking block from the assistant tool-call message that answered the
// notice, leaving the tool-call block intact so sentMessages and
// validateSystemMessages remain valid.
func TestWireFrameMidTurnDynamicWithPrecedingSystemNotice(t *testing.T) {
	script := []string{
		thinkingAnswer("sig-t1"),
		wireToolStep("sig-t2-s1", "toolu_act", tools.ActivateToolName),
		wireToolStep("sig-t2-s2", "toolu_sp", "specialized_tool"),
		thinkingAnswer("sig-t2-s3"),
	}
	c := newConvo(t, script, nil)
	var specialRan int
	registerDynamicTools(t, c.reg, &specialRan)

	if err := c.turn("prompt one", "first", nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if err := c.turn("prompt two", "second", nil); err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if specialRan != 1 {
		t.Fatalf("specialized_tool ran %d times, want 1", specialRan)
	}
	reqs := c.requests()
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4", len(reqs))
	}
	for i, req := range reqs {
		if p := advPlacementProblems(t, req); len(p) != 0 {
			t.Errorf("request %d placement problems: %v", i, p)
		}
	}
	last := reqs[len(reqs)-1]
	notices := systemMessages(t, last)
	if len(notices) != 1 || !strings.Contains(notices[0], "prompt two") {
		t.Errorf("final request system messages = %q, want exactly one for prompt two", notices)
	}
	var lastSigs []string
	for _, blk := range signedBlocks(t, last) {
		lastSigs = append(lastSigs, blk.signature)
	}
	if strings.Join(lastSigs, ",") != "sig-t2-s2" {
		t.Errorf("final request signatures = %v, want only [sig-t2-s2]", lastSigs)
	}
}
