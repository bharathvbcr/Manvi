package tools

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestMergeMissingFromExcludingSkipsExcludedAndPreservesExisting(t *testing.T) {
	parent := NewRegistry(bus.New())
	for _, name := range []string{"native_kept", "devcouncil_load_skill", "host_plugin_tool"} {
		toolName := name
		if err := parent.Register(Tool{
			Schema: llm.ToolSchema{Name: toolName},
			Handler: func(context.Context, Call) Result {
				return Result{Text: "parent:" + toolName}
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	child := parent.CloneEmpty()
	if err := child.Register(Tool{
		Schema: llm.ToolSchema{Name: "native_kept"},
		Handler: func(context.Context, Call) Result {
			return Result{Text: "child:native_kept"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	child.MergeMissingFromExcluding(parent, map[string]bool{
		"native_kept":           true,
		"devcouncil_load_skill": true,
	})

	if _, ok := child.tools["devcouncil_load_skill"]; ok {
		t.Fatal("excluded tool devcouncil_load_skill was merged into child registry")
	}
	if _, ok := child.tools["host_plugin_tool"]; !ok {
		t.Fatal("non-excluded host_plugin_tool was not merged into child registry")
	}
	res := child.Run(context.Background(), Call{ID: "1", Name: "native_kept"})
	if res.Text != "child:native_kept" {
		t.Fatalf("existing child tool was overwritten: got %q, want child:native_kept", res.Text)
	}
}
