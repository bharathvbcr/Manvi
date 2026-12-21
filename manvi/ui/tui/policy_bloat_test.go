package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestAdvisoryDemotionCollapsesIntoCapsuleHeaderAndSingleCompactLine(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	const leaseReason = "Shell commands require an active task lease. Acquire one with the `devcouncil_checkout_task` tool, or use the allowlisted read-only orientation commands (`git status`, `git diff`, `dev map …`, `dev tool list`)."
	const demotedBy = "policy.command.mode=advisory (harness.posture=dev/default)"
	advisorySuffix := "\n[command.no_lease would have blocked this: " + leaseReason + " — allowed by " + demotedBy + "]"
	devmapJSON := `{"schema_version":45,"unresolved_sites":26156,"padding":"` + strings.Repeat("z", 8192) + `"}`
	awkRefusal := `{"action":"deny","agent_grantable":false,"allowed":false,"clean":false,"note":"hard rule: no override clears this, by any authority","overridable":false,"reason":"awk is handed a path outside the repository","rule":"command.operand.unverifiable","severity":"hard","subject":"command","target":"awk '/foo/'"}`

	logEvents := []session.Event{
		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "c1", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"devmap status --json"}`)})},
		{Type: session.PolicyQualified, Data: mustJSON(session.QualificationData{ToolCallID: "c1", Tool: "devcouncil_exec_command", Rule: "command.no_lease", Severity: "soft", Reason: leaseReason, Demoted: demotedBy})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "c1", Text: devmapJSON + advisorySuffix})},

		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "c2", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"ssh ubuntu@209.20.158.215"}`)})},
		{Type: session.PolicyQualified, Data: mustJSON(session.QualificationData{ToolCallID: "c2", Tool: "devcouncil_exec_command", Rule: "command.no_lease", Severity: "soft", Reason: leaseReason, Demoted: demotedBy})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "c2", IsError: true, Text: "ubuntu@209.20.158.215: Permission denied (publickey)." + advisorySuffix})},

		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "c3", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"awk '/foo/'"}`)})},
		{Type: session.PolicyDenied, Data: mustJSON(session.DenialData{ToolCallID: "c3", Tool: "devcouncil_exec_command", Rule: "command.operand.unverifiable", Severity: "hard", Reason: awkRefusal})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "c3", IsError: true, Text: awkRefusal})},

		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "c4", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"devmap ask_evidence"}`)})},
		{Type: session.PolicyQualified, Data: mustJSON(session.QualificationData{ToolCallID: "c4", Tool: "devcouncil_exec_command", Rule: "command.no_lease", Severity: "soft", Reason: leaseReason, Demoted: demotedBy})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "c4", Text: "exit code 0 (took 297ms)\nEvidence: 7 files, 12 symbols." + advisorySuffix})},
	}

	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "check host"})
	for _, se := range logEvents {
		for _, ev := range ui.Project(se) {
			s.Append(ev)
		}
	}
	s.Append(ui.Event{Kind: ui.KindText, Text: "Done checking."})

	collapsed := strings.Join(renderAllRows(s, th, 100), "\n")
	// Capsule header must honestly report the 3 advisory demotions.
	if !strings.Contains(collapsed, "3 advisory") {
		t.Fatalf("collapsed capsule header omitted advisory count:\n%s", collapsed)
	}
	// Bloat that must never appear in the collapsed transcript:
	for _, forbidden := range []string{
		"unresolved_sites",
		"would have blocked this",
		"Shell commands require an active task lease",
		`"agent_grantable"`,
		"Evidence: 7 files",
	} {
		if strings.Contains(collapsed, forbidden) {
			t.Fatalf("collapsed transcript still contains bloat %q:\n%s", forbidden, collapsed)
		}
	}
	// Real failures and hard denials must remain pinned and readable:
	for _, mustKeep := range []string{
		"Permission denied (publickey).",
		"awk is handed a path outside the repository",
		"command.operand.unverifiable (hard)",
		"this rule is never grantable",
	} {
		if !strings.Contains(collapsed, mustKeep) {
			t.Fatalf("collapsed transcript lost pinned error/denial %q:\n%s", mustKeep, collapsed)
		}
	}
	// Hard denial must not be duplicated by the absorbed refusal ToolResult.
	if c := strings.Count(collapsed, "awk is handed a path outside the repository"); c != 1 {
		t.Fatalf("hard denial rendered %d times, want 1:\n%s", c, collapsed)
	}

	// Expanding the capsule must render each advisory demotion on a single compact
	// line (no duplicate "would have blocked this", no multi-line boilerplate).
	if !s.ToggleCapsule(1) {
		t.Fatal("failed to expand work capsule")
	}
	expanded := strings.Join(renderAllRows(s, th, 120), "\n")
	if strings.Contains(expanded, "would have blocked this") {
		t.Fatalf("expanded capsule still prints duplicate advisory phrase:\n%s", expanded)
	}
	if strings.Contains(expanded, "Shell commands require an active task lease") {
		t.Fatalf("expanded capsule still expands verbose advisory prose before unfolding:\n%s", expanded)
	}
	if got := strings.Count(expanded, "command.no_lease (soft)"); got != 3 {
		t.Fatalf("expanded capsule showed %d advisory rows, want 3:\n%s", got, expanded)
	}

	// Unfolding an individual advisory Policy entry reveals its full reason.
	var advIdx int = -1
	for i, e := range s.entries {
		if e.Event.Kind == ui.KindPolicy && e.Event.Rule == "command.no_lease" {
			advIdx = i
			break
		}
	}
	if advIdx < 0 {
		t.Fatal("could not find advisory entry")
	}
	s.selected = advIdx
	s.selectedHeader = false
	if !s.ToggleFold() {
		t.Fatal("advisory Policy entry with long reason should be foldable")
	}
	unfolded := strings.Join(rowsOf(s.entries[advIdx], th, 100), "\n")
	if !strings.Contains(unfolded, "Shell commands require an active task lease") {
		t.Fatalf("unfolding advisory entry did not show full reason:\n%s", unfolded)
	}
}

func TestGrantsDegradedWeakenedAndDenialsRemainPinnedInCapsule(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "go"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "devcouncil_exec_command", Arguments: []byte(`{"command":"ls"}`)})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "command.no_lease", Severity: "soft", Text: "need lease", Demoted: "policy.command.mode=advisory"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Text: "a.go\n"})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "scope.unplanned", Severity: "soft", Text: "allowed by override", GrantID: "G-9", GrantedBy: "human"})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "verify.check", Severity: "soft", Text: "degraded check", Degraded: []string{"secret_scan"}})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "posture.check", Severity: "soft", Text: "weakened check", Weakened: []string{"sandbox=off"}})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "path.secret", Severity: "hard", Text: "blocked .env"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "done"})

	rendered := strings.Join(renderAllRows(s, th, 100), "\n")
	for _, mustKeep := range []string{
		"1 advisory",
		"G-9",
		"secret_scan",
		"sandbox=off",
		"blocked .env",
	} {
		if !strings.Contains(rendered, mustKeep) {
			t.Fatalf("collapsed capsule missing %q:\n%s", mustKeep, rendered)
		}
	}
}

func TestKindPolicyCapsOversizedReason(t *testing.T) {
	th := unicodeDark()
	huge := strings.Repeat("a", renderedMaxBytes+4096)
	e := &Entry{Event: ui.Event{Kind: ui.KindPolicy, Rule: "path.secret", Severity: "hard", Text: huge}}
	got := strings.Join(rowsOf(e, th, 80), "\n")
	if !strings.Contains(got, "not rendered") {
		t.Fatalf("oversized KindPolicy reason was not capped:\nlen=%d", len(got))
	}
}

func TestYoloHardRulesDisabledQualificationsCollapseIntoCapsuleNotPinned(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	const leaseReason = "Shell commands require an active task lease. Acquire one with the `devcouncil_checkout_task` tool, or use the allowlisted read-only orientation commands (`git status`, `git diff`, `dev map …`, `dev tool list`)."
	const yoloDemoted = "policy.command.mode=off (harness.posture=yolo/env)"
	yoloSuffix := "\n[command.no_lease would have blocked this: " + leaseReason + " — allowed by " + yoloDemoted + "]"

	logEvents := []session.Event{
		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "r1", Name: "devcouncil_read_file", Arguments: json.RawMessage(`{"path":"train.py"}`)})},
		{Type: session.PolicyQualified, Data: mustJSON(session.QualificationData{ToolCallID: "r1", Tool: "devcouncil_read_file", Reason: "import torch\nfrom transformers import AutoModelForCausalLM\n", Degraded: []string{"policy.hard_rules.disabled"}})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "r1", Text: "import torch\nfrom transformers import AutoModelForCausalLM\n"})},

		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "e1", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"tmux ls"}`)})},
		{Type: session.PolicyQualified, Data: mustJSON(session.QualificationData{ToolCallID: "e1", Tool: "devcouncil_exec_command", Rule: "command.no_lease", Severity: "soft", Reason: "lappi: 1 windows" + yoloSuffix, Demoted: yoloDemoted, Degraded: []string{"policy.hard_rules.disabled"}})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "e1", Text: "lappi: 1 windows" + yoloSuffix})},
	}

	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "inspect training"})
	for _, se := range logEvents {
		for _, ev := range ui.Project(se) {
			s.Append(ev)
		}
	}
	s.Append(ui.Event{Kind: ui.KindText, Text: "Training is at step 2000."})

	collapsed := strings.Join(renderAllRows(s, th, 100), "\n")
	if !strings.Contains(collapsed, "2 unchecked") {
		t.Fatalf("collapsed yolo capsule omitted unchecked count:\n%s", collapsed)
	}
	for _, forbidden := range []string{
		"import torch",
		"lappi: 1 windows",
		"would have blocked this",
		"policy.hard_rules.disabled",
		"Shell commands require an active task lease",
	} {
		if strings.Contains(collapsed, forbidden) {
			t.Fatalf("collapsed yolo transcript still contains bloat %q:\n%s", forbidden, collapsed)
		}
	}

	// Expanding the capsule renders each yolo qualification as one compact row.
	if !s.ToggleCapsule(1) {
		t.Fatal("failed to expand yolo capsule")
	}
	expanded := strings.Join(renderAllRows(s, th, 120), "\n")
	for _, forbidden := range []string{
		"would have blocked this",
		"checks that did not run: policy.hard_rules.disabled",
		"Shell commands require an active task lease",
	} {
		if strings.Contains(expanded, forbidden) {
			t.Fatalf("expanded yolo capsule still contains bloat %q:\n%s", forbidden, expanded)
		}
	}

	// A real non-yolo degraded check (even combined with policy.hard_rules.disabled)
	// MUST stay pinned beneath a collapsed capsule.
	s2 := NewScrollback()
	s2.StackWork = true
	s2.Append(ui.Event{Kind: ui.KindTurnStart, Text: "check"})
	s2.Append(ui.Event{Kind: ui.KindToolStart, Tool: "devcouncil_verify_task"})
	s2.Append(ui.Event{Kind: ui.KindPolicy, Rule: "verify", Severity: "soft", Text: "verify skipped", Degraded: []string{"policy.hard_rules.disabled", "secret_scan"}})
	s2.Append(ui.Event{Kind: ui.KindToolResult, Text: "ok"})
	s2.Append(ui.Event{Kind: ui.KindText, Text: "done"})
	pinned := strings.Join(renderAllRows(s2, th, 100), "\n")
	if !strings.Contains(pinned, "secret_scan") {
		t.Fatalf("real degraded check was not pinned:\n%s", pinned)
	}
}
