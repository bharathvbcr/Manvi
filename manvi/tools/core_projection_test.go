package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestDynamicOnlyToolsExcludedWhenDynamicOffOrCoreOnly(t *testing.T) {
	r := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	for _, tl := range []Tool{
		{Schema: llm.ToolSchema{Name: "devcouncil_read_file"}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_write_file"}, Group: GroupCore, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_search_tools"}, Group: GroupCore, ReadOnly: true, DynamicOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: ActivateToolName}, Group: GroupCore, ReadOnly: true, DynamicOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "mcp_list_tools"}, Group: GroupMCP, ReadOnly: true, Extended: true, Handler: noop},
	} {
		if err := r.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	// Schemas() returns the full catalogue (used by `manvi tools` and doc counts).
	if got := names(r.Schemas()); !got["devcouncil_search_tools"] || !got[ActivateToolName] {
		t.Fatalf("Schemas() dropped discovery tools from full catalogue: %v", got)
	}

	// Dynamic mode OFF: ActiveSchemas, ActiveReadOnlySchemas, CoreSchemas, CoreReadOnlySchemas omit DynamicOnly.
	for _, tc := range []struct {
		label   string
		schemas []llm.ToolSchema
	}{
		{"ActiveSchemas (static)", r.ActiveSchemas()},
		{"ActiveReadOnlySchemas (static)", r.ActiveReadOnlySchemas()},
		{"CoreSchemas (static)", r.CoreSchemas()},
		{"CoreReadOnlySchemas (static)", r.CoreReadOnlySchemas()},
		{"ActiveCoreSchemas (static)", r.ActiveCoreSchemas()},
		{"ActiveCoreReadOnlySchemas (static)", r.ActiveCoreReadOnlySchemas()},
	} {
		got := names(tc.schemas)
		if got["devcouncil_search_tools"] || got[ActivateToolName] {
			t.Errorf("%s included DynamicOnly tools when dynamic mode is off: %v", tc.label, got)
		}
	}

	// Dynamic mode ON: ActiveSchemas includes DynamicOnly; ActiveCoreSchemas still omits them.
	r.EnableDynamic()
	if got := names(r.ActiveSchemas()); !got["devcouncil_search_tools"] || !got[ActivateToolName] {
		t.Fatalf("ActiveSchemas() under dynamic mode missing discovery tools: %v", got)
	}
	if got := names(r.ActiveCoreSchemas()); got["devcouncil_search_tools"] || got[ActivateToolName] || got["mcp_list_tools"] {
		t.Errorf("ActiveCoreSchemas() under dynamic mode leaked DynamicOnly or Extended tools: %v", got)
	}
	if got := names(r.ActiveCoreReadOnlySchemas()); got["devcouncil_search_tools"] || got[ActivateToolName] || got["mcp_list_tools"] {
		t.Errorf("ActiveCoreReadOnlySchemas() under dynamic mode leaked DynamicOnly or Extended tools: %v", got)
	}

	// Disabling dynamic mode resets ActiveSchemas to omit DynamicOnly again.
	r.SetDynamicMode(false)
	if r.IsDynamic() {
		t.Fatal("SetDynamicMode(false) did not disable dynamic mode")
	}
	if got := names(r.ActiveSchemas()); got["devcouncil_search_tools"] || got[ActivateToolName] {
		t.Errorf("ActiveSchemas() after SetDynamicMode(false) still included DynamicOnly tools: %v", got)
	}
}

func TestCoreSchemasProjectBatchDescriptionDeterministically(t *testing.T) {
	r := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	for _, tl := range []Tool{
		{Schema: llm.ToolSchema{Name: "devcouncil_read_file"}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_grep"}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_graph_query"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_code_dead"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_graph_context"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		BatchTool("devcouncil_read_file", "devcouncil_grep", "devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"),
	} {
		if err := r.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	findDesc := func(schemas []llm.ToolSchema, name string) string {
		for _, s := range schemas {
			if s.Name == name {
				return s.Description
			}
		}
		t.Fatalf("schema %q not found", name)
		return ""
	}

	core := r.CoreSchemas()
	batchCore := findDesc(core, BatchToolName)

	// Sorted, core-only lookups must appear; Extended lookups must not.
	const wantSorted = "devcouncil_grep, devcouncil_read_file"
	if !strings.Contains(batchCore, wantSorted) {
		t.Errorf("core batch description did not contain sorted core lookups %q:\n%s", wantSorted, batchCore)
	}
	for _, ext := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
		if strings.Contains(batchCore, ext) {
			t.Errorf("core batch description still advertised Extended tool %q:\n%s", ext, batchCore)
		}
	}

	// Deterministic across repeated calls.
	core2 := r.CoreSchemas()
	if findDesc(core2, BatchToolName) != batchCore {
		t.Error("core container schema projection was not deterministic across calls")
	}

	// Non-core Schemas() must remain unmutated and still include extended batchable tools.
	full := r.Schemas()
	if !strings.Contains(findDesc(full, BatchToolName), "devcouncil_graph_query") {
		t.Error("CoreSchemas mutated the registered BatchTool description")
	}
}

func TestCoreSchemasWithPinnedRespectsFiltersAndProjectsBatch(t *testing.T) {
	r := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	for _, tl := range []Tool{
		{Schema: llm.ToolSchema{Name: "devcouncil_read_file"}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_write_file"}, Group: GroupCore, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_search_tools"}, Group: GroupCore, ReadOnly: true, DynamicOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "mcp_call_tool"}, Group: GroupMCP, Extended: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "ext_readonly_batch"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "extra_git"}, Group: GroupGit, Extended: true, Batchable: true, Handler: noop},
		BatchTool("devcouncil_read_file", "ext_readonly_batch", "extra_git"),
	} {
		if err := r.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	findDesc := func(schemas []llm.ToolSchema, name string) string {
		for _, s := range schemas {
			if s.Name == name {
				return s.Description
			}
		}
		t.Fatalf("schema %q not found", name)
		return ""
	}

	// Static mode: pinned extended tools are retained; unrelated extended and
	// DynamicOnly tools stay excluded; batch container projects pinned batchable tools.
	gotStatic := r.CoreSchemasWithPinned([]string{"mcp_call_tool", "ext_readonly_batch", "devcouncil_search_tools"})
	gotStaticNames := names(gotStatic)
	for _, want := range []string{"devcouncil_read_file", "devcouncil_write_file", "mcp_call_tool", "ext_readonly_batch", BatchToolName} {
		if !gotStaticNames[want] {
			t.Errorf("CoreSchemasWithPinned missing %q: %v", want, gotStaticNames)
		}
	}
	if gotStaticNames["extra_git"] {
		t.Errorf("CoreSchemasWithPinned leaked unrelated extended tool extra_git: %v", gotStaticNames)
	}
	if gotStaticNames["devcouncil_search_tools"] {
		t.Errorf("CoreSchemasWithPinned leaked DynamicOnly tool in static mode: %v", gotStaticNames)
	}
	batchDesc := findDesc(gotStatic, BatchToolName)
	if !strings.Contains(batchDesc, "devcouncil_read_file, ext_readonly_batch") {
		t.Errorf("expected batch description to advertise core + pinned batchable tools, got:\n%s", batchDesc)
	}
	if strings.Contains(batchDesc, "extra_git") {
		t.Errorf("batch description leaked unpinned extended tool extra_git:\n%s", batchDesc)
	}

	// ReadOnly filter must never be bypassed by pinning a writable extended tool.
	gotRO := names(r.CoreReadOnlySchemasWithPinned([]string{"mcp_call_tool", "ext_readonly_batch"}))
	if gotRO["mcp_call_tool"] {
		t.Errorf("CoreReadOnlySchemasWithPinned bypassed ReadOnly for writable pinned tool mcp_call_tool: %v", gotRO)
	}
	if !gotRO["ext_readonly_batch"] {
		t.Errorf("CoreReadOnlySchemasWithPinned dropped read-only pinned tool ext_readonly_batch: %v", gotRO)
	}

	// Dynamic mode: inactive extended tools cannot be bypassed by pinning, while
	// explicitly active extended and active DynamicOnly tools are retained when pinned.
	r.EnableDynamic()
	gotDynInactive := names(r.ActiveCoreSchemasWithPinned([]string{"mcp_call_tool"}))
	if gotDynInactive["mcp_call_tool"] {
		t.Errorf("ActiveCoreSchemasWithPinned bypassed dynamic-mode inactive filter for mcp_call_tool: %v", gotDynInactive)
	}
	if gotDynInactive["devcouncil_search_tools"] {
		t.Errorf("ActiveCoreSchemasWithPinned included unpinned DynamicOnly tool: %v", gotDynInactive)
	}

	if _, err := r.Activate("mcp_call_tool"); err != nil {
		t.Fatal(err)
	}
	gotDynActive := names(r.ActiveCoreSchemasWithPinned([]string{"mcp_call_tool", "devcouncil_search_tools"}))
	if !gotDynActive["mcp_call_tool"] {
		t.Errorf("ActiveCoreSchemasWithPinned dropped active pinned tool mcp_call_tool: %v", gotDynActive)
	}
	if !gotDynActive["devcouncil_search_tools"] {
		t.Errorf("ActiveCoreSchemasWithPinned dropped active pinned DynamicOnly tool devcouncil_search_tools: %v", gotDynActive)
	}
	if gotDynActive["extra_git"] {
		t.Errorf("ActiveCoreSchemasWithPinned leaked unpinned extended tool extra_git: %v", gotDynActive)
	}

	// Dynamic mode ReadOnly still excludes writable active pinned tool.
	gotDynRO := names(r.ActiveCoreReadOnlySchemasWithPinned([]string{"mcp_call_tool", "devcouncil_search_tools"}))
	if gotDynRO["mcp_call_tool"] {
		t.Errorf("ActiveCoreReadOnlySchemasWithPinned bypassed ReadOnly for active writable tool mcp_call_tool: %v", gotDynRO)
	}
	if !gotDynRO["devcouncil_search_tools"] {
		t.Errorf("ActiveCoreReadOnlySchemasWithPinned dropped active read-only pinned tool devcouncil_search_tools: %v", gotDynRO)
	}
}
