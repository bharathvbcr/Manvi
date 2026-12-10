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

func TestPerToolLazyActivationAndIdleEviction(t *testing.T) {
	b := bus.New()
	r := NewRegistry(b)

	reg := func(name, group string, extended bool, schema string, requires ...string) {
		if err := r.Register(Tool{
			Schema:   llm.ToolSchema{Name: name, Description: name + " desc", InputSchema: json.RawMessage(schema)},
			Group:    group,
			Extended: extended,
			ReadOnly: true,
			Requires: requires,
			Handler:  func(context.Context, Call) Result { return Result{Text: name + " ok"} },
		}); err != nil {
			t.Fatal(err)
		}
	}

	reg("devcouncil_code_explore", GroupNav, false, `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)
	reg("devcouncil_code_cypher", GroupNav, true, `{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}`)
	reg("devcouncil_code_routes", GroupNav, true, `{"type":"object","properties":{"filter":{"type":"string"}}}`)
	reg("devcouncil_code_dead", GroupNav, true, `{"type":"object","properties":{"include_exempt":{"type":"boolean"}}}`)
	reg("ext_parent", GroupTask, true, `{"type":"object","properties":{}}`, "ext_dep")
	reg("ext_dep", GroupTask, true, `{"type":"object","properties":{}}`)

	r.EnableDynamic()

	// Search returns compact parameter hints for inactive Extended tools, and omits them for active tools.
	summaries := r.Search("code_")
	byName := map[string]ToolSummary{}
	for _, s := range summaries {
		byName[s.Name] = s
	}
	if byName["devcouncil_code_explore"].Params != "" {
		t.Errorf("active core tool should omit params hint, got %q", byName["devcouncil_code_explore"].Params)
	}
	if want := "query* (string), limit (integer)"; byName["devcouncil_code_cypher"].Params != want {
		t.Errorf("cypher params = %q, want %q", byName["devcouncil_code_cypher"].Params, want)
	}
	if want := "filter (string)"; byName["devcouncil_code_routes"].Params != want {
		t.Errorf("routes params = %q, want %q", byName["devcouncil_code_routes"].Params, want)
	}

	// Activating one specialized GroupNav tool does not activate sibling GroupNav tools.
	activated, err := r.Activate("devcouncil_code_cypher")
	if err != nil {
		t.Fatalf("Activate cypher: %v", err)
	}
	if len(activated) != 1 || activated[0] != "devcouncil_code_cypher" {
		t.Fatalf("activated = %v, want [devcouncil_code_cypher]", activated)
	}
	activeNames := map[string]bool{}
	for _, s := range r.ActiveSchemas() {
		activeNames[s.Name] = true
	}
	if !activeNames["devcouncil_code_cypher"] || !activeNames["devcouncil_code_explore"] {
		t.Fatalf("expected explore and cypher active, got %v", activeNames)
	}
	if activeNames["devcouncil_code_routes"] || activeNames["devcouncil_code_dead"] {
		t.Fatalf("activating one nav tool must not activate sibling nav tools: %v", activeNames)
	}

	// Multi-tool activation in a single call.
	activated, err = r.Activate("devcouncil_code_routes", "ext_parent")
	if err != nil {
		t.Fatalf("Activate multiple: %v", err)
	}
	if len(activated) != 2 {
		t.Fatalf("activated = %v, want 2 tools", activated)
	}

	// Optional idle-schema eviction: keep recently used tools, core tools, and dependencies of active tools.
	r.SetIdleEvictTurns(2)
	if evicted := r.AdvanceTurn(); len(evicted) != 0 {
		t.Fatalf("turn 1 should not evict yet, got %v", evicted)
	}
	// Invoke cypher and ext_parent on turn 1 so they stay fresh (ext_dep is protected as ext_parent's prerequisite).
	if res := r.Run(context.Background(), Call{ID: "1", Name: "devcouncil_code_cypher"}); res.IsError {
		t.Fatalf("run cypher: %s", res.Text)
	}
	if res := r.Run(context.Background(), Call{ID: "2", Name: "ext_parent"}); res.IsError {
		t.Fatalf("run ext_parent: %s", res.Text)
	}
	// Turn 2: devcouncil_code_routes was idle since turn 0 (age 2) -> evicted;
	// devcouncil_code_explore is core -> kept; devcouncil_code_cypher & ext_parent used at turn 1 -> kept;
	// ext_dep idle since turn 0 but required by ext_parent -> kept.
	evicted := r.AdvanceTurn()
	if len(evicted) != 1 || evicted[0] != "devcouncil_code_routes" {
		t.Fatalf("turn 2 evicted = %v, want [devcouncil_code_routes]", evicted)
	}
	activeNames = map[string]bool{}
	for _, s := range r.ActiveSchemas() {
		activeNames[s.Name] = true
	}
	for _, want := range []string{"devcouncil_code_explore", "devcouncil_code_cypher", "ext_parent", "ext_dep"} {
		if !activeNames[want] {
			t.Errorf("expected %s to remain active after turn 2, got %v", want, activeNames)
		}
	}
}
