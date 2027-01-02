package tui

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// InspectorTab selects which view the right-hand Inspector Drawer displays.
type InspectorTab int

const (
	TabThink InspectorTab = iota
	TabSteps
	TabDiffs
	TabInfo
	inspectorTabCount
)

// inspectorMinWidth is the narrowest terminal width that splits side-by-side
// with the Inspector Drawer. Below this width (down to inspectorModalMinWidth),
// the Inspector opens as a centered modal overlay instead, so the main
// conversation never gets cramped.
const (
	inspectorMinWidth      = 116
	inspectorModalMinWidth = 28
)

// Inspector is the toggleable right-hand Adaptive Workbench drawer (Ctrl+B).
//
// It gives power users a single dedicated place for:
//   - Live regenerating thinking (without wasting main transcript space)
//   - Current turn steps and nested sub-agent activity
//   - Synthesized diffs of files modified in this session
//   - DevCouncil posture, task, and token/cost breakdown
type Inspector struct {
	Open bool
	Tab  InspectorTab

	// modal is true only when the operator explicitly opened the Inspector on a
	// terminal narrower than inspectorMinWidth. It is never set automatically
	// on resize, and clears when widening to >= inspectorMinWidth.
	modal bool

	// thoughtIdx selects which reasoning step to display in TabThink; -1 means
	// follow the latest thought automatically (regenerating in place).
	thoughtIdx int
	// diffIdx selects which edited file to preview in TabDiffs; -1 means latest.
	diffIdx int
	// agentIdx selects which sub-agent header is focused in TabSteps.
	agentIdx int
	// scroll is the vertical row scroll offset inside the active tab body.
	scroll int
	// followThink pins TabThink to the bottom while a live thought streams;
	// scrolling up disables it until the operator scrolls back to the bottom
	// or changes thought/tab.
	followThink bool
	// thinkMaxScroll records the last rendered bottom offset in TabThink.
	thinkMaxScroll int
	// collapsedAgents tracks which sub-agent sections are collapsed in TabSteps.
	collapsedAgents map[string]bool

	// Recorded geometry from the last Draw pass for mouse hit-testing.
	rect         render.Rect
	tabRects     [inspectorTabCount]render.Rect
	prevBtn      render.Rect
	nextBtn      render.Rect
	copyBtn      render.Rect
	closeBtn     render.Rect
	bodyRect     render.Rect
	bodyRows     []rowRef
	bodyScroll   int
	bodyContentW int
	sel          TextSelection
	dragX        int
	dragY        int
	fileRects    []inspectorItemRect
	agentRects   []inspectorAgentRect
	cache        inspectorCache
}

type inspectorItemRect struct {
	idx  int
	rect render.Rect
}

type inspectorAgentRect struct {
	idx   int
	agent string
	rect  render.Rect
}

type inspectorEdit struct {
	edit    fileEdit
	pending bool
	status  StatusKind
}

type inspectorCache struct {
	view        *AgentView
	entryCount  int
	dropped     int
	lastEntry   *Entry
	lastTextLen int
	lastLive    bool
	lastResult  *Entry
	thoughts    []*Entry
	edits       []inspectorEdit

	thinkEntry   *Entry
	thinkSecrets *credentials.Scrubber
	thinkLen     int
	thinkWidth   int
	thinkTheme   string
	thinkUnicode bool
	// thinkStart is where in the text the rows begin, which is past its head
	// only for a live thought over the cap; see liveWindowStart.
	thinkStart int
	thinkLive  bool
	// thinkPrefix is the newline-terminated head of the reasoning text whose
	// rendered rows are already in thinkLines[:thinkPrefixCount], and thinkMD
	// is the mdState checkpoint at the end of thinkPrefix so a streamed delta
	// only re-renders the unterminated tail.
	thinkPrefix      string
	thinkPrefixCount int
	thinkMD          mdState
	thinkLines       []render.Line
	thinkMeta        []rowMeta

	diffEntry   int
	diffDropped int
	diffPending bool
	diffStatus  StatusKind
	diffWidth   int
	diffTheme   string
	diffUnicode bool
	diffLines   []render.Line
	diffMeta    []rowMeta
}

// NewInspector creates a closed inspector following the latest thought/diff.
func NewInspector() *Inspector {
	return &Inspector{
		thoughtIdx:      -1,
		diffIdx:         -1,
		followThink:     true,
		collapsedAgents: map[string]bool{},
	}
}

// Toggle opens or closes the drawer.
func (ins *Inspector) Toggle() {
	ins.Open = !ins.Open
	if !ins.Open {
		ins.modal = false
	}
	ins.scroll = 0
	ins.followThink = true
	ins.sel.Clear()
}

// SetTab switches the active inspector tab and resets its scroll offset.
func (ins *Inspector) SetTab(tab InspectorTab) {
	if tab < 0 || tab >= inspectorTabCount {
		return
	}
	ins.Tab = tab
	ins.scroll = 0
	ins.followThink = true
	ins.sel.Clear()
}

// NextTab cycles to the next or previous tab.
func (ins *Inspector) NextTab(delta int) {
	n := int(inspectorTabCount)
	ins.Tab = InspectorTab((int(ins.Tab) + delta + n) % n)
	ins.scroll = 0
	ins.followThink = true
	ins.sel.Clear()
}

// ScrollBy scrolls the drawer body by delta rows.
func (ins *Inspector) ScrollBy(delta int) {
	if ins.Tab == TabThink && delta < 0 && ins.followThink {
		if ins.scroll > ins.thinkMaxScroll {
			ins.scroll = ins.thinkMaxScroll
		}
		ins.followThink = false
	}
	ins.scroll += delta
	if ins.scroll < 0 {
		ins.scroll = 0
	}
	if ins.Tab == TabThink && delta > 0 && ins.scroll >= ins.thinkMaxScroll {
		ins.scroll = ins.thinkMaxScroll
		ins.followThink = true
	}
}

// Contains reports whether (x, y) lies inside the last drawn drawer rect.
func (ins *Inspector) Contains(x, y int) bool {
	return ins != nil && ins.Open && !ins.rect.Empty() && ins.rect.Contains(x, y)
}

// StepThought moves between reasoning steps in TabThink.
func (ins *Inspector) StepThought(delta int, total int) {
	if total <= 0 {
		return
	}
	cur := ins.thoughtIdx
	if cur < 0 || cur >= total {
		cur = total - 1
	}
	cur += delta
	if cur < 0 {
		cur = 0
	}
	if cur >= total-1 {
		ins.thoughtIdx = -1 // back to following latest
	} else {
		ins.thoughtIdx = cur
	}
	ins.scroll = 0
	ins.followThink = ins.thoughtIdx < 0
	ins.sel.Clear()
}

// StepDiff moves between file edits in TabDiffs.
func (ins *Inspector) StepDiff(delta int, total int) {
	if total <= 0 {
		return
	}
	cur := ins.diffIdx
	if cur < 0 || cur >= total {
		cur = total - 1
	}
	next := cur + delta
	if next < 0 {
		next = 0
	}
	if next >= total {
		next = total - 1
	}
	if next != cur {
		ins.scroll = 0
		ins.sel.Clear()
	}
	if next >= total-1 {
		ins.diffIdx = -1
	} else {
		ins.diffIdx = next
	}
}

// StepAgent moves the focused sub-agent cursor in TabSteps.
func (ins *Inspector) StepAgent(delta int, total int) {
	if total <= 0 {
		ins.agentIdx = 0
		return
	}
	cur := ins.agentIdx
	if cur < 0 {
		cur = 0
	}
	if cur >= total {
		cur = total - 1
	}
	cur += delta
	if cur < 0 {
		cur = 0
	}
	if cur >= total {
		cur = total - 1
	}
	ins.agentIdx = cur
}

// stepSubagentsOf returns the ordered sub-agent names present in the latest turn.
func stepSubagentsOf(entries []*Entry) []string {
	turnStart := 0
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Event.Kind == ui.KindTurnStart {
			turnStart = i + 1
			break
		}
	}
	seen := map[string]bool{}
	var order []string
	for i := turnStart; i < len(entries); i++ {
		e := entries[i]
		if e.absorbed || !workEntry(e) || e.Event.Agent == "" {
			continue
		}
		if !seen[e.Event.Agent] {
			seen[e.Event.Agent] = true
			order = append(order, e.Event.Agent)
		}
	}
	return order
}

// ToggleFocusedAgent toggles the fold state of the currently focused sub-agent
// in TabSteps, clamping agentIdx safely if sub-agents disappeared.
func (ins *Inspector) ToggleFocusedAgent(entries []*Entry) {
	subOrder := stepSubagentsOf(entries)
	if len(subOrder) == 0 {
		ins.agentIdx = 0
		return
	}
	if ins.agentIdx < 0 {
		ins.agentIdx = 0
	}
	if ins.agentIdx >= len(subOrder) {
		ins.agentIdx = len(subOrder) - 1
	}
	ins.ToggleAgent(subOrder[ins.agentIdx])
}

func hasThoughtContent(e *Entry) bool {
	if e == nil || e.Event.Kind != ui.KindReasoning || e.discarded {
		return false
	}
	return strings.TrimSpace(e.text()) != "" || e.Event.ReasoningState != ""
}

func thoughtPlaceholder(e *Entry) string {
	if e == nil || e.Event.Kind != ui.KindReasoning || strings.TrimSpace(e.text()) != "" {
		return ""
	}
	switch e.Event.ReasoningState {
	case ui.ReasoningRedacted:
		if e.live {
			return "Thinking (redacted by provider)…"
		}
		return "Thinking trace redacted by provider."
	case ui.ReasoningOmitted:
		if e.live {
			return "Thinking (trace omitted by provider)…"
		}
		return "Thinking trace omitted by provider."
	case ui.ReasoningStarted:
		if e.live {
			return "Thinking…"
		}
		// Its end never came: the stream broke off or was stopped.
		return "Thinking was cut off before any trace arrived."
	default:
		return ""
	}
}

// thoughtsOf collects every non-discarded reasoning entry from the transcript.
func thoughtsOf(entries []*Entry) []*Entry {
	var out []*Entry
	for _, e := range entries {
		if hasThoughtContent(e) {
			out = append(out, e)
		}
	}
	return out
}

func cleanEditPath(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

func entryPath(fields map[string]any) string {
	path, _ := fields["path"].(string)
	if path == "" {
		path, _ = fields["file_path"].(string)
	}
	return path
}

// priorFileContent walks backward from beforeIdx in entries to find the latest
// full-file read_file result or write_file content for targetPath.
func priorFileContent(entries []*Entry, beforeIdx int, targetPath string) (string, bool) {
	want := cleanEditPath(targetPath)
	if want == "" {
		return "", false
	}
	for j := beforeIdx - 1; j >= 0; j-- {
		e := entries[j]
		if e.Event.Kind != ui.KindToolStart || e.result == nil || e.result.Event.IsError {
			continue
		}
		name := strings.TrimPrefix(e.Event.Tool, toolPrefix)
		if name != "read_file" && name != "write_file" && name != "delete_file" {
			continue
		}
		fields := callArgs(e.Event)
		if cleanEditPath(entryPath(fields)) != want {
			continue
		}
		switch name {
		case "write_file":
			if content, ok := fields["content"].(string); ok {
				return content, true
			}
		case "read_file":
			if intField(fields, "offset") == 0 && intField(fields, "limit") == 0 {
				return e.result.text(), true
			}
		case "delete_file":
			return "", false
		}
	}
	return "", false
}

func enrichFileEdit(ed fileEdit, entries []*Entry, entryIdx int) fileEdit {
	switch ed.Tool {
	case "write_file":
		if prior, ok := priorFileContent(entries, entryIdx, ed.Path); ok {
			ed.Before = prior
			ed.HasBaseline = true
			ed.Added, ed.Removed = opsLineCounts(computeLineDiff(ed.Before, ed.After))
		}
	case "delete_file":
		if prior, ok := priorFileContent(entries, entryIdx, ed.Path); ok {
			ed.Before = prior
			ed.HasBaseline = true
			ed.Removed = countLines(prior)
		}
	}
	return ed
}

// editsOf collects every succeeded file edit from the transcript.
// Calls with no result yet (pending approval/blocked) are excluded so callers
// never treat an unapplied edit as applied.
func editsOf(entries []*Entry) []fileEdit {
	var out []fileEdit
	for i, e := range entries {
		if e.Event.Kind != ui.KindToolStart || e.result == nil || e.result.Event.IsError {
			continue
		}
		if ed, ok := extractFileEdit(e.Event, i); ok {
			out = append(out, enrichFileEdit(ed, entries, i))
		}
	}
	return out
}

func inspectorEditsOf(entries []*Entry) []inspectorEdit {
	var out []inspectorEdit
	for i, e := range entries {
		if e.Event.Kind != ui.KindToolStart {
			continue
		}
		if e.result != nil && e.result.Event.IsError {
			continue
		}
		ed, ok := extractFileEdit(e.Event, i)
		if !ok {
			continue
		}
		ed = enrichFileEdit(ed, entries, i)
		ie := inspectorEdit{edit: ed}
		if e.result == nil {
			ie.pending = true
			ie.status = StatusWarn
		} else {
			ie.status = e.result.Status()
		}
		out = append(out, ie)
	}
	return out
}

func (ins *Inspector) cachedData(v *AgentView, entries []*Entry) ([]*Entry, []inspectorEdit) {
	var last *Entry
	var lastTextLen int
	var lastLive bool
	var lastResult *Entry
	if n := len(entries); n > 0 {
		last = entries[n-1]
		if last.Event.Kind == ui.KindReasoning {
			lastTextLen = last.Body.Len()
			lastLive = last.live
		}
		lastResult = last.result
	}
	dropped := 0
	if v != nil && v.Scroll != nil {
		dropped = v.Scroll.Dropped()
	}
	c := &ins.cache
	if c.view == v &&
		c.entryCount == len(entries) &&
		c.dropped == dropped &&
		c.lastEntry == last &&
		c.lastLive == lastLive &&
		c.lastResult == lastResult {
		if c.lastTextLen == lastTextLen {
			return c.thoughts, c.edits
		}
		// Growing a tail KindReasoning entry never alters edits and can only
		// append the entry to thoughts once it gains its first non-whitespace
		// rune; skip rescanning the full transcript and re-parsing prior edits.
		if last != nil && last.Event.Kind == ui.KindReasoning {
			if len(c.thoughts) > 0 && c.thoughts[len(c.thoughts)-1] == last {
				c.lastTextLen = lastTextLen
				return c.thoughts, c.edits
			}
			if hasThoughtContent(last) {
				c.thoughts = append(c.thoughts, last)
			}
			c.lastTextLen = lastTextLen
			return c.thoughts, c.edits
		}
	}
	c.view = v
	c.entryCount = len(entries)
	c.dropped = dropped
	c.lastEntry = last
	c.lastTextLen = lastTextLen
	c.lastLive = lastLive
	c.lastResult = lastResult
	c.thoughts = thoughtsOf(entries)
	c.edits = inspectorEditsOf(entries)
	return c.thoughts, c.edits
}

// CopyContent returns the copyable text for the inspector's current tab.
func (ins *Inspector) CopyContent(v *AgentView) (label, text string) {
	if v == nil {
		return "", ""
	}
	entries := v.Scroll.Entries()
	switch ins.Tab {
	case TabThink:
		ts := thoughtsOf(entries)
		if len(ts) == 0 {
			return "", ""
		}
		idx := ins.thoughtIdx
		if idx < 0 || idx >= len(ts) {
			idx = len(ts) - 1
		}
		return "thinking step", ts[idx].text()
	case TabDiffs:
		eds := inspectorEditsOf(entries)
		if len(eds) == 0 {
			return "", ""
		}
		idx := ins.diffIdx
		if idx < 0 || idx >= len(eds) {
			idx = len(eds) - 1
		}
		ie := eds[idx]
		prefix := "diff "
		if ie.pending {
			prefix = "proposed diff "
		}
		return prefix + sanitizeHeaderPath(ie.edit.Path), formatUnifiedDiffText(ie.edit)
	case TabSteps:
		var lines []string
		for _, e := range entries {
			if workEntry(e) && !e.absorbed {
				lines = append(lines, e.Summary(Dark(), 200).Text())
			}
		}
		return "turn steps", strings.Join(lines, "\n")
	case TabInfo:
		var b strings.Builder
		fmt.Fprintf(&b, "posture: %s\nmodel: %s\ntokens: %d in / %d out\n",
			orDash(v.Status.Posture), orDash(v.Status.Model),
			v.Status.InputTokens, v.Status.OutputTokens)
		return "session info", b.String()
	}
	return "", ""
}

// ToggleAgent collapses or expands a sub-agent section in the Steps tab.
func (ins *Inspector) ToggleAgent(agent string) {
	if agent == "" {
		return
	}
	if ins.collapsedAgents == nil {
		ins.collapsedAgents = map[string]bool{}
	}
	ins.collapsedAgents[agent] = !ins.collapsedAgents[agent]
}

// ClearSelection clears any active drag selection in the inspector body.
func (ins *Inspector) ClearSelection() { ins.sel.Clear() }

// Dragging reports whether a pointer drag selection is currently in progress.
func (ins *Inspector) Dragging() bool { return ins.sel.Dragging }

// DragSelectedText returns the currently drag-selected text inside the
// inspector body, or empty if none.
func (ins *Inspector) DragSelectedText() string {
	if !ins.sel.Active {
		return ""
	}
	return ins.sel.Extract(ins.bodyRows)
}

// BeginDrag starts a cell-level text selection inside the inspector body.
func (ins *Inspector) BeginDrag(x, y int) bool {
	if ins.bodyRect.Empty() || !ins.bodyRect.Contains(x, y) {
		ins.sel.Clear()
		return false
	}
	row := ins.bodyScroll + (y - ins.bodyRect.Y)
	if row < 0 || row >= len(ins.bodyRows) {
		ins.sel.Clear()
		return false
	}
	col := x - ins.bodyRect.X
	if col < 0 {
		col = 0
	}
	if ins.bodyContentW > 0 && col >= ins.bodyContentW {
		col = ins.bodyContentW - 1
	}
	ins.dragX, ins.dragY = x, y
	ins.sel.Begin(row, col)
	return true
}

// UpdateDrag extends a cell-level selection inside the inspector body,
// autoscrolling when dragged past the top or bottom edge.
func (ins *Inspector) UpdateDrag(x, y int) bool {
	if !ins.sel.Dragging || ins.bodyRect.Empty() || len(ins.bodyRows) == 0 {
		return false
	}
	ins.dragX, ins.dragY = x, y
	var row int
	switch {
	case y < ins.bodyRect.Y:
		ins.ScrollBy(-1)
		row = ins.scroll
	case y >= ins.bodyRect.Bottom():
		ins.ScrollBy(1)
		maxOff := max(0, len(ins.bodyRows)-ins.bodyRect.H)
		if ins.scroll > maxOff {
			ins.scroll = maxOff
		}
		row = ins.scroll + ins.bodyRect.H - 1
	default:
		row = ins.bodyScroll + (y - ins.bodyRect.Y)
	}
	if row < 0 {
		row = 0
	}
	if row >= len(ins.bodyRows) {
		row = len(ins.bodyRows) - 1
	}
	col := x - ins.bodyRect.X
	if col < 0 {
		col = 0
	}
	if ins.bodyContentW > 0 && col >= ins.bodyContentW {
		col = ins.bodyContentW - 1
	}
	return ins.sel.Update(row, col)
}

// EdgeDragging reports whether a drag selection is currently held past the top
// or bottom edge of the inspector body viewport.
func (ins *Inspector) EdgeDragging() bool {
	return ins.sel.Dragging && !ins.bodyRect.Empty() && (ins.dragY < ins.bodyRect.Y || ins.dragY >= ins.bodyRect.Bottom())
}

// TickDrag advances edge autoscroll by one row per tick while dragging past the
// inspector body viewport edge.
func (ins *Inspector) TickDrag() bool {
	if !ins.EdgeDragging() || len(ins.bodyRows) == 0 {
		return false
	}
	prevScroll := ins.scroll
	prevEndRow, prevEndCol := ins.sel.EndRow, ins.sel.EndCol
	ins.UpdateDrag(ins.dragX, ins.dragY)
	return ins.scroll != prevScroll || ins.sel.EndRow != prevEndRow || ins.sel.EndCol != prevEndCol
}

// EndDrag finishes an inspector body drag and returns the extracted plain text.
func (ins *Inspector) EndDrag() string {
	if !ins.sel.End() {
		return ""
	}
	return ins.sel.Extract(ins.bodyRows)
}

// Click handles a left click inside the drawer and returns any copy text if
// the copy button was pressed.
func (ins *Inspector) Click(x, y int, v *AgentView) (copiedLabel, copiedText string) {
	if !ins.Contains(x, y) {
		return "", ""
	}
	if !ins.closeBtn.Empty() && ins.closeBtn.Contains(x, y) {
		ins.Open = false
		ins.modal = false
		ins.sel.Clear()
		return "", ""
	}
	if !ins.copyBtn.Empty() && ins.copyBtn.Contains(x, y) && v != nil {
		ins.sel.Clear()
		return ins.CopyContent(v)
	}
	for t := InspectorTab(0); t < inspectorTabCount; t++ {
		if ins.tabRects[t].Contains(x, y) {
			ins.SetTab(t)
			return "", ""
		}
	}
	if !ins.prevBtn.Empty() && ins.prevBtn.Contains(x, y) && v != nil {
		ins.StepThought(-1, len(thoughtsOf(v.Scroll.Entries())))
		return "", ""
	}
	if !ins.nextBtn.Empty() && ins.nextBtn.Contains(x, y) && v != nil {
		ins.StepThought(1, len(thoughtsOf(v.Scroll.Entries())))
		return "", ""
	}
	for _, fr := range ins.fileRects {
		if fr.rect.Contains(x, y) {
			ins.diffIdx = fr.idx
			ins.scroll = 0
			ins.sel.Clear()
			return "", ""
		}
	}
	for _, ar := range ins.agentRects {
		if ar.rect.Contains(x, y) {
			ins.agentIdx = ar.idx
			ins.ToggleAgent(ar.agent)
			ins.sel.Clear()
			return "", ""
		}
	}
	ins.BeginDrag(x, y)
	return "", ""
}

// Draw paints the Inspector Drawer inside r, including a thin left divider.
func (ins *Inspector) Draw(b *render.Buffer, r render.Rect, th Theme, v *AgentView, focused bool) {
	ins.rect = render.Rect{}
	ins.prevBtn = render.Rect{}
	ins.nextBtn = render.Rect{}
	ins.copyBtn = render.Rect{}
	ins.closeBtn = render.Rect{}
	ins.bodyRect = render.Rect{}
	ins.bodyRows = nil
	ins.fileRects = ins.fileRects[:0]
	ins.agentRects = ins.agentRects[:0]
	for i := range ins.tabRects {
		ins.tabRects[i] = render.Rect{}
	}
	if !ins.Open || r.Empty() || r.W < 24 || v == nil {
		return
	}
	ins.rect = r

	g := th.Glyphs()
	var inner render.Rect
	if ins.modal {
		b.Fill(r, ' ', th.Base())
		inner = r.Pad(0, 1, 0, 0)
	} else {
		// Left vertical rule separating transcript from drawer.
		divider, pane := r.SplitLeft(1)
		divColor := th.ruleColor()
		if focused {
			divColor = th.Accent
		}
		divStyle := render.Style{Fg: divColor, Bg: th.Bg}
		for y := divider.Y; y < divider.Bottom(); y++ {
			b.SetString(divider.X, y, g.VBar, divStyle)
		}

		b.Fill(pane, ' ', th.Base())
		inner = pane.Pad(0, 1, 0, 1)
	}
	if inner.Empty() {
		return
	}

	entries := v.Scroll.Entries()
	thoughts, edits := ins.cachedData(v, entries)

	// Tab strip at top of drawer.
	tabRow, body := inner.SplitTop(1)
	sepRow, body := body.SplitTop(1)

	labels := [inspectorTabCount]string{
		"Think",
		"Steps",
		fmt.Sprintf("Diffs(%d)", len(edits)),
		"Info",
	}
	if len(edits) == 0 {
		labels[TabDiffs] = "Diffs"
	}

	cx := tabRow.X
	for t := InspectorTab(0); t < inspectorTabCount; t++ {
		lbl := " " + labels[t] + " "
		w := render.StringWidth(lbl)
		if cx+w > tabRow.Right()-6 {
			break
		}
		st := th.Subtle()
		if t == ins.Tab {
			st = th.Strong()
			if !th.monochrome() {
				st.Fg = th.Accent
			}
		}
		render.Styled(lbl, st).Draw(b, cx, tabRow.Y)
		ins.tabRects[t] = render.Rect{X: cx, Y: tabRow.Y, W: w, H: 1}
		cx += w + 1
	}

	closeLbl := "[" + g.Close + "]"
	closeW := render.StringWidth(closeLbl)
	closeX := tabRow.Right() - closeW
	if closeX >= cx {
		render.Styled(closeLbl, th.Subtle()).Draw(b, closeX, tabRow.Y)
		ins.closeBtn = render.Rect{X: closeX, Y: tabRow.Y, W: closeW, H: 1}
		for _, copyLbl := range []string{"[copy]", "[c]"} {
			copyW := render.StringWidth(copyLbl)
			copyX := closeX - 1 - copyW
			if copyX >= cx {
				render.Styled(copyLbl, th.Subtle()).Draw(b, copyX, tabRow.Y)
				ins.copyBtn = render.Rect{X: copyX, Y: tabRow.Y, W: copyW, H: 1}
				break
			}
		}
	}

	render.Styled(strings.Repeat(g.HBar, sepRow.W), render.Style{Fg: th.ruleColor(), Bg: th.Bg}).
		Draw(b, sepRow.X, sepRow.Y)

	if body.Empty() {
		return
	}

	switch ins.Tab {
	case TabThink:
		ins.drawThinkTab(b, body, th, thoughts)
	case TabSteps:
		ins.drawStepsTab(b, body, th, entries)
	case TabDiffs:
		ins.drawDiffsTab(b, body, th, edits, v.Status.WorkspaceRoot)
	case TabInfo:
		ins.drawInfoTab(b, body, th, v, entries)
	}
}

func (ins *Inspector) drawThinkTab(b *render.Buffer, r render.Rect, th Theme, thoughts []*Entry) {
	if len(thoughts) == 0 {
		ins.thinkMaxScroll = 0
		render.Styled("No thinking trace in this session yet.", th.Subtle()).
			Truncate(r.W).Draw(b, r.X, r.Y+1)
		return
	}
	idx := ins.thoughtIdx
	if idx < 0 || idx >= len(thoughts) {
		idx = len(thoughts) - 1
	}
	cur := thoughts[idx]

	hdr, body := r.SplitTop(1)
	g := th.Glyphs()
	head := render.Styled(g.Thought+" ", th.AccentStyle()).
		Append(fmt.Sprintf("Step %d/%d", idx+1, len(thoughts)), th.Strong())
	if cur.live {
		head = head.Append(" "+g.Dot+" live", render.Style{Fg: th.Accent, Bg: th.Bg})
	} else if d := cur.until.Sub(cur.Event.At); !cur.Event.At.IsZero() && d >= time.Second {
		head = head.Append(" "+g.Dot+" "+shortDuration(d), th.Subtle())
	}
	if cur.Event.Agent != "" {
		head = head.Append(" ["+cur.Event.Agent+"]", th.Subtle())
	}

	// Controls on the right: [◀] [▶] (ASCII: [<] [>])
	prevTxt, nextTxt := "["+g.Prev+"]", "["+g.Next+"]"
	ctrlW := render.StringWidth(prevTxt) + 1 + render.StringWidth(nextTxt)
	head.Truncate(max(hdr.W-ctrlW-1, 8)).Draw(b, hdr.X, hdr.Y)
	if hdr.W >= ctrlW+12 {
		rx := hdr.Right() - ctrlW
		pw := render.StringWidth(prevTxt)
		nw := render.StringWidth(nextTxt)
		render.Styled(prevTxt, th.Subtle()).Draw(b, rx, hdr.Y)
		ins.prevBtn = render.Rect{X: rx, Y: hdr.Y, W: pw, H: 1}
		rx += pw + 1
		render.Styled(nextTxt, th.Subtle()).Draw(b, rx, hdr.Y)
		ins.nextBtn = render.Rect{X: rx, Y: hdr.Y, W: nw, H: 1}
	}

	_, body = body.SplitTop(1)
	if body.Empty() {
		ins.thinkMaxScroll = 0
		return
	}

	var lines []render.Line
	var meta []rowMeta
	if placeholder := thoughtPlaceholder(cur); placeholder != "" {
		lines, meta = wrapTextMeta(placeholder, body.W, th.Subtle().With(render.Italic))
	} else {
		lines, meta = ins.cachedThinkLinesWithMeta(cur, th, body.W)
	}
	maxOff := len(lines) - body.H
	if maxOff < 0 {
		maxOff = 0
	}
	ins.thinkMaxScroll = maxOff
	// Follow bottom automatically when viewing a live thought unless scrolled up.
	start := ins.scroll
	if cur.live && ins.thoughtIdx < 0 && ins.followThink {
		start = maxOff
		ins.scroll = maxOff
	}
	ins.drawLinesWithMeta(b, body, th, lines, meta, start)
}

func (ins *Inspector) cachedThinkLines(cur *Entry, th Theme, width int) []render.Line {
	lines, _ := ins.cachedThinkLinesWithMeta(cur, th, width)
	return lines
}

func (ins *Inspector) cachedThinkLinesWithMeta(cur *Entry, th Theme, width int) ([]render.Line, []rowMeta) {
	c := &ins.cache
	textLen := len(cur.text())
	if c.thinkEntry == cur &&
		c.thinkSecrets == cur.secrets &&
		c.thinkLen == textLen &&
		c.thinkLive == cur.live &&
		c.thinkWidth == width &&
		c.thinkTheme == th.Name &&
		c.thinkUnicode == th.Unicode &&
		c.thinkLines != nil {
		return c.thinkLines, c.thinkMeta
	}
	th.secrets, th.images = cur.secrets, cur.pictures()
	// A live thought is followed at its newest text and loses its head past the
	// cap; a finished one is read from its start and loses its end.
	text, start := cur.text(), 0
	var shown, rest string
	if cur.live {
		if c.thinkEntry == cur && c.thinkSecrets == cur.secrets {
			start = c.thinkStart
		}
		start = liveWindowStart(text, start)
		shown = text[start:]
	} else {
		shown, rest = capRendered(text)
	}
	moved := c.thinkEntry == cur && c.thinkStart != start
	heldRows := len(c.thinkLines)
	textStyle := th.Muted().With(render.Italic)
	if c.thinkEntry != cur ||
		c.thinkSecrets != cur.secrets ||
		c.thinkWidth != width ||
		c.thinkTheme != th.Name ||
		c.thinkUnicode != th.Unicode ||
		moved ||
		!strings.HasPrefix(shown, c.thinkPrefix) {
		c.thinkPrefix = ""
		c.thinkPrefixCount = 0
		c.thinkMD = mdState{}
		c.thinkLines = []render.Line{}
		c.thinkMeta = []rowMeta{}
		if start > 0 {
			c.thinkMD = cur.fences.at(text, start)
			c.thinkLines, c.thinkMeta = wrapTextMeta(earlierMarker(text[:start]), width, th.Subtle())
			c.thinkPrefixCount = len(c.thinkLines)
		}
		c.thinkMD.thought, c.thinkMD.plain = true, textStyle
	}
	var lines []render.Line
	var meta []rowMeta
	if shown == "" {
		lines = []render.Line{}
		meta = []rowMeta{}
	} else {
		if done := strings.LastIndexByte(shown, '\n') + 1; done > len(c.thinkPrefix) {
			rows, rm, consumed := c.thinkMD.blocksWithMeta([]render.Line{}, []rowMeta{}, shown[len(c.thinkPrefix):done-1], th, width, true)
			if rows == nil {
				// No rows and an empty list are the same cache; the slices of it
				// below need a list.
				rows = []render.Line{}
			}
			if c.thinkPrefixCount > 0 {
				c.thinkLines = append(c.thinkLines[:c.thinkPrefixCount], rows...)
				c.thinkMeta = append(c.thinkMeta[:c.thinkPrefixCount], rm...)
			} else {
				c.thinkLines = rows
				c.thinkMeta = rm
			}
			c.thinkPrefix = shown[:len(c.thinkPrefix)+consumed]
			c.thinkPrefixCount = len(c.thinkLines)
		}
		tail := shown[len(c.thinkPrefix):]
		md := c.thinkMD
		tailLines, tailMeta, _ := md.blocksWithMeta([]render.Line{}, []rowMeta{}, tail, th, width, false)
		if c.thinkPrefixCount > 0 {
			lines = append(c.thinkLines[:c.thinkPrefixCount], tailLines...)
			meta = append(c.thinkMeta[:c.thinkPrefixCount], tailMeta...)
		} else {
			lines = tailLines
			meta = tailMeta
		}
	}
	if rest != "" {
		ol, om := wrapTextMeta(omittedMarker(rest), width, th.Subtle())
		lines = append(lines, ol...)
		meta = append(meta, om...)
	}
	if moved {
		switch {
		case !cur.live && ins.followThink:
			// It settled while followed: stay at the end of what is drawn.
			ins.scroll = len(lines)
		case cur.live && !ins.followThink && c.thinkWidth == width:
			// The head of the window went. Keep the rows the reader is on: what
			// was drawn before is laid out from the new start to count them.
			_, head := wrapTextMeta(earlierMarker(text[:start]), width, th.Subtle())
			md := cur.fences.at(text, start)
			md.thought, md.plain = true, textStyle
			held, _, _ := md.blocksWithMeta([]render.Line{}, []rowMeta{}, text[start:max(start, min(c.thinkLen, len(text)))], th, width, false)
			ins.scroll = max(ins.scroll-(heldRows-len(head)-len(held)), 0)
		}
	}
	c.thinkEntry = cur
	c.thinkSecrets = cur.secrets
	c.thinkLen = textLen
	c.thinkWidth = width
	c.thinkTheme = th.Name
	c.thinkUnicode = th.Unicode
	c.thinkStart = start
	c.thinkLive = cur.live
	c.thinkLines = lines
	c.thinkMeta = meta
	return lines, meta
}

func (ins *Inspector) drawStepsTab(b *render.Buffer, r render.Rect, th Theme, entries []*Entry) {
	// Show the latest turn's steps (from the last KindTurnStart onward), or all if none.
	turnStart := 0
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Event.Kind == ui.KindTurnStart {
			turnStart = i + 1
			break
		}
	}

	var lines []render.Line
	subagents := map[string][]*Entry{}
	var subOrder []string
	// The same missing check, said again by a later call, is counted on the
	// row that said it first, as in the transcript.
	first, total := map[workGroup]*Entry{}, map[workGroup]int{}
	for _, e := range entries[turnStart:] {
		if group := e.group(); group.degraded != "" {
			if total[group]++; first[group] == nil {
				first[group] = e
			}
		}
	}
	repeated := func(e *Entry) bool {
		said := first[e.group()]
		return said != nil && said != e
	}
	summary := func(e *Entry, width int) render.Line {
		suffix := ""
		if n := total[e.group()]; n > 1 {
			suffix = fmt.Sprintf(" ×%d", n)
		}
		return e.Summary(th, max(1, width-render.StringWidth(suffix))).Append(suffix, th.Status(e.Status()))
	}

	for i := turnStart; i < len(entries); i++ {
		e := entries[i]
		if e.absorbed || !workEntry(e) || e.routinePolicy() {
			continue
		}
		if e.Event.Agent != "" {
			if _, ok := subagents[e.Event.Agent]; !ok {
				subOrder = append(subOrder, e.Event.Agent)
			}
			subagents[e.Event.Agent] = append(subagents[e.Event.Agent], e)
			continue
		}
		if repeated(e) {
			continue
		}
		lead := e.marker(th.Glyphs()) + " "
		room := r.W - render.StringWidth(lead)
		row := summary(e, room)
		switch e.Event.Kind {
		case ui.KindToolResult:
			head := e.resultHead(th)
			if len(head) > 0 {
				row = e.outcomeRow(head, e.text(), th, room, th.Muted())
			}
		case ui.KindToolStart:
			state := callRunning
			if e.result != nil {
				if e.result.Event.IsError {
					state = callFailed
				} else {
					state = callDone
				}
			}
			row = callLine(e.Event, th, state)
		}
		lines = append(lines, render.Styled(lead, th.Status(e.Status())).Concat(row).Truncate(r.W))
	}

	type agentRow struct {
		idx   int
		agent string
	}
	agentLines := make(map[int]agentRow, len(subOrder))
	if len(subOrder) == 0 {
		ins.agentIdx = 0
	} else {
		if ins.agentIdx < 0 {
			ins.agentIdx = 0
		}
		if ins.agentIdx >= len(subOrder) {
			ins.agentIdx = len(subOrder) - 1
		}
		lines = append(lines, render.Line{})
		lines = append(lines, render.Styled("Subagents", th.Strong()))
		g := th.Glyphs()
		for idx, ag := range subOrder {
			list := subagents[ag]
			collapsed := ins.collapsedAgents != nil && ins.collapsedAgents[ag]
			chev := g.Expanded
			if collapsed {
				chev = g.Collapsed
			}
			var blocks, grants, degraded, warns int
			var pinned []*Entry
			for _, ce := range list {
				st := ce.Status()
				if isSafetyPinnedStatus(st) {
					pinned = append(pinned, ce)
				}
				switch st {
				case StatusBlock:
					blocks++
				case StatusGranted:
					grants++
				case StatusDegraded:
					degraded++
				case StatusWarn:
					warns++
				}
			}
			sel := idx == ins.agentIdx
			rowStyle := func(s render.Style) render.Style {
				if sel {
					return th.SelectionStyle(s)
				}
				return s
			}
			caret := "  "
			if sel {
				caret = g.Caret + " "
			}
			infoSt := rowStyle(th.Status(StatusInfo).Background(th.Bg))
			if sel {
				infoSt = infoSt.With(render.Bold)
			}
			hdr := render.Styled(caret+chev+" ["+ag+"] ", infoSt).
				Append(fmt.Sprintf("%d events", len(list)), rowStyle(th.Subtle().Background(th.Bg)))
			if blocks > 0 {
				hdr = hdr.Append(fmt.Sprintf(" %s %d failed", g.Dot, blocks), rowStyle(th.Status(StatusBlock).Background(th.Bg)))
			}
			if grants > 0 {
				hdr = hdr.Append(fmt.Sprintf(" %s %d granted", g.Dot, grants), rowStyle(th.Status(StatusGranted).Background(th.Bg)))
			}
			if degraded > 0 {
				hdr = hdr.Append(fmt.Sprintf(" %s %d unrun", g.Dot, degraded), rowStyle(th.Status(StatusDegraded).Background(th.Bg)))
			}
			if warns > 0 {
				hdr = hdr.Append(fmt.Sprintf(" %s %d warn", g.Dot, warns), rowStyle(th.Status(StatusWarn).Background(th.Bg)))
			}
			hdr = hdr.Truncate(r.W)
			if sel {
				if pad := r.W - hdr.Width(); pad > 0 {
					hdr = hdr.Append(strings.Repeat(" ", pad), th.SelectionStyle(render.Style{Bg: th.Bg}))
				}
			}
			agentLines[len(lines)] = agentRow{idx: idx, agent: ag}
			lines = append(lines, hdr)
			visible := list
			if collapsed {
				// Policy-honesty invariant: a collapsed sub-agent section must
				// never hide a block, failure, grant, or degraded row.
				visible = pinned
			}
			for _, ce := range visible {
				if repeated(ce) {
					continue
				}
				lead := "  " + ce.marker(g) + " "
				sub := summary(ce, r.W-render.StringWidth(lead))
				lines = append(lines, render.Styled(lead, th.Status(ce.Status())).Concat(sub).Truncate(r.W))
			}
		}
	}

	if len(lines) == 0 {
		render.Styled("No tool steps recorded yet.", th.Subtle()).Truncate(r.W).Draw(b, r.X, r.Y+1)
		return
	}
	start := ins.drawLines(b, r, th, lines, ins.scroll)
	for row := 0; row < r.H && start+row < len(lines); row++ {
		if ar, ok := agentLines[start+row]; ok {
			ins.agentRects = append(ins.agentRects, inspectorAgentRect{
				idx:   ar.idx,
				agent: ar.agent,
				rect:  render.Rect{X: r.X, Y: r.Y + row, W: r.W, H: 1},
			})
		}
	}
}

func hasControlOrInvalidUTF8(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func sanitizeHeaderPath(s string) string {
	clean := ui.Sanitize(s)
	clean = strings.ReplaceAll(clean, "\n", " ")
	clean = strings.ReplaceAll(clean, "\r", " ")
	clean = strings.ReplaceAll(clean, "\t", " ")
	return clean
}

func fileLinkURL(path, workspaceRoot string) string {
	if path == "" || hasControlOrInvalidUTF8(path) {
		return ""
	}
	// Refuse any input that already carries a URL scheme (e.g. file://host/share
	// or javascript:...), UNC/mixed-slash/device/NT namespace prefix, or
	// drive-relative path.
	if strings.Contains(path, "://") || winpath.IsUNCOrDevicePath(path) || winpath.IsDriveRelative(path) {
		return ""
	}
	if u, err := url.Parse(path); err == nil && len(u.Scheme) > 1 {
		return ""
	}
	if !filepath.IsAbs(path) {
		if workspaceRoot == "" || hasControlOrInvalidUTF8(workspaceRoot) {
			return ""
		}
		if strings.Contains(workspaceRoot, "://") || winpath.IsUNCOrDevicePath(workspaceRoot) || winpath.IsDriveRelative(workspaceRoot) {
			return ""
		}
		if !filepath.IsAbs(workspaceRoot) {
			return ""
		}
		path = filepath.Join(workspaceRoot, path)
	}
	if winpath.IsUNCOrDevicePath(path) {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	// A Windows drive path is file:///C:/dir/file (RFC 8089, appendix E.2):
	// its slash form has no leading slash, which refused every local path there
	// and left the Diffs tab without a link on Windows. A UNC volume is not a
	// drive and stays refused below by its leading "//".
	if vol := filepath.VolumeName(path); len(vol) == 2 && vol[1] == ':' {
		clean = "/" + clean
	}
	if !strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "//") {
		return ""
	}
	return (&url.URL{Scheme: "file", Path: clean}).String()
}

func (ins *Inspector) drawDiffsTab(b *render.Buffer, r render.Rect, th Theme, edits []inspectorEdit, workspaceRoot string) {
	if len(edits) == 0 {
		render.Styled("No file edits in this session yet.", th.Subtle()).Truncate(r.W).Draw(b, r.X, r.Y+1)
		return
	}
	idx := ins.diffIdx
	if idx < 0 || idx >= len(edits) {
		idx = len(edits) - 1
	}

	// File list header (up to 4 files).
	listMax := len(edits)
	if listMax > 4 {
		listMax = 4
	}
	startIdx := 0
	if idx >= listMax {
		startIdx = idx - listMax + 1
	}
	g := th.Glyphs()
	y := r.Y
	for k := startIdx; k < startIdx+listMax && k < len(edits) && y < r.Bottom(); k++ {
		ie := edits[k]
		ed := ie.edit
		sel := k == idx
		rowStyle := func(s render.Style) render.Style {
			if sel {
				return th.SelectionStyle(s)
			}
			return s
		}
		if sel {
			b.Fill(render.Rect{X: r.X, Y: y, W: r.W, H: 1}, ' ', th.SelectionStyle(render.Style{Bg: th.Bg}))
		}
		caret := "  "
		if sel {
			caret = g.Caret + " "
		}
		var line render.Line
		cleanPath := sanitizeHeaderPath(ed.Path)
		linkURL := fileLinkURL(ed.Path, workspaceRoot)
		pathStyle := rowStyle(render.Style{Fg: th.Info, Bg: th.Bg})
		badge := "M"
		badgeStyle := rowStyle(render.Style{Fg: th.Accent, Bg: th.Bg})
		if ed.Tool == "delete_file" {
			badge = "D"
			badgeStyle = rowStyle(render.Style{Fg: th.Danger, Bg: th.Bg})
		}
		switch {
		case ie.pending:
			warnSt := rowStyle(th.Status(StatusWarn).With(render.Bold).Background(th.Bg))
			lead := caret + g.Tool + " "
			if ed.Tool == "delete_file" {
				lead = caret + g.Tool + " D "
			}
			line = render.Styled(lead, warnSt).
				AppendLink(cleanPath, linkURL, pathStyle).
				Append(" (pending)", warnSt)
		case ie.status == StatusGranted || ie.status == StatusDegraded || ie.status == StatusWarn:
			st := rowStyle(th.Status(ie.status).Background(th.Bg))
			glyph := g.Granted
			tag := " [granted]"
			switch ie.status {
			case StatusDegraded:
				glyph = g.Degraded
				tag = " [unrun]"
			case StatusWarn:
				glyph = g.Warn
				tag = " [warn]"
			}
			line = render.Styled(caret+glyph+" "+badge+" ", st).
				AppendLink(cleanPath, linkURL, pathStyle).
				Append(tag, st)
		default:
			line = render.Styled(caret+badge+" ", badgeStyle).
				AppendLink(cleanPath, linkURL, pathStyle)
		}
		if ed.Added > 0 {
			line = line.Append(" +"+groupDigits(ed.Added), rowStyle(th.DiffLineStyle('+', th.Bg)))
		}
		if ed.Removed > 0 {
			line = line.Append(" -"+groupDigits(ed.Removed), rowStyle(th.DiffLineStyle('-', th.Bg)))
		}
		if ed.AllowMultiple && (ed.Added > 0 || ed.Removed > 0) {
			line = line.Append(" /match", rowStyle(th.Subtle().Background(th.Bg)))
		}
		if sel {
			modeLbl := ""
			switch {
			case ed.Tool == "patch_file":
				modeLbl = "snippet lines"
				if ed.AllowMultiple {
					modeLbl = "snippet lines " + g.Dot + " per match"
				}
			case ed.Tool == "delete_file":
				modeLbl = "file deleted"
			}
			if modeLbl != "" {
				line = line.Append("  "+g.Dot+" "+modeLbl, rowStyle(th.Subtle().Background(th.Bg)))
			}
		}
		line.Truncate(r.W).Draw(b, r.X, y)
		ins.fileRects = append(ins.fileRects, inspectorItemRect{
			idx:  k,
			rect: render.Rect{X: r.X, Y: y, W: r.W, H: 1},
		})
		y++
	}
	if len(edits) > listMax && y < r.Bottom() {
		more := fmt.Sprintf("  +%d more (%d/%d)", len(edits)-listMax, idx+1, len(edits))
		render.Styled(more, th.Subtle()).Truncate(r.W).Draw(b, r.X, y)
		y++
	}

	if y >= r.Bottom() {
		return
	}

	diffRect := render.Rect{X: r.X, Y: y, W: r.W, H: r.Bottom() - y}
	diffLines, diffMeta := ins.cachedDiffLinesWithMeta(edits[idx], th, diffRect.W)
	ins.drawLinesWithMeta(b, diffRect, th, diffLines, diffMeta, ins.scroll)
}

func (ins *Inspector) cachedDiffLines(ie inspectorEdit, th Theme, width int) []render.Line {
	lines, _ := ins.cachedDiffLinesWithMeta(ie, th, width)
	return lines
}

func (ins *Inspector) cachedDiffLinesWithMeta(ie inspectorEdit, th Theme, width int) ([]render.Line, []rowMeta) {
	c := &ins.cache
	if c.diffEntry == ie.edit.Entry &&
		c.diffDropped == c.dropped &&
		c.diffPending == ie.pending &&
		c.diffStatus == ie.status &&
		c.diffWidth == width &&
		c.diffTheme == th.Name &&
		c.diffUnicode == th.Unicode &&
		c.diffLines != nil {
		return c.diffLines, c.diffMeta
	}
	ed := ie.edit
	ed.Path = sanitizeHeaderPath(ed.Path)
	var lines []render.Line
	var meta []rowMeta
	if ie.pending {
		lines = append(lines, render.Styled("Pending approval "+th.Glyphs().Dash+" proposed diff (not yet applied)", th.Status(StatusWarn)))
		meta = append(meta, rowMeta{})
	}
	if ed.Tool == "write_file" && !ed.HasBaseline {
		wl, wm := wrapTextMeta("Full-file write — no prior baseline in transcript", max(1, width), th.Subtle())
		lines = append(lines, wl...)
		meta = append(meta, wm...)
	}
	dl, dm := renderEditDiffWithOptsMeta(ed, th, width, diffChromeOpts{
		SuppressHeader: true,
		MaxLines:       renderedMaxLines,
	})
	lines = append(lines, dl...)
	meta = append(meta, dm...)
	c.diffEntry = ie.edit.Entry
	c.diffDropped = c.dropped
	c.diffPending = ie.pending
	c.diffStatus = ie.status
	c.diffWidth = width
	c.diffTheme = th.Name
	c.diffUnicode = th.Unicode
	c.diffLines = lines
	c.diffMeta = meta
	return lines, meta
}

func (ins *Inspector) drawInfoTab(b *render.Buffer, r render.Rect, th Theme, v *AgentView, entries []*Entry) {
	st := v.Status
	var lines []render.Line
	wrapW := max(r.W-1, 12)
	kv := func(k, val string, valStyle render.Style) {
		lines = append(lines, render.Styled(fmt.Sprintf("%-9s ", k), th.Subtle()).Append(val, valStyle))
	}
	g := th.Glyphs()
	kv("Posture", g.OrDash(st.Posture), th.Strong())
	kv("Model", g.OrDash(st.Model), th.Base())
	if st.WorkspaceRoot != "" {
		kv("Workspace", sanitizeHeaderPath(st.WorkspaceRoot), th.Base())
	}
	if st.GitBranch != "" {
		kv("Branch", sanitizeHeaderPath(st.GitBranch), th.Muted())
	}
	if st.TaskID != "" {
		kv("Lease", st.TaskID, th.Status(StatusInfo))
	}
	if st.IndexDetail != "" {
		kv("Index", sanitizeHeaderPath(st.IndexDetail), th.Muted())
	} else if st.IndexHealth != "" {
		kv("Index", sanitizeHeaderPath(st.IndexHealth), th.Muted())
	}
	if st.StatelessReasoning != "" {
		kv("Reasoning", "stateless ("+sanitizeHeaderPath(st.StatelessReasoning)+")", th.Subtle())
	}
	if v.Scroll != nil {
		kv("Transcript", v.Scroll.Verbosity.String(), th.Subtle())
	}
	kv("Tokens", fmt.Sprintf("%s in / %s out", groupDigits(st.InputTokens), groupDigits(st.OutputTokens)), th.Muted())

	strict, why := st.StrictSummary()
	lines = append(lines, render.Line{})
	if strict {
		lines = append(lines, render.Styled("Strict run: all gates enforced", th.Muted()))
	} else {
		lines = append(lines, render.WrapText("Non-strict: "+why, wrapW, th.Status(StatusWarn))...)
	}
	if st.Grants > 0 {
		lines = append(lines, render.Styled(fmt.Sprintf("Overrides: %d human grant(s)", st.Grants), th.Status(StatusGranted)))
	}
	unrun, outcomes := ui.SplitDegraded(beyondPostureDegraded(st.Posture, st.Degraded))
	if summary := summarizeDegraded(unrun, 2); summary != "" {
		lines = append(lines, render.WrapText("Unrun checks: "+summary, wrapW, th.Status(StatusDegraded))...)
	}
	if summary := summarizeDegraded(outcomes, 2); summary != "" {
		lines = append(lines, render.WrapText("Not clean: "+summary, wrapW, th.Status(StatusDegraded))...)
	}

	// Latest usage cost breakdown from transcript if present.
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Event.Kind == ui.KindUsage && strings.TrimSpace(entries[i].Event.Text) != "" {
			lines = append(lines, render.Line{})
			lines = append(lines, render.Styled("Last Turn Usage", th.Strong()))
			for _, uline := range strings.Split(entries[i].Event.Text, "\n") {
				if trimmed := strings.TrimSpace(uline); trimmed != "" {
					lines = append(lines, render.WrapText(trimmed, r.W, th.Muted())...)
				}
			}
			break
		}
	}

	ins.drawLines(b, r, th, lines, ins.scroll)
}

func (ins *Inspector) drawLines(b *render.Buffer, r render.Rect, th Theme, lines []render.Line, start int) int {
	return ins.drawLinesWithMeta(b, r, th, lines, nil, start)
}

func (ins *Inspector) drawLinesWithMeta(b *render.Buffer, r render.Rect, th Theme, lines []render.Line, meta []rowMeta, start int) int {
	if r.Empty() || len(lines) == 0 {
		return 0
	}
	maxOff := len(lines) - r.H
	if maxOff < 0 {
		maxOff = 0
	}
	if start > maxOff {
		start = maxOff
		ins.scroll = maxOff
	}
	if start < 0 {
		start = 0
		ins.scroll = 0
	}
	overflow := len(lines) > r.H && r.W > 1
	contentW := r.W
	if overflow {
		contentW = r.W - 1
	}
	if ins.bodyContentW > 0 && contentW != ins.bodyContentW {
		ins.sel.Clear()
	}
	rows := make([]rowRef, len(lines))
	for i, l := range lines {
		var m rowMeta
		if i < len(meta) {
			m = meta[i]
		}
		rows[i] = rowRef{
			line:          l,
			capsuleStart:  -1,
			softWrapped:   m.softWrapped,
			softWrapSpace: m.softWrapSpace,
			wrapSpaces:    m.wrapSpaces,
			chromeCols:    m.chromeCols,
			chrome:        m.chrome,
			split:         m.split,
		}
	}
	ins.bodyRect = render.Rect{X: r.X, Y: r.Y, W: contentW, H: r.H}
	ins.bodyRows = rows
	ins.bodyScroll = start
	ins.bodyContentW = contentW

	for row := 0; row < r.H && start+row < len(lines); row++ {
		idx := start + row
		lines[idx].Truncate(contentW).Draw(b, r.X, r.Y+row)
		if c0, c1, ok := ins.sel.RowSpan(rows, idx, contentW); ok {
			th.HighlightDragSpan(b, render.Rect{X: r.X + c0, Y: r.Y + row, W: c1 - c0 + 1, H: 1})
		}
	}
	if overflow {
		drawScrollbar(b, render.Rect{X: r.Right() - 1, Y: r.Y, W: 1, H: r.H}, start, r.H, len(lines), th)
	}
	return start
}
