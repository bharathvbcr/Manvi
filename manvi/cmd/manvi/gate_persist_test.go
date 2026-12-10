package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	dcflags "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/grants"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/flagreg"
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
	if err := reg.Set(flagreg.Human, dcflags.HarnessPosture, dcflags.PostureStrict); err != nil {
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
		err := check(&out, g, []string{"--cmd", command})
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
	warm := storeClient()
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
	if err := watch(&out, reg, []string{"--json"}); err != nil {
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
			if err := lease(&out, []string{"list"}); err != nil {
				t.Fatal(err)
			}
		})
	})
	t.Run("watch", func(t *testing.T) {
		storeguard.NoNewChildren(t, func() {
			var out strings.Builder
			if err := watch(&out, reg, []string{"--json"}); err != nil {
				t.Fatal(err)
			}
		})
	})
}
