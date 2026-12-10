package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func profileTestRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry(bus.New())
	mustReg := func(tool Tool) {
		t.Helper()
		tool.Handler = func(context.Context, Call) Result { return Result{Text: "ok"} }
		if err := r.Register(tool); err != nil {
			t.Fatalf("Register(%s): %v", tool.Schema.Name, err)
		}
	}

	mustReg(Tool{Schema: llm.ToolSchema{Name: "m_read"}, Group: GroupCore, ReadOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "z_write"}, Group: GroupCore})
	mustReg(Tool{Schema: llm.ToolSchema{Name: SearchToolName}, Group: GroupCore, ReadOnly: true, DynamicOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: ActivateToolName}, Group: GroupCore, ReadOnly: true, DynamicOnly: true})
	// Extended tool marked GroupCore to verify the old !Extended || GroupCore leak is fixed.
	mustReg(Tool{Schema: llm.ToolSchema{Name: "a_core_extended"}, Group: GroupCore, Extended: true})
	// Extended tools whose names sort BEFORE the bootstrap tools ("a_...", "b_...") to prove
	// ActiveSchemas appends them rather than reshuffling the bootstrap prefix.
	mustReg(Tool{Schema: llm.ToolSchema{Name: "a_git_status"}, Group: GroupGit, Extended: true, ReadOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "b_git_commit"}, Group: GroupGit, Extended: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "a_nav_graph"}, Group: GroupNav, Extended: true, ReadOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "a_sub_spawn"}, Group: GroupSubagent, Extended: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "a_art_write"}, Group: GroupArtifact, Extended: true})
	return r
}

func schemaNamesOf(schemas []llm.ToolSchema) []string {
	out := make([]string, len(schemas))
	for i, s := range schemas {
		out[i] = s.Name
	}
	return out
}

func TestInitialActivePredicateDoesNotLeakExtendedCoreTools(t *testing.T) {
	r := profileTestRegistry(t)
	r.SyncToolProfile(ProfileMinimal)

	got := schemaNamesOf(r.ActiveSchemas())
	want := []string{ActivateToolName, SearchToolName, "m_read", "z_write"}
	if !slices.Equal(got, want) {
		t.Fatalf("minimal initial schemas = %v, want %v", got, want)
	}

	// Registering another Extended tool in GroupCore while dynamic mode is on must not activate it.
	if err := r.Register(Tool{
		Schema:   llm.ToolSchema{Name: "late_core_extended"},
		Group:    GroupCore,
		Extended: true,
		Handler:  func(context.Context, Call) Result { return Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(schemaNamesOf(r.ActiveSchemas()), "late_core_extended") {
		t.Fatal("late extended tool in GroupCore leaked into active set")
	}
}

func TestActiveSchemasPreservesBootstrapPrefixBytesOnActivation(t *testing.T) {
	r := profileTestRegistry(t)
	r.SyncToolProfile(ProfileMinimal)

	before := r.ActiveSchemas()
	beforeBytes, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}

	// Activate subagent first, then git (whose names sort alphabetically earlier than bootstrap).
	if _, err := r.Activate(GroupSubagent); err != nil {
		t.Fatal(err)
	}
	afterSub := r.ActiveSchemas()
	afterSubPrefixBytes, err := json.Marshal(afterSub[:len(before)])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterSubPrefixBytes) {
		t.Fatalf("bootstrap prefix bytes changed after activating subagent:\n before: %s\n after:  %s", beforeBytes, afterSubPrefixBytes)
	}

	afterSubBytes, err := json.Marshal(afterSub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Activate(GroupGit); err != nil {
		t.Fatal(err)
	}
	afterGit := r.ActiveSchemas()
	afterGitPrefixBytes, err := json.Marshal(afterGit[:len(afterSub)])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterSubBytes, afterGitPrefixBytes) {
		t.Fatalf("earlier schemas shifted after activating git:\n before: %s\n after:  %s", afterSubBytes, afterGitPrefixBytes)
	}

	wantOrder := []string{
		ActivateToolName, SearchToolName, "m_read", "z_write",
		"a_sub_spawn",
		"a_git_status", "b_git_commit",
	}
	if got := schemaNamesOf(afterGit); !slices.Equal(got, wantOrder) {
		t.Fatalf("active schema order = %v, want %v", got, wantOrder)
	}
}

func TestSyncToolProfileIsIdempotentAndHandlesMidSessionSwitches(t *testing.T) {
	r := profileTestRegistry(t)
	r.SetTurn(1)
	r.SyncToolProfile(ProfileMinimal)

	if _, err := r.Activate(GroupSubagent); err != nil {
		t.Fatal(err)
	}
	// Re-syncing minimal on turn 2 must preserve activated tools.
	r.SetTurn(2)
	r.SyncToolProfile(ProfileMinimal)
	if !slices.Contains(schemaNamesOf(r.ActiveSchemas()), "a_sub_spawn") {
		t.Fatal("SyncToolProfile(minimal) wiped previously activated subagent tool")
	}

	// Switching to standard adds git and nav without dropping subagent.
	r.SyncToolProfile(ProfileStandard)
	names := schemaNamesOf(r.ActiveSchemas())
	for _, want := range []string{"a_sub_spawn", "a_git_status", "a_nav_graph", ActivateToolName, SearchToolName} {
		if !slices.Contains(names, want) {
			t.Errorf("standard profile missing %q: %v", want, names)
		}
	}

	// Switching to full disables dynamic mode and removes discovery tools.
	r.SyncToolProfile(ProfileFull)
	if r.IsDynamic() {
		t.Fatal("ProfileFull kept dynamic mode enabled")
	}
	fullNames := schemaNamesOf(r.ActiveSchemas())
	if slices.Contains(fullNames, SearchToolName) || slices.Contains(fullNames, ActivateToolName) {
		t.Fatalf("ProfileFull must omit discovery tools, got %v", fullNames)
	}
	if !slices.Contains(fullNames, "a_art_write") || !slices.Contains(fullNames, "a_core_extended") {
		t.Fatalf("ProfileFull missing extended tools: %v", fullNames)
	}

	// Switching back to minimal re-enables dynamic mode and discovery tools.
	r.SyncToolProfile(ProfileMinimal)
	if !r.IsDynamic() {
		t.Fatal("switching back to minimal did not re-enable dynamic mode")
	}
	backNames := schemaNamesOf(r.ActiveSchemas())
	if !slices.Contains(backNames, SearchToolName) || !slices.Contains(backNames, ActivateToolName) {
		t.Fatalf("switching back to minimal did not restore discovery tools: %v", backNames)
	}
}

func TestEvictIdleDeactivatesUnusedExtendedGroupsAndAllowsReactivation(t *testing.T) {
	r := profileTestRegistry(t)
	var events []ActivationEvent
	r.OnActivationChange(func(ev ActivationEvent) {
		events = append(events, ev)
	})

	r.SetTurn(1)
	r.SyncToolProfile(ProfileMinimal)
	if _, err := r.Activate(GroupNav, GroupSubagent); err != nil {
		t.Fatal(err)
	}

	// Turn 3: use nav tool so nav stays fresh, subagent stays at lastUsed=1.
	r.SetTurn(3)
	res, err := r.Run(context.Background(), Call{ID: "c1", Name: "a_nav_graph"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.IsError {
		t.Fatalf("nav tool failed: %s", res.Text)
	}

	// Turn 4 with idleWindow=3: subagent age is 4-1=3 (not past window yet).
	if evicted := r.EvictIdle(4, 3); len(evicted) != 0 {
		t.Fatalf("evicted too early at turn 4: %v", evicted)
	}

	// Turn 5 with idleWindow=3: subagent age is 5-1=4 > 3 -> evicted; nav age is 5-3=2 <= 3 -> kept.
	evicted := r.EvictIdle(5, 3)
	if !slices.Equal(evicted, []string{"a_sub_spawn"}) {
		t.Fatalf("evicted = %v, want [a_sub_spawn]", evicted)
	}
	names := schemaNamesOf(r.ActiveSchemas())
	if slices.Contains(names, "a_sub_spawn") {
		t.Fatalf("evicted tool still in ActiveSchemas: %v", names)
	}
	if !slices.Contains(names, "a_nav_graph") {
		t.Fatalf("recently used nav tool was wrongly evicted: %v", names)
	}
	// Bootstrap tools must never be evicted.
	for _, boot := range []string{ActivateToolName, SearchToolName, "m_read", "z_write"} {
		if !slices.Contains(names, boot) {
			t.Fatalf("bootstrap tool %q was evicted", boot)
		}
	}

	// Evicted group can be re-activated on demand.
	if _, err := r.Activate(GroupSubagent); err != nil {
		t.Fatalf("re-activating evicted group failed: %v", err)
	}
	if !slices.Contains(schemaNamesOf(r.ActiveSchemas()), "a_sub_spawn") {
		t.Fatal("re-activated tool missing from ActiveSchemas")
	}

	// Verify activation/deactivation observer recorded activate, idle eviction, and re-activate.
	if len(events) != 3 || !events[0].Activated || events[1].Activated || events[1].Reason != "idle" || !events[2].Activated {
		t.Fatalf("unexpected observer events: %+v", events)
	}
}
