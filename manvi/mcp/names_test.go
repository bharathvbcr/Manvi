package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateServerName(t *testing.T) {
	valid := []string{
		"demo",
		"my-server_1.0:v2",
		"A.B-C_D:9",
		strings.Repeat("a", maxToolNameLen),
	}
	for _, name := range valid {
		if err := ValidateServerName(name); err != nil {
			t.Errorf("ValidateServerName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []struct {
		name        string
		wantSubstr  string
		description string
	}{
		{"", "empty", "empty server name"},
		{strings.Repeat("a", maxToolNameLen+1), "limit", "over 256 bytes"},
		{"org/demo", "'/'", "slash in server name"},
		{"demo/sub", "'/'", "nested slash in server name"},
		{"demo; git status", "';'", "shell command separator"},
		{"demo && echo", "' '", "whitespace and shell operator"},
		{"demo|cat", "'|'", "pipe"},
		{"demo$(whoami)", "'$'", "command substitution"},
		{"demo`id`", "'`'", "backtick substitution"},
		{"demo\nother", "control characters", "newline control character"},
		{"demo\x00", "control characters", "NUL control character"},
		{"demo\x7f", "control characters", "DEL control character"},
		{"démo", "'é'", "non-ASCII character"},
	}
	for _, tc := range invalid {
		err := ValidateServerName(tc.name)
		if err == nil {
			t.Errorf("ValidateServerName(%q) [%s] succeeded, want error", tc.name, tc.description)
			continue
		}
		if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
			t.Errorf("ValidateServerName(%q) [%s] error = %q, want substring %q",
				tc.name, tc.description, err.Error(), tc.wantSubstr)
		}
	}
}

func TestValidateToolName(t *testing.T) {
	valid := []string{
		"run_shell",
		"user-profile/update",
		"org/repo/create_issue",
		"com.example.api/v1.0/list:all",
		"a/b/c/d",
		"tool.v1",
		strings.Repeat("a", maxToolNameLen),
	}
	for _, name := range valid {
		if err := ValidateToolName(name); err != nil {
			t.Errorf("ValidateToolName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []struct {
		name        string
		wantSubstr  string
		description string
	}{
		{"", "empty", "empty tool name"},
		{strings.Repeat("a", maxToolNameLen+1), "limit", "over 256 bytes"},
		{"/", "empty slash segment", "bare slash"},
		{"//", "empty slash segment", "double slash"},
		{"/update", "empty slash segment", "leading slash"},
		{"update/", "empty slash segment", "trailing slash"},
		{"user-profile//update", "empty slash segment", "consecutive slashes"},
		{"..", "path-traversal", "bare dotdot"},
		{"../escape", "path-traversal", "leading dotdot segment"},
		{"user-profile/../admin", "path-traversal", "middle dotdot segment"},
		{"user-profile/..", "path-traversal", "trailing dotdot segment"},
		{"run_shell && echo pwned", "' '", "shell && and spaces"},
		{"tool;id", "';'", "semicolon"},
		{"tool|cat", "'|'", "pipe"},
		{"tool$(whoami)", "'$'", "command substitution"},
		{"tool`id`", "'`'", "backtick"},
		{"tool'quote", "'\\''", "single quote"},
		{`tool"quote`, `'"'`, "double quote"},
		{"tool*glob", "'*'", "wildcard"},
		{"tool\nname", "control characters", "newline"},
		{"tool\rname", "control characters", "carriage return"},
		{"tool\x00name", "control characters", "NUL byte"},
		{"tool\x7fname", "control characters", "DEL byte"},
		{"tool\x1b[31m", "control characters", "ESC sequence"},
		{"café/list", "'é'", "non-ASCII character"},
	}
	for _, tc := range invalid {
		err := ValidateToolName(tc.name)
		if err == nil {
			t.Errorf("ValidateToolName(%q) [%s] succeeded, want error", tc.name, tc.description)
			continue
		}
		if tc.wantSubstr != "" && !strings.Contains(err.Error(), tc.wantSubstr) {
			t.Errorf("ValidateToolName(%q) [%s] error = %q, want substring %q",
				tc.name, tc.description, err.Error(), tc.wantSubstr)
		}
	}
}

func TestCheckToolListingUsesSharedToolNameValidator(t *testing.T) {
	c := &Client{cfg: ServerConfig{Name: "demo"}}

	validTools := []Tool{
		{Name: "user-profile/update"},
		{Name: "org/repo/create_issue"},
		{Name: "com.example/v1.2/get:item"},
	}
	if err := c.checkToolListing(validTools); err != nil {
		t.Fatalf("checkToolListing rejected valid namespaced tools: %v", err)
	}

	for _, bad := range []string{
		"",
		"/update",
		"update/",
		"user-profile//update",
		"..",
		"../escape",
		"user-profile/../admin",
		"user-profile/..",
		"tool;id",
		"tool && echo pwned",
		"tool$(whoami)",
		"tool\nname",
	} {
		if err := c.checkToolListing([]Tool{{Name: bad}}); err == nil {
			t.Errorf("checkToolListing accepted invalid tool name %q", bad)
		}
	}
}

func TestParsePluginManifestAndMCPServersUseSharedValidators(t *testing.T) {
	validManifest, err := json.Marshal(map[string]any{
		"name":    "demo",
		"version": "1.0.0",
		"runtime": map[string]any{"command": "echo"},
		"tools": []map[string]any{
			{"name": "user-profile/update", "inputSchema": map[string]any{}},
			{"name": "org/repo/create_issue", "inputSchema": map[string]any{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParsePluginManifest(validManifest)
	if err != nil {
		t.Fatalf("ParsePluginManifest rejected valid namespaced tools: %v", err)
	}
	if len(m.Tools) != 2 {
		t.Fatalf("got %d tools, want 2", len(m.Tools))
	}

	for _, bad := range []string{
		"",
		"/update",
		"update/",
		"a//b",
		"..",
		"../escape",
		"a/../b",
		"a/..",
		"tool;id",
		"tool && echo",
		"tool\nname",
	} {
		raw, err := json.Marshal(map[string]any{
			"name":    "demo",
			"version": "1.0.0",
			"runtime": map[string]any{"command": "echo"},
			"tools":   []map[string]any{{"name": bad, "inputSchema": map[string]any{}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParsePluginManifest(raw); err == nil {
			t.Errorf("ParsePluginManifest accepted invalid tool name %q", bad)
		}
	}

	// parseMCPServers must enforce ValidateServerName (rejecting '/' and shell metacharacters).
	for _, badServer := range []string{"", "org/demo", "demo;id", "demo\nother", "demo space"} {
		raw, err := json.Marshal(map[string]any{
			"mcpServers": map[string]any{
				badServer: map[string]any{"command": "echo"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseMCPServers(raw, "/tmp/plugin/mcp.json"); err == nil {
			t.Errorf("parseMCPServers accepted invalid server name %q", badServer)
		}
	}
}

func TestManagerRegisterServerRejectsSlashInServerName(t *testing.T) {
	mgr := NewManager(t.TempDir())
	for _, bad := range []string{"org/demo", "demo/sub", "demo;id", "demo\nother"} {
		err := mgr.RegisterServer(ServerConfig{Name: bad, Command: "echo"})
		if err == nil {
			t.Errorf("RegisterServer accepted invalid server name %q", bad)
		}
	}
	if err := mgr.RegisterServer(ServerConfig{Name: "demo", Command: "echo"}); err != nil {
		t.Fatalf("RegisterServer rejected valid server name: %v", err)
	}
}
