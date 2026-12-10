package tui

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// codeBlock represents one fenced code block extracted from Markdown prose.
type codeBlock struct {
	Index int
	Lang  string
	Code  string
}

// extractCodeBlocks returns every fenced code block in text, in order.
func extractCodeBlocks(text string) []codeBlock {
	var blocks []codeBlock
	inFence := false
	lang := ""
	var cur []string
	for _, raw := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") {
			if !inFence {
				inFence = true
				lang = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(trimmed, "```")))
				cur = cur[:0]
			} else {
				blocks = append(blocks, codeBlock{
					Index: len(blocks) + 1,
					Lang:  lang,
					Code:  strings.Join(cur, "\n"),
				})
				inFence = false
				lang = ""
				cur = cur[:0]
			}
			continue
		}
		if inFence {
			cur = append(cur, raw)
		}
	}
	return blocks
}

// fileEdit summarizes a file modification recorded in a tool call's arguments.
type fileEdit struct {
	Path          string
	Tool          string
	Added         int
	Removed       int
	Before        string
	After         string
	Entry         int
	StartLine     int
	AllowMultiple bool
	HasBaseline   bool
}

func intField(fields map[string]any, key string) int {
	switch v := fields[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimRight(s, "\n"), "\n") + 1
}

func opsLineCounts(ops []diffOp) (added, removed int) {
	for _, op := range ops {
		switch op.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return added, removed
}

// extractFileEdit extracts a structured edit from a patch_file, write_file, or
// delete_file tool call event, or returns ok=false if the event is not a file edit.
func extractFileEdit(ev ui.Event, entryIdx int) (fileEdit, bool) {
	name := strings.TrimPrefix(ev.Tool, toolPrefix)
	fields := callArgs(ev)
	if len(fields) == 0 {
		return fileEdit{}, false
	}
	path, _ := fields["path"].(string)
	if path == "" {
		path, _ = fields["file_path"].(string)
	}
	if path == "" {
		return fileEdit{}, false
	}
	switch name {
	case "patch_file":
		before, okB := fields["target_content"].(string)
		after, okA := fields["replacement_content"].(string)
		if !okB || !okA {
			return fileEdit{}, false
		}
		allowMultiple, _ := fields["allow_multiple"].(bool)
		added, removed := diffLineCounts(before, after)
		startLine := intField(fields, "start_line")
		if startLine < 0 {
			startLine = 0
		}
		return fileEdit{
			Path: path, Tool: name, Added: added, Removed: removed,
			Before: before, After: after, Entry: entryIdx,
			StartLine: startLine, AllowMultiple: allowMultiple,
		}, true
	case "write_file":
		content, ok := fields["content"].(string)
		if !ok {
			return fileEdit{}, false
		}
		return fileEdit{
			Path: path, Tool: name, Added: countLines(content),
			Before: "", After: content, Entry: entryIdx,
		}, true
	case "delete_file":
		return fileEdit{
			Path: path, Tool: name, Entry: entryIdx,
		}, true
	}
	return fileEdit{}, false
}

// diffOp is a single line operation in a synthesized diff.
type diffOp struct {
	kind byte // ' ', '-', '+'
	text string
	oldN int
	newN int
}

// computeLineDiff produces a line-level diff between before and after using
// common-prefix/suffix trimming + bounded LCS so large edits stay fast.
func computeLineDiff(before, after string) []diffOp {
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(strings.TrimRight(s, "\n"), "\n")
	}
	a, b := split(before), split(after)
	if len(a) == 0 && len(b) == 0 {
		return nil
	}

	// Trim shared prefix and suffix first (common in patch_file context).
	pref := 0
	for pref < len(a) && pref < len(b) && a[pref] == b[pref] {
		pref++
	}
	aEnd, bEnd := len(a), len(b)
	for aEnd > pref && bEnd > pref && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}

	var ops []diffOp
	// Keep up to 2 lines of leading context.
	ctxStart := pref - 2
	if ctxStart < 0 {
		ctxStart = 0
	}
	for i := ctxStart; i < pref; i++ {
		ops = append(ops, diffOp{kind: ' ', text: a[i], oldN: i + 1, newN: i + 1})
	}

	midA, midB := a[pref:aEnd], b[pref:bEnd]
	// For moderate middle spans use LCS; for huge blocks emit delete+insert cleanly.
	if len(midA)*len(midB) <= 40000 && len(midA) > 0 && len(midB) > 0 {
		ops = append(ops, lcsDiff(midA, midB, pref+1, pref+1)...)
	} else {
		for i, l := range midA {
			ops = append(ops, diffOp{kind: '-', text: l, oldN: pref + i + 1})
		}
		for i, l := range midB {
			ops = append(ops, diffOp{kind: '+', text: l, newN: pref + i + 1})
		}
	}

	// Keep up to 2 lines of trailing context.
	tailCount := len(a) - aEnd
	if tailCount > 2 {
		tailCount = 2
	}
	for i := 0; i < tailCount; i++ {
		ops = append(ops, diffOp{
			kind: ' ',
			text: a[aEnd+i],
			oldN: aEnd + i + 1,
			newN: bEnd + i + 1,
		})
	}
	return ops
}

func lcsDiff(a, b []string, oldBase, newBase int) []diffOp {
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var ops []diffOp
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: ' ', text: a[i], oldN: oldBase + i, newN: newBase + j})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, diffOp{kind: '-', text: a[i], oldN: oldBase + i})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', text: b[j], newN: newBase + j})
			j++
		}
	}
	for ; i < m; i++ {
		ops = append(ops, diffOp{kind: '-', text: a[i], oldN: oldBase + i})
	}
	for ; j < n; j++ {
		ops = append(ops, diffOp{kind: '+', text: b[j], newN: newBase + j})
	}
	return ops
}

type diffHunk struct {
	oldStart int
	oldCount int
	newStart int
	newCount int
	ops      []diffOp
}

// groupDiffHunks splits flat diff operations into contiguous unified diff hunks
// with up to ctxLines lines of surrounding context on each side.
func groupDiffHunks(ops []diffOp, lineOffset int, pureCreate, pureDelete bool) []diffHunk {
	const ctxLines = 2
	// Locate indices of all changed operations.
	var changed []int
	for i, op := range ops {
		if op.kind != ' ' {
			changed = append(changed, i)
		}
	}
	if len(changed) == 0 {
		return nil
	}

	var hunks []diffHunk
	i := 0
	for i < len(changed) {
		start := changed[i] - ctxLines
		if start < 0 {
			start = 0
		}
		end := changed[i] + ctxLines
		if end >= len(ops) {
			end = len(ops) - 1
		}
		i++
		for i < len(changed) && changed[i]-ctxLines <= end+1 {
			end = changed[i] + ctxLines
			if end >= len(ops) {
				end = len(ops) - 1
			}
			i++
		}

		slice := ops[start : end+1]
		var oldCount, newCount int
		firstOld, firstNew := 0, 0
		for _, op := range slice {
			if op.kind == ' ' || op.kind == '-' {
				if firstOld == 0 {
					firstOld = op.oldN
				}
				oldCount++
			}
			if op.kind == ' ' || op.kind == '+' {
				if firstNew == 0 {
					firstNew = op.newN
				}
				newCount++
			}
		}

		var oldStart, newStart int
		if oldCount > 0 {
			oldStart = firstOld + lineOffset
		} else if pureCreate {
			oldStart = 0
		} else if firstNew > 0 {
			oldStart = firstNew - 1 + lineOffset
		}
		if newCount > 0 {
			newStart = firstNew + lineOffset
		} else if pureDelete {
			newStart = 0
		} else if firstOld > 0 {
			newStart = firstOld - 1 + lineOffset
		}

		hunks = append(hunks, diffHunk{
			oldStart: oldStart,
			oldCount: oldCount,
			newStart: newStart,
			newCount: newCount,
			ops:      slice,
		})
	}
	return hunks
}

// formatUnifiedDiffText produces standard unified diff text suitable for copying.
func formatUnifiedDiffText(ed fileEdit) string {
	ops := computeLineDiff(ed.Before, ed.After)
	pureDelete := ed.Tool == "delete_file"
	pureCreate := !pureDelete && ed.Before == "" && !ed.HasBaseline
	lineOffset := 0
	if ed.StartLine > 1 {
		lineOffset = ed.StartLine - 1
	}

	var b strings.Builder
	switch {
	case pureDelete:
		fmt.Fprintf(&b, "--- a/%s\n+++ /dev/null\n", ed.Path)
	case pureCreate:
		fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n", ed.Path)
	default:
		fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", ed.Path, ed.Path)
	}

	for _, h := range groupDiffHunks(ops, lineOffset, pureCreate, pureDelete) {
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", h.oldStart, h.oldCount, h.newStart, h.newCount)
		for _, op := range h.ops {
			b.WriteByte(op.kind)
			b.WriteString(op.text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// renderEditDiff renders a fileEdit as either a clean side-by-side Before/After
// diff (when width >= 110 and both sides exist) or a crisp unified diff with
// hairline file header, compact line numbers, and soft-wrapped continuation rows.
func renderEditDiff(ed fileEdit, th Theme, width int, maxLines int) []render.Line {
	ops := computeLineDiff(ed.Before, ed.After)
	if len(ops) == 0 && ed.Tool != "delete_file" {
		return nil
	}
	if width < 20 {
		width = 20
	}
	g := th.Glyphs()
	headerBar := "─"
	if !th.Unicode {
		headerBar = "-"
	}
	hdr := render.Styled(headerBar+" diff ", th.Subtle()).
		Append(ed.Path, th.Status(StatusInfo))
	if ed.Tool == "delete_file" {
		hdr = hdr.Append("  D", render.Style{Fg: th.Danger, Bg: th.Bg})
	}
	if ed.Added > 0 {
		hdr = hdr.Append("  +"+groupDigits(ed.Added), render.Style{Fg: th.Success, Bg: th.Bg})
	}
	if ed.Removed > 0 {
		hdr = hdr.Append("  -"+groupDigits(ed.Removed), render.Style{Fg: th.Danger, Bg: th.Bg})
	}
	if ed.AllowMultiple && (ed.Added > 0 || ed.Removed > 0) {
		hdr = hdr.Append(" /match", th.Subtle())
	}
	if fill := width - hdr.Width() - 1; fill > 2 {
		hdr = hdr.Append(" "+strings.Repeat(headerBar, fill), render.Style{Fg: th.ruleColor(), Bg: th.Bg})
	}
	out := []render.Line{hdr.Truncate(width)}

	rule := render.Styled(g.VBar+" ", render.Style{Fg: th.ruleColor(), Bg: th.Bg})
	if len(ops) == 0 && ed.Tool == "delete_file" {
		notice := render.WrapText("File deleted (no prior baseline in transcript)", max(1, width-rule.Width()), th.Subtle())
		for _, n := range notice {
			out = append(out, rule.Concat(n))
		}
		return out
	}

	lineOffset := 0
	if ed.StartLine > 1 {
		lineOffset = ed.StartLine - 1
	}

	// Side-by-side mode on wide viewports when there are both deletions and additions.
	if width >= 110 && ed.Before != "" && ed.After != "" {
		out = append(out, renderSideBySide(ops, lineOffset, th, width, maxLines)...)
		return out
	}

	// Unified diff with compact old/new line numbers and soft-wrapped continuation rows.
	limit := len(ops)
	clipped := 0
	if maxLines > 0 && limit > maxLines {
		clipped = limit - maxLines
		limit = maxLines
	}

	maxLineNum := 0
	for _, op := range ops[:limit] {
		if op.oldN > 0 && op.oldN+lineOffset > maxLineNum {
			maxLineNum = op.oldN + lineOffset
		}
		if op.newN > 0 && op.newN+lineOffset > maxLineNum {
			maxLineNum = op.newN + lineOffset
		}
	}
	numW := 2
	for n := maxLineNum; n >= 100; n /= 10 {
		numW++
	}
	blankNum := strings.Repeat(" ", numW)
	gutterSt := th.Subtle()
	// Prefix layout: rule (2) + oldN (numW) + " " (1) + newN (numW) + " " (1) + sign (2).
	contPrefix := rule.Append(strings.Repeat(" ", numW+1+numW+1+2), gutterSt)
	prefixW := contPrefix.Width()
	codeW := width - prefixW
	if codeW < 1 {
		codeW = 1
	}

	for _, op := range ops[:limit] {
		st := th.Muted()
		sign := "  "
		switch op.kind {
		case '+':
			st = render.Style{Fg: th.Success, Bg: th.Bg}
			sign = "+ "
		case '-':
			st = render.Style{Fg: th.Danger, Bg: th.Bg}
			sign = "- "
		}
		oldStr := blankNum
		if op.kind == ' ' || op.kind == '-' {
			oldStr = fmt.Sprintf("%*d", numW, op.oldN+lineOffset)
		}
		newStr := blankNum
		if op.kind == ' ' || op.kind == '+' {
			newStr = fmt.Sprintf("%*d", numW, op.newN+lineOffset)
		}
		firstPrefix := rule.Append(oldStr+" "+newStr+" ", gutterSt).Append(sign, st)
		txt := expandTabs(op.text)
		wrapped := render.WrapText(txt, codeW, st)
		if len(wrapped) == 0 {
			out = append(out, firstPrefix)
			continue
		}
		out = append(out, firstPrefix.Concat(wrapped[0]))
		for _, cont := range wrapped[1:] {
			out = append(out, contPrefix.Concat(cont))
		}
	}
	if clipped > 0 {
		out = append(out, rule.Append(fmt.Sprintf("… +%d more diff lines", clipped), th.Subtle()))
	}
	return out
}

// renderSideBySide pairs deleted and added runs side by side for wide terminals.
func renderSideBySide(ops []diffOp, lineOffset int, th Theme, width int, maxLines int) []render.Line {
	sep := " │ "
	if !th.Unicode {
		sep = " | "
	}
	colW := (width - len(sep)) / 2
	if colW < 20 {
		colW = 20
	}
	sepStyled := render.Styled(sep, render.Style{Fg: th.ruleColor(), Bg: th.Bg})
	delStyle := render.Style{Fg: th.Danger, Bg: th.Bg}
	addStyle := render.Style{Fg: th.Success, Bg: th.Bg}
	ctxStyle := th.Muted()

	type pair struct {
		left, right render.Line
	}
	pairs := make([]pair, 0, len(ops))
	i := 0
	for i < len(ops) {
		if ops[i].kind == ' ' {
			txt := expandTabs(ops[i].text)
			l := render.Styled(fmt.Sprintf("%3d   %s", ops[i].oldN+lineOffset, txt), ctxStyle)
			r := render.Styled(fmt.Sprintf("%3d   %s", ops[i].newN+lineOffset, txt), ctxStyle)
			pairs = append(pairs, pair{left: l, right: r})
			i++
			continue
		}
		var dels, adds []diffOp
		for i < len(ops) && ops[i].kind != ' ' {
			if ops[i].kind == '-' {
				dels = append(dels, ops[i])
			} else {
				adds = append(adds, ops[i])
			}
			i++
		}
		n := len(dels)
		if len(adds) > n {
			n = len(adds)
		}
		for k := 0; k < n; k++ {
			var l, r render.Line
			if k < len(dels) {
				l = render.Styled(fmt.Sprintf("%3d - %s", dels[k].oldN+lineOffset, expandTabs(dels[k].text)), delStyle)
			}
			if k < len(adds) {
				r = render.Styled(fmt.Sprintf("%3d + %s", adds[k].newN+lineOffset, expandTabs(adds[k].text)), addStyle)
			}
			pairs = append(pairs, pair{left: l, right: r})
		}
	}

	out := make([]render.Line, 0, len(pairs)+2)
	out = append(out,
		render.Styled("BEFORE", th.Subtle()).Pad(colW, th.Base()).
			Concat(sepStyled).
			Append("AFTER", th.Subtle()).Truncate(width))

	limit := len(pairs)
	clipped := 0
	if maxLines > 0 && limit > maxLines {
		clipped = limit - maxLines
		limit = maxLines
	}
	for _, p := range pairs[:limit] {
		row := p.left.Truncate(colW).Pad(colW, th.Base()).
			Concat(sepStyled).
			Concat(p.right.Truncate(colW))
		out = append(out, row.Truncate(width))
	}
	if clipped > 0 {
		out = append(out, render.Styled(fmt.Sprintf("… +%d more diff rows", clipped), th.Subtle()))
	}
	return out
}
