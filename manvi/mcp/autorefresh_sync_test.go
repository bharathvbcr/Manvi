package mcp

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
)

const invalidationStubSource = `package main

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
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"tools": []any{
						map[string]any{
							"name":        "alpha",
							"inputSchema": map[string]any{"type": "object", "required": []string{"x"}},
						},
					},
				},
			})
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			if name == "emit_list_changed" {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "notifications/tools/list_changed",
				})
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"content": []any{map[string]any{"type": "text", "text": "ok"}},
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
	invalidationStubOnce sync.Once
	invalidationStubPath string
	invalidationStubErr  error
)

func buildInvalidationStub(t *testing.T) string {
	t.Helper()
	invalidationStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mcp-invalidation-stub")
		if err != nil {
			invalidationStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(invalidationStubSource), 0o600); err != nil {
			invalidationStubErr = err
			return
		}
		bin := filepath.Join(dir, exeName("invalidation-stub"))
		if out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			invalidationStubErr = fmt.Errorf("building invalidation stub: %w\n%s", err, out)
			return
		}
		invalidationStubPath = bin
	})
	if invalidationStubErr != nil {
		t.Fatal(invalidationStubErr)
	}
	return invalidationStubPath
}

func TestValidateToolArgumentsDetailedSurfacesUncompilableWarning(t *testing.T) {
	badSchema := json.RawMessage(`{"type":"object","properties":{"x":{"$ref":"https://example.com/x.json"}}}`)

	// First call compiles and caches compileErr; warning must be non-empty and err nil.
	warn1, err1 := ValidateToolArgumentsDetailed("thirdparty", "quirky", badSchema, map[string]any{"x": "ok"})
	if err1 != nil {
		t.Fatalf("expected nil error for uncompilable schema, got: %v", err1)
	}
	if warn1 == "" {
		t.Fatal("expected non-empty diagnostic warning for uncompilable schema")
	}
	if !strings.Contains(warn1, "thirdparty/quirky") || !strings.Contains(warn1, "inputSchema could not be compiled") {
		t.Errorf("unexpected warning text: %q", warn1)
	}

	// Second call hits the schema cache and must still return the recorded compile warning.
	warn2, err2 := ValidateToolArgumentsDetailed("thirdparty", "quirky", badSchema, map[string]any{"x": "ok"})
	if err2 != nil {
		t.Fatalf("expected nil error on cached uncompilable schema, got: %v", err2)
	}
	if warn2 != warn1 {
		t.Errorf("cached warning mismatch: got %q, want %q", warn2, warn1)
	}

	// Valid schema produces no warning.
	validSchema := json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}`)
	warn3, err3 := ValidateToolArgumentsDetailed("thirdparty", "good", validSchema, map[string]any{"x": "ok"})
	if err3 != nil || warn3 != "" {
		t.Fatalf("valid schema returned warning=%q err=%v, want empty/nil", warn3, err3)
	}
}

func TestManagerOnToolsInvalidatedFiresOnListChangedAndClose(t *testing.T) {
	mgr := NewManager(t.TempDir())
	t.Cleanup(mgr.CloseAll)

	if err := mgr.RegisterServer(ServerConfig{
		Name:    "srv",
		Command: buildInvalidationStub(t),
	}); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}

	invalidated := make(chan string, 8)
	unsub := mgr.OnToolsInvalidated(func(serverName string) {
		invalidated <- serverName
	})
	defer unsub()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Cold cache: listed=false.
	if _, found, listed := mgr.LookupCachedTool("srv", "alpha"); found || listed {
		t.Fatalf("cold LookupCachedTool = (found=%v, listed=%v), want (false, false)", found, listed)
	}

	// List tools: alpha is found, missing is not found, both have listed=true.
	if _, err := mgr.ListTools(ctx, "srv"); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if _, found, listed := mgr.LookupCachedTool("srv", "alpha"); !found || !listed {
		t.Fatalf("warm LookupCachedTool(alpha) = (found=%v, listed=%v), want (true, true)", found, listed)
	}
	if _, found, listed := mgr.LookupCachedTool("srv", "missing"); found || !listed {
		t.Fatalf("warm LookupCachedTool(missing) = (found=%v, listed=%v), want (false, true)", found, listed)
	}

	// Trigger notifications/tools/list_changed from server.
	if _, err := mgr.CallTool(ctx, "srv", "emit_list_changed", map[string]any{}); err != nil {
		t.Fatalf("CallTool(emit_list_changed): %v", err)
	}
	select {
	case got := <-invalidated:
		if got != "srv" {
			t.Fatalf("invalidated server = %q, want srv", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnToolsInvalidated on notifications/tools/list_changed")
	}
	if _, found, listed := mgr.LookupCachedTool("srv", "alpha"); found || listed {
		t.Fatalf("after list_changed LookupCachedTool = (found=%v, listed=%v), want (false, false)", found, listed)
	}

	// Re-populate cache, then close client directly and verify invalidation fires.
	if _, err := mgr.ListTools(ctx, "srv"); err != nil {
		t.Fatalf("second ListTools: %v", err)
	}
	if _, found, listed := mgr.LookupCachedTool("srv", "alpha"); !found || !listed {
		t.Fatalf("re-populated LookupCachedTool = (found=%v, listed=%v), want (true, true)", found, listed)
	}
	client, err := mgr.Client(ctx, "srv")
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	select {
	case got := <-invalidated:
		if got != "srv" {
			t.Fatalf("invalidated server on Close = %q, want srv", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnToolsInvalidated on Client.Close")
	}
	if _, found, listed := mgr.LookupCachedTool("srv", "alpha"); found || listed {
		t.Fatalf("after Close LookupCachedTool = (found=%v, listed=%v), want (false, false)", found, listed)
	}
}

func TestManagerRecordDiagnosticWithoutLiveClient(t *testing.T) {
	mgr := NewManager(t.TempDir())
	t.Cleanup(mgr.CloseAll)

	mgr.RecordDiagnostic("static-srv", "schema validation bypassed for static-srv/quirky\x1b[31m")
	diags := mgr.Diagnostics("static-srv")
	if len(diags) != 1 {
		t.Fatalf("Diagnostics len = %d, want 1 (%v)", len(diags), diags)
	}
	if !strings.Contains(diags[0], "schema validation bypassed for static-srv/quirky") {
		t.Errorf("unexpected diagnostic: %q", diags[0])
	}
	if strings.Contains(diags[0], "\x1b") {
		t.Errorf("diagnostic leaked raw ANSI escape: %q", diags[0])
	}
}
