package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// workCapsule summarizes a contiguous run of intermediate work entries
// (thoughts, tool calls, tool results, policy decisions, sub-agent activity)
// inside a single turn so they collapse into one clean, expandable row.
//
// The harness's policy-honesty invariant is never relaxed here: any entry
// inside the run that failed, fired a policy rule, leaned on a grant, or ran
// with degraded/weakened checks stays pinned visibly beneath the collapsed
// capsule row.
type workCapsule struct {
	start int // first entry index in Scrollback.entries (inclusive)
	end   int // last entry index (exclusive)

	thoughts  int
	reads     int
	edits     int
	runs      int
	searches  int
	other     int
	added     int
	removed   int
	subagents []string

	running      bool
	runningLabel string
	duration     time.Duration

	groups                map[workGroup]workCount
	unchecked, advisories int
}

func isSafetyPinnedStatus(st StatusKind) bool {
	return st == StatusBlock || st == StatusGranted || st == StatusDegraded || st == StatusWarn
}

// isEntryPinned reports whether an entry must remain visible even when its
// enclosing work capsule is collapsed: safety/error outcomes and resolved
// approval decisions (which keep StatusNeutral so answered questions are not
// miscoloured as grants).
func isEntryPinned(e *Entry) bool {
	if e == nil || e.absorbed {
		return false
	}
	if e.Event.Kind == ui.KindApprovalDone {
		return true
	}
	return isSafetyPinnedStatus(e.Status())
}

func isWorkEntry(k ui.Kind) bool {
	switch k {
	case ui.KindReasoning, ui.KindToolStart, ui.KindToolResult,
		ui.KindPolicy, ui.KindApproval, ui.KindApprovalDone:
		return true
	}
	return false
}

// workEntry reports whether an entry may be gathered into a work capsule: a
// work kind, and neither an operator-typed command nor a slash command's
// call or result, whose output the operator asked for and must not find
// summarised away.
func workEntry(e *Entry) bool {
	return e != nil && isWorkEntry(e.Event.Kind) && !e.operator && !isSlashCommand(e)
}

// isSlashCommand reports whether e is an operator-invoked slash command
// (KindToolStart or its paired/named KindToolResult with a "/" tool prefix).
// Slash-command output is a direct answer to the operator, never intermediate
// model work, so it opens unfolded and is excluded from collapsed work capsules.
func isSlashCommand(e *Entry) bool {
	if e == nil {
		return false
	}
	switch e.Event.Kind {
	case ui.KindToolStart:
		return strings.HasPrefix(e.Event.Tool, "/")
	case ui.KindToolResult:
		return strings.HasPrefix(e.Event.Tool, "/") || (e.call != nil && strings.HasPrefix(e.call.Event.Tool, "/"))
	}
	return false
}

// buildWorkCapsule inspects entries[start:end] and computes its summary stats
// and safety-pinned rows.
func buildWorkCapsule(entries []*Entry, start, end int) workCapsule {
	cap := workCapsule{start: start, end: end}
	var firstAt, lastAt time.Time
	subSeen := map[string]bool{}

	for i := start; i < end; i++ {
		e := entries[i]
		ev := e.Event
		if !ev.At.IsZero() {
			if firstAt.IsZero() || ev.At.Before(firstAt) {
				firstAt = ev.At
			}
			t := e.until
			if t.IsZero() {
				t = ev.At
			}
			if t.After(lastAt) {
				lastAt = t
			}
		}
		if ev.Agent != "" && !subSeen[ev.Agent] {
			subSeen[ev.Agent] = true
			cap.subagents = append(cap.subagents, ev.Agent)
		}

		if group := e.group(); group != (workGroup{}) && !e.absorbed {
			if cap.groups == nil {
				cap.groups = make(map[workGroup]workCount)
			}
			count := cap.groups[group]
			if count.total == 0 {
				count.first = i
			}
			count.total++
			cap.groups[group] = count
			if group.unchecked || group.degraded != "" {
				cap.unchecked++
			} else if group.demoted != "" {
				cap.advisories++
			}
		}

		switch ev.Kind {
		case ui.KindReasoning:
			if e.discarded {
				break
			}
			cap.thoughts++
			if e.live {
				cap.running = true
				cap.runningLabel = "Thinking"
			}
		case ui.KindToolStart:
			if e.result == nil {
				cap.running = true
				cap.runningLabel = doingPhrase(ev)
			}
			cap.countTool(e, e.result != nil && !e.result.Event.IsError)
		case ui.KindToolResult:
			// Unpaired tool result (no paired ToolStart).
			if e.call == nil && !e.under {
				cap.other++
			}
		}
	}
	if !firstAt.IsZero() && lastAt.After(firstAt) {
		cap.duration = lastAt.Sub(firstAt)
	}
	return cap
}

func (c *workCapsule) countTool(e *Entry, succeeded bool) {
	name := strings.TrimPrefix(e.Event.Tool, toolPrefix)
	switch name {
	case "read_file", "list_dir", "get_diff", "graph_context",
		"dev_inspect", "policy_check_write", "policy_check_command",
		"get_gaps", "get_next_actions", "list_artifacts", "get_task", "next_task":
		c.reads++
	case "patch_file", "write_file", "delete_file", "create_artifact", "update_artifact":
		c.edits++
		if succeeded {
			added, removed := e.editStats(name)
			c.added += added
			c.removed += removed
		}
	case "exec_command", "pr_sync", "pr_cluster", "pr_plan", "pr_execute":
		c.runs++
	case "grep", "find_files", "graph_query", "search_tools",
		"code", "code_extended", "code_dead":
		c.searches++
	case "spawn_subagents", "invoke_subagent":
		// Subagents are counted in c.subagents; keep tool count clean if none forwarded yet.
		if len(c.subagents) == 0 {
			c.other++
		}
	default:
		if strings.HasPrefix(name, "git_") {
			c.runs++
		} else {
			c.other++
		}
	}
}

// visibleCount reports how many non-absorbed entries this capsule represents.
func (c *workCapsule) visibleCount(entries []*Entry) int {
	n := 0
	for i := c.start; i < c.end; i++ {
		if !entries[i].absorbed {
			n++
		}
	}
	return n
}

func (c *workCapsule) warningCounts(th Theme) render.Line {
	dot := " " + th.Glyphs().Dot + " "
	var warnings render.Line
	if c.unchecked > 0 {
		warnings = warnings.Append(dot, th.Subtle()).Append(fmt.Sprintf("%d unchecked", c.unchecked), th.Status(StatusDegraded))
	}
	if c.advisories > 0 {
		warnings = warnings.Append(dot, th.Subtle()).Append(fmt.Sprintf("%d advisory", c.advisories), th.Status(StatusGranted))
	}
	return warnings
}

// Keep both disclosure counts intact in split panes. Continuation rows
// belong to the same clickable header and keyboard stop.
func (c workCapsule) headerRows(th Theme, width int, expanded, selected, hovered, verbose bool) []render.Line {
	warnings := c.warningCounts(th)
	if len(warnings) == 0 || warnings.Width()+10 <= width {
		return []render.Line{c.headerLine(th, width, expanded, selected, hovered, verbose)}
	}
	c.advisories, c.unchecked = 0, 0
	rows := []render.Line{c.headerLine(th, width, expanded, selected, hovered, verbose)}
	return append(rows, warnings[1:].Wrap(width)...)
}

// headerLine renders the single-row capsule header with disclosure chevron,
// concise activity counts, diff totals, and an expand hint when the header is
// selected, hovered, or transcript verbosity is Verbose.
func (c *workCapsule) headerLine(th Theme, width int, expanded, selected, hovered, verbose bool) render.Line {
	g := th.Glyphs()
	chev := g.Collapsed
	if expanded {
		chev = g.Expanded
	}
	chevStyle := th.Subtle()
	if c.running {
		chev = g.Tool
		chevStyle = render.Style{Fg: th.Accent, Bg: th.Bg, Attrs: render.Bold}
	}

	line := render.Styled(chev+"  ", chevStyle)
	verb := "Worked"
	if c.running {
		verb = "Working"
		if c.runningLabel != "" {
			verb = c.runningLabel
		}
	}
	if !c.running && c.duration >= time.Second {
		verb += " " + shortDuration(c.duration)
	}
	line = line.Append(verb, th.Muted().With(render.Bold))

	var parts []string
	plural := func(n int, sing, plur string) string {
		if n == 1 {
			return "1 " + sing
		}
		return fmt.Sprintf("%d %s", n, plur)
	}
	if c.thoughts > 0 {
		parts = append(parts, plural(c.thoughts, "thought", "thoughts"))
	}
	if c.reads > 0 {
		parts = append(parts, plural(c.reads, "read", "reads"))
	}
	if c.searches > 0 {
		parts = append(parts, plural(c.searches, "search", "searches"))
	}
	if c.edits > 0 {
		parts = append(parts, plural(c.edits, "edit", "edits"))
	}
	if c.runs > 0 {
		parts = append(parts, plural(c.runs, "cmd", "cmds"))
	}
	if len(c.subagents) > 0 {
		parts = append(parts, plural(len(c.subagents), "subagent", "subagents"))
	}
	if c.other > 0 {
		parts = append(parts, plural(c.other, "tool", "tools"))
	}

	dot := " " + g.Dot + " "
	warnings := c.warningCounts(th)
	for _, p := range parts {
		if len(warnings) > 0 && line.Width()+render.StringWidth(dot+p)+warnings.Width() > width {
			break
		}
		line = line.Append(dot, th.Subtle()).Append(p, th.Muted())
	}
	if len(warnings) > 0 {
		line = line.Truncate(max(1, width-warnings.Width())).Concat(warnings)
	}
	if c.added > 0 || c.removed > 0 {
		line = line.Append(" (", th.Subtle())
		if c.added > 0 {
			line = line.Append("+"+groupDigits(c.added), render.Style{Fg: th.Success, Bg: th.Bg})
		}
		if c.added > 0 && c.removed > 0 {
			line = line.Append(" ", th.Subtle())
		}
		if c.removed > 0 {
			line = line.Append("-"+groupDigits(c.removed), render.Style{Fg: th.Danger, Bg: th.Bg})
		}
		line = line.Append(")", th.Subtle())
	}

	if selected || hovered || verbose {
		hint := "[Enter]"
		if expanded {
			hint = "[collapse]"
		}
		hintW := render.StringWidth(hint)
		if width >= 40 && line.Width()+2+hintW <= width {
			line = line.Pad(width-hintW, th.Base()).Append(hint, th.Subtle())
		}
	}
	return line.Truncate(width)
}
