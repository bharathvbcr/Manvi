package devcouncil

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

// Regression: the semantic comparison that decides whether structuredContent
// merely mirrors a text block decoded numbers to float64, so two distinct
// integers beyond 2^53 compared equal and the structured copy, the only place
// the real value appeared, was dropped.
func TestRenderMCPResultKeepsStructuredContentWhenLargeIntegersDiffer(t *testing.T) {
	// 2^53+1 and 2^53 round to the same float64. Key order differs so the
	// byte-for-byte fast path cannot decide and the decoded comparison runs.
	textJSON := `{"status":"ok","id":9007199254740992}`
	structuredJSON := `{"id":9007199254740993,"status":"ok"}`

	text, note := renderMCPResult(&mcp.CallToolResult{
		Content:           []mcp.ContentBlock{{Type: "text", Text: textJSON}},
		StructuredContent: json.RawMessage(structuredJSON),
	})
	if note != "" {
		t.Fatalf("unexpected note: %s", note)
	}
	if !strings.Contains(text, "structuredContent:") || !strings.Contains(text, "9007199254740993") {
		t.Errorf("structuredContent with a different large integer was dropped as a duplicate, got:\n%s", text)
	}

	if structuredContentMatchesText(json.RawMessage(structuredJSON), []mcp.ContentBlock{{Type: "text", Text: textJSON}}) {
		t.Error("structuredContentMatchesText reported distinct integers 9007199254740993 and 9007199254740992 as equal")
	}
}

func TestStructuredContentMatchesTextEqualLargeIntegersStillDeduplicate(t *testing.T) {
	textJSON := "{\n  \"status\": \"ok\",\n  \"ids\": [9007199254740993, 18446744073709551615]\n}"
	structuredJSON := `{"ids":[9007199254740993,18446744073709551615],"status":"ok"}`
	if !structuredContentMatchesText(json.RawMessage(structuredJSON), []mcp.ContentBlock{{Type: "text", Text: textJSON}}) {
		t.Error("identical large integers in reordered JSON should still be recognised as a mirror")
	}
}
