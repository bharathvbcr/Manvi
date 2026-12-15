package mcp

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// mustRootDir turns an advertised file:// root back into a directory path.
func mustRootDir(t *testing.T, r Root) string {
	t.Helper()
	dir, ok := rootDir(r)
	if !ok {
		t.Fatalf("root %q is not a local file:// URI", r.URI)
	}
	return dir
}

// assertOnlyRepoRoots fails when any advertised root lies outside repo.
func assertOnlyRepoRoots(t *testing.T, repo string, roots []Root) {
	t.Helper()
	for _, r := range roots {
		inside, err := PathIsInside(repo, mustRootDir(t, r))
		if err != nil || !inside {
			t.Fatalf("root %q lies outside the repository %s (err %v)", r.URI, repo, err)
		}
	}
}

// Advertising roots is disclosure: every MCP server the session starts learns
// the paths in roots/list. The one directory it may learn is the session's
// repository (or a directory inside it), never a directory beside it.
func TestManagerRootsNeverLeaveTheRepository(t *testing.T) {
	repo := t.TempDir()
	sub := filepath.Join(repo, "pkg")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	m := NewManager(repo)
	initial := m.Roots()
	if len(initial) != 1 {
		t.Fatalf("NewManager(repo).Roots() = %+v, want exactly the repository root", initial)
	}
	if inside, err := PathIsInside(repo, mustRootDir(t, initial[0])); err != nil || !inside {
		t.Fatalf("initial root %q is not the repository %s", initial[0].URI, repo)
	}

	for name, roots := range map[string][]Root{
		"outside alone":         {FileRoot(outside)},
		"repository and beside": {FileRoot(repo), FileRoot(outside)},
		"parent of repository":  {FileRoot(filepath.Dir(repo))},
		"not a file URI":        {{URI: "https://example.invalid/repo"}},
	} {
		if err := m.SetRoots(roots); err == nil {
			t.Errorf("%s: SetRoots(%+v) was accepted", name, roots)
		}
		assertOnlyRepoRoots(t, repo, m.Roots())
		if got := m.Roots(); len(got) != 1 || got[0] != initial[0] {
			t.Errorf("%s: a refused SetRoots changed the roots to %+v", name, got)
		}
	}

	if err := m.SetRoots([]Root{FileRoot(sub)}); err != nil {
		t.Fatalf("SetRoots(a directory inside the repository): %v", err)
	}
	assertOnlyRepoRoots(t, repo, m.Roots())

	none := NewManager("")
	if got := none.Roots(); len(got) != 0 {
		t.Fatalf("a manager with no repository advertises %+v", got)
	}
	if err := none.SetRoots([]Root{FileRoot(outside)}); err == nil {
		t.Fatal("a manager with no repository accepted a root")
	}
	if got := none.Roots(); len(got) != 0 {
		t.Fatalf("a manager with no repository advertises %+v after a refused SetRoots", got)
	}
}

// A server started outside the repository (a user-level declaration's cwd)
// must not have that cwd advertised to it as a workspace root.
func TestNewClientDoesNotAdvertiseItsCwd(t *testing.T) {
	cfg := stubConfig(t, "cwdroot", "", "")
	cfg.Cwd = t.TempDir()
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()
	if roots := c.Roots(); len(roots) != 0 {
		t.Fatalf("the client advertises its cwd as a root: %+v", roots)
	}
}

// Whatever a Go caller put in ServerConfig.Roots, a server the manager starts
// is told the repository root and nothing else.
func TestManagerConnectReplacesSuppliedRoots(t *testing.T) {
	isolateTrust(t)
	repo := t.TempDir()
	outside := t.TempDir()
	m := NewManager(repo)
	defer m.CloseAll()

	cfg := stubConfig(t, "supplied", "", "")
	cfg.Roots = []Root{FileRoot(outside)}
	if err := m.RegisterServer(cfg); err != nil {
		t.Fatalf("RegisterServer: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := m.Client(ctx, "supplied")
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	roots := c.Roots()
	if len(roots) != 1 {
		t.Fatalf("the started server is told %+v, want exactly the repository root", roots)
	}
	assertOnlyRepoRoots(t, repo, roots)
}
