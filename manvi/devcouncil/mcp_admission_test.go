package devcouncil

import (
	"context"
	json "encoding/json/v2"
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
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// mcpAdmissionStubSource speaks stdio JSON-RPC for MCP admission tests:
//   - writes a spawn marker file when started (args[1])
//   - lists tools ("echo", "emit_list_changed", "broken_schema")
//   - when "emit_list_changed" is called, emits a notifications/tools/list_changed
//     notification and switches subsequent tools/list responses to advertise
//     only "echo_v2"
//   - increments a call log file (args[2]) whenever tools/call is invoked
const mcpAdmissionStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] != "" {
		_ = os.WriteFile(os.Args[1], []byte("spawned"), 0o644)
	}
	callLog := ""
	if len(os.Args) > 2 {
		callLog = os.Args[2]
	}

	version := 1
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
			reply(q["id"], map[string]any{"protocolVersion": "2025-11-25"})
		case "tools/list":
			if version == 1 {
				reply(q["id"], map[string]any{
					"tools": []any{
						map[string]any{
							"name": "echo",
							"inputSchema": map[string]any{
								"type":                 "object",
								"required":             []string{"msg"},
								"additionalProperties": false,
								"properties": map[string]any{
									"msg": map[string]any{"type": "string"},
								},
							},
						},
						map[string]any{
							"name":        "emit_list_changed",
							"inputSchema": map[string]any{"type": "object"},
						},
						map[string]any{
							"name": "broken_schema",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"x": map[string]any{"$ref": "https://example.com/x.json"},
								},
							},
						},
					},
				})
			} else {
				reply(q["id"], map[string]any{
					"tools": []any{
						map[string]any{
							"name": "echo_v2",
							"inputSchema": map[string]any{
								"type":       "object",
								"properties": map[string]any{"text": map[string]any{"type": "string"}},
							},
						},
					},
				})
			}
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			if callLog != "" {
				f, err := os.OpenFile(callLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
				if err == nil {
					_, _ = fmt.Fprintln(f, name)
					_ = f.Close()
				}
			}
			if name == "emit_list_changed" {
				version = 2
				notif, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"method":  "notifications/tools/list_changed",
				})
				fmt.Fprintln(os.Stdout, string(notif))
			}
			reply(q["id"], map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "ran:" + name}},
			})
		default:
			reply(q["id"], map[string]any{})
		}
	}
}

func reply(id any, result map[string]any) {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	fmt.Fprintln(os.Stdout, string(payload))
}
`

var (
	mcpAdmissionStubOnce sync.Once
	mcpAdmissionStubPath string
	mcpAdmissionStubErr  error
)

func buildMCPAdmissionStub(t *testing.T) string {
	t.Helper()
	mcpAdmissionStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-mcp-admission-stub")
		if err != nil {
			mcpAdmissionStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(mcpAdmissionStubSource), 0o600); err != nil {
			mcpAdmissionStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("admission-stub"))
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpAdmissionStubErr = fmt.Errorf("building admission stub: %w\n%s", err, out)
			return
		}
		mcpAdmissionStubPath = bin
	})
	if mcpAdmissionStubErr != nil {
		t.Fatal(mcpAdmissionStubErr)
	}
	return mcpAdmissionStubPath
}

func newAdmissionGate(t *testing.T, root, posture string) *gate.Gate {
	t.Helper()
	regFlags := flags.New()
	if err := flags.DefineHarnessFlags(regFlags); err != nil {
		t.Fatal(err)
	}
	if posture != "" {
		if err := regFlags.LoadConfig(map[string]string{flags.HarnessPosture: posture}); err != nil {
			t.Fatal(err)
		}
	}
	g, err := gate.New(regFlags, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func runMCPTool(t *testing.T, pipe *tools.Registry, name string, args map[string]any) tools.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return pipe.Run(ctx, tools.Call{
		ID:        "call-1",
		Name:      name,
		Arguments: raw,
	})
}

func TestMCPCallToolRejectsUnlistedServerWithoutStartingOrEscalating(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "spawned")
	callLog := filepath.Join(t.TempDir(), "calls.log")

	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "srv",
		Command: buildMCPAdmissionStub(t),
		Args:    []string{marker, callLog},
	}); err != nil {
		t.Fatal(err)
	}

	approver := &recordingApprover{}
	reg := &Registry{
		deps: Deps{
			Root:     root,
			Gate:     newAdmissionGate(t, root, ""),
			Approver: approver,
			MCP:      mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	res := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "echo",
		"arguments":   map[string]any{"msg": "hi"},
	})
	if !res.IsError {
		t.Fatalf("expected local error for unlisted server, got success: %s", res.Text)
	}
	if res.Blocked {
		t.Errorf("unlisted server refusal should not be marked policy-blocked: %+v", res)
	}
	if !strings.Contains(res.Text, "mcp_list_tools") || !strings.Contains(res.Text, "No action was taken.") {
		t.Errorf("unlisted server error %q should direct model to mcp_list_tools and follow local format", res.Text)
	}
	if len(approver.asked) != 0 {
		t.Fatalf("approver was called %d times for unlisted server; want 0", len(approver.asked))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("mcp_call_tool started the MCP server on a cache miss")
	}
}

func TestMCPCallToolRejectsUnknownToolOnListedServerBeforePolicyAndEscalation(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "spawned")
	callLog := filepath.Join(t.TempDir(), "calls.log")

	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "srv",
		Command: buildMCPAdmissionStub(t),
		Args:    []string{marker, callLog},
	}); err != nil {
		t.Fatal(err)
	}

	// List tools first under yolo posture, then switch to strict gate with approver.
	reg := &Registry{
		deps: Deps{
			Root: root,
			Gate: newAdmissionGate(t, root, flags.PostureYolo),
			MCP:  mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	listRes := runMCPTool(t, pipe, "mcp_list_tools", map[string]any{"server_name": "srv"})
	if listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}

	approver := &recordingApprover{}
	reg.deps.Gate = newAdmissionGate(t, root, "")
	reg.deps.Approver = approver

	res := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "hallucinated_tool",
		"arguments":   map[string]any{},
	})
	if !res.IsError {
		t.Fatalf("expected local error for unknown tool, got success: %s", res.Text)
	}
	if res.Blocked {
		t.Errorf("unknown tool refusal should not reach policy gate: %+v", res)
	}
	if !strings.Contains(res.Text, "unknown MCP tool srv/hallucinated_tool") || !strings.Contains(res.Text, "mcp_list_tools") {
		t.Errorf("unknown tool error %q missing tool name or recovery hint", res.Text)
	}
	if len(approver.asked) != 0 {
		t.Fatalf("approver was called %d times for unknown tool; want 0", len(approver.asked))
	}
	if data, err := os.ReadFile(callLog); err == nil && len(data) > 0 {
		t.Fatalf("server tools/call was invoked for unknown tool: %s", string(data))
	}
}

func TestMCPCacheInvalidationOnClientCloseClearsRegistryIndex(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "spawned")
	callLog := filepath.Join(t.TempDir(), "calls.log")

	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "srv",
		Command: buildMCPAdmissionStub(t),
		Args:    []string{marker, callLog},
	}); err != nil {
		t.Fatal(err)
	}

	reg := &Registry{
		deps: Deps{
			Root: root,
			Gate: newAdmissionGate(t, root, flags.PostureYolo),
			MCP:  mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	if listRes := runMCPTool(t, pipe, "mcp_list_tools", map[string]any{"server_name": "srv"}); listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}
	if _, state := reg.mcpIndex.lookupState("srv", "echo"); state != mcp.ToolLookupFound {
		t.Fatalf("expected srv/echo in mcpIndex after listing, got state=%v", state)
	}

	// Close the live client directly; both Client.cachedTools and Registry.mcpIndex must clear immediately.
	client, err := mgr.Client(context.Background(), "srv")
	if err != nil {
		t.Fatalf("mgr.Client: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}

	if _, state := client.LookupCachedTool("echo"); state != mcp.ToolLookupUnlisted {
		t.Fatalf("client.LookupCachedTool after Close = %v, want ToolLookupUnlisted", state)
	}
	if _, state := reg.mcpIndex.lookupState("srv", "echo"); state != mcp.ToolLookupUnlisted {
		t.Fatalf("reg.mcpIndex after client.Close = %v, want ToolLookupUnlisted", state)
	}

	// Subsequent mcp_call_tool with bad args must NOT validate against stale schema;
	// it must refuse as unlisted and direct the model to mcp_list_tools.
	res := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "echo",
		"arguments":   map[string]any{}, // would fail stale schema requiring "msg"
	})
	if !res.IsError {
		t.Fatalf("expected unlisted refusal after close, got success: %s", res.Text)
	}
	if !strings.Contains(res.Text, "no fresh tool listing") || !strings.Contains(res.Text, "mcp_list_tools") {
		t.Fatalf("expected unlisted refusal after close (not stale schema error), got: %s", res.Text)
	}
}

func TestMCPCacheInvalidationOnListChangedClearsRegistryIndexAndPreventsStaleValidation(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "spawned")
	callLog := filepath.Join(t.TempDir(), "calls.log")

	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "srv",
		Command: buildMCPAdmissionStub(t),
		Args:    []string{marker, callLog},
	}); err != nil {
		t.Fatal(err)
	}

	reg := &Registry{
		deps: Deps{
			Root: root,
			Gate: newAdmissionGate(t, root, flags.PostureYolo),
			MCP:  mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	if listRes := runMCPTool(t, pipe, "mcp_list_tools", map[string]any{"server_name": "srv"}); listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}

	// Trigger notifications/tools/list_changed from the server.
	res := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "emit_list_changed",
		"arguments":   map[string]any{},
	})
	if res.IsError {
		t.Fatalf("emit_list_changed failed: %s", res.Text)
	}

	// Both Client.cachedTools and Registry.mcpIndex must be cleared immediately.
	if _, state := mgr.LookupCachedTool("srv", "echo"); state != mcp.ToolLookupUnlisted {
		t.Fatalf("mgr.LookupCachedTool after list_changed = %v, want ToolLookupUnlisted", state)
	}
	if _, state := reg.mcpIndex.lookupState("srv", "echo"); state != mcp.ToolLookupUnlisted {
		t.Fatalf("reg.mcpIndex after list_changed = %v, want ToolLookupUnlisted", state)
	}

	// Calling the old tool with invalid args must refuse as unlisted, NOT validate against stale schema.
	staleRes := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "echo",
		"arguments":   map[string]any{},
	})
	if !staleRes.IsError || !strings.Contains(staleRes.Text, "no fresh tool listing") {
		t.Fatalf("expected unlisted refusal after list_changed, got: %+v", staleRes)
	}

	// Re-listing via mcp_list_tools refreshes the listing: old "echo" is now unknown, new "echo_v2" works.
	if listRes := runMCPTool(t, pipe, "mcp_list_tools", map[string]any{"server_name": "srv"}); listRes.IsError {
		t.Fatalf("second mcp_list_tools failed: %s", listRes.Text)
	}
	oldRes := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "echo",
		"arguments":   map[string]any{"msg": "hi"},
	})
	if !oldRes.IsError || !strings.Contains(oldRes.Text, "unknown MCP tool srv/echo") {
		t.Fatalf("expected unknown tool refusal for removed tool after refresh, got: %+v", oldRes)
	}
	newRes := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "echo_v2",
		"arguments":   map[string]any{"text": "ok"},
	})
	if newRes.IsError || !strings.Contains(newRes.Text, "ran:echo_v2") {
		t.Fatalf("expected echo_v2 to succeed after refresh, got: %+v", newRes)
	}
}

func TestMCPStaticPluginManifestPreservesAdmissionAndRejectsUnknownTools(t *testing.T) {
	root := t.TempDir()
	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterPlugin(&mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "static-demo",
		Version:       "1.0.0",
		Runtime:       mcp.PluginRuntime{Command: "echo"},
		Tools: []mcp.Tool{
			{
				Name:        "search",
				Description: "search docs",
				InputSchema: []byte(`{"type":"object","required":["q"],"properties":{"q":{"type":"string"}}}`),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	approver := &recordingApprover{}
	reg := &Registry{
		deps: Deps{
			Root:     root,
			Gate:     newAdmissionGate(t, root, ""),
			Approver: approver,
			MCP:      mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	// Known static tool with bad args fails schema validation locally without mcp_list_tools.
	badArgs := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "static-demo",
		"tool_name":   "search",
		"arguments":   map[string]any{},
	})
	if !badArgs.IsError || !strings.Contains(badArgs.Text, `missing required field "q"`) {
		t.Fatalf("expected static manifest schema validation error, got: %+v", badArgs)
	}

	// Unknown tool on static plugin server fails locally before policy gating.
	unknown := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "static-demo",
		"tool_name":   "nonexistent",
		"arguments":   map[string]any{},
	})
	if !unknown.IsError || unknown.Blocked || !strings.Contains(unknown.Text, "unknown MCP tool static-demo/nonexistent") {
		t.Fatalf("expected local unknown tool error on static plugin, got: %+v", unknown)
	}
	if len(approver.asked) != 0 {
		t.Fatalf("approver was called %d times for static plugin refusals; want 0", len(approver.asked))
	}
}

func TestMCPCallToolUncompilableSchemaEmitsRecordedDiagnosticWarning(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "spawned")
	callLog := filepath.Join(t.TempDir(), "calls.log")

	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "srv",
		Command: buildMCPAdmissionStub(t),
		Args:    []string{marker, callLog},
	}); err != nil {
		t.Fatal(err)
	}

	reg := &Registry{
		deps: Deps{
			Root: root,
			Gate: newAdmissionGate(t, root, flags.PostureYolo),
			MCP:  mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}

	if listRes := runMCPTool(t, pipe, "mcp_list_tools", map[string]any{"server_name": "srv"}); listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}

	res := runMCPTool(t, pipe, "mcp_call_tool", map[string]any{
		"server_name": "srv",
		"tool_name":   "broken_schema",
		"arguments":   map[string]any{"x": "anything"},
	})
	if res.IsError {
		t.Fatalf("uncompilable schema should degrade safely and run tool, got error: %s", res.Text)
	}
	if !strings.Contains(res.Text, "ran:broken_schema") {
		t.Errorf("missing tool output in result: %s", res.Text)
	}
	if !strings.Contains(res.Text, "warning: inputSchema for MCP tool srv/broken_schema could not be compiled") {
		t.Errorf("result missing visible diagnostic warning for uncompilable schema: %s", res.Text)
	}

	diags := mgr.Diagnostics("srv")
	found := false
	for _, d := range diags {
		if strings.Contains(d, "srv/broken_schema") && strings.Contains(d, "could not be compiled") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected recorded diagnostic warning in mgr.Diagnostics(\"srv\"), got: %v", diags)
	}
}

// A closed Registry takes its listener off the manager: the manager neither
// keeps it alive nor calls it, so a server going away afterwards leaves the
// closed registry's index alone.
func TestRegistryCloseReleasesTheMCPInvalidationHook(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "spawned")
	callLog := filepath.Join(t.TempDir(), "calls.log")

	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "srv",
		Command: buildMCPAdmissionStub(t),
		Args:    []string{marker, callLog},
	}); err != nil {
		t.Fatal(err)
	}
	reg := &Registry{
		deps: Deps{
			Root: root,
			Gate: newAdmissionGate(t, root, flags.PostureYolo),
			MCP:  mgr,
		},
		session: &Session{},
	}
	pipe := tools.NewRegistry(bus.New())
	if err := reg.Register(pipe); err != nil {
		t.Fatal(err)
	}
	if listRes := runMCPTool(t, pipe, "mcp_list_tools", map[string]any{"server_name": "srv"}); listRes.IsError {
		t.Fatalf("mcp_list_tools failed: %s", listRes.Text)
	}
	if _, state := reg.mcpIndex.lookupState("srv", "echo"); state != mcp.ToolLookupFound {
		t.Fatalf("setup: srv/echo not indexed after listing (state=%v)", state)
	}

	reg.Close()
	client, err := mgr.Client(context.Background(), "srv")
	if err != nil {
		t.Fatalf("mgr.Client: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	if _, state := reg.mcpIndex.lookupState("srv", "echo"); state != mcp.ToolLookupFound {
		t.Fatalf("the manager still called a closed registry's listener: index state=%v", state)
	}

	// A call after Close does not subscribe the registry again.
	reg.ensureMCPInvalidationHook(mgr)
	reg.mcpHookMu.Lock()
	hooked := reg.mcpHooked
	reg.mcpHookMu.Unlock()
	if hooked != nil {
		t.Fatal("a closed registry subscribed to the manager again")
	}
}

// The model is told up front what mcp_call_tool now enforces, so the refusal
// is not the first it hears of it.
func TestMCPToolDescriptionsSayACallNeedsAFreshListing(t *testing.T) {
	reg := &Registry{session: &Session{}}
	desc := map[string]string{}
	for _, tool := range reg.mcpTools() {
		desc[tool.Schema.Name] = tool.Schema.Description
	}
	call := desc["mcp_call_tool"]
	for _, want := range []string{"fresh tool listing", "mcp_list_tools", "refused before any approval prompt"} {
		if !strings.Contains(call, want) {
			t.Errorf("mcp_call_tool description does not say %q: %q", want, call)
		}
	}
	if list := desc["mcp_list_tools"]; !strings.Contains(list, "mcp_call_tool") {
		t.Errorf("mcp_list_tools description does not say it admits mcp_call_tool: %q", list)
	}
}
