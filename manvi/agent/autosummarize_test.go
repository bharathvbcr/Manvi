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
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// respondingProvider answers each request from what the request holds, so a test
// need not know at which step a window fills.
type respondingProvider struct {
	*replay.Provider
	answer func(req llm.Request, n int) replay.Turn

	mu   sync.Mutex
	reqs []llm.Request
}

func (p *respondingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	n := len(p.reqs)
	p.mu.Unlock()
	return replay.New(replay.Fixture{Turns: []replay.Turn{p.answer(req, n)}}).Stream(ctx, req)
}

func asksForSummary(req llm.Request) bool {
	return len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Text() == summaryInstruction
}

// summaryRequests counts the requests that asked for a summary.
func (p *respondingProvider) summaryRequests() int {
	n := 0
	for _, req := range p.reqs {
		if asksForSummary(req) {
			n++
		}
	}
	return n
}

func say(text string) replay.Turn {
	return replay.Turn{Message: textMessage(llm.RoleAssistant, text), StopReason: llm.StopEndTurn, Usage: llm.Usage{OutputTokens: 7}}
}

func read(n, file int) replay.Turn {
	return replay.Turn{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: llm.CallID(fmt.Sprintf("c%d", n)), Name: "read", Arguments: fmt.Appendf(nil, `{"file":%d}`, file)},
		}},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{OutputTokens: 7},
	}
}

// autoLoop is a loop over a 16K window whose read tool returns about 1,200
// tokens a file.
func autoLoop(t *testing.T, answer func(req llm.Request, n int) replay.Turn, edit func(*Config)) (*Loop, *respondingProvider, *session.Log) {
	t.Helper()
	p := &respondingProvider{answer: answer, Provider: replay.New(replay.Fixture{
		Capabilities: []llm.Capability{{Provider: "replay", Model: "m", ContextWindow: 16384, MaxOutputTokens: 4096, SupportsTools: true, SupportsStreaming: true}},
	})}
	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "read", Description: "read a file", InputSchema: []byte(`{"type":"object","properties":{"file":{"type":"integer"}}}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result {
			return tools.Result{Text: string(c.Arguments) + "\n" + strings.Repeat("some line of a source file\n", 180)}
		},
		ReadOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	log := session.NewLog()
	cfg := Config{Provider: p, Model: "m", SystemPrompt: "sys", MaxSteps: 60, MaxTokens: 1024, AssertInvariant: true, AutoSummarize: true}
	if edit != nil {
		edit(&cfg)
	}
	loop, err := NewLoop(cfg, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	return loop, p, log
}

// destroyed counts the events that shortened or dropped history rather than
// summarizing it.
func destroyed(t *testing.T, log *session.Log) int {
	t.Helper()
	spans, err := log.DeriveMessageSpans()
	if err != nil {
		t.Fatal(err)
	}
	n := eventCount(log, session.ToolResultCompacted) + eventCount(log, session.ContextOverflow)
	for _, s := range spans {
		if s.IsEvictionNotice && !s.IsSummary {
			n++
		}
	}
	return n
}

// TestALongTurnIsSummarizedBeforeAnythingIsDropped fills a window several times
// over inside one turn, the case /compact cannot reach.
func TestALongTurnIsSummarizedBeforeAnythingIsDropped(t *testing.T) {
	const files = 25
	reads := 0
	loop, p, log := autoLoop(t, func(req llm.Request, n int) replay.Turn {
		if asksForSummary(req) {
			return say(fmt.Sprintf("SUMMARY after %d reads", reads))
		}
		if reads == files {
			return say("all done")
		}
		reads++
		return read(n, reads)
	}, nil)
	const ask = "read every file and keep the API stable"
	out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, ask))
	if err != nil {
		t.Fatal(err)
	}
	if out.Final.Text() != "all done" || out.AutoSummaryFailed != "" {
		t.Fatalf("final = %q, summary failure = %q", out.Final.Text(), out.AutoSummaryFailed)
	}
	if out.AutoSummaries < 2 || out.AutoSummaries != p.summaryRequests() {
		t.Fatalf("AutoSummaries = %d with %d request(s) for one, want at least 2 and equal", out.AutoSummaries, p.summaryRequests())
	}
	// Each summary buys room: it is not asked for every few steps.
	if out.AutoSummaries > files/4 {
		t.Errorf("%d summaries over %d reads", out.AutoSummaries, files)
	}
	if n := destroyed(t, log); n != 0 {
		t.Errorf("%d result(s) or exchange(s) were shortened or dropped, so a summary was written over gaps", n)
	}
	for i, req := range p.reqs {
		if i == 0 || !asksForSummary(p.reqs[i-1]) {
			continue
		}
		if len(req.Messages) != 1 {
			t.Fatalf("request %d after a summary has %d messages, want the summary alone", i, len(req.Messages))
		}
		text := req.Messages[0].Text()
		for _, want := range []string{"SUMMARY after", ask, "automatically", "Continue it from the summary"} {
			if !strings.Contains(text, want) {
				t.Errorf("request %d opens without %q:\n%s", i, want, text)
			}
		}
		if req.NoToolCalls {
			t.Errorf("request %d still has tool calls off", i)
		}
	}

	// One turn, every step closed, every request accounted for.
	if a, b := eventCount(log, session.TurnStart), eventCount(log, session.TurnEnd); a != 1 || b != 1 {
		t.Errorf("turn/start=%d turn/end=%d, want one turn", a, b)
	}
	if a, b := eventCount(log, session.StepStart), eventCount(log, session.StepEnd); a != len(p.reqs) || b != len(p.reqs) || out.Steps != len(p.reqs) {
		t.Errorf("step/start=%d step/end=%d Steps=%d for %d requests", a, b, out.Steps, len(p.reqs))
	}
	if out.Usage.OutputTokens != 7*len(p.reqs) || out.BudgetSpent != len(p.reqs) {
		t.Errorf("output tokens = %d, budget spent = %d, want every one of %d requests counted", out.Usage.OutputTokens, out.BudgetSpent, len(p.reqs))
	}
	for _, e := range log.Events() {
		if e.Type == session.HistoryEvicted && !strings.Contains(string(e.Data), `"auto":true`) {
			t.Errorf("a summary is not marked automatic: %.200s", e.Data)
		}
	}
}

// TestAnUnansweredPromptFollowsTheSummaryAsWritten: a new prompt is what fills
// the window as often as anything, and the model has not seen it yet.
func TestAnUnansweredPromptFollowsTheSummaryAsWritten(t *testing.T) {
	loop, p, _ := autoLoop(t, func(req llm.Request, n int) replay.Turn {
		switch {
		case asksForSummary(req):
			return say("SUMMARY")
		case n == 1:
			return say(strings.Repeat("a long explanation of the design. ", 1500))
		}
		return say("ok")
	}, nil)
	if _, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "first")); err != nil {
		t.Fatal(err)
	}
	second := "second " + strings.Repeat("and a detail ", 300)
	out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, second))
	if err != nil {
		t.Fatal(err)
	}
	if out.AutoSummaries != 1 {
		t.Fatalf("AutoSummaries = %d, want 1", out.AutoSummaries)
	}
	// The request joins consecutive user messages into one, block for block.
	last := p.reqs[len(p.reqs)-1].Messages
	if len(last) != 1 || len(last[0].Content) != 2 {
		t.Fatalf("the turn went on with %+v, want the summary and then the prompt", last)
	}
	summary, _ := last[0].Content[0].(llm.TextBlock)
	prompt, _ := last[0].Content[1].(llm.TextBlock)
	if !strings.Contains(summary.Text, "SUMMARY") || prompt.Text != second {
		t.Fatalf("blocks = %.80q, %.80q; want the summary, then the prompt as written", summary.Text, prompt.Text)
	}
	if strings.Contains(summary.Text, "and a detail") {
		t.Error("the prompt is quoted in the summary as well")
	}
}

// TestFilesCanBeReadAgainAfterASummary: the summary tells the model to look
// again, and the repeat ledger would refuse the fourth identical call.
func TestFilesCanBeReadAgainAfterASummary(t *testing.T) {
	summarized, again, next := false, 0, 1
	loop, _, _ := autoLoop(t, func(req llm.Request, n int) replay.Turn {
		switch {
		case asksForSummary(req):
			summarized = true
			return say("SUMMARY")
		case n <= RepeatLimit:
			return read(n, 1)
		case !summarized:
			next++
			return read(n, next)
		case again < RepeatLimit:
			again++
			return read(n, 1)
		}
		return say("done")
	}, nil)
	out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.AutoSummaries != 1 || again != RepeatLimit {
		t.Fatalf("AutoSummaries = %d, reads after it = %d", out.AutoSummaries, again)
	}
	if out.Repeated != 0 || out.Stalled != 0 {
		t.Errorf("Repeated = %d, Stalled = %d: a file the model no longer has was refused", out.Repeated, out.Stalled)
	}
}

// TestAFailedAutoSummaryNeverCostsTheTurn: it is tried once, reported, and the
// turn finishes the way it would have without it.
func TestAFailedAutoSummaryNeverCostsTheTurn(t *testing.T) {
	for name, bad := range map[string]replay.Turn{
		"provider error": {Err: "summary server fell over"},
		"cut off":        {Message: textMessage(llm.RoleAssistant, "half a summ"), StopReason: llm.StopMaxTokens},
	} {
		t.Run(name, func(t *testing.T) {
			reads := 0
			loop, p, log := autoLoop(t, func(req llm.Request, n int) replay.Turn {
				if asksForSummary(req) {
					return bad
				}
				if reads == 25 {
					return say("all done")
				}
				reads++
				return read(n, reads)
			}, nil)
			out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go"))
			if err != nil {
				t.Fatalf("the turn failed with the summary: %v", err)
			}
			if out.Final.Text() != "all done" || out.AutoSummaries != 0 || out.AutoSummaryFailed == "" {
				t.Errorf("final = %q, summaries = %d, failure = %q", out.Final.Text(), out.AutoSummaries, out.AutoSummaryFailed)
			}
			if n := p.summaryRequests(); n != 1 {
				t.Errorf("a failing summary was paid for %d times in one turn, want 1", n)
			}
			if destroyed(t, log) == 0 {
				t.Error("nothing was shortened either, so the window was never full and this proves nothing")
			}
			if a, b := eventCount(log, session.StepStart), eventCount(log, session.StepEnd); a != b {
				t.Errorf("step/start=%d step/end=%d", a, b)
			}
		})
	}
}

// crampedPrompt takes most of autoLoop's window.
var crampedPrompt = strings.Repeat("a rule to follow. ", 1650)

// TestACrampedWindowIsSummarizedRatherThanEvicted: with little room for the
// conversation, shortening comes first, and a summary takes the place of
// dropping exchanges once there is nothing left to shorten.
func TestACrampedWindowIsSummarizedRatherThanEvicted(t *testing.T) {
	loop, p, log := autoLoop(t, func(req llm.Request, n int) replay.Turn {
		if asksForSummary(req) {
			return say("SUMMARY")
		}
		return say(fmt.Sprintf("answer %d ", n) + strings.Repeat("and the reasoning behind it. ", 90))
	}, func(c *Config) { c.SystemPrompt, c.MaxTokens = crampedPrompt, 4096 })
	total := 0
	for i := range 16 {
		out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, fmt.Sprintf("question %d", i)))
		if err != nil {
			t.Fatal(err)
		}
		if out.AutoSummaryFailed != "" {
			t.Fatalf("turn %d: %s", i, out.AutoSummaryFailed)
		}
		total += out.AutoSummaries
	}
	if total == 0 || total > 5 {
		t.Errorf("%d summaries over 16 turns", total)
	}
	for _, e := range log.Events() {
		if e.Type == session.ContextOverflow || (e.Type == session.HistoryEvicted && !strings.Contains(string(e.Data), `"summary":true`)) {
			t.Errorf("exchanges were dropped or the window overflowed: %s %.120s", e.Type, e.Data)
		}
	}
	for _, req := range p.reqs {
		if asksForSummary(req) && len(req.Messages) < 6 {
			t.Errorf("a summary was written from %d messages", len(req.Messages))
		}
	}
}

func TestAutoSummaryIsNotAskedForWhenItShouldNotBe(t *testing.T) {
	cases := map[string]struct {
		reads int
		edit  func(*Config)
	}{
		"off, which is the zero value": {25, func(c *Config) { c.AutoSummarize = false }},
		"plenty of room":               {4, nil},
		// The prompt alone is most of the window. Shortening old results is
		// enough here and keeps the newest whole, so it is left to do that.
		"the prompt fills the window": {8, func(c *Config) { c.SystemPrompt = crampedPrompt }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reads := 0
			loop, p, _ := autoLoop(t, func(req llm.Request, n int) replay.Turn {
				if asksForSummary(req) {
					return say("SUMMARY")
				}
				if reads == tc.reads {
					return say("done")
				}
				reads++
				return read(n, reads)
			}, tc.edit)
			if _, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go")); err != nil {
				t.Fatal(err)
			}
			if n := p.summaryRequests(); n != 0 {
				t.Errorf("%d summary request(s), want none", n)
			}
		})
	}
}

// TestTheLastStepIsNeverASummary tries every ceiling around the point a summary
// falls due: a turn that ended on one would have paid for room it never used.
func TestTheLastStepIsNeverASummary(t *testing.T) {
	asked := 0
	for ceiling := 1; ceiling <= 24; ceiling++ {
		reads := 0
		loop, p, _ := autoLoop(t, func(req llm.Request, n int) replay.Turn {
			if asksForSummary(req) {
				return say("SUMMARY")
			}
			reads++
			return read(n, reads)
		}, func(c *Config) { c.MaxSteps = ceiling })
		out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go"))
		if err != nil {
			t.Fatal(err)
		}
		if !out.TruncatedBySteps || len(p.reqs) != ceiling {
			t.Errorf("ceiling %d: %d requests, truncated = %v", ceiling, len(p.reqs), out.TruncatedBySteps)
		}
		if asksForSummary(p.reqs[len(p.reqs)-1]) {
			t.Errorf("ceiling %d: the turn's last request asked for a summary", ceiling)
		}
		asked += p.summaryRequests()
	}
	if asked == 0 {
		t.Error("no ceiling was high enough for a summary, so this proves nothing")
	}
}

func TestCancellingDuringAnAutoSummaryEndsTheTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	loop, _, log := autoLoop(t, func(req llm.Request, n int) replay.Turn {
		if asksForSummary(req) {
			cancel()
			return replay.Turn{Err: "connection closed"}
		}
		reads++
		return read(n, reads)
	}, nil)
	out, err := loop.Run(ctx, textMessage(llm.RoleUser, "go"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancellation", err)
	}
	if out.AutoSummaryFailed != "" || eventCount(log, session.HistoryEvicted) != 0 {
		t.Errorf("a cancelled summary was reported as failed (%q) or recorded", out.AutoSummaryFailed)
	}
	if a, b := eventCount(log, session.StepStart), eventCount(log, session.StepEnd); a != b {
		t.Errorf("step/start=%d step/end=%d", a, b)
	}
}

func TestPromptQuoteIsBoundedAndNamesItsImages(t *testing.T) {
	quote := promptQuote(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.TextBlock{Text: "START\n" + strings.Repeat("a pasted line\n", 5000) + "END"},
		llm.ImageBlock{MediaType: "image/png", Data: []byte("x")},
	}})
	if len(quote) > maxQuotedPrompt+400 {
		t.Errorf("quote is %d bytes", len(quote))
	}
	for _, want := range []string{"START", "END", "line(s) of the request omitted", "1 image(s)"} {
		if !strings.Contains(quote, want) {
			t.Errorf("quote lacks %q", want)
		}
	}
}

// TestSignedReasoningSurvivesAnAutoSummaryMidRound runs the real Anthropic
// encoder through a tool turn that is summarized half way. The provider clears
// old tool results itself, so it is prose that fills this window.
func TestSignedReasoningSurvivesAnAutoSummaryMidRound(t *testing.T) {
	prose := strings.Repeat("The design has a reason behind it. ", 420)
	var mu sync.Mutex
	var raw [][]byte
	summaries, steps := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		mu.Lock()
		defer mu.Unlock()
		raw = append(raw, body)
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case strings.Contains(string(body), "about to be replaced by a summary"):
			summaries++
			_, _ = io.WriteString(w, wireStart+wireTextBlock(0, "SUMMARY")+wireFinish("end_turn"))
		case steps == 8:
			_, _ = io.WriteString(w, thinkingAnswer("sig-end"))
		default:
			steps++
			_, _ = io.WriteString(w, wireStart+
				wireThinkingBlock(0, "plan", fmt.Sprintf("sig-%d", steps))+
				wireTextBlock(1, prose)+
				wireToolCall(2, fmt.Sprintf("toolu_%d", steps), "echo", fmt.Sprintf(`"{\"v\":%d}"`, steps), true)+
				wireFinish("tool_use"))
		}
	}))
	t.Cleanup(srv.Close)

	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "echo", Description: "echo", InputSchema: []byte(`{"type":"object","properties":{"v":{"type":"integer"}}}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result { return tools.Result{Text: string(c.Arguments)} },
	}); err != nil {
		t.Fatal(err)
	}
	log := session.NewLog()
	provider := windowed{Provider: anthropic.New(srv.URL, adaptertest.Secret("sk-FIXTURE-not-a-real-key")), window: 24576}
	loop, err := NewLoop(Config{Provider: provider, Model: "claude-opus-5-6", SystemPrompt: "p", MaxSteps: 40, MaxTokens: 1024, AssertInvariant: true, AutoSummarize: true}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go"))
	if err != nil {
		t.Fatal(err)
	}
	if summaries == 0 || out.AutoSummaries != summaries || out.AutoSummaryFailed != "" {
		t.Fatalf("summaries = %d, outcome = %d %q", summaries, out.AutoSummaries, out.AutoSummaryFailed)
	}
	if n := destroyed(t, log); n != 0 {
		t.Errorf("%d destructive edit(s) before the summary", n)
	}
	// Between two summaries every request replays its reasoning behind the bytes
	// it was signed under, and nothing signed before a summary comes back.
	var stretch []wireRequest
	replayed := 0
	for _, body := range raw {
		stretch = append(stretch, decodeWire(t, body))
		if strings.Contains(string(body), "about to be replaced by a summary") {
			replayed += assertPrefixesPreserved(t, stretch)
			stretch = nil
			continue
		}
		if len(stretch) == 1 && len(raw) > 0 && len(signedBlocks(t, stretch[0])) != 0 {
			t.Error("reasoning signed before the summary was replayed after it")
		}
	}
	if replayed += assertPrefixesPreserved(t, stretch); replayed == 0 {
		t.Error("no reasoning was ever replayed, so no prefix was checked")
	}
	if eventCount(log, session.ProvenanceDropped) != 0 {
		t.Error("signed reasoning was stripped around the summary")
	}
}

// strictWindowProvider enforces prompt_tokens + effective_max_tokens <= window,
// expanding req.MaxTokens <= 0 to maxOut just as local.Adapter.Stream does.
type strictWindowProvider struct {
	*replay.Provider
	window                int
	maxOut                int
	summaryTokenScale     float64
	alwaysOverflowSummary bool
	answer                func(req llm.Request, n int) replay.Turn

	mu        sync.Mutex
	reqs      []llm.Request
	overflows int
}

func (p *strictWindowProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	n := len(p.reqs)
	p.mu.Unlock()

	promptTokens := countRequestTokensFor(req.System, req.Tools, req.Messages,
		CompactionTarget{Provider: p, Model: req.Model}, nil)
	if asksForSummary(req) && p.summaryTokenScale > 0 && p.summaryTokenScale != 1 {
		promptTokens = int(float64(promptTokens) * p.summaryTokenScale)
	}
	effectiveMax := req.MaxTokens
	if effectiveMax <= 0 {
		effectiveMax = p.maxOut
	}
	if (p.alwaysOverflowSummary && asksForSummary(req)) || promptTokens+effectiveMax > p.window {
		p.mu.Lock()
		p.overflows++
		p.mu.Unlock()
		return nil, &transport.Error{
			Status: http.StatusBadRequest,
			Body: fmt.Sprintf(
				"This model's maximum context length is %d tokens. However, you requested %d tokens (%d in the messages, %d in the completion).",
				p.window, promptTokens+effectiveMax, promptTokens, effectiveMax,
			),
		}
	}
	turn := p.answer(req, n)
	if turn.Usage.InputTokens == 0 {
		turn.Usage.InputTokens = promptTokens
	}
	return replay.New(replay.Fixture{Turns: []replay.Turn{turn}}).Stream(ctx, req)
}

func (p *strictWindowProvider) summaryRequests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, req := range p.reqs {
		if asksForSummary(req) {
			n++
		}
	}
	return n
}

func strictAutoLoop(t *testing.T, p *strictWindowProvider, edit func(*Config)) (*Loop, *session.Log) {
	t.Helper()
	p.Provider = replay.New(replay.Fixture{
		Capabilities: []llm.Capability{{
			Provider:          "replay",
			Model:             "m",
			ContextWindow:     p.window,
			MaxOutputTokens:   p.maxOut,
			SupportsTools:     true,
			SupportsStreaming: true,
		}},
	})
	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "read", Description: "read a file", InputSchema: []byte(`{"type":"object","properties":{"file":{"type":"integer"}}}`)},
		Handler: func(_ context.Context, c tools.Call) tools.Result {
			return tools.Result{Text: string(c.Arguments) + "\n" + strings.Repeat("some line of a source file\n", 180)}
		},
		ReadOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	log := session.NewLog()
	cfg := Config{Provider: p, Model: "m", SystemPrompt: crampedPrompt, MaxSteps: 60, MaxTokens: 0, AssertInvariant: true, AutoSummarize: true}
	if edit != nil {
		edit(&cfg)
	}
	loop, err := NewLoop(cfg, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	return loop, log
}

func TestCrampedWindowAutoSummaryRespectsStrictContextLimit(t *testing.T) {
	// For MaxTokens: 0 (with MaxOutputTokens: 8192), a ~4.5K system prompt fits
	// turn 0 (4.5K + 8192 < 16384) while a large reply pushes the summary
	// request past 8192 prompt tokens so MaxTokens=0 expanding to 8192 overflows
	// 16384.
	// For MaxTokens: 4096, crampedPrompt (~8.3K tokens) plus a ~3.9K reply sits
	// below the 12288 summary ceiling so l.summarizing does not evict, and
	// appending summaryInstruction (~230 tokens) pushes prompt_tokens past 12288
	// so flooring summaryMaxTokens at 4096 overflows 16384.
	cases := map[string]struct {
		prompt    string
		maxOut    int
		maxTokens int
		replyRep  int
	}{
		"MaxTokens 0": {
			prompt:    strings.Repeat("a rule to follow. ", 900),
			maxOut:    8192,
			maxTokens: 0,
			replyRep:  540,
		},
		"MaxTokens 4096": {
			prompt:    crampedPrompt,
			maxOut:    4096,
			maxTokens: 4096,
			replyRep:  540,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := &strictWindowProvider{
				window: 16384,
				maxOut: tc.maxOut,
				answer: func(req llm.Request, n int) replay.Turn {
					if asksForSummary(req) {
						return say("SUMMARY")
					}
					return say(fmt.Sprintf("answer %d ", n) + strings.Repeat("and the reasoning behind it. ", tc.replyRep))
				},
			}
			loop, log := strictAutoLoop(t, p, func(c *Config) {
				c.SystemPrompt = tc.prompt
				c.MaxTokens = tc.maxTokens
			})
			total := 0
			for i := range 6 {
				out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, fmt.Sprintf("question %d", i)))
				if err != nil {
					t.Fatalf("turn %d: %v", i, err)
				}
				if out.AutoSummaryFailed != "" {
					t.Fatalf("turn %d: AutoSummaryFailed = %q", i, out.AutoSummaryFailed)
				}
				total += out.AutoSummaries
			}
			if total == 0 {
				t.Fatal("AutoSummaries = 0, want > 0")
			}
			if p.overflows != 0 {
				t.Errorf("overflows = %d, want 0", p.overflows)
			}
			for _, e := range log.Events() {
				if e.Type == session.ContextOverflow || (e.Type == session.HistoryEvicted && !strings.Contains(string(e.Data), `"summary":true`)) {
					t.Errorf("unexpected eviction or overflow: %s %.120s", e.Type, e.Data)
				}
			}
			for _, req := range p.reqs {
				if asksForSummary(req) && req.MaxTokens <= 0 {
					t.Errorf("summary request sent MaxTokens = %d, want > 0", req.MaxTokens)
				}
			}
		})
	}
}

func TestAutoSummaryRetriesTokenizerUnderestimationOverflow(t *testing.T) {
	// With a ~6.3K system prompt, MaxTokens: 4096, and ~1.3K replies across
	// turns, the first summary request hits ~11.8K estimated prompt tokens and
	// ~2.5K clamped MaxTokens. A 1.25x server tokenizer underestimation pushes
	// prompt_tokens to ~14.8K so the first summary attempt hits HTTP 400, while
	// retrying with a shrunk MaxTokens fits without evicting history.
	p := &strictWindowProvider{
		window:            16384,
		maxOut:            4096,
		summaryTokenScale: 1.25,
		answer: func(req llm.Request, n int) replay.Turn {
			if asksForSummary(req) {
				return say("SUMMARY")
			}
			return say(fmt.Sprintf("answer %d ", n) + strings.Repeat("and the reasoning behind it. ", 180))
		},
	}
	loop, log := strictAutoLoop(t, p, func(c *Config) {
		c.SystemPrompt = strings.Repeat("a rule to follow. ", 1250)
		c.MaxTokens = 4096
	})
	total := 0
	for i := range 12 {
		out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, fmt.Sprintf("question %d", i)))
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		if out.AutoSummaryFailed != "" {
			t.Fatalf("turn %d: AutoSummaryFailed = %q", i, out.AutoSummaryFailed)
		}
		total += out.AutoSummaries
	}
	if total == 0 {
		t.Fatal("AutoSummaries = 0, want > 0")
	}
	if p.overflows == 0 {
		t.Fatal("overflows = 0, expected simulated tokenizer underestimation to trigger at least one HTTP 400 retry")
	}
	for _, e := range log.Events() {
		if e.Type == session.ContextOverflow || (e.Type == session.HistoryEvicted && !strings.Contains(string(e.Data), `"summary":true`)) {
			t.Errorf("unexpected non-summary eviction or overflow: %s %.120s", e.Type, e.Data)
		}
	}
}

func TestAutoSummaryOverflowRetriesAreBounded(t *testing.T) {
	reads := 0
	p := &strictWindowProvider{
		window:                16384,
		maxOut:                4096,
		alwaysOverflowSummary: true,
		answer: func(req llm.Request, n int) replay.Turn {
			if reads == 25 {
				return say("all done")
			}
			reads++
			return read(n, reads)
		},
	}
	loop, log := strictAutoLoop(t, p, func(c *Config) {
		c.SystemPrompt = "sys"
		c.MaxTokens = 1024
	})
	out, err := loop.Run(t.Context(), textMessage(llm.RoleUser, "go"))
	if err != nil {
		t.Fatalf("turn failed on repeated summary overflow: %v", err)
	}
	if out.Final.Text() != "all done" || out.AutoSummaries != 0 || out.AutoSummaryFailed == "" {
		t.Fatalf("final = %q, summaries = %d, failure = %q", out.Final.Text(), out.AutoSummaries, out.AutoSummaryFailed)
	}
	if got, want := p.summaryRequests(), 1+maxOverflowRetries; got != want {
		t.Errorf("summary requests = %d, want %d (1 initial + %d retries)", got, want, maxOverflowRetries)
	}
	if a, b := eventCount(log, session.StepStart), eventCount(log, session.StepEnd); a != b {
		t.Errorf("step/start=%d step/end=%d", a, b)
	}
}
