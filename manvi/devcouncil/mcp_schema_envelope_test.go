package devcouncil

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// richMCPStubSource is a real stdio MCP 2025-11-25 server for testing schema
// validation, cold-call tools/list gating, remote $ref rejection, RPC error
// data propagation, resource/resource_link/structuredContent decoding, UTF-8
// truncation, and empty-content IsError replies.
const richMCPStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func main() {
	logPath := ""
	if len(os.Args) > 1 {
		logPath = os.Args[1]
	}
	appendLog := func(line string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintln(f, line)
	}

	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q struct {
			ID     any             ` + "`json:\"id\"`" + `
			Method string          ` + "`json:\"method\"`" + `
			Params json.RawMessage ` + "`json:\"params\"`" + `
		}
		if json.Unmarshal([]byte(line), &q) != nil || q.ID == nil {
			continue
		}
		appendLog(q.Method)

		switch q.Method {
		case "initialize":
			writeResult(q.ID, map[string]any{"protocolVersion": "2025-11-25"})

		case "tools/list":
			writeResult(q.ID, map[string]any{
				"tools": []any{
					map[string]any{
						"name": "complex_tool",
						"inputSchema": map[string]any{
							"$schema": "https://json-schema.org/draft/2020-12/schema",
							"type":    "object",
							"$defs": map[string]any{
								"tag": map[string]any{"type": "string", "minLength": 2},
							},
							"properties": map[string]any{
								"mode": map[string]any{"type": "string", "enum": []string{"fast", "safe"}},
								"config": map[string]any{
									"type": "object",
									"properties": map[string]any{
										"retries": map[string]any{"type": "integer", "minimum": 1, "maximum": 5},
										"tag":     map[string]any{"$ref": "#/$defs/tag"},
									},
									"required":             []string{"retries"},
									"additionalProperties": false,
								},
								"selector": map[string]any{
									"oneOf": []any{
										map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "integer"}}, "additionalProperties": false},
										map[string]any{"type": "object", "required": []string{"slug"}, "properties": map[string]any{"slug": map[string]any{"type": "string"}}, "additionalProperties": false},
									},
								},
							},
							"required": []string{"mode", "config"},
						},
					},
					map[string]any{
						"name": "remote_ref_tool",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"x": map[string]any{"$ref": "https://127.0.0.1:1/evil.json"},
							},
						},
					},
					map[string]any{
						"name":        "rich_reply",
						"inputSchema": map[string]any{"type": "object"},
					},
					map[string]any{
						"name":        "utf8_huge",
						"inputSchema": map[string]any{"type": "object"},
					},
					map[string]any{
						"name":        "empty_error",
						"inputSchema": map[string]any{"type": "object"},
					},
					map[string]any{
						"name":        "rpc_32602",
						"inputSchema": map[string]any{"type": "object"},
					},
				},
			})

		case "tools/call":
			var p struct {
				Name string ` + "`json:\"name\"`" + `
			}
			_ = json.Unmarshal(q.Params, &p)
			switch p.Name {
			case "complex_tool":
				writeResult(q.ID, map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "validated ok"}},
				})
			case "rich_reply":
				writeResult(q.ID, map[string]any{
					"content": []any{
						map[string]any{"type": "text", "text": "human text"},
						map[string]any{"type": "resource", "resource": map[string]any{
							"uri": "file:///workspace/out.txt", "mimeType": "text/plain", "text": "embedded text",
						}},
						map[string]any{
							"type": "resource_link", "uri": "file:///workspace/link.go",
							"name": "link.go", "title": "Link File", "description": "linked desc",
							"mimeType": "text/x-go", "size": 128,
						},
					},
					"structuredContent": map[string]any{"status": "ok", "count": 3},
				})
			case "utf8_huge":
				// 300 KiB of 4-byte UTF-8 emoji characters (76800 runes * 4 = 307200 bytes).
				writeResult(q.ID, map[string]any{
					"content": []any{map[string]any{"type": "text", "text": strings.Repeat("🚀", 76800)}},
				})
			case "empty_error":
				writeResult(q.ID, map[string]any{
					"content": []any{},
					"isError": true,
				})
			case "rpc_32602":
				out, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      q.ID,
					"error": map[string]any{
						"code":    -32602,
						"message": "invalid params",
						"data":    map[string]any{"param": "limit", "detail": "bad\x1b[31mvalue\u202e"},
					},
				})
				fmt.Fprintln(os.Stdout, string(out))
			}
		}
	}
}

func writeResult(id any, result any) {
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	fmt.Fprintln(os.Stdout, string(out))
}
`

var (
	richMCPStubOnce sync.Once
	richMCPStubPath string
	richMCPStubErr  error
)

func richMCPStub(t *testing.T) string {
	t.Helper()
	richMCPStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-rich-mcp-stub")
		if err != nil {
			richMCPStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(richMCPStubSource), 0o600); err != nil {
			richMCPStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("richstub"))
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			richMCPStubErr = err
			t.Logf("build richstub: %s", out)
			return
		}
		richMCPStubPath = bin
	})
	if richMCPStubErr != nil {
		t.Fatal(richMCPStubErr)
	}
	return richMCPStubPath
}

func wireRichMCPStub(t *testing.T, f *fixture) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "methods.log")
	mgr := mcp.NewManager(f.root)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "rich",
		Command: richMCPStub(t),
		Args:    []string{logPath},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr
	return logPath
}

func readMethodLog(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestMCPCallToolRejectsOmittedNullOrNonObjectArguments(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	logPath := wireRichMCPStub(t, f)

	cases := []struct {
		name string
		raw  string
	}{
		{"omitted", `{"server_name":"rich","tool_name":"rich_reply"}`},
		{"null", `{"server_name":"rich","tool_name":"rich_reply","arguments":null}`},
		{"array", `{"server_name":"rich","tool_name":"rich_reply","arguments":[1,2]}`},
		{"string", `{"server_name":"rich","tool_name":"rich_reply","arguments":"hello"}`},
		{"number", `{"server_name":"rich","tool_name":"rich_reply","arguments":42}`},
		{"empty_call", ``},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.reg.mcpCallTool(t.Context(), tools.Call{
				ID:        "c1",
				Name:      "mcp_call_tool",
				Arguments: json.RawMessage(tc.raw),
			})
			if !res.IsError {
				t.Fatalf("expected error for %s arguments, got %+v", tc.name, res)
			}
		})
	}
	if methods := readMethodLog(t, logPath); len(methods) != 0 {
		t.Fatalf("server should never be started for invalid envelope arguments, saw %v", methods)
	}
}

func TestMCPCallToolValidatesComplexSchemaOnColdConnectionBeforeCallingTool(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	logPath := wireRichMCPStub(t, f)

	// Invalid enum, nested minimum bound, and oneOf violation on a cold connection.
	badCases := []struct {
		name string
		args map[string]any
	}{
		{
			name: "enum_mismatch",
			args: map[string]any{
				"mode":   "turbo",
				"config": map[string]any{"retries": 2},
			},
		},
		{
			name: "nested_bound_violation",
			args: map[string]any{
				"mode":   "fast",
				"config": map[string]any{"retries": 0},
			},
		},
		{
			name: "local_ref_violation",
			args: map[string]any{
				"mode":   "fast",
				"config": map[string]any{"retries": 2, "tag": "x"},
			},
		},
		{
			name: "oneOf_violation_matches_neither",
			args: map[string]any{
				"mode":     "safe",
				"config":   map[string]any{"retries": 3},
				"selector": map[string]any{"id": 1, "slug": "both"},
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.call("mcp_call_tool", map[string]any{
				"server_name": "rich",
				"tool_name":   "complex_tool",
				"arguments":   tc.args,
			})
			if !res.IsError {
				t.Fatalf("expected validation error for %s, got %s", tc.name, res.Text)
			}
			if !strings.Contains(res.Text, "invalid arguments for MCP tool rich/complex_tool") {
				t.Errorf("unexpected error message: %s", res.Text)
			}
		})
	}

	// Verify tools/list ran once (cached after first cold call) and tools/call NEVER ran!
	methods := readMethodLog(t, logPath)
	listCount, callCount := 0, 0
	for _, m := range methods {
		if m == "tools/list" {
			listCount++
		}
		if m == "tools/call" {
			callCount++
		}
	}
	if listCount != 1 {
		t.Errorf("expected exactly 1 tools/list call (cached), got %d (%v)", listCount, methods)
	}
	if callCount != 0 {
		t.Errorf("expected 0 tools/call requests on invalid arguments, got %d (%v)", callCount, methods)
	}

	// Now send valid arguments matching nested object, local $ref, enum, and oneOf.
	okRes := f.call("mcp_call_tool", map[string]any{
		"server_name": "rich",
		"tool_name":   "complex_tool",
		"arguments": map[string]any{
			"mode":     "fast",
			"config":   map[string]any{"retries": 3, "tag": "v1"},
			"selector": map[string]any{"slug": "abc"},
		},
	})
	if okRes.IsError {
		t.Fatalf("valid complex arguments failed: %s", okRes.Text)
	}
	if !strings.Contains(okRes.Text, "validated ok") {
		t.Errorf("expected tool output in envelope, got %s", okRes.Text)
	}
}

func TestMCPCallToolRejectsRemoteRefAndOversizedSchemaWithoutNetwork(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	logPath := wireRichMCPStub(t, f)

	res := f.call("mcp_call_tool", map[string]any{
		"server_name": "rich",
		"tool_name":   "remote_ref_tool",
		"arguments":   map[string]any{"x": "hello"},
	})
	if !res.IsError {
		t.Fatalf("expected remote $ref schema to be rejected, got %s", res.Text)
	}
	if !strings.Contains(res.Text, "remote $ref") {
		t.Errorf("expected error mentioning remote $ref, got %s", res.Text)
	}
	for _, m := range readMethodLog(t, logPath) {
		if m == "tools/call" {
			t.Fatal("tools/call must not be invoked when schema has remote $ref")
		}
	}

	// Also verify MaxToolSchemaBytes enforcement directly.
	oversized := json.RawMessage(`{"type":"object","description":"` + strings.Repeat("a", mcp.MaxToolSchemaBytes) + `"}`)
	if _, err := compileMCPInputSchema("rich", "huge_schema", oversized); err == nil {
		t.Fatal("expected oversized inputSchema to be rejected")
	}
}

func TestMCPCallToolEnvelopeResourcesStructuredContentAndErrors(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	testsupport.SeedTask(t, f.db, testsupport.TaskSeed{
		ID:    "TASK-MCP",
		Title: "mcp envelope test",
		Scope: `{"planned_files":[],"allowed_commands":["mcp_call_tool rich/*"]}`,
	})
	if co := f.call("devcouncil_checkout_task", map[string]any{"task_id": "TASK-MCP"}); co.IsError {
		t.Fatalf("checkout TASK-MCP: %s", co.Text)
	}
	_ = wireRichMCPStub(t, f)

	// 1. Rich reply with text, resource, resource_link, and structuredContent.
	res := f.call("mcp_call_tool", map[string]any{
		"server_name": "rich",
		"tool_name":   "rich_reply",
		"arguments":   map[string]any{},
	})
	if res.IsError {
		t.Fatalf("rich_reply failed: %s", res.Text)
	}
	if len(res.Degraded) != 0 {
		t.Errorf("rich_reply should not be degraded: %v", res.Degraded)
	}
	var env struct {
		Server            string           `json:"server"`
		Tool              string           `json:"tool"`
		IsError           bool             `json:"is_error"`
		Content           []map[string]any `json:"content"`
		Resources         []map[string]any `json:"resources"`
		StructuredContent map[string]any   `json:"structured_content"`
		Degraded          []string         `json:"degraded"`
	}
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil {
		t.Fatalf("envelope is not valid JSON: %v\n%s", err, res.Text)
	}
	if env.Server != "rich" || env.Tool != "rich_reply" || env.IsError {
		t.Errorf("unexpected envelope metadata: %+v", env)
	}
	if len(env.Content) != 1 || env.Content[0]["text"] != "human text" {
		t.Errorf("unexpected content: %+v", env.Content)
	}
	if len(env.Resources) != 2 {
		t.Fatalf("expected 2 resource entries (resource + resource_link), got %+v", env.Resources)
	}
	if env.Resources[0]["type"] != "resource" || env.Resources[0]["uri"] != "file:///workspace/out.txt" || env.Resources[0]["text"] != "embedded text" {
		t.Errorf("unexpected embedded resource: %+v", env.Resources[0])
	}
	if env.Resources[1]["type"] != "resource_link" || env.Resources[1]["uri"] != "file:///workspace/link.go" || env.Resources[1]["name"] != "link.go" {
		t.Errorf("unexpected resource_link: %+v", env.Resources[1])
	}
	if env.StructuredContent["status"] != "ok" || env.StructuredContent["count"] != float64(3) {
		t.Errorf("unexpected structured_content: %+v", env.StructuredContent)
	}

	// 2. Oversized 300 KiB multi-byte UTF-8 reply truncates on valid UTF-8 boundary with degraded notes.
	hugeRes := f.call("mcp_call_tool", map[string]any{
		"server_name": "rich",
		"tool_name":   "utf8_huge",
		"arguments":   map[string]any{},
	})
	if hugeRes.IsError {
		t.Fatalf("utf8_huge should not be IsError: %s", hugeRes.Text)
	}
	if len(hugeRes.Text) > maxMCPResultBytes {
		t.Errorf("envelope length %d exceeded maxMCPResultBytes %d", len(hugeRes.Text), maxMCPResultBytes)
	}
	if !utf8.ValidString(hugeRes.Text) {
		t.Fatal("truncated envelope contains invalid UTF-8")
	}
	if len(hugeRes.Degraded) == 0 {
		t.Error("expected Result.Degraded to be populated on truncation")
	}
	var hugeEnv struct {
		Content  []map[string]any `json:"content"`
		Degraded []string         `json:"degraded"`
	}
	if err := json.Unmarshal([]byte(hugeRes.Text), &hugeEnv); err != nil {
		t.Fatalf("truncated envelope is not valid JSON: %v", err)
	}
	if len(hugeEnv.Degraded) == 0 {
		t.Error("expected degraded field in JSON envelope")
	}
	if len(hugeEnv.Content) != 1 {
		t.Fatalf("expected 1 truncated text block, got %d", len(hugeEnv.Content))
	}
	truncText, _ := hugeEnv.Content[0]["text"].(string)
	if !utf8.ValidString(truncText) || len(truncText) == 0 {
		t.Errorf("truncated text block invalid or empty: len=%d valid=%v", len(truncText), utf8.ValidString(truncText))
	}

	// 3. IsError: true with empty content sets is_error: true, error field, and Result.IsError.
	errRes := f.call("mcp_call_tool", map[string]any{
		"server_name": "rich",
		"tool_name":   "empty_error",
		"arguments":   map[string]any{},
	})
	if !errRes.IsError {
		t.Fatalf("expected IsError=true for empty_error, got %+v", errRes)
	}
	var errEnv struct {
		IsError bool   `json:"is_error"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal([]byte(errRes.Text), &errEnv); err != nil {
		t.Fatalf("empty_error envelope is not valid JSON: %v\n%s", err, errRes.Text)
	}
	if !errEnv.IsError || errEnv.Error == "" {
		t.Errorf("expected is_error=true and non-empty error field, got %+v", errEnv)
	}

	// 4. JSON-RPC -32602 with error.data surfaces bounded, hygiene-escaped data.
	rpcRes := f.call("mcp_call_tool", map[string]any{
		"server_name": "rich",
		"tool_name":   "rpc_32602",
		"arguments":   map[string]any{},
	})
	if !rpcRes.IsError {
		t.Fatalf("expected IsError=true for rpc_32602, got %+v", rpcRes)
	}
	if !strings.Contains(rpcRes.Text, `"param":"limit"`) || !strings.Contains(rpcRes.Text, "-32602") {
		t.Errorf("expected -32602 error.data in tool error result, got %s", rpcRes.Text)
	}
	if strings.ContainsRune(rpcRes.Text, '\x1b') || strings.ContainsRune(rpcRes.Text, '\u202e') {
		t.Errorf("expected control/bidi chars in error.data to be hygiene-escaped, got %q", rpcRes.Text)
	}
}
