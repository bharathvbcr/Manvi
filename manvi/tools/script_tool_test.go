package tools

import (
	"context"
	"strings"
	"testing"
)

// The script tool names exactly the lookups it is given, sorted and without
// repeats, and its registered handler only refuses: the agent loop runs it.
func TestScriptToolDescriptionNamesTheCallableToolsAndHandlerRefuses(t *testing.T) {
	tool := ScriptTool("acme_grep", "acme_find_files", "acme_grep")
	if tool.Schema.Name != DefaultScriptToolName || !tool.ReadOnly {
		t.Fatalf("registration = %q read-only=%v", tool.Schema.Name, tool.ReadOnly)
	}
	if !strings.Contains(tool.Schema.Description, "acme_find_files, acme_grep. ") {
		t.Errorf("description does not list the callable tools once each, sorted: %s", tool.Schema.Description)
	}
	if !strings.Contains(tool.Schema.Description, "belong in "+DefaultBatchToolName+".") {
		t.Errorf("description does not name the configured batch tool: %s", tool.Schema.Description)
	}
	if !strings.Contains(tool.Schema.Description, "Example: r = acme_grep(") {
		t.Errorf("description does not derive example from callable tools: %s", tool.Schema.Description)
	}
	if tool.Batchable {
		t.Error("the script tool must not be Batchable: it cannot run inside a batch or a script")
	}
	res := tool.Handler(context.Background(), Call{Name: DefaultScriptToolName})
	if !res.IsError || !strings.Contains(res.Text, "nothing ran") {
		t.Errorf("a handler reached without the loop must refuse, got %+v", res)
	}

	custom := ScriptToolNamed("custom_script", "custom_batch", "custom_lookup")
	if custom.Schema.Name != "custom_script" {
		t.Fatalf("custom name = %q, want custom_script", custom.Schema.Name)
	}
	if !strings.Contains(custom.Schema.Description, "belong in custom_batch.") ||
		!strings.Contains(custom.Schema.Description, "Example: r = custom_lookup(") {
		t.Errorf("custom script description = %s", custom.Schema.Description)
	}
}
