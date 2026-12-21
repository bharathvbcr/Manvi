package ui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestProjectExtractsHumanReasonFromLegacyRawJSONDenial(t *testing.T) {
	rawJSON := `{"action":"deny","agent_grantable":false,"allowed":false,"clean":false,"note":"hard rule: no override clears this, by any authority","overridable":false,"reason":"awk is handed a path outside the repository","rule":"command.operand.unverifiable","severity":"hard","subject":"command","target":"awk '/foo/'"}`
	got := Project(record(t, session.PolicyDenied, session.DenialData{
		ToolCallID: "call-1",
		Tool:       "devcouncil_exec_command",
		Rule:       "command.operand.unverifiable",
		Severity:   "hard",
		Reason:     rawJSON,
	}))
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	if got[0].Text != "awk is handed a path outside the repository" {
		t.Fatalf("Text = %q, want extracted human reason without raw JSON", got[0].Text)
	}
	if strings.Contains(got[0].Text, `"agent_grantable"`) {
		t.Fatalf("raw refusal JSON leaked into projected Text: %q", got[0].Text)
	}
}

func TestProjectStripsToolStdoutFromLegacyPolicyQualified(t *testing.T) {
	hugeJSON := `{"schema_version":45,"source_freshness":{"fresh":true},"padding":"` + strings.Repeat("x", 4096) + `"}`
	legacyReason := hugeJSON + "\n[command.no_lease would have blocked this: Shell commands require an active task lease. — allowed by policy.command.mode=advisory (harness.posture=dev/default)]"
	got := Project(record(t, session.PolicyQualified, session.QualificationData{
		ToolCallID: "call-2",
		Tool:       "devcouncil_exec_command",
		Rule:       "command.no_lease",
		Severity:   "soft",
		Reason:     legacyReason,
		Demoted:    "policy.command.mode=advisory (harness.posture=dev/default)",
	}))
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	if got[0].Text != "Shell commands require an active task lease." {
		t.Fatalf("Text = %q, want extracted policy reason without tool stdout", got[0].Text)
	}
	if strings.Contains(got[0].Text, "schema_version") {
		t.Fatalf("tool stdout leaked into PolicyQualified Text: %q", got[0].Text)
	}
}

func TestProjectPreservesPlainAndHostilePolicyReasons(t *testing.T) {
	cases := []string{
		"credential path",
		"{not json at all",
		`{"other":"value"}`,
		"",
	}
	for _, want := range cases {
		got := Project(record(t, session.PolicyDenied, session.DenialData{
			Tool: "devcouncil_write_file", Rule: "secret.path", Severity: "hard", Reason: want,
		}))
		if len(got) != 1 || got[0].Text != want {
			t.Fatalf("Reason %q -> got %#v", want, got)
		}
	}
}

func TestProjectStripsLegacyFileOutputFromYoloHardRulesDisabledQualification(t *testing.T) {
	fileBody := "import torch\nfrom transformers import AutoModelForCausalLM\n"
	got := Project(record(t, session.PolicyQualified, session.QualificationData{
		ToolCallID: "call-read",
		Tool:       "devcouncil_read_file",
		Reason:     fileBody,
		Degraded:   []string{"policy.hard_rules.disabled"},
	}))
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	if got[0].Text != "" {
		t.Fatalf("legacy yolo read_file stdout leaked into PolicyQualified Text: %q", got[0].Text)
	}
	if len(got[0].Degraded) != 1 || got[0].Degraded[0] != "policy.hard_rules.disabled" {
		t.Fatalf("Degraded = %v, want [policy.hard_rules.disabled]", got[0].Degraded)
	}
}
