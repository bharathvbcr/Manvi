package broker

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

	"github.com/bharathvbcr/Manvi/manvi/mcp"
)

// Stub MCP server that:
// - appends one line to Args[1] (spawn counter file) on every process start
// - supports initialize, tools/list, tools/call (including a "trigger_change"
//   tool that updates its tool list and emits notifications/tools/list_changed,
//   and a "huge_reply" tool that emits > 300 KiB of text), resources/list,
//   and resources/read (echoing the URI including ?, &, #).
const brokerStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] != "" {
		f, err := os.OpenFile(os.Args[1], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, os.Getpid())
			_ = f.Close()
		}
	}
	var (
		mu      sync.Mutex
		version = 1
		writeMu sync.Mutex
	)
	send := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		fmt.Fprintln(os.Stdout, string(b))
		writeMu.Unlock()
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
		var result map[string]any
		switch method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
			}
		case "tools/list":
			mu.Lock()
			v := version
			mu.Unlock()
			tools := []any{
				map[string]any{
					"name":        "echo_tool",
					"description": fmt.Sprintf("Echo v%d", v),
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"msg": map[string]any{"type": "string"},
						},
						"required": []string{"msg"},
					},
				},
				map[string]any{
					"name":        "trigger_change",
					"description": "Triggers tools/list_changed",
					"inputSchema": map[string]any{"type": "object"},
				},
				map[string]any{
					"name":        "huge_reply",
					"description": "Returns >300 KiB text",
					"inputSchema": map[string]any{"type": "object"},
				},
			}
			if v >= 2 {
				tools = append(tools, map[string]any{
					"name":        "new_dynamic_tool",
					"description": "Added after list_changed",
					"inputSchema": map[string]any{"type": "object"},
				})
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]any)
			switch name {
			case "trigger_change":
				mu.Lock()
				version = 2
				mu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "changed"}}}
			case "huge_reply":
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Repeat("A", 350*1024)}}}
			default:
				msg, _ := args["msg"].(string)
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echo:" + msg}}}
			}
		case "resources/list":
			result = map[string]any{"resources": []any{
				map[string]any{"uri": "https://docs.example.com/api?v=2&fmt=md#top", "name": "api"},
			}}
		case "resources/read":
			params, _ := q["params"].(map[string]any)
			uri, _ := params["uri"].(string)
			result = map[string]any{"contents": []any{
				map[string]any{"uri": uri, "mimeType": "text/plain", "text": "read:" + uri},
			}}
		default:
			result = map[string]any{}
		}
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
}
`

var (
	stubBuildOnce sync.Once
	stubBinPath   string
	stubBuildErr  error
)

func buildBrokerStub(t *testing.T) string {
	t.Helper()
	stubBuildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "manvi-broker-stub")
		if err != nil {
			stubBuildErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(brokerStubSource), 0o600); err != nil {
			stubBuildErr = err
			return
		}
		bin := filepath.Join(dir, "stub")
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			stubBuildErr = fmt.Errorf("building stub: %w\n%s", err, out)
			return
		}
		stubBinPath = bin
	})
	if stubBuildErr != nil {
		t.Fatal(stubBuildErr)
	}
	return stubBinPath
}

func startTestBroker(t *testing.T, idle time.Duration) *Server {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "broker.sock")
	srv, err := NewServer(Options{
		SocketPath:        sock,
		IdleTimeout:       idle,
		TrustPollInterval: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func TestBrokerWarmReuseWorkspaceIsolationLiveUpdatesAndCap(t *testing.T) {
	srv := startTestBroker(t, 0)
	stub := buildBrokerStub(t)

	wsA := t.TempDir()
	wsB := t.TempDir()
	spawnFileA := filepath.Join(t.TempDir(), "spawnsA.log")
	spawnFileB := filepath.Join(t.TempDir(), "spawnsB.log")

	mgrA := mcp.NewManager(wsA)
	if err := mgrA.RegisterServer(mcp.ServerConfig{Name: "alpha", Command: stub, Args: []string{spawnFileA}}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterWorkspaceManager(wsA, mgrA); err != nil {
		t.Fatal(err)
	}

	mgrB := mcp.NewManager(wsB)
	if err := mgrB.RegisterServer(mcp.ServerConfig{Name: "beta", Command: stub, Args: []string{spawnFileB}}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterWorkspaceManager(wsB, mgrB); err != nil {
		t.Fatal(err)
	}

	// Session 1 connects to Workspace A and subscribes.
	c1, err := Dial(t.Context(), DialOptions{SocketPath: srv.SocketPath(), WorkspaceRoot: wsA})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c1.Close() }()

	updates := make(chan CatalogSnapshot, 8)
	if err := c1.Subscribe(t.Context(), func(snap CatalogSnapshot) {
		updates <- snap
	}); err != nil {
		t.Fatal(err)
	}
	initial := <-updates
	if len(initial.Servers) != 1 || initial.Servers[0].Server != "alpha" {
		t.Fatalf("unexpected initial catalog for wsA: %+v", initial)
	}

	// Session 2 connects to Workspace A and invokes echo_tool: must reuse warm process!
	c2, err := Dial(t.Context(), DialOptions{SocketPath: srv.SocketPath(), WorkspaceRoot: wsA})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()

	callResp, err := c2.CallTool(t.Context(), "alpha", "echo_tool", map[string]any{"msg": "hi"})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if len(callResp.Result.Content) == 0 || callResp.Result.Content[0].Text != "echo:hi" {
		t.Fatalf("unexpected echo reply: %+v", callResp)
	}
	spawnData, err := os.ReadFile(spawnFileA)
	if err != nil {
		t.Fatal(err)
	}
	spawns := strings.Split(strings.TrimSpace(string(spawnData)), "\n")
	if len(spawns) != 1 {
		t.Fatalf("expected exactly 1 warm process spawn across 2 sessions, got %d (%v)", len(spawns), spawns)
	}

	// Workspace B session cannot access Workspace A's server "alpha".
	cB, err := Dial(t.Context(), DialOptions{SocketPath: srv.SocketPath(), WorkspaceRoot: wsB})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cB.Close() }()
	if _, err := cB.CallTool(t.Context(), "alpha", "echo_tool", map[string]any{"msg": "x"}); err == nil {
		t.Fatal("workspace B was able to invoke workspace A's server!")
	}

	// Trigger tools/list_changed on warm server "alpha"; c1 must receive live update!
	if _, err := c2.CallTool(t.Context(), "alpha", "trigger_change", nil); err != nil {
		t.Fatalf("trigger_change failed: %v", err)
	}
	select {
	case upd := <-updates:
		foundNew := false
		for _, srvEntry := range upd.Servers {
			for _, tool := range srvEntry.Tools {
				if tool.Name == "new_dynamic_tool" {
					foundNew = true
				}
			}
		}
		if !foundNew {
			t.Fatalf("live catalog update did not contain new_dynamic_tool: %+v", upd)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for live tools/list_changed update")
	}

	// Huge reply (> 300 KiB) must be capped strictly <= 256 KiB at the broker boundary.
	hugeResp, err := c2.CallTool(t.Context(), "alpha", "huge_reply", nil)
	if err != nil {
		t.Fatalf("huge_reply failed: %v", err)
	}
	raw, _ := json.Marshal(hugeResp)
	if len(raw) > MaxPayloadBytes {
		t.Fatalf("broker reply %d bytes exceeded %d-byte cap", len(raw), MaxPayloadBytes)
	}
	if !hugeResp.Truncated {
		t.Errorf("expected Truncated=true on capped reply")
	}
}

func TestBrokerTrustRevocationTerminatesServerAndNotifiesSubscribers(t *testing.T) {
	srv := startTestBroker(t, 0)
	stub := buildBrokerStub(t)

	ws := t.TempDir()
	trustDir := t.TempDir()
	trustFile := filepath.Join(trustDir, "mcp-trust.json")
	t.Setenv(mcp.TrustFileEnv, trustFile)
	t.Setenv(mcp.TrustListEnv, "")

	spawnFile := filepath.Join(t.TempDir(), "spawns.log")
	cfg := mcp.ServerConfig{
		Name:    "workspace-srv",
		Command: stub,
		Args:    []string{spawnFile},
	}
	// Write workspace .mcp.json so server has OriginWorkspace.
	mcpJSON := filepath.Join(ws, ".mcp.json")
	cfgBytes, _ := json.Marshal(mcp.ConfigFile{
		MCPServers: map[string]mcp.ServerConfig{"workspace-srv": cfg},
	})
	if err := os.WriteFile(mcpJSON, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Authorize fingerprint in mcp-trust.json.
	fp := mcp.Fingerprint(cfg)
	trustBytes, _ := json.Marshal(mcp.TrustFile{
		Authorized: []mcp.TrustEntry{{Fingerprint: fp, Name: "workspace-srv"}},
	})
	if err := os.WriteFile(trustFile, trustBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := Dial(t.Context(), DialOptions{SocketPath: srv.SocketPath(), WorkspaceRoot: ws})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	updates := make(chan CatalogSnapshot, 8)
	if err := c.Subscribe(t.Context(), func(snap CatalogSnapshot) {
		updates <- snap
	}); err != nil {
		t.Fatal(err)
	}
	initial := <-updates
	if len(initial.Servers) != 1 || initial.Servers[0].Server != "workspace-srv" {
		t.Fatalf("expected authorized workspace-srv in catalog, got %+v", initial)
	}

	// Revoke fingerprint in mcp-trust.json!
	emptyTrust, _ := json.Marshal(mcp.TrustFile{Authorized: nil})
	if err := os.WriteFile(trustFile, emptyTrust, 0o600); err != nil {
		t.Fatal(err)
	}

	// Subscriber must receive revocation update removing workspace-srv.
	select {
	case upd := <-updates:
		if len(upd.Servers) != 0 {
			t.Fatalf("revoked server still in catalog: %+v", upd)
		}
		if len(upd.Revoked) == 0 || upd.Revoked[0] != "workspace-srv" {
			t.Fatalf("expected Revoked=[workspace-srv], got %+v", upd.Revoked)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for trust revocation notification")
	}

	// Subsequent call must fail closed.
	if _, err := c.CallTool(t.Context(), "workspace-srv", "echo_tool", map[string]any{"msg": "hi"}); err == nil {
		t.Fatal("expected call to revoked server to fail closed")
	}
}

func TestBrokerIdleShutdown(t *testing.T) {
	srv := startTestBroker(t, 120*time.Millisecond)
	select {
	case <-srv.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("broker did not shut down cleanly when idle")
	}
	if _, err := os.Stat(srv.SocketPath()); !os.IsNotExist(err) {
		t.Errorf("socket file %s was not cleaned up on idle shutdown", srv.SocketPath())
	}
}
