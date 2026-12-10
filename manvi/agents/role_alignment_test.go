package agents

import (
	"strings"
	"testing"
)

func TestBuiltInRolePromptsAlignWithPermissions(t *testing.T) {
	reg := NewRegistry()

	critic, ok := reg.Get("critic")
	if !ok {
		t.Fatal("missing built-in critic role")
	}
	if critic.EnableWriteTools {
		t.Fatal("critic role must remain read-only")
	}
	criticLower := strings.ToLower(critic.SystemPrompt)
	for _, forbidden := range []string{"disrupt existing logic with stress tests", "stress tests"} {
		if strings.Contains(criticLower, forbidden) {
			t.Errorf("read-only critic role contains write-dependent directive %q: %s", forbidden, critic.SystemPrompt)
		}
	}
	if !strings.Contains(criticLower, "static adversarial review") {
		t.Errorf("critic role should instruct static adversarial review: %s", critic.SystemPrompt)
	}

	research, ok := reg.Get("research")
	if !ok {
		t.Fatal("missing built-in research role")
	}
	if research.EnableWriteTools {
		t.Fatal("research role must remain read-only")
	}
	researchLower := strings.ToLower(research.SystemPrompt + " " + research.Description)
	for _, forbidden := range []string{"utilize the dev map", "dev map", "online/official documentation"} {
		if strings.Contains(researchLower, forbidden) {
			t.Errorf("research role contains unconditional capability assumption %q", forbidden)
		}
	}
}
