package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func registeredToolByName(t *testing.T, pipe *tools.Registry, name string) (tools.Tool, bool) {
	t.Helper()
	var found tools.Tool
	var ok bool
	pipe.Subset(func(tl tools.Tool) bool {
		if tl.Schema.Name == name {
			found = tl
			ok = true
		}
		return false
	})
	return found, ok
}

// TestCodeToolSplitAndSchemaSize verifies that devcouncil_code is a lean core
// tool (5 kinds, 6 params, < half of the legacy 2,379-byte footprint), that
// devcouncil_code_advanced is Extended with the remaining 9 CLI-backed kinds
// plus dead/include_exempt, and that legacy graph tools are removed.
func TestCodeToolSplitAndSchemaSize(t *testing.T) {
	f := newFixture(t)
	// Attach a devmap client and re-register so devcouncil_code is offered as Core.
	f.reg.deps.Map = &devmap.Client{}
	f.pipe = f.pipe.CloneEmpty()
	if err := f.reg.Register(f.pipe); err != nil {
		t.Fatal(err)
	}

	for _, retired := range []string{
		"devcouncil_graph_query",
		"devcouncil_graph_context",
		"devcouncil_code_dead",
	} {
		if f.pipe.Has(retired) {
			t.Errorf("retired graph tool %q is still registered", retired)
		}
	}

	coreTool, ok := registeredToolByName(t, f.pipe, "devcouncil_code")
	if !ok {
		t.Fatal("devcouncil_code is not registered")
	}
	if coreTool.Extended {
		t.Error("devcouncil_code must be a core tool (Extended: false)")
	}
	if !coreTool.ReadOnly || !coreTool.Batchable || coreTool.Group != tools.GroupNav {
		t.Errorf("devcouncil_code metadata = ReadOnly:%v Batchable:%v Group:%q, want true/true/%q",
			coreTool.ReadOnly, coreTool.Batchable, coreTool.Group, tools.GroupNav)
	}
	coreBytes, err := json.Marshal(coreTool.Schema)
	if err != nil {
		t.Fatalf("marshal devcouncil_code schema: %v", err)
	}
	if len(coreBytes) >= 2379/2 {
		t.Errorf("devcouncil_code schema is %d bytes, want < %d (half of 2,379)", len(coreBytes), 2379/2)
	}

	var coreSchema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(coreTool.Schema.InputSchema, &coreSchema); err != nil {
		t.Fatalf("unmarshal devcouncil_code parameters: %v", err)
	}
	if len(coreSchema.Properties) != 6 {
		t.Errorf("devcouncil_code has %d parameters (%v), want 6", len(coreSchema.Properties), coreSchema.Properties)
	}
	wantCoreKinds := map[string]bool{
		"explore": true, "impact": true, "trace": true, "affected": true, "ask_evidence": true,
	}
	if len(coreSchema.Properties["kind"].Enum) != len(wantCoreKinds) {
		t.Errorf("devcouncil_code kinds = %v, want %d core kinds", coreSchema.Properties["kind"].Enum, len(wantCoreKinds))
	}
	for _, k := range coreSchema.Properties["kind"].Enum {
		if !wantCoreKinds[k] {
			t.Errorf("unexpected core kind %q in devcouncil_code", k)
		}
	}

	advTool, ok := registeredToolByName(t, f.pipe, "devcouncil_code_advanced")
	if !ok {
		t.Fatal("devcouncil_code_advanced is not registered")
	}
	if !advTool.Extended {
		t.Error("devcouncil_code_advanced must be Extended: true")
	}
	if !advTool.ReadOnly || !advTool.Batchable || advTool.Group != tools.GroupNav {
		t.Errorf("devcouncil_code_advanced metadata = ReadOnly:%v Batchable:%v Group:%q, want true/true/%q",
			advTool.ReadOnly, advTool.Batchable, advTool.Group, tools.GroupNav)
	}
	var advSchema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(advTool.Schema.InputSchema, &advSchema); err != nil {
		t.Fatalf("unmarshal devcouncil_code_advanced parameters: %v", err)
	}
	if len(advSchema.Properties["kind"].Enum) != 10 {
		t.Errorf("devcouncil_code_advanced has %d kinds (%v), want 10 (9 CLI + dead)",
			len(advSchema.Properties["kind"].Enum), advSchema.Properties["kind"].Enum)
	}
	if _, hasExempt := advSchema.Properties["include_exempt"]; !hasExempt {
		t.Error("devcouncil_code_advanced schema is missing include_exempt parameter")
	}

	// Core devcouncil_code must reject extended kinds.
	res := f.call("devcouncil_code", map[string]any{"kind": "dead"})
	if !res.IsError {
		t.Errorf("devcouncil_code accepted extended kind 'dead': %s", res.Text)
	}

	// devcouncil_code_advanced with kind=dead preserves graphReady availability checks.
	f.reg.deps.Map = nil
	deadRes := f.call("devcouncil_code_advanced", map[string]any{"kind": "dead", "include_exempt": true})
	if !deadRes.IsError {
		t.Errorf("devcouncil_code_advanced(kind=dead) succeeded without a graph: %s", deadRes.Text)
	}
}

// blockingSubagentRunner pauses each child until its context is cancelled or
// release is closed, letting the parent inspect, message, and kill live
// children through InstanceManager.
type blockingSubagentRunner struct {
	started chan string
	release chan struct{}
}

func (r *blockingSubagentRunner) RunSubAgent(ctx context.Context, req SubAgentRequest) (SubAgentResult, error) {
	var inbox <-chan string
	if req.ConsumeInbox != nil {
		var detach func()
		inbox, detach = req.ConsumeInbox()
		defer detach()
	}
	r.started <- req.Label
	for {
		select {
		case <-inbox:
		case <-ctx.Done():
			return SubAgentResult{}, ctx.Err()
		case <-r.release:
			return SubAgentResult{Summary: "finished " + req.Label, Steps: 1}, nil
		}
	}
}

// TestInvokeSubagentRegistersAllChildrenInInstanceManager verifies that
// devcouncil_spawn_subagents is retired and that task-leased, untyped, and
// role-typed children dispatched through devcouncil_invoke_subagent all
// register in agents.InstanceManager and support list, send_message, and kill.
func TestInvokeSubagentRegistersAllChildrenInInstanceManager(t *testing.T) {
	runner := &blockingSubagentRunner{
		started: make(chan string, 3),
		release: make(chan struct{}),
	}
	f, _ := fixtureWithRoles(t, runner,
		agents.Definition{Name: "writer", Role: "Writer", EnableWriteTools: true},
		agents.Definition{Name: "reader", Role: "Reader", EnableWriteTools: false},
	)

	if f.pipe.Has("devcouncil_spawn_subagents") {
		t.Fatal("retired tool devcouncil_spawn_subagents is still registered")
	}

	var wg sync.WaitGroup
	var dispatchRes tools.Result
	wg.Add(1)
	go func() {
		defer wg.Done()
		dispatchRes = f.call("devcouncil_invoke_subagent", map[string]any{
			"subagents": []map[string]any{
				{"role": "leased-child", "prompt": "work", "type_name": "writer", "task_id": "TASK-001"},
				{"role": "untyped-child", "prompt": "work"},
				{"role": "typed-child", "prompt": "work", "type_name": "reader"},
			},
		})
	}()

	for range 3 {
		select {
		case <-runner.started:
		case <-time.After(5 * time.Second):
			close(runner.release)
			t.Fatal("timed out waiting for all 3 children to start")
		}
	}

	listRes := f.call("devcouncil_manage_subagents", map[string]any{"action": "list"})
	if listRes.IsError {
		close(runner.release)
		t.Fatalf("manage_subagents list failed: %s", listRes.Text)
	}
	var listed struct {
		Count     int `json:"count"`
		Subagents []struct {
			ConversationID string `json:"conversationId"`
			Role           string `json:"role"`
			TypeName       string `json:"type"`
		} `json:"subagents"`
	}
	if err := json.Unmarshal([]byte(listRes.Text), &listed); err != nil {
		close(runner.release)
		t.Fatalf("unmarshal list: %v (%s)", err, listRes.Text)
	}
	if listed.Count != 3 || len(listed.Subagents) != 3 {
		close(runner.release)
		t.Fatalf("InstanceManager has %d subagents, want 3: %s", listed.Count, listRes.Text)
	}

	byRole := map[string]string{}
	for _, s := range listed.Subagents {
		byRole[s.Role] = s.ConversationID
	}
	for _, wantRole := range []string{"leased-child", "untyped-child", "typed-child"} {
		if byRole[wantRole] == "" {
			close(runner.release)
			t.Fatalf("missing child %q in InstanceManager list: %s", wantRole, listRes.Text)
		}
	}

	// Send a message to the untyped child and verify delivery.
	msgRes := f.call("devcouncil_send_message", map[string]any{
		"recipient": byRole["untyped-child"],
		"message":   "status check",
	})
	if msgRes.IsError {
		close(runner.release)
		t.Fatalf("send_message to untyped child failed: %s", msgRes.Text)
	}

	// Kill the task-leased child through manage_subagents.
	killRes := f.call("devcouncil_manage_subagents", map[string]any{
		"action":           "kill",
		"conversation_ids": []string{byRole["leased-child"]},
	})
	if killRes.IsError {
		close(runner.release)
		t.Fatalf("manage_subagents kill failed: %s", killRes.Text)
	}

	// Let the remaining two children finish cleanly.
	close(runner.release)
	wg.Wait()

	if dispatchRes.IsError {
		t.Fatalf("partial-success dispatch unexpectedly returned IsError: %s", dispatchRes.Text)
	}
	if !strings.Contains(dispatchRes.Text, "leased-child") || !strings.Contains(dispatchRes.Text, "untyped-child") {
		t.Errorf("dispatch output missing child results: %s", dispatchRes.Text)
	}
}

// TestVerifyTaskViewsAndNoDuplicateVerifiers verifies that devcouncil_get_gaps
// and devcouncil_get_next_actions are removed and devcouncil_verify_task
// supports full, gaps, and next_actions views while rejecting unknown views.
func TestVerifyTaskViewsAndNoDuplicateVerifiers(t *testing.T) {
	f := newFixture(t)

	for _, retired := range []string{"devcouncil_get_gaps", "devcouncil_get_next_actions"} {
		if f.pipe.Has(retired) {
			t.Errorf("retired verification tool %q is still registered", retired)
		}
	}

	if res := f.call("devcouncil_checkout_task", map[string]any{"task_id": "TASK-001"}); res.IsError {
		t.Fatalf("checkout TASK-001 failed: %s", res.Text)
	}

	fullRes := f.call("devcouncil_verify_task", map[string]any{})
	if fullRes.IsError {
		t.Fatalf("verify_task (default/full) failed: %s", fullRes.Text)
	}
	var fullPayload map[string]any
	if err := json.Unmarshal([]byte(fullRes.Text), &fullPayload); err != nil {
		t.Fatalf("unmarshal full payload: %v", err)
	}
	if _, hasGaps := fullPayload["gaps"]; !hasGaps {
		t.Errorf("full view missing gaps: %s", fullRes.Text)
	}
	if _, hasNext := fullPayload["next_actions"]; !hasNext {
		t.Errorf("full view missing next_actions: %s", fullRes.Text)
	}

	gapsRes := f.call("devcouncil_verify_task", map[string]any{"view": "gaps"})
	if gapsRes.IsError {
		t.Fatalf("verify_task(view=gaps) failed: %s", gapsRes.Text)
	}
	var gapsPayload map[string]any
	if err := json.Unmarshal([]byte(gapsRes.Text), &gapsPayload); err != nil {
		t.Fatalf("unmarshal gaps payload: %v", err)
	}
	if _, ok := gapsPayload["gaps"]; !ok {
		t.Errorf("gaps view missing gaps: %s", gapsRes.Text)
	}
	if _, hasNext := gapsPayload["next_actions"]; hasNext {
		t.Errorf("gaps view should not include next_actions: %s", gapsRes.Text)
	}

	nextRes := f.call("devcouncil_verify_task", map[string]any{"view": "next_actions"})
	if nextRes.IsError {
		t.Fatalf("verify_task(view=next_actions) failed: %s", nextRes.Text)
	}
	var nextPayload map[string]any
	if err := json.Unmarshal([]byte(nextRes.Text), &nextPayload); err != nil {
		t.Fatalf("unmarshal next_actions payload: %v", err)
	}
	if _, ok := nextPayload["next_actions"]; !ok {
		t.Errorf("next_actions view missing next_actions: %s", nextRes.Text)
	}
	if _, hasGaps := nextPayload["gaps"]; hasGaps {
		t.Errorf("next_actions view should not include gaps: %s", nextRes.Text)
	}

	badRes := f.call("devcouncil_verify_task", map[string]any{"view": "bogus"})
	if !badRes.IsError {
		t.Errorf("verify_task accepted unknown view 'bogus': %s", badRes.Text)
	}
}

// TestDevInspectGroupAndCachedVersionProbe verifies that devcouncil_dev_inspect
// belongs to tools.GroupBridge (not GroupCore) and caches --json --version
// probes by resolved binary path and file metadata.
func TestDevInspectGroupAndCachedVersionProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses #!/bin/sh probe counter script")
	}
	f := newFixture(t)

	tool, ok := registeredToolByName(t, f.pipe, "devcouncil_dev_inspect")
	if !ok {
		t.Fatal("devcouncil_dev_inspect is not registered")
	}
	if tool.Group == tools.GroupCore {
		t.Errorf("devcouncil_dev_inspect must not be in tools.GroupCore")
	}
	if tool.Group != tools.GroupBridge {
		t.Errorf("devcouncil_dev_inspect Group = %q, want %q", tool.Group, tools.GroupBridge)
	}
	if !tool.Extended {
		t.Error("devcouncil_dev_inspect must remain Extended: true")
	}

	// Verify dynamic mode keeps devcouncil_dev_inspect inactive until GroupBridge is activated.
	f.pipe.EnableDynamic(tools.GroupCore)
	for _, spec := range f.pipe.ActiveSchemas() {
		if spec.Name == "devcouncil_dev_inspect" {
			t.Fatal("devcouncil_dev_inspect was active before GroupBridge was activated")
		}
	}
	if _, err := f.pipe.Activate(tools.GroupBridge); err != nil {
		t.Fatalf("Activate(GroupBridge): %v", err)
	}
	foundActive := false
	for _, spec := range f.pipe.ActiveSchemas() {
		if spec.Name == "devcouncil_dev_inspect" {
			foundActive = true
			break
		}
	}
	if !foundActive {
		t.Fatal("devcouncil_dev_inspect did not become active after activating GroupBridge")
	}

	// Build a fake Go devcouncil binary that logs every --json --version probe.
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "version_probes.log")
	binPath := filepath.Join(dir, "devcouncil")
	writeScript := func(extraComment string) {
		script := "#!/bin/sh\n" + extraComment + "\n" +
			"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"--version\" ]; then\n" +
			"  echo probe >> " + counterFile + "\n" +
			"  echo '{\"version\":\"devcouncil-test\"}'\n" +
			"  exit 0\n" +
			"fi\n" +
			"echo '{\"phase\":\"NEW\"}'\n"
		if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeScript("# v1")

	t.Setenv(devInspectEnvBinary, binPath)

	// Two calls against the unchanged binary must probe --json --version only once.
	for i := range 2 {
		res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"})
		if res.IsError {
			t.Fatalf("call %d failed: %s", i+1, res.Text)
		}
	}
	raw, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read probe counter: %v", err)
	}
	if probes := strings.Count(string(raw), "probe"); probes != 1 {
		t.Fatalf("expected 1 --json --version probe across 2 calls on unchanged binary, got %d", probes)
	}

	// Modifying the binary (different size/mtime) must invalidate the cache entry.
	writeScript("# v2 with longer content to guarantee size change")
	res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"})
	if res.IsError {
		t.Fatalf("call after binary update failed: %s", res.Text)
	}
	raw, err = os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read probe counter after update: %v", err)
	}
	if probes := strings.Count(string(raw), "probe"); probes != 2 {
		t.Fatalf("expected 2 --json --version probes after binary metadata changed, got %d", probes)
	}
}

// TestWorkToolsGroupedUnderGroupWorkNotGroupTask verifies that all 6 work_*
// board tools belong to tools.GroupWork and stay inactive when only GroupTask
// is activated.
func TestWorkToolsGroupedUnderGroupWorkNotGroupTask(t *testing.T) {
	f := newFixture(t)
	env := f.workEnvFor(t, "run1")

	for _, name := range workToolNames {
		tool, ok := registeredToolByName(t, env.pipe, name)
		if !ok {
			t.Fatalf("work tool %q is not registered", name)
		}
		if tool.Group != tools.GroupWork {
			t.Errorf("work tool %q has Group=%q, want %q", name, tool.Group, tools.GroupWork)
		}
	}

	env.pipe.EnableDynamic(tools.GroupCore)
	if _, err := env.pipe.Activate(tools.GroupTask); err != nil {
		t.Fatalf("Activate(GroupTask): %v", err)
	}
	activeAfterTask := map[string]bool{}
	for _, spec := range env.pipe.ActiveSchemas() {
		activeAfterTask[spec.Name] = true
	}
	for _, name := range workToolNames {
		if activeAfterTask[name] {
			t.Errorf("activating tools.GroupTask activated work tool %q", name)
		}
	}

	if _, err := env.pipe.Activate(tools.GroupWork); err != nil {
		t.Fatalf("Activate(GroupWork): %v", err)
	}
	activeAfterWork := map[string]bool{}
	for _, spec := range env.pipe.ActiveSchemas() {
		activeAfterWork[spec.Name] = true
	}
	for _, name := range workToolNames {
		if !activeAfterWork[name] {
			t.Errorf("activating tools.GroupWork did not activate work tool %q", name)
		}
	}
}
