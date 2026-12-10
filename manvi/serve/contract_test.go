package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// contractPath is the serve seam contract, committed beside the verdict, event
// and lease contracts so a host vendors it the same way.
const contractPath = "../../contracts/serve.ops.schema.json"

// noServerControl stands in for a socket server where the contract only needs
// the ops it registers.
type noServerControl struct{}

func (noServerControl) Status() ServeStatusResult { return ServeStatusResult{} }
func (noServerControl) StopAll(context.Context, time.Duration) ServeStopAllResult {
	return ServeStopAllResult{}
}

// opsOf reports the ops a server advertises in hello.
func opsOf(t *testing.T, opts Options) []string {
	t.Helper()
	resp := roundTrip(t, opts, Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	if !resp.OK {
		t.Fatalf("hello failed: %+v", resp.Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	slices.Sort(hello.Ops)
	return hello.Ops
}

func currentContract(t *testing.T) ServeContractDocument {
	t.Helper()
	// Configure never spawns dcstore; constructing a store.Client directly lets
	// contract generation and verification run without building the Rust binary.
	client := store.New("/nonexistent/dcstore-contract", filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	failure := func(err error) string { return err.Error() }
	managed, err := NewManagedRunner(client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("contract test starts no session")
	}, failure)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = managed.Close() })
	runner, err := NewEnhancementRunner(client, func(context.Context, string, string) (llm.Provider, error) {
		return nil, errors.New("contract test resolves no provider")
	}, failure)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	verify, err := NewVerifyRunner(VerifyDeps{
		Client: client, Critic: &scriptedCritic{}, Devmap: func(string) DevmapClient { return &fakeDevmap{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = verify.Close() })

	scan, err := NewScanRunner(ScanDeps{
		Devmap: func(string) ScanDevmap { return &scanFakeDevmap{} },
		Text:   func(string) ScanText { return &scanFakeText{} },
		Board:  &scanFakeBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scan.Close() })

	baseServer := New(io.Discard, Options{})
	if baseServer.configErr != nil {
		t.Fatalf("base server config: %v", baseServer.configErr)
	}
	fullServer := New(io.Discard, Options{Modules: []Module{
		WorkbenchModule{Client: client, Runner: runner, Managed: managed, Scan: scan, Verify: verify, Configuration: &EnhancementConfiguration{}},
		DevmapModule{ForRoot: func(string) DevmapClient { return &fakeDevmap{} }},
		HarnessModule{Resolver: &HarnessResolver{Reserved: func(string) []string { return nil }}},
		ControlModule{Control: noServerControl{}},
	}})
	if fullServer.configErr != nil {
		t.Fatalf("full server config: %v", fullServer.configErr)
	}

	doc, err := BuildServeContract(baseServer.router.operations(), fullServer.router)
	if err != nil {
		t.Fatalf("BuildServeContract: %v", err)
	}
	return doc
}

func encodeContract(t *testing.T, c ServeContractDocument) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func defObject(t *testing.T, doc ServeContractDocument, name string) (props map[string]any, required []string) {
	t.Helper()
	raw, ok := doc.Defs[name]
	if !ok {
		t.Fatalf("$defs.%s is missing from contract", name)
	}
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("$defs.%s is not an object schema", name)
	}
	props, _ = m["properties"].(map[string]any)
	if reqRaw, ok := m["required"].([]any); ok {
		for _, r := range reqRaw {
			if s, ok := r.(string); ok {
				required = append(required, s)
			}
		}
	} else if reqStr, ok := m["required"].([]string); ok {
		required = reqStr
	}
	return props, required
}

// The contract is what a host's test reads to learn which fields it may send
// and which ops it may name. Every registered operation must declare both
// parameter and result schemas in the Draft 2020-12 contract.
func TestServeContractMatchesGoTypes(t *testing.T) {
	doc := currentContract(t)
	if doc.Schema != JSONSchemaDraft202012 {
		t.Fatalf("$schema = %q, want %q", doc.Schema, JSONSchemaDraft202012)
	}
	totalOps := len(doc.Ops.Always) + len(doc.Ops.Optional)
	if len(doc.Operations) != totalOps {
		t.Fatalf("operations map has %d entries, want %d (always=%d + optional=%d)", len(doc.Operations), totalOps, len(doc.Ops.Always), len(doc.Ops.Optional))
	}
	if totalOps != 91 {
		t.Fatalf("declared operations = %d, want 91", totalOps)
	}
	for _, op := range append(append([]string(nil), doc.Ops.Always...), doc.Ops.Optional...) {
		spec, ok := doc.Operations[op]
		if !ok {
			t.Errorf("operation %q missing from operations map", op)
			continue
		}
		if spec.Params == nil {
			t.Errorf("operation %q has nil params schema", op)
		}
		if spec.Result == nil {
			t.Errorf("operation %q has nil result schema", op)
		}
	}
	if len(doc.ErrorCodes) != 21 {
		t.Fatalf("error_codes has %d entries, want 21", len(doc.ErrorCodes))
	}
	for _, env := range []string{"Request", "Response", "Error", "ErrorCode"} {
		if _, ok := doc.Defs[env]; !ok {
			t.Errorf("$defs missing %q", env)
		}
	}

	want := encodeContract(t, doc)
	if os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		// #nosec G306 -- regenerates a tracked, published contract file; it is
		// world-readable like every other file in the repository.
		if err := os.WriteFile(contractPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read %s: %v (regenerate with MANVI_UPDATE_CONTRACT=1, then refresh contracts/CHECKSUMS)", contractPath, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s no longer matches the typed Router registry in manvi/serve.\n"+
			"Regenerate: MANVI_UPDATE_CONTRACT=1 go test ./serve -run TestServeContractMatchesGoTypes, "+
			"then refresh contracts/CHECKSUMS and re-vendor into Waylode.", contractPath)
	}
}

func TestDescribeTypeHandlesEmbeddedNullableOptionalityAndEnums(t *testing.T) {
	type embeddedBase struct {
		ID   string `json:"id"`
		Kind string `json:"kind" contract:"enum=alpha|beta"`
	}
	type sampleWire struct {
		embeddedBase
		Items     []string          `json:"items"`
		Labels    map[string]string `json:"labels"`
		OptNoOmit string            `json:"opt_no_omit" contract:"optional"`
		ReqOmit   string            `json:"req_omit,omitempty" contract:"required"`
		NonNull   []string          `json:"non_null" contract:"nonnull"`
	}

	b := newSchemaBuilder()
	b.registerStruct(reflect.TypeFor[sampleWire]())
	raw, ok := b.defs["SampleWire"].(map[string]any)
	if !ok {
		t.Fatalf("SampleWire not registered in $defs: %+v", b.defs)
	}
	props := raw["properties"].(map[string]any)
	req := raw["required"].([]string)

	// Embedded fields are flattened into properties.
	if _, ok := props["id"]; !ok {
		t.Errorf("embedded field id was not flattened into SampleWire")
	}
	kindProp, ok := props["kind"].(map[string]any)
	if !ok || !reflect.DeepEqual(kindProp["enum"], []any{"alpha", "beta"}) {
		t.Errorf("embedded enum field kind = %+v, want enum [alpha beta]", kindProp)
	}
	// Slices and maps are nullable by default; contract:"nonnull" overrides.
	if got := props["items"].(map[string]any)["type"]; !reflect.DeepEqual(got, []string{"array", "null"}) {
		t.Errorf("slice items type = %v, want [array null]", got)
	}
	if got := props["labels"].(map[string]any)["type"]; !reflect.DeepEqual(got, []string{"object", "null"}) {
		t.Errorf("map labels type = %v, want [object null]", got)
	}
	if got := props["non_null"].(map[string]any)["type"]; got != "array" {
		t.Errorf("nonnull slice type = %v, want array", got)
	}
	// JSON optionality is decoupled from Go omitempty.
	if slices.Contains(req, "opt_no_omit") {
		t.Errorf("opt_no_omit marked required despite contract:\"optional\"")
	}
	if !slices.Contains(req, "req_omit") {
		t.Errorf("req_omit not marked required despite contract:\"required\"")
	}
}

func loadCommittedContract(t *testing.T) ServeContractDocument {
	t.Helper()
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed ServeContractDocument
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	return committed
}

// harness.resolve is an optional op and every field this change added to an
// existing shape is optional: it is declared in the committed contract, under
// ops.optional and never ops.always, with its params and result types.
func TestServeContractDeclaresTheHarnessPlaneAdditively(t *testing.T) {
	committed := loadCommittedContract(t)
	if !slices.Contains(committed.Ops.Optional, OpHarnessResolve) {
		t.Fatalf("%s is not under ops.optional in the committed contract", OpHarnessResolve)
	}
	if slices.Contains(committed.Ops.Always, OpHarnessResolve) {
		t.Fatalf("%s is under ops.always: an op added within protocol 1 is optional", OpHarnessResolve)
	}
	if committed.Protocol != ProtocolVersion || ProtocolVersion != 1 {
		t.Fatalf("protocol = %d: this change is additive and does not move it", committed.Protocol)
	}
	for _, c := range []struct{ typ, field string }{
		{"PrepareParams", "harness_digest"},
		{"PrepareResult", "prefix_moved"},
		{"PrepareResult", "prefix_note"},
		{"ManagedPrepared", "harness_digest"},
		{"ManagedPrepared", "harness_recovery"},
		{"ManagedPrepareParams", "harness"},
		{"HarnessResolveParams", "root"},
		{"HarnessResolveResult", "notes"},
	} {
		props, req := defObject(t, committed, c.typ)
		if _, ok := props[c.field]; !ok {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if slices.Contains(req, c.field) {
			t.Errorf("%s.%s is required: a field added within protocol 1 is optional", c.typ, c.field)
		}
	}
	paramsProps, _ := defObject(t, committed, "HarnessResolveParams")
	if paramsProps["spec"] == nil || paramsProps["session_id"] == nil {
		t.Fatalf("HarnessResolveParams does not declare session_id and spec: %+v", paramsProps)
	}
	resultProps, _ := defObject(t, committed, "HarnessResolveResult")
	for _, name := range []string{"sections", "roles", "skills", "digest", "rejected"} {
		if resultProps[name] == nil {
			t.Errorf("HarnessResolveResult does not declare %q", name)
		}
	}
}

// work.runs.managed.continue is an optional op, and the one member it adds to an
// existing shape (max_continuations on the managed prepare) is optional.
func TestServeContractDeclaresManagedContinueAdditively(t *testing.T) {
	committed := loadCommittedContract(t)
	if !slices.Contains(committed.Ops.Optional, opManagedContinue) || slices.Contains(committed.Ops.Always, opManagedContinue) {
		t.Fatalf("%s must be under ops.optional and not ops.always in the committed contract", opManagedContinue)
	}
	if committed.Protocol != ProtocolVersion || ProtocolVersion != 1 {
		t.Fatalf("protocol = %d: this change is additive and does not move it", committed.Protocol)
	}
	for _, c := range []struct {
		typ, field string
		required   bool
	}{
		{"ManagedPrepareParams", "max_continuations", false},
		{"ManagedContinueParams", "id", true},
		{"ManagedContinueParams", "request_id", false},
		{"ManagedContinueParams", "message", false},
		{"ManagedContinueResult", "state", true},
		{"ManagedContinueResult", "turn", true},
		{"ManagedContinueResult", "max_turns", true},
		{"ManagedContinueResult", "idle_deadline", false},
	} {
		props, req := defObject(t, committed, c.typ)
		if props[c.field] == nil {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if slices.Contains(req, c.field) != c.required {
			t.Errorf("%s.%s required = %t, want %t", c.typ, c.field, slices.Contains(req, c.field), c.required)
		}
	}
	if laneFor(opManagedContinue) != "managed-continue" || laneFor(opManagedContinue) == laneFor("work.runs.managed.prepare") {
		t.Fatalf("%s runs on lane %q", opManagedContinue, laneFor(opManagedContinue))
	}
	if deadlineFor(opManagedContinue) <= continueSendBudget {
		t.Fatalf("the op's deadline %s does not outlast the delivery budget %s", deadlineFor(opManagedContinue), continueSendBudget)
	}
}

// serve.status, serve.stop_all and serve.takeover belong to a socket-served
// server. They are optional ops, and every member of their shapes is declared.
func TestServeContractDeclaresTheSocketServerOpsAdditively(t *testing.T) {
	committed := loadCommittedContract(t)
	for _, op := range []string{OpServeStatus, OpServeStopAll, OpServeTakeover} {
		if !slices.Contains(committed.Ops.Optional, op) || slices.Contains(committed.Ops.Always, op) {
			t.Errorf("%s must be under ops.optional and not ops.always in the committed contract", op)
		}
	}
	if committed.Protocol != ProtocolVersion || ProtocolVersion != 1 {
		t.Fatalf("protocol = %d: this change is additive and does not move it", committed.Protocol)
	}
	for _, c := range []struct {
		typ, field string
		required   bool
	}{
		{"ServeStatusResult", "protocol", true},
		{"ServeStatusResult", "owner_id", true},
		{"ServeStatusResult", "process_id", true},
		{"ServeStatusResult", "controller", true},
		{"ServeStatusResult", "jobs", true},
		{"ServeStatusResult", "idle_exit_ms", true},
		{"ServeJob", "id", true},
		{"ServeJob", "owner_id", true},
		{"ServeJob", "session_id", true},
		{"ServeJob", "process_id", true},
		{"ServeJob", "phase", true},
		{"ServeJob", "provider", false},
		{"ServeJob", "activated", true},
		{"ServeJob", "continue", false},
		{"ServeStopAllParams", "wait_ms", false},
		{"ServeStopAllResult", "stopped", true},
		{"ServeStopAllResult", "pending", true},
		{"ServeTakeoverResult", "controller", true},
		{"ServeTakeoverResult", "took_over", true},
	} {
		props, req := defObject(t, committed, c.typ)
		if props[c.field] == nil {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if slices.Contains(req, c.field) != c.required {
			t.Errorf("%s.%s required = %t, want %t", c.typ, c.field, slices.Contains(req, c.field), c.required)
		}
	}
}

// The host's own check is only as good as the field set it reads; pin the one
// field whose absence caused the drift this contract exists to catch.
func TestServeContractDeclaresScopeAllowedCommands(t *testing.T) {
	props, _ := defObject(t, currentContract(t), "HostScope")
	if _, ok := props["allowed_commands"]; !ok {
		t.Fatal("HostScope does not declare allowed_commands")
	}
}
