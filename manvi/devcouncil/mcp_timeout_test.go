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
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const mcpStallStubSource = `package main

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
		if method == "initialize" {
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"protocolVersion": "2025-03-26"},
			})
			fmt.Fprintln(os.Stdout, string(payload))
		}
		// Stall on all non-initialize RPCs.
	}
}
`

var (
	mcpStallStubOnce sync.Once
	mcpStallStubPath string
	mcpStallStubErr  error
)

func buildMCPStallStub(t *testing.T) string {
	t.Helper()
	mcpStallStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "devcouncil-mcp-stall-stub")
		if err != nil {
			mcpStallStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(mcpStallStubSource), 0o600); err != nil {
			mcpStallStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("stall-stub"))
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			mcpStallStubErr = fmt.Errorf("building stall MCP stub: %w\n%s", err, out)
			return
		}
		mcpStallStubPath = bin
	})
	if mcpStallStubErr != nil {
		t.Fatal(mcpStallStubErr)
	}
	return mcpStallStubPath
}

func TestMCPToolsEnforceServerTimeoutUnderLongTurnDeadline(t *testing.T) {
	stub := buildMCPStallStub(t)

	cases := []struct {
		name      string
		tool      string
		args      map[string]any
		expectErr bool
	}{
		{
			name:      "mcp_call_tool",
			tool:      "mcp_call_tool",
			args:      map[string]any{"server_name": "stalled", "tool_name": "ping", "arguments": map[string]any{}},
			expectErr: true,
		},
		{
			name:      "mcp_list_tools_named",
			tool:      "mcp_list_tools",
			args:      map[string]any{"server_name": "stalled"},
			expectErr: true,
		},
		{
			name:      "mcp_list_tools_survey",
			tool:      "mcp_list_tools",
			args:      map[string]any{},
			expectErr: false, // Survey reports per-server errors inside the JSON payload.
		},
		{
			name:      "mcp_list_resources",
			tool:      "mcp_list_resources",
			args:      map[string]any{"server_name": "stalled"},
			expectErr: true,
		},
		{
			name:      "mcp_read_resource",
			tool:      "mcp_read_resource",
			args:      map[string]any{"server_name": "stalled", "uri": "file:///a.txt"},
			expectErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixtureFull(t, map[string]string{flags.HarnessPosture: flags.PostureYolo}, &recordingRunner{})
			mgr := mcp.NewManager(f.root)
			if err := mgr.RegisterServer(mcp.ServerConfig{
				Name:    "stalled",
				Command: stub,
				Timeout: 150 * time.Millisecond,
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(mgr.CloseAll)
			f.reg.deps.MCP = mgr
			if tc.tool == "mcp_call_tool" {
				f.reg.mcpIndex.recordServer("stalled", []mcp.Tool{{Name: "ping"}})
			}

			raw, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatal(err)
			}

			turnCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()

			start := time.Now()
			res := f.pipe.Run(turnCtx, tools.Call{
				ID:        "c1",
				Name:      tc.tool,
				Arguments: raw,
			})
			elapsed := time.Since(start)

			if turnCtx.Err() != nil {
				t.Fatalf("parent 30m turn context expired unexpectedly: %v", turnCtx.Err())
			}
			if elapsed > 3*time.Second {
				t.Errorf("%s took %s, expected server timeout near 150ms", tc.name, elapsed)
			}
			if tc.expectErr && !res.IsError {
				t.Fatalf("%s unexpectedly succeeded against stalled server: %s", tc.name, res.Text)
			}
			if !strings.Contains(res.Text, "timed out after 150ms") {
				t.Errorf("%s result %q does not report server timeout duration 150ms", tc.name, res.Text)
			}
		})
	}
}
