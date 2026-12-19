package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestSchemaCacheHitsAndInvalidatesOnSchemaHashChange(t *testing.T) {
	cache := newSchemaCache(16)
	schemaV1 := []byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"],"additionalProperties":false}`)
	schemaV2 := []byte(`{"type":"object","properties":{"q":{"type":"integer"}},"required":["q"],"additionalProperties":false}`)

	entry1, hit := cache.getOrCompile("demo", "search", schemaV1)
	if hit {
		t.Fatal("first compile unexpectedly reported cache hit")
	}
	if entry1.uncompilable || entry1.compiled == nil {
		t.Fatalf("expected compiled schema, got %+v", entry1)
	}

	entry2, hit := cache.getOrCompile("demo", "search", schemaV1)
	if !hit {
		t.Fatal("second lookup with identical (server, tool, schema_hash) missed cache")
	}
	if entry2.compiled != entry1.compiled {
		t.Fatal("cache hit returned a different compiled schema pointer")
	}

	// Same server and tool with updated schema hash must recompile.
	entry3, hit := cache.getOrCompile("demo", "search", schemaV2)
	if hit {
		t.Fatal("lookup with changed schema hash unexpectedly hit cache")
	}
	if entry3.compiled == nil || entry3.compiled == entry1.compiled {
		t.Fatal("expected newly compiled schema for updated schema hash")
	}
	if cache.len() != 2 {
		t.Fatalf("cache len = %d, want 2", cache.len())
	}
}

func TestSchemaCacheEvictsLeastRecentlyUsedWhenBounded(t *testing.T) {
	const limit = 4
	cache := newSchemaCache(limit)
	schemas := make([][]byte, limit+2)
	for i := range schemas {
		schemas[i] = []byte(fmt.Sprintf(`{"type":"object","properties":{"p%d":{"type":"string"}}}`, i))
	}

	// Fill cache with 0..3; touch 0 so 1 becomes least recently used.
	for i := 0; i < limit; i++ {
		_, hit := cache.getOrCompile("srv", fmt.Sprintf("t%d", i), schemas[i])
		if hit {
			t.Fatalf("initial insert %d reported hit", i)
		}
	}
	if _, hit := cache.getOrCompile("srv", "t0", schemas[0]); !hit {
		t.Fatal("expected hit when touching t0")
	}

	// Insert 4 -> evicts t1 (LRU), keeping t0.
	_, _ = cache.getOrCompile("srv", "t4", schemas[4])
	if cache.len() != limit {
		t.Fatalf("cache len = %d, want %d", cache.len(), limit)
	}
	if _, hit := cache.getOrCompile("srv", "t0", schemas[0]); !hit {
		t.Fatal("recently used t0 was unexpectedly evicted")
	}
	if _, hit := cache.getOrCompile("srv", "t1", schemas[1]); hit {
		t.Fatal("least recently used t1 should have been evicted")
	}
}

func TestValidateToolArgumentsUncompilableSchemasDegradeSafely(t *testing.T) {
	cases := []struct {
		name   string
		schema string
	}{
		{"remote https ref", `{"type":"object","properties":{"x":{"$ref":"https://example.com/x.json"}}}`},
		{"local file ref", `{"type":"object","properties":{"x":{"$ref":"file:///etc/passwd"}}}`},
		{"malformed json", `{"type":"object"`},
		{"duplicate schema key", `{"type":"object","type":"string"}`},
		{"invalid type keyword", `{"type":"not_a_real_type"}`},
		{"unsupported ecma lookahead", `{"type":"object","properties":{"x":{"type":"string","pattern":"^(?=foo)bar"}}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateToolArgumentsFor("thirdparty", "quirky", json.RawMessage(tc.schema), map[string]any{"x": "anything"})
			if err != nil {
				t.Fatalf("uncompilable schema %q blocked call with error: %v", tc.name, err)
			}
			warn, err := ValidateToolArgumentsForWithWarning("thirdparty", "quirky", json.RawMessage(tc.schema), map[string]any{"x": "anything"})
			if err != nil {
				t.Fatalf("ValidateToolArgumentsForWithWarning(%q) returned unexpected error: %v", tc.name, err)
			}
			if !strings.Contains(warn, "thirdparty/quirky") || !strings.Contains(warn, "could not be compiled") {
				t.Fatalf("ValidateToolArgumentsForWithWarning(%q) warning = %q, want diagnostic warning naming tool and compile failure", tc.name, warn)
			}
			// Second call hits cache and must still surface the recorded compile error.
			warn2, err := ValidateToolArgumentsForWithWarning("thirdparty", "quirky", json.RawMessage(tc.schema), map[string]any{"x": "anything"})
			if err != nil {
				t.Fatalf("cached ValidateToolArgumentsForWithWarning(%q) returned unexpected error: %v", tc.name, err)
			}
			if warn2 != warn {
				t.Fatalf("cached warning = %q, want %q", warn2, warn)
			}
		})
	}
}

func TestLookupCachedToolThreeStatesAndInvalidation(t *testing.T) {
	c := &Client{}
	if _, state := c.LookupCachedTool("search"); state != ToolLookupUnlisted {
		t.Fatalf("fresh client state = %v, want ToolLookupUnlisted", state)
	}

	c.setToolCache([]Tool{
		{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)},
	})
	if tool, state := c.LookupCachedTool("search"); state != ToolLookupFound || tool.Name != "search" {
		t.Fatalf("known tool lookup = (%+v, %v), want (search, ToolLookupFound)", tool, state)
	}
	if _, state := c.LookupCachedTool("hallucinated"); state != ToolLookupUnknown {
		t.Fatalf("unknown tool on listed client state = %v, want ToolLookupUnknown", state)
	}

	// Empty listing still marks the client as listed (ToolLookupUnknown, not ToolLookupUnlisted).
	c.setToolCache([]Tool{})
	if _, state := c.LookupCachedTool("search"); state != ToolLookupUnknown {
		t.Fatalf("tool on empty-listed client state = %v, want ToolLookupUnknown", state)
	}

	// Clearing the tool cache invokes the invalidation hook and returns to ToolLookupUnlisted.
	cleared := 0
	c.setOnToolCacheClear(func() { cleared++ })
	c.clearToolCache()
	if cleared != 1 {
		t.Fatalf("onToolCacheClear called %d times, want 1", cleared)
	}
	if _, state := c.LookupCachedTool("search"); state != ToolLookupUnlisted {
		t.Fatalf("after clearToolCache state = %v, want ToolLookupUnlisted", state)
	}
}

func TestManagerRecordDiagnosticBeforeConnect(t *testing.T) {
	mgr := NewManager(t.TempDir())
	t.Cleanup(mgr.CloseAll)

	mgr.RecordDiagnostic("demo", "warning: inputSchema for MCP tool demo/broken could not be compiled\nwith newline")
	diags := mgr.Diagnostics("demo")
	if len(diags) != 1 {
		t.Fatalf("Diagnostics len = %d, want 1: %v", len(diags), diags)
	}
	if strings.Contains(diags[0], "\n") {
		t.Errorf("recorded diagnostic was not escaped: %q", diags[0])
	}
	if !strings.Contains(diags[0], "demo/broken") {
		t.Errorf("recorded diagnostic missing tool name: %q", diags[0])
	}
}

func TestValidateToolArgumentsForMatchesNativeMultiErrorFormat(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["path", "content"],
		"additionalProperties": false,
		"properties": {
			"path": {"type": "string", "pattern": "^[a-z./-]+$"},
			"content": {"type": "string"},
			"mode": {"type": "string", "enum": ["create", "overwrite"]},
			"depth": {"type": "integer", "minimum": 1, "maximum": 8}
		}
	}`)

	err := ValidateToolArgumentsFor("demo", "write_doc", schema, map[string]any{
		"path":  "BAD_PATH",
		"mode":  "append",
		"depth": 99,
		"text":  "hello",
	})
	if err == nil {
		t.Fatal("expected multi-error validation failure, got nil")
	}
	got := err.Error()
	for _, want := range []string{
		"invalid arguments for demo/write_doc:",
		`missing required field "content"`,
		`unknown field "text" (allowed: content, depth, mode, path)`,
		`field "mode" must be one of "create", "overwrite", got "append"`,
		`field "depth" must be <= 8, got 99`,
		`field "path" must match pattern "^[a-z./-]+$"`,
		"No action was taken.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q missing %q", got, want)
		}
	}
}

func TestNormalizeAndValidateToolArgumentsForWithWarning(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"required": ["query"],
		"additionalProperties": false,
		"properties": {
			"query": {"type": "string"},
			"limit": {"type": "integer", "minimum": 1},
			"score": {"type": "number"},
			"exact": {"type": "boolean"},
			"filter": {"type": "string"}
		}
	}`)

	raw := map[string]any{
		"query":  "abc",
		"limit":  "10",
		"score":  "0.85",
		"exact":  "true",
		"filter": nil,
	}
	norm, warn, err := NormalizeAndValidateToolArgumentsForWithWarning("demo", "search", schema, raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if warn != "" {
		t.Fatalf("unexpected warning: %q", warn)
	}
	if _, exists := norm["filter"]; exists {
		t.Errorf("optional null filter should be stripped, got %#v", norm)
	}
	if norm["limit"] != json.Number("10") {
		t.Errorf("limit = %#v (%T), want json.Number(\"10\")", norm["limit"], norm["limit"])
	}
	if norm["score"] != json.Number("0.85") {
		t.Errorf("score = %#v (%T), want json.Number(\"0.85\")", norm["score"], norm["score"])
	}
	if norm["exact"] != true {
		t.Errorf("exact = %#v, want true", norm["exact"])
	}
	// Caller's input map must not be mutated.
	if _, exists := raw["filter"]; !exists {
		t.Errorf("input map was mutated in place")
	}
}
