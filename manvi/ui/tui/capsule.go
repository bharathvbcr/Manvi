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

	// pinned holds indices of entries whose status must remain visible even
	// when the capsule is collapsed (blocks, failures, grants, degraded, warns).
	pinned []int

	// Incremental bookkeeping maintained by Scrollback so updates cost O(1)
	// per event instead of rescanning the entire run.
	visible     int
	firstAt     time.Time
	lastAt      time.Time
	subSeen     map[string]bool
	openRunning []int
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
	cap := newWorkCapsule(start)
	for i := start; i < end; i++ {
		cap.addEntry(i, entries[i])
	}
	return *cap
}

func newWorkCapsule(start int) *workCapsule {
	return &workCapsule{
		start: start,
		end:   start,
	}
}

func (c *workCapsule) addEntry(idx int, e *Entry) {
	if idx >= c.end {
		c.end = idx + 1
	}
	ev := e.Event
	if !e.absorbed {
		c.visible++
	}
	c.recordTimestamps(e)
	if ev.Agent != "" {
		if c.subSeen == nil {
			c.subSeen = map[string]bool{}
		}
		if !c.subSeen[ev.Agent] {
			c.subSeen[ev.Agent] = true
			c.subagents = append(c.subagents, ev.Agent)
		}
	}

	// Pin any entry with a non-routine safety/error outcome or resolved
	// approval decision so collapsing can never hide a block, failure,
	// grant, demotion, unrun check, or approval verdict.
	if isEntryPinned(e) {
		c.pinned = append(c.pinned, idx)
	}

	switch ev.Kind {
	case ui.KindReasoning:
		c.thoughts++
		if e.live {
			c.openRunning = append(c.openRunning, idx)
			c.running = true
			c.runningLabel = "Thinking"
		}
	case ui.KindToolStart:
		if e.result == nil {
			c.openRunning = append(c.openRunning, idx)
			c.running = true
			c.runningLabel = doingPhrase(ev)
		}
		c.countTool(ev, e.result != nil && !e.result.Event.IsError)
	case ui.KindToolResult:
		// Unpaired tool result (no paired ToolStart).
		if e.call == nil && !e.under {
			c.other++
		}
	}
}

func (c *workCapsule) recordTimestamps(e *Entry) {
	ev := e.Event
	if ev.At.IsZero() {
		return
	}
	if c.firstAt.IsZero() || ev.At.Before(c.firstAt) {
		c.firstAt = ev.At
	}
	t := e.until
	if t.IsZero() {
		t = ev.At
	}
	if t.After(c.lastAt) {
		c.lastAt = t
	}
	if !c.firstAt.IsZero() && c.lastAt.After(c.firstAt) {
		c.duration = c.lastAt.Sub(c.firstAt)
	}
}

func (c *workCapsule) updateTimestamp(e *Entry, at time.Time) {
	if e == nil || e.Event.At.IsZero() || at.IsZero() {
		return
	}
	if at.After(c.lastAt) {
		c.lastAt = at
		if !c.firstAt.IsZero() && c.lastAt.After(c.firstAt) {
			c.duration = c.lastAt.Sub(c.firstAt)
		}
	}
}

func (c *workCapsule) onToolResult(entries []*Entry, callIdx int, res *Entry) {
	if callIdx < c.start || callIdx >= c.end || callIdx >= len(entries) {
		return
	}
	call := entries[callIdx]
	if res != nil && !res.Event.IsError {
		c.addEditSize(call.Event)
	}
	c.removeRunning(entries, callIdx)
	if call.absorbed {
		c.visible--
		c.removePinned(callIdx)
	}
}

func (c *workCapsule) onSettle(entries []*Entry, idx int) {
	c.removeRunning(entries, idx)
}

func (c *workCapsule) removeRunning(entries []*Entry, idx int) {
	removed := false
	for i := len(c.openRunning) - 1; i >= 0; i-- {
		if c.openRunning[i] == idx {
			c.openRunning = append(c.openRunning[:i], c.openRunning[i+1:]...)
			removed = true
			break
		}
	}
	if !removed {
		return
	}
	if len(c.openRunning) == 0 {
		c.running = false
		c.runningLabel = ""
		return
	}
	last := entries[c.openRunning[len(c.openRunning)-1]]
	c.running = true
	if last.Event.Kind == ui.KindReasoning {
		c.runningLabel = "Thinking"
	} else {
		c.runningLabel = doingPhrase(last.Event)
	}
}

func (c *workCapsule) removePinned(idx int) {
	for i := len(c.pinned) - 1; i >= 0; i-- {
		if c.pinned[i] == idx {
			c.pinned = append(c.pinned[:i], c.pinned[i+1:]...)
			return
		}
	}
}

func (c *workCapsule) shift(drop int) {
	c.start -= drop
	c.end -= drop
	for i := range c.pinned {
		c.pinned[i] -= drop
	}
	for i := range c.openRunning {
		c.openRunning[i] -= drop
	}
}

func (c *workCapsule) addEditSize(ev ui.Event) {
	name := strings.TrimPrefix(ev.Tool, toolPrefix)
	if name != "patch_file" && name != "write_file" {
		return
	}
	fields := callArgs(ev)
	switch name {
	case "patch_file":
		if a, r, ok := editSize(fields); ok {
			c.added += a
			c.removed += r
		}
	case "write_file":
		if content, _ := fields["content"].(string); content != "" {
			c.added += strings.Count(strings.TrimRight(content, "\n"), "\n") + 1
		}
	}
}

func (c *workCapsule) countTool(ev ui.Event, succeeded bool) {
	name := strings.TrimPrefix(ev.Tool, toolPrefix)
	switch name {
	case "read_file", "list_dir", "get_diff", "graph_context":
		c.reads++
	case "patch_file", "write_file", "delete_file":
		c.edits++
		if succeeded {
			c.addEditSize(ev)
		}
	case "exec_command":
		c.runs++
	case "grep", "find_files", "graph_query", "search_tools":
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

// headerLine renders the single-row capsule header with disclosure chevron,
// concise activity counts, diff totals, and an expand hint.
func (c *workCapsule) headerLine(th Theme, width int, expanded bool) render.Line {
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
	for _, p := range parts {
		line = line.Append(dot, th.Subtle()).Append(p, th.Muted())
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

	hint := "[Enter]"
	if expanded {
		hint = "[collapse]"
	}
	hintW := render.StringWidth(hint)
	if width >= 40 && line.Width()+2+hintW <= width {
		line = line.Pad(width-hintW, th.Base()).Append(hint, th.Subtle())
	}
	return line.Truncate(width)
}
