package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestOptionalBehavioralSkillTemplatesLoadThroughWorkspaceSkills(t *testing.T) {
	root := t.TempDir()
	skillsDir := filepath.Join(root, harness.SkillsDir)
	if err := WriteBehavioralSkillTemplates(skillsDir); err != nil {
		t.Fatalf("WriteBehavioralSkillTemplates: %v", err)
	}

	set, err := harness.LoadSkills(context.Background(), root, devcouncil.RepoReaderAt(context.Background(), root))
	if err != nil {
		t.Fatalf("harness.LoadSkills: %v", err)
	}
	if len(set.Rejected) != 0 {
		t.Fatalf("unexpected rejected skills: %+v", set.Rejected)
	}
	wantNames := []string{
		"codebase-review",
		"hardening-stress-testing",
		"inquiry-impact",
		"mode-guidance",
		"problem-deconstruction",
	}
	if len(set.Skills) != len(wantNames) {
		t.Fatalf("loaded %d skills, want %d: %+v", len(set.Skills), len(wantNames), set.Skills)
	}
	for _, name := range wantNames {
		if _, ok := set.Find(name); !ok {
			t.Errorf("skill %q not loaded from %s", name, skillsDir)
		}
	}

	reg := routerRegistry(t, nil)
	text, _, faults := assembleWithSkills(t, reg, "anthropic", fakeSkills{set: set})
	if len(faults) != 0 {
		t.Fatalf("faults: %v", faults)
	}
	for _, name := range wantNames {
		if !strings.Contains(text, "- "+name+" — ") {
			t.Errorf("skills listing did not include %q:\n%s", name, text)
		}
	}
}

func TestSubAgentPromptCompilesAgainstActualChildToolSurface(t *testing.T) {
	reg := tools.NewRegistry(nil)
	_ = reg.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "devcouncil_read_file"},
		Group:    tools.GroupCore,
		ReadOnly: true,
	})

	critic, ok := agents.NewRegistry().Get("critic")
	if !ok {
		t.Fatal("critic role not found")
	}

	var req devcouncil.SubAgentRequest
	devcouncil.ApplyRole(&req, critic, true)
	req.PromptSections = append(req.PromptSections, prompt.SectionDescriptor{
		Name:      "criterion-verdict",
		Order:     80,
		Essential: true,
		Text:      devcouncil.CriterionVerdictInstruction(2),
	})

	text, report := compileSubAgentPrompt(&subAgentConfig{}, req, reg, "anthropic", "VERDICT-NONCE")
	if strings.Contains(strings.ToLower(text), "stress test") {
		t.Errorf("read-only critic child prompt emitted stress-test directive: %q", text)
	}
	if strings.Contains(text, "devcouncil_grep") {
		t.Errorf("child prompt without devcouncil_grep still mentioned it: %q", text)
	}
	if !strings.Contains(text, "VERDICT-NONCE") {
		t.Errorf("verdict contract missing from compiled child prompt: %q", text)
	}
	omitted := map[string]string{}
	for _, o := range report.Omitted {
		omitted[o.Name] = o.Reason
	}
	if _, ok := omitted["role-stress-test-mutations"]; !ok {
		t.Errorf("expected role-stress-test-mutations in Report.Omitted, got %+v", report.Omitted)
	}
	if _, ok := omitted["role-grep-caveat"]; !ok {
		t.Errorf("expected role-grep-caveat in Report.Omitted, got %+v", report.Omitted)
	}
}
