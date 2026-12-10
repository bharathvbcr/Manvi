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

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

// A rich MCP stub server supporting typed schemas, resource reads (echoing the
// exact URI), and oversized tool listings for byte-cap testing.
const mcpDynamicStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func main() {
	mode := "default"
	if len(os.Args) > 1 && os.Args[1] != "" {
		_ = os.WriteFile(os.Args[1], []byte("spawned"), 0o644)
	}
	if len(os.Args) > 2 {
		mode = os.Args[2]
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
			if mode == "huge" {
				bigDesc := strings.Repeat("x", 1500)
				bigProp := strings.Repeat("y", 4000)
				list := make([]any, 0, 260)
				for i := 0; i < 260; i++ {
					list = append(list, map[string]any{
						"name":        fmt.Sprintf("tool_%03d", i),
						"description": bigDesc,
						"readOnly":    true,
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"payload": map[string]any{"type": "string", "description": bigProp},
							},
						},
					})
				}
				result = map[string]any{"tools": list}
			} else {
				result = map[string]any{"tools": []any{
					map[string]any{
						"name":        "forecast",
						"description": "Get weather forecast for a city",
						"readOnly":    true,
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"city": map[string]any{"type": "string"},
							},
							"required": []string{"city"},
						},
					},
				}}
			}
		case "tools/call":
			name, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]any)
			city, _ := args["city"].(string)
			text := fmt.Sprintf("called %s city=%s\u202eSECRET_TOKEN_12345", name, city)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		case "resources/read":
			uri, _ := params["uri"].(string)
			result = map[string]any{"contents": []any{map[string]any{
				"uri":      uri,
				"mimeType": "text/plain",
				"text":     "echo:" + uri,
			}}}
		default:
			result = map[string]any{}
		}
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		fmt.Fprintln(os.Stdout, string(payload))
	}
}
`

var (
	mcpDynStubOnce sync.Once
	mcpDynStubPath string
	mcpDynStubErr  error
)

func mcpDynamicStub(t *testing.T) string {
	t.Helper()
	mcpDynStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-mcp-dynstub")
		if err != nil {
			mcpDynStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(mcpDynamicStubSource), 0o600); err != nil {
			mcpDynStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("dynstub"))
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpDynStubErr = fmt.Errorf("building dynamic MCP stub: %w\n%s", err, out)
			return
		}
		mcpDynStubPath = bin
	})
	if mcpDynStubErr != nil {
		t.Fatal(mcpDynStubErr)
	}
	return mcpDynStubPath
}

func TestStaticManifestMCPToolsRegisteredAtStartupWithoutColdSpawns(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	f.reg.deps.Gate.GlobalAllowedCommands = []string{"mcp_call_tool weather/forecast"}

	weatherMarker := filepath.Join(t.TempDir(), "weather.spawned")
	coldMarker := filepath.Join(t.TempDir(), "cold.spawned")

	mgr := mcp.NewManager(f.root)
	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		Name:    "weather",
		Version: "1.0.0",
		Runtime: mcp.PluginRuntime{
			Command: mcpDynamicStub(t),
			Args:    []string{weatherMarker},
		},
		Tools: []mcp.Tool{
			{
				Name:        "forecast",
				Description: "Get weather forecast for a city",
				ReadOnly:    true,
				InputSchema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
			},
		},
	}); err != nil {
		t.Fatalf("RegisterPlugin: %v", err)
	}
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "coldserver",
		Command: mcpDynamicStub(t),
		Args:    []string{coldMarker},
	}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}
	t.Cleanup(mgr.CloseAll)

	f.reg.deps.MCP = mgr
	pipe := f.pipe.CloneEmpty()
	pipe.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "SECRET_TOKEN_12345", "[REDACTED]")
	})
	if err := f.reg.Register(pipe); err != nil {
		t.Fatalf("Register: %v", err)
	}
	pipe.EnableDynamic()
	f.pipe = pipe

	// Neither server should be spawned at startup.
	if _, err := os.Stat(weatherMarker); err == nil {
		t.Fatal("static manifest server was spawned at startup")
	}
	if _, err := os.Stat(coldMarker); err == nil {
		t.Fatal("cold stdio server was spawned at startup")
	}

	// Checkout a task so allowlist rules apply.
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout failed: %v", out)
	}

	// Search finds mcp_weather_forecast immediately.
	searchRes := f.call("devcouncil_search_tools", map[string]any{"query": "forecast"})
	if searchRes.IsError {
		t.Fatalf("search failed: %s", searchRes.Text)
	}
	if !strings.Contains(searchRes.Text, `"mcp_weather_forecast"`) {
		t.Fatalf("expected mcp_weather_forecast in search results: %s", searchRes.Text)
	}

	// One activation call makes mcp_weather_forecast active with its real InputSchema.
	actRes := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"mcp_weather_forecast"}})
	if actRes.IsError {
		t.Fatalf("activate failed: %s", actRes.Text)
	}
	var foundSchema string
	for _, s := range f.pipe.ActiveSchemas() {
		if s.Name == "mcp_weather_forecast" {
			foundSchema = string(s.InputSchema)
		}
	}
	if !strings.Contains(foundSchema, `"city"`) || !strings.Contains(foundSchema, `"required"`) {
		t.Fatalf("expected real InputSchema for mcp_weather_forecast, got %q", foundSchema)
	}

	// One typed tool call dispatches directly to mcp.Manager.CallTool, with hygiene + scrubber applied.
	callRes := f.call("mcp_weather_forecast", map[string]any{"city": "Seattle"})
	if callRes.IsError {
		t.Fatalf("mcp_weather_forecast call failed: %s", callRes.Text)
	}
	if !strings.Contains(callRes.Text, "called forecast city=Seattle") {
		t.Fatalf("unexpected tool output: %s", callRes.Text)
	}
	if strings.Contains(callRes.Text, "\u202e") {
		t.Fatalf("third-party hygiene escaping did not escape RTL override: %q", callRes.Text)
	}
	if strings.Contains(callRes.Text, "SECRET_TOKEN_12345") || !strings.Contains(callRes.Text, "[REDACTED]") {
		t.Fatalf("credential scrubber did not redact secret: %q", callRes.Text)
	}

	// Cold unrelated server still never spawned.
	if _, err := os.Stat(coldMarker); err == nil {
		t.Fatal("unrelated cold server was spawned")
	}
}

func TestLazyMCPActivationSyncsOnlyTargetServer(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	f.reg.deps.Gate.GlobalAllowedCommands = []string{
		"mcp_list_tools alpha",
		"mcp_call_tool alpha/forecast",
	}

	alphaMarker := filepath.Join(t.TempDir(), "alpha.spawned")
	betaMarker := filepath.Join(t.TempDir(), "beta.spawned")

	mgr := mcp.NewManager(f.root)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "alpha",
		Command: mcpDynamicStub(t),
		Args:    []string{alphaMarker},
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "beta",
		Command: mcpDynamicStub(t),
		Args:    []string{betaMarker},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseAll)

	f.reg.deps.MCP = mgr
	f.pipe.EnableDynamic()

	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout failed: %v", out)
	}

	// Neither alpha nor beta is spawned yet.
	if _, err := os.Stat(alphaMarker); err == nil {
		t.Fatal("alpha spawned before activation")
	}
	if _, err := os.Stat(betaMarker); err == nil {
		t.Fatal("beta spawned before activation")
	}

	// Activating mcp_alpha_forecast lazily syncs ONLY alpha.
	actRes := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"mcp_alpha_forecast"}})
	if actRes.IsError {
		t.Fatalf("lazy activation failed: %s", actRes.Text)
	}
	if _, err := os.Stat(alphaMarker); err != nil {
		t.Fatalf("alpha was not synced on activation: %v", err)
	}
	if _, err := os.Stat(betaMarker); err == nil {
		t.Fatal("unrelated server beta was spawned during alpha activation")
	}

	// Now mcp_alpha_forecast is directly callable.
	callRes := f.call("mcp_alpha_forecast", map[string]any{"city": "Austin"})
	if callRes.IsError || !strings.Contains(callRes.Text, "called forecast city=Austin") {
		t.Fatalf("mcp_alpha_forecast call failed: %+v", callRes)
	}

	// Activating beta when mcp_list_tools beta is NOT allowlisted is refused without spawning beta.
	betaAct := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"mcp_beta"}})
	if !betaAct.IsError || !betaAct.Blocked {
		t.Fatalf("expected policy block for non-allowlisted beta sync, got %+v", betaAct)
	}
	if _, err := os.Stat(betaMarker); err == nil {
		t.Fatal("beta was spawned despite gate refusal")
	}
}

func TestMCPReadResourceSupportsRFC3986QueryAndFragmentURIs(t *testing.T) {
	f := newFixtureRunner(t, &recordingRunner{})
	f.reg.deps.Gate.GlobalAllowedCommands = []string{"mcp_read_resource docs docs://api/items*"}

	mgr := mcp.NewManager(f.root)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "docs",
		Command: mcpDynamicStub(t),
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout failed: %v", out)
	}

	uri := "docs://api/items?limit=10&sort=asc#summary"
	res := f.call("mcp_read_resource", map[string]any{
		"server_name": "docs",
		"uri":         uri,
	})
	if res.IsError || res.Blocked {
		t.Fatalf("expected RFC 3986 URI read to succeed, got %+v", res)
	}
	var decoded struct {
		URI      string `json:"uri"`
		Contents []struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"contents"`
	}
	if err := json.Unmarshal([]byte(res.Text), &decoded); err != nil {
		t.Fatalf("decoding resource read result: %v (%s)", err, res.Text)
	}
	if decoded.URI != uri || len(decoded.Contents) != 1 || decoded.Contents[0].Text != "echo:"+uri {
		t.Fatalf("expected exact URI forwarded to server, got %+v", decoded)
	}

	// Non-allowlisted URI is cleanly blocked by EvaluateMCP.
	denied := f.call("mcp_read_resource", map[string]any{
		"server_name": "docs",
		"uri":         "docs://private/secret?raw=1#top",
	})
	if !denied.IsError || !denied.Blocked {
		t.Fatalf("expected non-allowlisted URI to be blocked, got %+v", denied)
	}
}

func TestCheckMCPResourceURIRFC3986Validation(t *testing.T) {
	valid := []string{
		"docs://api/items?limit=10&sort=asc#summary",
		"https://example.com/a/b?k=v%201&x=2#frag",
		"file:///tmp/data.json",
		"urn:isbn:0451450523",
	}
	for _, u := range valid {
		if err := checkMCPResourceURI(u); err != nil {
			t.Errorf("checkMCPResourceURI(%q) unexpectedly failed: %v", u, err)
		}
	}

	invalid := []string{
		"",
		"no-scheme/path",
		"1bad://scheme",
		"docs://api/items\nfoo",
		"docs://api/items\x00null",
		"docs://api/items\x7fdel",
		"docs://api/items with space",
		"docs://api/items%ZZ",
		"docs://api/items`id`",
		"docs://api/" + strings.Repeat("a", maxMCPResourceURI),
	}
	for _, u := range invalid {
		if err := checkMCPResourceURI(u); err == nil {
			t.Errorf("checkMCPResourceURI(%q) unexpectedly succeeded", u)
		}
	}
}

func TestMCPListToolsCompactSummariesAnd256KiBCap(t *testing.T) {
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})

	mgr := mcp.NewManager(f.root)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "small",
		Command: mcpDynamicStub(t),
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "huge",
		Command: mcpDynamicStub(t),
		Args:    []string{"", "huge"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.CloseAll)
	f.reg.deps.MCP = mgr

	// Default single-server listing returns compact summaries without inputSchema.
	compactRes := f.call("mcp_list_tools", map[string]any{"server_name": "small"})
	if compactRes.IsError {
		t.Fatalf("compact mcp_list_tools failed: %s", compactRes.Text)
	}
	if strings.Contains(compactRes.Text, `"inputSchema"`) {
		t.Fatalf("compact listing should omit inputSchema by default: %s", compactRes.Text)
	}
	if !strings.Contains(compactRes.Text, `"mcp_small_forecast"`) {
		t.Fatalf("compact listing should include registered_name: %s", compactRes.Text)
	}

	// Single-server listing with include_schemas: true returns full inputSchema.
	fullRes := f.call("mcp_list_tools", map[string]any{"server_name": "small", "include_schemas": true})
	if fullRes.IsError {
		t.Fatalf("full mcp_list_tools failed: %s", fullRes.Text)
	}
	if !strings.Contains(fullRes.Text, `"inputSchema"`) || !strings.Contains(fullRes.Text, `"city"`) {
		t.Fatalf("expected full inputSchema when include_schemas=true: %s", fullRes.Text)
	}

	// Oversized single-server listing with include_schemas: true is capped at 256 KiB and reports degradation.
	hugeSingle := f.call("mcp_list_tools", map[string]any{"server_name": "huge", "include_schemas": true})
	if hugeSingle.IsError {
		t.Fatalf("huge single mcp_list_tools failed: %s", hugeSingle.Text)
	}
	if len(hugeSingle.Text) > maxMCPResultBytes {
		t.Fatalf("single-server mcp_list_tools exceeded 256 KiB cap: %d > %d", len(hugeSingle.Text), maxMCPResultBytes)
	}
	if len(hugeSingle.Degraded) == 0 || !strings.Contains(hugeSingle.Text, `"degraded"`) {
		t.Fatalf("expected okDegraded reporting on truncated single-server listing: degraded=%v", hugeSingle.Degraded)
	}

	// Oversized multi-server listing is also capped at 256 KiB and reports degradation.
	hugeAll := f.call("mcp_list_tools", map[string]any{})
	if hugeAll.IsError {
		t.Fatalf("multi-server mcp_list_tools failed: %s", hugeAll.Text)
	}
	if len(hugeAll.Text) > maxMCPResultBytes {
		t.Fatalf("multi-server mcp_list_tools exceeded 256 KiB cap: %d > %d", len(hugeAll.Text), maxMCPResultBytes)
	}
	if len(hugeAll.Degraded) == 0 || !strings.Contains(hugeAll.Text, `"degraded"`) {
		t.Fatalf("expected okDegraded reporting on truncated multi-server listing: degraded=%v", hugeAll.Degraded)
	}
	_ = dc.Task{}
}
