package tui

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Every kind of qualified call, in every mode, on every face. Only a call
// allowed by a mode the user chose, with the hard rules still running, may go
// without a reminder after the turn.
// What a hard rule objected to says "never grantable" everywhere.
func TestEveryQualificationInEveryMode(t *testing.T) {
	const never = "never grantable"
	off := []string{"policy.hard_rules.disabled"}
	for _, mode := range []struct {
		name, posture, demoted string
		chosen, hardOff        bool
	}{
		{name: "strict", posture: flags.PostureStrict},
		{name: "dev by default", posture: flags.PostureDev, demoted: "policy.command.mode=advisory (harness.posture=dev/default)"},
		{name: "dev from the repository", posture: flags.PostureDev, demoted: "policy.command.mode=advisory (harness.posture=dev/config)"},
		{name: "dev chosen", posture: flags.PostureDev, demoted: "policy.command.mode=advisory (harness.posture=dev/override)", chosen: true},
		{name: "yolo", posture: flags.PostureYolo, demoted: "policy.command.mode=off (harness.posture=yolo/override)", chosen: true, hardOff: true},
	} {
		var standing []string
		if mode.hardOff {
			standing = off
		}
		for _, call := range []struct {
			name string
			data session.QualificationData
			hard bool
			soft bool
		}{
			{name: "hard rule", hard: true, data: session.QualificationData{Severity: "hard", Demoted: "policy.hard_rules=false (harness.posture=yolo)", Degraded: standing}},
			{name: "hard rule among others", hard: true, data: session.QualificationData{Severity: "soft, hard", Demoted: "policy.hard_rules=false (harness.posture=yolo)", Degraded: standing}},
			{name: "hard rule and a missing check", hard: true, data: session.QualificationData{Severity: "hard", Demoted: "policy.hard_rules=false (harness.posture=yolo)", Degraded: append([]string{"secret_scan"}, standing...)}},
			{name: "soft rule", soft: true, data: session.QualificationData{Severity: "soft", Demoted: mode.demoted, Degraded: standing}},
			{name: "missing check", data: session.QualificationData{Severity: "soft", Demoted: mode.demoted, Degraded: append([]string{"secret_scan"}, standing...)}},
			{name: "widened", data: session.QualificationData{Severity: "soft", Widened: "scope", Demoted: mode.demoted, Degraded: standing}},
			{name: "unclassified", data: session.QualificationData{Severity: "soft", Demoted: "host action: landing", Degraded: standing}},
		} {
			t.Run(mode.name+"/"+call.name, func(t *testing.T) {
				call.data.ToolCallID, call.data.Tool, call.data.Rule, call.data.Reason = "c", "devcouncil_exec_command", "the.rule", "why it matters"
				typ, data := session.PolicyQualified, any(call.data)
				if call.hard && !mode.hardOff {
					// With the hard rules on, the same call is refused.
					typ, data = session.PolicyDenied, session.DenialData{ToolCallID: "c", Tool: call.data.Tool, Rule: "the.rule", Severity: call.data.Severity, Reason: "why it matters"}
				}
				raw, err := json.Marshal(data)
				if err != nil {
					t.Fatal(err)
				}
				events := ui.Project(session.Event{Type: typ, Data: raw})
				if len(events) != 1 {
					t.Fatalf("events = %+v", events)
				}

				for _, verbosity := range []Verbosity{VerbosityQuiet, VerbosityVerbose} {
					s := NewScrollback()
					s.StackWork = true
					s.Verbosity = verbosity
					s.Append(ui.Event{Kind: ui.KindTurnStart, Text: "go"})
					s.Append(events[0])
					s.Append(ui.Event{Kind: ui.KindText, Text: "Done."})
					rows := strings.Join(renderAllRows(s, unicodeDark(), 100), "\n")
					if got := strings.Contains(rows, never); got != call.hard {
						t.Errorf("verbosity %d: transcript says %q = %t, want %t:\n%s", verbosity, never, got, call.hard, rows)
					}
					if call.hard && !strings.Contains(rows, "the.rule") {
						t.Errorf("verbosity %d: transcript lost the rule:\n%s", verbosity, rows)
					}

					report := ui.Event{Kind: ui.KindReport, Text: "closing line", QualificationKind: events[0].QualificationKind}
					s.Append(report)
					hidden := !strings.Contains(strings.Join(renderAllRows(s, unicodeDark(), 100), "\n"), "closing line")
					if want := call.soft && mode.chosen && !mode.hardOff && verbosity == VerbosityQuiet; hidden != want {
						t.Errorf("verbosity %d: closing line hidden = %t, want %t (kind %q)", verbosity, hidden, want, report.QualificationKind)
					}
				}

				var log bytes.Buffer
				ui.NewRenderer(&log, credentials.NewScrubber()).Emit(events[0])
				if got := strings.Contains(log.String(), never); got != call.hard {
					t.Errorf("headless log says %q = %t, want %t:\n%s", never, got, call.hard, log.String())
				}
			})
		}

		t.Run(mode.name+"/banner", func(t *testing.T) {
			v := NewAgentView("S1", "session")
			start := ui.Event{Kind: ui.KindSessionStart, Posture: mode.posture, Model: "m", Degraded: standing}
			v.Apply(start)
			buf := render.NewBuffer(100, 1)
			rect := render.Rect{W: 100, H: 1}
			DrawStatusBar(buf, rect, unicodeDark(), v.Status, 0, nil, false)
			if got := rectString(buf, rect); !strings.Contains(got, mode.posture) {
				t.Errorf("status bar does not name the mode %q: %q", mode.posture, got)
			}
			s := NewScrollback()
			s.Append(start)
			if got := strings.Join(renderAllRows(s, unicodeDark(), 100), "\n"); !strings.Contains(got, mode.posture) {
				t.Errorf("banner does not name the mode %q:\n%s", mode.posture, got)
			}
		})
	}
}

// The line after a turn can be long, and its end is what says that hard rules
// were off: a narrow window must not cut it.
func TestLineAfterTheTurnIsNotCut(t *testing.T) {
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindReport, Text: "5 of 5 tool call(s) were allowed but not on the rules alone; hard rules were off, so Manvi did not check whether one would have refused these calls"})
	got := strings.Join(strings.Fields(strings.Join(renderAllRows(s, unicodeDark(), 60), " ")), " ")
	if !strings.Contains(got, "would have refused these calls") {
		t.Errorf("cut: %q", got)
	}
}
