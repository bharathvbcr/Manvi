package transport

import "strings"

// EmptyToolErrorText is the canonical placeholder for an error tool result
// that produced no text output.
//
// It lives here, alongside MaxDecodedResponseBytes, so anthropic, gemini, and
// openaicompat share one literal rather than maintaining independent copies
// that drift over time.
const EmptyToolErrorText = "(no output)"

// ToolErrorPrefix marks a failed tool result on text-only wires (such as
// Gemini and OpenAI-compatible chat completions) that do not carry a native
// boolean is_error field on tool results.
const ToolErrorPrefix = "ERROR: "

// FormatToolError formats a failed tool result's text for text-only wire
// adapters. Empty or whitespace-only output becomes "ERROR: (no output)",
// non-empty output is prefixed with "ERROR: ", and text that already starts
// with "ERROR: " is not double-prefixed (unless nothing follows the prefix, in
// which case it falls back to "ERROR: (no output)").
func FormatToolError(text string) string {
	if strings.TrimSpace(text) == "" {
		return ToolErrorPrefix + EmptyToolErrorText
	}
	if rest, ok := strings.CutPrefix(text, ToolErrorPrefix); ok {
		if strings.TrimSpace(rest) == "" {
			return ToolErrorPrefix + EmptyToolErrorText
		}
		return text
	}
	return ToolErrorPrefix + text
}
