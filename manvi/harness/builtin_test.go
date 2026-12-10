package harness

import (
	"strings"
	"testing"
)

func TestBuiltinSpecsAreRegisteredAndValid(t *testing.T) {
	envs := []Env{
		{Provider: "anthropic", Reserved: []string{"identity", "operating-contract", "posture", "tasks", "policy"}},
		{Provider: "local", Reserved: []string{"identity", "operating-contract", "environment", "posture", "tasks", "policy", "tool-contract", "tool-discovery", "working-method"}, BudgetTokens: 4096},
	}
	for _, want := range []string{BuiltinStructuredWorkflowSpec, BuiltinAutonomousWorkflowSpec} {
		spec, origin, err := Resolve(want, DefaultCatalogue)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", want, err)
		}
		if origin != "catalogue" {
			t.Errorf("Resolve(%q) origin = %q, want catalogue", want, origin)
		}
		for _, env := range envs {
			if problems := spec.Validate(env); len(problems) > 0 {
				t.Errorf("%s failed validation for %s: %v", want, env.Provider, problems.Err())
			}
		}
		for _, sec := range spec.Sections {
			if sec.Order < MinSectionOrder {
				t.Errorf("%s section %q has order %d < %d", want, sec.Name, sec.Order, MinSectionOrder)
			}
			lower := strings.ToLower(sec.Text)
			for _, forbidden := range []string{".devcouncil/artifacts/", "collaborative applications", "collaborative ui"} {
				if strings.Contains(lower, forbidden) {
					t.Errorf("%s section %q contains hardcoded capability assumption %q", want, sec.Name, forbidden)
				}
			}
		}
	}
}
