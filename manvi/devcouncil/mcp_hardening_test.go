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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// A richer stub MCP server that supports tools/list (with typed schemas) and
// resources/read (echoing back the exact URI it received).
const mcpHardeningStubSource = `package main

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
		if json.Unmarshal([]byte(line), &q) != nil {
			continue
		}
		id := q["id"]
		if id == nil {
			continue
		}
		method, _ := q["method"].(string)
		params, _ := q["params"].(map[string]any)
		var result map[string]any
		switch method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{
					"name":        "query_docs",
					"description": "Search project documentation index",
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"query": map[string]any{"type": "string", "minLength": 1},
							"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
							"mode":  map[string]any{"type": "string", "enum": []any{"fast", "full"}},
							"tags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						},
						"required": []any{"query"},
					},
				},
			}}
		case "resources/read":
			uri, _ := params["uri"].(string)
			result = map[string]any{"contents": []any{
				map[string]any{"uri": uri, "mimeType": "text/plain", "text": "echo-uri:" + uri},
			}}
		default:
			result = map[string]any{"content": []any{
				map[string]any{"type": "text", "text": "ok"},
			}}
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		fmt.Fprintln(os.Stdout, string(payload))
	}
}
`

var (
	mcpHardeningStubOnce sync.Once
	mcpHardeningStubPath string
	mcpHardeningStubErr  error
	mcpHardeningStubDir  string
)

func mcpHardeningStub(t *testing.T) string {
	t.Helper()
	mcpHardeningStubOnce.Do(func() {
		mcpHardeningStubDir, mcpHardeningStubErr = os.MkdirTemp("", "devcouncil-mcp-hardening-stub")
		if mcpHardeningStubErr != nil {
			return
		}
		src := filepath.Join(mcpHardeningStubDir, "main.go")
		if mcpHardeningStubErr = os.WriteFile(src, []byte(mcpHardeningStubSource), 0o600); mcpHardeningStubErr != nil {
			return
		}
		bin := filepath.Join(mcpHardeningStubDir, exeName("hardening-stub"))
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpHardeningStubErr = fmt.Errorf("building MCP hardening stub: %w\n%s", err, out)
			return
		}
		mcpHardeningStubPath = bin
	})
	if mcpHardeningStubErr != nil {
		t.Fatal(mcpHardeningStubErr)
	}
	return mcpHardeningStubPath
}

func wireHardeningMCPStub(t *testing.T, f *fixture, serverName string) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), serverName+"-spawned")
	mgr := f.reg.deps.MCP
	if mgr == nil {
		mgr = mcp.NewManager(f.root)
		t.Cleanup(mgr.CloseAll)
		f.reg.deps.MCP = mgr
	}
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    serverName,
		Command: mcpHardeningStub(t),
		Args:    []string{marker},
	}); err != nil {
		t.Fatal(err)
	}
	return marker
}

func TestSearchToolsSurfacesStaticAndCachedMCPServerTools(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	mgr := mcp.NewManager(f.root)
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	// 1. Static plugin manifest tool should be searchable before mcp_list_tools is called.
	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "weather-plugin",
		Version:       "1.0.0",
		Runtime:       mcp.PluginRuntime{Command: "echo"},
		Tools: []mcp.Tool{
			{
				Name:        "get_forecast",
				Description: "Fetch meteorological forecast for a city",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
				ReadOnly:    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	res := f.call("devcouncil_search_tools", map[string]any{"query": "forecast"})
	if res.IsError {
		t.Fatalf("devcouncil_search_tools failed: %s", res.Text)
	}
	var out struct {
		Count   int                 `json:"count"`
		Results []tools.ToolSummary `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decoding search result: %v (%s)", err, res.Text)
	}
	foundStatic := false
	for _, s := range out.Results {
		if s.Name == "get_forecast" && s.Server == "weather-plugin" && s.Group == tools.GroupMCP {
			foundStatic = true
		}
	}
	if !foundStatic {
		t.Fatalf("expected static MCP tool get_forecast on weather-plugin in search results, got: %+v", out.Results)
	}

	// 2. Live server tool becomes searchable once mcp_list_tools completes.
	wireHardeningMCPStub(t, f, "docs")
	listRes := f.call("mcp_list_tools", map[string]any{"server_name": "docs"})
	if listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}

	res2 := f.call("devcouncil_search_tools", map[string]any{"query": "query_docs"})
	if res2.IsError {
		t.Fatalf("devcouncil_search_tools failed: %s", res2.Text)
	}
	var out2 struct {
		Count   int                 `json:"count"`
		Results []tools.ToolSummary `json:"results"`
	}
	if err := json.Unmarshal([]byte(res2.Text), &out2); err != nil {
		t.Fatalf("decoding search result: %v (%s)", err, res2.Text)
	}
	foundLive := false
	for _, s := range out2.Results {
		if s.Name == "query_docs" && s.Server == "docs" && s.Group == tools.GroupMCP {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatalf("expected cached MCP tool query_docs on docs in search results, got: %+v", out2.Results)
	}
}

func TestMCPCallToolValidatesArgumentsLocallyBeforeDispatch(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	mgr := mcp.NewManager(f.root)
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	// Register a static plugin backed by a stub that writes a marker if ever spawned.
	marker := filepath.Join(t.TempDir(), "should-not-spawn")
	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "strict-srv",
		Version:       "1.0.0",
		Runtime: mcp.PluginRuntime{
			Command: mcpHardeningStub(t),
			Args:    []string{marker},
		},
		Tools: []mcp.Tool{
			{
				Name:        "search",
				Description: "Search records",
				InputSchema: json.RawMessage(`{
					"type":"object",
					"properties":{
						"query":{"type":"string","minLength":1},
						"limit":{"type":"integer","minimum":1},
						"tags":{"type":"array","items":{"type":"string"}},
						"mode":{"type":"string","enum":["fast","full"]}
					},
					"required":["query"]
				}`),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	invalidCases := []struct {
		name    string
		args    map[string]any
		wantSub string
	}{
		{
			name:    "missing required property",
			args:    map[string]any{"limit": 10},
			wantSub: `missing required field "query"`,
		},
		{
			name:    "wrong type for string",
			args:    map[string]any{"query": 42},
			wantSub: `field "query" must be string`,
		},
		{
			name:    "wrong type for integer (float)",
			args:    map[string]any{"query": "hello", "limit": 3.5},
			wantSub: `field "limit" must be integer`,
		},
		{
			name:    "wrong type for integer (string)",
			args:    map[string]any{"query": "hello", "limit": "ten"},
			wantSub: `field "limit" must be integer`,
		},
		{
			name:    "invalid array item type",
			args:    map[string]any{"query": "hello", "tags": []any{"ok", 123}},
			wantSub: `field "tags[1]" must be string`,
		},
		{
			name:    "invalid enum value",
			args:    map[string]any{"query": "hello", "mode": "turbo"},
			wantSub: `field "mode" must be one of "fast", "full", got "turbo"`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.call("mcp_call_tool", map[string]any{
				"server_name": "strict-srv",
				"tool_name":   "search",
				"arguments":   tc.args,
			})
			if !res.IsError {
				t.Fatalf("expected validation error for %s, got success: %s", tc.name, res.Text)
			}
			if !strings.Contains(res.Text, tc.wantSub) {
				t.Errorf("validation error %q does not contain %q", res.Text, tc.wantSub)
			}
		})
	}

	// None of the invalid calls should have spawned the server.
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("invalid mcp_call_tool arguments still started the MCP server")
	}

	// Valid arguments must pass validation and reach the server.
	validRes := f.call("mcp_call_tool", map[string]any{
		"server_name": "strict-srv",
		"tool_name":   "search",
		"arguments": map[string]any{
			"query": "hello",
			"limit": 5,
			"tags":  []any{"go", "mcp"},
			"mode":  "fast",
		},
	})
	if validRes.IsError {
		t.Fatalf("valid mcp_call_tool call failed: %s", validRes.Text)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("valid mcp_call_tool did not reach server: %v", err)
	}
}

func TestMCPListToolsOmitsSchemasByDefaultAndCapsAt256KiBWithDegraded(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	mgr := mcp.NewManager(f.root)
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	// Create 4 static plugins with large schemas (> 300 KiB total with schemas,
	// and large descriptions to also test truncation even without schemas).
	bigSchema := json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"blob":{"type":"string","description":%q}}}`, strings.Repeat("S", 20<<10)))
	for sIdx := 0; sIdx < 4; sIdx++ {
		toolsList := make([]mcp.Tool, 0, 10)
		for tIdx := 0; tIdx < 10; tIdx++ {
			toolsList = append(toolsList, mcp.Tool{
				Name:        fmt.Sprintf("tool_%d_%d", sIdx, tIdx),
				Description: fmt.Sprintf("Tool %d on server %d", tIdx, sIdx),
				InputSchema: bigSchema,
			})
		}
		if err := mgr.RegisterPlugin(&mcp.PluginManifest{
			SchemaVersion: mcp.OpenPluginStandardVersion,
			Name:          fmt.Sprintf("srv-%d", sIdx),
			Version:       "1.0.0",
			Runtime:       mcp.PluginRuntime{Command: "echo"},
			Tools:         toolsList,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Default multi-server listing omits inputSchema and stays well under 256 KiB.
	multiRes := f.call("mcp_list_tools", map[string]any{})
	if multiRes.IsError {
		t.Fatalf("multi-server mcp_list_tools failed: %s", multiRes.Text)
	}
	if len(multiRes.Text) > maxMCPResultBytes {
		t.Fatalf("multi-server mcp_list_tools exceeded %d bytes: got %d", maxMCPResultBytes, len(multiRes.Text))
	}
	if strings.Contains(multiRes.Text, `"inputSchema"`) {
		t.Fatalf("multi-server mcp_list_tools should omit inputSchema by default")
	}

	// 2. Explicit include_schemas=true on huge multi-server listing must cap <= 256 KiB and mark okDegraded.
	withSchemasRes := f.call("mcp_list_tools", map[string]any{"include_schemas": true})
	if withSchemasRes.IsError {
		t.Fatalf("multi-server mcp_list_tools(include_schemas=true) failed: %s", withSchemasRes.Text)
	}
	if len(withSchemasRes.Text) > maxMCPResultBytes {
		t.Fatalf("capped mcp_list_tools exceeded %d bytes: got %d", maxMCPResultBytes, len(withSchemasRes.Text))
	}
	if len(withSchemasRes.Degraded) == 0 {
		t.Fatalf("expected truncated mcp_list_tools to set Result.Degraded via okDegraded")
	}
	if !strings.Contains(withSchemasRes.Text, `"degraded"`) {
		t.Fatalf("expected degraded note inside JSON payload: %s", withSchemasRes.Text[:min(300, len(withSchemasRes.Text))])
	}

	// 3. Single-server listing supports include_schemas=false and include_schemas=true.
	wireHardeningMCPStub(t, f, "live-docs")
	singleNoSchema := f.call("mcp_list_tools", map[string]any{"server_name": "live-docs", "include_schemas": false})
	if singleNoSchema.IsError {
		t.Fatalf("single-server include_schemas=false failed: %s", singleNoSchema.Text)
	}
	if strings.Contains(singleNoSchema.Text, `"inputSchema"`) {
		t.Fatalf("expected inputSchema omitted when include_schemas=false: %s", singleNoSchema.Text)
	}

	singleWithSchema := f.call("mcp_list_tools", map[string]any{"server_name": "live-docs", "include_schemas": true})
	if singleWithSchema.IsError {
		t.Fatalf("single-server include_schemas=true failed: %s", singleWithSchema.Text)
	}
	if !strings.Contains(singleWithSchema.Text, `"inputSchema"`) {
		t.Fatalf("expected inputSchema included when include_schemas=true: %s", singleWithSchema.Text)
	}
}

func TestMCPReadResourceAcceptsRFC3986QueryAndFragmentAndEncodesForGate(t *testing.T) {
	uri := "https://docs.example/item?id=42&view=full#top"
	if err := checkMCPResourceURI(uri); err != nil {
		t.Fatalf("valid RFC 3986 URI rejected: %v", err)
	}

	target := mcpReadResourceTarget("docs", uri)
	wantTarget := "mcp_read_resource docs https://docs.example/item%3Fid=42%26view=full%23top"
	if target != wantTarget {
		t.Fatalf("mcpReadResourceTarget = %q, want %q", target, wantTarget)
	}
	if parts := policy.SplitCommandChain(target); len(parts) != 1 {
		t.Fatalf("gate target split into %d command-chain parts: %v", len(parts), parts)
	}

	// Even a URI with adjacent && (valid RFC 3986 query/path chars) must not split in SplitCommandChain.
	ampURI := "https://docs.example/a?x=1&&y=2#frag"
	if err := checkMCPResourceURI(ampURI); err != nil {
		t.Fatalf("URI with && rejected: %v", err)
	}
	ampTarget := mcpReadResourceTarget("docs", ampURI)
	if parts := policy.SplitCommandChain(ampTarget); len(parts) != 1 {
		t.Fatalf("ampTarget split into %d parts: %v", len(parts), parts)
	}

	// Malformed percent-encoding and missing scheme must be rejected.
	for _, bad := range []string{
		"no-scheme/path?a=1",
		"https://docs.example/%ZZ",
		"https://docs.example/item;rm",
		"https://docs.example/item?x=$(whoami)",
	} {
		if err := checkMCPResourceURI(bad); err == nil {
			t.Errorf("checkMCPResourceURI(%q) unexpectedly succeeded", bad)
		}
	}

	// End-to-end: mcp_read_resource passes the original unencoded URI to mgr.ReadResource.
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	wireHardeningMCPStub(t, f, "docs")
	res := f.call("mcp_read_resource", map[string]any{
		"server_name": "docs",
		"uri":         uri,
	})
	if res.IsError {
		t.Fatalf("mcp_read_resource failed for RFC 3986 query/fragment URI: %s", res.Text)
	}
	// Decode the JSON payload (before any trailing demotion annotation line).
	jsonLine := strings.SplitN(res.Text, "\n", 2)[0]
	var readOut struct {
		Server   string `json:"server"`
		URI      string `json:"uri"`
		Contents []struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"contents"`
	}
	if err := json.Unmarshal([]byte(jsonLine), &readOut); err != nil {
		t.Fatalf("decoding mcp_read_resource result: %v (%s)", err, res.Text)
	}
	if readOut.URI != uri || len(readOut.Contents) != 1 || readOut.Contents[0].Text != "echo-uri:"+uri {
		t.Fatalf("server did not receive original unencoded URI %q; got: %+v", uri, readOut)
	}
}

func TestMCPTargetAliasingAndDisambiguation(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	mgr := mcp.NewManager(f.root)
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "weather-plugin",
		Version:       "1.0.0",
		Runtime:       mcp.PluginRuntime{Command: "echo", Args: []string{"noop"}},
		Tools: []mcp.Tool{
			{
				Name:        "get_forecast",
				Description: "Fetch meteorological forecast for a city",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
				ReadOnly:    true,
			},
			{
				Name:        "shared_lookup",
				Description: "Lookup weather records",
				InputSchema: json.RawMessage(`{"type":"object"}`),
				ReadOnly:    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "geo-plugin",
		Version:       "1.0.0",
		Runtime:       mcp.PluginRuntime{Command: "echo", Args: []string{"noop"}},
		Tools: []mcp.Tool{
			{
				Name:        "shared_lookup",
				Description: "Lookup geographic coordinates",
				InputSchema: json.RawMessage(`{"type":"object"}`),
				ReadOnly:    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	f.pipe.EnableDynamic()
	if f.pipe.IsActive("mcp_call_tool") {
		t.Fatal("mcp_call_tool should start inactive in dynamic mode")
	}

	// 1. Ambiguous bare MCP tool name must fail closed with server:tool candidates and zero mutation.
	ambRes := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"shared_lookup"}})
	if !ambRes.IsError {
		t.Fatalf("expected disambiguation error for ambiguous bare MCP tool name, got: %s", ambRes.Text)
	}
	for _, want := range []string{"geo-plugin:shared_lookup", "weather-plugin:shared_lookup", "server:tool"} {
		if !strings.Contains(ambRes.Text, want) {
			t.Errorf("disambiguation error %q missing %q", ambRes.Text, want)
		}
	}
	if f.pipe.IsActive("mcp_call_tool") {
		t.Fatal("ambiguous MCP activation mutated GroupMCP state")
	}

	// 2. Unique bare MCP tool name activates GroupMCP and returns mcp_bindings.
	actRes := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"get_forecast"}})
	if actRes.IsError {
		t.Fatalf("devcouncil_activate_tools([get_forecast]) failed: %s", actRes.Text)
	}
	if !f.pipe.IsActive("mcp_call_tool") {
		t.Fatal("expected GroupMCP (mcp_call_tool) to become active")
	}
	var out struct {
		Activated   []string     `json:"activated"`
		MCPBindings []mcpBinding `json:"mcp_bindings"`
	}
	if err := json.Unmarshal([]byte(actRes.Text), &out); err != nil {
		t.Fatalf("decoding activate response: %v (%s)", err, actRes.Text)
	}
	if len(out.MCPBindings) != 1 ||
		out.MCPBindings[0].ServerName != "weather-plugin" ||
		out.MCPBindings[0].ToolName != "get_forecast" ||
		out.MCPBindings[0].InvokeVia != "mcp_call_tool" {
		t.Fatalf("unexpected mcp_bindings: %+v", out.MCPBindings)
	}

	// 3. Explicit server:tool disambiguates shared_lookup cleanly.
	qualRes := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"geo-plugin:shared_lookup"}})
	if qualRes.IsError {
		t.Fatalf("devcouncil_activate_tools([geo-plugin:shared_lookup]) failed: %s", qualRes.Text)
	}
	var out2 struct {
		MCPBindings []mcpBinding `json:"mcp_bindings"`
	}
	if err := json.Unmarshal([]byte(qualRes.Text), &out2); err != nil {
		t.Fatalf("decoding qualified activate response: %v (%s)", err, qualRes.Text)
	}
	if len(out2.MCPBindings) != 1 ||
		out2.MCPBindings[0].ServerName != "geo-plugin" ||
		out2.MCPBindings[0].ToolName != "shared_lookup" ||
		out2.MCPBindings[0].InvokeVia != "mcp_call_tool" {
		t.Fatalf("unexpected qualified mcp_bindings: %+v", out2.MCPBindings)
	}
}
