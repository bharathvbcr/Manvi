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

func TestCoreSchemasProjectBatchAndScriptDescriptionsDeterministically(t *testing.T) {
	r := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	for _, tl := range []Tool{
		{Schema: llm.ToolSchema{Name: "devcouncil_read_file"}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_grep"}, Group: GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_graph_query"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_code_dead"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_graph_context"}, Group: GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
		BatchTool("devcouncil_read_file", "devcouncil_grep", "devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"),
		ScriptTool("devcouncil_read_file", "devcouncil_grep", "devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"),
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
	scriptCore := findDesc(core, ScriptToolName)

	// Sorted, core-only lookups must appear; Extended lookups must not.
	const wantSorted = "devcouncil_grep, devcouncil_read_file"
	if !strings.Contains(batchCore, wantSorted) {
		t.Errorf("core batch description did not contain sorted core lookups %q:\n%s", wantSorted, batchCore)
	}
	if !strings.Contains(scriptCore, wantSorted) {
		t.Errorf("core script description did not contain sorted core lookups %q:\n%s", wantSorted, scriptCore)
	}
	for _, ext := range []string{"devcouncil_graph_query", "devcouncil_code_dead", "devcouncil_graph_context"} {
		if strings.Contains(batchCore, ext) {
			t.Errorf("core batch description still advertised Extended tool %q:\n%s", ext, batchCore)
		}
		if strings.Contains(scriptCore, ext) {
			t.Errorf("core script description still advertised Extended tool %q:\n%s", ext, scriptCore)
		}
	}

	// Deterministic across repeated calls.
	core2 := r.CoreSchemas()
	if findDesc(core2, BatchToolName) != batchCore || findDesc(core2, ScriptToolName) != scriptCore {
		t.Error("core container schema projection was not deterministic across calls")
	}

	// Non-core Schemas() must remain unmutated and still include extended batchable tools.
	full := r.Schemas()
	if !strings.Contains(findDesc(full, BatchToolName), "devcouncil_graph_query") {
		t.Error("CoreSchemas mutated the registered BatchTool description")
	}
	if !strings.Contains(findDesc(full, ScriptToolName), "devcouncil_graph_query") {
		t.Error("CoreSchemas mutated the registered ScriptTool description")
	}
}
