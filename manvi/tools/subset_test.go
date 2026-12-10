package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestSubsetRebuildsBatchAndScriptDescriptions(t *testing.T) {
	b := bus.New()
	reg := NewRegistry(b)
	reg.SetScrubber(func(s string) string { return strings.ReplaceAll(s, "SECRET", "[REDACTED]") })

	noop := func(context.Context, Call) Result { return Result{Text: "SECRET"} }
	for _, tl := range []Tool{
		{
			Schema:    llm.ToolSchema{Name: "devcouncil_grep", Description: "grep"},
			Group:     GroupCore,
			ReadOnly:  true,
			Batchable: true,
			Handler:   noop,
		},
		{
			Schema:    llm.ToolSchema{Name: "devcouncil_read_file", Description: "read"},
			Group:     GroupCore,
			ReadOnly:  true,
			Batchable: true,
			Handler:   noop,
		},
		{
			Schema:    llm.ToolSchema{Name: "devcouncil_write_file", Description: "write"},
			Group:     GroupCore,
			ReadOnly:  false,
			Batchable: false,
			Handler:   noop,
		},
		{
			Schema:    llm.ToolSchema{Name: "devcouncil_graph_query", Description: "graph"},
			Group:     GroupNav,
			ReadOnly:  true,
			Extended:  true,
			Batchable: true,
			Handler:   noop,
		},
		{
			Schema:    llm.ToolSchema{Name: "devcouncil_map_overview", Description: "overview"},
			Group:     GroupNav,
			ReadOnly:  true,
			Extended:  true,
			Batchable: true,
			Handler:   noop,
		},
		BatchTool("devcouncil_grep", "devcouncil_read_file", "devcouncil_graph_query", "devcouncil_map_overview"),
		ScriptTool("devcouncil_grep", "devcouncil_read_file", "devcouncil_graph_query", "devcouncil_map_overview"),
	} {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register(%s): %v", tl.Schema.Name, err)
		}
	}

	// devcouncil_script is Extended (#177), so a plain core projection drops
	// it; keep it explicitly here so its rebuilt description is still checked
	// alongside devcouncil_batch.
	if reg.Subset(func(tl Tool) bool { return !tl.Extended }).Has(ScriptToolName) {
		t.Errorf("core-only subset kept the Extended %s", ScriptToolName)
	}
	sub := reg.Subset(func(tl Tool) bool { return !tl.Extended || tl.Schema.Name == ScriptToolName })

	schemaByName := func(r *Registry) map[string]llm.ToolSchema {
		out := make(map[string]llm.ToolSchema)
		for _, s := range r.Schemas() {
			out[s.Name] = s
		}
		return out
	}

	subSchemas := schemaByName(sub)
	for _, container := range []string{BatchToolName, ScriptToolName} {
		desc := subSchemas[container].Description
		for _, want := range []string{"devcouncil_grep", "devcouncil_read_file"} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description in subset missing core batchable tool %q: %s", container, want, desc)
			}
		}
		for _, forbid := range []string{"devcouncil_graph_query", "devcouncil_map_overview", "devcouncil_write_file"} {
			if strings.Contains(desc, forbid) {
				t.Errorf("%s description in subset leaked excluded/non-batchable tool %q: %s", container, forbid, desc)
			}
		}
	}

	// Base registry container descriptions remain unchanged.
	baseSchemas := schemaByName(reg)
	for _, container := range []string{BatchToolName, ScriptToolName} {
		desc := baseSchemas[container].Description
		if !strings.Contains(desc, "devcouncil_graph_query") || !strings.Contains(desc, "devcouncil_map_overview") {
			t.Errorf("base registry %s description was mutated: %s", container, desc)
		}
	}

	// Subset shares credential scrubber and event bus.
	res, err := sub.Run(context.Background(), Call{ID: "1", Name: "devcouncil_grep"})
	if err != nil {
		t.Fatalf("subset Run: %v", err)
	}
	if got := res.Text; got != "[REDACTED]" {
		t.Errorf("subset did not share scrubber: got %q, want [REDACTED]", got)
	}

	// Excluding containers does not re-add them.
	noContainers := reg.Subset(func(tl Tool) bool {
		return tl.Schema.Name != BatchToolName && tl.Schema.Name != ScriptToolName
	})
	if noContainers.Has(BatchToolName) || noContainers.Has(ScriptToolName) {
		t.Errorf("subset unexpectedly re-added excluded container tools")
	}

	// Subset with containers but zero batchable tools falls back cleanly.
	containersOnly := reg.Subset(func(tl Tool) bool {
		return tl.Schema.Name == BatchToolName || tl.Schema.Name == ScriptToolName
	})
	coSchemas := schemaByName(containersOnly)
	for _, container := range []string{BatchToolName, ScriptToolName} {
		desc := coSchemas[container].Description
		if !strings.Contains(desc, "the read-only lookups of this tool list") {
			t.Errorf("%s with no batchable tools did not use fallback wording: %s", container, desc)
		}
	}
}

func TestCoreOnlySubsetSearchAndActivateCannotReachExtendedTools(t *testing.T) {
	reg := NewRegistry(bus.New())
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	for _, tl := range []Tool{
		{Schema: llm.ToolSchema{Name: "devcouncil_read_file", Description: "read"}, Group: GroupCore, ReadOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: SearchToolName, Description: "search"}, Group: GroupCore, ReadOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: ActivateToolName, Description: "activate"}, Group: GroupCore, ReadOnly: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_graph_query", Description: "graph"}, Group: GroupNav, ReadOnly: true, Extended: true, Handler: noop},
		{Schema: llm.ToolSchema{Name: "devcouncil_mcp_call", Description: "mcp"}, Group: GroupMCP, Extended: true, Handler: noop},
	} {
		if err := reg.Register(tl); err != nil {
			t.Fatalf("Register(%s): %v", tl.Schema.Name, err)
		}
	}

	sub := reg.Subset(func(tl Tool) bool {
		return !tl.Extended && tl.Schema.Name != SearchToolName && tl.Schema.Name != ActivateToolName
	})
	sub.SetDynamicMode(false)

	for _, s := range sub.Search("") {
		if s.Extended {
			t.Errorf("core-only subset Search returned extended tool %q", s.Name)
		}
		if s.Name == SearchToolName || s.Name == ActivateToolName {
			t.Errorf("core-only subset Search returned discovery tool %q", s.Name)
		}
	}
	if results := sub.Search("mcp"); len(results) != 0 {
		t.Errorf("Search(\"mcp\") returned %v, want empty", results)
	}
	if _, err := sub.Activate("devcouncil_graph_query"); err == nil {
		t.Errorf("Activate(devcouncil_graph_query) succeeded on core-only subset, want unknown tool error")
	}
	if _, err := sub.Activate(GroupMCP); err == nil {
		t.Errorf("Activate(mcp) succeeded on core-only subset, want unknown group error")
	}
}
