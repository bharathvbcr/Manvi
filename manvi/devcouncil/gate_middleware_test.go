package devcouncil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestGateMiddlewareEnforcesPolicyAndAnnotatesViaBus verifies that
// devcouncil.Registry mounts PreExecute policy gating and PostExecute result
// annotation on the tools.Registry bus, short-circuiting out-of-scope writes
// before the handler runs and annotating allowed calls via PostExecute.
func TestGateMiddlewareEnforcesPolicyAndAnnotatesViaBus(t *testing.T) {
	f := newFixture(t)

	if got := f.pipe.NamespacePrefix(); got != NamespacePrefix {
		t.Fatalf("NamespacePrefix = %q, want %q", got, NamespacePrefix)
	}
	if got := f.pipe.ToolNameForRole(tools.RoleBatch); got != BatchToolName {
		t.Fatalf("RoleBatch = %q, want %q", got, BatchToolName)
	}
	if got := f.pipe.ToolNameForRole(tools.RoleScript); got != ScriptToolName {
		t.Fatalf("RoleScript = %q, want %q", got, ScriptToolName)
	}
	if got := f.pipe.ToolNameForRole(tools.RoleActivate); got != ActivateToolName {
		t.Fatalf("RoleActivate = %q, want %q", got, ActivateToolName)
	}

	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout = %v", out)
	}

	var preSawDecided bool
	if _, err := bus.OnWaterfall(f.pipe.Bus(), func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
		if e.Decided != nil {
			preSawDecided = true
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	// TASK-001 owns src/**; writing outside src/** must be blocked by PreExecute
	// middleware before the file handler touches disk.
	denied := f.call("devcouncil_write_file", map[string]string{
		"path":    "outside/forbidden.go",
		"content": "package outside\n",
	})
	if !denied.IsError || !denied.Blocked || denied.Rule == "" {
		t.Fatalf("out-of-scope write must be blocked with a rule by PreExecute, got %+v", denied)
	}
	if !preSawDecided {
		t.Fatal("downstream PreExecute listener did not observe e.Decided from gate middleware")
	}
	if _, err := os.Stat(filepath.Join(f.root, "outside", "forbidden.go")); !os.IsNotExist(err) {
		t.Fatalf("blocked write touched the filesystem: stat err = %v", err)
	}

	// Verify PostExecute runs after an allowed write and leaves the file on disk.
	var postSawWrite bool
	if _, err := bus.OnWaterfall(f.pipe.Bus(), func(e tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
		if e.Call.Name == "devcouncil_write_file" && !e.Result.IsError {
			postSawWrite = true
		}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}

	allowed := f.call("devcouncil_write_file", map[string]string{
		"path":    "src/ok.go",
		"content": "package src\n",
	})
	if allowed.IsError || allowed.Blocked {
		t.Fatalf("in-scope write failed: %+v", allowed)
	}
	if !postSawWrite {
		t.Fatal("PostExecute did not run for allowed write")
	}
	if !strings.Contains(allowed.Text, "src/ok.go") {
		t.Fatalf("unexpected write result text: %q", allowed.Text)
	}
}
