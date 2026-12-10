package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Pass 1 must run first and leave ProtectedTail completely untouched whenever
// compacting older messages is sufficient to bring history under
// Budget.Threshold().
func TestPass1LeavesProtectedTailUntouchedWhenSufficient(t *testing.T) {
	msgs := history(24, 60)
	budget := Budget{ContextWindow: 16384, ReservedOutput: 2048, Overhead: 512}

	plan := PlanCompactionCalibrated(msgs, "sys", nil, budget, nil, nil)
	if plan.Before <= budget.Threshold() {
		t.Fatalf("setup: before=%d <= threshold=%d", plan.Before, budget.Threshold())
	}
	if plan.Empty() {
		t.Fatal("expected Pass 1 to compact older messages")
	}
	if plan.Insufficient {
		t.Fatalf("expected Pass 1 to be sufficient, after=%d threshold=%d", plan.After, budget.Threshold())
	}
	if plan.After > budget.Threshold() {
		t.Fatalf("after=%d exceeds threshold=%d", plan.After, budget.Threshold())
	}

	protectedFrom := len(msgs) - ProtectedTail
	protected := map[llm.CallID]bool{}
	for i := protectedFrom; i < len(msgs); i++ {
		for _, b := range msgs[i].Content {
			if tr, ok := b.(llm.ToolResultBlock); ok {
				protected[tr.ToolCallID] = true
			}
		}
	}
	for _, step := range plan.Steps {
		if protected[step.ToolCallID] {
			t.Fatalf("Pass 2 compacted %s inside ProtectedTail even though Pass 1 was sufficient", step.ToolCallID)
		}
	}
}

// Pass 2 must pick the widest floor in tailCompactFloors that fits under
// Budget.Threshold(), preserving far more recent context than compactFloorTight
// when the window has room.
func TestPass2PicksWidestTailFloorThatFits(t *testing.T) {
	huge := bigOutput(4000, "tail") // ~250 KiB
	messages := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect the log"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c1", Name: "Read", Arguments: []byte(`{}`)},
		}},
		toolResultMsg("c1", huge),
	}

	// 32K window: plenty of room for the widest tail floor (16000 chars).
	wideBudget := Budget{ContextWindow: 32768, ReservedOutput: 8192, Overhead: 2048}
	widePlan := PlanCompactionCalibrated(messages, "you are a coding assistant", nil, wideBudget, nil, nil)
	if len(widePlan.Steps) != 1 {
		t.Fatalf("wide plan steps = %d, want 1", len(widePlan.Steps))
	}
	if widePlan.Insufficient || widePlan.After > wideBudget.Threshold() {
		t.Fatalf("wide plan failed to fit: after=%d threshold=%d insufficient=%v",
			widePlan.After, wideBudget.Threshold(), widePlan.Insufficient)
	}
	wantWide := CompactToolResultText(huge, tailCompactFloors[0])
	if widePlan.Steps[0].Text != wantWide {
		t.Fatalf("wide plan did not pick widest tail floor (%d): got %d bytes, want %d bytes",
			tailCompactFloors[0], len(widePlan.Steps[0].Text), len(wantWide))
	}
	if len(widePlan.Steps[0].Text) <= compactFloorTight {
		t.Fatalf("wide plan kept only %d bytes, expected more than compactFloorTight (%d)",
			len(widePlan.Steps[0].Text), compactFloorTight)
	}

	// Tighter budget where 16000 chars cannot fit because system prompt consumes
	// most of the threshold, forcing Pass 2 to step down to a narrower floor
	// that still exceeds compactFloorTight.
	tightBudget := Budget{ContextWindow: 8192, ReservedOutput: 2048, Overhead: 0} // threshold = 6144
	// Fill ~3500 tokens with system prompt, leaving ~2600 tokens (~10k chars):
	// 16000 chars (~4000 tokens) will not fit, while 8000 chars (~2000 tokens) will.
	sys := strings.Repeat("system prompt instruction text. ", 520)
	tightPlan := PlanCompactionCalibrated(messages, sys, nil, tightBudget, nil, nil)
	if len(tightPlan.Steps) != 1 {
		t.Fatalf("tight plan steps = %d, want 1", len(tightPlan.Steps))
	}
	if tightPlan.Insufficient || tightPlan.After > tightBudget.Threshold() {
		t.Fatalf("tight plan failed to fit: after=%d threshold=%d insufficient=%v",
			tightPlan.After, tightBudget.Threshold(), tightPlan.Insufficient)
	}
	if tightPlan.Steps[0].Text == wantWide {
		t.Fatalf("tight plan unexpectedly kept widest floor %d when it should have stepped down", tailCompactFloors[0])
	}
	if len(tightPlan.Steps[0].Text) <= compactFloorTight {
		t.Fatalf("tight plan crushed result to %d bytes, expected a wider intermediate tail floor",
			len(tightPlan.Steps[0].Text))
	}
}

// recordingProvider wraps replay.Provider to record every Request handed to
// Stream so tests can verify the exact prompt size that crossed the wire.
type recordingProvider struct {
	*replay.Provider
	requests []llm.Request
}

func (p *recordingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	return p.Provider.Stream(ctx, req)
}

// End-to-end test: a step-1 tool result on a 32,768-token window that is over
// the budget on its own triggers Pass 2 compaction on step 2, records
// ToolResultCompacted, records zero ContextOverflow events, keeps
// Outcome.ContextOverflowed false, sends a prompt under Budget.Threshold() to
// Provider.Stream, and preserves the raw output in session.ToolResult on disk.
//
// The PostExecute output cap (toolResultCapBytes) bounds a result in bytes at
// an assumed few bytes per token, so a plain 256 KiB read is cut down before it
// is logged and never reaches the planner. The result here is as large as the
// cap lets through, made of text dense enough in tokens (one per byte) that it
// still breaches the protected tail: the case the cap cannot cover and Pass 2
// exists for.
func TestLoopRunCompactsOversizedStep1ToolResultOn32KWindow(t *testing.T) {
	c := caps("local-32k")
	c.ContextWindow = 32768
	c.MaxOutputTokens = 8192

	step1Turn := toolTurn("c1", "big_read", `{}`)
	// Omit synthetic Usage so the calibrator stays at 1.0 rather than scaling
	// estimates down against a tiny mock InputTokens count.
	step1Turn.Usage = llm.Usage{}
	step2Turn := textTurn("done")
	step2Turn.Usage = llm.Usage{}

	rec := &recordingProvider{
		Provider: replay.New(replay.Fixture{
			Provider:     "replay",
			Capabilities: []llm.Capability{c},
			Turns:        []replay.Turn{step1Turn, step2Turn},
		}),
	}

	h := buildOn(t, c, nil, func(cfg *Config) {
		cfg.Provider = rec
		cfg.Model = "local-32k"
		cfg.MaxTokens = 8192
		cfg.SystemPrompt = "you are a coding assistant"
	})
	// One token per byte: single characters separated by commas, 64 bytes a
	// line, as many lines as fit under the output cap.
	denseLine := strings.Repeat("0,", 31) + "0\n"
	raw := strings.Repeat(denseLine, h.loop.toolResultCapBytes()/len(denseLine))
	if est, threshold := prompt.EstimateTokens(raw), h.loop.Budget().Threshold(); est <= threshold {
		t.Fatalf("setup: result estimates %d tokens, want over Budget.Threshold() = %d", est, threshold)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "big_read", Description: "returns a token-dense result", InputSchema: []byte(`{"type":"object"}`)},
		ReadOnly: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: raw}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("read the huge file"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.ContextOverflowed {
		t.Fatalf("Outcome.ContextOverflowed = true, want false")
	}
	if got := countEvents(h, session.ToolResultCompacted); got < 1 {
		t.Fatalf("ToolResultCompacted events = %d, want >= 1", got)
	}
	if got := countEvents(h, session.ContextOverflow); got != 0 {
		t.Fatalf("ContextOverflow events = %d, want 0", got)
	}
	if len(rec.requests) != 2 {
		t.Fatalf("recorded %d requests, want 2", len(rec.requests))
	}
	step2Req := rec.requests[1]
	step2Tokens := CountRequestTokens(step2Req.System, step2Req.Tools, step2Req.Messages)
	threshold := h.loop.Budget().Threshold()
	if step2Tokens > threshold {
		t.Fatalf("step 2 request tokens = %d > Budget.Threshold() = %d", step2Tokens, threshold)
	}
	if !logContainsText(h.log, raw) {
		t.Fatal("raw tool output was not preserved in session.ToolResult on disk")
	}
}
