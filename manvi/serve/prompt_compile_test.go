package serve

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/prompt"
)

func TestServePromptsCompileThroughSharedRegistry(t *testing.T) {
	t.Run("refine", func(t *testing.T) {
		text, report := compileRefineSystem("anthropic", 0)
		if text == "" || report.Tokens == 0 || len(report.Included) != 4 {
			t.Fatalf("unexpected refine report: tokens=%d included=%+v", report.Tokens, report.Included)
		}
		if again, _ := compileRefineSystem("anthropic", 0); again != text {
			t.Fatal("refine compilation is not deterministic")
		}
	})

	t.Run("enhancement", func(t *testing.T) {
		text, report := compileEnhancementSystem("local", 0)
		if text == "" || report.Tokens == 0 || len(report.Included) != 4 {
			t.Fatalf("unexpected enhancement report: tokens=%d included=%+v", report.Tokens, report.Included)
		}
		if again, _ := compileEnhancementSystem("local", 0); again != text {
			t.Fatal("enhancement compilation is not deterministic")
		}
	})

	t.Run("managed_inspect_omits_write_scope", func(t *testing.T) {
		brief := "# Task brief v1\n\n## Title\nCheck something\n"
		text, report := compileManagedTurn("claude", "inspect", brief, 0)
		if !strings.HasSuffix(text, "\n\n"+brief) {
			t.Fatalf("brief was not preserved verbatim at end of managed turn")
		}
		if strings.Contains(text, "waylode_complete_task") {
			t.Fatalf("inspect mode emitted write completion directive: %q", text)
		}
		omitted := map[string]prompt.Omitted{}
		for _, o := range report.Omitted {
			omitted[o.Name] = o
		}
		if o, ok := omitted["managed-execute-scope"]; !ok || !strings.Contains(o.Reason, "write permission") {
			t.Fatalf("expected managed-execute-scope omitted for write permission, got %+v", report.Omitted)
		}
		if _, ok := omitted["managed-agy-settings"]; !ok {
			t.Fatalf("expected managed-agy-settings omitted for claude provider, got %+v", report.Omitted)
		}
	})
}
