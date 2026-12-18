package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// TruncateHeadTailSpan describes the result of TruncateHeadTail as zero-copy
// slices of the input text plus omission counts, allowing callers to inspect
// length or estimate tokens without allocating the concatenated string.
type TruncateHeadTailSpan struct {
	Head         string
	Tail         string
	OmittedLines int
	OmittedBytes int
	LineWise     bool
	Truncated    bool
}

// PlanTruncateHeadTail locates the head and tail byte spans that
// TruncateHeadTail would keep without allocating the output string or a split
// line slice. markerLen reports the byte length of the omission marker for a
// given (omittedLines, omittedBytes) pair.
func PlanTruncateHeadTail(text string, maxBytes int, markerLen func(omittedLines, omittedBytes int) int) TruncateHeadTailSpan {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return TruncateHeadTailSpan{}
	}

	numLines := strings.Count(text, "\n") + 1
	if numLines >= 8 {
		// Reserve space for the worst-case marker so the result never
		// overshoots maxBytes. numLines and len(text) are upper bounds on
		// omittedLines and omittedBytes respectively.
		worstLen := markerLen(numLines, len(text))
		budget := maxBytes - worstLen - 1
		half := budget / 2

		headCount := 0
		headEnd := 0
		usedHead := 0
		for headCount < numLines {
			nl := strings.IndexByte(text[headEnd:], '\n')
			var lineLen int
			if nl < 0 {
				lineLen = len(text) - headEnd
			} else {
				lineLen = nl
			}
			if usedHead+lineLen+1 > half {
				break
			}
			headCount++
			usedHead += lineLen + 1
			if nl < 0 {
				headEnd = len(text)
				break
			}
			headEnd += nl + 1
		}

		tailCount := 0
		tailStart := len(text)
		usedTail := 0
		lineEnd := len(text)
		maxTail := numLines - headCount
		for tailCount < maxTail {
			nl := strings.LastIndexByte(text[:lineEnd], '\n')
			lineStart := nl + 1
			lineLen := lineEnd - lineStart
			if usedTail+lineLen+1 > half {
				break
			}
			tailCount++
			usedTail += lineLen + 1
			tailStart = lineStart
			if nl < 0 {
				break
			}
			lineEnd = nl
		}

		omittedLines := numLines - headCount - tailCount
		if omittedLines > 0 && headCount+tailCount > 0 {
			omittedBytes := tailStart - headEnd
			if tailCount == 0 {
				// The final line has no trailing '\n' in text, whereas the
				// line-wise byte count adds 1 per omitted line.
				omittedBytes = len(text) - headEnd + 1
			}
			actualLen := markerLen(omittedLines, omittedBytes)
			tailSpan := ""
			if tailCount > 0 {
				tailSpan = text[tailStart:]
			}
			outLen := headEnd + actualLen + 1 + len(tailSpan)
			if outLen < len(text) && outLen <= maxBytes {
				return TruncateHeadTailSpan{
					Head:         text[:headEnd],
					Tail:         tailSpan,
					OmittedLines: omittedLines,
					OmittedBytes: omittedBytes,
					LineWise:     true,
					Truncated:    true,
				}
			}
		}
	}

	// Few lines, or the line-wise attempt did not fit: cut on a UTF-8 rune
	// boundary while reserving space for the omission marker.
	worstLen := markerLen(0, len(text))
	keepBytes := maxBytes - worstLen - 1
	if keepBytes < 0 {
		keepBytes = 0
	}
	prefix := clipUTF8Bytes(text, keepBytes)
	omittedBytes := len(text) - len(prefix)
	actualLen := markerLen(0, omittedBytes)
	outLen := actualLen
	if prefix != "" {
		outLen = len(prefix) + 1 + actualLen
	}
	if outLen >= len(text) {
		return TruncateHeadTailSpan{}
	}
	return TruncateHeadTailSpan{
		Head:         prefix,
		OmittedLines: 0,
		OmittedBytes: omittedBytes,
		LineWise:     false,
		Truncated:    true,
	}
}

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

	var lastOL, lastOB int
	var lastMark string
	var hasLast bool
	getMark := func(ol, ob int) string {
		if hasLast && ol == lastOL && ob == lastOB {
			return lastMark
		}
		lastOL, lastOB = ol, ob
		lastMark = marker(ol, ob)
		hasLast = true
		return lastMark
	}

	span := PlanTruncateHeadTail(text, maxBytes, func(ol, ob int) int {
		return len(getMark(ol, ob))
	})
	if !span.Truncated {
		return text, false
	}

	actualMarker := getMark(span.OmittedLines, span.OmittedBytes)
	if span.LineWise {
		var b strings.Builder
		b.Grow(len(span.Head) + len(actualMarker) + 1 + len(span.Tail))
		b.WriteString(span.Head)
		b.WriteString(actualMarker)
		b.WriteByte('\n')
		b.WriteString(span.Tail)
		return b.String(), true
	}
	if span.Head == "" {
		return actualMarker, true
	}
	var b strings.Builder
	b.Grow(len(span.Head) + 1 + len(actualMarker))
	b.WriteString(span.Head)
	b.WriteByte('\n')
	b.WriteString(actualMarker)
	return b.String(), true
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

// toolTruncationHint returns an actionable narrowing hint for toolName when its
// output is truncated by PostExecute.
func toolTruncationHint(toolName string) string {
	switch toolName {
	case "devcouncil_read_file":
		return "use offset and limit or devcouncil_grep to inspect omitted sections"
	case "devcouncil_grep":
		return "narrow with a more specific pattern, restrict path, or lower max_results"
	case "devcouncil_find_files":
		return "narrow with a more specific pattern, restrict path, or lower max_results"
	case "devcouncil_list_dir":
		return "restrict path to a subdirectory or set recursive=false"
	default:
		return ""
	}
}

// outputCapMarker builds the PostExecute omission notice for toolName.
func outputCapMarker(toolName string) func(omittedLines, omittedBytes int) string {
	hint := ""
	if h := toolTruncationHint(toolName); h != "" {
		hint = "; " + h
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

// protectedJSONKeys are completeness and metadata keys that JSON-aware output
// capping never drops or shrinks in favor of keeping extra data items.
var protectedJSONKeys = map[string]bool{
	"truncated":              true,
	"withheld":               true,
	"skipped":                true,
	"note":                   true,
	"degraded":               true,
	"searched_nothing":       true,
	"candidates_truncated":   true,
	"limit":                  true,
	"count":                  true,
	"files_searched":         true,
	"files_listed":           true,
	"files_considered":       true,
	"ignore_rules_applied":   true,
	"pattern":                true,
	"path":                   true,
	"output_truncated":       true,
	"output_omitted_items":   true,
	"output_omitted_bytes":   true,
	"output_truncation_hint": true,
	// devcouncil_code / devcouncil_code_extended / navigation envelopes: the
	// statement that an answer is partial, and why, outranks its rows.
	"answer_is_partial":    true,
	"completeness":         true,
	"stale":                true,
	"index_notice":         true,
	"index_generation":     true,
	"kind":                 true,
	"walk_incomplete":      true,
	"coverage_gap":         true,
	"unrecorded_sites":     true,
	"unresolved_namesakes": true,
	"shared_envelope":      true,
}

type jsonShrinkField struct {
	key        string
	origBytes  int
	isArray    bool
	isObject   bool
	elems      []jsontext.Value
	elemPrefix []int // elemPrefix[i] is total bytes of elems[:i]
	objRaw     jsontext.Value
	strVal     string
	shrunk     bool
}

func marshalJSONWithCapMeta(obj map[string]jsontext.Value, omittedItems, omittedBytes int, hintRaw jsontext.Value) ([]byte, error) {
	obj["output_truncated"] = jsontext.Value("true")
	if omittedItems > 0 {
		obj["output_omitted_items"] = jsontext.Value(strconv.Itoa(omittedItems))
	} else {
		delete(obj, "output_omitted_items")
	}
	if omittedBytes > 0 {
		obj["output_omitted_bytes"] = jsontext.Value(strconv.Itoa(omittedBytes))
	} else {
		delete(obj, "output_omitted_bytes")
	}
	if len(hintRaw) > 0 {
		obj["output_truncation_hint"] = hintRaw
	}
	// Deterministic: map keys in sorted order, so the same oversized answer
	// always caps to the same bytes. encoding/json/v2 does not HTML-escape, so
	// `&&`, `<-` and `<T>` in code excerpts keep their bytes instead of growing
	// to \u0026-style escapes that spend the budget the cap is protecting.
	return json.Marshal(obj, json.Deterministic(true))
}

// capJSONObjectToBytes shrinks an oversized JSON object payload to at most
// maxBytes by trimming the largest non-protected array or string fields on
// whole-item / valid UTF-8 rune boundaries while preserving all scalar and
// completeness metadata fields intact.
//
// It returns ("", false) when text is not a JSON object, has no shrinkable
// fields, or maxBytes is too small to fit the metadata envelope, allowing the
// caller to fall back to TruncateHeadTail / clipUTF8Bytes.
func capJSONObjectToBytes(toolName, text string, maxBytes int) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return "", false
	}
	compact := jsontext.Value(trimmed)
	if err := compact.Compact(); err != nil {
		return "", false
	}
	if len(compact) <= maxBytes {
		return string(compact), true
	}

	var obj map[string]jsontext.Value
	if err := json.Unmarshal(compact, &obj); err != nil || len(obj) == 0 {
		return "", false
	}

	var fields []*jsonShrinkField
	for k, raw := range obj {
		if protectedJSONKeys[k] || len(raw) == 0 {
			continue
		}
		switch raw[0] {
		case '[':
			var elems []jsontext.Value
			if err := json.Unmarshal(raw, &elems); err != nil || len(elems) == 0 {
				continue
			}
			prefix := make([]int, len(elems)+1)
			for i, el := range elems {
				prefix[i+1] = prefix[i] + len(el)
			}
			fields = append(fields, &jsonShrinkField{
				key:        k,
				origBytes:  len(raw),
				isArray:    true,
				elems:      elems,
				elemPrefix: prefix,
			})
		case '"':
			var s string
			if err := json.Unmarshal(raw, &s); err != nil || len(s) == 0 {
				continue
			}
			fields = append(fields, &jsonShrinkField{
				key:       k,
				origBytes: len(raw),
				strVal:    s,
			})
		case '{':
			if len(raw) <= 2 {
				continue
			}
			fields = append(fields, &jsonShrinkField{
				key:       k,
				origBytes: len(raw),
				isObject:  true,
				objRaw:    raw,
			})
		}
	}
	if len(fields) == 0 {
		return "", false
	}

	var hintRaw jsontext.Value
	if hint := toolTruncationHint(toolName); hint != "" {
		b, err := json.Marshal(hint)
		if err != nil {
			return "", false
		}
		hintRaw = b
	}

	// Verify the minimal metadata envelope fits before mutating obj. If even
	// emptying every shrinkable field exceeds maxBytes, let the caller fall back.
	minObj := make(map[string]jsontext.Value, len(obj)+4)
	for k, v := range obj {
		minObj[k] = v
	}
	maxOmittedItems := 0
	maxOmittedBytes := 0
	for _, f := range fields {
		switch {
		case f.isArray:
			minObj[f.key] = jsontext.Value("[]")
			maxOmittedItems += len(f.elems)
			maxOmittedBytes += f.elemPrefix[len(f.elems)]
		case f.isObject:
			minObj[f.key] = jsontext.Value("{}")
			maxOmittedBytes += len(f.objRaw) - 2
		default:
			minObj[f.key] = jsontext.Value(`""`)
			maxOmittedBytes += len(f.strVal)
		}
	}
	if minOut, err := marshalJSONWithCapMeta(minObj, maxOmittedItems, maxOmittedBytes, hintRaw); err != nil || len(minOut) > maxBytes {
		return "", false
	}

	omittedItems := 0
	omittedBytes := 0
	for {
		var target *jsonShrinkField
		for _, f := range fields {
			if f.shrunk {
				continue
			}
			if target == nil || f.origBytes > target.origBytes || (f.origBytes == target.origBytes && f.key < target.key) {
				target = f
			}
		}
		if target == nil {
			return "", false
		}

		if target.isArray {
			n := len(target.elems)
			totalElemBytes := target.elemPrefix[n]
			emptyItems := omittedItems + n
			emptyBytes := omittedBytes + totalElemBytes
			obj[target.key] = jsontext.Value("[]")
			out, err := marshalJSONWithCapMeta(obj, emptyItems, emptyBytes, hintRaw)
			if err != nil {
				return "", false
			}
			if len(out) > maxBytes {
				omittedItems = emptyItems
				omittedBytes = emptyBytes
				target.shrunk = true
				continue
			}

			bestOut := out
			lo, hi := 0, n-1
			for lo < hi {
				mid := lo + (hi-lo+1)/2
				arrRaw, err := json.Marshal(target.elems[:mid])
				if err != nil {
					hi = mid - 1
					continue
				}
				obj[target.key] = arrRaw
				candItems := omittedItems + (n - mid)
				candBytes := omittedBytes + (totalElemBytes - target.elemPrefix[mid])
				candOut, err := marshalJSONWithCapMeta(obj, candItems, candBytes, hintRaw)
				if err == nil && len(candOut) <= maxBytes {
					lo = mid
					bestOut = candOut
				} else {
					hi = mid - 1
				}
			}
			return string(bestOut), true
		}

		if target.isObject {
			emptyBytes := omittedBytes + (len(target.objRaw) - 2)
			obj[target.key] = jsontext.Value("{}")
			out, err := marshalJSONWithCapMeta(obj, omittedItems, emptyBytes, hintRaw)
			if err != nil {
				return "", false
			}
			if len(out) > maxBytes {
				omittedBytes = emptyBytes
				target.shrunk = true
				continue
			}
			nestedBudget := maxBytes - len(out) + 2
			if cappedNested, ok := capJSONObjectToBytes(toolName, string(target.objRaw), nestedBudget); ok && len(cappedNested) <= nestedBudget {
				obj[target.key] = jsontext.Value(cappedNested)
				candBytes := omittedBytes + max(0, len(target.objRaw)-len(cappedNested))
				if candOut, err := marshalJSONWithCapMeta(obj, omittedItems, candBytes, hintRaw); err == nil && len(candOut) <= maxBytes {
					return string(candOut), true
				}
			}
			return string(out), true
		}

		emptyBytes := omittedBytes + len(target.strVal)
		obj[target.key] = jsontext.Value(`""`)
		out, err := marshalJSONWithCapMeta(obj, omittedItems, emptyBytes, hintRaw)
		if err != nil {
			return "", false
		}
		if len(out) > maxBytes {
			omittedBytes = emptyBytes
			target.shrunk = true
			continue
		}

		bestOut := out
		lo, hi := 0, len(target.strVal)-1
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			prefix := clipUTF8Bytes(target.strVal, mid)
			strRaw, err := json.Marshal(prefix)
			if err != nil {
				hi = mid - 1
				continue
			}
			obj[target.key] = strRaw
			candBytes := omittedBytes + (len(target.strVal) - len(prefix))
			candOut, err := marshalJSONWithCapMeta(obj, omittedItems, candBytes, hintRaw)
			if err == nil && len(candOut) <= maxBytes {
				lo = mid
				bestOut = candOut
			} else {
				hi = mid - 1
			}
		}
		return string(bestOut), true
	}
}

// CapTextToBytes truncates text to fit within maxBytes, preferring JSON-aware
// trimming for JSON objects before falling back to TruncateHeadTail, a compact
// marker, or UTF-8 clipping when maxBytes is too small for the full notice.
func CapTextToBytes(toolName, text string, maxBytes int) (string, bool) {
	return capTextToBytes(toolName, text, maxBytes)
}

// capTextToBytes truncates text to fit within maxBytes, preferring JSON-aware
// trimming for JSON objects before falling back to TruncateHeadTail, a compact
// marker, or UTF-8 clipping when maxBytes is too small for the full notice.
func capTextToBytes(toolName, text string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}
	if out, truncated := capJSONObjectToBytes(toolName, text, maxBytes); truncated && len(out) <= maxBytes {
		return out, true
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
