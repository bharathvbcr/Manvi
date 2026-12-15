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

// Graph completeness keys are protected like the listing tools' metadata: an
// oversized devcouncil_code answer whose walk_incomplete prose is its largest
// string field must lose result rows, never the statement that the walk did
// not finish.
func TestCapJSONObjectKeepsGraphCompletenessFields(t *testing.T) {
	walk := "the walk did not complete: stopped at depth 2 " + strings.Repeat("because the budget ran out ", 36)
	notice := "index generation 9 is older than the working tree " + strings.Repeat("x", 300)
	var items []string
	for i := range 20 {
		items = append(items, fmt.Sprintf(`{"file":"pkg/f%02d.go","line":%d}`, i, i))
	}
	walkRaw, _ := json.Marshal(walk)
	noticeRaw, _ := json.Marshal(notice)
	text := `{"kind":"impact","items":[` + strings.Join(items, ",") + `],"walk_incomplete":` + string(walkRaw) +
		`,"index_notice":` + string(noticeRaw) + `,"answer_is_partial":true,"completeness":{"reasons":["walk_incomplete"]}}`
	const capBytes = 1900
	if len(text) <= capBytes {
		t.Fatalf("fixture is %d bytes, want it past the %d-byte cap", len(text), capBytes)
	}
	out, truncated := capTextToBytes(codeToolNameForCapTest, text, capBytes)
	if !truncated || len(out) > capBytes {
		t.Fatalf("capTextToBytes truncated=%v len=%d, want a capped answer within %d bytes", truncated, len(out), capBytes)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("capped output is not valid JSON: %v\n%s", err, out)
	}
	if got, _ := payload["walk_incomplete"].(string); got != walk {
		t.Errorf("walk_incomplete was cut to %d of %d bytes", len(got), len(walk))
	}
	if got, _ := payload["index_notice"].(string); got != notice {
		t.Errorf("index_notice was cut to %d of %d bytes", len(got), len(notice))
	}
	if partial, _ := payload["answer_is_partial"].(bool); !partial {
		t.Errorf("answer_is_partial dropped: %s", out)
	}
	if kept, _ := payload["items"].([]any); len(kept) >= 20 {
		t.Errorf("items kept %d of 20, want the rows to be what was trimmed", len(kept))
	}
}

const codeToolNameForCapTest = "devcouncil_code"
