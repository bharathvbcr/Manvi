package devcouncil

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

// Regression: the structuredContent dedup compared the raw text block with
// structuredContent before either was escaped. Escape writes an invisible rune
// below U+0100 (a soft hyphen, a C1 control) and a lone carriage return as \xNN,
// which is not a JSON escape, so when the two matched and the structured copy
// was dropped, the only copy left in the reply no longer parsed as JSON.
func TestRenderMCPResultKeepsStructuredContentWhenEscapedTextIsNotJSON(t *testing.T) {
	cases := map[string]string{
		"soft hyphen":     "{\"a\":\"soft­hyphen\"}",
		"C1 control":      "{\"a\":\"next\u0085line\"}",
		"lone CR between": "{\"a\":1,\r\"b\":2}",
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			text, note := renderMCPResult(&mcp.CallToolResult{
				Content:           []mcp.ContentBlock{{Type: "text", Text: payload}},
				StructuredContent: json.RawMessage(payload),
			})
			if note != "" {
				t.Fatalf("unexpected note: %s", note)
			}
			idx := strings.Index(text, "structuredContent:\n")
			if idx < 0 {
				t.Fatalf("structuredContent was dropped although the escaped text is not valid JSON, got:\n%s", text)
			}
			if doc := text[idx+len("structuredContent:\n"):]; !json.Valid([]byte(doc)) {
				t.Errorf("structured copy is not valid JSON: %q", doc)
			}
		})
	}
}

// A rune at or above U+0100 is escaped as \uNNNN, which keeps the text valid
// JSON, so such a mirror is still deduplicated.
func TestRenderMCPResultStillDeduplicatesWhenEscapedTextStaysJSON(t *testing.T) {
	payload := "{\"a\":\"bidi‮over\"}"
	text, _ := renderMCPResult(&mcp.CallToolResult{
		Content:           []mcp.ContentBlock{{Type: "text", Text: payload}},
		StructuredContent: json.RawMessage(payload),
	})
	if strings.Contains(text, "structuredContent:") {
		t.Errorf("a mirror whose escaped text stays valid JSON should be deduplicated, got:\n%s", text)
	}
}
