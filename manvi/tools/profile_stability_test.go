package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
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
	mustReg(Tool{Schema: llm.ToolSchema{Name: SearchToolName}, Group: GroupCore, ReadOnly: true, Discovery: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: ActivateToolName}, Group: GroupCore, ReadOnly: true, Discovery: true})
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

	// Registering an Extended tool in GroupCore while dynamic mode is on must be rejected
	// and never leak into ActiveSchemas or ExtendedGroups.
	if err := r.Register(Tool{
		Schema:   llm.ToolSchema{Name: "late_core_extended"},
		Group:    GroupCore,
		Extended: true,
		Handler:  func(context.Context, Call) Result { return Result{Text: "ok"} },
	}); err == nil {
		t.Fatal("Register accepted late extended tool in GroupCore, want error")
	}
	if slices.Contains(schemaNamesOf(r.ActiveSchemas()), "late_core_extended") {
		t.Fatal("rejected extended tool in GroupCore leaked into active set")
	}
	if slices.Contains(r.ExtendedGroups(), GroupCore) {
		t.Fatalf("ExtendedGroups() leaked %q: %v", GroupCore, r.ExtendedGroups())
	}

	// Registering a late Extended tool in a non-core group while dynamic mode is on must not activate it.
	if err := r.Register(Tool{
		Schema:   llm.ToolSchema{Name: "late_task_extended"},
		Group:    GroupTask,
		Extended: true,
		Handler:  func(context.Context, Call) Result { return Result{Text: "ok"} },
	}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(schemaNamesOf(r.ActiveSchemas()), "late_task_extended") {
		t.Fatal("late extended tool in GroupTask leaked into active set")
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

	t.Run("with_batch_tool_and_batchable_tools", func(t *testing.T) {
		reg := NewRegistry(bus.New())
		noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
		for _, tl := range []Tool{
			{Schema: llm.ToolSchema{Name: "m_read", Description: "Read a file."}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "z_write", Description: "Write a file."}, Group: GroupCore, Handler: noop},
			{Schema: llm.ToolSchema{Name: SearchToolName, Description: "Search tools."}, Group: GroupCore, ReadOnly: true, Discovery: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: ActivateToolName, Description: "Activate tools."}, Group: GroupCore, ReadOnly: true, Discovery: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "a_git_status", Description: "Git status."}, Group: GroupGit, Extended: true, ReadOnly: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "a_nav_graph", Description: "Graph query."}, Group: GroupNav, Extended: true, ReadOnly: true, Batchable: true, Handler: noop},
			BatchTool("m_read", "a_git_status", "a_nav_graph"),
		} {
			if err := reg.Register(tl); err != nil {
				t.Fatalf("Register(%s): %v", tl.Schema.Name, err)
			}
		}
		reg.SyncToolProfile(ProfileMinimal)

		initSchemas := reg.ActiveSchemas()
		initBytes, err := json.Marshal(initSchemas)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := reg.Activate(GroupGit); err != nil {
			t.Fatal(err)
		}
		afterGitSchemas := reg.ActiveSchemas()
		afterGitPrefix, err := json.Marshal(afterGitSchemas[:len(initSchemas)])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(initBytes, afterGitPrefix) {
			t.Fatalf("bootstrap prefix bytes with BatchTool changed after activating git:\n before: %s\n after:  %s", initBytes, afterGitPrefix)
		}

		afterGitAllBytes, err := json.Marshal(afterGitSchemas)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := reg.Activate(GroupNav); err != nil {
			t.Fatal(err)
		}
		afterNavSchemas := reg.ActiveSchemas()
		afterNavPrefix, err := json.Marshal(afterNavSchemas[:len(afterGitSchemas)])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterGitAllBytes, afterNavPrefix) {
			t.Fatalf("prefix bytes with BatchTool changed after activating nav:\n before: %s\n after:  %s", afterGitAllBytes, afterNavPrefix)
		}
	})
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
	if !slices.Contains(fullNames, "a_art_write") || !slices.Contains(fullNames, "a_sub_spawn") {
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
	res := r.Run(context.Background(), Call{ID: "c1", Name: "a_nav_graph"})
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

func TestDynamicActiveSchemasProjectGenericBatchAndPerToolMarkers(t *testing.T) {
	r := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	allBatchable := []string{
		"devcouncil_read_file",
		"devcouncil_git_status",
		"devcouncil_code",
		"devcouncil_graph_query",
	}
	for _, tl := range []Tool{
		{Schema: llm.ToolSchema{Name: "devcouncil_read_file", Description: "Read a file."}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_write_file", Description: "Write a file."}, Group: GroupCore, Handler: noop},
		{Schema: llm.ToolSchema{Name: SearchToolName, Description: "Search tools."}, Group: GroupCore, ReadOnly: true, Discovery: true, DynamicOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: ActivateToolName, Description: "Activate tools."}, Group: GroupCore, ReadOnly: true, Discovery: true, DynamicOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_git_status", Description: "Git status."}, Group: GroupGit, Extended: true, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_code", Description: "Code nav."}, Group: GroupNav, Extended: true, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_graph_query", Description: "Legacy graph query."}, Group: GroupNavLegacy, Extended: true, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_spawn_subagent", Description: "Spawn subagent."}, Group: GroupSubagent, Extended: true, Handler: noop},
		BatchTool(allBatchable...),
	} {
		if err := r.Register(tl); err != nil {
			t.Fatalf("Register(%s): %v", tl.Schema.Name, err)
		}
	}

	assertDynamicProjection := func(t *testing.T, label string, schemas []llm.ToolSchema) string {
		t.Helper()
		var batchDesc string
		for _, s := range schemas {
			if s.Name == BatchToolName {
				batchDesc = s.Description
				for _, toolName := range allBatchable {
					if strings.Contains(batchDesc, toolName) {
						t.Errorf("%s: dynamic %s description named individual tool %q:\n%s", label, BatchToolName, toolName, batchDesc)
					}
				}
				if !strings.Contains(strings.ToLower(batchDesc), "batchable") {
					t.Errorf("%s: dynamic %s description did not state tools marked batchable may run:\n%s", label, BatchToolName, batchDesc)
				}
				continue
			}
			isBatchable := r.Batchable(s.Name)
			hasMarker := strings.Contains(s.Description, BatchableSchemaMarker)
			if isBatchable && !hasMarker {
				t.Errorf("%s: batchable tool %q missing marker %q: %q", label, s.Name, BatchableSchemaMarker, s.Description)
			}
			if !isBatchable && hasMarker {
				t.Errorf("%s: non-batchable tool %q unexpectedly carried marker %q: %q", label, s.Name, BatchableSchemaMarker, s.Description)
			}
		}
		if batchDesc == "" {
			t.Fatalf("%s: %s schema missing", label, BatchToolName)
		}
		return batchDesc
	}

	// ProfileMinimal: only core tools active.
	r.SyncToolProfile(ProfileMinimal)
	minBatch := assertDynamicProjection(t, "ProfileMinimal ActiveSchemas", r.ActiveSchemas())
	minROBatch := assertDynamicProjection(t, "ProfileMinimal ActiveReadOnlySchemas", r.ActiveReadOnlySchemas())
	if minBatch != minROBatch {
		t.Fatalf("dynamic batch description differed between ActiveSchemas and ActiveReadOnlySchemas:\n%s\nvs\n%s", minBatch, minROBatch)
	}

	// ProfileStandard: GroupGit and GroupNav pre-activated, GroupNavLegacy still inactive.
	r.SyncToolProfile(ProfileStandard)
	stdSchemas := r.ActiveSchemas()
	stdBatch := assertDynamicProjection(t, "ProfileStandard ActiveSchemas", stdSchemas)
	if stdBatch != minBatch {
		t.Fatalf("batch description changed between ProfileMinimal and ProfileStandard")
	}
	if slices.Contains(schemaNamesOf(stdSchemas), "devcouncil_graph_query") {
		t.Fatalf("ProfileStandard unexpectedly included inactive GroupNavLegacy tool")
	}

	// Mid-session activation of GroupNavLegacy appends marked schema without changing batch description.
	if _, err := r.Activate(GroupNavLegacy); err != nil {
		t.Fatal(err)
	}
	postSchemas := r.ActiveSchemas()
	postBatch := assertDynamicProjection(t, "Post-activation ActiveSchemas", postSchemas)
	if postBatch != minBatch {
		t.Fatalf("batch description changed after activating GroupNavLegacy")
	}
	assertDynamicProjection(t, "Post-activation ActiveReadOnlySchemas", r.ActiveReadOnlySchemas())
	if !slices.Contains(schemaNamesOf(postSchemas), "devcouncil_graph_query") {
		t.Fatalf("post-activation ActiveSchemas missing devcouncil_graph_query")
	}

	// Core-only views in dynamic mode keep explicit projected tool lists and omit per-tool markers.
	for _, tc := range []struct {
		label   string
		schemas []llm.ToolSchema
	}{
		{"ActiveCoreSchemas", r.ActiveCoreSchemas()},
		{"ActiveCoreReadOnlySchemas", r.ActiveCoreReadOnlySchemas()},
		{"CoreSchemas", r.CoreSchemas()},
		{"CoreReadOnlySchemas", r.CoreReadOnlySchemas()},
	} {
		for _, s := range tc.schemas {
			if s.Name == BatchToolName {
				if !strings.Contains(s.Description, "devcouncil_read_file") {
					t.Errorf("%s: batch description missing core tool devcouncil_read_file:\n%s", tc.label, s.Description)
				}
				if strings.Contains(s.Description, "devcouncil_graph_query") {
					t.Errorf("%s: batch description leaked extended tool devcouncil_graph_query:\n%s", tc.label, s.Description)
				}
			} else if strings.Contains(s.Description, BatchableSchemaMarker) {
				t.Errorf("%s: core-only schema %q unexpectedly carried dynamic marker: %q", tc.label, s.Name, s.Description)
			}
		}
	}

	// Stored Tool.Schema.Description in Schemas() must never be mutated.
	for _, s := range r.Schemas() {
		if s.Name == BatchToolName {
			for _, toolName := range allBatchable {
				if !strings.Contains(s.Description, toolName) {
					t.Errorf("Schemas() batch description was mutated (missing %q):\n%s", toolName, s.Description)
				}
			}
		} else if strings.Contains(s.Description, BatchableSchemaMarker) {
			t.Errorf("Schemas() stored description for %q was mutated with dynamic marker: %q", s.Name, s.Description)
		}
	}

	// Non-dynamic ProfileFull returns explicit registered descriptions with no dynamic markers.
	r.SyncToolProfile(ProfileFull)
	for _, s := range r.ActiveSchemas() {
		if s.Name == BatchToolName {
			if !strings.Contains(s.Description, "devcouncil_graph_query") {
				t.Errorf("ProfileFull ActiveSchemas lost explicit batch enumeration:\n%s", s.Description)
			}
		} else if strings.Contains(s.Description, BatchableSchemaMarker) {
			t.Errorf("ProfileFull ActiveSchemas unexpectedly carried dynamic marker on %q: %q", s.Name, s.Description)
		}
	}
}

func TestInactiveReadOnlyNoteFiltersWritableTools(t *testing.T) {
	r := profileTestRegistry(t)
	r.SyncToolProfile(ProfileMinimal)

	// Inactive ReadOnly tool: both InactiveNote and InactiveReadOnlyNote return the hint.
	note, ok := r.InactiveNote("a_git_status")
	if !ok || !strings.Contains(note, GroupGit) || !strings.Contains(note, ActivateToolName) {
		t.Fatalf("InactiveNote(a_git_status) = (%q, %v), want activation hint", note, ok)
	}
	roNote, ok := r.InactiveReadOnlyNote("a_git_status")
	if !ok || roNote != note {
		t.Fatalf("InactiveReadOnlyNote(a_git_status) = (%q, %v), want %q", roNote, ok, note)
	}

	// Inactive writable tool: InactiveNote returns hint, InactiveReadOnlyNote returns false.
	writeNote, ok := r.InactiveNote("b_git_commit")
	if !ok || !strings.Contains(writeNote, GroupGit) {
		t.Fatalf("InactiveNote(b_git_commit) = (%q, %v), want activation hint", writeNote, ok)
	}
	if got, ok := r.InactiveReadOnlyNote("b_git_commit"); ok || got != "" {
		t.Fatalf("InactiveReadOnlyNote(b_git_commit) = (%q, %v), want (\"\", false)", got, ok)
	}

	// Active ReadOnly tool: neither returns an inactive note.
	if got, ok := r.InactiveReadOnlyNote("m_read"); ok || got != "" {
		t.Fatalf("InactiveReadOnlyNote(m_read) = (%q, %v), want (\"\", false)", got, ok)
	}

	// Non-dynamic mode: neither returns an inactive note.
	r.SetDynamicMode(false)
	if got, ok := r.InactiveReadOnlyNote("a_git_status"); ok || got != "" {
		t.Fatalf("InactiveReadOnlyNote(a_git_status) with dynamic off = (%q, %v), want (\"\", false)", got, ok)
	}
}
