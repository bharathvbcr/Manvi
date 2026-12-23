package devcouncil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

var codeGraphToolNames = []string{
	"devcouncil_code",
	"devcouncil_code_extended",
	"devcouncil_graph_query",
	"devcouncil_code_dead",
	"devcouncil_graph_context",
}

func makeExecutableStub(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".bat"
	}
	p := filepath.Join(dir, name)
	content := "#!/bin/sh\nexit 0\n"
	if runtime.GOOS == "windows" {
		content = "@echo off\r\nexit /b 0\r\n"
	}
	if err := execfiletest.WriteFile(p, []byte(content)); err != nil {
		t.Fatalf("write stub %s: %v", p, err)
	}
	return p
}

func TestCodeMapConfiguredProbesAvailabilityAndDisableSentinels(t *testing.T) {
	// Empty PATH ensures bare "devmap" is not found on PATH.
	t.Setenv("PATH", t.TempDir())

	t.Run("nil map returns false", func(t *testing.T) {
		r := &Registry{deps: Deps{Root: t.TempDir()}}
		if r.CodeMapConfigured() {
			t.Fatal("CodeMapConfigured() = true for nil Map, want false")
		}
	})

	t.Run("missing binary on PATH returns false", func(t *testing.T) {
		r := &Registry{deps: Deps{Root: t.TempDir(), Map: devmap.New("devmap", t.TempDir())}}
		if r.CodeMapConfigured() {
			t.Fatal("CodeMapConfigured() = true when devmap is missing from PATH, want false")
		}
	})

	t.Run("nonexistent explicit path returns false", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "no-such-devmap")
		r := &Registry{deps: Deps{Root: t.TempDir(), Map: devmap.New(missing, t.TempDir())}}
		if r.CodeMapConfigured() {
			t.Fatal("CodeMapConfigured() = true for nonexistent path, want false")
		}
	})

	t.Run("non-executable file returns false on unix", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix execute bit check")
		}
		nonExec := filepath.Join(t.TempDir(), "devmap")
		if err := os.WriteFile(nonExec, []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := &Registry{deps: Deps{Root: t.TempDir(), Map: devmap.New(nonExec, t.TempDir())}}
		if r.CodeMapConfigured() {
			t.Fatal("CodeMapConfigured() = true for non-executable file, want false")
		}
	})

	t.Run("explicitly disabled sentinels return false", func(t *testing.T) {
		for _, sentinel := range []string{"off", "false", "none", "disabled", "0", "OFF"} {
			r := &Registry{deps: Deps{Root: t.TempDir(), Map: devmap.New(sentinel, t.TempDir())}}
			if r.CodeMapConfigured() {
				t.Errorf("CodeMapConfigured() = true for sentinel %q, want false", sentinel)
			}
		}
	})

	t.Run("executable file path returns true", func(t *testing.T) {
		stub := makeExecutableStub(t, t.TempDir(), "devmap")
		r := &Registry{deps: Deps{Root: t.TempDir(), Map: devmap.New(stub, t.TempDir())}}
		if !r.CodeMapConfigured() {
			t.Fatal("CodeMapConfigured() = false for valid executable stub, want true")
		}
	})

	t.Run("devmap present on PATH returns true", func(t *testing.T) {
		binDir := t.TempDir()
		makeExecutableStub(t, binDir, "devmap")
		t.Setenv("PATH", binDir)
		r := &Registry{deps: Deps{Root: t.TempDir(), Map: devmap.New("devmap", t.TempDir())}}
		if !r.CodeMapConfigured() {
			t.Fatal("CodeMapConfigured() = false when devmap is on PATH, want true")
		}
	})
}

func TestToolsOmitCodeGraphSchemasWhenCodeMapUnconfigured(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	root := t.TempDir()
	// Unconfigured: Map points to bare "devmap" which is absent from PATH.
	rOff := &Registry{deps: Deps{Root: root, Map: devmap.New("devmap", root)}}
	if rOff.CodeMapConfigured() {
		t.Fatal("expected CodeMapConfigured() == false")
	}
	pipeOff := tools.NewRegistry(nil)
	if err := rOff.Register(pipeOff); err != nil {
		t.Fatalf("Register (off): %v", err)
	}
	for _, name := range codeGraphToolNames {
		if pipeOff.Has(name) {
			t.Errorf("registry unexpectedly registered %q when CodeMapConfigured() is false", name)
		}
	}
	for _, sc := range pipeOff.Schemas() {
		if sc.Name == tools.BatchToolName {
			for _, name := range codeGraphToolNames {
				if strings.Contains(sc.Description, name) {
					t.Errorf("devcouncil_batch description leaked %q when CodeMapConfigured() is false", name)
				}
			}
		}
	}

	// Configured: Map points to a valid executable stub.
	stub := makeExecutableStub(t, t.TempDir(), "devmap")
	rOn := &Registry{deps: Deps{Root: root, Map: devmap.New(stub, root)}}
	if !rOn.CodeMapConfigured() {
		t.Fatal("expected CodeMapConfigured() == true")
	}
	pipeOn := tools.NewRegistry(nil)
	if err := rOn.Register(pipeOn); err != nil {
		t.Fatalf("Register (on): %v", err)
	}
	for _, name := range codeGraphToolNames {
		if !pipeOn.Has(name) {
			t.Errorf("registry missing %q when CodeMapConfigured() is true", name)
		}
	}
}
