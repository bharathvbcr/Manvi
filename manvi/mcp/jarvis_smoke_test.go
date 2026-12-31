//go:build unix

package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestJarvisMCPRuntimeSmoke verifies live end-to-end MCP discovery, fail-closed
// SHA-256 fingerprint authorization, initialize handshake, tools/list, a live
// jarvis.catalog.list call, and OpHumanOnly refusal against a Jarvis checkout.
//
// Gated on MANVI_SMOKE_JARVIS_ROOT so normal `go test ./...` stays self-contained;
// scripts/check-consumers.sh builds `jarvis` into PATH and runs this test live.
func TestJarvisMCPRuntimeSmoke(t *testing.T) {
	jarvisRoot := strings.TrimSpace(os.Getenv("MANVI_SMOKE_JARVIS_ROOT"))
	if jarvisRoot == "" {
		t.Skip("MANVI_SMOKE_JARVIS_ROOT not set")
	}
	// From inside the checkout, as manvi is run.
	t.Chdir(jarvisRoot)
	jarvisRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	// Isolate trust store and runtime socket directory outside jarvisRoot.
	trustDir := t.TempDir()
	trustPath := filepath.Join(trustDir, "mcp-trust.json")
	t.Setenv(TrustFileEnv, trustPath)
	t.Setenv(TrustListEnv, "")

	runtimeDir, err := os.MkdirTemp("/tmp", "mvs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Cleanly stop any Jarvis Unix-socket daemon spawned under runtimeDir.
		stopDaemonsInDir(runtimeDir)
		_ = os.RemoveAll(runtimeDir)
	})
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	mgr := NewManager(jarvisRoot)
	t.Cleanup(func() { mgr.CloseAll() })

	if err := mgr.AutoDiscover(ctx); err != nil {
		t.Fatalf("AutoDiscover(%s): %v", jarvisRoot, err)
	}
	if skipped := mgr.Skipped(); len(skipped) != 0 {
		t.Fatalf("AutoDiscover skipped manifests: %+v", skipped)
	}

	names := mgr.ServerNames()
	found := false
	for _, n := range names {
		if n == "jarvis" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("AutoDiscover did not register \"jarvis\"; got %v", names)
	}

	// 1. Fail-closed before operator authorizes the exact SHA-256 fingerprint.
	if _, err := mgr.ListTools(ctx, "jarvis"); err == nil {
		t.Fatal("ListTools succeeded before SHA-256 fingerprint authorization; expected fail-closed refusal")
	}

	// 2. Authorize the exact SHA-256 fingerprint of the discovered server.
	mgr.mu.RLock()
	cfg := mgr.configs["jarvis"]
	mgr.mu.RUnlock()
	fp := Fingerprint(cfg)
	t.Setenv(TrustListEnv, fp)

	// 3. Handshake + tools/list.
	tools, err := mgr.ListTools(ctx, "jarvis")
	if err != nil {
		t.Fatalf("ListTools after trust authorization: %v", err)
	}
	toolSet := map[string]bool{}
	for _, tool := range tools {
		toolSet[tool.Name] = true
	}
	if !toolSet["jarvis.catalog.list"] || !toolSet["jarvis.run.get"] {
		t.Fatalf("tools/list missing expected Jarvis tools; got %d tools", len(tools))
	}
	if toolSet["jarvis.inputs.get"] {
		t.Fatal("tools/list must never expose jarvis.inputs.get")
	}

	// 4. Live jarvis.catalog.list call through jarvis mcp -> jarvis serve --listen.
	res, err := mgr.CallTool(ctx, "jarvis", "jarvis.catalog.list", map[string]any{})
	if err != nil {
		t.Fatalf("CallTool(jarvis.catalog.list): %v", err)
	}
	if res.IsError {
		t.Fatalf("jarvis.catalog.list returned tool error: %+v", res)
	}
	if len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "entries") {
		t.Fatalf("unexpected jarvis.catalog.list response: %+v", res)
	}

	// 5. Verify OpHumanOnly stays fail-closed over MCP.
	refused, err := mgr.CallTool(ctx, "jarvis", "jarvis.catalog.promote", map[string]any{"id": "x", "revision": "1"})
	if err != nil {
		t.Fatalf("CallTool(jarvis.catalog.promote) transport error: %v", err)
	}
	if !refused.IsError || len(refused.Content) == 0 || !strings.Contains(refused.Content[0].Text, "E_AGENT_REFUSED") {
		t.Fatalf("expected E_AGENT_REFUSED for jarvis.catalog.promote, got %+v", refused)
	}

	secretRefused, err := mgr.CallTool(ctx, "jarvis", "jarvis.inputs.get", map[string]any{"application": "vani", "key": "email"})
	if err != nil {
		t.Fatalf("CallTool(jarvis.inputs.get) transport error: %v", err)
	}
	if !secretRefused.IsError || len(secretRefused.Content) == 0 || !strings.Contains(secretRefused.Content[0].Text, "E_AGENT_REFUSED") {
		t.Fatalf("expected E_AGENT_REFUSED for jarvis.inputs.get, got %+v", secretRefused)
	}
}

func stopDaemonsInDir(runtimeDir string) {
	entries, err := os.ReadDir(filepath.Join(runtimeDir, "jarvis"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".sock") {
			continue
		}
		sock := filepath.Join(runtimeDir, "jarvis", entry.Name())
		conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(context.Background(), "unix", sock)
		if err != nil {
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = conn.Write([]byte(`{"id":"s","op":"serve.status","params":{}}` + "\n"))
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		_ = conn.Close()
		if err != nil {
			continue
		}
		var resp struct {
			OK     bool `json:"ok"`
			Result struct {
				ProcessID int `json:"process_id"`
			} `json:"result"`
		}
		if json.Unmarshal(line, &resp) == nil && resp.OK && resp.Result.ProcessID > 0 {
			_ = syscall.Kill(resp.Result.ProcessID, syscall.SIGTERM)
		}
	}
}
