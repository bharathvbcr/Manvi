package tools

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
)

// A capped JSON answer keeps code excerpts byte for byte. encoding/json v1
// HTML-escapes when it re-marshals, so a grep match holding "a && b" or
// "<-ch" came back as "a \u0026\u0026 b" — six bytes for each one the cap
// was meant to save, and text the model then has to decode.
func TestCapJSONObjectKeepsCodeBytesUnescaped(t *testing.T) {
	var matches []string
	for i := range 60 {
		matches = append(matches, fmt.Sprintf(`{"file":"pkg/f%02d.go","line":%d,"text":"if a && b { v := <-ch; _ = []T{} > nil }"}`, i, i))
	}
	text := `{"pattern":"ch","matches":[` + strings.Join(matches, ",") + `]}`
	out, truncated := capTextToBytes("devcouncil_grep", text, 2048)
	if !truncated || len(out) > 2048 {
		t.Fatalf("capTextToBytes truncated=%v len=%d, want a capped answer within 2048 bytes", truncated, len(out))
	}
	if strings.Contains(out, `\u0026`) || strings.Contains(out, `\u003c`) || strings.Contains(out, `\u003e`) {
		t.Fatalf("capped JSON HTML-escaped the excerpts:\n%s", out)
	}
	if !strings.Contains(out, "a && b { v := <-ch; _ = []T{} > nil }") {
		t.Fatalf("capped JSON lost the excerpt bytes:\n%s", out)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("capped output is not valid JSON: %v\n%s", err, out)
	}
	if trunc, _ := payload["output_truncated"].(bool); !trunc {
		t.Fatalf("output_truncated missing: %s", out)
	}
}
