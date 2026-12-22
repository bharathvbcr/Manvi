package devcouncil

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const mcpFidelityStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 {
		os.WriteFile(os.Args[1], []byte("spawned"), 0o644)
	}
	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil || q["id"] == nil {
			continue
		}
		method, _ := q["method"].(string)
		switch method {
		case "initialize":
			reply(q["id"], map[string]any{"protocolVersion": "2025-11-25"}, nil)
		case "tools/list":
			reply(q["id"], map[string]any{
				"tools": []any{
					map[string]any{
						"name": "strict_tool",
						"inputSchema": map[string]any{
							"type":                 "object",
							"required":             []string{"query"},
							"additionalProperties": false,
							"properties": map[string]any{
								"query": map[string]any{"type": "string", "minLength": 2, "maxLength": 20},
								"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50},
								"rung":  map[string]any{"type": "string", "enum": []string{"symbol", "file", "repo"}},
								"kinds": map[string]any{
									"type":     "array",
									"minItems": 1,
									"maxItems": 3,
									"items":    map[string]any{"type": "string", "enum": []string{"fn", "type"}},
								},
								"filter": map[string]any{
									"type":                 "object",
									"required":             []string{"path"},
									"additionalProperties": false,
									"properties": map[string]any{
										"path":  map[string]any{"type": "string", "minLength": 1},
										"depth": map[string]any{"type": "integer", "minimum": 0, "maximum": 5},
									},
								},
							},
						},
					},
					map[string]any{"name": "empty_args_echo", "inputSchema": map[string]any{"type": "object"}},
					map[string]any{"name": "param_error", "inputSchema": map[string]any{"type": "object"}},
					map[string]any{"name": "resource_reply", "inputSchema": map[string]any{"type": "object"}},
					map[string]any{"name": "error_empty", "inputSchema": map[string]any{"type": "object"}},
					map[string]any{"name": "error_unknown", "inputSchema": map[string]any{"type": "object"}},
					map[string]any{"name": "ok_unknown", "inputSchema": map[string]any{"type": "object"}},
				},
			}, nil)
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			switch name {
			case "empty_args_echo":
				_, hasArgs := params["arguments"]
				reply(q["id"], map[string]any{
					"content": []any{map[string]any{
						"type": "text",
						"text": fmt.Sprintf("has_arguments=%v", hasArgs),
					}},
				}, nil)
			case "param_error":
				reply(q["id"], nil, map[string]any{
					"code":    -32602,
					"message": "Invalid params",
					"data":    map[string]any{"missing": "query", "hint": "pass string\x1b[31m"},
				})
			case "resource_reply":
				reply(q["id"], map[string]any{
					"content": []any{
						map[string]any{
							"type": "resource",
							"resource": map[string]any{
								"uri":      "file:///notes.md",
								"mimeType": "text/markdown",
								"text":     "hello\u202eresource",
							},
						},
						map[string]any{
							"type":        "resource_link",
							"uri":         "file:///doc.pdf",
							"name":        "doc.pdf",
							"title":       "Spec",
							"description": "reference\nline",
							"mimeType":    "application/pdf",
							"size":        2048,
						},
					},
					"structuredContent": map[string]any{"status": "ok", "count": 2},
				}, nil)
			case "error_empty":
				reply(q["id"], map[string]any{"content": []any{}, "isError": true}, nil)
			case "error_unknown":
				reply(q["id"], map[string]any{
					"content": []any{map[string]any{"type": "custom_widget"}},
					"isError": true,
				}, nil)
			case "ok_unknown":
				reply(q["id"], map[string]any{
					"content": []any{map[string]any{"type": "custom_widget"}},
					"isError": false,
				}, nil)
			default:
				reply(q["id"], map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "ok"}},
				}, nil)
			}
		}
	}
}

func reply(id any, result any, rpcErr any) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != nil {
		msg["error"] = rpcErr
	} else {
		msg["result"] = result
	}
	payload, _ := json.Marshal(msg)
	fmt.Fprintln(os.Stdout, string(payload))
}
`

var (
	mcpFidelityStubOnce sync.Once
	mcpFidelityStubPath string
	mcpFidelityStubErr  error
)

func mcpFidelityStub(t *testing.T) string {
	t.Helper()
	mcpFidelityStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-mcp-fidelity-stub")
		if err != nil {
			mcpFidelityStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(mcpFidelityStubSource), 0o600); err != nil {
			mcpFidelityStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("fidelity-stub"))
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpFidelityStubErr = fmt.Errorf("building fidelity stub: %w\n%s", err, out)
			return
		}
		mcpFidelityStubPath = bin
	})
	if mcpFidelityStubErr != nil {
		t.Fatal(mcpFidelityStubErr)
	}
	return mcpFidelityStubPath
}

func wireMCPFidelityStub(t *testing.T, f *fixture) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "spawned")
	mgr := mcp.NewManager(f.root)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "demo",
		Command: mcpFidelityStub(t),
		Args:    []string{marker},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr
	return marker
}

func TestMCPCallToolRejectsMissingNullAndNonObjectArgumentsBeforeGate(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	marker := wireMCPFidelityStub(t, f)

	cases := []struct {
		name string
		raw  string
	}{
		{"null", `{"server_name":"demo","tool_name":"strict_tool","arguments":null}`},
		{"array", `{"server_name":"demo","tool_name":"strict_tool","arguments":[1,2]}`},
		{"string", `{"server_name":"demo","tool_name":"strict_tool","arguments":"bad"}`},
		{"double-stringified object", `{"server_name":"demo","tool_name":"strict_tool","arguments":"\"{}\""}`},
		{"stringified null", `{"server_name":"demo","tool_name":"strict_tool","arguments":"null"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.reg.mcpCallTool(t.Context(), tools.Call{
				ID:        "1",
				Name:      "mcp_call_tool",
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("expected error for %s arguments, got: %s", tc.name, res.Text)
			}
			if res.Blocked {
				t.Errorf("argument validation ran after policy gate (Blocked=true): %+v", res)
			}
		})
	}

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("MCP server was spawned despite invalid arguments")
	}
}

func TestMCPCallToolValidatesCachedInputSchemaBeforeGate(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	wireMCPFidelityStub(t, f)

	// Populate tool cache via mcp_list_tools.
	listRes := f.call("mcp_list_tools", map[string]any{"server_name": "demo"})
	if listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}

	// Remove the gate to prove schema validation runs BEFORE policy gating.
	f.reg.deps.Gate = nil

	cases := []struct {
		name    string
		args    map[string]any
		wantErr string
	}{
		{
			name:    "missing required field",
			args:    map[string]any{},
			wantErr: `missing required field "query"`,
		},
		{
			name:    "wrong primitive type",
			args:    map[string]any{"query": 42},
			wantErr: `field "query" must be string`,
		},
		{
			name:    "additionalProperties false",
			args:    map[string]any{"query": "ok", "extra": true},
			wantErr: `unknown field "extra" (allowed: filter, kinds, limit, query, rung)`,
		},
		{
			name:    "invalid enum on live cached tool",
			args:    map[string]any{"query": "ok", "rung": "galaxy"},
			wantErr: `field "rung" must be one of "symbol", "file", "repo", got "galaxy"`,
		},
		{
			name:    "numeric minimum on live cached tool",
			args:    map[string]any{"query": "ok", "limit": 0},
			wantErr: `field "limit" must be >= 1, got 0`,
		},
		{
			name:    "numeric maximum on live cached tool",
			args:    map[string]any{"query": "ok", "limit": 99},
			wantErr: `field "limit" must be <= 50, got 99`,
		},
		{
			name:    "string minLength on live cached tool",
			args:    map[string]any{"query": "x"},
			wantErr: `field "query" must be at least 2 character(s), got 1`,
		},
		{
			name:    "string maxLength on live cached tool",
			args:    map[string]any{"query": strings.Repeat("a", 21)},
			wantErr: `field "query" must be at most 20 character(s), got 21`,
		},
		{
			name:    "array items enum on live cached tool",
			args:    map[string]any{"query": "ok", "kinds": []any{"fn", "bogus"}},
			wantErr: `field "kinds[1]" must be one of "fn", "type", got "bogus"`,
		},
		{
			name:    "nested object constraint on live cached tool",
			args:    map[string]any{"query": "ok", "filter": map[string]any{"path": "a.go", "depth": 9}},
			wantErr: `field "filter.depth" must be <= 5, got 9`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.call("mcp_call_tool", map[string]any{
				"server_name": "demo",
				"tool_name":   "strict_tool",
				"arguments":   tc.args,
			})
			if !res.IsError {
				t.Fatalf("expected schema validation error, got success: %s", res.Text)
			}
			if !strings.Contains(res.Text, tc.wantErr) {
				t.Errorf("expected %q in error, got: %s", tc.wantErr, res.Text)
			}
		})
	}
}

func TestMCPCallToolEndToEndProtocolFidelity(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	wireMCPFidelityStub(t, f)

	if listRes := f.call("mcp_list_tools", map[string]any{"server_name": "demo"}); listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}

	t.Run("empty arguments transmitted on wire", func(t *testing.T) {
		res := f.call("mcp_call_tool", map[string]any{
			"server_name": "demo",
			"tool_name":   "empty_args_echo",
			"arguments":   map[string]any{},
		})
		if res.IsError || !strings.Contains(res.Text, "has_arguments=true") {
			t.Fatalf("expected has_arguments=true, got IsError=%v Text=%q", res.IsError, res.Text)
		}
	})

	t.Run("RPCError -32602 data preserved and escaped", func(t *testing.T) {
		res := f.call("mcp_call_tool", map[string]any{
			"server_name": "demo",
			"tool_name":   "param_error",
			"arguments":   map[string]any{},
		})
		if !res.IsError {
			t.Fatalf("expected error, got: %s", res.Text)
		}
		if !strings.Contains(res.Text, "query") || !strings.Contains(res.Text, "-32602") {
			t.Errorf("error missing -32602 or data payload: %s", res.Text)
		}
		if strings.Contains(res.Text, "\x1b") {
			t.Errorf("raw ANSI escape leaked into error: %q", res.Text)
		}
	})

	t.Run("resource, resource_link, and structuredContent rendered and escaped", func(t *testing.T) {
		res := f.call("mcp_call_tool", map[string]any{
			"server_name": "demo",
			"tool_name":   "resource_reply",
			"arguments":   map[string]any{},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		for _, want := range []string{
			"file:///notes.md",
			"text/markdown",
			"file:///doc.pdf",
			"name=doc.pdf",
			"size=2048 bytes",
			"structuredContent:",
			`"status": "ok"`,
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("rendered reply missing %q:\n%s", want, res.Text)
			}
		}
		if strings.ContainsRune(res.Text, '\u202e') {
			t.Errorf("bidi override was not escaped in resource text: %q", res.Text)
		}
	})

	t.Run("IsError with empty content emits non-empty fallback", func(t *testing.T) {
		res := f.call("mcp_call_tool", map[string]any{
			"server_name": "demo",
			"tool_name":   "error_empty",
			"arguments":   map[string]any{},
		})
		if !res.IsError {
			t.Fatalf("expected IsError=true, got %+v", res)
		}
		if strings.TrimSpace(res.Text) == "" {
			t.Fatal("IsError with empty content produced empty text")
		}
	})

	t.Run("IsError with unsupported block reports skipped type", func(t *testing.T) {
		res := f.call("mcp_call_tool", map[string]any{
			"server_name": "demo",
			"tool_name":   "error_unknown",
			"arguments":   map[string]any{},
		})
		if !res.IsError || !strings.Contains(res.Text, "custom_widget") {
			t.Fatalf("expected IsError with custom_widget notice, got: %+v", res)
		}
	})

	t.Run("ok reply with unsupported block is not masked as generic success", func(t *testing.T) {
		res := f.call("mcp_call_tool", map[string]any{
			"server_name": "demo",
			"tool_name":   "ok_unknown",
			"arguments":   map[string]any{},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", res)
		}
		if strings.Contains(res.Text, "completed successfully") {
			t.Errorf("unsupported block was masked as generic success: %s", res.Text)
		}
		if !strings.Contains(res.Text, "custom_widget") {
			t.Errorf("skipped unknown block type not reported: %s", res.Text)
		}
	})
}

func TestRenderMCPContentTruncatesMultiByteUTF8OnRuneBoundary(t *testing.T) {
	// 'é' is 2 bytes, '€' is 3 bytes, '😀' is 4 bytes.
	// Prefix with 1 ASCII byte so 4-byte runes straddle the 256 KiB boundary.
	payload := "x" + strings.Repeat("😀", maxMCPResultBytes/4+10)
	text, note := renderMCPContent([]mcp.ContentBlock{{Type: "text", Text: payload}})
	if len(text) > maxMCPResultBytes {
		t.Errorf("rendered text is %d bytes, past %d cap", len(text), maxMCPResultBytes)
	}
	if !utf8.ValidString(text) {
		t.Fatal("truncated multi-byte UTF-8 text is not valid UTF-8")
	}
	if note == "" {
		t.Error("expected truncation note for oversized multi-byte reply")
	}
}

func TestRenderMCPResultDeduplicatesStructuredContent(t *testing.T) {
	t.Run("exact compact JSON mirror in text block omits duplicate structuredContent", func(t *testing.T) {
		payload := `{"count":2,"status":"ok"}`
		text, note := renderMCPResult(&mcp.CallToolResult{
			Content:           []mcp.ContentBlock{{Type: "text", Text: payload}},
			StructuredContent: json.RawMessage(payload),
		})
		if note != "" {
			t.Fatalf("unexpected truncation note: %s", note)
		}
		if text != payload {
			t.Errorf("got %q, want exact %q without duplicated structuredContent", text, payload)
		}
		if strings.Contains(text, "structuredContent:") {
			t.Errorf("duplicate structuredContent should be omitted, got:\n%s", text)
		}
	})

	t.Run("JSON text mirror with different key order and whitespace omits duplicate structuredContent", func(t *testing.T) {
		textJSON := "{\n  \"status\": \"ok\",\n  \"nested\": {\"b\": 2, \"a\": 1}\n}"
		structuredJSON := `{"nested":{"a":1,"b":2},"status":"ok"}`
		text, note := renderMCPResult(&mcp.CallToolResult{
			Content:           []mcp.ContentBlock{{Type: "text", Text: textJSON}},
			StructuredContent: json.RawMessage(structuredJSON),
		})
		if note != "" {
			t.Fatalf("unexpected truncation note: %s", note)
		}
		if strings.Contains(text, "structuredContent:") {
			t.Errorf("equivalent structuredContent with different key order should be omitted, got:\n%s", text)
		}
	})

	t.Run("medium 150 KiB dual-output payload does not double or trigger false truncation", func(t *testing.T) {
		blob := strings.Repeat("x", 150<<10)
		raw, err := json.Marshal(map[string]any{"status": "ok", "data": blob})
		if err != nil {
			t.Fatal(err)
		}
		text, note := renderMCPResult(&mcp.CallToolResult{
			Content:           []mcp.ContentBlock{{Type: "text", Text: string(raw)}},
			StructuredContent: json.RawMessage(raw),
		})
		if note != "" {
			t.Fatalf("150 KiB dual-output payload triggered false truncation note: %s", note)
		}
		if len(text) != len(raw) {
			t.Errorf("rendered length = %d, want %d (payload should not be doubled)", len(text), len(raw))
		}
		if strings.Contains(text, "structuredContent:") {
			t.Error("150 KiB dual-output payload should not append duplicate structuredContent")
		}
	})

	t.Run("distinct text block preserves structuredContent", func(t *testing.T) {
		text, note := renderMCPResult(&mcp.CallToolResult{
			Content:           []mcp.ContentBlock{{Type: "text", Text: "human summary"}},
			StructuredContent: json.RawMessage(`{"status":"ok","count":2}`),
		})
		if note != "" {
			t.Fatalf("unexpected note: %s", note)
		}
		if !strings.Contains(text, "human summary") || !strings.Contains(text, "structuredContent:") || !strings.Contains(text, `"status": "ok"`) {
			t.Errorf("distinct text and structuredContent should both render, got:\n%s", text)
		}
	})

	t.Run("empty content preserves structuredContent", func(t *testing.T) {
		text, note := renderMCPResult(&mcp.CallToolResult{
			StructuredContent: json.RawMessage(`{"status":"ok"}`),
		})
		if note != "" {
			t.Fatalf("unexpected note: %s", note)
		}
		if !strings.Contains(text, "structuredContent:") || !strings.Contains(text, `"status": "ok"`) {
			t.Errorf("empty content should still render structuredContent, got:\n%s", text)
		}
	})

	t.Run("non-text content preserves structuredContent", func(t *testing.T) {
		text, note := renderMCPResult(&mcp.CallToolResult{
			Content: []mcp.ContentBlock{
				{
					Type: "resource",
					Resource: &mcp.ResourceContent{
						URI:      "file:///notes.json",
						MIMEType: "application/json",
						Text:     `{"status":"ok"}`,
					},
				},
			},
			StructuredContent: json.RawMessage(`{"status":"ok"}`),
		})
		if note != "" {
			t.Fatalf("unexpected note: %s", note)
		}
		if !strings.Contains(text, "structuredContent:") {
			t.Errorf("non-text content should preserve structuredContent, got:\n%s", text)
		}
	})
}
