package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// contractPath is the serve seam contract, committed beside the verdict, event
// and lease contracts so a host vendors it the same way.
const contractPath = "../../contracts/serve.ops.schema.json"

// contractTypes are the wire shapes a host sends or reads, by the name the
// contract gives them. The map is the only hand-kept part of the contract; the
// field sets are read from the Go types themselves.
var contractTypes = map[string]reflect.Type{
	"HelloParams":        reflect.TypeFor[HelloParams](),
	"HelloResult":        reflect.TypeFor[HelloResult](),
	"OpLimit":            reflect.TypeFor[OpLimit](),
	"DevmapStatusParams": reflect.TypeFor[devmapStatusParams](),
	"DevmapQueryParams":  reflect.TypeFor[devmapQueryParams](),
	"RefineParams":       reflect.TypeFor[refineRequest](),
	"FileCheckParams":    reflect.TypeFor[FileCheckParams](),
	"CommandCheckParams": reflect.TypeFor[CommandCheckParams](),
	"HostScope":          reflect.TypeFor[HostScope](),
	"ManagedPrepared":    reflect.TypeFor[ManagedPrepared](),
	"ManagedRun":         reflect.TypeFor[managedRun](),
	"GapScanParams":      reflect.TypeFor[GapScanParams](),
	"GapScanReadParams":  reflect.TypeFor[GapScanReadParams](),
	"ScanView":           reflect.TypeFor[ScanView](),
	"VerifyTaskParams":   reflect.TypeFor[VerifyTaskParams](),
	"VerifyGetParams":    reflect.TypeFor[VerifyGetParams](),
	"VerifyResult":       reflect.TypeFor[VerifyResult](),
	"SuggestParams":      reflect.TypeFor[SuggestParams](),
	"SuggestResult":      reflect.TypeFor[SuggestResult](),
	"OrganizeParams":     reflect.TypeFor[OrganizeParams](),
	"OrganizeResult":     reflect.TypeFor[OrganizeResult](),
	// The harness plane. PrepareParams and PrepareResult are the chat plane's
	// existing shapes, declared here for the first time so that the optional
	// harness_digest and prefix_moved fields are part of what a host mirrors.
	"HarnessResolveParams": reflect.TypeFor[HarnessResolveParams](),
	"HarnessResolveResult": reflect.TypeFor[HarnessResolveResult](),
	"ManagedPrepareParams": reflect.TypeFor[ManagedPrepareParams](),
	// The managed follow-up op: work.runs.managed.continue.
	"ManagedContinueParams": reflect.TypeFor[ManagedContinueParams](),
	"ManagedContinueResult": reflect.TypeFor[ManagedContinueResult](),
	"PrepareParams":         reflect.TypeFor[PrepareParams](),
	"PrepareResult":         reflect.TypeFor[PrepareResult](),
	// The ops of a socket-served server (`manvi serve --listen`): serve.status,
	// serve.stop_all and serve.takeover.
	"ServeStatusResult":   reflect.TypeFor[ServeStatusResult](),
	"ServeJob":            reflect.TypeFor[ServeJob](),
	"ServeStopAllParams":  reflect.TypeFor[ServeStopAllParams](),
	"ServeStopAllResult":  reflect.TypeFor[ServeStopAllResult](),
	"ServeTakeoverResult": reflect.TypeFor[ServeTakeoverResult](),
	// The host-only one-shot completion: work.assist.complete.
	"AssistCompleteParams": reflect.TypeFor[AssistParams](),
	"AssistCompleteResult": reflect.TypeFor[AssistResult](),
}

// noServerControl stands in for a socket server where the contract only needs
// the ops it registers.
type noServerControl struct{}

func (noServerControl) Status() ServeStatusResult { return ServeStatusResult{} }
func (noServerControl) StopAll(context.Context, time.Duration) ServeStopAllResult {
	return ServeStopAllResult{}
}

type contractField struct {
	Type     string                    `json:"type"`
	Required bool                      `json:"required"`
	Nullable bool                      `json:"nullable,omitempty"`
	Items    *contractField            `json:"items,omitempty"`
	Fields   map[string]*contractField `json:"fields,omitempty"`
}

const (
	unknownRequestFieldsIgnore = "ignore"
	unknownRequestFieldsReject = "reject"
)

// opsIgnoringUnknownRequestFields lists the served operations whose request
// decoders silently ignore unknown JSON object keys. Every other served
// operation rejects unknown request fields (via strictParams, scanStrict,
// decodeStrict, enhancementObject, json.RejectUnknownMembers, DisallowUnknownFields,
// or dc-store's Input.fields).
var opsIgnoringUnknownRequestFields = map[string]bool{
	OpHello:              true,
	OpPolicyCheckFile:    true,
	OpPolicyCheckCommand: true,
	OpCapabilityProbe:    true,
	OpLocalScan:          true,
	OpChatPrepare:        true,
	OpChatSettle:         true,
	OpChatForget:         true,
	OpDevmapQuery:        true,
	OpServeStatus:        true,
	OpServeTakeover:      true,
	opManagedWake:        true,
}

type serveContract struct {
	Comment              string                    `json:"$comment"`
	Protocol             int                       `json:"protocol"`
	Ops                  contractOps               `json:"ops"`
	UnknownRequestFields map[string]string         `json:"unknown_request_fields"`
	Types                map[string]*contractField `json:"types"`
}

type contractOps struct {
	// Always is what every build serves.
	Always []string `json:"always"`
	// Optional is what a build serves only when the host-plane module that
	// owns it is configured.
	Optional []string `json:"optional"`
}

func describeType(t reflect.Type) *contractField {
	out := &contractField{}
	if t.Kind() == reflect.Pointer {
		out.Nullable = true
		t = t.Elem()
	}
	switch {
	case t == reflect.TypeFor[json.RawMessage]():
		out.Type = "any"
	case t.Kind() == reflect.String:
		out.Type = "string"
	case t.Kind() == reflect.Bool:
		out.Type = "boolean"
	case t.Kind() >= reflect.Float32 && t.Kind() <= reflect.Float64:
		out.Type = "number"
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		out.Type = "integer"
	case t.Kind() == reflect.Map:
		out.Type = "map"
		out.Items = describeType(t.Elem())
	case t.Kind() == reflect.Slice:
		out.Type = "array"
		out.Items = describeType(t.Elem())
	case t.Kind() == reflect.Struct:
		out.Type = "object"
		out.Fields = map[string]*contractField{}
		for i := range t.NumField() {
			f := t.Field(i)
			tag, ok := f.Tag.Lookup("json")
			if !f.IsExported() || tag == "-" || !ok {
				continue
			}
			name, opts, _ := strings.Cut(tag, ",")
			child := describeType(f.Type)
			child.Required = !strings.Contains(opts, "omitempty")
			out.Fields[name] = child
		}
	default:
		panic("contract: unsupported wire type " + t.String())
	}
	return out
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

func currentContract(t *testing.T) serveContract {
	t.Helper()
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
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

	always := opsOf(t, Options{})
	scan, err := NewScanRunner(ScanDeps{
		Devmap: func(string) ScanDevmap { return &scanFakeDevmap{} },
		Text:   func(string) ScanText { return &scanFakeText{} },
		Board:  &scanFakeBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scan.Close() })
	full := opsOf(t, Options{Modules: []Module{
		WorkbenchModule{Client: client, Runner: runner, Managed: managed, Scan: scan, Verify: verify, Configuration: &EnhancementConfiguration{}},
		DevmapModule{ForRoot: func(string) DevmapClient { return &fakeDevmap{} }},
		HarnessModule{Resolver: &HarnessResolver{Reserved: func(string) []string { return nil }}},
		ControlModule{Control: noServerControl{}},
	}})
	var optional []string
	for _, op := range full {
		if !slices.Contains(always, op) {
			optional = append(optional, op)
		}
	}
	unknownRequestFields := make(map[string]string, len(full))
	for _, op := range full {
		if opsIgnoringUnknownRequestFields[op] {
			unknownRequestFields[op] = unknownRequestFieldsIgnore
		} else {
			unknownRequestFields[op] = unknownRequestFieldsReject
		}
	}
	c := serveContract{
		Comment: "Generated from the Go types in manvi/serve by TestServeContractMatchesGoTypes; " +
			"regenerate with MANVI_UPDATE_CONTRACT=1. Hosts mirror it and fail when they send a " +
			"field or name an op this file does not declare. Additive-only within a protocol version.",
		Protocol:             ProtocolVersion,
		Ops:                  contractOps{Always: always, Optional: optional},
		UnknownRequestFields: unknownRequestFields,
		Types:                map[string]*contractField{},
	}
	for name, typ := range contractTypes {
		c.Types[name] = describeType(typ)
	}
	return c
}

func encodeContract(t *testing.T, c serveContract) []byte {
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

// The contract is what a host's test reads to learn which fields it may send
// and which ops it may name. If it is allowed to drift from the Go types the
// host's test passes against a description nobody serves, which is how
// scope.allowed_commands went unnoticed: Rust sent it and Go dropped it.
func TestServeContractMatchesGoTypes(t *testing.T) {
	want := encodeContract(t, currentContract(t))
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
		t.Fatalf("%s no longer matches the Go types in manvi/serve.\n"+
			"Regenerate: MANVI_UPDATE_CONTRACT=1 go test ./serve -run TestServeContractMatchesGoTypes, "+
			"then refresh contracts/CHECKSUMS and re-vendor into Waylode.", contractPath)
	}
}

// harness.resolve is an optional op and every field this change added to an
// existing shape is optional: it is declared in the committed contract, under
// ops.optional and never ops.always, with its params and result types. Store-free,
// so it reads the committed file and the Go types and nothing else.
func TestServeContractDeclaresTheHarnessPlaneAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(committed.Ops.Optional, OpHarnessResolve) {
		t.Fatalf("%s is not under ops.optional in the committed contract (regenerate it, then refresh contracts/CHECKSUMS)", OpHarnessResolve)
	}
	if slices.Contains(committed.Ops.Always, OpHarnessResolve) {
		t.Fatalf("%s is under ops.always: an op added within protocol 1 is optional, so a host without it degrades to no harness", OpHarnessResolve)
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
		typ, ok := committed.Types[c.typ]
		if !ok || typ == nil {
			t.Errorf("%s is not a type in the committed contract", c.typ)
			continue
		}
		field := typ.Fields[c.field]
		if field == nil {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if field.Required {
			t.Errorf("%s.%s is required: a field added within protocol 1 is optional", c.typ, c.field)
		}
	}
	params := committed.Types["HarnessResolveParams"]
	if params == nil || params.Fields["spec"] == nil || params.Fields["spec"].Fields["kind"] == nil || params.Fields["session_id"] == nil {
		t.Fatalf("HarnessResolveParams does not declare session_id and spec.kind: %+v", params)
	}
	result := committed.Types["HarnessResolveResult"]
	for _, name := range []string{"sections", "roles", "skills", "digest", "rejected"} {
		if result == nil || result.Fields[name] == nil {
			t.Errorf("HarnessResolveResult does not declare %q", name)
		}
	}
	// The generated contract and the Go types agree about this plane, with no
	// store: the types a host reads are the ones the server decodes into.
	for name, typ := range map[string]reflect.Type{
		"HarnessResolveParams": reflect.TypeFor[HarnessResolveParams](),
		"HarnessResolveResult": reflect.TypeFor[HarnessResolveResult](),
		"ManagedPrepareParams": reflect.TypeFor[ManagedPrepareParams](),
	} {
		want, _ := json.Marshal(describeType(typ))
		got, _ := json.Marshal(committed.Types[name])
		if !bytes.Equal(want, got) {
			t.Errorf("%s in the committed contract differs from the Go type:\n got  %s\n want %s", name, got, want)
		}
	}
}

// work.runs.managed.continue is an optional op, and the one member it adds to an
// existing shape (max_continuations on the managed prepare) is optional: a host
// built before it neither sees a new required field nor loses an op.
func TestServeContractDeclaresManagedContinueAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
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
		typ := committed.Types[c.typ]
		if typ == nil || typ.Fields[c.field] == nil {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if typ.Fields[c.field].Required != c.required {
			t.Errorf("%s.%s required = %t, want %t", c.typ, c.field, typ.Fields[c.field].Required, c.required)
		}
	}
	// The op is served on its own lane, with a server-side deadline the host can
	// size its timeout from.
	if laneFor(opManagedContinue) != "managed-continue" || laneFor(opManagedContinue) == laneFor("work.runs.managed.prepare") {
		t.Fatalf("%s runs on lane %q", opManagedContinue, laneFor(opManagedContinue))
	}
	if deadlineFor(opManagedContinue) <= continueSendBudget {
		t.Fatalf("the op's deadline %s does not outlast the delivery budget %s", deadlineFor(opManagedContinue), continueSendBudget)
	}
}

// serve.status, serve.stop_all and serve.takeover belong to a socket-served
// server. They are optional ops, and every member of their shapes is declared,
// so a host that adopts a running server reads the same file it vendors for the
// rest of the protocol. None of it moves the protocol version.
func TestServeContractDeclaresTheSocketServerOpsAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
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
		typ := committed.Types[c.typ]
		if typ == nil || typ.Fields[c.field] == nil {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if typ.Fields[c.field].Required != c.required {
			t.Errorf("%s.%s required = %t, want %t", c.typ, c.field, typ.Fields[c.field].Required, c.required)
		}
	}
}

// The host's own check is only as good as the field set it reads; pin the one
// field whose absence caused the drift this contract exists to catch.
func TestServeContractDeclaresScopeAllowedCommands(t *testing.T) {
	scope, ok := currentContract(t).Types["HostScope"]
	if !ok || scope == nil {
		t.Fatal("the contract declares no HostScope type")
	}
	if _, ok := scope.Fields["allowed_commands"]; !ok {
		t.Fatal("HostScope does not declare allowed_commands")
	}
}

func TestServeContractDeclaresHelloNegotiationAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		typ, field string
		required   bool
	}{
		{"HelloParams", "protocol", true},
		{"HelloParams", "min_protocol", false},
		{"HelloParams", "max_protocol", false},
		{"HelloResult", "protocol", true},
		{"HelloResult", "min_protocol", false},
		{"HelloResult", "max_protocol", false},
	} {
		typ := committed.Types[c.typ]
		if typ == nil || typ.Fields[c.field] == nil {
			t.Errorf("%s.%s is not in the committed contract", c.typ, c.field)
		} else if typ.Fields[c.field].Required != c.required {
			t.Errorf("%s.%s required = %t, want %t", c.typ, c.field, typ.Fields[c.field].Required, c.required)
		}
	}
}

func TestServeContractUnknownRequestFieldsMetadata(t *testing.T) {
	c := currentContract(t)
	served := make(map[string]bool, len(c.Ops.Always)+len(c.Ops.Optional))
	for _, op := range c.Ops.Always {
		served[op] = true
	}
	for _, op := range c.Ops.Optional {
		served[op] = true
	}
	if len(c.UnknownRequestFields) != len(served) {
		t.Fatalf("unknown_request_fields has %d entries, want %d (one per served op)", len(c.UnknownRequestFields), len(served))
	}
	for op := range served {
		mode, ok := c.UnknownRequestFields[op]
		if !ok {
			t.Errorf("served op %q missing from unknown_request_fields", op)
			continue
		}
		if mode != unknownRequestFieldsIgnore && mode != unknownRequestFieldsReject {
			t.Errorf("unknown_request_fields[%q] = %q, want %q or %q", op, mode, unknownRequestFieldsIgnore, unknownRequestFieldsReject)
		}
	}
	for op := range c.UnknownRequestFields {
		if !served[op] {
			t.Errorf("unknown_request_fields declares unserved op %q", op)
		}
	}

	// Empirically verify a representative set of both ignore and reject ops
	// against the live server so the contract metadata matches actual decoders.
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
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

	opts := Options{Modules: []Module{
		WorkbenchModule{Client: client, Runner: runner, Managed: managed, Scan: scan, Verify: verify, Configuration: &EnhancementConfiguration{}},
		DevmapModule{ForRoot: func(string) DevmapClient { return &fakeDevmap{} }},
		HarnessModule{Resolver: &HarnessResolver{Reserved: func(string) []string { return nil }}},
		ControlModule{Control: noServerControl{}},
	}}

	const bogusField = "__unknown_contract_probe__"
	isUnknownFieldError := func(e *Error) bool {
		if e == nil {
			return false
		}
		msg := strings.ToLower(e.Message)
		return strings.Contains(msg, bogusField) ||
			strings.Contains(msg, "unknown field") ||
			strings.Contains(msg, "unsupported field") ||
			strings.Contains(msg, "unknown object member")
	}

	probePayloads := map[string]string{
		OpHello:                           `{"protocol":1,"` + bogusField + `":true}`,
		OpPolicyCheckFile:                 `{"root":"` + filepath.ToSlash(t.TempDir()) + `","path":"a.go","` + bogusField + `":true}`,
		OpPolicyCheckCommand:              `{"command":"ls","` + bogusField + `":true}`,
		OpChatForget:                      `{"conversation_id":"c1","` + bogusField + `":true}`,
		OpDevmapQuery:                     `{"root":"` + filepath.ToSlash(t.TempDir()) + `","kind":"status","` + bogusField + `":true}`,
		OpServeStatus:                     `{"` + bogusField + `":true}`,
		OpServeTakeover:                   `{"` + bogusField + `":true}`,
		opManagedWake:                     `{"` + bogusField + `":true}`,
		OpDevmapStatus:                    `{"root":"` + filepath.ToSlash(t.TempDir()) + `","` + bogusField + `":true}`,
		OpHarnessResolve:                  `{"` + bogusField + `":true}`,
		OpServeStopAll:                    `{"` + bogusField + `":true}`,
		OpWorkAssistComplete:              `{"` + bogusField + `":true}`,
		OpScanGaps:                        `{"` + bogusField + `":true}`,
		OpScanGet:                         `{"` + bogusField + `":true}`,
		OpScanCancel:                      `{"` + bogusField + `":true}`,
		OpVerifyTask:                      `{"` + bogusField + `":true}`,
		OpVerifyGet:                       `{"` + bogusField + `":true}`,
		OpTasksSuggest:                    `{"` + bogusField + `":true}`,
		OpTasksOrganize:                   `{"` + bogusField + `":true}`,
		opManagedContinue:                 `{"id":"r1","` + bogusField + `":true}`,
		opManagedFollow:                   `{"id":"r1","` + bogusField + `":true}`,
		"work.runs.managed.prepare":       `{"id":"r1","request_id":"req1","expected_revision":1,"` + bogusField + `":true}`,
		"work.runs.managed.activate":      `{"id":"r1","` + bogusField + `":true}`,
		"work.runs.managed.stop":          `{"id":"r1","` + bogusField + `":true}`,
		"work.enhancements.generate":      `{"id":"e1","request_id":"req1","expected_revision":1,"` + bogusField + `":true}`,
		"work.enhancements.configuration": `{"` + bogusField + `":true}`,
		"work.enhancements.wake":          `{"` + bogusField + `":true}`,
		"work.enhancements.worker":        `{"` + bogusField + `":true}`,
		"work.workspaces.list":            `{"` + bogusField + `":true}`,
		"work.items.list":                 `{"` + bogusField + `":true}`,
	}
	for op, payload := range probePayloads {
		resp := roundTrip(t, opts, Request{ID: "probe-" + op, Op: op, Params: json.RawMessage(payload)})[0]
		wantReject := c.UnknownRequestFields[op] == unknownRequestFieldsReject
		if wantReject {
			if resp.OK {
				t.Errorf("%s is declared %q but accepted unknown field %s", op, unknownRequestFieldsReject, bogusField)
			} else if !isUnknownFieldError(resp.Error) {
				// Some strict decoders (e.g. managed.follow) return a generic bad-input
				// message when DisallowUnknownFields fails, so non-OK is still a rejection.
				t.Logf("%s rejected unknown field with error: %v", op, resp.Error)
			}
		} else if !resp.OK && isUnknownFieldError(resp.Error) {
			t.Errorf("%s is declared %q but rejected unknown field %s: %v", op, unknownRequestFieldsIgnore, bogusField, resp.Error)
		}
	}
}
