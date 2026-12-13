package tools

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestCallToolAndBootstrapSchemas(t *testing.T) {
	r := NewRegistry(bus.New())

	mustReg := func(tl Tool) {
		t.Helper()
		if tl.Handler == nil {
			tl.Handler = func(_ context.Context, _ Call) Result { return Result{Text: "ok"} }
		}
		if err := r.Register(tl); err != nil {
			t.Fatalf("Register(%q): %v", tl.Schema.Name, err)
		}
	}

	mustReg(Tool{Schema: llm.ToolSchema{Name: "core_read", Description: "read"}, Group: GroupCore, ReadOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "core_write", Description: "write"}, Group: GroupCore, ReadOnly: false})
	mustReg(Tool{Schema: llm.ToolSchema{Name: SearchToolName, Description: "search"}, Group: GroupCore, ReadOnly: true, Discovery: true, DynamicOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: ActivateToolName, Description: "activate"}, Group: GroupCore, ReadOnly: true, Discovery: true, DynamicOnly: true})
	mustReg(CallTool())
	mustReg(Tool{Schema: llm.ToolSchema{Name: "ext_nav", Description: "nav", InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}, Group: GroupNav, ReadOnly: true, Extended: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "ext_write", Description: "mut"}, Group: GroupTask, ReadOnly: false, Extended: true})

	// Static mode and CoreSchemas omit CallToolName.
	for _, s := range r.CoreSchemas() {
		if s.Name == CallToolName {
			t.Fatalf("CoreSchemas() unexpectedly included %s", CallToolName)
		}
	}
	for _, s := range r.ActiveSchemas() {
		if s.Name == CallToolName {
			t.Fatalf("static ActiveSchemas() unexpectedly included %s", CallToolName)
		}
	}

	// Dynamic mode includes CallToolName in BootstrapSchemas and ActiveSchemas.
	r.SyncToolProfile(ProfileMinimal)
	before, err := json.Marshal(r.BootstrapSchemas())
	if err != nil {
		t.Fatal(err)
	}
	var beforeNames []string
	for _, s := range r.BootstrapSchemas() {
		beforeNames = append(beforeNames, s.Name)
	}
	if !slices.Contains(beforeNames, CallToolName) {
		t.Fatalf("BootstrapSchemas() missing %s: %v", CallToolName, beforeNames)
	}

	// Activating extended tools grows ActiveSchemas but leaves BootstrapSchemas byte-identical.
	activated, err := r.Activate("ext_nav", "ext_write")
	if err != nil {
		t.Fatalf("Activate: %v", err)
	}
	after, err := json.Marshal(r.BootstrapSchemas())
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("BootstrapSchemas() changed after activation:\nbefore: %s\nafter:  %s", before, after)
	}

	// BootstrapReadOnlySchemas omits mutating tools.
	for _, s := range r.BootstrapReadOnlySchemas() {
		if s.Name == "core_write" || s.Name == "ext_write" {
			t.Errorf("BootstrapReadOnlySchemas() included mutating tool %q", s.Name)
		}
	}

	// SchemasFor returns full schemas in requested order.
	schemas := r.SchemasFor(activated)
	if len(schemas) != 2 || schemas[0].Name != "ext_nav" || schemas[0].Description != "nav" || len(schemas[0].InputSchema) == 0 {
		t.Fatalf("SchemasFor(%v) = %+v", activated, schemas)
	}

	// ProfileFull omits CallToolName.
	r.SyncToolProfile(ProfileFull)
	for _, s := range r.ActiveSchemas() {
		if s.Name == CallToolName {
			t.Fatalf("ProfileFull ActiveSchemas() unexpectedly included %s", CallToolName)
		}
	}
}
