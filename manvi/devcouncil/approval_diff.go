package devcouncil

import (
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	maxApprovalDiffReadBytes = 256 << 10
	maxApprovalDiffLines     = 80
	maxApprovalDiffBytes     = 8 << 10
	approvalDiffContext      = 2
	maxApprovalLCSCells      = 40000
)

type diffLineOp struct {
	kind byte // ' ', '-', '+'
	text string
	oldN int // 1-based line number in before, or 0 for '+'
	newN int // 1-based line number in after, or 0 for '-'
}

// readForApprovalDiff reads up to maxApprovalDiffReadBytes of the target file
// for an approval diff preview, preferring the pinned descriptor handle so
// symlink/TOCTOU guarantees remain intact.
func readForApprovalDiff(pinned *pinnedTarget, fallbackFull string) (string, bool) {
	if pinned != nil {
		if !pinned.targetExisted {
			return "", true
		}
		data, err := pinned.Read(maxApprovalDiffReadBytes)
		if err != nil {
			return "", false
		}
		return string(data), true
	}
	if fallbackFull == "" {
		return "", false
	}
	f, err := os.Open(fallbackFull)
	if err != nil {
		if os.IsNotExist(err) {
			return "", true
		}
		return "", false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxApprovalDiffReadBytes))
	if err != nil {
		return "", false
	}
	return string(data), true
}

// buildApprovalDiff builds a bounded unified diff preview for a file write,
// patch, or deletion approval prompt.
func buildApprovalDiff(path, before, after string, creating, deleting bool) string {
	if strings.IndexByte(before, 0) >= 0 || strings.IndexByte(after, 0) >= 0 {
		return "(binary file diff omitted)"
	}
	if !creating && !deleting && before == after {
		return ""
	}

	oldLines := splitDiffLines(before)
	newLines := splitDiffLines(after)

	oldHeader := "--- a/" + path
	if creating {
		oldHeader = "--- /dev/null"
	}
	newHeader := "+++ b/" + path
	if deleting {
		newHeader = "+++ /dev/null"
	}

	ops := computeDiffOps(oldLines, newLines)
	hunks := groupDiffHunks(ops, approvalDiffContext)
	if len(hunks) == 0 {
		return ""
	}

	out := []string{oldHeader, newHeader}
	totalBytes := len(oldHeader) + len(newHeader) + 2
	truncated := false

	appendLine := func(line string) bool {
		if len(out) >= maxApprovalDiffLines || totalBytes+len(line)+1 > maxApprovalDiffBytes {
			truncated = true
			return false
		}
		out = append(out, line)
		totalBytes += len(line) + 1
		return true
	}

	for _, hunk := range hunks {
		header := formatHunkHeader(hunk)
		if !appendLine(header) {
			break
		}
		for _, op := range hunk {
			if !appendLine(string(op.kind) + op.text) {
				break
			}
		}
		if truncated {
			break
		}
	}
	if truncated {
		out = append(out, "... (diff truncated)")
	}
	return strings.Join(out, "\n")
}

func splitDiffLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func computeDiffOps(oldLines, newLines []string) []diffLineOp {
	// Trim common prefix and suffix first to keep DP tiny on localized edits.
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}

	ops := make([]diffLineOp, 0, len(oldLines)+len(newLines))
	for i := 0; i < prefix; i++ {
		ops = append(ops, diffLineOp{kind: ' ', text: oldLines[i], oldN: i + 1, newN: i + 1})
	}

	midOld := oldLines[prefix : len(oldLines)-suffix]
	midNew := newLines[prefix : len(newLines)-suffix]
	n, m := len(midOld), len(midNew)

	if n == 0 {
		for j, line := range midNew {
			ops = append(ops, diffLineOp{kind: '+', text: line, newN: prefix + j + 1})
		}
	} else if m == 0 {
		for i, line := range midOld {
			ops = append(ops, diffLineOp{kind: '-', text: line, oldN: prefix + i + 1})
		}
	} else if n*m > maxApprovalLCSCells {
		for i, line := range midOld {
			ops = append(ops, diffLineOp{kind: '-', text: line, oldN: prefix + i + 1})
		}
		for j, line := range midNew {
			ops = append(ops, diffLineOp{kind: '+', text: line, newN: prefix + j + 1})
		}
	} else {
		// Standard LCS DP table over the trimmed middle slice.
		dp := make([][]int, n+1)
		for i := range dp {
			dp[i] = make([]int, m+1)
		}
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if midOld[i] == midNew[j] {
					dp[i][j] = dp[i+1][j+1] + 1
				} else if dp[i+1][j] >= dp[i][j+1] {
					dp[i][j] = dp[i+1][j]
				} else {
					dp[i][j] = dp[i][j+1]
				}
			}
		}
		i, j := 0, 0
		for i < n && j < m {
			if midOld[i] == midNew[j] {
				ops = append(ops, diffLineOp{kind: ' ', text: midOld[i], oldN: prefix + i + 1, newN: prefix + j + 1})
				i++
				j++
			} else if dp[i+1][j] >= dp[i][j+1] {
				ops = append(ops, diffLineOp{kind: '-', text: midOld[i], oldN: prefix + i + 1})
				i++
			} else {
				ops = append(ops, diffLineOp{kind: '+', text: midNew[j], newN: prefix + j + 1})
				j++
			}
		}
		for i < n {
			ops = append(ops, diffLineOp{kind: '-', text: midOld[i], oldN: prefix + i + 1})
			i++
		}
		for j < m {
			ops = append(ops, diffLineOp{kind: '+', text: midNew[j], newN: prefix + j + 1})
			j++
		}
	}

	oldBase := len(oldLines) - suffix
	newBase := len(newLines) - suffix
	for k := 0; k < suffix; k++ {
		ops = append(ops, diffLineOp{kind: ' ', text: oldLines[oldBase+k], oldN: oldBase + k + 1, newN: newBase + k + 1})
	}
	return ops
}

func groupDiffHunks(ops []diffLineOp, context int) [][]diffLineOp {
	var hunks [][]diffLineOp
	i := 0
	for i < len(ops) {
		for i < len(ops) && ops[i].kind == ' ' {
			i++
		}
		if i >= len(ops) {
			break
		}
		start := i - context
		if start < 0 {
			start = 0
		}
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			// Measure run of context lines.
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run < len(ops) && run-end <= 2*context {
				end = run
				continue
			}
			end = min(run, end+context)
			break
		}
		hunks = append(hunks, ops[start:end])
		i = end
	}
	return hunks
}

func formatHunkHeader(hunk []diffLineOp) string {
	oldStart, oldCount := 0, 0
	newStart, newCount := 0, 0
	for _, op := range hunk {
		if op.kind == ' ' || op.kind == '-' {
			if oldStart == 0 {
				oldStart = op.oldN
			}
			oldCount++
		}
		if op.kind == ' ' || op.kind == '+' {
			if newStart == 0 {
				newStart = op.newN
			}
			newCount++
		}
	}
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, oldCount, newStart, newCount)
}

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
