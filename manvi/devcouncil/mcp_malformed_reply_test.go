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
)

const mcpMalformedStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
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
		switch method {
		case "initialize":
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-11-25"},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		case "tools/list":
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"tools": []any{
						map[string]any{"name": "missing_payload", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "null_result", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "null_error", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "both_result_and_error", "inputSchema": map[string]any{"type": "object"}},
						map[string]any{"name": "valid_empty", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			switch name {
			case "missing_payload":
				fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%v}\n", id)
			case "null_result":
				fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":null}\n", id)
			case "null_error":
				fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"error\":null}\n", id)
			case "both_result_and_error":
				fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"content\":[]},\"error\":{\"code\":-32603,\"message\":\"boom\"}}\n", id)
			case "valid_empty":
				fmt.Fprintf(os.Stdout, "{\"jsonrpc\":\"2.0\",\"id\":%v,\"result\":{\"content\":[]}}\n", id)
			}
		}
	}
}
`

var (
	mcpMalformedStubOnce sync.Once
	mcpMalformedStubPath string
	mcpMalformedStubErr  error
	mcpMalformedStubDir  string
)

func mcpMalformedStub(t *testing.T) string {
	t.Helper()
	mcpMalformedStubOnce.Do(func() {
		mcpMalformedStubDir, mcpMalformedStubErr = os.MkdirTemp("", "devcouncil-mcp-malformed-stub")
		if mcpMalformedStubErr != nil {
			return
		}
		src := filepath.Join(mcpMalformedStubDir, "main.go")
		if mcpMalformedStubErr = os.WriteFile(src, []byte(mcpMalformedStubSource), 0o600); mcpMalformedStubErr != nil {
			return
		}
		bin := filepath.Join(mcpMalformedStubDir, exeName("malformed-stub"))
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpMalformedStubErr = fmt.Errorf("building MCP malformed stub: %w\n%s", err, out)
			return
		}
		mcpMalformedStubPath = bin
	})
	if mcpMalformedStubErr != nil {
		t.Fatal(mcpMalformedStubErr)
	}
	return mcpMalformedStubPath
}

func TestMCPCallToolRejectsMalformedRepliesWithoutFabricatingSuccess(t *testing.T) {
	root := t.TempDir()
	regFlags := flags.New()
	if err := flags.DefineHarnessFlags(regFlags); err != nil {
		t.Fatal(err)
	}
	if err := regFlags.LoadConfig(map[string]string{flags.HarnessPosture: flags.PostureYolo}); err != nil {
		t.Fatal(err)
	}
	g, err := gate.New(regFlags, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)
	if err := mgr.RegisterServer(mcp.ServerConfig{
		Name:    "broken",
		Command: mcpMalformedStub(t),
	}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}

	reg := &Registry{
		deps: Deps{
			Root: root,
			Gate: g,
			MCP:  mgr,
		},
		session: &Session{},
	}

	callTool := func(t *testing.T, toolName string) tools.Result {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"server_name": "broken",
			"tool_name":   toolName,
			"arguments":   map[string]any{},
		})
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

	for _, toolName := range []string{"missing_payload", "null_result", "null_error", "both_result_and_error"} {
		t.Run(toolName, func(t *testing.T) {
			res := callTool(t, toolName)
			if !res.IsError {
				t.Fatalf("mcp_call_tool(%s) returned IsError=false with text %q; want IsError=true", toolName, res.Text)
			}
			if strings.Contains(res.Text, "completed successfully") {
				t.Fatalf("mcp_call_tool(%s) fabricated success text: %q", toolName, res.Text)
			}
		})
	}

	t.Run("valid_empty_content_still_succeeds", func(t *testing.T) {
		res := callTool(t, "valid_empty")
		if res.IsError {
			t.Fatalf("mcp_call_tool(valid_empty) returned unexpected error: %q", res.Text)
		}
		if !strings.Contains(res.Text, "completed successfully") {
			t.Fatalf("mcp_call_tool(valid_empty) text = %q, want completed successfully", res.Text)
		}
	})
}
