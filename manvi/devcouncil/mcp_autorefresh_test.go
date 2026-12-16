package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// A configurable stdio MCP server stub for testing auto-refresh on cache miss,
// single-server targeting, notifications/tools/list_changed, reconnects, and
// uncompilable third-party schemas.
//
// Args:
//
//	os.Args[1]: log file path (appends one line per RPC method, e.g. "tools/list", "tools/call:strict_tool")
//	os.Args[2]: mode file path (optional; when containing "v2", tools/list serves v2 schemas)
const mcpAutoRefreshStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func main() {
	logPath := ""
	modePath := ""
	if len(os.Args) > 1 {
		logPath = os.Args[1]
	}
	if len(os.Args) > 2 {
		modePath = os.Args[2]
	}
	appendLog := func(entry string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintln(f, entry)
	}
	isV2 := func() bool {
		if modePath == "" {
			return false
		}
		data, err := os.ReadFile(modePath)
		return err == nil && strings.TrimSpace(string(data)) == "v2"
	}

	appendLog("spawned")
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
		id := q["id"]
		method, _ := q["method"].(string)
		switch method {
		case "initialize":
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-11-25"},
			})
		case "tools/list":
			appendLog("tools/list")
			var tools []any
			if isV2() {
				tools = []any{
					map[string]any{
						"name": "strict_tool",
						"inputSchema": map[string]any{
							"type":                 "object",
							"required":             []string{"v2_arg"},
							"additionalProperties": false,
							"properties": map[string]any{
								"v2_arg": map[string]any{"type": "string", "minLength": 1},
							},
						},
					},
					map[string]any{
						"name":        "broken_schema",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"$ref": "https://example.com/x.json"}}},
					},
				}
			} else {
				tools = []any{
					map[string]any{
						"name": "strict_tool",
						"inputSchema": map[string]any{
							"type":                 "object",
							"required":             []string{"v1_arg"},
							"additionalProperties": false,
							"properties": map[string]any{
								"v1_arg": map[string]any{"type": "string", "minLength": 1},
							},
						},
					},
					map[string]any{
						"name":        "deprecated_tool",
						"inputSchema": map[string]any{"type": "object"},
					},
					map[string]any{
						"name":        "emit_list_changed",
						"inputSchema": map[string]any{"type": "object"},
					},
					map[string]any{
						"name":        "broken_schema",
						"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"$ref": "https://example.com/x.json"}}},
					},
				}
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"tools": tools},
			})
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			appendLog("tools/call:" + name)
			if name == "emit_list_changed" {
				if modePath != "" {
					_ = os.WriteFile(modePath, []byte("v2"), 0o600)
				}
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "notifications/tools/list_changed",
				})
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "executed:" + name}},
				},
			})
		}
	}
}

func writeJSON(v any) {
	data, _ := json.Marshal(v)
	fmt.Fprintln(os.Stdout, string(data))
}
`

var (
	mcpAutoRefreshStubOnce sync.Once
	mcpAutoRefreshStubPath string
	mcpAutoRefreshStubErr  error
)

func buildMCPAutoRefreshStub(t *testing.T) string {
	t.Helper()
	mcpAutoRefreshStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-mcp-autorefresh-stub")
		if err != nil {
			mcpAutoRefreshStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(mcpAutoRefreshStubSource), 0o600); err != nil {
			mcpAutoRefreshStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("autorefresh-stub"))
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpAutoRefreshStubErr = fmt.Errorf("building autorefresh stub: %w\n%s", err, out)
			return
		}
		mcpAutoRefreshStubPath = bin
	})
	if mcpAutoRefreshStubErr != nil {
		t.Fatal(mcpAutoRefreshStubErr)
	}
	return mcpAutoRefreshStubPath
}

type mcpTestApprover struct {
	mu      sync.Mutex
	targets []string
	allowFn func(target string) bool
}

func (a *mcpTestApprover) Approve(_ context.Context, req ui.Request) (ui.Decision, error) {
	a.mu.Lock()
	a.targets = append(a.targets, req.Path)
	fn := a.allowFn
	a.mu.Unlock()
	if fn != nil && fn(req.Path) {
		return ui.Decision{Allow: true, Reason: "test-allow", By: "test"}, nil
	}
	return ui.Decision{Allow: false, Reason: "test-deny", By: "test"}, nil
}

func (a *mcpTestApprover) seenTargets() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.targets...)
}

func newAutoRefreshRegistry(t *testing.T, posture string, approver ui.Approver) (*Registry, *mcp.Manager, string, string) {
	t.Helper()
	root := t.TempDir()
	regFlags := flags.New()
	if err := flags.DefineHarnessFlags(regFlags); err != nil {
		t.Fatal(err)
	}
	if err := regFlags.LoadConfig(map[string]string{flags.HarnessPosture: posture}); err != nil {
		t.Fatal(err)
	}
	g, err := gate.New(regFlags, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)

	logPath := filepath.Join(t.TempDir(), "demo.log")
	modePath := filepath.Join(t.TempDir(), "demo.mode")
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "demo",
		Command: buildMCPAutoRefreshStub(t),
		Args:    []string{logPath, modePath},
	}); err != nil {
		t.Fatal(err)
	}

	reg := &Registry{
		deps: Deps{
			Root:     root,
			Gate:     g,
			MCP:      mgr,
			Approver: approver,
		},
		session: &Session{},
	}
	t.Cleanup(reg.Close)
	return reg, mgr, logPath, modePath
}

func callMCPToolDirect(t *testing.T, reg *Registry, server, tool string, arguments map[string]any) tools.Result {
	t.Helper()
	payload := map[string]any{
		"server_name": server,
		"tool_name":   tool,
	}
	if arguments != nil {
		payload["arguments"] = arguments
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return reg.mcpCallTool(ctx, tools.Call{
		ID:        "c1",
		Name:      "mcp_call_tool",
		Arguments: raw,
	})
}

func readLogLines(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func countLines(lines []string, want string) int {
	n := 0
	for _, line := range lines {
		if line == want {
			n++
		}
	}
	return n
}

func TestMCPCallToolAutoRefreshOnColdCacheSuccessAndTargetsSingleServer(t *testing.T) {
	reg, mgr, demoLog, _ := newAutoRefreshRegistry(t, flags.PostureYolo, nil)

	// Register a second server that must NOT be surveyed when calling "demo".
	otherLog := filepath.Join(t.TempDir(), "other.log")
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "other",
		Command: buildMCPAutoRefreshStub(t),
		Args:    []string{otherLog},
	}); err != nil {
		t.Fatal(err)
	}

	// Cold cache: valid call auto-refreshes "demo", validates args, and executes.
	res := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "hello"})
	if res.IsError {
		t.Fatalf("cold-cache valid call failed: %s", res.Text)
	}
	if !strings.Contains(res.Text, "executed:strict_tool") {
		t.Errorf("unexpected result text: %q", res.Text)
	}
	if _, err := os.Stat(otherLog); err == nil {
		t.Fatal("auto-refresh surveyed unrelated server \"other\"")
	}
	if got := countLines(readLogLines(demoLog), "tools/list"); got != 1 {
		t.Fatalf("expected 1 tools/list on cold cache, got %d", got)
	}

	// Second call hits the warm cache without issuing another tools/list.
	res2 := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "again"})
	if res2.IsError {
		t.Fatalf("warm-cache valid call failed: %s", res2.Text)
	}
	if got := countLines(readLogLines(demoLog), "tools/list"); got != 1 {
		t.Fatalf("warm-cache call triggered extra tools/list: got %d, want 1", got)
	}
}

func TestMCPCallToolColdCacheRefusesUnknownToolAndBadArgsBeforeCallEscalation(t *testing.T) {
	approver := &mcpTestApprover{
		allowFn: func(target string) bool {
			// Permit mcp_list_tools refresh; deny any mcp_call_tool escalation.
			return target == "mcp_list_tools demo"
		},
	}
	reg, _, demoLog, _ := newAutoRefreshRegistry(t, flags.PostureStrict, approver)

	// 1. Hallucinated tool name on cold cache must refresh, then fail locally
	// before mcp_call_tool approval escalation or dispatch.
	unknownRes := callMCPToolDirect(t, reg, "demo", "hallucinated_tool", map[string]any{})
	if !unknownRes.IsError {
		t.Fatalf("expected unknown tool error, got success: %s", unknownRes.Text)
	}
	if unknownRes.Blocked {
		t.Errorf("unknown tool should fail locally without policy Blocked=true: %+v", unknownRes)
	}
	if !strings.Contains(unknownRes.Text, "unknown MCP tool demo/hallucinated_tool") {
		t.Errorf("unexpected unknown tool error: %q", unknownRes.Text)
	}

	// 2. Bad arguments on existing tool must also fail locally before mcp_call_tool escalation.
	badArgsRes := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"wrong": 123})
	if !badArgsRes.IsError {
		t.Fatalf("expected argument validation error, got success: %s", badArgsRes.Text)
	}
	if badArgsRes.Blocked {
		t.Errorf("invalid arguments should fail locally without policy Blocked=true: %+v", badArgsRes)
	}
	if !strings.Contains(badArgsRes.Text, `missing required field "v1_arg"`) {
		t.Errorf("unexpected validation error: %q", badArgsRes.Text)
	}

	// Approver must have seen ONLY "mcp_list_tools demo", never "mcp_call_tool ...".
	for _, target := range approver.seenTargets() {
		if strings.HasPrefix(target, "mcp_call_tool ") {
			t.Errorf("invalid call escalated to mcp_call_tool approval: %q", target)
		}
	}
	for _, line := range readLogLines(demoLog) {
		if strings.HasPrefix(line, "tools/call:") {
			t.Errorf("server received tools/call despite local refusal: %s", line)
		}
	}
}

func TestMCPCallToolAutoRefreshPolicyRefusalBlocksWithoutCallingServer(t *testing.T) {
	approver := &mcpTestApprover{
		allowFn: func(string) bool { return false },
	}
	reg, _, demoLog, _ := newAutoRefreshRegistry(t, flags.PostureStrict, approver)

	res := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "hello"})
	if !res.IsError || !res.Blocked {
		t.Fatalf("expected blocked policy refusal when mcp_list_tools is denied, got: %+v", res)
	}
	if !strings.Contains(res.Text, "mcp_list_tools demo") {
		t.Errorf("refusal does not name mcp_list_tools demo: %q", res.Text)
	}
	if _, err := os.Stat(demoLog); err == nil {
		t.Fatal("server was spawned despite mcp_list_tools policy refusal")
	}
}

func TestMCPCallToolUnregisteredServerFailsBeforeRefreshPolicyGate(t *testing.T) {
	approver := &mcpTestApprover{
		allowFn: func(string) bool { return false },
	}
	reg, _, _, _ := newAutoRefreshRegistry(t, flags.PostureStrict, approver)

	res := callMCPToolDirect(t, reg, "unregistered", "any_tool", map[string]any{})
	if !res.IsError {
		t.Fatalf("expected error for unregistered server, got success: %s", res.Text)
	}
	if res.Blocked {
		t.Errorf("unregistered server should fail registration check before policy gate: %+v", res)
	}
	if got := approver.seenTargets(); len(got) != 0 {
		t.Errorf("unregistered server unexpectedly triggered policy escalation: %v", got)
	}
}

func TestMCPCallToolInvalidatesRegistryIndexOnListChangedAndClientClose(t *testing.T) {
	t.Run("notifications/tools/list_changed clears stale Registry.mcpIndex and refreshes v2 schema", func(t *testing.T) {
		reg, _, demoLog, _ := newAutoRefreshRegistry(t, flags.PostureYolo, nil)

		// Populate v1 cache via lazy refresh.
		res := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "ok"})
		if res.IsError {
			t.Fatalf("initial v1 call failed: %s", res.Text)
		}
		if _, found, listed := reg.mcpIndex.lookupServer("demo", "strict_tool"); !found || !listed {
			t.Fatalf("expected demo/strict_tool in Registry.mcpIndex, got found=%v listed=%v", found, listed)
		}

		// Trigger notifications/tools/list_changed (server switches to v2).
		changed := callMCPToolDirect(t, reg, "demo", "emit_list_changed", map[string]any{})
		if changed.IsError {
			t.Fatalf("emit_list_changed failed: %s", changed.Text)
		}

		// Registry.mcpIndex must be cleared immediately.
		deadline := time.Now().Add(2 * time.Second)
		for {
			if _, _, listed := reg.mcpIndex.lookupServer("demo", "strict_tool"); !listed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("Registry.mcpIndex retained stale entry after notifications/tools/list_changed")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Calling removed v1 tool must refresh v2 listing and refuse locally as unknown.
		depRes := callMCPToolDirect(t, reg, "demo", "deprecated_tool", map[string]any{})
		if !depRes.IsError || !strings.Contains(depRes.Text, "unknown MCP tool demo/deprecated_tool") {
			t.Fatalf("expected unknown tool refusal for deprecated_tool after list_changed, got: %+v", depRes)
		}

		// Calling strict_tool with old v1_arg must fail against refreshed v2 schema.
		v1Res := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "old"})
		if !v1Res.IsError || !strings.Contains(v1Res.Text, `missing required field "v2_arg"`) {
			t.Fatalf("expected v2 schema validation error for old v1_arg, got: %+v", v1Res)
		}

		// Calling strict_tool with v2_arg must succeed.
		v2Res := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v2_arg": "fresh"})
		if v2Res.IsError || !strings.Contains(v2Res.Text, "executed:strict_tool") {
			t.Fatalf("expected v2 call to succeed, got: %+v", v2Res)
		}
		if got := countLines(readLogLines(demoLog), "tools/list"); got != 2 {
			t.Errorf("expected 2 tools/list calls (v1 + v2 refresh), got %d", got)
		}
	})

	t.Run("Client.Close clears Registry.mcpIndex and triggers lazy refresh on reconnect", func(t *testing.T) {
		reg, mgr, demoLog, _ := newAutoRefreshRegistry(t, flags.PostureYolo, nil)

		res := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "before-close"})
		if res.IsError {
			t.Fatalf("initial call failed: %s", res.Text)
		}
		if _, _, listed := reg.mcpIndex.lookupServer("demo", "strict_tool"); !listed {
			t.Fatal("expected demo in Registry.mcpIndex after call")
		}

		client, err := mgr.Client(context.Background(), "demo")
		if err != nil {
			t.Fatalf("mgr.Client: %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("client.Close: %v", err)
		}

		// Closing the client must immediately clear Registry.mcpIndex.
		if _, _, listed := reg.mcpIndex.lookupServer("demo", "strict_tool"); listed {
			t.Fatal("Registry.mcpIndex retained stale entry after Client.Close")
		}

		// Next call automatically reconnects, refreshes tools/list, validates, and succeeds.
		res2 := callMCPToolDirect(t, reg, "demo", "strict_tool", map[string]any{"v1_arg": "after-close"})
		if res2.IsError || !strings.Contains(res2.Text, "executed:strict_tool") {
			t.Fatalf("post-close call failed: %+v", res2)
		}
		if got := countLines(readLogLines(demoLog), "tools/list"); got != 2 {
			t.Errorf("expected 2 tools/list calls (before + after close), got %d", got)
		}
	})
}

func TestMCPCallToolUncompilableSchemaEmitsRecordedDiagnosticWarning(t *testing.T) {
	reg, mgr, _, _ := newAutoRefreshRegistry(t, flags.PostureYolo, nil)

	res := callMCPToolDirect(t, reg, "demo", "broken_schema", map[string]any{"x": "anything"})
	if res.IsError {
		t.Fatalf("uncompilable schema should degrade safely and run tool, got error: %s", res.Text)
	}
	if !strings.Contains(res.Text, "executed:broken_schema") {
		t.Errorf("result missing tool output: %q", res.Text)
	}
	if !strings.Contains(res.Text, "[warning: schema validation bypassed for demo/broken_schema:") {
		t.Errorf("result missing visible schema compile warning: %q", res.Text)
	}

	diags := mgr.Diagnostics("demo")
	foundDiag := false
	for _, d := range diags {
		if strings.Contains(d, "schema validation bypassed for demo/broken_schema:") {
			foundDiag = true
			break
		}
	}
	if !foundDiag {
		t.Errorf("mgr.Diagnostics(\"demo\") did not record schema compile warning: %v", diags)
	}
}
