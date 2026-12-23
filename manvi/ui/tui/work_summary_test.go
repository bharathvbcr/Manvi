package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestCompactWorkDetails(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	th := unicodeDark()
	const command = "ssh -o BatchMode=yes -i ~/.ssh/test.pem user@host 'tail -f log'"
	const payload = "exit code 0 (took 1.554s)\nremote output"
	for range 3 {
		s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", Arguments: []byte(`{"command":"` + command + `"}`)})
		s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "command.no_lease", Severity: "soft", Demoted: "policy.command.mode=off", Degraded: []string{"policy.hard_rules.disabled"}, Text: "Shell commands require an active task lease."})
		s.Append(ui.Event{Kind: ui.KindToolResult, Text: payload})
	}
	view := func() string { return strings.Join(renderAllRows(s, th, 90), "\n") }
	if got := view(); !strings.Contains(got, "3 unchecked") || strings.Contains(got, "lease") || strings.Contains(got, "BatchMode") {
		t.Fatalf("closed: %s", got)
	}
	s.selected, s.selectedHeader = 0, true
	if !s.ToggleFold() {
		t.Fatal("header")
	}
	got := view()
	if strings.Count(got, "tail -f log") != 3 || strings.Contains(got, "BatchMode") || strings.Contains(got, "took") || strings.Count(got, "command.no_lease") > 1 {
		t.Fatalf("review: %s", got)
	}
	if !s.SetSearch("remote output", th) || !strings.Contains(view(), "BatchMode") || !strings.Contains(view(), "remote output") {
		t.Fatalf("search: %s", view())
	}
	s.SetFoldAll(true)
	if !s.SetSearch("active task lease", th) || !strings.Contains(view(), "active task lease") {
		t.Fatalf("missing policy: %s", view())
	}
	s.SetFoldAll(false)
	if !strings.Contains(view(), "took 1.554s") || !strings.Contains(view(), "policy.command.mode=off") {
		t.Fatal(view())
	}
}

func TestCompactWorkWarnings(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	th := unicodeDark()
	const report = `{"operation":"ref_changed_between_calls","rule":"path.secret","manual_intervention":true,"reason":"a ref changed between agent calls","refs":[]}`
	s.Append(ui.Event{Kind: ui.KindPolicy, Severity: "hard", Rule: "path.secret", Text: report})
	for range 2 {
		s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", IsError: true, Text: "exit code 1 (took 854ms)\nnoise\nerror detail"})
	}
	s.Append(ui.Event{Kind: ui.KindPolicy, Degraded: []string{"policy.hard_rules.disabled", "scanner unavailable"}, Text: "audit incomplete"})
	view := func() string { return strings.Join(renderAllRows(s, th, 72), "\n") }
	got := view()
	for _, part := range []string{"Credential", "path.secret", "manual", "2 commands failed", "scanner unavailable"} {
		if !strings.Contains(got, part) {
			t.Fatalf("missing %q: %s", part, got)
		}
	}
	if strings.Contains(got, "operation") || strings.Contains(got, "noise") {
		t.Fatal(got)
	}
	if s.stopSelectable(2, false) {
		t.Fatal("hidden duplicate keyboard stop")
	}
	s.selected = 1
	if !s.ToggleFold() || !s.expandedCapsules[0] || !s.stopSelectable(2, false) {
		t.Fatal("open failures")
	}
	if !s.ToggleFold() || !strings.Contains(view(), "error detail") {
		t.Fatalf("details: %s", view())
	}
	s.SetFoldAll(true)
	s.selected, s.selectedHeader = 0, false
	if !s.ToggleFold() || !strings.Contains(view(), "ref_changed_between_calls") {
		t.Fatalf("hard details: %s", view())
	}
}

func TestCompactProgressAndFinalReply(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	th := unicodeDark()
	progress := "The candidate lost ranking accuracy. " + strings.Repeat("I will evaluate the held-out fold. ", 8) + "Final progress detail."
	s.Append(ui.Event{Kind: ui.KindText, Text: progress})
	view := func() string { return strings.Join(renderAllRows(s, th, 80), "\n") }
	if !strings.Contains(view(), "Final progress detail.") {
		t.Fatal("stream was folded")
	}
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", Arguments: []byte(`{"command":"go test"}`)})
	s.Append(ui.Event{Kind: ui.KindToolResult, Text: "exit code 0 (took 3s)"})
	s.Append(ui.Event{Kind: ui.KindText, Text: strings.Repeat("Final finding. ", 20) + "Keep this answer."})
	got := view()
	if !strings.Contains(got, "lost ranking accuracy") || strings.Contains(got, "Final progress detail") || !strings.Contains(got, "Keep this answer.") {
		t.Fatal(got)
	}
	s.selected = 0
	if !s.ToggleFold() || !strings.Contains(view(), "Final progress detail.") {
		t.Fatal("cannot open progress")
	}
}

func TestCompactGuardWithOutput(t *testing.T) {
	for _, tc := range []struct{ op, want string }{
		{"ref_changed_between_calls", "Credential"},
		{"ref_unscanned_between_calls", "scan incomplete"},
	} {
		s := NewScrollback()
		s.StackWork = true
		raw := `{"operation":"` + tc.op + `","rule":"path.secret","manual_intervention":true}` + "\nexit code 0 (took 40ms)\nmore output"
		s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", IsError: true, Text: raw})
		// The title wraps at this width, so compare it with the wraps undone.
		got := strings.Join(strings.Fields(strings.Join(renderAllRows(s, unicodeDark(), 44), " ")), " ")
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "manual") || strings.Contains(got, "more output") {
			t.Fatal(got)
		}
	}
}

func TestCompactPolicyAndACommandWithoutOutput(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", Arguments: []byte(`{"command":"ssh -i key user@host true"}`)})
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "command.no_lease", Severity: "soft", Text: "lease required", Demoted: "policy.command.mode=off"})
	s.Append(ui.Event{Kind: ui.KindToolResult})
	view := func() string { return strings.Join(renderAllRows(s, unicodeDark(), 70), "\n") }
	if !strings.Contains(view(), "1 advisory") {
		t.Fatal(view())
	}
	s.ToggleCapsule(0)
	s.selected = 2
	if !s.ToggleFold() || !strings.Contains(view(), "ssh -i key") {
		t.Fatal(view())
	}
}

func TestDisclosureReturnsToCompactWork(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	th := unicodeDark()
	for _, reason := range []string{"first decision", "second decision"} {
		s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", Arguments: []byte(`{"command":"ssh -o ServerAliveInterval=30 user@host 'tail -f log'"}`)})
		s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "command.no_lease", Severity: "soft", Text: reason, Demoted: "policy.command.mode=off"})
		s.Append(ui.Event{Kind: ui.KindToolResult, IsError: true, Text: "exit code 1 (took 1s)\ndetails from command"})
	}
	if !s.SetSearch("ServerAliveInterval", th) || s.selected != 2 || s.entries[2].Folded {
		t.Fatal("command flags are unreachable by search")
	}
	if !s.SetSearch("second decision", th) || s.selected != 4 || !s.ToggleFold() || !s.stopSelectable(s.selected, s.selectedHeader) {
		t.Fatal("closing grouped decisions left focus on a hidden entry")
	}
	if !s.ToggleCapsule(0) {
		t.Fatal("could not close work")
	}
	if !s.ToggleCapsule(0) {
		t.Fatal("could not reopen work")
	}
	text := strings.Join(renderAllRows(s, th, 90), "\n")
	if strings.Contains(text, "details from command") || strings.Contains(text, "ServerAliveInterval") {
		t.Fatal(text)
	}
}

func TestCompactNarrowCountsAndFailure(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindPolicy, Degraded: []string{"policy.hard_rules.disabled"}})
	s.Append(ui.Event{Kind: ui.KindPolicy, Demoted: "policy.command.mode=off", Rule: "command.no_lease"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", IsError: true, Text: "[error] Permission denied\nprivate details"})
	for _, w := range []int{24, 40, 72} {
		got := strings.Join(strings.Fields(strings.Join(renderAllRows(s, unicodeDark(), w), " ")), " ")
		for _, want := range []string{"1 unchecked", "1 advisory", "Permission denied"} {
			if !strings.Contains(got, want) {
				t.Errorf("width %d missing %q in %q", w, want, got)
			}
		}
	}
}

func TestCompactWorkMouseAndKeyboard(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	s := v.Scroll
	s.StackWork = true
	for _, ev := range []ui.Event{
		{Kind: ui.KindToolStart, Tool: "exec_command", Arguments: []byte(`{"command":"ssh -i test user@host 'tail -f log'"}`)},
		{Kind: ui.KindPolicy, Rule: "command.no_lease", Severity: "soft", Demoted: "policy.command.mode=off"},
		{Kind: ui.KindToolResult, Text: "exit code 0 (took 1s)\nlog details"},
	} {
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ev})
	}
	click := func(header bool, idx int) {
		drawAt(a, 90, 24)
		for i, r := range s.layout {
			if r.first && (r.capsuleStart >= 0) == header && r.entry == idx {
				c := ActionClick{X: s.view.X + 2, Y: s.view.Y + s.pad + i - s.scroll, Button: 1}
				a.Dispatch(c)
				if !header {
					a.Dispatch(c)
				}
				return
			}
		}
		t.Fatalf("missing click target %d", idx)
	}
	click(true, 0)
	click(false, 2)
	if s.entries[2].Folded || s.selected != 2 || v.Focus != CtxScrollback {
		t.Fatal("double-click did not open the command")
	}
	key(a, "enter")
	if !s.entries[2].Folded {
		t.Fatal("Enter did not close output")
	}
	key(a, "R")
	if s.entries[2].Folded || s.entries[1].Folded {
		t.Fatal("expand all")
	}
	key(a, "E")
	if s.expandedCapsules[0] || !s.entries[2].Folded {
		t.Fatal("collapse all")
	}
}

func TestCompactHardPolicyDoesNotRepeatInstructions(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "path.secret", Severity: "hard", Text: "Shell commands require an active task lease. Acquire one with the devcouncil_checkout_task tool, or use the allowlisted read-only orientation commands."})
	view := func() string { return strings.Join(renderAllRows(s, unicodeDark(), 90), "\n") }
	got := view()
	if !strings.Contains(got, "path.secret (hard)") || !strings.Contains(got, "never grantable") || strings.Contains(got, "Acquire one") {
		t.Fatal(got)
	}
	s.selected = 0
	if !s.ToggleFold() || !strings.Contains(view(), "devcouncil_checkout_task") {
		t.Fatal("missing instructions")
	}
}
