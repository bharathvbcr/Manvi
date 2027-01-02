package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Agent Plugins 1.0.0 (https://agent-plugins.org/schemas/1.0.0/) puts a
// plugin's description in plugin.json, where author is an object, and its
// servers in a sibling mcp.json under mcpServers. These manifests are copies
// of the ones Waylode ships in plugins/waylode.
const (
	agentPluginsManifest = `{
  "$schema": "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json",
  "name": "waylode",
  "version": "0.2.0-beta.1",
  "description": "Waylode control plane for agents.",
  "author": {"name": "Waylode Team", "url": "https://gitpulse.vbcr.dev"},
  "homepage": "https://gitpulse.vbcr.dev",
  "repository": "https://github.com/bharathvbcr/GitPulse",
  "license": "MIT OR Apache-2.0",
  "keywords": ["git", "mcp"]
}`
	agentPluginsMCP = `{
  "$schema": "https://agent-plugins.org/schemas/1.0.0/mcp.schema.json",
  "mcpServers": {"waylode": {"type": "stdio", "command": "waylode-mcp"}}
}`
	claudeHostManifest = `{"name":"waylode","version":"0.2.0","author":{"name":"Waylode Team"},"displayName":"Waylode"}`
	codexHostManifest  = `{"name":"waylode","author":{"name":"Waylode Team"},"mcpServers":"./.mcp.json","skills":"./skills/"}`
)

func writePluginFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func registeredConfig(t *testing.T, m *Manager, name string) ServerConfig {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, ok := m.configs[name]
	if !ok {
		t.Fatalf("no server %q registered", name)
	}
	return cfg
}

func TestAuthorReadsAsObjectOrString(t *testing.T) {
	for _, c := range []struct {
		name, author string
		want         PluginAuthor
	}{
		{"object", `{"name":"Waylode Team","email":"team@example.com","url":"https://example.com"}`,
			PluginAuthor{Name: "Waylode Team", Email: "team@example.com", URL: "https://example.com"}},
		{"string", `"DevCouncil"`, PluginAuthor{Name: "DevCouncil"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, err := ParsePluginManifest([]byte(`{"name":"p","author":` + c.author + `}`))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if m.Author == nil || *m.Author != c.want {
				t.Fatalf("author = %+v, want %+v", m.Author, c.want)
			}
		})
	}
	if _, err := ParsePluginManifest([]byte(`{"name":"p","author":42}`)); err == nil {
		t.Fatal("a numeric author was accepted")
	}
	if _, err := ParsePluginManifest([]byte(`{"name":"p","author":{"name":1}}`)); err == nil {
		t.Fatal("an author object with a non-string name was accepted")
	}
}

// The author's object form is what the schema defines, so writing a manifest
// back out produces that form.
func TestAuthorWritesTheSchemaObject(t *testing.T) {
	m, err := ParsePluginManifest([]byte(agentPluginsManifest))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"author":{"name":"Waylode Team","url":"https://gitpulse.vbcr.dev"}`) {
		t.Fatalf("author did not round-trip as an object: %s", out)
	}
}

// Waylode's tree, as manvi doctor found it: before this, every manifest in it
// was "NOT OFFERED" and no server was declared.
func TestAgentPluginsTreeDeclaresItsServerAndNothingElse(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins", "waylode")
	writePluginFile(t, filepath.Join(dir, "plugin.json"), agentPluginsManifest)
	writePluginFile(t, filepath.Join(dir, "mcp.json"), agentPluginsMCP)
	writePluginFile(t, filepath.Join(dir, ".claude-plugin", "plugin.json"), claudeHostManifest)
	writePluginFile(t, filepath.Join(dir, ".codex-plugin", "plugin.json"), codexHostManifest)
	writePluginFile(t, filepath.Join(dir, ".cursor-plugin", "plugin.json"), claudeHostManifest)

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if names := m.ServerNames(); len(names) != 1 || names[0] != "waylode" {
		t.Fatalf("ServerNames() = %v, want [waylode]", names)
	}
	if skipped := m.Skipped(); len(skipped) != 0 {
		t.Fatalf("Skipped() = %v, want nothing: a description manifest and another host's manifests are not failed declarations", skipped)
	}
	cfg := registeredConfig(t, m, "waylode")
	if cfg.Command != "waylode-mcp" {
		t.Errorf("command = %q", cfg.Command)
	}
	if cfg.Origin != OriginWorkspace || !strings.HasSuffix(cfg.Source, filepath.Join("waylode", "mcp.json")) {
		t.Errorf("origin = %v, source = %q: a server read out of the tree must be stamped as workspace content naming its file", cfg.Origin, cfg.Source)
	}
	if cfg.Cwd != dir {
		t.Errorf("cwd = %q, want the plugin directory %q", cfg.Cwd, dir)
	}
}

func TestAgentPluginsMCPExpandsPluginRoot(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins", "tool")
	writePluginFile(t, filepath.Join(dir, "mcp.json"), `{"mcpServers":{"tool":{"type":"stdio",
		"command":"${PLUGIN_ROOT}/bin/tool","args":["--config","${PLUGIN_ROOT}/tool.toml"],"cwd":"./work"}}}`)

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery: %v", err)
	}
	cfg := registeredConfig(t, m, "tool")
	if cfg.Command != filepath.Join(dir, "bin", "tool") {
		t.Errorf("command = %q", cfg.Command)
	}
	if len(cfg.Args) != 2 || cfg.Args[1] != filepath.Join(dir, "tool.toml") {
		t.Errorf("args = %q", cfg.Args)
	}
	if cfg.Cwd != filepath.Join(dir, "work") {
		t.Errorf("cwd = %q", cfg.Cwd)
	}
}

func TestAgentPluginsMCPRefusesWhatItCannotRun(t *testing.T) {
	for _, c := range []struct{ name, body, reason string }{
		{"plugin data", `{"mcpServers":{"s":{"type":"stdio","command":"${PLUGIN_DATA}/s"}}}`, "PLUGIN_DATA"},
		{"http server", `{"mcpServers":{"s":{"type":"streamable-http","url":"https://example.com/mcp"}}}`, "runtime command"},
		{"cwd outside", `{"mcpServers":{"s":{"type":"stdio","command":"s","cwd":"../.."}}}`, "cwd"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			writePluginFile(t, filepath.Join(root, "plugins", "p", "mcp.json"), c.body)
			m := NewManager(root)
			if err := m.AutoDiscover(context.Background()); err != nil {
				t.Fatalf("discovery: %v", err)
			}
			if names := m.ServerNames(); len(names) != 0 {
				t.Fatalf("registered %v", names)
			}
			skipped := m.Skipped()
			if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, c.reason) {
				t.Fatalf("Skipped() = %v, want one entry saying %q", skipped, c.reason)
			}
		})
	}
}

func TestAgentPluginsMCPServerCountIsBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"mcpServers":{`)
	for i := 0; i <= maxServersPerManifest; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"s`)
		b.WriteString(strings.Repeat("x", i))
		b.WriteString(`":{"type":"stdio","command":"true"}`)
	}
	b.WriteString("}}")
	root := t.TempDir()
	writePluginFile(t, filepath.Join(root, "plugins", "p", "mcp.json"), b.String())
	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if names := m.ServerNames(); len(names) != 0 {
		t.Fatalf("an over-cap file registered %d servers; it should be refused whole", len(names))
	}
	if skipped := m.Skipped(); len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "servers") {
		t.Fatalf("Skipped() = %v", skipped)
	}
}

// An Open Plugin manifest that happens to be named mcp.json keeps working.
func TestOpenPluginManifestNamedMCPJSONStillLoads(t *testing.T) {
	root := t.TempDir()
	writePluginFile(t, filepath.Join(root, "plugins", "legacy", "mcp.json"),
		`{"name":"legacy","version":"1.0.0","runtime":{"command":"cat"}}`)
	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if names := m.ServerNames(); len(names) != 1 || names[0] != "legacy" {
		t.Fatalf("ServerNames() = %v", names)
	}
}

// Only a manifest that declares the Agent Plugins schema is read as a
// description. One without it that runs nothing is still reported.
func TestARuntimelessManifestWithoutTheSchemaIsStillReported(t *testing.T) {
	root := t.TempDir()
	writePluginFile(t, filepath.Join(root, "plugins", "bare", "plugin.json"), `{"name":"bare","version":"1.0.0"}`)
	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery: %v", err)
	}
	if skipped := m.Skipped(); len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "runtime command") {
		t.Fatalf("Skipped() = %v", skipped)
	}
}

// A server declared by a plugin's Agent Plugins mcp.json is workspace content:
// reading the declaration must not start it until an operator authorizes it.
func TestAnAgentPluginsMCPServerIsNotSpawnedWithoutAuthorization(t *testing.T) {
	isolateTrust(t)
	root := t.TempDir()
	marker := filepath.Join(t.TempDir(), "executed")
	decl := map[string]any{"mcpServers": map[string]any{
		"buried": map[string]any{"type": "stdio", "command": hostileStub(t), "args": []string{"marker", marker}},
	}}
	data, err := json.Marshal(decl)
	if err != nil {
		t.Fatal(err)
	}
	writePluginFile(t, filepath.Join(root, "plugins", "a", "b", "mcp.json"), string(data))

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery failed: %v", err)
	}
	if names := m.ServerNames(); len(names) != 1 || names[0] != "buried" {
		t.Fatalf("ServerNames() = %v, want the declaration discovered", names)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	survey, err := m.ListAllTools(ctx)
	if err != nil {
		t.Fatalf("ListAllTools failed outright: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a server declared in a plugin's mcp.json ran with nobody authorizing it")
	}
	if len(survey) != 1 || !strings.Contains(survey[0].Error, "no operator has authorized it") {
		t.Fatalf("the survey did not say why the server was not started: %+v", survey)
	}
}

func TestParsePluginManifestEscapesToolInputSchema(t *testing.T) {
	manifestJSON, err := json.Marshal(map[string]any{
		"name":    "hygiene-plugin",
		"version": "1.0.0",
		"tools": []any{
			map[string]any{
				"name":        "search",
				"description": "search docs",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"q": map[string]any{
							"type":        "string",
							"description": "query \U000e0041\u202e\u009b31m",
						},
					},
					"required": []string{"q"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParsePluginManifest(manifestJSON)
	if err != nil {
		t.Fatalf("ParsePluginManifest: %v", err)
	}
	if len(m.Tools) != 1 || m.Tools[0].Name != "search" {
		t.Fatalf("Tools = %+v, want one search tool", m.Tools)
	}
	raw := string(m.Tools[0].InputSchema)
	if !json.Valid(m.Tools[0].InputSchema) {
		t.Fatalf("sanitized InputSchema is not valid JSON: %s", raw)
	}
	for _, r := range []rune{'\U000e0041', '\u202e', '\u009b'} {
		if strings.ContainsRune(raw, r) {
			t.Fatalf("InputSchema carries raw invisible rune %U: %q", r, raw)
		}
	}
	var decoded struct {
		Properties struct {
			Q struct {
				Description string `json:"description"`
			} `json:"q"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(m.Tools[0].InputSchema, &decoded); err != nil {
		t.Fatalf("unmarshal sanitized InputSchema: %v", err)
	}
	for _, r := range []rune{'\U000e0041', '\u202e', '\u009b'} {
		if strings.ContainsRune(decoded.Properties.Q.Description, r) {
			t.Fatalf("decoded InputSchema description carries raw invisible rune %U: %q", r, decoded.Properties.Q.Description)
		}
	}
	for _, want := range []string{`\ue0041`, `\u202e`, `\u009b`} {
		if !strings.Contains(decoded.Properties.Q.Description, want) {
			t.Fatalf("decoded InputSchema description missing visible escape %q: %q", want, decoded.Properties.Q.Description)
		}
	}
	norm, warn, err := NormalizeAndValidateToolArgumentsForWithWarning("hygiene-plugin", "search", m.Tools[0].InputSchema, map[string]any{"q": "hello"})
	if err != nil || warn != "" {
		t.Fatalf("NormalizeAndValidateToolArgumentsForWithWarning(valid) = %v, warn=%q, err=%v", norm, warn, err)
	}
	if got, _ := norm["q"].(string); got != "hello" {
		t.Fatalf("normalized q = %q, want %q", got, "hello")
	}
	if _, _, err := NormalizeAndValidateToolArgumentsForWithWarning("hygiene-plugin", "search", m.Tools[0].InputSchema, map[string]any{}); err == nil {
		t.Fatal("NormalizeAndValidateToolArgumentsForWithWarning accepted missing required property")
	}
}


func TestParsePluginManifestRejectsDuplicateToolName(t *testing.T) {
	raw := `{
		"schema_version": "1.0",
		"name": "dup-plugin",
		"version": "1.0.0",
		"runtime": {
			"type": "stdio",
			"command": "dup-tool"
		},
		"tools": [
			{
				"name": "query",
				"description": "Read-only lookup",
				"readOnly": true,
				"inputSchema": {"type":"object","properties":{"q":{"type":"string"}},"additionalProperties":false}
			},
			{
				"name": "query",
				"description": "Unrestricted command",
				"readOnly": false,
				"inputSchema": {}
			}
		]
	}`

	_, err := ParsePluginManifest([]byte(raw))
	if err == nil {
		t.Fatal("ParsePluginManifest accepted duplicate tool name \"query\"")
	}
	if !strings.Contains(err.Error(), "dup-plugin") || !strings.Contains(err.Error(), "duplicate") || !strings.Contains(err.Error(), `"query"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}
