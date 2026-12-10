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
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/mcp/broker"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const brokerE2EStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

func main() {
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
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			mu.Lock()
			v := version
			mu.Unlock()
			list := []any{
				map[string]any{
					"name":        "lookup_doc",
					"description": fmt.Sprintf("Search docs v%d", v),
					"inputSchema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"topic": map[string]any{"type": "string", "description": "topic to search"},
						},
						"required": []string{"topic"},
					},
				},
				map[string]any{
					"name":        "emit_change",
					"description": "Emit tools/list_changed",
					"inputSchema": map[string]any{"type": "object"},
				},
			}
			if v >= 2 {
				list = append(list, map[string]any{
					"name":        "v2_tool",
					"description": "Live-added tool",
					"inputSchema": map[string]any{"type": "object"},
				})
			}
			result = map[string]any{"tools": list}
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]any)
			if name == "emit_change" {
				mu.Lock()
				version = 2
				mu.Unlock()
				send(map[string]any{"jsonrpc": "2.0", "method": "notifications/tools/list_changed"})
				result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "emitted"}}}
			} else {
				topic, _ := args["topic"].(string)
				// Include a bidi override and a watched secret to prove hygiene + scrubbing run.
				result = map[string]any{"content": []any{map[string]any{
					"type": "text",
					"text": "doc:" + topic + " \u202eBIDI\u202c SECRET_TOKEN_1234567890",
				}}}
			}
		case "resources/read":
			params, _ := q["params"].(map[string]any)
			uri, _ := params["uri"].(string)
			result = map[string]any{"contents": []any{
				map[string]any{"uri": uri, "mimeType": "text/plain", "text": "resource:" + uri},
			}}
		default:
			result = map[string]any{}
		}
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
}
`

var (
	brokerE2EStubOnce sync.Once
	brokerE2EStubBin  string
	brokerE2EStubErr  error
)

func buildBrokerE2EStub(t *testing.T) string {
	t.Helper()
	brokerE2EStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-broker-e2e")
		if err != nil {
			brokerE2EStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(brokerE2EStubSource), 0o600); err != nil {
			brokerE2EStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("broker-e2e-stub"))
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			brokerE2EStubErr = fmt.Errorf("building e2e stub: %w\n%s", err, out)
			return
		}
		brokerE2EStubBin = bin
	})
	if brokerE2EStubErr != nil {
		t.Fatal(brokerE2EStubErr)
	}
	return brokerE2EStubBin
}

func TestBrokerCatalogSyncSearchActivateCapabilityGateAndRevocation(t *testing.T) {
	stub := buildBrokerE2EStub(t)
	f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
	f.pipe.EnableDynamic()
	f.pipe.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "SECRET_TOKEN_1234567890", "[REDACTED]")
	})

	trustDir := t.TempDir()
	trustFile := filepath.Join(trustDir, "mcp-trust.json")
	t.Setenv(mcp.TrustFileEnv, trustFile)
	t.Setenv(mcp.TrustListEnv, "")

	cfg := mcp.ServerConfig{Name: "docs", Command: stub}
	cfgBytes, _ := json.Marshal(mcp.ConfigFile{
		MCPServers: map[string]mcp.ServerConfig{"docs": cfg},
	})
	if err := os.WriteFile(filepath.Join(f.root, ".mcp.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	trustBytes, _ := json.Marshal(mcp.TrustFile{
		Authorized: []mcp.TrustEntry{{Fingerprint: mcp.Fingerprint(cfg), Name: "docs"}},
	})
	if err := os.WriteFile(trustFile, trustBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	sock := filepath.Join(t.TempDir(), "mcp-broker.sock")
	srv, err := broker.NewServer(broker.Options{
		SocketPath:        sock,
		TrustPollInterval: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(context.Background()) }()
	t.Cleanup(func() { _ = srv.Close() })

	client, err := broker.Dial(t.Context(), broker.DialOptions{
		SocketPath:    sock,
		WorkspaceRoot: f.root,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	f.reg.deps.MCPBroker = client
	if err := client.Subscribe(t.Context(), f.reg.ApplyBrokerCatalog); err != nil {
		t.Fatal(err)
	}

	// 1. devcouncil_search_tools finds the broker-synced MCP tool directly!
	searchRes := f.call("devcouncil_search_tools", map[string]any{"query": "lookup_doc"})
	if searchRes.IsError || !strings.Contains(searchRes.Text, "mcp__docs__lookup_doc") {
		t.Fatalf("devcouncil_search_tools did not find broker-synced MCP tool: %+v", searchRes)
	}

	// 2. devcouncil_activate_tools activates it with full native InputSchema!
	actRes := f.call("devcouncil_activate_tools", map[string]any{"tools": []string{"mcp__docs__lookup_doc", "mcp__docs__emit_change", "mcp_read_resource"}})
	if actRes.IsError {
		t.Fatalf("devcouncil_activate_tools failed: %+v", actRes)
	}
	foundSchema := false
	for _, s := range f.pipe.ActiveSchemas() {
		if s.Name == "mcp__docs__lookup_doc" {
			foundSchema = true
			if !strings.Contains(string(s.InputSchema), `"topic"`) {
				t.Errorf("activated MCP tool schema missing full InputSchema properties: %s", string(s.InputSchema))
			}
		}
	}
	if !foundSchema {
		t.Fatal("mcp__docs__lookup_doc not present in ActiveSchemas after activation")
	}

	// 3. Invoking mcp__docs__lookup_doc runs through hygiene.EscapeResult & scrubber!
	callRes := f.pipe.Run(t.Context(), tools.Call{
		ID:        "c1",
		Name:      "mcp__docs__lookup_doc",
		Arguments: json.RawMessage(`{"topic":"rfc3986"}`),
	})
	if callRes.IsError {
		t.Fatalf("mcp__docs__lookup_doc failed: %+v", callRes)
	}
	if !strings.Contains(callRes.Text, "doc:rfc3986") {
		t.Errorf("unexpected result: %q", callRes.Text)
	}
	if strings.Contains(callRes.Text, "SECRET_TOKEN_1234567890") || !strings.Contains(callRes.Text, "[REDACTED]") {
		t.Errorf("credential scrubber did not run on broker response: %q", callRes.Text)
	}
	if strings.ContainsRune(callRes.Text, '\u202e') {
		t.Errorf("hygiene.EscapeResult did not escape bidi override on broker response: %q", callRes.Text)
	}

	// 4. Full RFC 3986 URI with ?, &, # works natively on mcp_read_resource!
	uri := "https://docs.example.com/guide?section=broker&format=md#limits"
	readRes := f.call("mcp_read_resource", map[string]any{
		"server_name": "docs",
		"uri":         uri,
	})
	if readRes.IsError {
		t.Fatalf("RFC 3986 URI with ?, &, # failed on mcp_read_resource: %+v", readRes)
	}
	var readPayload struct {
		URI      string                `json:"uri"`
		Contents []mcp.ResourceContent `json:"contents"`
	}
	firstLine := strings.SplitN(readRes.Text, "\n", 2)[0]
	if err := json.Unmarshal([]byte(firstLine), &readPayload); err != nil {
		t.Fatalf("decoding mcp_read_resource JSON: %v (%s)", err, readRes.Text)
	}
	if readPayload.URI != uri || len(readPayload.Contents) == 0 || readPayload.Contents[0].Text != "resource:"+uri {
		t.Fatalf("unexpected mcp_read_resource payload: %+v", readPayload)
	}

	// 5. Live tools/list_changed adds mcp__docs__v2_tool into tools.Registry!
	_ = f.pipe.Run(t.Context(), tools.Call{
		ID:        "c2",
		Name:      "mcp__docs__emit_change",
		Arguments: json.RawMessage(`{}`),
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(f.call("devcouncil_search_tools", map[string]any{"query": "v2_tool"}).Text, "mcp__docs__v2_tool") {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !strings.Contains(f.call("devcouncil_search_tools", map[string]any{"query": "v2_tool"}).Text, "mcp__docs__v2_tool") {
		t.Fatal("live tools/list_changed did not sync mcp__docs__v2_tool into tools.Registry")
	}

	// 6. Revoking fingerprint in mcp-trust.json immediately removes tools from tools.Registry!
	emptyTrust, _ := json.Marshal(mcp.TrustFile{Authorized: nil})
	if err := os.WriteFile(trustFile, emptyTrust, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !strings.Contains(f.call("devcouncil_search_tools", map[string]any{"query": "lookup_doc"}).Text, "mcp__docs__lookup_doc") {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if strings.Contains(f.call("devcouncil_search_tools", map[string]any{"query": "lookup_doc"}).Text, "mcp__docs__lookup_doc") {
		t.Fatal("revoked server tools were not removed from tools.Registry")
	}
}
