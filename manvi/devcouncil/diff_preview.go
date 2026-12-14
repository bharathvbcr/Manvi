package devcouncil

import (
	"fmt"
	"strings"
)

const (
	// maxDiffPreviewReadBytes caps how many bytes of an existing pinned file
	// are read to construct an approval diff preview so large files never stall
	// escalation or blow up memory.
	maxDiffPreviewReadBytes = 64 * 1024
	// maxDiffPreviewLines caps the number of lines in a generated diff preview.
	maxDiffPreviewLines = 80
	// maxDiffPreviewBytes caps the serialized byte size of a generated diff preview.
	maxDiffPreviewBytes = 16 * 1024
)

// applyPatchContent applies a patch_file replacement to content in memory.
// Both patchFile execution and pre-escalation diff preview generation share it.
func applyPatchContent(content, path, target, replacement string, startLine, endLine int, allowMultiple bool) (string, error) {
	if startLine > 0 || endLine > 0 {
		lines := strings.Split(content, "\n")
		totalLines := len(lines)

		start := startLine
		if start < 1 {
			start = 1
		}
		end := endLine
		if end < 1 || end > totalLines {
			end = totalLines
		}
		if start > end || start > totalLines {
			return "", fmt.Errorf("invalid line range [%d, %d] for file %s with %d lines",
				startLine, endLine, path, totalLines)
		}

		chunkLines := lines[start-1 : end]
		chunk := strings.Join(chunkLines, "\n")

		occurrences := strings.Count(chunk, target)
		if occurrences == 0 {
			return "", fmt.Errorf("target_content not found in lines %d-%d of %s", start, end, path)
		}
		if occurrences > 1 && !allowMultiple {
			return "", fmt.Errorf("target_content found %d times in lines %d-%d of %s; narrow the line range or set allow_multiple: true",
				occurrences, start, end, path)
		}

		var replacedChunk string
		if allowMultiple {
			replacedChunk = strings.ReplaceAll(chunk, target, replacement)
		} else {
			replacedChunk = strings.Replace(chunk, target, replacement, 1)
		}

		var newLines []string
		if start > 1 {
			newLines = append(newLines, lines[:start-1]...)
		}
		newLines = append(newLines, replacedChunk)
		if end < totalLines {
			newLines = append(newLines, lines[end:]...)
		}
		return strings.Join(newLines, "\n"), nil
	}

	occurrences := strings.Count(content, target)
	if occurrences == 0 {
		return "", fmt.Errorf("target_content not found in %s", path)
	}
	if occurrences > 1 && !allowMultiple {
		return "", fmt.Errorf("target_content found %d times in %s; specify start_line and end_line or set allow_multiple: true",
			occurrences, path)
	}
	if allowMultiple {
		return strings.ReplaceAll(content, target, replacement), nil
	}
	return strings.Replace(content, target, replacement, 1), nil
}

// Notices a preview carries when it cannot show the whole change. Each one says
// what is missing, so a preview that is partial never reads as a complete one:
// the operator is deciding on what the card shows.
const (
	previewClippedNotice  = "... (the change is larger than the 64 KiB preview limit; what lies past it is not shown)"
	previewOutsideNotice  = "... (the existing file is outside the repository and was not read: the lines above are the whole new content, not an addition to it)"
	previewSnippetNotice  = "... (the file could not be read for a preview: this shows only the target text and its replacement, not their place in the file)"
	previewUnreadableHead = "existing file not previewed"
)

// clipPreviewInput cuts s to the preview read limit, at the last line break
// inside it so no line is shown half-written, and reports whether it cut.
func clipPreviewInput(s string) (string, bool) {
	if len(s) <= maxDiffPreviewReadBytes {
		return s, false
	}
	s = s[:maxDiffPreviewReadBytes]
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[:i+1]
	}
	return s, true
}

// withPreviewNotices appends each notice on a line of its own after the
// bounded diff. The notices are fixed text, so they never push the preview
// meaningfully past its bound.
func withPreviewNotices(diff string, notices ...string) string {
	for _, n := range notices {
		if n == "" {
			continue
		}
		if diff == "" {
			diff = n
			continue
		}
		diff += "\n" + n
	}
	return diff
}

func writeDiffPreview(target string, pinned *pinnedTarget, creating bool, after string) string {
	var before, outside string
	switch {
	case pinned != nil && pinned.targetExisted:
		data, err := pinned.Read(maxDiffPreviewReadBytes)
		if err != nil {
			// Too large, or refused by the pinned read (a second name, a swapped
			// directory): say which rather than stall the escalation or fail it.
			return boundDiffPreview(fmt.Sprintf("--- a/%s\n+++ b/%s\n (%s: %v)", target, target, previewUnreadableHead, err))
		}
		before = string(data)
		creating = false
	case pinned == nil && !creating:
		// No pin means the path is outside the repository, and nothing here
		// reads outside it. Without the notice the preview would show an
		// overwrite as a file made of nothing but additions.
		outside = previewOutsideNotice
	}
	after, clipped := clipPreviewInput(after)
	var clippedNotice string
	if clipped {
		clippedNotice = previewClippedNotice
	}
	return withPreviewNotices(buildUnifiedDiffPreview(target, before, after, creating, false), outside, clippedNotice)
}

func deleteDiffPreview(target string, pinned *pinnedTarget) string {
	if pinned == nil || !pinned.targetExisted {
		return ""
	}
	data, err := pinned.Read(maxDiffPreviewReadBytes)
	if err != nil {
		return boundDiffPreview(fmt.Sprintf("--- a/%s\n+++ /dev/null\n (%s: %v)", target, previewUnreadableHead, err))
	}
	return buildUnifiedDiffPreview(target, string(data), "", false, true)
}

func patchDiffPreview(target string, pinned *pinnedTarget, path, targetContent, replacement string, startLine, endLine int, allowMultiple bool) string {
	if pinned != nil && pinned.targetExisted {
		data, err := pinned.Read(maxDiffPreviewReadBytes)
		if err == nil {
			before := string(data)
			if after, patchErr := applyPatchContent(before, path, targetContent, replacement, startLine, endLine, allowMultiple); patchErr == nil {
				after, clipped := clipPreviewInput(after)
				var clippedNotice string
				if clipped {
					clippedNotice = previewClippedNotice
				}
				return withPreviewNotices(buildUnifiedDiffPreview(target, before, after, false, false), clippedNotice)
			}
		}
	}
	// Fall back to diffing the proposed target/replacement snippet if the file
	// exceeds the preview read cap or cannot be read before approval, and say
	// so: the hunk's line numbers are the snippet's, not the file's.
	tc, tcClipped := clipPreviewInput(targetContent)
	rc, rcClipped := clipPreviewInput(replacement)
	var clippedNotice string
	if tcClipped || rcClipped {
		clippedNotice = previewClippedNotice
	}
	return withPreviewNotices(buildUnifiedDiffPreview(target, tc, rc, false, false), previewSnippetNotice, clippedNotice)
}

func isBinaryPreview(s string) bool {
	return strings.IndexByte(s, 0) >= 0
}

type previewDiffOp struct {
	kind byte
	text string
	oldN int
	newN int
}

func buildUnifiedDiffPreview(target, before, after string, pureCreate, pureDelete bool) string {
	if isBinaryPreview(before) || isBinaryPreview(after) {
		return boundDiffPreview(fmt.Sprintf("--- a/%s\n+++ b/%s\n (binary file preview omitted)", target, target))
	}
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(strings.TrimRight(s, "\n"), "\n")
	}
	a, b := split(before), split(after)
	if len(a) == 0 && len(b) == 0 {
		return ""
	}

	// Trim shared prefix and suffix first.
	pref := 0
	for pref < len(a) && pref < len(b) && a[pref] == b[pref] {
		pref++
	}
	aEnd, bEnd := len(a), len(b)
	for aEnd > pref && bEnd > pref && a[aEnd-1] == b[bEnd-1] {
		aEnd--
		bEnd--
	}

	var ops []previewDiffOp
	const ctxLines = 2
	ctxStart := pref - ctxLines
	if ctxStart < 0 {
		ctxStart = 0
	}
	for i := ctxStart; i < pref; i++ {
		ops = append(ops, previewDiffOp{kind: ' ', text: a[i], oldN: i + 1, newN: i + 1})
	}

	midA, midB := a[pref:aEnd], b[pref:bEnd]
	if len(midA)*len(midB) <= 40000 && len(midA) > 0 && len(midB) > 0 {
		ops = append(ops, previewLCSDiff(midA, midB, pref+1, pref+1)...)
	} else {
		for i, l := range midA {
			ops = append(ops, previewDiffOp{kind: '-', text: l, oldN: pref + i + 1})
		}
		for i, l := range midB {
			ops = append(ops, previewDiffOp{kind: '+', text: l, newN: pref + i + 1})
		}
	}

	tailCount := len(a) - aEnd
	if tailCount > ctxLines {
		tailCount = ctxLines
	}
	for i := 0; i < tailCount; i++ {
		ops = append(ops, previewDiffOp{
			kind: ' ',
			text: a[aEnd+i],
			oldN: aEnd + i + 1,
			newN: bEnd + i + 1,
		})
	}
	if len(ops) == 0 {
		return ""
	}

	var oldCount, newCount, firstOld, firstNew int
	for _, op := range ops {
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
	oldStart, newStart := firstOld, firstNew
	if oldCount == 0 {
		if pureCreate {
			oldStart = 0
		} else if firstNew > 0 {
			oldStart = firstNew - 1
		}
	}
	if newCount == 0 {
		if pureDelete {
			newStart = 0
		} else if firstOld > 0 {
			newStart = firstOld - 1
		}
	}

	var sb strings.Builder
	switch {
	case pureDelete:
		fmt.Fprintf(&sb, "--- a/%s\n+++ /dev/null\n", target)
	case pureCreate:
		fmt.Fprintf(&sb, "--- /dev/null\n+++ b/%s\n", target)
	default:
		fmt.Fprintf(&sb, "--- a/%s\n+++ b/%s\n", target, target)
	}
	fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	for _, op := range ops {
		sb.WriteByte(op.kind)
		sb.WriteString(op.text)
		sb.WriteByte('\n')
		if sb.Len() >= maxDiffPreviewBytes+512 {
			break
		}
	}
	return boundDiffPreview(strings.TrimRight(sb.String(), "\n"))
}

func previewLCSDiff(a, b []string, oldBase, newBase int) []previewDiffOp {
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
	var ops []previewDiffOp
	i, j := 0, 0
	for i < m && j < n {
		switch {
		case a[i] == b[j]:
			ops = append(ops, previewDiffOp{kind: ' ', text: a[i], oldN: oldBase + i, newN: newBase + j})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, previewDiffOp{kind: '-', text: a[i], oldN: oldBase + i})
			i++
		default:
			ops = append(ops, previewDiffOp{kind: '+', text: b[j], newN: newBase + j})
			j++
		}
	}
	for ; i < m; i++ {
		ops = append(ops, previewDiffOp{kind: '-', text: a[i], oldN: oldBase + i})
	}
	for ; j < n; j++ {
		ops = append(ops, previewDiffOp{kind: '+', text: b[j], newN: newBase + j})
	}
	return ops
}

// boundDiffPreview enforces both line and byte limits on an approval diff
// preview so oversized diffs cannot stall escalation or bloat memory.
func boundDiffPreview(diff string) string {
	if diff == "" {
		return ""
	}
	lines := strings.Split(diff, "\n")
	truncated := false
	if len(lines) > maxDiffPreviewLines {
		lines = lines[:maxDiffPreviewLines]
		truncated = true
	}
	var sb strings.Builder
	for i, l := range lines {
		addLen := len(l)
		if i > 0 {
			addLen++
		}
		if sb.Len()+addLen > maxDiffPreviewBytes {
			truncated = true
			break
		}
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(l)
	}
	if truncated {
		const marker = "\n... (diff preview truncated)"
		if sb.Len()+len(marker) <= maxDiffPreviewBytes+len(marker) {
			sb.WriteString(marker)
		}
	}
	return sb.String()
}
