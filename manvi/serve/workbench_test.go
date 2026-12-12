package serve

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestEnhancementConfigurationIsNegotiatedWithoutOpeningStorageOrProviders(t *testing.T) {
	root := t.TempDir()
	client := storeguard.NewClient(t, filepath.Join(root, "missing-store"), filepath.Join(root, "profile.sqlite"))
	t.Cleanup(client.Close)
	providerCalls := 0
	runner, err := NewEnhancementRunner(client, func(context.Context, string, string) (llm.Provider, error) {
		providerCalls++
		return nil, errors.New("configuration must not resolve a provider")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := runner.Close(); err != nil {
			t.Error(err)
		}
	})
	configuration := &EnhancementConfiguration{OK: true, Provider: "local", Model: "chosen-model", ModelSource: "llm.local.model", Providers: []string{"local", "anthropic"}}
	responses := roundTrip(t, Options{Modules: []Module{WorkbenchModule{Client: client, Runner: runner, Configuration: configuration}}},
		Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":2}`)},
		Request{ID: "configuration", Op: "work.enhancements.configuration"},
		Request{ID: "empty", Op: "work.enhancements.configuration", Params: json.RawMessage(`{}`)},
		Request{ID: "unknown", Op: "work.enhancements.configuration", Params: json.RawMessage(`{"provider":"other"}`)},
		Request{ID: "duplicate", Op: "work.enhancements.configuration", Params: json.RawMessage(`{"x":1,"\u0078":2}`)},
		Request{ID: "array", Op: "work.enhancements.configuration", Params: json.RawMessage(`[]`)},
	)
	if !responses[0].OK || !strings.Contains(string(responses[0].Result), `"work.enhancements.configuration"`) {
		t.Fatal("configuration was not negotiated")
	}
	for _, response := range responses[1:4] {
		var got EnhancementConfiguration
		if !response.OK || json.Unmarshal(response.Result, &got) != nil || got.Model != configuration.Model || got.ModelSource != configuration.ModelSource || len(got.Providers) != 2 {
			t.Fatalf("configuration result: %+v", response)
		}
	}
	for _, response := range responses[4:] {
		if response.OK || response.Error == nil || response.Error.Code != "invalid_input" {
			t.Fatalf("configuration accepted malformed input: %+v", response)
		}
	}
	if providerCalls != 0 {
		t.Fatal("configuration resolved a provider")
	}
	if _, err := os.Stat(client.DB); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configuration opened profile storage: %v", err)
	}
}

func TestWorkbenchHostProtocolReachesTheRealPersistentStore(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	// Board CRUD runs directly via store.Client.Workbench, not over manvi serve.
	for _, call := range []struct {
		method string
		params string
	}{
		{"repositories.put", `{"request_id":"r","id":"repo","expected_revision":0,"name":"Manvi","identity_key":"clone:r"}`},
		{"workspaces.put", `{"request_id":"w","id":"ws","expected_revision":0,"name":"Devtools","repository_ids":["repo"]}`},
		{"items.put", `{"request_id":"t","id":"task","expected_revision":0,"title":"Fix startup lag","repository_ids":["repo"],"primary_repository_id":"repo"}`},
	} {
		if _, err := client.Workbench(t.Context(), call.method, json.RawMessage(call.params)); err != nil {
			t.Fatalf("seed %s failed: %v", call.method, err)
		}
	}
	if _, err := client.Workbench(t.Context(), "items.put", json.RawMessage(`{"request_id":"stale","id":"task","expected_revision":0,"title":"Overwrite","repository_ids":["repo"],"primary_repository_id":"repo"}`)); err == nil {
		t.Fatal("stale items.put unexpectedly succeeded")
	} else {
		var refusal *store.WorkbenchError
		if !errors.As(err, &refusal) || refusal.Code != "revision_conflict" {
			t.Fatalf("typed conflict lost: %v", err)
		}
	}
	boardRaw, err := client.Workbench(t.Context(), "items.list", json.RawMessage(`{"workspace_id":"ws"}`))
	if err != nil {
		t.Fatalf("items.list failed: %v", err)
	}
	var board struct {
		Total int `json:"total"`
		Shown int `json:"shown"`
	}
	if err := json.Unmarshal(boardRaw, &board); err != nil {
		t.Fatal(err)
	}
	if board.Total != 1 || board.Shown != 1 {
		t.Fatalf("board = %s", boardRaw)
	}

	// Over the v2 wire, WorkbenchModule advertises only typed Go-owned ops
	// (never the 58 untyped dc-store CRUD proxies) and reaches the same store.
	options := Options{HardRules: true, Modules: []Module{WorkbenchModule{Client: client}}}
	responses := byID(t, roundTrip(t, options,
		Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":2}`)},
		Request{ID: "suggest", Op: OpTasksSuggest, Params: json.RawMessage(`{}`)},
		Request{ID: "crud", Op: "work.items.list", Params: json.RawMessage(`{"workspace_id":"ws"}`)},
	), "hello", "suggest", "crud")
	if !responses[0].OK {
		t.Fatalf("hello failed: %+v", responses[0])
	}
	for _, method := range store.WorkbenchMethods() {
		if strings.Contains(string(responses[0].Result), `"work.`+method+`"`) {
			t.Fatalf("hello advertised untyped proxy work.%s under protocol v2", method)
		}
	}
	if !strings.Contains(string(responses[0].Result), `"`+OpTasksSuggest+`"`) {
		t.Fatalf("hello did not advertise %s: %s", OpTasksSuggest, responses[0].Result)
	}
	if !responses[1].OK {
		t.Fatalf("typed workbench op %s failed: %+v", OpTasksSuggest, responses[1])
	}
	if responses[2].OK || responses[2].Error == nil || responses[2].Error.Code != ErrBadRequest {
		t.Fatalf("untyped CRUD proxy work.items.list was not rejected with E_BAD_REQUEST: %+v", responses[2])
	}
}

func TestWorkbenchDefaultOmitsLegacyCRUDProxies(t *testing.T) {
	client := storeguard.NewClient(t, filepath.Join(t.TempDir(), "missing-store"), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	responses := roundTrip(t, Options{HardRules: true, Modules: []Module{WorkbenchModule{Client: client}}},
		Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":2}`)},
		Request{ID: "list", Op: "work.items.list", Params: json.RawMessage(`{}`)},
		Request{ID: "put", Op: "work.items.put", Params: json.RawMessage(`{}`)},
	)
	if !responses[0].OK {
		t.Fatalf("hello failed: %+v", responses[0])
	}
	var hello HelloResult
	if err := json.Unmarshal(responses[0].Result, &hello); err != nil {
		t.Fatal(err)
	}
	for _, method := range store.WorkbenchMethods() {
		if slices.Contains(hello.Ops, "work."+method) {
			t.Fatalf("WorkbenchModule advertised untyped CRUD proxy work.%s", method)
		}
	}
	for _, r := range responses[1:] {
		if r.OK || r.Error == nil || r.Error.Code != ErrBadRequest || !strings.Contains(r.Error.Message, "unknown op") {
			t.Fatalf("WorkbenchModule did not refuse %s as unknown op: %+v", r.ID, r)
		}
	}
}

func TestWorkbenchRegistrationIsDecoupledFromStoreWorkbenchMethods(t *testing.T) {
	// Verify structurally that workbench.go does not call store.WorkbenchMethods(),
	// so adding a method to DevCouncil's store.WorkbenchMethods() can never alter
	// hello.ops under protocol v2.
	file, err := parser.ParseFile(token.NewFileSet(), "workbench.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "WorkbenchMethods" {
			t.Errorf("workbench.go must not reference WorkbenchMethods(); protocol v2 serves only explicitly typed operations")
		}
		return true
	})
}

func TestWorkbenchRequiresAnExplicitHostModule(t *testing.T) {
	responses := roundTrip(t, Options{}, Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":2}`)}, Request{ID: "work", Op: OpTasksSuggest})
	if strings.Contains(string(responses[0].Result), `"`+OpTasksSuggest+`"`) || responses[1].OK {
		t.Fatal("default server implicitly enabled workbench operations")
	}
	if err := New(&strings.Builder{}, Options{Modules: []Module{WorkbenchModule{}}}).Serve(t.Context(), strings.NewReader("")); err == nil {
		t.Fatal("nil workbench client was accepted")
	}
}

func TestEnhancementLifecycleUsesTheHostBoundaryAndPreservesTaskEvidence(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	call := func(method, params string) json.RawMessage {
		t.Helper()
		res, err := client.Workbench(t.Context(), method, json.RawMessage(params))
		if err != nil {
			t.Fatalf("%s failed: %v", method, err)
		}
		return res
	}
	call("repositories.put", `{"request_id":"r","id":"r","expected_revision":0,"name":"Manvi","identity_key":"local:r"}`)
	call("items.put", `{"request_id":"t","id":"t","expected_revision":0,"title":"fix bug","description":"Exact error E42","repository_ids":["r"],"primary_repository_id":"r"}`)
	call("enhancements.create", `{"request_id":"create","id":"e","expected_revision":0,"task_id":"t","source_revision":1,"fields":["title"],"provider":"local","model":"test-model"}`)
	call("enhancements.complete", `{"request_id":"complete","id":"e","expected_revision":1,"title":"Resolve the E42 failure"}`)
	accept1 := call("enhancements.accept", `{"request_id":"accept","id":"e","expected_revision":2,"expected_task_revision":1,"fields":["title"]}`)
	accept2 := call("enhancements.accept", `{"request_id":"accept","id":"e","expected_revision":2,"expected_task_revision":1,"fields":["title"]}`)
	taskAfter := call("items.get", `{"id":"t"}`)
	if _, err := client.Workbench(t.Context(), "enhancements.undo", json.RawMessage(`{"request_id":"undo-stale","id":"e","expected_revision":3,"expected_task_revision":1}`)); err == nil {
		t.Fatal("stale undo unexpectedly succeeded")
	} else {
		var refusal *store.WorkbenchError
		if !errors.As(err, &refusal) || refusal.Code != "revision_conflict" {
			t.Fatalf("lost stale-undo refusal: %v", err)
		}
	}
	call("enhancements.undo", `{"request_id":"undo","id":"e","expected_revision":3,"expected_task_revision":2}`)
	listRaw := call("enhancements.list", `{"task_id":"t","limit":1}`)
	if string(accept1) != string(accept2) {
		t.Fatal("uncertain retry changed the receipt")
	}
	var task struct {
		Item struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			Revision    int    `json:"revision"`
		} `json:"item"`
	}
	if err := json.Unmarshal(taskAfter, &task); err != nil {
		t.Fatal(err)
	}
	if task.Item.Title != "Resolve the E42 failure" || task.Item.Description != "Exact error E42" || task.Item.Revision != 2 {
		t.Fatalf("task evidence changed unexpectedly: %+v", task)
	}
	var listing struct {
		Total int `json:"total"`
		Items []struct {
			State string `json:"state"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listRaw, &listing); err != nil {
		t.Fatal(err)
	}
	if listing.Total != 1 || len(listing.Items) != 1 || listing.Items[0].State != "undone" {
		t.Fatalf("invalid enhancement listing: %+v", listing)
	}
}

func TestWorkbenchHostErrorSetsRetryableByStoreCode(t *testing.T) {
	cases := []struct {
		code      string
		retryable bool
	}{
		{"busy", true},
		{"unavailable", true},
		{"invalid_input", false},
		{"not_found", false},
		{"revision_conflict", false},
		{"request_conflict", false},
		{"closed", false},
		{"unreadable_remainder", false},
		{"unknown_code", false},
	}
	for _, tc := range cases {
		got := workbenchHostError("workbench", &store.WorkbenchError{Code: tc.code, Message: "detail"})
		if got.Code != tc.code || got.Message != "detail" || got.Retryable != tc.retryable {
			t.Errorf("code %q: got %+v, want retryable=%v", tc.code, got, tc.retryable)
		}
	}

	typedRetryable := &Error{Code: ErrHarnessBusy, Message: "held", Retryable: true}
	if got := workbenchHostError("workbench", typedRetryable); got != typedRetryable || !got.Retryable {
		t.Errorf("typed retryable *Error was not preserved: got %+v", got)
	}
	typedTerminal := &Error{Code: ErrBadRoot, Message: "not a repo", Retryable: false}
	if got := workbenchHostError("workbench", typedTerminal); got != typedTerminal || got.Retryable {
		t.Errorf("typed terminal *Error was not preserved: got %+v", got)
	}
}
