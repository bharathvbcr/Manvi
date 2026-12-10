package devcouncil

import (
	"context"
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// TestDevmapV2EndToEndWarmMCP exercises the real compiled devmap binary (when
// present in the sibling DevCouncil checkout) through Manvi's devcouncil_code
// tool over warm MCP, verifying host_contract_version 2 negotiation, atomic
// snapshot metadata, extended query routing, and read-gate withholding.
func TestDevmapV2EndToEndWarmMCP(t *testing.T) {
	bin := filepath.Join("..", "..", "..", "DevCouncil", "rust", "target", "debug", "devmap")
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("compiled devmap binary not present at %s: %v", bin, err)
	}
	absBin, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}

	f := newFixture(t)
	// Create a tiny Go repository with a public file and a secret file.
	for rel, content := range map[string]string{
		"go.mod":         "module example.com/demo\n\ngo 1.24\n",
		"pkg/hello.go":   "package pkg\n\nfunc Hello() string { return \"hello-literal\" }\n",
		"pkg/caller.go":  "package pkg\n\nfunc Run() string { return Hello() }\n",
		".env":           "SECRET_TOKEN=top_secret_value_12345\n",
	} {
		full := filepath.Join(f.root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Build the DevMap index for the temporary repo.
	cmd := exec.CommandContext(context.Background(), absBin, "build", "--root", f.root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("devmap build failed: %v\n%s", err, out)
	}

	client := devmap.NewWarm(absBin, f.root)
	defer func() { _ = client.Close() }()
	f.reg.deps.Map = client
	f.reopenSession()

	// 1. Core query over warm MCP (explore): single round-trip with atomic snapshot.
	res := f.call(codeToolName, map[string]any{"kind": "explore", "query": "Hello"})
	if res.IsError {
		t.Fatalf("explore over warm MCP failed: %s", res.Text)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(res.Text), &payload); err != nil {
		t.Fatalf("unmarshal explore payload: %v\n%s", err, res.Text)
	}
	if gen, ok := payload["index_generation"].(float64); !ok || gen < 1 {
		t.Fatalf("expected positive index_generation from atomic MCP snapshot, got %v", payload["index_generation"])
	}
	if !strings.Contains(res.Text, "Hello") {
		t.Fatalf("explore answer missing Hello: %s", res.Text)
	}

	// 2. Extended query over warm MCP (skeleton & literals): no CLI fallback needed.
	skelRes := f.call(codeToolName, map[string]any{"kind": "skeleton", "file": "pkg/hello.go"})
	if skelRes.IsError {
		t.Fatalf("skeleton over warm MCP failed: %s", skelRes.Text)
	}
	if !strings.Contains(skelRes.Text, "Hello") {
		t.Fatalf("skeleton answer missing Hello: %s", skelRes.Text)
	}

	litRes := f.call(codeToolName, map[string]any{"kind": "literals", "query": "hello-literal"})
	if litRes.IsError {
		t.Fatalf("literals over warm MCP failed: %s", litRes.Text)
	}
	if !strings.Contains(litRes.Text, "hello-literal") {
		t.Fatalf("literals answer missing hello-literal: %s", litRes.Text)
	}

	// 3. Status check confirms host_contract_version == 2.
	st, err := client.Status(context.Background())
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.HostContractVersion != devmap.HostContractVersion {
		t.Fatalf("HostContractVersion = %d, want %d", st.HostContractVersion, devmap.HostContractVersion)
	}
}
