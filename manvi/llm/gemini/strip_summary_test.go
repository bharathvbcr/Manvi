package gemini

import (
	"encoding/json"
	"strings"
	"testing"
)

// stripThoughtSummary decides what a thought is the way the streamed path does
// and the way it always did, and removes a summary either reading finds. The
// replayed path used to ask only encoding/json, which takes the last key that
// matches "type" in any case: {"type":"thought","Type":"text"} read as a text
// step, while isThoughtStep, which the streamed path uses, read the exact key
// and called it a thought. The summary then stayed in opaque replay state.
func TestStripThoughtSummaryRemovesASummaryEitherReadingFinds(t *testing.T) {
	const marker = "readable-summary-4411"
	cases := []struct {
		name      string
		raw       string
		wantStrip bool
	}{
		{"plain thought", `{"type":"thought","signature":"S","summary":[{"text":"` + marker + `"}]}`, true},
		{"exact type key says thought", `{"type":"thought","Type":"text","summary":"` + marker + `"}`, true},
		{"last case-insensitive key says thought", `{"type":"text","TYPE":"thought","Summary":"` + marker + `"}`, true},
		{"type set, then a later type fails to decode", `{"Type":"thought","TYPE":5,"summary":"` + marker + `"}`, true},
		{"text step", `{"type":"model_output","summary":"` + marker + `"}`, false},
		{"type is not a string", `{"type":5,"summary":"` + marker + `"}`, false},
		{"not an object", `["thought","` + marker + `"]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stripThoughtSummary(json.RawMessage(tc.raw))
			if err != nil {
				t.Fatalf("stripThoughtSummary(%s): %v", tc.raw, err)
			}
			if stripped := !strings.Contains(string(got), marker); stripped != tc.wantStrip {
				t.Fatalf("stripThoughtSummary(%s) = %s; summary removed = %v, want %v", tc.raw, got, stripped, tc.wantStrip)
			}
			if !tc.wantStrip && string(got) != tc.raw {
				t.Fatalf("a step that is not a thought changed: %s -> %s", tc.raw, got)
			}
			if tc.wantStrip && !json.Valid(got) {
				t.Fatalf("stripped step is not JSON: %s", got)
			}
		})
	}
}
