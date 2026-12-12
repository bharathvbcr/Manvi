package agents

import (
	"strings"
	"testing"
)

func TestBuiltInCriticAndResearchPromptsMatchCapabilities(t *testing.T) {
	reg := NewRegistry()

	critic, ok := reg.Get("critic")
	if !ok {
		t.Fatal("built-in critic role missing")
	}
	if critic.EnableWriteTools {
		t.Fatal("built-in critic must remain read-only")
	}
	criticLower := strings.ToLower(critic.SystemPrompt)
	if strings.Contains(criticLower, "disrupt existing logic with stress tests") {
		t.Errorf("read-only critic prompt still mandates mutating stress tests: %q", critic.SystemPrompt)
	}
	if !strings.Contains(criticLower, "read-only") || !strings.Contains(criticLower, "static inspection") {
		t.Errorf("critic prompt should focus on read-only static inspection: %q", critic.SystemPrompt)
	}
	if !strings.Contains(criticLower, "include_ignored") {
		t.Errorf("critic prompt lost devcouncil_grep include_ignored caveat: %q", critic.SystemPrompt)
	}

	research, ok := reg.Get("research")
	if !ok {
		t.Fatal("built-in research role missing")
	}
	if research.EnableWriteTools {
		t.Fatal("built-in research must remain read-only")
	}
	researchLower := strings.ToLower(research.SystemPrompt)
	for _, forbidden := range []string{"utilize the dev map", "verify online/official documentation"} {
		if strings.Contains(researchLower, forbidden) {
			t.Errorf("research prompt still unconditionally assumes %q: %q", forbidden, research.SystemPrompt)
		}
	}
	if !strings.Contains(researchLower, "include_ignored") {
		t.Errorf("research prompt lost devcouncil_grep include_ignored caveat: %q", research.SystemPrompt)
	}
}
