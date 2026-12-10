package agents

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestCriticRoleNeverEmitsWriteDirectives(t *testing.T) {
	reg := NewRegistry()
	critic, ok := reg.Get("critic")
	if !ok {
		t.Fatal("critic role not registered")
	}
	if critic.EnableWriteTools {
		t.Fatal("critic must remain read-only")
	}
	// Default compiled SystemPrompt must not ask read-only critic to run stress tests.
	if strings.Contains(strings.ToLower(critic.SystemPrompt), "stress test") {
		t.Fatalf("read-only critic SystemPrompt still instructs stress testing: %q", critic.SystemPrompt)
	}

	// Compiling against a read-only surface without devcouncil_grep must omit both
	// the write-gated stress-test section and the grep caveat, recording both in Report.Omitted.
	surface := prompt.NewSurface("anthropic", prompt.DensityFull, []string{"devcouncil_read_file"}, []string{tools.GroupCore}, false)
	text, report := critic.CompilePrompt(surface, 0)
	if strings.Contains(strings.ToLower(text), "stress test") {
		t.Errorf("compiled read-only critic prompt contains stress test directive: %q", text)
	}
	if strings.Contains(text, "devcouncil_grep") {
		t.Errorf("compiled critic prompt without devcouncil_grep still names it: %q", text)
	}
	omitted := map[string]string{}
	for _, o := range report.Omitted {
		omitted[o.Name] = o.Reason
	}
	if !strings.Contains(omitted["role-stress-test-mutations"], "write permission") {
		t.Errorf("expected role-stress-test-mutations omitted for write permission, got %+v", report.Omitted)
	}
	if !strings.Contains(omitted["role-grep-caveat"], "devcouncil_grep") {
		t.Errorf("expected role-grep-caveat omitted for missing devcouncil_grep, got %+v", report.Omitted)
	}
}

func TestResearchRoleOmitsWithheldCapabilities(t *testing.T) {
	reg := NewRegistry()
	research, ok := reg.Get("research")
	if !ok {
		t.Fatal("research role not registered")
	}

	// Surface with no nav group, no mcp group, and no devcouncil_grep.
	minimal := prompt.NewSurface("local", prompt.DensityCompact, []string{"devcouncil_read_file"}, []string{tools.GroupCore}, false)
	text, report := research.CompilePrompt(minimal, 0)
	for _, forbidden := range []string{"dev map", "documentation", "devcouncil_grep"} {
		if strings.Contains(strings.ToLower(text), forbidden) {
			t.Errorf("research prompt emitted %q despite withheld capability: %q", forbidden, text)
		}
	}
	if len(report.Omitted) != 3 {
		t.Fatalf("expected 3 omitted sections, got %+v", report.Omitted)
	}

	// Surface with nav, mcp, and devcouncil_grep includes all three.
	full := prompt.NewSurface("anthropic", prompt.DensityFull, []string{"devcouncil_grep"}, []string{tools.GroupCore, tools.GroupNav, tools.GroupMCP}, false)
	fullText, fullReport := research.CompilePrompt(full, 0)
	for _, want := range []string{"dev map", "documentation", "devcouncil_grep"} {
		if !strings.Contains(strings.ToLower(fullText), want) {
			t.Errorf("research prompt omitted %q when capability was present: %q", want, fullText)
		}
	}
	if len(fullReport.Omitted) != 0 {
		t.Errorf("unexpected omissions on full research surface: %+v", fullReport.Omitted)
	}
}

func TestPlannerRoleOmitsArtifactDirectiveWhenToolsWithheld(t *testing.T) {
	reg := NewRegistry()
	planner, ok := reg.Get("planner")
	if !ok {
		t.Fatal("planner role not registered")
	}

	// When callerReadOnly strips WriteExceptions, artifact tools are absent.
	noArtifacts := prompt.NewSurface("anthropic", prompt.DensityFull, []string{"devcouncil_read_file"}, []string{tools.GroupCore}, false)
	text, report := planner.CompilePrompt(noArtifacts, 0)
	if strings.Contains(text, ".devcouncil/artifacts/") {
		t.Errorf("planner prompt emitted artifact directive without artifact tools: %q", text)
	}
	if len(report.Omitted) != 1 || report.Omitted[0].Name != "role-artifact-drafting" {
		t.Fatalf("expected role-artifact-drafting omitted, got %+v", report.Omitted)
	}

	// When both artifact tools are offered, the directive is included.
	withArtifacts := prompt.NewSurface("anthropic", prompt.DensityFull,
		[]string{"devcouncil_create_artifact", "devcouncil_update_artifact"}, []string{tools.GroupCore}, false)
	text, report = planner.CompilePrompt(withArtifacts, 0)
	if !strings.Contains(text, ".devcouncil/artifacts/") {
		t.Errorf("planner prompt omitted artifact directive when tools were offered: %q", text)
	}
	if len(report.Omitted) != 0 {
		t.Errorf("unexpected omissions: %+v", report.Omitted)
	}
}
