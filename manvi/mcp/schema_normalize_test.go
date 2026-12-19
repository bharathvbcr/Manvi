package mcp

import (
	"encoding/json"
	"testing"
)

func TestValidateToolArgumentsNormalizesBenignShapes(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["query"],
		"additionalProperties": false,
		"properties": {
			"query": {"type": "string"},
			"limit": {"type": "integer", "minimum": 1, "maximum": 100},
			"threshold": {"type": "number"},
			"include_archived": {"type": "boolean"},
			"cursor": {"type": "string"}
		}
	}`)

	args := map[string]any{
		"query":            "auth",
		"limit":            "15",
		"threshold":        "0.25",
		"include_archived": "false",
		"cursor":           nil,
	}
	norm, warn, err := NormalizeAndValidateToolArgumentsForWithWarning("srv", "search", schema, args)
	if err != nil {
		t.Fatalf("NormalizeAndValidateToolArgumentsForWithWarning failed: %v", err)
	}
	if warn != "" {
		t.Fatalf("unexpected warning: %q", warn)
	}
	if _, exists := norm["cursor"]; exists {
		t.Errorf("expected optional null cursor to be stripped from normalized map")
	}
	if norm["limit"] != json.Number("15") {
		t.Errorf("limit = %T(%v), want json.Number(15)", norm["limit"], norm["limit"])
	}
	if norm["threshold"] != json.Number("0.25") {
		t.Errorf("threshold = %T(%v), want json.Number(0.25)", norm["threshold"], norm["threshold"])
	}
	if norm["include_archived"] != false {
		t.Errorf("include_archived = %T(%v), want false", norm["include_archived"], norm["include_archived"])
	}
	if _, exists := args["cursor"]; !exists {
		t.Errorf("expected original args map to remain unmutated (clone-on-write)")
	}

	// Strict rejections remain enforced.
	badCases := []struct {
		name string
		args map[string]any
	}{
		{"required null", map[string]any{"query": nil}},
		{"fractional integer", map[string]any{"query": "x", "limit": "1.5"}},
		{"non-numeric number", map[string]any{"query": "x", "threshold": "high"}},
		{"unknown key", map[string]any{"query": "x", "bogus": 1}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateToolArgumentsForWithWarning("srv", "search", schema, tc.args); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}
