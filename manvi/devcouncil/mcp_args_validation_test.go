package devcouncil

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestDecodeMCPCallArguments(t *testing.T) {
	t.Run("omitted defaults to empty object", func(t *testing.T) {
		got, err := decodeMCPCallArguments(nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("got %#v, want empty non-nil map", got)
		}
	})

	t.Run("object decodes cleanly", func(t *testing.T) {
		got, err := decodeMCPCallArguments(json.RawMessage(`{"query":"abc","limit":5}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["query"] != "abc" {
			t.Fatalf("query = %v, want abc", got["query"])
		}
	})

	t.Run("single-layer stringified JSON object unwraps cleanly", func(t *testing.T) {
		got, err := decodeMCPCallArguments(json.RawMessage(`"{\"query\":\"abc\",\"limit\":5}"`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got["query"] != "abc" {
			t.Fatalf("query = %v, want abc", got["query"])
		}
	})

	t.Run("stringified empty object unwraps cleanly", func(t *testing.T) {
		got, err := decodeMCPCallArguments(json.RawMessage(`"{}"`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("got %#v, want empty map", got)
		}
	})

	t.Run("explicit JSON null defaults to empty object", func(t *testing.T) {
		got, err := decodeMCPCallArguments(json.RawMessage(`null`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got == nil || len(got) != 0 {
			t.Fatalf("got %#v, want empty non-nil map", got)
		}
	})

	rejected := []struct {
		name string
		raw  string
	}{
		{"array", `[1,2]`},
		{"number", `42`},
		{"boolean", `true`},
		{"empty string", `""`},
		{"whitespace string", `"   "`},
		{"plain string", `"bad"`},
		{"stringified null", `"null"`},
		{"stringified array", `"[1,2]"`},
		{"double-stringified object", `"\"{}\""`},
		{"duplicate keys in object", `{"a":1,"a":2}`},
		{"duplicate keys in stringified object", `"{\"a\":1,\"a\":2}"`},
		{"trailing tokens in stringified object", `"{} {}"`},
	}
	for _, tc := range rejected {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			if got, err := decodeMCPCallArguments(json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("expected error for %s (%s), got %#v", tc.name, tc.raw, got)
			}
		})
	}
}

func splitValidationReasons(t *testing.T, msg, prefix, suffix string) []string {
	t.Helper()
	if !strings.HasPrefix(msg, prefix) {
		t.Fatalf("message %q missing prefix %q", msg, prefix)
	}
	if !strings.HasSuffix(msg, suffix) {
		t.Fatalf("message %q missing suffix %q", msg, suffix)
	}
	body := strings.TrimSuffix(strings.TrimPrefix(msg, prefix), suffix)
	parts := strings.Split(body, "; ")
	sort.Strings(parts)
	return parts
}

func TestMCPCallToolSchemaAndValidationParityWithNativeTools(t *testing.T) {
	sharedSchema := json.RawMessage(`{
		"$defs": {
			"slug": {"type": "string", "pattern": "^[a-z][a-z0-9-]*$"}
		},
		"type": "object",
		"required": ["slug", "mode"],
		"additionalProperties": false,
		"properties": {
			"slug": {"$ref": "#/$defs/slug"},
			"mode": {"type": "string", "enum": ["fast", "full"]},
			"limit": {"type": "integer", "minimum": 1, "maximum": 10}
		}
	}`)

	// 1. Run validation through a native tool registered in tools.Registry.
	pipe := tools.NewRegistry(bus.New())
	if err := pipe.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "demo/search",
			Description: "native mirror",
			InputSchema: sharedSchema,
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	nativeRes := pipe.Run(context.Background(), tools.Call{
		ID:        "n1",
		Name:      "demo/search",
		Arguments: json.RawMessage(`{"slug":"BAD","mode":"turbo","limit":0,"extra":true}`),
	})
	if !nativeRes.IsError {
		t.Fatalf("expected native validation error, got success")
	}

	const wantPrefix = "invalid arguments for demo/search: "
	const wantSuffix = ". No action was taken."
	nativeReasons := splitValidationReasons(t, nativeRes.Text, wantPrefix, wantSuffix)

	// 2. Register mcp_call_tool on a Registry with no Gate (so reaching Gate
	// reports "without a policy gate" — proving validation runs first).
	mgr := mcp.NewManager(t.TempDir())
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "demo",
		Version:       "1.0.0",
		Runtime:       mcp.PluginRuntime{Command: "echo"},
		Tools: []mcp.Tool{
			{
				Name:        "search",
				Description: "mcp mirror",
				InputSchema: sharedSchema,
			},
			{
				Name:        "zero_args",
				Description: "zero-argument tool",
				InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
			},
			{
				Name:        "broken_schema",
				Description: "uncompilable remote ref",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"https://example.com/x.json"}}}`),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	reg := &Registry{deps: Deps{Root: t.TempDir(), MCP: mgr}, session: &Session{}}
	mcpPipe := tools.NewRegistry(bus.New())
	if err := reg.Register(mcpPipe); err != nil {
		t.Fatal(err)
	}

	// Object arguments produce the exact same multi-error set as native tools.
	mcpRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m1",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"search","arguments":{"slug":"BAD","mode":"turbo","limit":0,"extra":true}}`),
	})
	if !mcpRes.IsError {
		t.Fatalf("expected MCP validation error, got success")
	}
	mcpReasons := splitValidationReasons(t, mcpRes.Text, wantPrefix, wantSuffix)
	if !slices.Equal(mcpReasons, nativeReasons) {
		t.Errorf("MCP validation reasons differ from native:\nMCP:    %v\nNative: %v", mcpReasons, nativeReasons)
	}

	// Single-layer stringified JSON object arguments unwrap and produce the exact same error set.
	mcpStringRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m2",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"search","arguments":"{\"slug\":\"BAD\",\"mode\":\"turbo\",\"limit\":0,\"extra\":true}"}`),
	})
	if !mcpStringRes.IsError {
		t.Fatalf("expected MCP validation error for stringified args, got success")
	}
	mcpStringReasons := splitValidationReasons(t, mcpStringRes.Text, wantPrefix, wantSuffix)
	if !slices.Equal(mcpStringReasons, nativeReasons) {
		t.Errorf("MCP stringified validation reasons differ from native:\nMCP:    %v\nNative: %v", mcpStringReasons, nativeReasons)
	}

	// Omitted arguments on a tool with required fields fail client-side validation before Gate.
	omittedReqRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m3",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"search"}`),
	})
	if !omittedReqRes.IsError || !strings.Contains(omittedReqRes.Text, `missing required fields "mode", "slug"`) {
		t.Fatalf("expected missing required fields error before gate, got: %+v", omittedReqRes)
	}

	// Omitted arguments on a zero-argument tool pass validation and reach the policy gate check.
	omittedZeroRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m4",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"zero_args"}`),
	})
	if !strings.Contains(omittedZeroRes.Text, "without a policy gate") {
		t.Fatalf("omitted arguments on zero_args should have passed validation and reached gate check, got: %s", omittedZeroRes.Text)
	}

	// Uncompilable schema degrades safely past validation and reaches the policy gate check.
	brokenSchemaRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m5",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"broken_schema","arguments":{"x":"ok"}}`),
	})
	if !strings.Contains(brokenSchemaRes.Text, "without a policy gate") {
		t.Fatalf("uncompilable schema should have degraded safely past validation, got: %s", brokenSchemaRes.Text)
	}

	// Explicit JSON null arguments normalize to {} on zero-argument tools and
	// reach the policy gate check, while required fields still fail validation.
	nullZeroRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m4-null",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"zero_args","arguments":null}`),
	})
	if !strings.Contains(nullZeroRes.Text, "without a policy gate") {
		t.Fatalf("null arguments on zero_args should have normalized to {} and reached gate check, got: %s", nullZeroRes.Text)
	}
	nullReqRes := mcpPipe.Run(context.Background(), tools.Call{
		ID:        "m3-null",
		Name:      "mcp_call_tool",
		Arguments: json.RawMessage(`{"server_name":"demo","tool_name":"search","arguments":null}`),
	})
	if !nullReqRes.IsError || !strings.Contains(nullReqRes.Text, `missing required fields "mode", "slug"`) {
		t.Fatalf("expected missing required fields error for null arguments, got: %+v", nullReqRes)
	}

	// Stringified "null" and non-object arguments are rejected before policy gating.
	for _, raw := range []string{
		`{"server_name":"demo","tool_name":"zero_args","arguments":"null"}`,
		`{"server_name":"demo","tool_name":"zero_args","arguments":[1,2]}`,
		`{"server_name":"demo","tool_name":"zero_args","arguments":"not-json"}`,
		`{"server_name":"demo","tool_name":"zero_args","arguments":"\"{}\""}`,
	} {
		res := mcpPipe.Run(context.Background(), tools.Call{
			ID:        "m-bad",
			Name:      "mcp_call_tool",
			Arguments: json.RawMessage(raw),
		})
		if !res.IsError || res.Blocked {
			t.Errorf("expected unblocked validation error for %s, got %+v", raw, res)
		}
		if strings.Contains(res.Text, "policy gate") {
			t.Errorf("invalid arguments %s reached policy gate check: %s", raw, res.Text)
		}
	}
}

func TestMCPCallToolOuterValidationSetsSchemaError(t *testing.T) {
	reg := &Registry{deps: Deps{Root: t.TempDir()}, session: &Session{}}
	cases := []struct {
		name string
		raw  string
	}{
		{name: "malformed JSON", raw: `{"server_name":`},
		{name: "missing server_name", raw: `{"tool_name":"search","arguments":{}}`},
		{name: "missing tool_name", raw: `{"server_name":"demo","arguments":{}}`},
		{name: "invalid server name", raw: `{"server_name":"../bad","tool_name":"search","arguments":{}}`},
		{name: "invalid tool name", raw: `{"server_name":"demo","tool_name":"bad tool name!","arguments":{}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := reg.mcpCallTool(context.Background(), tools.Call{
				ID:        "outer-bad",
				Name:      "mcp_call_tool",
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("expected IsError=true for %s (%s), got %+v", tc.name, tc.raw, res)
			}
			if !res.SchemaError {
				t.Fatalf("expected SchemaError=true for %s (%s), got %+v", tc.name, tc.raw, res)
			}
		})
	}
}

