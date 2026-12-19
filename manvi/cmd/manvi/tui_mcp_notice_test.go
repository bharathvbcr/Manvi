package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestTUISessionSurfacesMCPRefusalsAsNoticeAndDegraded(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	defer setProjectRootForTest(root)()

	// Set up a .git/HEAD so KindSessionStart also resolves GitBranch.
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/feat/mcp-notice\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write duplicate and empty MCP server declarations so boot produces refusals.
	writeMCPDeclarations(t, root)

	var events []ui.Event
	host := &harnessHost{
		reg:          newTestRegistry(t),
		sessions:     map[string]*tuiSession{},
		firstSession: make(chan string, 1),
		sinks: func(string) ui.Sink {
			return ui.SinkFunc(func(ev ui.Event) {
				events = append(events, ev)
			})
		},
	}

	var (
		sid string
		err error
	)
	stderr := captureStderr(t, func() {
		sid, _, err = host.NewSession(t.Context())
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if s := host.sessions[sid]; s != nil {
		if core := harnessCoreFor(s.pipeline); core != nil && core.plugins != nil {
			t.Cleanup(func() { _ = core.plugins.Close() })
		}
	}

	if strings.Contains(stderr, "manvi: mcp: not offered:") {
		t.Errorf("TUI NewSession wrote raw MCP refusals to os.Stderr:\n%s", stderr)
	}

	var sawSessionStart, sawMCPNotice bool
	for _, ev := range events {
		if ev.Kind == ui.KindSessionStart {
			sawSessionStart = true
			if ev.WorkspaceRoot != root {
				t.Errorf("KindSessionStart.WorkspaceRoot = %q, want %q", ev.WorkspaceRoot, root)
			}
			if ev.GitBranch != "feat/mcp-notice" {
				t.Errorf("KindSessionStart.GitBranch = %q, want %q", ev.GitBranch, "feat/mcp-notice")
			}
		}
		if ev.Kind == ui.KindNotice && len(ev.Degraded) > 0 && strings.Contains(strings.ToLower(ev.Text), "mcp") {
			sawMCPNotice = true
			if !strings.Contains(ev.Detail, "already declared") {
				t.Errorf("MCP KindNotice Detail missing duplicate refusal reason:\n%s", ev.Detail)
			}
		}
	}
	if !sawSessionStart {
		t.Fatal("NewSession did not emit KindSessionStart")
	}
	if !sawMCPNotice {
		t.Fatalf("NewSession did not emit KindNotice with Degraded for MCP refusals; events=%+v", events)
	}
}
