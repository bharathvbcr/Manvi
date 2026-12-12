package mcp

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

// A configuration file that exists and cannot be parsed must be reported.
//
// Discovery swallowed it: every load was `_ = m.LoadConfigFile(p)`, so a
// mistyped comma in .devcouncil/mcp.json produced exactly the same manager as
// no file at all — no servers, no error, nothing anywhere saying the operator's
// declaration had been dropped.
func TestAMalformedConfigIsReportedNotSwallowed(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(filepath.Join(dir, ".devcouncil"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".devcouncil", "mcp.json"),
		[]byte(`{"mcpServers": {"broken": {"command": "cat",}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(dir)
	if err := m.AutoDiscover(context.Background()); err == nil {
		t.Fatalf("discovery reported success over an unparseable .devcouncil/mcp.json, "+
			"and registered %d servers — a dropped declaration is indistinguishable from no declaration",
			len(m.ServerNames()))
	}
}

// An error matching both treefile.ErrRefused and fs.ErrNotExist must fail
// closed in loadConfigFile rather than being treated as an absent config file.
func TestLoadConfigFileRefusalJoinedWithErrNotExistFailsClosed(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir)
	joined := errors.Join(treefile.ErrRefused, fs.ErrNotExist)

	saved := readTree
	t.Cleanup(func() { readTree = saved })
	readTree = func(_ *os.Root, name string, _ treefile.ReadOptions) ([]byte, error) {
		if name == "mcp.json" {
			return nil, joined
		}
		return nil, fs.ErrNotExist
	}

	found, err := m.loadConfigFile("mcp.json")
	if !found || !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("loadConfigFile(refused) = found:%v, err:%v; want found=true and ErrRefused", found, err)
	}
	if err := m.LoadConfigFile("mcp.json"); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("LoadConfigFile(refused) = %v; want ErrRefused", err)
	}
	if err := m.Discover(context.Background(), ConfigSource{Path: "mcp.json", Declared: false}); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("Discover(refused) = %v; want ErrRefused", err)
	}

	// Ordinary missing file still returns found=false, err=nil.
	readTree = saved
	found, err = m.loadConfigFile("missing.json")
	if found || err != nil {
		t.Fatalf("loadConfigFile(missing) = found:%v, err:%v; want found=false, err=nil", found, err)
	}
}
