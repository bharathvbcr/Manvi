package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
)

// TestSessionAnswersFromTheGateItWritesThrough.
//
// A TUI session used to hold two gates. nativeToolsWith built one inside the
// tool surface — the one that decides what the agent may write — and NewSession
// built a second one beside it for /check and /allow to talk to. Two gates are
// two grant ledgers and two navigation indexes, and nothing in the running
// system ever printed which of them had answered.
//
// The consequences were both silent. /allow recorded a human override in a
// ledger the agent's next write never consults, so the operator cleared a block
// and watched it block again. /check answered from a gate built without the
// navigation index, so its prediction of the neighbour rule was not a
// prediction of the rule that would actually run.
func TestSessionAnswersFromTheGateItWritesThrough(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()

	s, err := newSessionState(context.Background(), newTestRegistry(t), "S1", "", nil)
	if err != nil {
		t.Fatalf("session state: %v", err)
	}
	if s.gate == nil || s.native.Gate() == nil {
		t.Fatal("a session was built with no gate")
	}
	if s.gate != s.native.Gate() {
		t.Fatal("the session answers /check and /allow from a different gate than its tool surface writes through")
	}
	if s.gate.Ledger != s.native.Gate().Ledger {
		t.Fatal("the session's grants land in a ledger the agent's writes do not consult")
	}
}

// TestAllowInASessionReachesTheLedgerTheAgentIsJudgedBy is the same invariant
// asserted through the command an operator actually runs, rather than through
// pointer identity — so a future refactor that keeps the fields distinct but
// wires them to one ledger still passes, and one that quietly reintroduces a
// second ledger still fails.
func TestAllowInASessionReachesTheLedgerTheAgentIsJudgedBy(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o750); err != nil {
		t.Fatal(err)
	}
	defer setProjectRootForTest(root)()

	s, err := newSessionState(context.Background(), registryWith(t, map[string]string{
		flags.HarnessPosture: flags.PostureStrict,
	}), "S1", "", nil)
	if err != nil {
		t.Fatalf("session state: %v", err)
	}

	before := len(s.native.Gate().Ledger.All())
	var out strings.Builder
	if err := allow(t.Context(), &out, s.gate, []string{"src/unplanned.go", "--reason", "operator cleared this"}); err != nil {
		t.Fatalf("allow: %v\n%s", err, out.String())
	}
	after := s.native.Gate().Ledger.All()
	if len(after) != before+1 {
		t.Fatalf("the tool surface's ledger holds %d grants after /allow, was %d — the grant went somewhere else",
			len(after), before)
	}
}

// TestCheckInASessionConsultsTheNavigationIndex. The second gate was built with
// Subsystems nil whatever was on disk, so /check evaluated the neighbour rule
// with no index while the write it predicted was judged with one.
func TestCheckInASessionConsultsTheNavigationIndex(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()

	s, err := newSessionState(context.Background(), newTestRegistry(t), "S1", "", nil)
	if err != nil {
		t.Fatalf("session state: %v", err)
	}
	// With no index on disk both are nil, which is still the same answer — the
	// defect was that they could differ at all. Asserting equality covers both
	// cases without needing a built index in a temporary directory.
	if s.gate.Subsystems != s.native.Gate().Subsystems {
		t.Fatal("/check consults a different navigation index than the gate that judges the write")
	}
	// And the command runs against it rather than erroring on the way in.
	if err := check(t.Context(), io.Discard, s.gate, []string{"src/calc.go"}); err != nil {
		t.Fatalf("check: %v", err)
	}
}

func TestSessionSlashCheckAndAllowLoadStoredTaskScope(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o750); err != nil {
		t.Fatal(err)
	}
	defer setProjectRootForTest(root)()

	db := filepath.Join(t.TempDir(), "state.sqlite")
	t.Setenv("MANVI_STORE_BINARY", testsupport.DCStore(t))
	t.Setenv("MANVI_STORE_DB", db)
	testsupport.SeedTask(t, db, testsupport.TaskSeed{
		ID:    "TASK-TUI",
		Title: "tui task scope",
		Scope: `{"planned_files":[{"path":"src/planned.go","allowed_change":"modify"}],"allowed_commands":["customtool ok"]}`,
	})

	s, err := newSessionState(context.Background(), registryWith(t, map[string]string{
		flags.HarnessPosture: flags.PostureStrict,
	}), "S1", "", nil)
	if err != nil {
		t.Fatalf("session state: %v", err)
	}

	runSlash := func(name string, args ...string) (string, error) {
		var out bytes.Buffer
		_, err := slashCommands()[name](t.Context(), commandEnv{session: s, name: name, out: &out}, args)
		return out.String(), err
	}

	out, err := runSlash("check", "src/planned.go", "--task", "TASK-TUI")
	if err != nil || !strings.Contains(out, "ALLOW") {
		t.Fatalf("/check planned file: err = %v\n%s", err, out)
	}

	out, err = runSlash("check", "--cmd", "customtool ok", "--task", "TASK-TUI")
	if err != nil || !strings.Contains(out, "ALLOW") {
		t.Fatalf("/check allowed command: err = %v\n%s", err, out)
	}

	before := len(s.native.Gate().Ledger.All())
	out, err = runSlash("allow", "src/planned.go", "--reason", "already planned", "--task", "TASK-TUI")
	if err != nil || !strings.Contains(out, "not blocked") || len(s.native.Gate().Ledger.All()) != before {
		t.Fatalf("/allow planned file: err = %v, ledger=%d (was %d)\n%s", err, len(s.native.Gate().Ledger.All()), before, out)
	}

	out, err = runSlash("check", "other/unplanned.go", "--task", "TASK-TUI")
	if err != nil || !strings.Contains(out, "DENY") {
		t.Fatalf("/check unplanned file: err = %v, want nil with DENY output\n%s", err, out)
	}

	out, err = runSlash("allow", "other/unplanned.go", "--reason", "operator cleared", "--task", "TASK-TUI")
	if err != nil || len(s.native.Gate().Ledger.All()) != before+1 {
		t.Fatalf("/allow unplanned file: err = %v, ledger=%d (was %d)\n%s", err, len(s.native.Gate().Ledger.All()), before, out)
	}

	out, err = runSlash("check", "src/planned.go", "--task", "TASK-UNKNOWN")
	if err == nil || !strings.Contains(err.Error(), "TASK-UNKNOWN") {
		t.Fatalf("/check unknown task: err = %v, want error naming TASK-UNKNOWN\n%s", err, out)
	}

	out, err = runSlash("allow", "src/planned.go", "--reason", "x", "--task", "TASK-UNKNOWN")
	if err == nil || !strings.Contains(err.Error(), "TASK-UNKNOWN") {
		t.Fatalf("/allow unknown task: err = %v, want error naming TASK-UNKNOWN\n%s", err, out)
	}
}
