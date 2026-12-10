package serve

import (
	"strings"
	"testing"
)

func TestServerSecondaryPromptPathsUseAssemblerAndEnforceBudgets(t *testing.T) {
	t.Run("refine", func(t *testing.T) {
		a, reportA := assembleRefineSystemPrompt(refineSystemBudget)
		b, _ := assembleRefineSystemPrompt(refineSystemBudget)
		if a != b {
			t.Fatal("refine system prompt is not deterministic")
		}
		if len(reportA.Included) != 3 || reportA.Tokens <= 0 {
			t.Fatalf("unexpected refine report: %+v", reportA)
		}
		if len(reportA.Overrun) != 0 {
			t.Fatalf("refine prompt exceeded default budget: %+v", reportA.Overrun)
		}
		// A tiny budget records essential overruns in report.Overrun.
		_, tight := assembleRefineSystemPrompt(10)
		if len(tight.Overrun) == 0 {
			t.Fatal("expected budget overrun to be recorded under a 10-token budget")
		}
	})

	t.Run("enhancement", func(t *testing.T) {
		a, reportA := assembleEnhancementSystemPrompt(enhancementSystemBudget)
		b, _ := assembleEnhancementSystemPrompt(enhancementSystemBudget)
		if a != b {
			t.Fatal("enhancement system prompt is not deterministic")
		}
		if len(reportA.Included) != 3 || reportA.Tokens <= 0 {
			t.Fatalf("unexpected enhancement report: %+v", reportA)
		}
		if len(reportA.Overrun) != 0 {
			t.Fatalf("enhancement prompt exceeded default budget: %+v", reportA.Overrun)
		}
		_, tight := assembleEnhancementSystemPrompt(10)
		if len(tight.Overrun) == 0 {
			t.Fatal("expected budget overrun to be recorded under a 10-token budget")
		}
	})

	t.Run("managed", func(t *testing.T) {
		brief := "# Task brief v1\n\n## Agent guidance\nRead before you write.\n"
		a, reportA := assembleManagedTurn("claude", "edit", brief, 0, managedPrefaceBudget)
		b, _ := assembleManagedTurn("claude", "edit", brief, 0, managedPrefaceBudget)
		if a != b {
			t.Fatal("managed turn prompt is not deterministic")
		}
		if len(reportA.Included) != 5 || reportA.Tokens <= 0 {
			t.Fatalf("unexpected managed report: %+v", reportA)
		}
		if len(reportA.Overrun) != 0 {
			t.Fatalf("managed preface exceeded default budget: %+v", reportA.Overrun)
		}
		if !strings.HasSuffix(a, "\n\n"+brief) {
			t.Fatal("managed turn did not preserve brief verbatim")
		}
		_, tight := assembleManagedTurn("claude", "edit", brief, 0, 10)
		if len(tight.Overrun) == 0 {
			t.Fatal("expected budget overrun to be recorded under a 10-token budget")
		}
	})
}
