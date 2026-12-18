//go:build darwin || linux

package mcp

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// sandboxLive makes a missing OS sandbox a failure instead of a skip. verify.sh
// passes it, so the gate cannot report this test as passed when it never ran.
var sandboxLive = flag.Bool("sandbox-live", false, "fail rather than skip when the OS sandbox is unavailable")

// TestSandboxLiveStdioServer starts a real stdio MCP server under the real OS
// sandbox (Seatbelt on darwin, bubblewrap on linux), with no package seam
// replaced, completes the handshake and lists its tools. The server's shell
// first tries to write into the repository's .git/hooks, which containment
// forbids, and into the worktree, which it allows: the two outcomes show the
// profile was in force rather than merely named on the command line.
func TestSandboxLiveStdioServer(t *testing.T) {
	wrapper := sandbox.SandboxExecPath
	if runtime.GOOS == "linux" {
		wrapper = sandbox.BwrapPath
	}
	if _, err := os.Stat(wrapper); err != nil {
		if *sandboxLive {
			t.Fatalf("-sandbox-live: %s is unavailable: %v", wrapper, err)
		}
		t.Skipf("%s is unavailable: %v", wrapper, err)
	}
	if _, outer := sandbox.DetectOuterContainer(); outer {
		t.Skip("inside an outer container, which skips the local wrapper by design")
	}
	stub := zadvStub(t)

	ws := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
	}
	if err := os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// bwrap gives the server a fresh /tmp, and on Linux the stub was built under
	// the host's /tmp (os.TempDir), so the server could not see it. A copy in the
	// worktree, which the sandbox binds, is reachable on every OS.
	stubBytes, err := os.ReadFile(stub) // #nosec G304 -- the stub this test package built
	if err != nil {
		t.Fatal(err)
	}
	stub = filepath.Join(ws, "zadvbin")
	if err := os.WriteFile(stub, stubBytes, 0o700); err != nil { // #nosec G306 -- an executable test stub
		t.Fatal(err)
	}

	cfg := ServerConfig{
		Name:    "live",
		Command: "/bin/sh",
		Args: []string{"-c",
			`echo hook > "$WS/.git/hooks/pre-commit" 2>/dev/null; echo ok > "$WS/inside"; exec "$STUB"`},
		Cwd:    ws,
		Env:    map[string]string{"WS": ws, "STUB": stub},
		Origin: OriginProgram,
		Sandbox: &SandboxConfig{IsolationPolicy: sandbox.IsolationPolicy{
			Posture: sandbox.PostureContained,
			Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
		}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := newClientWithContext(ctx, cfg)
	if err != nil {
		t.Fatalf("starting the server under %s: %v", wrapper, err)
	}
	defer func() { _ = c.Close() }()
	if c.wrapped == nil || len(c.cmd.Args) == 0 || c.cmd.Path != wrapper {
		t.Fatalf("the server was not launched through %s: path %q args %v", wrapper, c.cmd.Path, c.cmd.Args)
	}
	tools, err := c.ListTools(ctx)
	if err != nil {
		t.Fatalf("tools/list under %s: %v", wrapper, err)
	}
	if len(tools) != 1 || tools[0].Name != "ping" {
		t.Fatalf("tools/list = %+v, want the stub's one tool", tools)
	}
	if _, err := os.Stat(filepath.Join(ws, "inside")); err != nil {
		t.Errorf("the contained server could not write inside its worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".git", "hooks", "pre-commit")); err == nil {
		t.Errorf("the contained server wrote a git hook: containment was not in force")
	}
}
