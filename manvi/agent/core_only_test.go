package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestCoreOnlyLoopSchemasOmitDiscoveryExtendedAndFilterContainers(t *testing.T) {
	noop := func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} }
	buildSurface := func(t *testing.T, dynamic, coreOnly bool) *Loop {
		t.Helper()
		h := build(t, nil, func(c *Config) { c.CoreToolsOnly = coreOnly })
		batchable := []string{
			"devcouncil_read_file",
			"devcouncil_grep",
			"devcouncil_graph_query",
			"devcouncil_code_dead",
			"devcouncil_graph_context",
		}
		for _, tl := range []tools.Tool{
			{Schema: llm.ToolSchema{Name: "devcouncil_read_file"}, Group: tools.GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "devcouncil_grep"}, Group: tools.GroupCore, ReadOnly: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "devcouncil_write_file"}, Group: tools.GroupCore, Handler: noop},
			{Schema: llm.ToolSchema{Name: "devcouncil_search_tools"}, Group: tools.GroupCore, ReadOnly: true, DynamicOnly: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: tools.ActivateToolName}, Group: tools.GroupCore, ReadOnly: true, DynamicOnly: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "devcouncil_graph_query"}, Group: tools.GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "devcouncil_code_dead"}, Group: tools.GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "devcouncil_graph_context"}, Group: tools.GroupNav, ReadOnly: true, Extended: true, Batchable: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "mcp_list_tools"}, Group: tools.GroupMCP, ReadOnly: true, Extended: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "mcp_call_tool"}, Group: tools.GroupMCP, Extended: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "mcp_list_resources"}, Group: tools.GroupMCP, ReadOnly: true, Extended: true, Handler: noop},
			{Schema: llm.ToolSchema{Name: "mcp_read_resource"}, Group: tools.GroupMCP, ReadOnly: true, Extended: true, Handler: noop},
			tools.BatchTool(batchable...),
			tools.ScriptTool(batchable...),
		} {
			if err := h.tools.Register(tl); err != nil {
				t.Fatal(err)
			}
		}
		if dynamic {
			h.tools.EnableDynamic()
		}
		return h.loop
	}

	offeredSet := func(schemas []llm.ToolSchema) map[string]struct{} {
		out := make(map[string]struct{}, len(schemas))
		for _, s := range schemas {
			out[s.Name] = struct{}{}
		}
		return out
	}

	extractListed := func(t *testing.T, desc, marker string) []string {
		t.Helper()
		_, rest, ok := strings.Cut(desc, marker)
		if !ok {
			t.Fatalf("marker %q not found in description: %s", marker, desc)
		}
		list, _, _ := strings.Cut(rest, ". ")
		if list == "" {
			t.Fatalf("empty tool list after %q in description: %s", marker, desc)
		}
		return strings.Split(list, ", ")
	}

	for _, dynamic := range []bool{false, true} {
		name := "static"
		if dynamic {
			name = "dynamic_registry"
		}
		t.Run("core_only_"+name, func(t *testing.T) {
			l := buildSurface(t, dynamic, true)
			schemas := l.schemas()
			l.offered = offeredSet(schemas)
			l.candidates = l.offered

			byName := map[string]llm.ToolSchema{}
			for _, s := range schemas {
				byName[s.Name] = s
			}

			// Must omit discovery tools and all Extended tools (including all 4 MCP tools).
			for _, forbidden := range []string{
				"devcouncil_search_tools",
				tools.ActivateToolName,
				"devcouncil_graph_query",
				"devcouncil_code_dead",
				"devcouncil_graph_context",
				"mcp_list_tools",
				"mcp_call_tool",
				"mcp_list_resources",
				"mcp_read_resource",
			} {
				if _, ok := byName[forbidden]; ok {
					t.Errorf("core-only Loop.schemas() unexpectedly offered %q", forbidden)
				}
			}

			// Every lookup listed in devcouncil_batch and devcouncil_script must be non-extended and pass admitInner.
			batchSchema, ok := byName[tools.BatchToolName]
			if !ok {
				t.Fatalf("core-only Loop.schemas() omitted %s", tools.BatchToolName)
			}
			scriptSchema, ok := byName[tools.ScriptToolName]
			if !ok {
				t.Fatalf("core-only Loop.schemas() omitted %s", tools.ScriptToolName)
			}

			for _, tc := range []struct {
				where  string
				desc   string
				marker string
			}{
				{"a batch", batchSchema.Description, "may carry: "},
				{"a script", scriptSchema.Description, "keyword arguments only: "},
			} {
				listed := extractListed(t, tc.desc, tc.marker)
				if len(listed) == 0 {
					t.Fatalf("%s listed no lookups", tc.where)
				}
				for _, lookup := range listed {
					if _, offered := byName[lookup]; !offered {
						t.Errorf("%s advertised %q which is not in offered schemas", tc.where, lookup)
					}
					if _, refusal := l.admitInner(tc.where, lookup, nil); refusal != "" {
						t.Errorf("%s advertised %q but admitInner refused it: %s", tc.where, lookup, refusal)
					}
				}
			}
		})
	}

	t.Run("static_full_omits_discovery_tools", func(t *testing.T) {
		l := buildSurface(t, false, false)
		byName := offeredSet(l.schemas())
		if _, ok := byName["devcouncil_search_tools"]; ok {
			t.Error("static full Loop.schemas() should omit devcouncil_search_tools")
		}
		if _, ok := byName[tools.ActivateToolName]; ok {
			t.Error("static full Loop.schemas() should omit devcouncil_activate_tools")
		}
		if _, ok := byName["mcp_list_tools"]; !ok {
			t.Error("static full Loop.schemas() should still offer Extended tools")
		}
	})
}
