package devcouncil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestVerifyTaskFieldsProjection(t *testing.T) {
	f := newFixture(t)
	f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"})
	if res := f.call("devcouncil_write_file", map[string]string{"path": "src/calc.go", "content": "package calc\n"}); res.IsError {
		t.Fatalf("write failed: %s", res.Text)
	}

	gapsOnly := f.payload("devcouncil_verify_task", map[string]any{"fields": []string{"gaps"}})
	if _, ok := gapsOnly["gaps"]; !ok {
		t.Errorf("gaps projection missing gaps: %v", gapsOnly)
	}
	if _, ok := gapsOnly["verdict"]; !ok {
		t.Errorf("gaps projection missing verdict: %v", gapsOnly)
	}
	if _, ok := gapsOnly["degraded"]; !ok {
		t.Errorf("gaps projection missing degraded: %v", gapsOnly)
	}
	if _, ok := gapsOnly["next_actions"]; ok {
		t.Errorf("gaps-only projection unexpectedly included next_actions: %v", gapsOnly)
	}
	if _, ok := gapsOnly["files"]; ok {
		t.Errorf("gaps-only projection unexpectedly included files: %v", gapsOnly)
	}

	nextOnly := f.payload("devcouncil_verify_task", map[string]any{"fields": []string{"next_actions"}})
	if _, ok := nextOnly["next_actions"]; !ok {
		t.Errorf("next_actions projection missing next_actions: %v", nextOnly)
	}
	if _, ok := nextOnly["gaps"]; ok {
		t.Errorf("next_actions-only projection unexpectedly included gaps: %v", nextOnly)
	}

	multi := f.payload("devcouncil_verify_task", map[string]any{"fields": []string{"gaps", "files"}})
	if _, ok := multi["gaps"]; !ok {
		t.Errorf("multi projection missing gaps: %v", multi)
	}
	if _, ok := multi["changed_files"]; !ok {
		t.Errorf("multi projection missing changed_files: %v", multi)
	}
	if _, ok := multi["next_actions"]; ok {
		t.Errorf("multi projection unexpectedly included next_actions: %v", multi)
	}

	bad := f.call("devcouncil_verify_task", map[string]any{"fields": []string{"bogus"}})
	if !bad.IsError || !strings.Contains(bad.Text, "unknown fields entry") {
		t.Errorf("invalid field should error clearly, got IsError=%v text=%s", bad.IsError, bad.Text)
	}
}

func TestDevInspectInGroupInspectAndCachesVersionProbe(t *testing.T) {
	f := newFixture(t)
	var found bool
	for _, tl := range f.reg.Tools() {
		if tl.Schema.Name == "devcouncil_dev_inspect" {
			found = true
			if tl.Group != tools.GroupInspect {
				t.Errorf("devcouncil_dev_inspect group = %q, want %q", tl.Group, tools.GroupInspect)
			}
			if !tl.Extended {
				t.Errorf("devcouncil_dev_inspect should be Extended")
			}
		}
	}
	if !found {
		t.Fatal("devcouncil_dev_inspect not registered")
	}

	if runtime.GOOS == "windows" {
		t.Skip("shell stub binary requires POSIX /bin/sh")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "probe.log")
	bin := filepath.Join(dir, "devcouncil")
	script := "#!/bin/sh\necho \"$*\" >> " + logPath + "\nif [ \"$1\" = \"--json\" ] && [ \"$2\" = \"--version\" ]; then\n  echo '{\"name\":\"devcouncil\",\"version\":\"0.0.1\"}'\nelse\n  echo '{\"ok\":true}'\nfi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil { //nolint:gosec // executable test stub
		t.Fatal(err)
	}
	t.Setenv(devInspectEnvBinary, bin)

	for range 3 {
		if res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"}); res.IsError {
			t.Fatalf("dev_inspect call failed: %s", res.Text)
		}
	}
	raw, err := os.ReadFile(filepath.Clean(logPath))
	if err != nil {
		t.Fatal(err)
	}
	probeCount := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.Contains(line, "--version") {
			probeCount++
		}
	}
	if probeCount != 1 {
		t.Errorf("expected cached --version probe to run once across 3 calls, ran %d times:\n%s", probeCount, raw)
	}
}

func TestWorkToolsLiveInGroupWork(t *testing.T) {
	f := newFixture(t)
	f.reg.deps.Work = WorkBindingFor("testrun")
	want := []string{
		"work_list_items",
		"work_get_item",
		"work_get_brief",
		"work_get_history",
		"work_create_item",
		"work_update_own_item",
	}
	seen := map[string]bool{}
	for _, tl := range f.reg.Tools() {
		if slices.Contains(want, tl.Schema.Name) {
			seen[tl.Schema.Name] = true
			if tl.Group != tools.GroupWork {
				t.Errorf("%s group = %q, want %q", tl.Schema.Name, tl.Group, tools.GroupWork)
			}
			if !tl.Extended {
				t.Errorf("%s should be Extended", tl.Schema.Name)
			}
		}
	}
	for _, name := range want {
		if !seen[name] {
			t.Errorf("%s not registered", name)
		}
	}
}

func TestSearchToolsReturnsCompactParamHintsAndPerToolActivationIsScoped(t *testing.T) {
	f := newFixture(t)
	f.pipe.EnableDynamic()

	searchRes := f.call("devcouncil_search_tools", map[string]any{"query": "devcouncil_code_trace"})
	if searchRes.IsError {
		t.Fatalf("search_tools failed: %s", searchRes.Text)
	}
	var searchOut struct {
		Results []tools.ToolSummary `json:"results"`
	}
	if err := json.Unmarshal([]byte(searchRes.Text), &searchOut); err != nil {
		t.Fatalf("unmarshal search output: %v (%s)", err, searchRes.Text)
	}
	var traceSummary *tools.ToolSummary
	for i := range searchOut.Results {
		if searchOut.Results[i].Name == "devcouncil_code_trace" {
			traceSummary = &searchOut.Results[i]
		}
	}
	if traceSummary == nil {
		t.Fatalf("devcouncil_code_trace not found in search results: %s", searchRes.Text)
	}
	if traceSummary.Params == "" || !strings.Contains(traceSummary.Params, "query*") || !strings.Contains(traceSummary.Params, "to*") {
		t.Errorf("expected compact parameter hints for inactive devcouncil_code_trace, got %q", traceSummary.Params)
	}

	// Activate only devcouncil_code_trace and devcouncil_code_routes in one call.
	actRes := f.call("devcouncil_activate_tools", map[string]any{
		"tools": []string{"devcouncil_code_trace", "devcouncil_code_routes"},
	})
	if actRes.IsError {
		t.Fatalf("activate_tools failed: %s", actRes.Text)
	}
	active := map[string]bool{}
	for _, s := range f.pipe.ActiveSchemas() {
		active[s.Name] = true
	}
	if !active["devcouncil_code_trace"] || !active["devcouncil_code_routes"] {
		t.Fatalf("requested tools not active: trace=%v routes=%v", active["devcouncil_code_trace"], active["devcouncil_code_routes"])
	}
	for _, sibling := range []string{"devcouncil_code_cypher", "devcouncil_code_blast", "devcouncil_code_dead", "devcouncil_code_preview"} {
		if active[sibling] {
			t.Errorf("per-tool activation leaked sibling GroupNav tool %s", sibling)
		}
	}
}
