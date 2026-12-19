package openaicompat

import (
	"encoding/json"
	"strings"
)

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isLenientJSONContainerStart(s string) bool {
	return len(s) > 0 && (s[0] == '{' || s[0] == '[')
}

// scanLenientJSONString scans a double- or single-quoted string starting at
// s[start] (which must be '"' or '\”). It returns the byte index immediately
// after the closing quote and true if the string is terminated, or (len(s),
// false) if the input ends before a matching quote.
//
// Bytes are safe here because the quote marks and backslash are ASCII, and no
// byte of a multi-byte UTF-8 sequence can match them.
func scanLenientJSONString(s string, start int) (end int, closed bool) {
	quote := s[start]
	n := len(s)
	for i := start + 1; i < n; i++ {
		c := s[i]
		if c == '\\' {
			i++
			continue
		}
		if c == quote {
			return i + 1, true
		}
	}
	return n, false
}

func writeEscapedControlByte(sb *strings.Builder, c byte) {
	switch c {
	case '\b':
		sb.WriteString(`\b`)
	case '\f':
		sb.WriteString(`\f`)
	case '\n':
		sb.WriteString(`\n`)
	case '\r':
		sb.WriteString(`\r`)
	case '\t':
		sb.WriteString(`\t`)
	default:
		const hex = "0123456789abcdef"
		sb.WriteString(`\u00`)
		sb.WriteByte(hex[c>>4])
		sb.WriteByte(hex[c&0x0f])
	}
}

// writeNormalizedJSONString emits the lenient JSON string literal s[start:end]
// as RFC 8259 double-quoted JSON. Single-quoted strings are converted to
// double-quoted strings (escaping raw '"' and unescaping '\” to ”'), and raw
// ASCII control bytes (< 0x20) inside either quote style are escaped. When
// closed is false, no closing quote is written so json.Valid still rejects
// truncated payloads.
func writeNormalizedJSONString(sb *strings.Builder, s string, start, end int, closed bool) {
	quote := s[start]
	sb.WriteByte('"')
	contentEnd := end
	if closed {
		contentEnd = end - 1
	}
	for i := start + 1; i < contentEnd; i++ {
		c := s[i]
		if c == '\\' {
			if i+1 < contentEnd {
				next := s[i+1]
				if quote == '\'' && next == '\'' {
					// \' is valid in Python single-quoted strings but illegal in RFC 8259 JSON.
					sb.WriteByte('\'')
					i++
					continue
				}
				if next < 0x20 {
					sb.WriteString(`\\`)
					writeEscapedControlByte(sb, next)
					i++
					continue
				}
				sb.WriteByte('\\')
				sb.WriteByte(next)
				i++
				continue
			}
			sb.WriteByte('\\')
			continue
		}
		if quote == '\'' && c == '"' {
			sb.WriteString(`\"`)
			continue
		}
		if c < 0x20 {
			writeEscapedControlByte(sb, c)
			continue
		}
		sb.WriteByte(c)
	}
	if closed {
		sb.WriteByte('"')
	}
}

// decodeLenientJSONString decodes a closed double- or single-quoted string
// literal into its Go string value.
func decodeLenientJSONString(raw string) (string, bool) {
	if len(raw) < 2 || (raw[0] != '"' && raw[0] != '\'') || raw[len(raw)-1] != raw[0] {
		return "", false
	}
	var sb strings.Builder
	sb.Grow(len(raw))
	writeNormalizedJSONString(&sb, raw, 0, len(raw), true)
	var out string
	if err := json.Unmarshal([]byte(sb.String()), &out); err != nil {
		return "", false
	}
	return out, true
}

// normalizeLenientJSON converts lenient JSON / Python-dict syntax into RFC 8259
// JSON in a single linear O(n) pass with linear allocation:
//   - double- and single-quoted strings are normalized to double-quoted strings
//     with raw control bytes (< 0x20) escaped,
//   - trailing commas before '}' or ']' outside strings are removed while
//     preserving surrounding whitespace,
//   - bare Python word literals True, False, and None outside strings are
//     rewritten to true, false, and null.
//
// Bytes are safe here because every character this lexer decides on — the quote
// marks, backslash, control bytes (< 0x20), commas, ASCII whitespace, closing
// delimiters, and ASCII identifier characters — is ASCII, and no byte of a
// multi-byte UTF-8 sequence can be mistaken for one. Bytes it does not decide
// on are copied through untouched, so multi-byte content survives verbatim.
//
// Callers must always validate the output with json.Valid or json.Unmarshal
// before accepting it as a tool call.
func normalizeLenientJSON(s string) string {
	if s == "" {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c == '"' || c == '\'' {
			end, closed := scanLenientJSONString(s, i)
			writeNormalizedJSONString(&sb, s, i, end, closed)
			i = end
			continue
		}
		if c == ',' {
			j := i + 1
			for j < n && isASCIIWhitespace(s[j]) {
				j++
			}
			if j < n && (s[j] == '}' || s[j] == ']') {
				i++ // drop the trailing comma, keep the whitespace
				continue
			}
			sb.WriteByte(c)
			i++
			continue
		}
		if isIdentByte(c) {
			j := i + 1
			for j < n && isIdentByte(s[j]) {
				j++
			}
			switch word := s[i:j]; word {
			case "True":
				sb.WriteString("true")
			case "False":
				sb.WriteString("false")
			case "None":
				sb.WriteString("null")
			default:
				sb.WriteString(word)
			}
			i = j
			continue
		}
		sb.WriteByte(c)
		i++
	}
	return sb.String()
}

func repairJSONLiterals(s string) string {
	return normalizeLenientJSON(s)
}

// sanitizeJSONArguments returns arguments valid as JSON where they can be
// made so. See sanitizeJSONArgumentsReport.
func sanitizeJSONArguments(raw string) json.RawMessage {
	args, _ := sanitizeJSONArgumentsReport(raw)
	return args
}

// sanitizeJSONArgumentsReport is sanitizeJSONArguments plus whether the payload
// was rewritten to get there — a fence stripped, a substring extracted, a
// stringified object unwrapped, or a literal or trailing comma repaired. The
// caller records it, because a tool receiving arguments the model did not
// literally send is something an operator needs to be able to see. Empty
// arguments are `{}`, which is a claim about the absence of arguments rather
// than a rewrite; whether an empty payload may be believed is the caller's
// decision, because only the caller knows if the call was framed as complete.
func sanitizeJSONArgumentsReport(raw string) (json.RawMessage, bool) {
	return sanitizeJSONArgumentsWithUnwrap(raw, true)
}

func sanitizeJSONArgumentsWithUnwrap(raw string, allowUnwrap bool) (json.RawMessage, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return json.RawMessage("{}"), false
	}
	if json.Valid([]byte(trimmed)) {
		if allowUnwrap && trimmed[0] == '"' {
			var inner string
			if json.Unmarshal([]byte(trimmed), &inner) == nil && strings.TrimSpace(inner) != "" {
				unwrapped, _ := sanitizeJSONArgumentsWithUnwrap(inner, false)
				unwrappedTrimmed := strings.TrimSpace(string(unwrapped))
				if strings.HasPrefix(unwrappedTrimmed, "{") && json.Valid([]byte(unwrappedTrimmed)) {
					return json.RawMessage(unwrappedTrimmed), true
				}
			}
		}
		return json.RawMessage(trimmed), false
	}
	// Strip markdown code fences: ```json ... ``` or ``` ... ```
	if strings.HasPrefix(trimmed, "```") {
		lines := strings.Split(trimmed, "\n")
		if len(lines) >= 2 && strings.HasPrefix(lines[0], "```") {
			lines = lines[1:]
			if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "```") {
				lines = lines[:len(lines)-1]
			}
			trimmed = strings.TrimSpace(strings.Join(lines, "\n"))
			if json.Valid([]byte(trimmed)) {
				return json.RawMessage(trimmed), true
			}
		}
	}
	// Extract substring between first '{' and last '}' or '[' and ']'
	startObj := strings.Index(trimmed, "{")
	endObj := strings.LastIndex(trimmed, "}")
	if startObj >= 0 && endObj > startObj {
		candidate := trimmed[startObj : endObj+1]
		if json.Valid([]byte(candidate)) {
			return json.RawMessage(candidate), true
		}
		repaired := repairJSONLiterals(candidate)
		if json.Valid([]byte(repaired)) {
			return json.RawMessage(repaired), true
		}
	}

	startArr := strings.Index(trimmed, "[")
	endArr := strings.LastIndex(trimmed, "]")
	if startArr >= 0 && endArr > startArr {
		candidate := trimmed[startArr : endArr+1]
		if json.Valid([]byte(candidate)) {
			return json.RawMessage(candidate), true
		}
		repaired := repairJSONLiterals(candidate)
		if json.Valid([]byte(repaired)) {
			return json.RawMessage(repaired), true
		}
	}

	repairedDirect := repairJSONLiterals(trimmed)
	if json.Valid([]byte(repairedDirect)) {
		return json.RawMessage(repairedDirect), true
	}

	return json.RawMessage(raw), false
}
