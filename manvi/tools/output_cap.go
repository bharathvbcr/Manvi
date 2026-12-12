package tools

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// TruncateHeadTail shortens text to at most maxBytes, keeping head and tail
// lines and inserting marker(omittedLines, omittedBytes) between them.
//
// When there are fewer than 8 lines or line-wise truncation cannot fit within
// maxBytes, it cuts on a UTF-8 rune boundary so the result is always valid
// UTF-8. It returns the resulting text and whether truncation occurred.
func TruncateHeadTail(text string, maxBytes int, marker func(omittedLines, omittedBytes int) string) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}

	lines := strings.Split(text, "\n")
	if len(lines) >= 8 {
		// Reserve space for the worst-case marker so the result never
		// overshoots maxBytes. len(lines) and len(text) are upper bounds on
		// omittedLines and omittedBytes respectively.
		worstMarker := marker(len(lines), len(text))
		budget := maxBytes - len(worstMarker) - 1
		half := budget / 2
		var head []string
		usedHead := 0
		for _, ln := range lines {
			if usedHead+len(ln)+1 > half {
				break
			}
			head = append(head, ln)
			usedHead += len(ln) + 1
		}
		var tail []string
		usedTail := 0
		for i := len(lines) - 1; i >= len(head); i-- {
			if usedTail+len(lines[i])+1 > half {
				break
			}
			tail = append([]string{lines[i]}, tail...)
			usedTail += len(lines[i]) + 1
		}
		omittedLines := len(lines) - len(head) - len(tail)
		if omittedLines > 0 && len(head)+len(tail) > 0 {
			omittedBytes := 0
			for i := len(head); i < len(lines)-len(tail); i++ {
				omittedBytes += len(lines[i]) + 1
			}
			var b strings.Builder
			for _, ln := range head {
				b.WriteString(ln)
				b.WriteString("\n")
			}
			b.WriteString(marker(omittedLines, omittedBytes))
			b.WriteString("\n")
			for i, ln := range tail {
				b.WriteString(ln)
				if i < len(tail)-1 {
					b.WriteString("\n")
				}
			}
			if out := b.String(); len(out) < len(text) && len(out) <= maxBytes {
				return out, true
			}
		}
	}

	// Few lines, or the line-wise attempt did not fit: cut on a UTF-8 rune
	// boundary while reserving space for the omission marker.
	worstMarker := marker(0, len(text))
	keepBytes := maxBytes - len(worstMarker) - 1
	if keepBytes < 0 {
		keepBytes = 0
	}
	prefix := clipUTF8Bytes(text, keepBytes)
	omittedBytes := len(text) - len(prefix)
	actualMarker := marker(0, omittedBytes)
	var out string
	if prefix == "" {
		out = actualMarker
	} else {
		out = prefix + "\n" + actualMarker
	}
	if len(out) >= len(text) {
		return text, false
	}
	return out, true
}

// clipUTF8Bytes returns the longest prefix of s that is at most maxBytes long
// and ends on a valid UTF-8 rune boundary.
func clipUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// outputCapMarker builds the PostExecute omission notice for toolName.
func outputCapMarker(toolName string) func(omittedLines, omittedBytes int) string {
	hint := ""
	if toolName == "devcouncil_read_file" {
		hint = "; use offset and limit or devcouncil_grep to inspect omitted sections"
	}
	return func(omittedLines, omittedBytes int) string {
		if omittedLines > 0 {
			return fmt.Sprintf("[output truncated to fit turn budget: %d line(s) (%d bytes) omitted%s]",
				omittedLines, omittedBytes, hint)
		}
		return fmt.Sprintf("[output truncated to fit turn budget: %d bytes omitted%s]",
			omittedBytes, hint)
	}
}

// capTextToBytes truncates text to fit within maxBytes using TruncateHeadTail,
// falling back to a compact marker or UTF-8 clip when maxBytes is too small for
// the full notice.
func capTextToBytes(toolName, text string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}
	if out, truncated := TruncateHeadTail(text, maxBytes, outputCapMarker(toolName)); truncated && len(out) <= maxBytes {
		return out, true
	}
	shortMarker := func(_, omittedBytes int) string {
		return fmt.Sprintf("[output truncated: %d bytes omitted]", omittedBytes)
	}
	if out, truncated := TruncateHeadTail(text, maxBytes, shortMarker); truncated && len(out) <= maxBytes {
		return out, true
	}
	return clipUTF8Bytes(text, maxBytes), true
}

// capContentToBytes caps the combined byte length of all llm.TextBlock entries
// in content to maxBytes while preserving llm.ImageBlock entries in order.
// It returns the new content slice and whether any block was truncated.
func capContentToBytes(toolName string, content llm.Content, maxBytes int) (llm.Content, bool) {
	if maxBytes <= 0 || len(content) == 0 {
		return content, false
	}
	totalText := 0
	textIndices := make([]int, 0, len(content))
	for i, block := range content {
		if tb, ok := block.(llm.TextBlock); ok {
			totalText += len(tb.Text)
			textIndices = append(textIndices, i)
		}
	}
	if totalText <= maxBytes || len(textIndices) == 0 {
		return content, false
	}

	// Water-filling allocation: keep small text blocks whole and distribute
	// the remaining budget across oversized text blocks.
	keepWhole := make([]bool, len(textIndices))
	remBudget := maxBytes
	remCount := len(textIndices)
	for remCount > 0 {
		progressed := false
		share := remBudget / remCount
		for idx, ci := range textIndices {
			if keepWhole[idx] {
				continue
			}
			tb := content[ci].(llm.TextBlock)
			if len(tb.Text) <= share {
				keepWhole[idx] = true
				remBudget -= len(tb.Text)
				remCount--
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}

	out := make(llm.Content, len(content))
	copy(out, content)
	truncated := false
	for idx, ci := range textIndices {
		if keepWhole[idx] {
			continue
		}
		share := 0
		if remCount > 0 {
			share = remBudget / remCount
		}
		tb := content[ci].(llm.TextBlock)
		capped, did := capTextToBytes(toolName, tb.Text, share)
		if did {
			truncated = true
		}
		out[ci] = llm.TextBlock{Text: capped}
		remBudget -= len(capped)
		remCount--
	}
	return out, truncated
}

// EnableOutputCap registers a stateless PostExecute listener that caps tool
// outputs to View.MaxBytes when a View is attached to the call context (unless
// View.DeferCap is set by a container tool that bounds output itself).
//
// When output is truncated, Result.OnShown is cleared so deferred side effects
// such as devcouncil_read_file's read-in-full mark never fire for partial views.
// Calling EnableOutputCap more than once on the same registry is a no-op.
func (r *Registry) EnableOutputCap() error {
	r.mu.Lock()
	if r.outputCapEnabled || r.bus == nil {
		r.mu.Unlock()
		return nil
	}
	b := r.bus
	r.outputCapEnabled = true
	r.mu.Unlock()

	_, err := bus.OnWaterfall(b, func(e PostExecute, next bus.Next[PostExecute]) PostExecute {
		view, ok := ViewFrom(e.Ctx)
		if !ok || view.MaxBytes <= 0 || view.DeferCap {
			return next(e)
		}
		if len(e.Result.Content) > 0 {
			if capped, truncated := capContentToBytes(e.Call.Name, e.Result.Content, view.MaxBytes); truncated {
				e.Result.Content = capped
				e.Result.OnShown = nil
			}
		} else if len(e.Result.Text) > view.MaxBytes {
			if capped, truncated := capTextToBytes(e.Call.Name, e.Result.Text, view.MaxBytes); truncated {
				e.Result.Text = capped
				e.Result.OnShown = nil
			}
		}
		return next(e)
	})
	if err != nil {
		r.mu.Lock()
		r.outputCapEnabled = false
		r.mu.Unlock()
		return err
	}
	return nil
}
