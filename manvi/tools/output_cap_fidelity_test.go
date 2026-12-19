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
	out, truncated := CapTextToBytes("devcouncil_grep", text, 2048)
	if !truncated || len(out) > 2048 {
		t.Fatalf("CapTextToBytes truncated=%v len=%d, want a capped answer within 2048 bytes", truncated, len(out))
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
	out, truncated := CapTextToBytes(codeToolNameForCapTest, text, capBytes)
	if !truncated || len(out) > capBytes {
		t.Fatalf("CapTextToBytes truncated=%v len=%d, want a capped answer within %d bytes", truncated, len(out), capBytes)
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

func TestCapJSONObjectKeepsNestedAnswerCompletenessKeys(t *testing.T) {
	var items []string
	for i := range 60 {
		items = append(items, fmt.Sprintf(`{"file":"pkg/file_%02d.go","symbol":"Func%02d","detail":"%s"}`, i, i, strings.Repeat("d", 60)))
	}
	text := `{"answer_is_partial":true,"index_notice":"partial","answer":{` +
		`"complete":false,` +
		`"unavailable":[{"kind":"impact_incomplete","depth":3,"reached":200},{"kind":"owners_unavailable"}],` +
		`"unattributed":[{"path":"pkg/const.go","reason":"outside_every_symbol"}],` +
		`"resolution":{"Unavailable":{"reason":"index rebuilding"}},` +
		`"presence":"not_in_index",` +
		`"walk_caveats":[{"kind":"isolated_seeds","message":"2 seeds have no callers","seed_count":2}],` +
		`"completeness_envelope":{"schema_version":1,"complete":false,"walk_incomplete":true,"degraded_reasons":["blast_impact_incomplete"]},` +
		`"excluded":{"not_examined":12,"exempt":3,"languages":[]},` +
		`"items":[` + strings.Join(items, ",") + `]` +
		`}}`
	const capBytes = 1600
	if len(text) <= capBytes {
		t.Fatalf("fixture is %d bytes, want it past the %d-byte cap", len(text), capBytes)
	}
	out, truncated := CapTextToBytes("review_devmap_impact", text, capBytes)
	if !truncated || len(out) > capBytes {
		t.Fatalf("CapTextToBytes truncated=%v len=%d, want a capped answer within %d bytes", truncated, len(out), capBytes)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("capped output is not valid JSON: %v\n%s", err, out)
	}
	ans, ok := payload["answer"].(map[string]any)
	if !ok {
		t.Fatalf("nested answer object missing or shrunk to non-object: %s", out)
	}
	for _, key := range []string{
		"complete",
		"unavailable",
		"unattributed",
		"resolution",
		"presence",
		"walk_caveats",
		"completeness_envelope",
		"excluded",
	} {
		if _, exists := ans[key]; !exists {
			t.Errorf("protected key %q dropped from nested answer:\n%s", key, out)
		}
	}
	if unavail, _ := ans["unavailable"].([]any); len(unavail) != 2 {
		t.Errorf("unavailable array shrunk to %d elements, want 2: %s", len(unavail), out)
	}
	if caveats, _ := ans["walk_caveats"].([]any); len(caveats) != 1 {
		t.Errorf("walk_caveats array shrunk to %d elements, want 1: %s", len(caveats), out)
	}
	if kept, _ := ans["items"].([]any); len(kept) >= 60 {
		t.Errorf("items kept %d of 60, want data rows trimmed", len(kept))
	}
}
