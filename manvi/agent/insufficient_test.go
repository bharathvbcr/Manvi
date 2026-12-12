package agent

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A history that exceeds the threshold with nothing eligible to shorten must
// still report Insufficient.
//
// The flag's whole purpose is that the request is about to overflow the
// server's window and the harness could not prevent it — "a harness that
// carried on silently would produce a truncation the operator could not
// explain". Non-tool prose and already-compacted tool results cannot be
// shortened by either pass.
func TestAnOverBudgetHistoryWithNothingEligibleIsStillInsufficient(t *testing.T) {
	budget := Budget{ContextWindow: 8192, ReservedOutput: 2048}

	t.Run("non-tool messages exceed threshold", func(t *testing.T) {
		huge := strings.Repeat("please review this very long user specification line.\n", 600)
		messages := []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: huge}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "looking"}}},
		}

		plan := PlanCompactionCalibrated(messages, "you are a coding assistant", nil, budget, nil, nil)
		if plan.Before <= budget.Threshold() {
			t.Fatalf("fixture is not over budget: before=%d threshold=%d",
				plan.Before, budget.Threshold())
		}
		if len(plan.Steps) != 0 {
			t.Fatalf("the fixture was expected to have nothing eligible, got %d steps", len(plan.Steps))
		}
		if !plan.Insufficient {
			t.Errorf("over budget (%d > %d) with nothing to shorten, but Insufficient is false — "+
				"the turn will be truncated by the server and nobody was told",
				plan.After, budget.Threshold())
		}
	})

	t.Run("all tool results already compacted", func(t *testing.T) {
		huge := strings.Repeat("src/pkg/file.go:1: a matching line of source code\n", 400)
		messages := []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "fix the build"}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c1", Name: "Grep", Arguments: []byte(`{}`)},
			}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{
				ToolCallID: "c1",
				Content:    []llm.ContentBlock{llm.TextBlock{Text: huge}},
			}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "looking"}}},
		}
		already := map[llm.CallID]struct{}{"c1": {}}

		plan := PlanCompactionCalibrated(messages, "you are a coding assistant", nil, budget, already, nil)
		if plan.Before <= budget.Threshold() {
			t.Fatalf("fixture is not over budget: before=%d threshold=%d",
				plan.Before, budget.Threshold())
		}
		if len(plan.Steps) != 0 {
			t.Fatalf("already-compacted tool result must not be compacted again, got %d steps", len(plan.Steps))
		}
		if !plan.Insufficient {
			t.Errorf("over budget (%d > %d) with all tool results already compacted, but Insufficient is false",
				plan.After, budget.Threshold())
		}
	})
}

// An oversized uncompacted tool result inside ProtectedTail is shortened by
// Pass 2 when Pass 1 cannot bring history under Budget.Threshold().
func TestOversizedRecentToolResultInsideProtectedTailIsCompactedByPass2(t *testing.T) {
	huge := strings.Repeat("src/pkg/file.go:1: a matching line of source code\n", 600)

	// Four messages: fewer than ProtectedTail, so Pass 1 finds zero eligible
	// candidates and Pass 2 must step in.
	messages := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "fix the build"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "c1", Name: "Grep", Arguments: []byte(`{}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{
			ToolCallID: "c1",
			Content:    []llm.ContentBlock{llm.TextBlock{Text: huge}},
		}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "looking"}}},
	}

	budget := Budget{ContextWindow: 8192, ReservedOutput: 2048}
	plan := PlanCompactionCalibrated(messages, "you are a coding assistant", nil, budget, nil, nil)

	if plan.Before <= budget.Threshold() {
		t.Fatalf("fixture is not over budget: before=%d threshold=%d",
			plan.Before, budget.Threshold())
	}
	if len(plan.Steps) != 1 || plan.Steps[0].ToolCallID != "c1" || plan.Steps[0].Occurrence != 1 {
		t.Fatalf("expected Pass 2 to compact c1#1, got %+v", plan.Steps)
	}
	if plan.After > budget.Threshold() {
		t.Fatalf("Pass 2 left history over threshold: after=%d threshold=%d",
			plan.After, budget.Threshold())
	}
	if plan.Insufficient {
		t.Fatalf("expected Insufficient=false after Pass 2 fit under threshold (after=%d threshold=%d)",
			plan.After, budget.Threshold())
	}
}

// And the ordinary case must not regress: under budget is not insufficient.
func TestAnUnderBudgetHistoryIsNotInsufficient(t *testing.T) {
	messages := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
	}
	plan := PlanCompactionCalibrated(messages, "sys", nil, Budget{ContextWindow: 8192}, nil, nil)
	if plan.Insufficient {
		t.Error("a small history was reported insufficient")
	}
}
