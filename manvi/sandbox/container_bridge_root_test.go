package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A -trimpath build records a module-relative source path. Resolved against
// the working directory, a planted manvi tree there would become the source
// the proxy bridge is built from; the resolver must refuse it instead.
func TestManviModuleRootRefusesARelativeSourcePath(t *testing.T) {
	work := t.TempDir()
	rel := filepath.Join("github.com", "bharathvbcr", "Manvi", "manvi")
	planted := filepath.Join(work, rel)
	for _, f := range []string{"go.mod", filepath.Join("cmd", "manvi-proxy-bridge", "main.go")} {
		p := filepath.Join(planted, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("planted"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(work)

	root, err := manviModuleRootFrom(filepath.Join(rel, "sandbox", "container_bridge.go"))
	if err == nil {
		t.Fatalf("a relative source path resolved to %q, a tree in the working directory", root)
	}
	if !strings.Contains(err.Error(), proxyBridgeEnvVar) {
		t.Fatalf("the refusal should name %s as the way out: %v", proxyBridgeEnvVar, err)
	}

	// The same tree named by an absolute path is a real module root.
	root, err = manviModuleRootFrom(filepath.Join(planted, "sandbox", "container_bridge.go"))
	if err != nil || root != planted {
		t.Fatalf("absolute source path: root %q, err %v; want %q", root, err, planted)
	}
}
