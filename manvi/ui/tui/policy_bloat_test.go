package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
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
	if strings.Count(expanded, "command.no_lease") != 1 || !strings.Contains(expanded, "command.no_lease · allowed by policy ×3") {
		t.Fatalf("expanded capsule should group the 3 advisories on one counted row:\n%s", expanded)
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

func TestCodeGraphDegradedPolicyFoldsToSingleRowAndUnfolds(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	caveats := []string{
		"code graph answer truncated",
		"code graph walk incomplete",
		"code graph index is stale",
		"code graph index is degraded",
	}

	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "inspect graph"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "devcouncil_map_query", Arguments: []byte(`{"query":"ranker"}`)})
	s.Append(ui.Event{Kind: ui.KindPolicy, Degraded: caveats})
	s.Append(ui.Event{Kind: ui.KindToolResult, Text: "found 3 symbols\n"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "Done."})

	collapsed := strings.Join(renderAllRows(s, th, 100), "\n")
	if !strings.Contains(collapsed, "checks that did not run: 4 caveats") {
		t.Fatalf("collapsed code-graph degraded policy should fold to one summary row:\n%s", collapsed)
	}
	for _, c := range caveats {
		if strings.Contains(collapsed, c) {
			t.Fatalf("collapsed transcript dumped raw caveat %q:\n%s", c, collapsed)
		}
	}

	// Unfolding the pinned KindPolicy entry must reveal all 4 caveats.
	policyIdx := -1
	for i, e := range s.entries {
		if e.Event.Kind == ui.KindPolicy {
			policyIdx = i
			break
		}
	}
	if policyIdx < 0 {
		t.Fatal("could not find KindPolicy entry")
	}
	s.selected = policyIdx
	s.selectedHeader = false
	if !s.ToggleFold() {
		t.Fatal("multi-caveat degraded KindPolicy entry should be foldable")
	}
	unfolded := strings.Join(rowsOf(s.entries[policyIdx], th, 100), "\n")
	for _, c := range caveats {
		if !strings.Contains(unfolded, c) {
			t.Fatalf("unfolded entry missing caveat %q:\n%s", c, unfolded)
		}
	}
}

func TestStrictSummaryDoesNotDoubleCountYoloHardRulesDisabled(t *testing.T) {
	// Standing yolo hard-rules-disabled marker is already explained by the yolo
	// posture banner; StrictSummary must not double-count it as "1 check could not run".
	yoloOnly := Status{
		Posture:  flags.PostureYolo,
		Degraded: []string{"policy.hard_rules.disabled"},
	}
	strict, why := yoloOnly.StrictSummary()
	if strict {
		t.Fatal("yolo status reported strict=true")
	}
	if strings.Contains(why, "could not run") {
		t.Fatalf("yolo StrictSummary double-counted policy.hard_rules.disabled: %q", why)
	}

	// When an unexpected degraded check also occurs under yolo, only the
	// unexpected check is counted.
	yoloPlusReal := Status{
		Posture:  flags.PostureYolo,
		Degraded: []string{"policy.hard_rules.disabled", "secret_scan"},
	}
	_, why = yoloPlusReal.StrictSummary()
	if !strings.Contains(why, "1 check could not run") {
		t.Fatalf("yolo StrictSummary should report 1 real unrun check, got: %q", why)
	}

	// Under non-yolo posture, policy.hard_rules.disabled is unexpected and must still be reported.
	devDegraded := Status{
		Posture:  flags.PostureDev,
		Degraded: []string{"policy.hard_rules.disabled"},
	}
	_, why = devDegraded.StrictSummary()
	if !strings.Contains(why, "1 check could not run") {
		t.Fatalf("dev StrictSummary should report unexpected hard_rules.disabled, got: %q", why)
	}
}

func TestCodeGraphAndPolicyToolsCategorizedInCapsuleAndActivity(t *testing.T) {
	cases := []struct {
		tool string
		args string
		want string
	}{
		{"devcouncil_code", `{"query":"ranker"}`, "Querying code graph:"},
		{"devcouncil_dev_inspect", `{"target":"lease"}`, "Inspecting lease"},
		{"devcouncil_policy_check_command", `{"command":"go test"}`, "Checking command policy for go test"},
		{"devcouncil_get_gaps", `{"task_id":"T-1"}`, "Checking verification gaps T-1"},
		{"devcouncil_create_artifact", `{"name":"plan.md"}`, "Creating artifact plan.md"},
		{"devcouncil_pr_sync", `{}`, "Syncing PRs from GitHub"},
	}
	for _, tc := range cases {
		got := doingPhrase(ui.Event{Kind: ui.KindToolStart, Tool: tc.tool, Arguments: []byte(tc.args)})
		if strings.HasPrefix(got, "Using devcouncil_") {
			t.Errorf("doingPhrase(%s) fell back to generic %q", tc.tool, got)
		}
		if !strings.Contains(got, tc.want) {
			t.Errorf("doingPhrase(%s) = %q, want substring %q", tc.tool, got, tc.want)
		}
	}

	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "audit"})
	for _, call := range []struct{ id, tool, args string }{
		{"c1", "devcouncil_code", `{"query":"ranker"}`},
		{"c2", "devcouncil_dev_inspect", `{"target":"lease"}`},
		{"c3", "devcouncil_create_artifact", `{"name":"notes.md"}`},
		{"c4", "devcouncil_pr_sync", `{}`},
	} {
		s.Append(ui.Event{Kind: ui.KindToolStart, CallID: call.id, Tool: call.tool, Arguments: []byte(call.args)})
		s.Append(ui.Event{Kind: ui.KindToolResult, CallID: call.id, Tool: call.tool, Text: "ok"})
	}
	s.Append(ui.Event{Kind: ui.KindText, Text: "All done."})

	rendered := strings.Join(renderAllRows(s, th, 100), "\n")
	for _, want := range []string{"1 read", "1 search", "1 edit", "1 cmd"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("capsule header missing semantic bucket %q:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "tool") {
		t.Fatalf("capsule header should not fall back to generic tools count:\n%s", rendered)
	}
}

func TestAdvisoryKindPolicyFoldsToSingleRowAndMixedDegradedStripsYoloMarker(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "check ref"})
	s.Append(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "devcouncil_exec_command", Arguments: []byte(`{"command":"git status"}`)})
	s.Append(ui.Event{
		Kind:     ui.KindPolicy,
		Rule:     "ref.changed_between_calls",
		Severity: "advisory",
		Text:     "a ref changed between agent calls\nrefs/heads/lane-sec-866 gained external commit 821f320f\nnothing was rolled back",
	})
	s.Append(ui.Event{Kind: ui.KindToolResult, CallID: "c1", Tool: "devcouncil_exec_command", Text: "clean"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "Continuing."})

	collapsed := strings.Join(renderAllRows(s, th, 100), "\n")
	if !strings.Contains(collapsed, "ref.changed_between_calls (advisory)") {
		t.Fatalf("folded advisory KindPolicy missing compact header:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "nothing was rolled back") {
		t.Fatalf("folded advisory KindPolicy leaked multi-line body before unfolding:\n%s", collapsed)
	}

	advIdx := -1
	for i, e := range s.entries {
		if e.Event.Kind == ui.KindPolicy && e.Event.Rule == "ref.changed_between_calls" {
			advIdx = i
			break
		}
	}
	if advIdx < 0 {
		t.Fatal("missing advisory KindPolicy entry")
	}
	s.selected = advIdx
	s.selectedHeader = false
	if !s.ToggleFold() {
		t.Fatal("multi-line advisory KindPolicy should be foldable")
	}
	unfolded := strings.Join(rowsOf(s.entries[advIdx], th, 100), "\n")
	if !strings.Contains(unfolded, "nothing was rolled back") {
		t.Fatalf("unfolded advisory KindPolicy missing full body:\n%s", unfolded)
	}

	// Mixed degraded list strips standing policy.hard_rules.disabled so only real caveats render.
	mixed := &Entry{Event: ui.Event{
		Kind:     ui.KindPolicy,
		Rule:     "verify.check",
		Severity: "soft",
		Text:     "verify skipped",
		Degraded: []string{"policy.hard_rules.disabled", "secret_scan"},
	}}
	mixedOut := strings.Join(rowsOf(mixed, th, 100), "\n")
	if !strings.Contains(mixedOut, "secret_scan") {
		t.Fatalf("mixed degraded entry missing real caveat:\n%s", mixedOut)
	}
	if strings.Contains(mixedOut, "policy.hard_rules.disabled") {
		t.Fatalf("mixed degraded entry leaked standing yolo marker:\n%s", mixedOut)
	}

	// Rule-less degraded-only KindPolicy must have a non-empty Summary (no blank row).
	ruleless := &Entry{Event: ui.Event{
		Kind:     ui.KindPolicy,
		Degraded: []string{"secret_scan", "code graph index is stale"},
	}}
	if sum := strings.TrimSpace(ruleless.Summary(th, 80).Text()); !strings.Contains(sum, "degraded") || !strings.Contains(sum, "2 caveats") {
		t.Fatalf("rule-less degraded KindPolicy Summary = %q, want non-empty degraded summary", sum)
	}
}

func TestInspectorStepsSkipsRoutinePostureAndInfoWrapsUnrun(t *testing.T) {
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{
		Kind:     ui.KindSessionStart,
		Posture:  flags.PostureYolo,
		Model:    "claude-sonnet",
		Degraded: []string{"policy.hard_rules.disabled", "code graph index is stale", "code graph walk incomplete"},
	})
	v.Apply(ui.Event{Kind: ui.KindTurnStart, Text: "audit"})
	v.Apply(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "devcouncil_code", Arguments: []byte(`{"query":"ranker"}`)})
	v.Apply(ui.Event{Kind: ui.KindPolicy, Degraded: []string{"policy.hard_rules.disabled"}})
	v.Apply(ui.Event{Kind: ui.KindToolResult, CallID: "c1", Tool: "devcouncil_code", Text: "ok"})

	th := unicodeDark()
	ins := NewInspector()
	ins.Open = true

	// Steps tab must show the tool call and skip the routine yolo posture policy row.
	ins.Tab = TabSteps
	stepsRect := render.Rect{X: 0, Y: 0, W: 54, H: 18}
	stepsBuf := render.NewBuffer(54, 18)
	ins.Draw(stepsBuf, stepsRect, th, v, true)
	stepsFrame := rectString(stepsBuf, stepsRect)
	if !strings.Contains(stepsFrame, "Queried code graph:") {
		t.Fatalf("Steps tab missing categorized tool step:\n%s", stepsFrame)
	}
	if strings.Contains(stepsFrame, "policy.hard_rules.disabled") || strings.Contains(stepsFrame, "checks that did not run") {
		t.Fatalf("Steps tab should skip routine yolo posture policy row:\n%s", stepsFrame)
	}

	// Info tab must strip policy.hard_rules.disabled and wrap long Unrun checks cleanly.
	ins.Tab = TabInfo
	infoRect := render.Rect{X: 0, Y: 0, W: 36, H: 20}
	infoBuf := render.NewBuffer(36, 20)
	ins.Draw(infoBuf, infoRect, th, v, true)
	infoFrame := rectString(infoBuf, infoRect)
	if strings.Contains(infoFrame, "policy.hard_rules.disabled") {
		t.Fatalf("Info tab leaked standing yolo marker under Unrun checks:\n%s", infoFrame)
	}
	cleaned := strings.ReplaceAll(infoFrame, "│", " ")
	normalized := strings.Join(strings.Fields(cleaned), " ")
	for _, want := range []string{"code graph index is stale", "code graph walk incomplete"} {
		if !strings.Contains(normalized, want) {
			t.Fatalf("Info tab truncated wrapped Unrun check %q:\n%s", want, infoFrame)
		}
	}
}

func TestYoloDemotedHardSyntaxOpacityCollapsesWithoutNeverGrantable(t *testing.T) {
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

	const yoloHardDemoted = "policy.hard_rules=false (harness.posture=yolo)"
	const heredocReason = "command contains a heredoc whose body cannot be statically verified"
	const hardDenialReason = "awk is handed a path outside the repository"

	logEvents := []session.Event{
		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "c1", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"cat <<'EOF'\nhi\nEOF"}`)})},
		{Type: session.PolicyQualified, Data: mustJSON(session.QualificationData{
			ToolCallID:        "c1",
			Tool:              "devcouncil_exec_command",
			Rule:              "command.heredoc",
			Severity:          "hard",
			Reason:            heredocReason,
			Demoted:           yoloHardDemoted,
			Degraded:          []string{"policy.hard_rules.disabled"},
			QualificationKind: ui.QualificationPosture,
		})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "c1", Text: "exit code 0 (took 5ms)\nhi"})},

		{Type: session.ToolCall, Data: mustJSON(session.ToolCallData{ID: "c2", Name: "devcouncil_exec_command", Arguments: json.RawMessage(`{"command":"awk '/foo/'"}`)})},
		{Type: session.PolicyDenied, Data: mustJSON(session.DenialData{
			ToolCallID: "c2",
			Tool:       "devcouncil_exec_command",
			Rule:       "command.operand.unverifiable",
			Severity:   "hard",
			Reason:     hardDenialReason,
		})},
		{Type: session.ToolResult, Data: mustJSON(session.ToolResultData{ToolCallID: "c2", IsError: true, Text: hardDenialReason})},
	}

	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: flags.PostureYolo, Model: "claude-sonnet"})
	v.Apply(ui.Event{Kind: ui.KindTurnStart, Text: "run script"})
	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "run script"})
	for _, se := range logEvents {
		for _, ev := range ui.Project(se) {
			s.Append(ev)
			v.Apply(ev)
		}
	}
	s.Append(ui.Event{Kind: ui.KindText, Text: "Done."})

	// Collapsed capsule: yolo-demoted hard heredoc collapses into unchecked counter;
	// real non-demoted hard denial stays pinned and keeps never-grantable warning.
	collapsed := strings.Join(renderAllRows(s, th, 100), "\n")
	if !strings.Contains(collapsed, "1 unchecked") {
		t.Fatalf("collapsed capsule missing unchecked count for yolo-demoted hard rule:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "command.heredoc") {
		t.Fatalf("yolo-demoted hard rule stayed pinned below collapsed capsule:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "command.operand.unverifiable (hard)") || !strings.Contains(collapsed, "this rule is never grantable") {
		t.Fatalf("real non-demoted hard denial lost pinned row or never-grantable warning:\n%s", collapsed)
	}

	// Unfolding the yolo-demoted hard entry must NOT print "this rule is never grantable".
	var heredocIdx = -1
	for i, e := range s.entries {
		if e.Event.Kind == ui.KindPolicy && e.Event.Rule == "command.heredoc" {
			heredocIdx = i
			break
		}
	}
	if heredocIdx < 0 {
		t.Fatal("missing command.heredoc entry")
	}
	s.entries[heredocIdx].Folded = false
	s.entries[heredocIdx].Invalidate()
	unfolded := strings.Join(strings.Fields(strings.Join(rowsOf(s.entries[heredocIdx], th, 100), " ")), " ")
	if strings.Contains(unfolded, "this rule is never grantable") {
		t.Fatalf("unfolded yolo-demoted hard rule printed contradictory never-grantable warning:\n%s", unfolded)
	}
	if !strings.Contains(unfolded, "allowed by "+yoloHardDemoted) {
		t.Fatalf("unfolded yolo-demoted hard rule missing demotion explanation:\n%s", unfolded)
	}

	// Even when rendered directly via foldedSummary (non-routine fallback), demoted
	// hard rules must not print hardDenyLabel.
	demotedHardEntry := &Entry{
		Event: ui.Event{
			Kind:     ui.KindPolicy,
			Rule:     "command.heredoc",
			Severity: "hard",
			Text:     heredocReason,
			Demoted:  yoloHardDemoted,
		},
		Foldable: true,
		Folded:   true,
	}
	summaryRendered := strings.Join(linesText(demotedHardEntry.workLines(th, 100, false, workCount{})), "\n")
	if strings.Contains(summaryRendered, "this rule is never grantable") {
		t.Fatalf("foldedSummary of demoted hard rule printed never-grantable warning:\n%s", summaryRendered)
	}

	// Inspector Steps must omit the yolo-demoted hard entry while keeping the real denial.
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabSteps
	stepsRect := render.Rect{X: 0, Y: 0, W: 70, H: 20}
	stepsBuf := render.NewBuffer(70, 20)
	ins.Draw(stepsBuf, stepsRect, th, v, true)
	stepsFrame := rectString(stepsBuf, stepsRect)
	if strings.Contains(stepsFrame, "command.heredoc") {
		t.Fatalf("Inspector Steps included yolo-demoted hard entry:\n%s", stepsFrame)
	}
	if !strings.Contains(stepsFrame, "command.operand.unverifiable") {
		t.Fatalf("Inspector Steps omitted real hard denial:\n%s", stepsFrame)
	}
}

func TestQuietModeHidesPostureOnlyQualificationReportsOnly(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.Verbosity = VerbosityQuiet

	s.Append(ui.Event{
		Kind:              ui.KindReport,
		Text:              "2 of 2 tool call(s) were allowed but not on the rules alone",
		QualificationKind: ui.QualificationPosture,
	})
	s.Append(ui.Event{
		Kind:              ui.KindReport,
		Text:              "1 of 2 tool call(s) were allowed via grant",
		QualificationKind: ui.QualificationGrant,
	})
	s.Append(ui.Event{
		Kind:              ui.KindReport,
		Text:              "1 of 2 tool call(s) were allowed with degraded checks",
		QualificationKind: ui.QualificationDegraded,
	})

	quietOut := strings.Join(renderAllRows(s, th, 100), "\n")
	if strings.Contains(quietOut, "2 of 2 tool call(s)") {
		t.Fatalf("VerbosityQuiet showed posture-only qualification report:\n%s", quietOut)
	}
	for _, want := range []string{"allowed via grant", "allowed with degraded checks"} {
		if !strings.Contains(quietOut, want) {
			t.Fatalf("VerbosityQuiet hid non-posture report %q:\n%s", want, quietOut)
		}
	}

	s.SetVerbosity(VerbosityVerbose)
	verboseOut := strings.Join(renderAllRows(s, th, 100), "\n")
	if !strings.Contains(verboseOut, "2 of 2 tool call(s)") {
		t.Fatalf("VerbosityVerbose did not reveal posture-only qualification report:\n%s", verboseOut)
	}
}

func TestRuleBearingPolicyAndToolResultFoldVerboseDegradedCaveats(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	caveats := []string{
		"code graph answer truncated",
		"code graph walk incomplete",
		"code graph index is stale",
	}

	s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "audit"})
	s.Append(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "devcouncil_verify_task"})
	s.Append(ui.Event{
		Kind:              ui.KindPolicy,
		CallID:            "c1",
		Rule:              "verify.check",
		Severity:          "soft",
		Text:              "verification degraded",
		Degraded:          caveats,
		QualificationKind: ui.QualificationDegraded,
	})
	s.Append(ui.Event{
		Kind:     ui.KindToolResult,
		CallID:   "c1",
		Tool:     "devcouncil_verify_task",
		Text:     "",
		Degraded: caveats,
	})
	s.Append(ui.Event{Kind: ui.KindText, Text: "Done."})

	collapsed := strings.Join(renderAllRows(s, th, 100), "\n")
	if c := strings.Count(collapsed, "checks that did not run: 3 caveats"); c < 2 {
		t.Fatalf("expected both folded rule-bearing KindPolicy and KindToolResult to fold 3 caveats, got count=%d:\n%s", c, collapsed)
	}
	for _, c := range caveats {
		if strings.Contains(collapsed, c) {
			t.Fatalf("collapsed transcript dumped raw caveat %q:\n%s", c, collapsed)
		}
	}

	// Both entries must be foldable and expand to show all caveats on ToggleFold.
	for _, kind := range []ui.Kind{ui.KindPolicy, ui.KindToolResult} {
		idx := -1
		for i, e := range s.entries {
			if e.Event.Kind == kind {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("missing %s entry", kind)
		}
		s.selected = idx
		s.selectedHeader = false
		if !s.ToggleFold() {
			t.Fatalf("%s entry with verbose degraded caveats should be foldable", kind)
		}
		unfolded := strings.Join(rowsOf(s.entries[idx], th, 100), "\n")
		for _, c := range caveats {
			if !strings.Contains(unfolded, c) {
				t.Fatalf("unfolded %s missing caveat %q:\n%s", kind, c, unfolded)
			}
		}
	}
}

func TestInspectorInfoAndDashboardPreviewBoundUnrunChecks(t *testing.T) {
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{
		Kind:    ui.KindSessionStart,
		Posture: flags.PostureYolo,
		Model:   "claude-sonnet",
		Degraded: []string{
			"policy.hard_rules.disabled",
			"code graph index is stale",
			"code graph index is stale",
			"code graph walk incomplete",
			"secret_scan unavailable",
			"repo map unavailable",
			"verify_task skipped",
		},
	})
	v.Apply(ui.Event{
		Kind:         ui.KindUsage,
		InputTokens:  1200,
		OutputTokens: 400,
		Text:         "claude-sonnet: $0.02",
	})
	v.PushApproval(&ApprovalCard{
		Request: ui.Request{
			ID:       "A-1",
			Rule:     "scope.unplanned",
			Severity: "soft",
			Path:     "main.go",
			Reason:   "outside plan",
		},
	})

	th := unicodeDark()

	// Inspector Info must cap to 2 concise items + "+3 more" and keep Last Turn Usage visible.
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabInfo
	infoRect := render.Rect{X: 0, Y: 0, W: 44, H: 20}
	infoBuf := render.NewBuffer(44, 20)
	ins.Draw(infoBuf, infoRect, th, v, true)
	infoFrame := rectString(infoBuf, infoRect)
	infoNorm := strings.Join(strings.Fields(strings.ReplaceAll(infoFrame, "│", " ")), " ")
	for _, want := range []string{"code graph index is stale", "code graph walk incomplete", "+3 more", "Last Turn Usage"} {
		if !strings.Contains(infoNorm, want) {
			t.Fatalf("Inspector Info missing %q:\n%s", want, infoFrame)
		}
	}
	for _, hidden := range []string{"secret_scan unavailable", "repo map unavailable", "verify_task skipped"} {
		if strings.Contains(infoNorm, hidden) {
			t.Fatalf("Inspector Info leaked uncapped caveat %q:\n%s", hidden, infoFrame)
		}
	}

	// Dashboard preview must also cap to 2 concise items + "+3 more" and keep Pending Approval visible.
	var dash Dashboard
	dashW := dashboardMinSplitWidth + 20
	dashRect := render.Rect{X: 0, Y: 0, W: dashW, H: 18}
	dashBuf := render.NewBuffer(dashW, 18)
	dash.Draw(dashBuf, dashRect, th, []*AgentView{v}, "S1", 0, false)
	dashFrame := rectString(dashBuf, dashRect)
	dashNorm := strings.Join(strings.Fields(strings.ReplaceAll(dashFrame, "│", " ")), " ")
	for _, want := range []string{"code graph index is stale", "code graph walk incomplete", "+3 more", "Pending Approval"} {
		if !strings.Contains(dashNorm, want) {
			t.Fatalf("Dashboard preview missing %q:\n%s", want, dashFrame)
		}
	}
	for _, hidden := range []string{"secret_scan unavailable", "repo map unavailable", "verify_task skipped"} {
		if strings.Contains(dashNorm, hidden) {
			t.Fatalf("Dashboard preview leaked uncapped caveat %q:\n%s", hidden, dashFrame)
		}
	}
}

func linesText(lines []render.Line) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text()
	}
	return out
}
