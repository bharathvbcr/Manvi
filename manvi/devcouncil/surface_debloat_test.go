package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestCodeSplitCoreAndExtendedSchemas(t *testing.T) {
	r := &Registry{
		deps:    Deps{Map: &devmap.Client{Root: t.TempDir()}},
		session: &Session{},
	}
	coreTool := r.codeTool()
	extTool := r.codeExtendedTool()

	if coreTool.Extended {
		t.Error("devcouncil_code must be core when a navigator is attached")
	}
	if coreTool.Group != tools.GroupNav {
		t.Errorf("devcouncil_code group = %q, want %q", coreTool.Group, tools.GroupNav)
	}
	if !extTool.Extended {
		t.Error("devcouncil_code_extended must stay Extended even when a navigator is attached")
	}
	if extTool.Group != tools.GroupNav {
		t.Errorf("devcouncil_code_extended group = %q, want %q", extTool.Group, tools.GroupNav)
	}

	res := r.codeExtendedQuery(context.Background(), tools.Call{
		Name:      "devcouncil_code_extended",
		Arguments: json.RawMessage(`{"kind":"explore","query":"Foo"}`),
	})
	if !res.IsError {
		t.Fatalf("devcouncil_code_extended accepted core kind explore: %+v", res)
	}
}

type blockingSubagentRunner struct {
	started chan string
	gotMsg  chan string
	waitMsg bool
}

func (b *blockingSubagentRunner) RunSubAgent(ctx context.Context, req SubAgentRequest) (SubAgentResult, error) {
	if b.started != nil {
		b.started <- req.Label
	}
	if b.waitMsg && req.ConsumeInbox != nil {
		ch, detach := req.ConsumeInbox()
		defer detach()
		select {
		case msg := <-ch:
			if b.gotMsg != nil {
				b.gotMsg <- msg
			}
			return SubAgentResult{Summary: "received: " + msg}, nil
		case <-ctx.Done():
			return SubAgentResult{}, ctx.Err()
		}
	}
	<-ctx.Done()
	return SubAgentResult{}, ctx.Err()
}

func TestSpawnSubagentsTrackedInInstanceManagerAndSupportsMessagingAndKill(t *testing.T) {
	// 1. Messaging + listing via InstanceManager
	t.Run("list_and_send_message", func(t *testing.T) {
		f := newFixture(t)
		runner := &blockingSubagentRunner{
			started: make(chan string, 1),
			gotMsg:  make(chan string, 1),
			waitMsg: true,
		}
		f.reg.deps.SubAgent = runner

		done := make(chan tools.Result, 1)
		go func() {
			done <- f.call("devcouncil_spawn_subagents", map[string]any{
				"tasks": []map[string]any{
					{"label": "worker-msg", "prompt": "wait for message"},
				},
			})
		}()

		select {
		case <-runner.started:
		case <-time.After(5 * time.Second):
			t.Fatal("spawned subagent never started")
		}

		listRes := f.payload("devcouncil_manage_subagents", map[string]any{"action": "list"})
		instances, _ := listRes["subagents"].([]any)
		if len(instances) != 1 {
			t.Fatalf("manage_subagents list = %v, want 1 tracked instance", listRes)
		}
		instMap, _ := instances[0].(map[string]any)
		convID, _ := instMap["conversationId"].(string)
		if convID == "" {
			t.Fatalf("tracked instance missing conversationId: %v", instMap)
		}

		msgRes := f.call("devcouncil_send_message", map[string]any{
			"recipient": convID,
			"message":   "hello spawned child",
		})
		if msgRes.IsError {
			t.Fatalf("devcouncil_send_message failed: %s", msgRes.Text)
		}

		select {
		case got := <-runner.gotMsg:
			if got != "hello spawned child" {
				t.Fatalf("child inbox got %q, want %q", got, "hello spawned child")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("spawned subagent did not receive message")
		}

		select {
		case res := <-done:
			if res.IsError {
				t.Fatalf("spawn_subagents failed: %s", res.Text)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("spawn_subagents did not finish after receiving message")
		}
	})

	// 2. Kill via devcouncil_manage_subagents
	t.Run("kill_via_manage_subagents", func(t *testing.T) {
		f := newFixture(t)
		runner := &blockingSubagentRunner{
			started: make(chan string, 1),
			waitMsg: false,
		}
		f.reg.deps.SubAgent = runner

		done := make(chan tools.Result, 1)
		go func() {
			done <- f.call("devcouncil_spawn_subagents", map[string]any{
				"tasks": []map[string]any{
					{"label": "worker-kill", "prompt": "block until killed"},
				},
			})
		}()

		select {
		case <-runner.started:
		case <-time.After(5 * time.Second):
			t.Fatal("spawned subagent never started")
		}

		listRes := f.payload("devcouncil_manage_subagents", map[string]any{"action": "list"})
		instances, _ := listRes["subagents"].([]any)
		if len(instances) != 1 {
			t.Fatalf("manage_subagents list = %v, want 1 tracked instance", listRes)
		}
		convID, _ := instances[0].(map[string]any)["conversationId"].(string)

		killRes := f.call("devcouncil_manage_subagents", map[string]any{
			"action":           "kill",
			"conversation_ids": []string{convID},
		})
		if killRes.IsError {
			t.Fatalf("kill failed: %s", killRes.Text)
		}

		select {
		case res := <-done:
			if !res.IsError {
				t.Fatalf("killed spawned subagent reported success: %s", res.Text)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("spawn_subagents did not terminate after kill")
		}
	})
}

func TestVerifyReportCacheReusesReportAndInvalidatesOnWriteAndLeaseChange(t *testing.T) {
	f := newFixture(t)
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("checkout = %v", out)
	}
	if res := f.call("devcouncil_write_file", map[string]string{
		"path": "src/calc.go", "content": "package calc\n\nfunc Add(a, b int) int { return a + b }\n",
	}); res.IsError {
		t.Fatalf("write_file: %s", res.Text)
	}

	f.reg.verifyReportRuns.Store(0)

	// 1. devcouncil_verify_task runs report once and populates the cache.
	if res := f.call("devcouncil_verify_task", map[string]any{}); res.IsError {
		t.Fatalf("verify_task: %s", res.Text)
	}
	if got := f.reg.verifyReportRuns.Load(); got != 1 {
		t.Fatalf("after verify_task: report runs = %d, want 1", got)
	}

	// 2. Projection tools reuse the cached report without re-running report().
	if res := f.call("devcouncil_get_gaps", map[string]any{}); res.IsError {
		t.Fatalf("get_gaps: %s", res.Text)
	}
	if res := f.call("devcouncil_get_next_actions", map[string]any{}); res.IsError {
		t.Fatalf("get_next_actions: %s", res.Text)
	}
	if got := f.reg.verifyReportRuns.Load(); got != 1 {
		t.Fatalf("after get_gaps + get_next_actions: report runs = %d, want 1", got)
	}

	// 3. Mutating via a tool (Wrote non-empty) invalidates the cache immediately.
	if res := f.call("devcouncil_write_file", map[string]string{
		"path": "src/calc.go", "content": "package calc\n\nfunc Add(a, b int) int { return a + b + 0 }\n",
	}); res.IsError {
		t.Fatalf("second write_file: %s", res.Text)
	}
	if res := f.call("devcouncil_get_gaps", map[string]any{}); res.IsError {
		t.Fatalf("get_gaps after write: %s", res.Text)
	}
	if got := f.reg.verifyReportRuns.Load(); got != 2 {
		t.Fatalf("after write_file + get_gaps: report runs = %d, want 2", got)
	}

	// 4. Out-of-band file mutation changes working-tree diff digest and misses cache.
	if err := os.WriteFile(filepath.Join(f.root, "src", "calc.go"), []byte("package calc\n\nfunc Add(a, b int) int { return b + a }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := f.call("devcouncil_get_next_actions", map[string]any{}); res.IsError {
		t.Fatalf("get_next_actions after disk edit: %s", res.Text)
	}
	if got := f.reg.verifyReportRuns.Load(); got != 3 {
		t.Fatalf("after disk edit + get_next_actions: report runs = %d, want 3", got)
	}

	// 5. Lease change (release + re-checkout) invalidates the cache.
	if res := f.call("devcouncil_release_task", map[string]any{}); res.IsError {
		t.Fatalf("release_task: %s", res.Text)
	}
	if out := f.payload("devcouncil_checkout_task", map[string]string{"task_id": "TASK-001"}); out["acquired"] != true {
		t.Fatalf("re-checkout = %v", out)
	}
	if res := f.call("devcouncil_get_gaps", map[string]any{}); res.IsError {
		t.Fatalf("get_gaps after re-checkout: %s", res.Text)
	}
	if got := f.reg.verifyReportRuns.Load(); got != 4 {
		t.Fatalf("after re-checkout + get_gaps: report runs = %d, want 4", got)
	}
}

func TestDevInspectProbeCachedAndMovedOutOfGroupCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake binary not supported on Windows")
	}
	f := newFixture(t)
	dir := t.TempDir()
	probeLog := filepath.Join(dir, "probes.log")
	binPath := filepath.Join(dir, "devcouncil")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--json\" ] && [ \"$2\" = \"--version\" ]; then\n" +
		"  echo probe >> " + probeLog + "\n" +
		"  echo '{\"ok\":true,\"component\":\"devcouncil\"}'\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo '{\"status\":\"ok\"}'\n"
	if err := execfiletest.WriteFile(binPath, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv(devInspectEnvBinary, binPath)

	// Call twice with unchanged binary: --json --version must run only once.
	for i := range 2 {
		if res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"}); res.IsError {
			t.Fatalf("dev_inspect call %d failed: %s", i+1, res.Text)
		}
	}
	raw, err := os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("read probe log: %v", err)
	}
	if count := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); count != 1 {
		t.Fatalf("probe count = %d, want 1 (log=%q)", count, string(raw))
	}

	// Bump binary mtime: cache key changes and --json --version runs again.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(binPath, future, future); err != nil {
		t.Fatal(err)
	}
	if res := f.call("devcouncil_dev_inspect", map[string]any{"section": "status"}); res.IsError {
		t.Fatalf("dev_inspect after mtime bump failed: %s", res.Text)
	}
	raw, err = os.ReadFile(probeLog)
	if err != nil {
		t.Fatalf("read probe log after mtime bump: %v", err)
	}
	if count := len(strings.Split(strings.TrimSpace(string(raw)), "\n")); count != 2 {
		t.Fatalf("probe count after mtime bump = %d, want 2 (log=%q)", count, string(raw))
	}

	// Activating GroupCore does not include devcouncil_dev_inspect; GroupTask does.
	f.pipe.EnableDynamic("devcouncil_read_file")
	if _, err := f.pipe.Activate(tools.GroupCore); err != nil {
		t.Fatalf("Activate(GroupCore): %v", err)
	}
	for _, s := range f.pipe.ActiveSchemas() {
		if s.Name == "devcouncil_dev_inspect" {
			t.Fatal("devcouncil_dev_inspect must not be activated by tools.GroupCore")
		}
	}
	if _, err := f.pipe.Activate(tools.GroupTask); err != nil {
		t.Fatalf("Activate(GroupTask): %v", err)
	}
	found := false
	for _, s := range f.pipe.ActiveSchemas() {
		if s.Name == "devcouncil_dev_inspect" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("devcouncil_dev_inspect was not activated by tools.GroupTask")
	}
}

func TestWorkToolsDecoupledFromGroupTaskIntoGroupWork(t *testing.T) {
	f := newFixture(t)
	env := f.workEnvFor(t, "run-group-work")

	env.pipe.EnableDynamic("devcouncil_read_file")
	if _, err := env.pipe.Activate(tools.GroupTask); err != nil {
		t.Fatalf("Activate(GroupTask): %v", err)
	}
	activeAfterTask := map[string]bool{}
	for _, s := range env.pipe.ActiveSchemas() {
		activeAfterTask[s.Name] = true
	}
	for _, name := range workToolNames {
		if activeAfterTask[name] {
			t.Errorf("%s was activated by GroupTask; must stay inactive until GroupWork is requested", name)
		}
	}

	if _, err := env.pipe.Activate(tools.GroupWork); err != nil {
		t.Fatalf("Activate(GroupWork): %v", err)
	}
	activeAfterWork := map[string]bool{}
	for _, s := range env.pipe.ActiveSchemas() {
		activeAfterWork[s.Name] = true
	}
	for _, name := range workToolNames {
		if !activeAfterWork[name] {
			t.Errorf("%s was not activated by GroupWork", name)
		}
	}
}

func TestSearchToolsLegacyDescriptionsGuideToCanonicalTools(t *testing.T) {
	f := newFixture(t)
	// The legacy code-graph tools are only offered with a reachable navigator.
	f.reg.deps.Map = devmap.New(makeExecutableStub(t, t.TempDir(), "devmap"), f.root)
	f.reopenSession()
	res := f.payload("devcouncil_search_tools", map[string]any{"query": ""})
	rawResults, _ := res["results"].([]any)
	descByName := map[string]string{}
	for _, item := range rawResults {
		m, _ := item.(map[string]any)
		name, _ := m["name"].(string)
		desc, _ := m["description"].(string)
		descByName[name] = desc
	}

	wantCanonical := map[string]string{
		"devcouncil_spawn_subagents":  "devcouncil_invoke_subagent",
		"devcouncil_graph_query":      "devcouncil_code",
		"devcouncil_code_dead":        "devcouncil_code",
		"devcouncil_graph_context":    "devcouncil_code",
		"devcouncil_get_gaps":         "devcouncil_verify_task",
		"devcouncil_get_next_actions": "devcouncil_verify_task",
	}
	for legacy, canonical := range wantCanonical {
		desc, ok := descByName[legacy]
		if !ok {
			t.Errorf("devcouncil_search_tools missing %s", legacy)
			continue
		}
		if !strings.Contains(strings.ToLower(desc), "legacy") {
			t.Errorf("%s description does not mark it as legacy: %q", legacy, desc)
		}
		if !strings.Contains(desc, canonical) {
			t.Errorf("%s description does not guide toward %s: %q", legacy, canonical, desc)
		}
	}
}
