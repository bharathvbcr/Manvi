package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func registryWith(t *testing.T, handler Handler) (*Registry, *bus.Bus) {
	t.Helper()
	b := bus.New()
	r := NewRegistry(b)
	if err := r.Register(Tool{
		Schema:  llm.ToolSchema{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: handler,
	}); err != nil {
		t.Fatal(err)
	}
	return r, b
}

// TestAToolBodyRunsExactlyOncePerCall is the side-effect invariant. A tool that
// writes a file must write it once, whether or not a listener wraps dispatch
// and whatever the body returns.
func TestAToolBodyRunsExactlyOncePerCall(t *testing.T) {
	cases := []struct {
		name    string
		result  Result
		wrapped bool
	}{
		{"empty result, unwrapped", Result{}, false},
		{"empty result, wrapped", Result{}, true},
		{"normal result, unwrapped", Result{Text: "ok"}, false},
		{"normal result, wrapped", Result{Text: "ok"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			r, b := registryWith(t, func(ctx context.Context, c Call) Result {
				calls.Add(1)
				return tc.result
			})
			if tc.wrapped {
				if _, err := bus.OnWaterfall(b, func(e Execute, next bus.Next[Execute]) Execute {
					e.Result = e.Dispatch()
					return next(e)
				}); err != nil {
					t.Fatal(err)
				}
			}
			r.Run(context.Background(), Call{ID: "1", Name: "probe"})
			if got := calls.Load(); got != 1 {
				t.Fatalf("the tool body ran %d times, want exactly 1", got)
			}
		})
	}
}

// TestPreExecuteShortCircuitSkipsTheBody is the gate's mechanism: a listener
// that decides must stop the body from running at all.
func TestPreExecuteShortCircuitSkipsTheBody(t *testing.T) {
	var calls atomic.Int32
	r, b := registryWith(t, func(ctx context.Context, c Call) Result {
		calls.Add(1)
		return Result{Text: "should not happen"}
	})
	if _, err := bus.OnWaterfall(b, func(e PreExecute, next bus.Next[PreExecute]) PreExecute {
		e.Decided = &Result{Text: "denied", IsError: true, Rule: "scope.unplanned"}
		return next(e)
	}); err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), Call{ID: "1", Name: "probe"})
	if calls.Load() != 0 {
		t.Fatal("a short-circuited call must not reach the tool body")
	}
	if !res.IsError || res.Rule != "scope.unplanned" {
		t.Fatalf("result = %+v, want the deciding listener's outcome", res)
	}
}

// TestUnknownToolIsAnErrorResult: the model asked for something that does not
// exist, and the turn continues rather than the process failing.
func TestUnknownToolIsAnErrorResult(t *testing.T) {
	r, _ := registryWith(t, func(ctx context.Context, c Call) Result { return Result{} })
	res := r.Run(context.Background(), Call{ID: "1", Name: "nope"})
	if !res.IsError || !strings.Contains(res.Text, "nope") {
		t.Fatalf("result = %+v, want an error naming the unknown tool", res)
	}
}

// TestQualifiedDistinguishesAnOrdinaryPass is what the run report reads.
func TestQualifiedDistinguishesAnOrdinaryPass(t *testing.T) {
	if (Result{Text: "wrote x"}).Qualified() {
		t.Error("a plain success must not read as qualified")
	}
	for _, r := range []Result{
		{Text: "wrote x", GrantID: "GRANT-0001"},
		{Text: "wrote x", Demoted: "harness.posture=dev"},
		{Text: "wrote x", Degraded: []string{"repo_map.unavailable"}},
	} {
		if !r.Qualified() {
			t.Errorf("%+v must read as qualified", r)
		}
	}
}

// TestDuplicateRegistrationIsRefused: two bodies behind one name would make
// which one runs depend on registration order.
func TestDuplicateRegistrationIsRefused(t *testing.T) {
	r, _ := registryWith(t, func(ctx context.Context, c Call) Result { return Result{} })
	err := r.Register(Tool{
		Schema:  llm.ToolSchema{Name: "probe"},
		Handler: func(ctx context.Context, c Call) Result { return Result{} },
	})
	if err == nil {
		t.Fatal("a duplicate tool name was accepted")
	}
	if err := r.Register(Tool{Schema: llm.ToolSchema{Name: "nameless"}}); err == nil {
		t.Fatal("a tool with no handler was accepted")
	}
}

func TestDynamicToolActivationAndSearch(t *testing.T) {
	r := NewRegistry(bus.New())
	mustReg := func(name, group string, extended, readOnly bool, requires ...string) {
		t.Helper()
		if err := r.Register(Tool{
			Schema: llm.ToolSchema{
				Name:        name,
				Description: "Tool " + name + " in group " + group,
				InputSchema: []byte(`{"type":"object"}`),
			},
			Group:    group,
			Extended: extended,
			ReadOnly: readOnly,
			Requires: requires,
			Handler: func(context.Context, Call) Result {
				return Result{Text: name + " ok"}
			},
		}); err != nil {
			t.Fatal(err)
		}
	}

	mustReg("read_file", GroupCore, false, true)
	mustReg("write_file", GroupCore, false, false)
	mustReg("devmap_find", GroupNav, true, true)
	mustReg("verify_task", GroupTask, true, true, "checkout_task")
	mustReg("checkout_task", GroupTask, true, false)

	// Enable dynamic mode (default initial: core / non-extended)
	r.EnableDynamic()
	if !r.IsDynamic() {
		t.Fatal("expected dynamic mode to be enabled")
	}

	active := r.ActiveSchemas()
	if len(active) != 2 {
		t.Fatalf("expected 2 initial active schemas, got %d", len(active))
	}
	if active[0].Name != "read_file" || active[1].Name != "write_file" {
		t.Fatalf("unexpected active schemas: %v", active)
	}

	// Search
	results := r.Search("devmap")
	if len(results) != 1 || results[0].Name != "devmap_find" {
		t.Fatalf("search for 'devmap' returned %v", results)
	}

	// Search all
	allSummaries := r.ListSummaries()
	if len(allSummaries) != 5 {
		t.Fatalf("expected 5 summaries, got %d", len(allSummaries))
	}

	// Activate a group ("nav")
	activated, err := r.Activate(GroupNav)
	if err != nil {
		t.Fatalf("activate group nav failed: %v", err)
	}
	if len(activated) != 1 || activated[0] != "devmap_find" {
		t.Fatalf("expected ['devmap_find'] activated, got %v", activated)
	}

	// Activate with dependency auto-resolution ("verify_task" requires "checkout_task")
	activated, err = r.Activate("verify_task")
	if err != nil {
		t.Fatalf("activate verify_task failed: %v", err)
	}
	// verify_task should activate both verify_task and checkout_task
	if len(activated) != 1 || activated[0] != "verify_task" {
		t.Fatalf("unexpected activation return: %v", activated)
	}
	newActive := r.ActiveSchemas()
	var names []string
	for _, s := range newActive {
		names = append(names, s.Name)
	}
	// Should now have read_file, write_file, devmap_find, verify_task, checkout_task (5 tools)
	if len(newActive) != 5 {
		t.Fatalf("expected 5 active tools after dependency resolution, got %d (%v)", len(newActive), names)
	}

	// Deactivate
	deactivated := r.Deactivate(GroupNav)
	if len(deactivated) != 1 || deactivated[0] != "devmap_find" {
		t.Fatalf("unexpected deactivation: %v", deactivated)
	}
	if len(r.ActiveSchemas()) != 4 {
		t.Fatalf("expected 4 active schemas after deactivating nav, got %d", len(r.ActiveSchemas()))
	}
}

func TestSyncDynamicModeAndBootstrapPredicates(t *testing.T) {
	b := bus.New()
	r := NewRegistry(b)

	mustReg := func(tl Tool) {
		t.Helper()
		tl.Handler = func(context.Context, Call) Result { return Result{Text: tl.Schema.Name + " ok"} }
		if err := r.Register(tl); err != nil {
			t.Fatal(err)
		}
	}

	mustReg(Tool{Schema: llm.ToolSchema{Name: "read_file"}, Group: GroupCore, ReadOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "write_file"}, Group: GroupCore})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "dev_inspect"}, Group: GroupCore, ReadOnly: true, Extended: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "git_status"}, Group: GroupGit, ReadOnly: true, Extended: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: "search_tools"}, Group: GroupCore, ReadOnly: true, DynamicOnly: true})
	mustReg(Tool{Schema: llm.ToolSchema{Name: ActivateToolName}, Group: GroupCore, ReadOnly: true, DynamicOnly: true})

	has := func(schemas []llm.ToolSchema, name string) bool {
		for _, s := range schemas {
			if s.Name == name {
				return true
			}
		}
		return false
	}

	// Dynamic mode off: DynamicOnly tools are omitted from Active*Schemas.
	if r.IsDynamic() {
		t.Fatal("expected dynamic mode off initially")
	}
	for _, set := range [][]llm.ToolSchema{
		r.ActiveSchemas(),
		r.ActiveCoreSchemas(),
		r.ActiveReadOnlySchemas(),
		r.ActiveCoreReadOnlySchemas(),
	} {
		if has(set, "search_tools") || has(set, ActivateToolName) {
			t.Fatalf("DynamicOnly tools leaked into offered schemas while dynamic mode is off: %v", set)
		}
	}
	if !has(r.ActiveSchemas(), "git_status") || !has(r.ActiveSchemas(), "dev_inspect") {
		t.Fatal("expected extended tools to be offered when dynamic mode is off")
	}

	// SyncDynamicMode(true): activates only !Extended tools (no GroupCore Extended leak).
	r.SyncDynamicMode(true)
	if !r.IsDynamic() {
		t.Fatal("expected dynamic mode on after SyncDynamicMode(true)")
	}
	active := r.ActiveSchemas()
	if !has(active, "read_file") || !has(active, "write_file") || !has(active, "search_tools") || !has(active, ActivateToolName) {
		t.Fatalf("bootstrap missing core/discovery tools: %v", active)
	}
	if has(active, "dev_inspect") {
		t.Fatal("Extended tool in GroupCore leaked into bootstrap set")
	}
	if has(active, "git_status") {
		t.Fatal("Extended GroupGit tool leaked into bootstrap set")
	}

	// Registering an Extended GroupCore tool while dynamic mode is on must not activate it.
	mustReg(Tool{Schema: llm.ToolSchema{Name: "late_core_ext"}, Group: GroupCore, Extended: true})
	if has(r.ActiveSchemas(), "late_core_ext") {
		t.Fatal("late-registered Extended GroupCore tool leaked into active set")
	}

	// Activate git_status and verify SyncDynamicMode(true) is idempotent and preserves it.
	if _, err := r.Activate(GroupGit); err != nil {
		t.Fatalf("Activate(GroupGit): %v", err)
	}
	if !has(r.ActiveSchemas(), "git_status") {
		t.Fatal("git_status not active after Activate(GroupGit)")
	}
	r.SyncDynamicMode(true)
	if !has(r.ActiveSchemas(), "git_status") {
		t.Fatal("SyncDynamicMode(true) wiped previously activated git_status")
	}

	// SyncDynamicMode(false): disables dynamic mode cleanly and hides DynamicOnly tools.
	r.SyncDynamicMode(false)
	if r.IsDynamic() {
		t.Fatal("expected dynamic mode off after SyncDynamicMode(false)")
	}
	off := r.ActiveSchemas()
	if has(off, "search_tools") || has(off, ActivateToolName) {
		t.Fatalf("DynamicOnly tools still offered after SyncDynamicMode(false): %v", off)
	}
	if !has(off, "dev_inspect") || !has(off, "git_status") {
		t.Fatalf("expected all non-discovery tools offered after SyncDynamicMode(false): %v", off)
	}

	// Re-enabling dynamic mode starts fresh with the bootstrap set.
	r.SyncDynamicMode(true)
	if has(r.ActiveSchemas(), "git_status") {
		t.Fatal("re-enabling dynamic mode should start with a fresh bootstrap set")
	}
}
