package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A budget is three numbers a caller supplies, and two of the three can be
// hostile: the serve plane takes them off the wire, and a provider's declared
// context window is a value from a response body. The arithmetic over them has
// to hold for every input, not for the ones anybody thought to try.
//
// It did not. Target multiplied the threshold by seven before dividing, so a
// threshold near the top of the range wrapped — and a *negative* target is a
// compaction goal the planner reads as already met, which is the failure mode
// where the harness stops compacting exactly when it most needs to.
func TestBudgetArithmeticHoldsForEveryInput(t *testing.T) {
	extremes := []int{
		math.MinInt, math.MinInt + 1, math.MinInt / 2,
		-1 << 40, -1000000, -4096, -1, 0, 1, 255, 256, 257, 2048, 4095, 4096, 4097, 8192, 12288, 12289,
		1 << 20, 1 << 30, 1 << 40, 1 << 60,
		math.MaxInt / 2, math.MaxInt - 4096, math.MaxInt,
	}
	for _, window := range extremes {
		for _, reserved := range extremes {
			for _, overhead := range []int{0, -1, 1 << 20, math.MaxInt, math.MinInt} {
				b := Budget{ContextWindow: window, ReservedOutput: reserved, Overhead: overhead}

				threshold := b.Threshold()
				wantFloor := int(thresholdFloor(window))
				if threshold < wantFloor {
					t.Fatalf("Threshold() = %d for %+v; below floor %d", threshold, b, wantFloor)
				}
				if threshold > maxThreshold {
					t.Fatalf("Threshold() = %d for %+v; the ceiling must hold", threshold, b)
				}
				if window >= minSmallThreshold && threshold > window {
					t.Fatalf("Threshold() = %d exceeds ContextWindow = %d for %+v", threshold, window, b)
				}

				target := b.Target()
				if target <= 0 {
					t.Fatalf("Target() = %d for %+v; a non-positive target reads as already met, "+
						"so compaction would stop exactly when it is needed", target, b)
				}
				if target > threshold {
					t.Fatalf("Target() = %d exceeds Threshold() = %d for %+v", target, threshold, b)
				}
				// The ratio is the point of the value; a wrap that happened to
				// stay positive would still be wrong.
				want := threshold * CompactionHeadroomNum / CompactionHeadroomDen
				if target != want {
					t.Fatalf("Target() = %d for %+v, want %d — the headroom ratio did not survive",
						target, b, want)
				}
			}
		}
	}
}

// The ordinary case is unchanged: a real budget still produces the same numbers
// it always did, including exact preservation for all windows above 12288 tokens.
func TestOrdinaryBudgetsAreUnaffected(t *testing.T) {
	for _, tc := range []struct {
		b                 Budget
		threshold, target int
	}{
		{Budget{ContextWindow: 200000, ReservedOutput: 8192, Overhead: 2000}, 189808, 132865},
		{Budget{ContextWindow: 32768, ReservedOutput: 8192, Overhead: 2048}, 22528, 15769},
		{Budget{ContextWindow: 16384, ReservedOutput: 4096, Overhead: 2048}, 10240, 7168},
		{Budget{ContextWindow: 12289, ReservedOutput: 10000, Overhead: 2048}, 4096, 2867},
		{Budget{ContextWindow: 8192, ReservedOutput: 1024, Overhead: 256}, 6912, 4838},
		{Budget{ContextWindow: 4096, ReservedOutput: 0, Overhead: 0}, 4096, 2867},
	} {
		if got := tc.b.Threshold(); got != tc.threshold {
			t.Errorf("Threshold() = %d for %+v, want %d", got, tc.b, tc.threshold)
		}
		if got := tc.b.Target(); got != tc.target {
			t.Errorf("Target() = %d for %+v, want %d", got, tc.b, tc.target)
		}
	}
}

func TestLoopBudgetForSmallWindows(t *testing.T) {
	cases := []struct {
		window       int
		maxTokens    int
		wantReserved int
		wantOverhead int
		wantThresh   int
	}{
		{window: 2048, maxTokens: 16384, wantReserved: 1024, wantOverhead: 256, wantThresh: 768},
		{window: 4096, maxTokens: 16384, wantReserved: 2048, wantOverhead: 512, wantThresh: 1536},
		{window: 8192, maxTokens: 16384, wantReserved: 4096, wantOverhead: 1024, wantThresh: 3072},
		{window: 16384, maxTokens: 8192, wantReserved: 8192, wantOverhead: 2048, wantThresh: 6144},
		{window: 32768, maxTokens: 8192, wantReserved: 8192, wantOverhead: 2048, wantThresh: 22528},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("window_%d", tc.window), func(t *testing.T) {
			h := buildOn(t, llm.Capability{
				Provider: "replay", Model: "local-small",
				ContextWindow: tc.window, MaxOutputTokens: tc.window / 2,
				SupportsTools: true, SupportsStreaming: true,
			}, nil, func(c *Config) {
				c.Model = "local-small"
				c.MaxTokens = tc.maxTokens
			})
			b := h.loop.budgetFor(context.Background())
			if b.ContextWindow != tc.window {
				t.Errorf("ContextWindow = %d, want %d", b.ContextWindow, tc.window)
			}
			if b.ReservedOutput != tc.wantReserved {
				t.Errorf("ReservedOutput = %d, want %d", b.ReservedOutput, tc.wantReserved)
			}
			if b.Overhead != tc.wantOverhead {
				t.Errorf("Overhead = %d, want %d", b.Overhead, tc.wantOverhead)
			}
			got := b.Threshold()
			if got != tc.wantThresh {
				t.Errorf("Threshold() = %d, want %d", got, tc.wantThresh)
			}
			if got <= 0 || got >= b.ContextWindow-b.ReservedOutput {
				t.Errorf("Threshold() = %d must be in (0, %d)", got, b.ContextWindow-b.ReservedOutput)
			}
			if target := b.Target(); target <= 0 || target >= got {
				t.Errorf("Target() = %d must be in (0, %d)", target, got)
			}
		})
	}
}

func TestPlanCompactionForProactivelyCompactsSmallWindows(t *testing.T) {
	for _, tc := range []struct {
		window int
		lines  int
	}{
		{window: 4096, lines: 35},
		{window: 8192, lines: 60},
	} {
		t.Run(fmt.Sprintf("window_%d", tc.window), func(t *testing.T) {
			h := buildOn(t, llm.Capability{
				Provider: "replay", Model: "local-small",
				ContextWindow: tc.window, MaxOutputTokens: tc.window / 2,
				SupportsTools: true, SupportsStreaming: true,
			}, nil, func(c *Config) {
				c.Model = "local-small"
				c.MaxTokens = tc.window / 2
			})
			budget := h.loop.budgetFor(context.Background())

			var msgs []llm.Message
			msgs = append(msgs, userMsg("inspect workspace"))
			for i := 0; i < 6; i++ {
				id := llm.CallID(fmt.Sprintf("call-%d", i))
				msgs = append(msgs, llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: id, Name: "Read", Arguments: json.RawMessage(`{}`)},
					},
				})
				msgs = append(msgs, toolResultMsg(id, bigOutput(tc.lines, fmt.Sprintf("r%d", i))))
			}

			plan := PlanCompactionFor(msgs, "sys", nil, budget, nil, nil, CompactionTarget{})
			if plan.Before <= budget.Threshold() {
				t.Fatalf("fixture tokens = %d did not exceed threshold %d", plan.Before, budget.Threshold())
			}
			if plan.Before >= tc.window {
				t.Fatalf("fixture tokens = %d should be below server limit %d to test proactive compaction", plan.Before, tc.window)
			}
			if plan.Empty() {
				t.Fatalf("expected proactive compaction steps on %d-token window (before=%d threshold=%d)", tc.window, plan.Before, budget.Threshold())
			}
			if plan.After >= plan.Before {
				t.Errorf("compaction did not reduce tokens: before=%d after=%d", plan.Before, plan.After)
			}
			if plan.After > budget.Threshold() {
				t.Errorf("compacted tokens = %d still exceeds threshold %d", plan.After, budget.Threshold())
			}
		})
	}
}
