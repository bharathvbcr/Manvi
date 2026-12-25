package tui

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Only combine the standing posture marker, soft advisory decisions and the
// same unexpected missing check said again. That last group is never routine:
// its first row stays pinned, in full and with the count, and a check whose
// wording differs at all keeps its own. Grants, hard denials and other
// qualifications always retain their own rows, even if the command also failed.
type workGroup struct {
	agent, rule, demoted string
	degraded             string // the exact wording of the missing checks
	unchecked, failure   bool
}

// unrunOnly reports a decision with nothing in it but unexpected missing checks.
func unrunOnly(ev ui.Event) bool {
	return ev.Kind == ui.KindPolicy && len(ev.Degraded) > 0 && !ui.IsOnlyHardRulesDisabled(ev.Degraded) &&
		(ev.QualificationKind == "" || ev.QualificationKind == ui.QualificationDegraded) &&
		ev.Rule == "" && ev.Severity == "" && ev.GrantID == "" && ev.Demoted == "" &&
		len(ev.Weakened) == 0 && !ev.IsError && strings.TrimSpace(ev.Text) == ""
}

func (e *Entry) group() workGroup {
	ev := e.Event
	if ev.Kind == ui.KindToolResult && ev.IsError && !ev.Qualified() && ev.Rule == "" && ev.Severity == "" && strings.HasPrefix(ev.Text, "exit code ") {
		tool := ev.Tool
		if e.call != nil {
			tool = e.call.Event.Tool
		}
		if strings.TrimPrefix(tool, toolPrefix) == "exec_command" {
			return workGroup{agent: ev.Agent, failure: true}
		}
	}
	if unrunOnly(ev) {
		return workGroup{agent: ev.Agent, degraded: strings.Join(visibleDegraded(ev), "\x00")}
	}
	if ev.Kind != ui.KindPolicy || ev.IsError || ev.GrantID != "" || len(ev.Weakened) > 0 {
		return workGroup{}
	}
	if ev.QualificationKind != "" && ev.QualificationKind != ui.QualificationPosture {
		return workGroup{}
	}
	if ev.Severity != "" && ev.Severity != "soft" {
		return workGroup{}
	}
	if len(ev.Degraded) > 0 && !ui.IsOnlyHardRulesDisabled(ev.Degraded) {
		return workGroup{}
	}
	if ev.Demoted == "" && (len(ev.Degraded) == 0 || ev.Rule != "") {
		return workGroup{}
	}
	return workGroup{agent: ev.Agent, rule: ev.Rule, demoted: ev.Demoted, unchecked: len(ev.Degraded) > 0}
}

// routinePolicy reports a decision that only restates the session's posture.
func (e *Entry) routinePolicy() bool {
	g := e.group()
	return g != (workGroup{}) && !g.failure && g.degraded == ""
}

type workCount struct{ first, total int }

// A paired result can carry its call when only decisions separated them.
// Cross-agent and unmatched calls keep their own positions.
func (e *Entry) combinedStart() bool {
	return e.result != nil && e.result.under && !e.result.absorbed && !isEntryPinned(e) && !e.result.Event.Qualified() && e.result.Foldable
}

// visibleWork is shared by row layout and keyboard navigation. Unfolded
// members stay reachable individually, including direct search hits.
func (s *Scrollback) visibleWork(i int, expanded bool, count workCount) bool {
	e := s.entries[i]
	if e.absorbed {
		return false
	}
	if !expanded && i != count.first && e.group().degraded != "" {
		return false
	}
	if s.Verbosity == VerbosityVerbose {
		return expanded || isEntryPinned(e)
	}
	if !expanded && !isEntryPinned(e) {
		return false
	}
	if e.combinedStart() {
		return false
	}
	if count.total == 0 {
		return true
	}
	if group := e.group(); group.failure || group.degraded != "" && !expanded {
		return expanded || i == count.first
	}
	return expanded && (i == count.first || !e.Folded)
}

// Only trust the structured guard operation for the distinction between a
// detected credential and a scan that could not run. Leave the raw event intact.
func (e *Entry) diagnosticTitle() string {
	text := e.Event.Text
	line, _, _ := strings.Cut(text, "\n")
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "[") && (len(line) > 128<<10 || jsontext.Value(line).IsValid()) {
		return "Diagnostic details"
	}
	if !strings.HasPrefix(line, "{") {
		return render.TruncateWidth(summaryBody(text, 120), 120, "…")
	}
	var d struct {
		Operation string `json:"operation"`
		Reason    string `json:"reason"`
		Manual    bool   `json:"manual_intervention"`
	}
	if len(line) > 128<<10 || json.Unmarshal([]byte(line), &d) != nil {
		return "Diagnostic details"
	}
	title := "Diagnostic details"
	switch d.Operation {
	case "ref_changed_between_calls":
		title = "Credential detected in a ref updated between calls"
	case "shell_commit":
		title = "Credential detected in a commit"
	case "shell_ref_unscanned", "ref_unscanned_between_calls":
		title = "Ref scan incomplete"
	default:
		if d.Reason != "" {
			// Decoded here, after the event was cleaned as text.
			title = render.TruncateWidth(summaryBody(ui.CleanText(e.secrets, d.Reason), 120), 120, "…")
		}
	}
	if d.Manual {
		title = "Needs manual action · " + title
	}
	return title
}

func commandText(e *Entry) string {
	if e.call == nil || strings.TrimPrefix(e.call.Event.Tool, toolPrefix) != "exec_command" {
		return ""
	}
	args := callArgs(e.call.Event)
	for _, key := range []string{"command", "cmd"} {
		if cmd, ok := args[key].(string); ok && cmd != "" {
			return cmd
		}
	}
	return ""
}

// Search the actual command on the result row, including flags omitted
// from the compact label. The paired call is immutable after insertion.
func (e *Entry) searchCommand() string {
	if e.lowerCommand == nil {
		text := strings.ToLower(commandText(e))
		e.lowerCommand = &text
	}
	return *e.lowerCommand
}

func commandLabel(cmd string) string {
	if strings.HasPrefix(cmd, "ssh ") && len(cmd) <= 32<<10 {
		if items := commandsFromBlocks([]codeBlock{{Lang: "bash", Code: cmd}}); len(items) == 1 {
			return items[0].Label
		}
	}
	return oneLine(cmd)
}

// caveatRows draws a decision that has no words of its own: its qualifications
// are the headline, where a blank one stood above them. A total above one is
// how many calls the row stands for. The fold mark is drawn only when unfolding
// shows something more, which with others behind the row it does.
func (e *Entry) caveatRows(th Theme, body, total int, others bool) ([]render.Line, []rowMeta) {
	g := th.Glyphs()
	lead, suffix := "", ""
	if e.Foldable && e.Folded && (others || verboseDegraded(visibleDegraded(e.Event))) {
		lead = g.Collapsed + " "
	}
	if total > 1 {
		suffix = fmt.Sprintf(" ×%d", total)
	}
	hang := render.StringWidth(lead)
	room := body - hang
	if e.Event.Agent != "" {
		// finishRow puts the agent's name on the first row.
		room -= render.StringWidth("[" + e.Event.Agent + "] ")
	}
	room = max(1, room)
	var rows []render.Line
	meta := []rowMeta{}
	if ui.IsHardRule(e.Event.Severity) {
		rows, meta = wrapTextMeta(hardDenyLabel, room, th.Subtle())
	}
	rows, meta = e.qualifyCounted(rows, meta, th, room, suffix)
	if len(rows) == 0 {
		return e.linesAndMeta(th, body+gutter)
	}
	style := th.Status(e.Status())
	for i, l := range rows {
		rows[i] = e.finishRow(th, g, body, i, render.Styled(lead, style).Concat(l))
		meta[i].chromeCols += gutter + hang
		lead = strings.Repeat(" ", hang)
	}
	return rows, meta
}

func (e *Entry) workLines(th Theme, width int, expanded bool, count workCount) []render.Line {
	lines, _ := e.workLinesWithMeta(th, width, expanded, count)
	return lines
}

func (e *Entry) workLinesWithMeta(th Theme, width int, expanded bool, count workCount) ([]render.Line, []rowMeta) {
	ev := e.Event
	body := max(1, width-gutter)
	g := th.Glyphs()
	summary := func(text string, status StatusKind, wrap bool) ([]render.Line, []rowMeta) {
		if e.Foldable {
			text = g.Collapsed + " " + text
		}
		style := th.Status(status)
		rows := []render.Line{render.Styled(text, style).Truncate(body)}
		meta := []rowMeta{{}}
		if wrap {
			rows, meta = wrapTextMeta(text, body, style)
		}
		for i, l := range rows {
			rows[i] = e.finishRow(th, g, body, i, l)
			meta[i].chromeCols += gutter
		}
		return rows, meta
	}
	group := e.group()
	if !expanded && group.failure && count.total > 1 {
		return summary(fmt.Sprintf("%d commands failed", count.total), StatusBlock, true)
	}
	if group.degraded != "" && count.total > 1 {
		return e.caveatRows(th, body, count.total, expanded)
	}
	if !e.Folded {
		rows, meta := e.linesAndMeta(th, width)
		if ev.Kind == ui.KindToolResult && e.call != nil {
			// The raw command replaces its truncated head on expansion.
			if cmd := commandText(e); cmd != "" {
				shown, rest := capRendered(cmd)
				label := "Ran "
				if ev.IsError {
					label = "Failed · "
				}
				details, dmeta := renderPreWithMeta(label+shown, th, body, th.Base())
				if rest != "" {
					ol, om := wrapTextMeta(omittedMarker(rest), body, th.Subtle())
					details = append(details, ol...)
					dmeta = append(dmeta, om...)
				}
				for i, l := range details {
					details[i] = e.finishRow(th, g, body, i, l)
					dmeta[i].chromeCols += gutter
				}
				if !e.under && len(rows) > 0 {
					rows = rows[1:]
					meta = meta[1:]
				}
				return append(details, rows...), append(dmeta, meta...)
			}
			if e.under && e.call.combinedStart() {
				head := e.finishRow(th, g, body, 0, callLine(e.call.Event, th, callDone).Truncate(body))
				return append([]render.Line{head}, rows...), append([]rowMeta{{chromeCols: gutter}}, meta...)
			}
		}
		return rows, meta
	}
	if e.routinePolicy() {
		label := group.rule
		if label == "" {
			label = "Hard rules off"
		}
		if group.demoted != "" {
			label += " · allowed by policy"
		}
		if count.total > 1 {
			label += fmt.Sprintf(" ×%d", count.total)
		}
		return summary(label, e.Status(), false)
	}
	if ev.Qualified() && ev.Kind != ui.KindPolicy {
		return e.linesAndMeta(th, width)
	}
	switch ev.Kind {
	case ui.KindPolicy:
		label := ev.Rule
		if ui.IsHardRule(ev.Severity) || ev.Severity == "advisory" {
			label += " (" + ev.Severity + ")"
		}
		if label != "" {
			label += " · "
		}
		// Keep the decision visible and leave follow-up instructions
		// in the expanded reason. Do not split structured guard titles.
		reason := e.diagnosticTitle()
		if !strings.HasPrefix(strings.TrimSpace(ev.Text), "{") {
			if first, _, ok := strings.Cut(reason, ". "); ok {
				reason = first + "."
			}
		}
		if strings.TrimSpace(label+reason) == "" {
			return e.caveatRows(th, body, 1, false)
		}
		lines, meta := summary(label+reason, e.Status(), true)
		var notes []render.Line
		var nmeta []rowMeta
		if ui.IsHardRule(ev.Severity) {
			notes, nmeta = wrapTextMeta(hardDenyLabel, body, th.Subtle())
		}
		qLines, qMeta := e.qualifyWithMeta(notes, nmeta, th, body)
		for i, l := range qLines {
			lines = append(lines, render.Styled(gutterPad, th.Base()).Concat(l))
			m := qMeta[i]
			m.chromeCols += gutter
			meta = append(meta, m)
		}
		return lines, meta
	case ui.KindToolResult:
		cmd := commandText(e)
		if ev.IsError {
			label := e.diagnosticTitle()
			if group.failure {
				label, _, _ = strings.Cut(firstLine(ev.Text), " (took ")
				if cmd != "" {
					label += " · " + commandLabel(cmd)
				}
			}
			return summary("Failed · "+label, StatusBlock, !group.failure)
		}
		if cmd != "" {
			return summary("Ran "+commandLabel(cmd), StatusNeutral, false)
		}
		if e.call != nil {
			return summary(callLine(e.call.Event, th, callDone).Text(), StatusNeutral, false)
		}
		if ev.Tool != "" {
			return summary("Used "+ev.Tool, StatusNeutral, false)
		}
	}
	return e.linesAndMeta(th, width)
}
