package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/grants"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

// persistedGrants reads the ledger file the way the next process will.
func persistedGrants(t *testing.T) []grants.Grant {
	t.Helper()
	data, err := os.ReadFile(grantLedgerPath())
	if err != nil {
		t.Fatalf("the ledger was never written: %v", err)
	}
	var saved []grants.Grant
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("the ledger on disk does not parse: %v", err)
	}
	return saved
}

// TestARevokedGrantIsRevokedOnDisk. The ledger was written only when a grant
// was issued, so a revoke (and a single-use grant being spent) lived in memory
// and the next process loaded the grant as live again: a human's revoke undone
// by a restart. Every ledger mutation must reach the file, and as a rename, not
// a truncate, so a crash cannot leave half a ledger for loadGrants to refuse.
func TestARevokedGrantIsRevokedOnDisk(t *testing.T) {
	defer setProjectRootForTest(t.TempDir())()
	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := g.EvaluateWrite(filepath.Join(g.Root, "a.go"), demoTask(""), dc.OpWrite)
	if err != nil || !decision.Blocked() || !decision.Overridable() {
		t.Fatalf("want an overridable block to grant against, got %+v, %v", decision, err)
	}
	grant, err := g.RequestOverride(decision, grants.Grantor{Authority: grants.Human, ID: "op"}, "reviewed", "")
	if err != nil {
		t.Fatal(err)
	}
	if saved := persistedGrants(t); len(saved) != 1 || saved[0].Consumed {
		t.Fatalf("after issue the file holds %+v, want one live grant", saved)
	}

	if err := g.Ledger.Revoke(grant.ID); err != nil {
		t.Fatal(err)
	}
	saved := persistedGrants(t)
	if len(saved) != 1 || !saved[0].Consumed {
		t.Fatalf("after revoke the file holds %+v, want the grant recorded as consumed", saved)
	}

	left, _ := filepath.Glob(filepath.Join(filepath.Dir(grantLedgerPath()), ".safefile-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left beside the ledger: %v", left)
	}
}

// TestCheckRefusesAnOperandTheGateCannotVerifyAsAHardBlock. `manvi check --cmd`
// must say what the agent's own command gate will say: a program the gate does
// not model, aimed outside the root or at the tool's own state, is a hard block
// (status 7, nothing to grant), never an overridable one an operator is invited
// to clear with `manvi allow`.
func TestCheckRefusesAnOperandTheGateCannotVerifyAsAHardBlock(t *testing.T) {
	defer setProjectRootForTest(t.TempDir())()
	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"go build -o /tmp/x ./...", "sqlite3 .devcouncil/store.db .tables"} {
		var out strings.Builder
		err := check(t.Context(), &out, g, []string{"--cmd", command})
		if !errors.Is(err, errCheckHardBlocked) || !strings.Contains(out.String(), "command.operand.unverifiable") {
			t.Errorf("%q: err = %v, want a hard block by command.operand.unverifiable:\n%s", command, err, out.String())
		}
	}
}

// TestWatchNamesALeaseTheStoreCouldNotRead. `manvi watch` counted ready tasks
// and active leases and said nothing of the task that is in neither list
// because its lease has an expiry no one can parse, so the report read as a
// complete account of a store that had withheld a task.
func TestWatchNamesALeaseTheStoreCouldNotRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("seeds an unparseable lease through the sqlite3 shell, which windows-latest does not ship and this job installs nothing from the network to get")
	}
	binary := testsupport.DCStore(t)
	db := filepath.Join(t.TempDir(), "state.sqlite")
	t.Setenv("MANVI_STORE_BINARY", binary)
	t.Setenv("MANVI_STORE_DB", db)
	warm := storeClient(context.Background())
	t.Cleanup(warm.Close)
	if _, err := warm.ActiveLeases(t.Context()); err != nil {
		t.Fatalf("store: %v", err)
	}
	testsupport.SeedTask(t, db, testsupport.TaskSeed{ID: "TASK-BAD", Title: "t"})
	// The unparseable expiry is the point of the test, so the lease goes in
	// directly rather than through the store.
	seed := "INSERT INTO task_leases (id,task_id,owner,lease_token,status,created_at,expires_at) " +
		"VALUES ('L-BAD','TASK-BAD','someone','tok','active','2026-01-01T00:00:00Z','not a timestamp');"
	seedCmd := exec.CommandContext(t.Context(), testsupport.Tool(t, "sqlite3"), db, seed) // #nosec G204 -- test seeds a temp db; argv is constant except the t.TempDir path
	if out, err := seedCmd.CombinedOutput(); err != nil {
		t.Fatalf("seeding failed: %v %s", err, out)
	}
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := watch(context.Background(), &out, reg, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "L-BAD") {
		t.Fatalf("the unreadable lease is not in the report:\n%s", out.String())
	}
}

// TestLeaseAndWatchCloseTheStoreClientTheyBuild. Each command builds a store
// client, which keeps a dcstore child alive until it is closed. The process
// exits right after a CLI command, but the TUI runs both in-process, and a
// client nobody closes holds its child for the idle TTL.
func TestLeaseAndWatchCloseTheStoreClientTheyBuild(t *testing.T) {
	t.Setenv("MANVI_STORE_BINARY", testsupport.DCStore(t))
	t.Setenv("MANVI_STORE_DB", filepath.Join(t.TempDir(), "state.sqlite"))
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("lease list", func(t *testing.T) {
		storeguard.NoNewChildren(t, func() {
			var out strings.Builder
			if err := lease(t.Context(), &out, []string{"list"}); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("watch", func(t *testing.T) {
		storeguard.NoNewChildren(t, func() {
			var out strings.Builder
			if err := watch(context.Background(), &out, reg, []string{"--json"}); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func TestCheckAndAllowLoadStoredTaskScope(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()

	db := filepath.Join(t.TempDir(), "state.sqlite")
	t.Setenv("MANVI_STORE_BINARY", testsupport.DCStore(t))
	t.Setenv("MANVI_STORE_DB", db)
	testsupport.SeedTask(t, db, testsupport.TaskSeed{
		ID:    "TASK-SCOPE",
		Title: "scoped work",
		Scope: `{"planned_files":[{"path":"src/planned.go","allowed_change":"modify"}],"allowed_commands":["customtool ok"]}`,
	})

	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("planned file is allowed", func(t *testing.T) {
		var out strings.Builder
		if err := check(t.Context(), &out, g, []string{"src/planned.go", "--task", "TASK-SCOPE"}); err != nil {
			t.Fatalf("check planned file: err = %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "ALLOW") {
			t.Fatalf("expected ALLOW decision, got:\n%s", out.String())
		}

		before := len(g.Ledger.All())
		out.Reset()
		if err := allow(t.Context(), &out, g, []string{"src/planned.go", "--reason", "planned", "--task", "TASK-SCOPE"}); err != nil {
			t.Fatalf("allow planned file: err = %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "not blocked") {
			t.Fatalf("expected allow to report not blocked, got:\n%s", out.String())
		}
		if len(g.Ledger.All()) != before {
			t.Fatalf("planned file should not record a grant: got %d, want %d", len(g.Ledger.All()), before)
		}
	})

	t.Run("allowed command is allowed", func(t *testing.T) {
		var out strings.Builder
		if err := check(t.Context(), &out, g, []string{"--cmd", "customtool ok", "--task", "TASK-SCOPE"}); err != nil {
			t.Fatalf("check allowed command: err = %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "ALLOW") {
			t.Fatalf("expected ALLOW decision, got:\n%s", out.String())
		}

		before := len(g.Ledger.All())
		out.Reset()
		if err := allow(t.Context(), &out, g, []string{"--cmd", "customtool ok", "--reason", "planned", "--task", "TASK-SCOPE"}); err != nil {
			t.Fatalf("allow allowed command: err = %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "not blocked") {
			t.Fatalf("expected allow to report not blocked, got:\n%s", out.String())
		}
		if len(g.Ledger.All()) != before {
			t.Fatalf("allowed command should not record a grant: got %d, want %d", len(g.Ledger.All()), before)
		}
	})

	t.Run("out-of-scope file and command are still blocked and grantable", func(t *testing.T) {
		var out strings.Builder
		err := check(t.Context(), &out, g, []string{"other/unplanned.go", "--task", "TASK-SCOPE"})
		if !errors.Is(err, errCheckBlocked) {
			t.Fatalf("check unplanned file: err = %v, want errCheckBlocked\n%s", err, out.String())
		}

		before := len(g.Ledger.All())
		out.Reset()
		if err := allow(t.Context(), &out, g, []string{"other/unplanned.go", "--reason", "operator approved", "--task", "TASK-SCOPE"}); err != nil {
			t.Fatalf("allow unplanned file: err = %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "granted ") || len(g.Ledger.All()) != before+1 {
			t.Fatalf("expected grant for unplanned file, ledger=%d (was %d):\n%s", len(g.Ledger.All()), before, out.String())
		}

		out.Reset()
		err = check(t.Context(), &out, g, []string{"--cmd", "customtool other", "--task", "TASK-SCOPE"})
		if !errors.Is(err, errCheckBlocked) {
			t.Fatalf("check disallowed command: err = %v, want errCheckBlocked\n%s", err, out.String())
		}

		before = len(g.Ledger.All())
		out.Reset()
		if err := allow(t.Context(), &out, g, []string{"--cmd", "customtool other", "--reason", "operator approved", "--task", "TASK-SCOPE"}); err != nil {
			t.Fatalf("allow disallowed command: err = %v\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "granted ") || len(g.Ledger.All()) != before+1 {
			t.Fatalf("expected grant for disallowed command, ledger=%d (was %d):\n%s", len(g.Ledger.All()), before, out.String())
		}
	})

	t.Run("closes store client on check and allow", func(t *testing.T) {
		storeguard.NoNewChildren(t, func() {
			var out strings.Builder
			if err := check(t.Context(), &out, g, []string{"src/planned.go", "--task", "TASK-SCOPE"}); err != nil {
				t.Fatalf("check: %v", err)
			}
		})
		storeguard.NoNewChildren(t, func() {
			var out strings.Builder
			if err := allow(t.Context(), &out, g, []string{"src/planned.go", "--reason", "ok", "--task", "TASK-SCOPE"}); err != nil {
				t.Fatalf("allow: %v", err)
			}
		})
		storeguard.NoNewChildren(t, func() {
			var out strings.Builder
			if err := check(t.Context(), &out, g, []string{"src/planned.go", "--task", "TASK-NO-SUCH"}); err == nil {
				t.Fatal("expected error for unknown task")
			}
		})
	})
}

func TestCheckAndAllowFailClosedAndPreserveLocalDefault(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()

	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("unknown task fails closed", func(t *testing.T) {
		db := filepath.Join(t.TempDir(), "state.sqlite")
		t.Setenv("MANVI_STORE_BINARY", testsupport.DCStore(t))
		t.Setenv("MANVI_STORE_DB", db)
		testsupport.SeedTask(t, db, testsupport.TaskSeed{ID: "TASK-OTHER", Title: "other"})

		var out strings.Builder
		err := check(t.Context(), &out, g, []string{"src/planned.go", "--task", "TASK-MISSING"})
		if err == nil || errors.Is(err, errCheckBlocked) || errors.Is(err, errCheckHardBlocked) {
			t.Fatalf("check unknown task: err = %v, want load error", err)
		}
		if !strings.Contains(err.Error(), "TASK-MISSING") {
			t.Fatalf("check unknown task error = %q, want task id", err)
		}

		before := len(g.Ledger.All())
		out.Reset()
		err = allow(t.Context(), &out, g, []string{"src/planned.go", "--reason", "test", "--task", "TASK-MISSING"})
		if err == nil || !strings.Contains(err.Error(), "TASK-MISSING") {
			t.Fatalf("allow unknown task: err = %v, want error naming TASK-MISSING", err)
		}
		if len(g.Ledger.All()) != before {
			t.Fatalf("unknown task must not record a grant")
		}
	})

	t.Run("store error fails closed", func(t *testing.T) {
		t.Setenv("MANVI_STORE_BINARY", filepath.Join(t.TempDir(), "no-such-dcstore"))
		t.Setenv("MANVI_STORE_DB", filepath.Join(t.TempDir(), "state.sqlite"))

		var out strings.Builder
		err := check(t.Context(), &out, g, []string{"src/planned.go", "--task", "TASK-ANY"})
		if err == nil || errors.Is(err, errCheckBlocked) || errors.Is(err, errCheckHardBlocked) {
			t.Fatalf("check with unreachable store: err = %v, want store error", err)
		}
		if !strings.Contains(err.Error(), "TASK-ANY") {
			t.Fatalf("check store error = %q, want task id", err)
		}

		before := len(g.Ledger.All())
		out.Reset()
		err = allow(t.Context(), &out, g, []string{"src/planned.go", "--reason", "test", "--task", "TASK-ANY"})
		if err == nil || !strings.Contains(err.Error(), "TASK-ANY") {
			t.Fatalf("allow with unreachable store: err = %v, want error naming TASK-ANY", err)
		}
		if len(g.Ledger.All()) != before {
			t.Fatalf("store error must not record a grant")
		}
	})

	t.Run("omitted or blank task keeps TASK-LOCAL without opening store", func(t *testing.T) {
		// Point the store at a nonexistent binary so any accidental store open fails.
		t.Setenv("MANVI_STORE_BINARY", filepath.Join(t.TempDir(), "no-such-dcstore"))
		t.Setenv("MANVI_STORE_DB", filepath.Join(t.TempDir(), "state.sqlite"))

		for _, raw := range []string{"", "   "} {
			task, err := loadGateTask(t.Context(), raw)
			if err != nil {
				t.Fatalf("loadGateTask(%q): %v", raw, err)
			}
			if task.ID != "TASK-LOCAL" || len(task.PlannedFiles) != 0 || len(task.AllowedCommands) != 0 {
				t.Fatalf("loadGateTask(%q) = %+v, want empty TASK-LOCAL", raw, task)
			}
		}

		var out strings.Builder
		err := check(t.Context(), &out, g, []string{"src/planned.go"})
		if !errors.Is(err, errCheckBlocked) {
			t.Fatalf("check without --task: err = %v, want errCheckBlocked\n%s", err, out.String())
		}

		before := len(g.Ledger.All())
		out.Reset()
		if err := allow(t.Context(), &out, g, []string{"src/planned.go", "--reason", "local override"}); err != nil {
			t.Fatalf("allow without --task: err = %v\n%s", err, out.String())
		}
		if len(g.Ledger.All()) != before+1 {
			t.Fatalf("allow without --task should record a grant: got %d, want %d", len(g.Ledger.All()), before+1)
		}
	})
}
