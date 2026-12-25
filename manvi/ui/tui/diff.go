package tui

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// codeBlock holds a fenced block (numbered from one) or a standalone
// shell candidate (index zero) in the order it appeared in the reply.
type codeBlock struct {
	Index int
	Lang  string
	Code  string
	// Open marks a last block whose closing fence has not come: the reply was
	// interrupted, cut at its limit, or is still arriving.
	Open bool
}

// extractCodeBlocks only inspects standalone commands outside fenced blocks.
func extractCodeBlocks(text string) []codeBlock {
	var blocks []codeBlock
	var st mdState
	var cur []string
	lines := strings.Split(text, "\n")
	fenceIndex := 0
	for i := 0; i < len(lines); i++ {
		raw := lines[i]
		trimmed := strings.TrimSpace(raw)
		switch st.stepFence(raw) {
		case fenceOpen:
			cur = cur[:0]
			continue
		case fenceClose:
			fenceIndex++
			blocks = append(blocks, codeBlock{
				Index: fenceIndex,
				Lang:  st.lang,
				Code:  strings.Join(cur, "\n"),
			})
			continue
		}
		if st.inCode {
			cur = append(cur, st.dedent(raw))
		} else if strings.HasPrefix(trimmed, "ssh ") && len(text) <= maxPasteBytes {
			start := i
			for i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if next == "" || st.fence(next) != fenceNone || strings.HasPrefix(next, "ssh ") {
					break
				}
				i++
			}
			if code := standaloneSSH(lines[start : i+1]); code != "" {
				blocks = append(blocks, codeBlock{Code: code, Lang: "bash"})
			}
		}
	}
	if code := strings.TrimSuffix(strings.Join(cur, "\n"), "\n"); st.inCode && strings.TrimSpace(code) != "" {
		blocks = append(blocks, codeBlock{Index: fenceIndex + 1, Lang: st.lang, Code: code, Open: true})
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

// diffChromeOpts configures the shared borderless diff chrome renderer used by
// Inspector TabDiffs, unfolded transcript edits, and ApprovalCard previews.
type diffChromeOpts struct {
	// SuppressHeader omits the hairline header rule when an enclosing list row
	// or call summary already displays the file path and +/- counts.
	SuppressHeader bool
	// HeaderLabel sets custom text for the hairline header rule (for example
	// "diff preview" in ApprovalCard). When empty and SuppressHeader is false,
	// structured fileEdit diffs build the default "diff <path> +N -M" header.
	HeaderLabel string
	// Bg overrides the surface background color (such as th.BgOverlay for
	// approval cards). When zero, defaults to th.Bg.
	Bg render.Color
	// MaxLines caps the number of diff content rows rendered (0 = unlimited).
	MaxLines int
}

func diffBg(th Theme, opts diffChromeOpts) render.Color {
	if opts.Bg != (render.Color{}) {
		return opts.Bg
	}
	return th.Bg
}

func diffRuleStyle(th Theme, bg render.Color) render.Style {
	return render.Style{Fg: th.ruleColor(), Bg: bg}
}

func diffSubtleStyle(th Theme, bg render.Color) render.Style {
	st := th.Subtle()
	st.Bg = bg
	return st
}

func diffMutedStyle(th Theme, bg render.Color) render.Style {
	st := th.Muted()
	st.Bg = bg
	return st
}

func diffLineStyle(kind byte, th Theme, bg render.Color) render.Style {
	switch kind {
	case '+':
		return render.Style{Fg: th.Success, Bg: bg}
	case '-':
		return render.Style{Fg: th.Danger, Bg: bg}
	case '@':
		return render.Style{Fg: th.Info, Bg: bg, Attrs: render.Bold}
	default:
		return diffMutedStyle(th, bg)
	}
}

func diffUnifiedLineStyle(dl string, th Theme, bg render.Color) render.Style {
	switch {
	case strings.HasPrefix(dl, "+") && (len(dl) == 1 || dl[1] != '+'):
		return diffLineStyle('+', th, bg)
	case strings.HasPrefix(dl, "-") && (len(dl) == 1 || dl[1] != '-'):
		return diffLineStyle('-', th, bg)
	case strings.HasPrefix(dl, "@@"):
		return diffLineStyle('@', th, bg)
	default:
		return diffLineStyle(' ', th, bg)
	}
}

// diffHairlineRule builds a single-row borderless hairline rule with label
// text on the left and a trailing horizontal rule filling to width.
func diffHairlineRule(label render.Line, th Theme, width int, bg render.Color) render.Line {
	bar := th.Glyphs().HBar
	ruleSt := diffRuleStyle(th, bg)
	hdr := render.Styled(bar+" ", ruleSt).Concat(label)
	if fill := width - hdr.Width() - 1; fill > 2 {
		hdr = hdr.Append(" "+strings.Repeat(bar, fill), ruleSt)
	}
	return hdr.Truncate(width)
}

// renderUnifiedDiffPreview renders a pre-formatted unified diff string (such
// as ApprovalCard's Request.Diff) using the shared borderless hairline rule
// and diff line styling, with single-row width truncation and no bottom border.
func renderUnifiedDiffPreview(diff string, th Theme, width int, opts diffChromeOpts) []render.Line {
	lines, _ := renderUnifiedDiffPreviewWithMeta(diff, th, width, opts)
	return lines
}

func renderUnifiedDiffPreviewWithMeta(diff string, th Theme, width int, opts diffChromeOpts) ([]render.Line, []rowMeta) {
	trimmed := strings.TrimRight(diff, "\n")
	if trimmed == "" {
		return nil, nil
	}
	if width < 4 {
		width = 4
	}
	bg := diffBg(th, opts)
	g := th.Glyphs()
	subtle := diffSubtleStyle(th, bg)
	rule := render.Styled(g.VBar+" ", diffRuleStyle(th, bg))
	ruleW := rule.Width()
	codeW := max(1, width-ruleW)

	diffLines := strings.Split(trimmed, "\n")
	capOut := len(diffLines)
	if opts.MaxLines > 0 && capOut > opts.MaxLines {
		capOut = opts.MaxLines + 1
	}
	out := make([]render.Line, 0, capOut+1)
	meta := make([]rowMeta, 0, capOut+1)
	if !opts.SuppressHeader {
		labelText := opts.HeaderLabel
		if labelText == "" {
			labelText = "diff preview"
		}
		label := render.Styled(labelText, render.Style{Fg: th.Info, Bg: bg, Attrs: render.Bold})
		out = append(out, diffHairlineRule(label, th, width, bg))
		meta = append(meta, rowMeta{})
	}
	for idx, dl := range diffLines {
		if opts.MaxLines > 0 && idx >= opts.MaxLines {
			omitted := fmt.Sprintf("%s %d more diff lines", g.Ellipsis, len(diffLines)-opts.MaxLines)
			out = append(out, rule.Append(omitted, subtle).Truncate(width))
			meta = append(meta, rowMeta{chromeCols: ruleW})
			break
		}
		st := diffUnifiedLineStyle(dl, th, bg)
		out = append(out, rule.Append(render.TruncateWidth(expandTabs(dl), codeW, g.Ellipsis), st))
		meta = append(meta, rowMeta{chromeCols: ruleW})
	}
	return out, meta
}

// renderEditDiff renders a fileEdit as either a clean side-by-side Before/After
// diff (when width >= 110 and both sides exist) or a crisp unified diff with
// hairline file header, compact line numbers, and soft-wrapped continuation rows.
func renderEditDiff(ed fileEdit, th Theme, width int, maxLines int) []render.Line {
	return renderEditDiffWithOpts(ed, th, width, diffChromeOpts{
		MaxLines: maxLines,
	})
}

func renderEditDiffWithMeta(ed fileEdit, th Theme, width int, maxLines int) ([]render.Line, []rowMeta) {
	return renderEditDiffWithOptsMeta(ed, th, width, diffChromeOpts{
		MaxLines: maxLines,
	})
}

// renderEditDiffWithOpts renders a structured fileEdit using the shared
// borderless diff chrome configuration (optional header suppression, custom
// hairline label, surface background, and visual-row cap).
func renderEditDiffWithOpts(ed fileEdit, th Theme, width int, opts diffChromeOpts) []render.Line {
	lines, _ := renderEditDiffWithOptsMeta(ed, th, width, opts)
	return lines
}

func renderEditDiffWithOptsMeta(ed fileEdit, th Theme, width int, opts diffChromeOpts) ([]render.Line, []rowMeta) {
	ops := computeLineDiff(ed.Before, ed.After)
	if len(ops) == 0 && ed.Tool != "delete_file" {
		return []render.Line{}, []rowMeta{}
	}
	if width < 20 {
		width = 20
	}
	bg := diffBg(th, opts)
	th.Bg = bg // the highlighter draws code on the theme's own ground
	g := th.Glyphs()
	subtle := diffSubtleStyle(th, bg)
	maxLines := opts.MaxLines

	var out []render.Line
	var meta []rowMeta
	if !opts.SuppressHeader {
		if opts.HeaderLabel != "" {
			label := render.Styled(opts.HeaderLabel, render.Style{Fg: th.Info, Bg: bg, Attrs: render.Bold})
			out = append(out, diffHairlineRule(label, th, width, bg))
			meta = append(meta, rowMeta{})
		} else {
			infoSt := th.Status(StatusInfo)
			infoSt.Bg = bg
			label := render.Styled("diff ", subtle).
				Append(ed.Path, infoSt)
			if ed.Tool == "delete_file" {
				label = label.Append("  D", render.Style{Fg: th.Danger, Bg: bg})
			}
			if ed.Added > 0 {
				label = label.Append("  +"+groupDigits(ed.Added), render.Style{Fg: th.Success, Bg: bg})
			}
			if ed.Removed > 0 {
				label = label.Append("  -"+groupDigits(ed.Removed), render.Style{Fg: th.Danger, Bg: bg})
			}
			if ed.AllowMultiple && (ed.Added > 0 || ed.Removed > 0) {
				label = label.Append(" /match", subtle)
			}
			out = append(out, diffHairlineRule(label, th, width, bg))
			meta = append(meta, rowMeta{})
		}
	}

	rule := render.Styled(g.VBar+" ", diffRuleStyle(th, bg))
	if len(ops) == 0 && ed.Tool == "delete_file" {
		notice, nm := wrapTextMeta("File deleted (no prior baseline in transcript)", max(1, width-rule.Width()), subtle)
		addChromeMeta(nm, rule.Width())
		for i, n := range notice {
			out = append(out, rule.Concat(n))
			meta = append(meta, nm[i])
		}
		return out, meta
	}

	lineOffset := 0
	if ed.StartLine > 1 {
		lineOffset = ed.StartLine - 1
	}

	lang := langFromPath(ed.Path)

	// Side-by-side mode on wide viewports when there are both deletions and additions.
	if width >= 110 && ed.Before != "" && ed.After != "" {
		sideLines, sideMeta := renderSideBySideWithMeta(ops, lineOffset, lang, th, bg, width, maxLines)
		out = append(out, sideLines...)
		meta = append(meta, sideMeta...)
		return out, meta
	}

	// Unified diff with compact old/new line numbers and soft-wrapped continuation rows.
	scanLimit := len(ops)
	if maxLines > 0 && scanLimit > maxLines {
		scanLimit = maxLines
	}
	maxLineNum := 0
	for _, op := range ops[:scanLimit] {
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
	gutterSt := subtle
	// Prefix layout: rule (2) + oldN (numW) + " " (1) + newN (numW) + " " (1) + sign (2).
	contPrefix := rule.Append(strings.Repeat(" ", numW+1+numW+1+2), gutterSt)
	prefixW := contPrefix.Width()
	codeW := width - prefixW
	if codeW < 1 {
		codeW = 1
	}

	// Precompute intraline changed spans for paired '-' and '+' lines in
	// contiguous change runs up to scanLimit.
	intraline := computeOpIntralineSpans(ops[:scanLimit])

	var oldLex, newLex lexState
	rendered := 0
	omittedRows := 0
	for i, op := range ops {
		if maxLines > 0 && rendered >= maxLines {
			omittedRows += len(ops) - i
			break
		}
		signSt := diffLineStyle(op.kind, th, bg)
		sign := "  "
		switch op.kind {
		case '+':
			sign = "+ "
		case '-':
			sign = "- "
		}
		oldStr := blankNum
		if (op.kind == ' ' || op.kind == '-') && op.oldN > 0 {
			oldStr = fmt.Sprintf("%*d", numW, op.oldN+lineOffset)
		}
		newStr := blankNum
		if (op.kind == ' ' || op.kind == '+') && op.newN > 0 {
			newStr = fmt.Sprintf("%*d", numW, op.newN+lineOffset)
		}
		firstPrefix := rule.Append(oldStr+" "+newStr+" ", gutterSt).Append(sign, signSt)
		txt := expandTabs(op.text)
		var changed []byteSpan
		if i < len(intraline) {
			changed = intraline[i]
		}
		var styled render.Line
		switch op.kind {
		case '-':
			styled = renderDiffCodeLine(txt, lang, '-', &oldLex, changed, th)
		case '+':
			styled = renderDiffCodeLine(txt, lang, '+', &newLex, changed, th)
		default:
			styled = renderDiffCodeLine(txt, lang, ' ', &oldLex, nil, th)
			_, newLex = lexLine(txt, lang, newLex)
		}
		wrapped, wm := wrapLineMeta(styled, codeW)
		if len(wrapped) == 0 {
			wrapped = []render.Line{nil}
			wm = []rowMeta{{}}
		}
		addChromeMeta(wm, prefixW)
		for j, seg := range wrapped {
			if maxLines > 0 && rendered >= maxLines {
				omittedRows += (len(wrapped) - j) + (len(ops) - i - 1)
				break
			}
			if j == 0 {
				out = append(out, firstPrefix.Concat(seg).Truncate(width))
			} else {
				out = append(out, contPrefix.Concat(seg).Truncate(width))
			}
			meta = append(meta, wm[j])
			rendered++
		}
		if omittedRows > 0 {
			break
		}
	}
	if omittedRows > 0 {
		out = append(out, rule.Append(fmt.Sprintf("%s +%d more diff rows", g.Ellipsis, omittedRows), subtle).Truncate(width))
		meta = append(meta, rowMeta{chromeCols: rule.Width()})
	}
	return out, meta
}

// computeOpIntralineSpans pairs contiguous '-' and '+' runs in ops and returns
// per-op changed byte spans (indexed by op position, computed on tab-expanded text).
func computeOpIntralineSpans(ops []diffOp) [][]byteSpan {
	out := make([][]byteSpan, len(ops))
	for i := 0; i < len(ops); {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		dels := make([]int, 0, 4)
		adds := make([]int, 0, 4)
		for i < len(ops) && ops[i].kind != ' ' {
			switch ops[i].kind {
			case '-':
				dels = append(dels, i)
			case '+':
				adds = append(adds, i)
			}
			i++
		}
		n := len(dels)
		if len(adds) < n {
			n = len(adds)
		}
		for k := 0; k < n; k++ {
			oldTxt := expandTabs(ops[dels[k]].text)
			newTxt := expandTabs(ops[adds[k]].text)
			oldSpans, newSpans := computeIntralineSpans(oldTxt, newTxt)
			out[dels[k]] = oldSpans
			out[adds[k]] = newSpans
		}
	}
	return out
}

// wrapSideCell formats and soft-wraps a single side-by-side diff cell so
// continuation rows carry a blank gutter matching the line-number and sign prefix.
// The metadata it returns beside the rows is that of the code alone.
func wrapSideCell(lineNum int, sign byte, code render.Line, signSt, gutterSt render.Style, numW, codeW, colW int) ([]render.Line, []rowMeta) {
	numStr := strings.Repeat(" ", numW)
	if lineNum > 0 {
		numStr = fmt.Sprintf("%*d", numW, lineNum)
	}
	firstPrefix := render.Styled(numStr+" ", gutterSt).Append(string(sign)+" ", signSt)
	contPrefix := render.Styled(strings.Repeat(" ", numW+3), gutterSt)
	wrapped, meta := wrapLineMeta(code, codeW)
	if len(wrapped) == 0 {
		return []render.Line{firstPrefix.Truncate(colW)}, []rowMeta{{}}
	}
	rows := make([]render.Line, len(wrapped))
	rows[0] = firstPrefix.Concat(wrapped[0]).Truncate(colW)
	for j := 1; j < len(wrapped); j++ {
		rows[j] = contPrefix.Concat(wrapped[j]).Truncate(colW)
	}
	return rows, meta
}

// sideMetaAt is one side's part of row r of a pair, from that side's rows.
func sideMetaAt(rm []rowMeta, r int) sideMeta {
	if r >= len(rm) {
		return sideMeta{}
	}
	return sideMeta{present: true, wrapped: rm[r].softWrapped, wrapSpaces: rm[r].wrapSpaces}
}

// renderSideBySide pairs deleted and added runs side by side for wide terminals.
func renderSideBySide(ops []diffOp, lineOffset int, lang string, th Theme, bg render.Color, width int, maxLines int) []render.Line {
	lines, _ := renderSideBySideWithMeta(ops, lineOffset, lang, th, bg, width, maxLines)
	return lines
}

func renderSideBySideWithMeta(ops []diffOp, lineOffset int, lang string, th Theme, bg render.Color, width int, maxLines int) ([]render.Line, []rowMeta) {
	g := th.Glyphs()
	sep := " │ "
	if !th.Unicode {
		sep = " | "
	}
	sepW := render.StringWidth(sep)
	colW := (width - sepW) / 2
	if colW < 20 {
		colW = 20
	}
	sepStyled := render.Styled(sep, diffRuleStyle(th, bg))
	delStyle := diffLineStyle('-', th, bg)
	addStyle := diffLineStyle('+', th, bg)
	ctxStyle := diffLineStyle(' ', th, bg)
	gutterSt := diffSubtleStyle(th, bg)
	baseSt := render.Style{Fg: th.Fg, Bg: bg}

	type sideCell struct {
		present bool
		lineNum int
		sign    byte
		text    string
		st      render.Style
	}
	type pair struct {
		left, right sideCell
	}

	maxLineNum := 0
	pairs := make([]pair, 0, len(ops))
	i := 0
	for i < len(ops) {
		if ops[i].kind == ' ' {
			ln := 0
			if ops[i].oldN > 0 {
				ln = ops[i].oldN + lineOffset
				if ln > maxLineNum {
					maxLineNum = ln
				}
			}
			rn := 0
			if ops[i].newN > 0 {
				rn = ops[i].newN + lineOffset
				if rn > maxLineNum {
					maxLineNum = rn
				}
			}
			pairs = append(pairs, pair{
				left:  sideCell{present: true, lineNum: ln, sign: ' ', text: ops[i].text, st: ctxStyle},
				right: sideCell{present: true, lineNum: rn, sign: ' ', text: ops[i].text, st: ctxStyle},
			})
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
			var p pair
			if k < len(dels) {
				ln := 0
				if dels[k].oldN > 0 {
					ln = dels[k].oldN + lineOffset
					if ln > maxLineNum {
						maxLineNum = ln
					}
				}
				p.left = sideCell{present: true, lineNum: ln, sign: '-', text: dels[k].text, st: delStyle}
			}
			if k < len(adds) {
				rn := 0
				if adds[k].newN > 0 {
					rn = adds[k].newN + lineOffset
					if rn > maxLineNum {
						maxLineNum = rn
					}
				}
				p.right = sideCell{present: true, lineNum: rn, sign: '+', text: adds[k].text, st: addStyle}
			}
			pairs = append(pairs, p)
		}
	}

	numW := 3
	for n := maxLineNum; n >= 1000; n /= 10 {
		numW++
	}
	codeW := colW - (numW + 3)
	if codeW < 1 {
		codeW = 1
	}

	capOut := len(pairs)
	if maxLines > 0 && capOut > maxLines {
		capOut = maxLines
	}
	out := make([]render.Line, 0, capOut+2)
	meta := make([]rowMeta, 0, capOut+2)
	out = append(out,
		render.Styled("BEFORE", gutterSt).Pad(colW, baseSt).
			Concat(sepStyled).
			Append("AFTER", gutterSt).Truncate(width))
	meta = append(meta, rowMeta{chrome: true})

	var oldLex, newLex lexState
	rendered := 0
	omittedRows := 0
	for idx, p := range pairs {
		if maxLines > 0 && rendered >= maxLines {
			omittedRows += len(pairs) - idx
			break
		}
		var leftTxt, rightTxt string
		if p.left.present {
			leftTxt = expandTabs(p.left.text)
		}
		if p.right.present {
			rightTxt = expandTabs(p.right.text)
		}
		var leftChanged, rightChanged []byteSpan
		if p.left.present && p.right.present && p.left.sign == '-' && p.right.sign == '+' {
			leftChanged, rightChanged = computeIntralineSpans(leftTxt, rightTxt)
		}
		var leftRows, rightRows []render.Line
		var leftMeta, rightMeta []rowMeta
		if p.left.present {
			leftCode := renderDiffCodeLine(leftTxt, lang, p.left.sign, &oldLex, leftChanged, th)
			leftRows, leftMeta = wrapSideCell(p.left.lineNum, p.left.sign, leftCode, p.left.st, gutterSt, numW, codeW, colW)
		}
		if p.right.present {
			rightCode := renderDiffCodeLine(rightTxt, lang, p.right.sign, &newLex, rightChanged, th)
			rightRows, rightMeta = wrapSideCell(p.right.lineNum, p.right.sign, rightCode, p.right.st, gutterSt, numW, codeW, colW)
		}
		h := len(leftRows)
		if len(rightRows) > h {
			h = len(rightRows)
		}
		if h == 0 {
			h = 1
		}
		for r := 0; r < h; r++ {
			if maxLines > 0 && rendered >= maxLines {
				omittedRows += (h - r) + (len(pairs) - idx - 1)
				break
			}
			var l, ri render.Line
			if r < len(leftRows) {
				l = leftRows[r]
			}
			if r < len(rightRows) {
				ri = rightRows[r]
			}
			row := l.Truncate(colW).Pad(colW, baseSt).
				Concat(sepStyled).
				Concat(ri.Truncate(colW))
			out = append(out, row.Truncate(width))
			meta = append(meta, rowMeta{chromeCols: numW + 3, split: &splitMeta{
				leftEnd:    codeW - 1,
				rightStart: colW + sepW - (numW + 3),
				rightText:  colW + sepW,
				left:       sideMetaAt(leftMeta, r),
				right:      sideMetaAt(rightMeta, r),
			}})
			rendered++
		}
		if omittedRows > 0 {
			break
		}
	}
	if omittedRows > 0 {
		out = append(out, render.Styled(fmt.Sprintf("%s +%d more diff rows", g.Ellipsis, omittedRows), gutterSt).Truncate(width))
		meta = append(meta, rowMeta{})
	}
	return out, meta
}
