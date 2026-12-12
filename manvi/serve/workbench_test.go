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
		Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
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
	seed := func(method, params string) {
		t.Helper()
		if _, err := client.Workbench(t.Context(), method, json.RawMessage(params)); err != nil {
			t.Fatalf("seed %s: %v", method, err)
		}
	}
	seed("repositories.put", `{"request_id":"r","id":"repo","expected_revision":0,"name":"Manvi","identity_key":"clone:r"}`)
	seed("workspaces.put", `{"request_id":"w","id":"ws","expected_revision":0,"name":"Devtools","repository_ids":["repo"]}`)
	seed("items.put", `{"request_id":"t","id":"task","expected_revision":0,"title":"Fix startup lag","repository_ids":["repo"],"primary_repository_id":"repo"}`)

	options := Options{HardRules: true, Modules: []Module{WorkbenchModule{Client: client}}}
	requests := []Request{
		{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
		{ID: "suggest", Op: OpTasksSuggest, Params: json.RawMessage(`{}`)},
		{ID: "organize", Op: OpTasksOrganize, Params: json.RawMessage(`{}`)},
	}
	for _, method := range store.WorkbenchMethods() {
		requests = append(requests, Request{ID: "crud:" + method, Op: "work." + method, Params: json.RawMessage(`{}`)})
	}
	responses := roundTrip(t, options, requests...)
	by := make(map[string]Response, len(responses))
	for _, r := range responses {
		by[r.ID] = r
	}
	hello, ok := by["hello"]
	if !ok || !hello.OK {
		t.Fatalf("hello failed: %+v", hello)
	}
	helloResult := string(hello.Result)
	for _, active := range []string{OpTasksSuggest, OpTasksOrganize} {
		if !strings.Contains(helloResult, `"`+active+`"`) {
			t.Fatalf("hello did not negotiate active op %s", active)
		}
	}
	for _, method := range store.WorkbenchMethods() {
		if strings.Contains(helloResult, `"work.`+method+`"`) {
			t.Fatalf("hello unexpectedly negotiated removed CRUD proxy work.%s", method)
		}
	}
	if !by["suggest"].OK || !by["organize"].OK {
		t.Fatalf("active workbench ops failed: suggest=%+v organize=%+v", by["suggest"], by["organize"])
	}
	for _, method := range store.WorkbenchMethods() {
		r, exists := by["crud:"+method]
		if !exists || r.OK || r.Error == nil || r.Error.Code != ErrBadRequest {
			t.Fatalf("removed CRUD proxy work.%s was not refused with %s: %+v", method, ErrBadRequest, r)
		}
	}
}

func TestWorkbenchRegistrationIsDecoupledFromStoreWorkbenchMethods(t *testing.T) {
	// Verify structurally that workbench.go does not call store.WorkbenchMethods(),
	// so adding a method to DevCouncil's store.WorkbenchMethods() can never alter
	// hello.ops.
	file, err := parser.ParseFile(token.NewFileSet(), "workbench.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok && sel.Sel.Name == "WorkbenchMethods" {
			t.Errorf("workbench.go must not reference WorkbenchMethods(); board CRUD does not cross manvi serve")
		}
		return true
	})
}

func TestWorkbenchRequiresAnExplicitHostModule(t *testing.T) {
	responses := roundTrip(t, Options{}, Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)}, Request{ID: "work", Op: OpTasksSuggest})
	if strings.Contains(string(responses[0].Result), `"`+OpTasksSuggest+`"`) || responses[1].OK {
		t.Fatal("default server implicitly enabled workbench operations")
	}
	if err := New(&strings.Builder{}, Options{Modules: []Module{WorkbenchModule{}}}).Serve(t.Context(), strings.NewReader("")); err == nil {
		t.Fatal("nil workbench client was accepted")
	}
}

func TestEnhancementLifecycleUsesDirectStoreClientAndPreservesTaskEvidence(t *testing.T) {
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
	accepted := call("enhancements.accept", `{"request_id":"accept","id":"e","expected_revision":2,"expected_task_revision":1,"fields":["title"]}`)
	replayed := call("enhancements.accept", `{"request_id":"accept","id":"e","expected_revision":2,"expected_task_revision":1,"fields":["title"]}`)
	if string(accepted) != string(replayed) {
		t.Fatal("uncertain retry changed the receipt")
	}
	taskRaw := call("items.get", `{"id":"t"}`)
	var task struct {
		Item struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			Revision    int    `json:"revision"`
		} `json:"item"`
	}
	if err := json.Unmarshal(taskRaw, &task); err != nil {
		t.Fatal(err)
	}
	if task.Item.Title != "Resolve the E42 failure" || task.Item.Description != "Exact error E42" || task.Item.Revision != 2 {
		t.Fatalf("task evidence changed unexpectedly: %+v", task)
	}
	if _, err := client.Workbench(t.Context(), "enhancements.undo", json.RawMessage(`{"request_id":"undo-stale","id":"e","expected_revision":3,"expected_task_revision":1}`)); err == nil {
		t.Fatal("lost stale-undo refusal")
	} else {
		var refusal *store.WorkbenchError
		if !errors.As(err, &refusal) || refusal.Code != "revision_conflict" {
			t.Fatalf("lost stale-undo refusal code: %v", err)
		}
	}
	call("enhancements.undo", `{"request_id":"undo","id":"e","expected_revision":3,"expected_task_revision":2}`)
	listRaw := call("enhancements.list", `{"task_id":"t","limit":1}`)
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
