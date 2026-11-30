package mcp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A manifest that cannot be read must be reported, not dropped.
//
// It used to be discarded by `if err == nil`, which made a plugin with a
// trailing comma in its manifest indistinguishable from a plugin that was never
// installed. The operator's only symptom was a tool that never appeared, with
// nothing anywhere saying why.
func TestAMalformedManifestIsReportedNotDropped(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".devcouncil", "plugins", "broken")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"),
		[]byte(`{"name":"broken",}`), 0o600); err != nil {
		t.Fatal(err)
	}

	plugins, skipped, err := DiscoverPlugins(filepath.Join(root, ".devcouncil", "plugins"))
	if err != nil {
		t.Fatalf("discovery failed outright: %v", err)
	}
	if len(plugins) != 0 {
		t.Fatalf("an unparseable manifest was loaded as a plugin: %+v", plugins)
	}
	if len(skipped) != 1 {
		t.Fatalf("skipped = %+v, want the broken manifest reported", skipped)
	}
	if !strings.Contains(skipped[0].Path, "plugin.json") {
		t.Errorf("the report does not name the file: %+v", skipped[0])
	}
	if skipped[0].Reason == "" {
		t.Error("the report does not say why the file could not be read")
	}
}

// A malformed manifest must not stop the run, and must not stop a good plugin
// beside it from loading. Discovery searches by filename under guessed-at
// directories, so an unrelated mcp.json in somebody's tree cannot be fatal.
func TestOneBrokenManifestDoesNotHideAGoodOne(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, ".devcouncil", "plugins")
	for name, body := range map[string]string{
		"broken/plugin.json": `not json at all`,
		"good/plugin.json": `{"name":"good","version":"1.0.0",
			"runtime":{"command":"echo","args":["hi"]}}`,
	} {
		path := filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	plugins, skipped, err := DiscoverPlugins(base)
	if err != nil {
		t.Fatalf("one broken manifest failed the whole discovery: %v", err)
	}
	if len(plugins) != 1 || plugins[0].Name != "good" {
		t.Fatalf("the good plugin did not load: %+v", plugins)
	}
	if len(skipped) != 1 {
		t.Fatalf("skipped = %+v, want exactly the broken one", skipped)
	}
}

// The manager must carry the report, so a caller can surface it.
func TestTheManagerRemembersWhatItCouldNotRead(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".devcouncil", "plugins", "bad")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery failed: %v", err)
	}
	if got := m.Skipped(); len(got) != 1 {
		t.Fatalf("Skipped() = %+v, want the unreadable manifest", got)
	}
}

// A clean tree reports nothing skipped — the report must mean something.
func TestACleanTreeSkipsNothing(t *testing.T) {
	m := NewManager(t.TempDir())
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("discovery failed: %v", err)
	}
	if got := m.Skipped(); len(got) != 0 {
		t.Fatalf("Skipped() = %+v on a tree with no manifests", got)
	}
}

// Agent Plugins 1.0.0 bundles carry an object `author` ({"name","url"}), a
// sibling `mcp.json` using `{"mcpServers": {...}}`, and per-host adapter copies
// under `.claude-plugin/`, `.codex-plugin/`, and `.cursor-plugin/`. Discovery
// must load the canonical plugin without recording false skipped errors, while
// preserving workspace-origin trust (no unapproved execution).
func TestAgentPlugins100ObjectAuthorAndSiblingMCPCompanion(t *testing.T) {
	root := t.TempDir()
	pluginDir := filepath.Join(root, "plugins", "waylode")
	for _, sub := range []string{".claude-plugin", ".codex-plugin", ".cursor-plugin"} {
		if err := os.MkdirAll(filepath.Join(pluginDir, sub), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pluginDir, sub, "plugin.json"),
			[]byte(`{"name":"waylode","version":"0.2.0","author":{"name":"Waylode Team","url":"https://example.invalid"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"),
		[]byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"waylode","version":"0.2.0","author":{"name":"Waylode Team","url":"https://example.invalid"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "mcp.json"),
		[]byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"waylode":{"type":"stdio","command":"waylode-mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	plugins, skipped, err := DiscoverPlugins(filepath.Join(root, "plugins"))
	if err != nil {
		t.Fatalf("DiscoverPlugins: %v", err)
	}
	if len(skipped) != 0 {
		t.Fatalf("skipped = %+v, want 0", skipped)
	}
	// Merge note (2026-11-30): the integration branch (Agent Plugins 1.0.0
	// support) reads a companion mcp.json as the plugin's server entries rather
	// than folding them into plugin.json, so the metadata and the server are
	// separate entries. What this test protects is unchanged: no false skips,
	// the object author decoded, and the server keeps its ManifestPath, so
	// workspace trust governs running it.
	var meta, server *PluginManifest
	for _, p := range plugins {
		if p.Author != nil && p.Author.Name == "Waylode Team" {
			meta = p
		}
		if p.server != nil && p.server.Command == "waylode-mcp" {
			server = p
		}
	}
	if meta == nil || meta.Name != "waylode" {
		t.Fatalf("no waylode plugin with the object author decoded: %+v", plugins)
	}
	if server == nil {
		t.Fatalf("the sibling mcp.json server was not discovered: %+v", plugins)
	}
	if server.ManifestPath == "" {
		t.Fatalf("ManifestPath must remain set so workspace trust governs execution")
	}

	m := NewManager(root)
	if err := m.AutoDiscover(context.Background()); err != nil {
		t.Fatalf("AutoDiscover: %v", err)
	}
	if got := m.Skipped(); len(got) != 0 {
		t.Fatalf("Manager.Skipped() = %+v, want 0", got)
	}
}
