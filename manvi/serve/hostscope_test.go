package serve

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// A host that declares a task scope must be judged against it — and a refusal
// measured against a real scope must not be demoted by a posture whose stated
// reason is that no such scope exists.

func scopedServer(t *testing.T, posture Posture) *Server {
	t.Helper()
	return &Server{posture: posture, hardRules: true}
}

const (
	plannedFile   = "src/lib/agents/activity.ts"
	unplannedFile = "src/lib/stores/graphStore.ts"
)

func hostScope() *HostScope {
	return &HostScope{
		TaskID:       "TASK-42",
		PlannedFiles: []string{plannedFile},
	}
}

func TestDeclaredScopeReachesTheScopeRungs(t *testing.T) {
	s := scopedServer(t, PostureDevCouncil)

	in := s.evaluateHostWrite(t.TempDir(), plannedFile, dc.OpModify, false, hostScope())
	if in.Blocked() {
		t.Errorf("a planned file was refused: rule=%q reason=%q", in.Rule, in.Reason)
	}

	out := s.evaluateHostWrite(t.TempDir(), unplannedFile, dc.OpModify, false, hostScope())
	if out.Rule != policy.RuleUnplannedScope {
		t.Errorf("unplanned write: rule = %q, want %q", out.Rule, policy.RuleUnplannedScope)
	}
	if !out.Blocked() {
		t.Errorf("unplanned write was not blocked: action=%q", out.Action)
	}
}

// The regression this whole change exists to prevent.
func TestHostPostureDoesNotDemoteARealScopeViolation(t *testing.T) {
	s := scopedServer(t, PostureHost)

	d := s.evaluateHostWrite(t.TempDir(), unplannedFile, dc.OpModify, false, hostScope())

	if d.Rule != policy.RuleUnplannedScope {
		t.Fatalf("rule = %q, want %q", d.Rule, policy.RuleUnplannedScope)
	}
	if !d.Blocked() {
		t.Errorf(
			"a write outside the declared plan came back action=%q; "+
				"posture=host demoted a rung that had run and refused",
			d.Action,
		)
	}
	if d.Demoted != "" {
		t.Errorf(
			"Demoted = %q; the reason 'no task model in the embedding host' is "+
				"false once the host declares one",
			d.Demoted,
		)
	}
}

// ...and the behaviour for hosts that declare nothing is unchanged, which is
// what makes this additive rather than breaking.
func TestHostPostureStillDemotesWhenNoScopeIsDeclared(t *testing.T) {
	s := scopedServer(t, PostureHost)

	d := s.evaluateHostWrite(t.TempDir(), unplannedFile, dc.OpModify, false, nil)

	if d.Rule != policy.RuleNoTask {
		t.Fatalf("rule = %q, want %q", d.Rule, policy.RuleNoTask)
	}
	if d.Blocked() {
		t.Errorf("a host with no task model must still be let through: action=%q", d.Action)
	}
	if d.Demoted == "" {
		t.Error("the demotion must still be recorded, or the allow reads as clean")
	}
}

// A write that does not say whether the file exists — a shell redirection, or
// a host reporting no op — is still a write to a planned file, and the scope
// authorises it. HostScope used to stamp the operation itself onto the plan as
// AllowedChange "write", which the operation rung accepts only as create or
// modify, so every `echo x >> planned.ts` from a scoped host came back
// scope.operation — a refusal of the one file the task authorised.
func TestAnUnspecialisedWriteToAPlannedFileIsAllowed(t *testing.T) {
	s := scopedServer(t, PostureHost)
	for _, op := range []dc.Operation{dc.OpWrite, dc.OpCreate, dc.OpModify, dc.OpDelete} {
		d := s.evaluateHostWrite(t.TempDir(), plannedFile, op, false, hostScope())
		if d.Blocked() {
			t.Errorf("op %q on a planned file was refused: rule=%q reason=%q", op, d.Rule, d.Reason)
		}
	}
	// And the scope still bites for the same unspecialised write elsewhere.
	d := s.evaluateHostWrite(t.TempDir(), unplannedFile, dc.OpWrite, false, hostScope())
	if d.Rule != policy.RuleUnplannedScope || !d.Blocked() {
		t.Errorf("an unplanned write must stay refused: rule=%q action=%q", d.Rule, d.Action)
	}
}

func TestHardRulesAreNeverDemotedWithOrWithoutAScope(t *testing.T) {
	// The scope machinery must not have widened anything. A credential path is
	// Hard, and no scope, posture or grant clears one.
	for _, name := range []string{"with scope", "without scope"} {
		var scope *HostScope
		if name == "with scope" {
			scope = &HostScope{TaskID: "TASK-42", PlannedFiles: []string{".env"}}
		}
		s := scopedServer(t, PostureHost)
		d := s.evaluateHostWrite(t.TempDir(), ".env", dc.OpModify, false, scope)
		if !d.Blocked() {
			t.Errorf("%s: writing .env was allowed (rule=%q)", name, d.Rule)
		}
		if d.Severity != policy.Hard {
			t.Errorf("%s: severity = %q, want hard", name, d.Severity)
		}
	}
}

func TestForbiddenChangesAreHonoured(t *testing.T) {
	s := scopedServer(t, PostureDevCouncil)
	scope := &HostScope{
		TaskID:           "TASK-42",
		PlannedFiles:     []string{plannedFile},
		ForbiddenChanges: []string{plannedFile},
	}
	d := s.evaluateHostWrite(t.TempDir(), plannedFile, dc.OpModify, false, scope)
	if d.Rule != policy.RuleForbiddenChange {
		t.Errorf("rule = %q, want %q — forbidden must outrank planned", d.Rule, policy.RuleForbiddenChange)
	}
}

func TestAScopeWithNoFilesAuthorisesNothing(t *testing.T) {
	// The fail-closed reading. An empty planned list is a real value: the task
	// authorises no file, so every write is unplanned. Treating it as "no
	// scope" would silently re-enable the demotion.
	s := scopedServer(t, PostureHost)
	d := s.evaluateHostWrite(t.TempDir(), plannedFile, dc.OpModify, false, &HostScope{TaskID: "TASK-42"})
	if !d.Blocked() {
		t.Errorf("an empty plan authorised a write: rule=%q action=%q", d.Rule, d.Action)
	}
}

func TestTheDecisionNamesTheTaskItWasMeasuredAgainst(t *testing.T) {
	// An audit must be able to trace a verdict to the task, not to a
	// placeholder that every host shares.
	s := scopedServer(t, PostureDevCouncil)
	d := s.evaluateHostWrite(t.TempDir(), unplannedFile, dc.OpModify, false, hostScope())
	if d.TaskID != "TASK-42" {
		t.Errorf("TaskID = %q, want TASK-42", d.TaskID)
	}
}

func TestAnIdlessScopeStillNamesSomething(t *testing.T) {
	s := scopedServer(t, PostureDevCouncil)
	d := s.evaluateHostWrite(t.TempDir(), unplannedFile, dc.OpModify, false, &HostScope{})
	if d.TaskID != hostScopeID {
		t.Errorf("TaskID = %q, want the %q placeholder", d.TaskID, hostScopeID)
	}
}

// The same-directory rung is operator posture, not something a declared scope
// switches on. Deriving it from "a scope was declared" would widen what every
// task authorises the moment a host started sending one.
func TestSameDirRungFollowsTheOperatorFlagNotTheScope(t *testing.T) {
	scope := &HostScope{TaskID: "TASK-42", PlannedFiles: []string{"src/planned.ts"}}
	sibling := "src/unplanned.ts" // same directory as the planned file

	off := &Server{posture: PostureDevCouncil, hardRules: true, allowNeighbors: true, allowSameDir: false}
	d := off.evaluateHostWrite(t.TempDir(), sibling, dc.OpModify, false, scope)
	if !d.Blocked() {
		t.Errorf("same_dir=false: sibling write allowed (rule=%q)", d.Rule)
	}
	if !containsDegraded(d, "scope.same_dir.disabled") {
		t.Errorf("same_dir=false: degradation not recorded: %v", d.Degraded)
	}

	on := &Server{posture: PostureDevCouncil, hardRules: true, allowNeighbors: true, allowSameDir: true}
	d = on.evaluateHostWrite(t.TempDir(), sibling, dc.OpModify, false, scope)
	if d.Blocked() {
		t.Errorf("same_dir=true: sibling write refused (rule=%q)", d.Rule)
	}
	if len(d.Degraded) == 0 {
		t.Error("an allow reached by proximity must stay degraded, never read as fully checked")
	}
}

// A file in a different directory is outside the plan whatever the same-dir
// flag says: proximity cannot reach it.
func TestADistantFileIsUnplannedEvenWithSameDirOn(t *testing.T) {
	s := &Server{posture: PostureDevCouncil, hardRules: true, allowNeighbors: true, allowSameDir: true}
	scope := &HostScope{TaskID: "TASK-42", PlannedFiles: []string{"src/planned.ts"}}
	d := s.evaluateHostWrite(t.TempDir(), "docs/elsewhere.md", dc.OpModify, false, scope)
	if d.Rule != policy.RuleUnplannedScope || !d.Blocked() {
		t.Errorf("rule=%q action=%q, want scope.unplanned/deny", d.Rule, d.Action)
	}
}

func containsDegraded(d policy.Decision, want string) bool {
	for _, g := range d.Degraded {
		if g == want {
			return true
		}
	}
	return false
}

func TestPolicyCheckFileUsesCodeGraphSubsystems(t *testing.T) {
	root := t.TempDir()
	graphPath := filepath.Join(root, ".devcouncil", "graph", "code_graph.json")
	if err := os.MkdirAll(filepath.Dir(graphPath), 0o750); err != nil {
		t.Fatal(err)
	}
	// Two files in different directories placed into adjacent subsystems via code_graph.json.
	graphJSON := `{
		"schema_version": 2,
		"nodes": [
			{"id": "a", "path": "pkg/a/planned.go", "area": "pkg/a", "kind": "function"},
			{"id": "b", "path": "pkg/b/neighbor.go", "area": "pkg/b", "kind": "function"},
			{"id": "c", "path": "unrelated/far.go", "area": "unrelated", "kind": "function"}
		],
		"edges": [
			{"source": "a", "target": "b", "kind": "calls", "confidence": "extracted"}
		]
	}`
	if err := os.WriteFile(graphPath, []byte(graphJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	pool := NewWarmDevmapPool("devmap")
	t.Cleanup(func() { _ = pool.Close() })
	s := New(&os.File{}, Options{
		Posture:        PostureDevCouncil,
		HardRules:      true,
		AllowNeighbors: true,
		AllowSameDir:   false,
		Subsystems:     pool.SubsystemsForRoot,
	})
	scope := &HostScope{TaskID: "TASK-99", PlannedFiles: []string{"pkg/a/planned.go"}}

	// Neighbor in the same connected subsystem (different directory) is allowed without repo_map.unavailable!
	d := s.evaluateHostWrite(root, "pkg/b/neighbor.go", dc.OpModify, false, scope)
	if d.Blocked() {
		t.Fatalf("subsystem neighbor was blocked: rule=%q reason=%q degraded=%v", d.Rule, d.Reason, d.Degraded)
	}
	if containsDegraded(d, "repo_map.unavailable") {
		t.Fatalf("neighbor decision unexpectedly reported repo_map.unavailable: %v", d.Degraded)
	}

	// Unrelated file outside the subsystem is still blocked.
	far := s.evaluateHostWrite(root, "unrelated/far.go", dc.OpModify, false, scope)
	if !far.Blocked() || far.Rule != policy.RuleUnplannedScope {
		t.Fatalf("unrelated file: rule=%q action=%q, want deny/%q", far.Rule, far.Action, policy.RuleUnplannedScope)
	}
}
