package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// A 256 KiB tool result on a 32,768-token window must be capped at PostExecute
// before entering the session log so step 2 stays under Budget.Threshold() and
// produces zero ContextOverflow events even though ProtectedTail shields recent
// messages.
func TestLoopCapsOversizedToolResultOn32KWindowWithoutOverflow(t *testing.T) {
	cap32k := llm.Capability{
		Provider: "replay", Model: "local-32k",
		ContextWindow: 32768, MaxOutputTokens: 8192,
		SupportsTools: true, SupportsStreaming: true,
	}
	h := buildOn(t, cap32k, []replay.Turn{
		toolTurn("c1", "big_tool", `{}`),
		textTurn("done"),
	}, func(c *Config) {
		c.Model = "local-32k"
		c.MaxTokens = 8192
	})

	// Build a ~256 KiB multi-line tool result with distinct head and tail lines.
	var sb strings.Builder
	sb.WriteString("HEAD_LINE_FIRST\n")
	for i := 1; i < 4000; i++ {
		fmt.Fprintf(&sb, "line %04d: %s\n", i, strings.Repeat("x", 54))
	}
	sb.WriteString("TAIL_LINE_LAST\n")
	if sb.Len() < 256<<10 {
		t.Fatalf("fixture too small: %d bytes", sb.Len())
	}

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "big_tool",
			Description: "returns 256 KiB of output",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: sb.String()}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("inspect the big output"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.ContextOverflowed {
		t.Errorf("Outcome.ContextOverflowed = true, want false")
	}
	if n := overflowEvents(h.log); n != 0 {
		t.Errorf("recorded %d session.ContextOverflow event(s), want 0", n)
	}

	reqs := h.provider.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 provider requests, got %d", len(reqs))
	}
	step2 := reqs[1]
	tokens := CountRequestTokens(step2.System, step2.Tools, step2.Messages)
	threshold := h.loop.Budget().Threshold()
	if tokens > threshold {
		t.Errorf("step 2 request tokens = %d, exceeds Budget.Threshold() = %d", tokens, threshold)
	}

	got := toolResults(t, h)["c1"]
	if len(got) > h.loop.toolResultCapBytes() {
		t.Errorf("logged tool result len = %d, exceeds toolResultCapBytes = %d", len(got), h.loop.toolResultCapBytes())
	}
	if !strings.Contains(got, "HEAD_LINE_FIRST") || !strings.Contains(got, "TAIL_LINE_LAST") {
		t.Error("truncated tool result did not preserve head and tail lines")
	}
	if !strings.Contains(got, "output truncated") {
		t.Error("truncated tool result missing omission notice")
	}
}

// serverSideReplay wraps a replay.Provider so it identifies as Anthropic
// (enabling ServerSideClearing) while still serving scripted replay turns.
type serverSideReplay struct {
	*replay.Provider
	window int
}

func (s serverSideReplay) Name() string {
	return anthropic.New("http://unused", adaptertest.Secret("k")).Name()
}

func (s serverSideReplay) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider: s.Name(), Model: model,
		ContextWindow: s.window, MaxOutputTokens: 4096,
		SupportsTools: true, SupportsStreaming: true,
	}, true
}

// Anthropic turns with ServerSideClearing enabled must cap a 256 KiB tool
// result at PostExecute before it enters history so reportServerSideOverflow
// does not fire on step 2.
func TestServerSideClearingTurnCapsOversizedToolResultWithoutOverflow(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "big_read",
			Description: "returns 256 KiB",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: bigOutput(4200, "srv")}
		},
	}); err != nil {
		t.Fatal(err)
	}

	rp := replay.New(replay.Fixture{
		Provider: "anthropic",
		Turns: []replay.Turn{
			toolTurn("toolu_1", "big_read", `{}`),
			textTurn("done"),
		},
	})
	provider := serverSideReplay{Provider: rp, window: 32768}

	loop, err := NewLoop(Config{
		Provider: provider, Model: "claude-opus-5-5",
		SystemPrompt: "you are a builder", MaxSteps: 4, MaxTokens: 4096,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !ServerSideClearing(loop.cfg.Provider, loop.schemas()) {
		t.Fatal("fixture did not enable ServerSideClearing")
	}

	out, err := loop.Run(context.Background(), userMsg("read the file"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.ContextOverflowed {
		t.Error("Outcome.ContextOverflowed = true on ServerSideClearing turn, want false")
	}
	if n := overflowEvents(log); n != 0 {
		t.Errorf("recorded %d ContextOverflow event(s), want 0", n)
	}
	reqs := rp.Requests()
	if len(reqs) < 2 {
		t.Fatalf("expected at least 2 requests, got %d", len(reqs))
	}
	if got := CountRequestTokens(reqs[1].System, reqs[1].Tools, reqs[1].Messages); got > loop.Budget().Threshold() {
		t.Errorf("step 2 tokens = %d, exceeds threshold %d", got, loop.Budget().Threshold())
	}
}

// On a 32K window, devcouncil_batch must bound its combined output to
// toolResultCapBytes() rather than allowing a full 128 KiB batch result.
func TestBatchRespectsTurnBudgetCapOn32KWindow(t *testing.T) {
	cap32k := llm.Capability{
		Provider: "replay", Model: "local-32k",
		ContextWindow: 32768, MaxOutputTokens: 8192,
		SupportsTools: true, SupportsStreaming: true,
	}
	h := buildOn(t, cap32k, []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{"calls":[{"tool":"chunk","args":{"n":1},"max_lines":2000},{"tool":"chunk","args":{"n":2},"max_lines":2000},{"tool":"chunk","args":{"n":3},"max_lines":2000}]}`),
		textTurn("done"),
	}, func(c *Config) {
		c.Model = "local-32k"
		c.MaxTokens = 8192
	})
	withBatch(t, h)
	registerBatchable(t, h, "chunk", func(context.Context, tools.Call) tools.Result {
		return tools.Result{Text: strings.Repeat(strings.Repeat("y", 99)+"\n", 300)} // ~30 KiB each
	})

	out, err := h.loop.Run(context.Background(), userMsg("batch read"))
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if out.ContextOverflowed || overflowEvents(h.log) != 0 {
		t.Errorf("batch on 32K window overflowed: flag=%v events=%d", out.ContextOverflowed, overflowEvents(h.log))
	}
	got := toolResults(t, h)["b1"]
	capBytes := h.loop.toolResultCapBytes()
	// Allow small overhead for batch section headers and clip notices.
	if len(got) > capBytes+2048 {
		t.Errorf("batch output len = %d, exceeds budget cap %d (+header allowance)", len(got), capBytes)
	}
}

func TestToolResultCapBytesScalesWithWindowAndCalibration(t *testing.T) {
	makeLoop := func(window, maxTokens int) *Loop {
		h := buildOn(t, llm.Capability{
			Provider: "replay", Model: "m",
			ContextWindow: window, MaxOutputTokens: maxTokens,
			SupportsTools: true, SupportsStreaming: true,
		}, nil, func(c *Config) {
			c.Model = "m"
			c.MaxTokens = maxTokens
		})
		return h.loop
	}

	cap32k := makeLoop(32768, 8192).toolResultCapBytes()
	if cap32k < minToolResultCapBytes || cap32k > baseToolResultCapCeiling {
		t.Errorf("32K cap = %d, want in [%d, %d]", cap32k, minToolResultCapBytes, baseToolResultCapCeiling)
	}

	cap200k := makeLoop(200000, 8192).toolResultCapBytes()
	if cap200k <= cap32k || cap200k > maxToolResultCapBytes {
		t.Errorf("200K cap = %d, want > %d and <= %d", cap200k, cap32k, maxToolResultCapBytes)
	}

	// Higher calibrator ratio (server counts more tokens than estimated) shrinks the byte cap.
	l := makeLoop(32768, 8192)
	before := l.toolResultCapBytes()
	l.calib.Observe(1000, 2000) // ratio = 2.0
	after := l.toolResultCapBytes()
	if after >= before {
		t.Errorf("cap did not shrink when calibrator ratio rose to 2.0: before=%d after=%d", before, after)
	}

	// Small local windows scale down strictly below 16K so tool results stay
	// within the scaled prompt budget.
	cap2k := makeLoop(2048, 1024).toolResultCapBytes()
	cap4k := makeLoop(4096, 2048).toolResultCapBytes()
	cap8k := makeLoop(8192, 4096).toolResultCapBytes()
	cap16k := makeLoop(16384, 8192).toolResultCapBytes()
	if !(cap2k < cap4k && cap4k < cap8k && cap8k < cap16k) {
		t.Errorf("small-window caps did not scale monotonically: 2k=%d 4k=%d 8k=%d 16k=%d",
			cap2k, cap4k, cap8k, cap16k)
	}
}

func TestLoopCapsOversizedToolResultOnSmallWindowsWithoutExceedingBudget(t *testing.T) {
	for _, window := range []int{2048, 4096, 8192} {
		t.Run(fmt.Sprintf("window_%d", window), func(t *testing.T) {
			capSmall := llm.Capability{
				Provider: "replay", Model: "local-small",
				ContextWindow: window, MaxOutputTokens: window / 2,
				SupportsTools: true, SupportsStreaming: true,
			}
			h := buildOn(t, capSmall, []replay.Turn{
				toolTurn("c1", "big_tool", `{}`),
				textTurn("done"),
			}, func(c *Config) {
				c.Model = "local-small"
				c.MaxTokens = window / 2
			})

			if err := h.tools.Register(tools.Tool{
				Schema: llm.ToolSchema{
					Name:        "big_tool",
					Description: "returns oversized output",
					InputSchema: json.RawMessage(`{"type":"object"}`),
				},
				Handler: func(context.Context, tools.Call) tools.Result {
					return tools.Result{Text: bigOutput(2000, "smallwin")}
				},
			}); err != nil {
				t.Fatal(err)
			}

			out, err := h.loop.Run(context.Background(), userMsg("run big tool"))
			if err != nil {
				t.Fatalf("loop.Run: %v", err)
			}
			if out.ContextOverflowed || overflowEvents(h.log) != 0 {
				t.Errorf("window=%d overflowed: flag=%v events=%d", window, out.ContextOverflowed, overflowEvents(h.log))
			}
			reqs := h.provider.Requests()
			if len(reqs) < 2 {
				t.Fatalf("expected at least 2 requests, got %d", len(reqs))
			}
			step2Tokens := CountRequestTokens(reqs[1].System, reqs[1].Tools, reqs[1].Messages)
			threshold := h.loop.Budget().Threshold()
			if step2Tokens > threshold {
				t.Errorf("window=%d step 2 tokens = %d, exceeds threshold %d", window, step2Tokens, threshold)
			}
		})
	}
}
