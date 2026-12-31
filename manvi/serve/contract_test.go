package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// contractPath is the serve seam contract, committed beside the verdict, event
// and lease contracts so a host vendors it the same way.
const contractPath = "../../contracts/serve.ops.schema.json"

// protocol1BaselinePath is the committed protocol 1 baseline snapshot used to
// enforce strict additive-only compatibility within protocol version 1.
const protocol1BaselinePath = "testdata/serve.ops.v1.baseline.json"

// deprecatedDevmapStatusParams preserves the protocol 1 DevmapStatusParams
// schema declaration until protocol 2. No runtime handler is registered.
type deprecatedDevmapStatusParams struct {
	Root string `json:"root"`
}

// deprecatedDevmapQueryParams preserves the protocol 1 DevmapQueryParams
// schema declaration until protocol 2. No runtime handler is registered.
type deprecatedDevmapQueryParams struct {
	Root          string   `json:"root"`
	Kind          string   `json:"kind"`
	Query         string   `json:"query,omitempty"`
	File          string   `json:"file,omitempty"`
	To            string   `json:"to,omitempty"`
	Depth         int      `json:"depth"`
	Limit         int      `json:"limit,omitempty"`
	Budget        int      `json:"budget,omitempty"`
	Route         string   `json:"route,omitempty"`
	Filter        string   `json:"filter,omitempty"`
	Exact         bool     `json:"exact,omitempty"`
	At            string   `json:"at,omitempty"`
	Since         string   `json:"since,omitempty"`
	MinConfidence float64  `json:"min_confidence,omitempty"`
	MinRung       string   `json:"min_rung,omitempty"`
	Targets       []string `json:"targets,omitempty"`
	Content       string   `json:"content,omitempty"`
}

// contractOpSpec binds a served operation to its parameter and result type
// names in the contract, or marks it as an opaque passthrough to a downstream
// service (such as dc-store).
type contractOpSpec struct {
	Params      string `json:"params,omitempty"`
	Result      string `json:"result,omitempty"`
	Passthrough string `json:"passthrough,omitempty"`
	Deprecated  bool   `json:"deprecated,omitempty"`
}

// deprecatedProtocol1Operations preserves schema declarations for optional ops
// retired at runtime within protocol 1 so protocol 1 consumers remain valid
// until a major protocol 2 bump. No runtime handlers are registered for them.
var deprecatedProtocol1Operations = map[string]struct {
	spec       contractOpSpec
	paramsType reflect.Type
}{
	"devmap.query":  {spec: contractOpSpec{Params: "DevmapQueryParams", Result: "RawJSON", Deprecated: true}, paramsType: reflect.TypeFor[deprecatedDevmapQueryParams]()},
	"devmap.status": {spec: contractOpSpec{Params: "DevmapStatusParams", Result: "RawJSON", Deprecated: true}, paramsType: reflect.TypeFor[deprecatedDevmapStatusParams]()},
}

// protocolCompatTopLevelTypes preserves wire envelope shapes and nested
// sub-structs that protocol v1 host tests reference directly by top-level key
// in serve.ops.schema.json. All operation request/response types are derived
// automatically from Router.Metadata().
var protocolCompatTopLevelTypes = []struct {
	name string
	typ  reflect.Type
}{
	// Wire envelopes.
	{"Request", reflect.TypeFor[Request]()},
	{"Response", reflect.TypeFor[Response]()},
	{"Error", reflect.TypeFor[Error]()},
	// Protocol v1 nested sub-structs preserved at top level for host test compatibility.
	{"OpLimit", reflect.TypeFor[OpLimit]()},
	{"HostScope", reflect.TypeFor[HostScope]()},
	{"ManagedRun", reflect.TypeFor[managedRun]()},
	{"ServeJob", reflect.TypeFor[ServeJob]()},
	{"ServeArmedFollow", reflect.TypeFor[ServeArmedFollow]()},
	{"ServeBlockedCheckout", reflect.TypeFor[ServeBlockedCheckout]()},
}

// contractTypeEnums records closed string enum domains by Go reflect.Type.
var contractTypeEnums = map[reflect.Type][]string{
	reflect.TypeFor[policy.Action]():   {string(policy.Allow), string(policy.Warn), string(policy.Deny)},
	reflect.TypeFor[policy.Severity](): {string(policy.Hard), string(policy.Soft), string(policy.WarnSeverity), string(policy.None)},
	reflect.TypeFor[Posture]():         {string(PostureDevCouncil), string(PostureHost)},
	reflect.TypeFor[ResourceTier]():    {string(ResourceTierClear), string(ResourceTierElevated), string(ResourceTierSevere)},
}

type fieldKey struct {
	owner reflect.Type
	name  string
}

// contractFieldEnums records closed string enum domains for plain string fields
// whose Go type is not a distinct named enum type.
var contractFieldEnums = map[fieldKey][]string{
	{reflect.TypeFor[HelloResult](), "posture"}:                {string(PostureDevCouncil), string(PostureHost)},
	{reflect.TypeFor[FileCheckParams](), "op"}:                 {"create", "modify", "delete", "write"},
	{reflect.TypeFor[WireMessage](), "role"}:                   {"user", "assistant", "tool"},
	{reflect.TypeFor[HarnessSpecRef](), "kind"}:                {"repo", "named", "inline"},
	{reflect.TypeFor[ManagedContinueParams](), "queue_action"}: {"resume", "clear"},
	{reflect.TypeFor[ManagedContinueResult](), "state"}:        {"delivered", "queued", "parked", "running", "unresolved", "ended"},
	{reflect.TypeFor[ScanView](), "state"}:                     {scanRunning, scanDone, scanDeadline, scanCancelled, scanFailed},
	{reflect.TypeFor[RefineGround](), "status"}:                {"grounded", "unavailable", "no_symbols"},
	{reflect.TypeFor[ServeArmedFollow](), "state"}:             {"ready", "launching"},
	{reflect.TypeFor[ServeBlockedCheckout](), "kind"}:          {"hold", "restore_failed"},
}

// contractFieldOptional marks fields of types this package does not own (and so
// cannot tag with contract:"optional") that were added within protocol 1. Such a
// field is optional in the contract even when the Go type always writes it: a
// protocol 1 host may be talking to a server from before the field existed, so
// it must not require it (checkProtocol1Additive).
var contractFieldOptional = map[fieldKey]bool{
	// DevCouncil's ReviewRecord gained an explicit verdict after protocol 1's
	// PRReviewResult.review_record shape was frozen.
	{reflect.TypeFor[dc.ReviewRecord](), "verdict"}: true,
	// DevCouncil's prgate.Report gained an explicit checks list after protocol 1's
	// PRReviewResult.pr_gate shape was frozen.
	{reflect.TypeFor[prgate.Report](), "checks"}: true,
}

// noServerControl stands in for a socket server where the contract only needs
// the ops it registers.
type noServerControl struct{}

func (noServerControl) Status(ctx context.Context) ServeStatusResult { return ServeStatusResult{} }
func (noServerControl) State(ctx context.Context) ServeStateResult   { return ServeStateResult{} }
func (noServerControl) StopAll(context.Context, time.Duration) ServeStopAllResult {
	return ServeStopAllResult{}
}

type contractField struct {
	Type      string                    `json:"type"`
	Required  bool                      `json:"required"`
	OmitEmpty bool                      `json:"omitempty,omitempty"`
	Nullable  bool                      `json:"nullable,omitempty"`
	Enum      []string                  `json:"enum,omitempty"`
	Items     *contractField            `json:"items,omitempty"`
	Fields    map[string]*contractField `json:"fields,omitempty"`
}

const (
	unknownRequestFieldsIgnore = "ignore"
	unknownRequestFieldsReject = "reject"
)

type reverseRPCOpDef struct {
	op         string
	paramsName string
	paramsType reflect.Type
	resultName string
	resultType reflect.Type
}

// reverseRPCOperations lists harness-to-host reverse-RPC operations invoked by
// Manvi over HostRPC. They are published under reverse_operations (separate
// from host-to-harness ops.always / ops.optional) so hosts can validate their
// handlers without treating them as operations served by Manvi.
var reverseRPCOperations = []reverseRPCOpDef{
	{
		op:         budget.OpBudgetReserve,
		paramsName: "BudgetReserveParams",
		paramsType: reflect.TypeFor[budget.HostReserveParams](),
		resultName: "BudgetReserveResult",
		resultType: reflect.TypeFor[budget.HostReserveResult](),
	},
	{
		op:         budget.OpBudgetTransportResult,
		paramsName: "BudgetTransportResultParams",
		paramsType: reflect.TypeFor[budget.HostTransportResultParams](),
	},
	{
		op:         budget.OpBudgetSettle,
		paramsName: "BudgetSettleParams",
		paramsType: reflect.TypeFor[budget.HostSettleParams](),
		resultName: "BudgetSettleResult",
		resultType: reflect.TypeFor[budget.HostSettleResult](),
	},
	{
		op:         budget.OpBudgetRetain,
		paramsName: "BudgetRetainParams",
		paramsType: reflect.TypeFor[budget.HostRetainParams](),
		resultName: "BudgetRetainResult",
		resultType: reflect.TypeFor[budget.HostRetainResult](),
	},
	{
		op:         OpHostBudgetAuthorizeCredit,
		paramsName: "BudgetAuthorizeCreditParams",
		paramsType: reflect.TypeFor[BudgetAuthorizeCreditParams](),
		resultName: "BudgetAuthorizeCreditResult",
		resultType: reflect.TypeFor[BudgetAuthorizeCreditResult](),
	},
}

type serveContract struct {
	Comment              string                    `json:"$comment"`
	Protocol             int                       `json:"protocol"`
	Ops                  contractOps               `json:"ops"`
	Operations           map[string]contractOpSpec `json:"operations"`
	ReverseOperations    map[string]contractOpSpec `json:"reverse_operations,omitempty"`
	Errors               []string                  `json:"errors"`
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
	case t.Kind() == reflect.Interface && t.NumMethod() == 0:
		out.Type = "any"
	case t.Kind() == reflect.String:
		out.Type = "string"
		if vals, ok := contractTypeEnums[t]; ok {
			out.Enum = slices.Clone(vals)
		}
	case t.Kind() == reflect.Bool:
		out.Type = "boolean"
	case t.Kind() >= reflect.Float32 && t.Kind() <= reflect.Float64:
		out.Type = "number"
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		out.Type = "integer"
	case t.Kind() == reflect.Map:
		out.Type = "map"
		out.Nullable = true
		out.Items = describeType(t.Elem())
	case t.Kind() == reflect.Slice:
		out.Type = "array"
		out.Nullable = true
		out.Items = describeType(t.Elem())
	case t.Kind() == reflect.Struct:
		out.Type = "object"
		out.Fields = map[string]*contractField{}
		describeStructFields(t, out.Fields, false)
	default:
		panic("contract: unsupported wire type " + t.String())
	}
	return out
}

// describeStructFields populates dst with the JSON-visible fields of struct t.
// Direct fields are recorded before anonymous embedded structs so outer fields
// take precedence, matching encoding/json's promotion rules.
func describeStructFields(t reflect.Type, dst map[string]*contractField, fromPointerEmbed bool) {
	var embedded []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		tag, hasTag := f.Tag.Lookup("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				embedded = append(embedded, f)
				continue
			}
		}
		if !f.IsExported() || !hasTag {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if _, exists := dst[name]; exists {
			continue
		}
		child := describeType(f.Type)
		omitEmpty := opts != "" && slices.Contains(strings.Split(opts, ","), "omitempty")
		child.OmitEmpty = omitEmpty
		child.Required = !omitEmpty
		if fromPointerEmbed {
			child.Required = false
		}
		if contractFieldOptional[fieldKey{t, name}] {
			child.Required = false
		}
		applyContractTag(f, child)
		if len(child.Enum) == 0 {
			if vals, ok := contractFieldEnums[fieldKey{t, name}]; ok {
				child.Enum = slices.Clone(vals)
			}
		}
		dst[name] = child
	}
	for _, f := range embedded {
		ft := f.Type
		isPtr := fromPointerEmbed
		if ft.Kind() == reflect.Pointer {
			isPtr = true
			ft = ft.Elem()
		}
		describeStructFields(ft, dst, isPtr)
	}
}

// applyContractTag parses optional `contract:"..."` metadata on a struct field.
// Supported tokens (comma-separated):
//   - optional: marks the field semantically optional regardless of omitempty
//   - required: marks the field semantically required regardless of omitempty
//   - enum=a|b|c: declares the closed string enum domain for the field
func applyContractTag(f reflect.StructField, child *contractField) {
	raw, ok := f.Tag.Lookup("contract")
	if !ok || raw == "" {
		return
	}
	for tok := range strings.SplitSeq(raw, ",") {
		switch {
		case tok == "optional":
			child.Required = false
		case tok == "required":
			child.Required = true
		case strings.HasPrefix(tok, "enum="):
			vals := strings.Split(strings.TrimPrefix(tok, "enum="), "|")
			child.Enum = vals
		}
	}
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
	managed, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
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
		Client: client, Critic: &scriptedCritic{}, Devmap: func(context.Context, string) DevmapClient { return &fakeDevmap{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = verify.Close() })

	always := opsOf(t, Options{})
	scan, err := NewScanRunner(ScanDeps{
		Devmap: func(context.Context, string) ScanDevmap { return &scanFakeDevmap{} },
		Text:   func(context.Context, string) ScanText { return &scanFakeText{} },
		Board:  &scanFakeBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scan.Close() })
	fullOpts := Options{Modules: []Module{
		WorkbenchModule{Client: client, Runner: runner, Managed: managed, Scan: scan, Verify: verify, Configuration: &EnhancementConfiguration{}, LegacyCRUDProxy: true},
		HarnessModule{Resolver: &HarnessResolver{Reserved: func(string) []string { return nil }}},
		ControlModule{Control: noServerControl{}},
		ScheduleModule{Runner: &ScheduleRunner{}},
		PRModule{Workbench: client},
		&PRReviewModule{},
	}}
	fullSrv := New(io.Discard, fullOpts)
	if fullSrv.configErr != nil {
		t.Fatalf("configure full server: %v", fullSrv.configErr)
	}
	routerMeta := fullSrv.router.Metadata()

	full := opsOf(t, fullOpts)
	for op := range deprecatedProtocol1Operations {
		if !slices.Contains(full, op) {
			full = append(full, op)
		}
	}
	slices.Sort(full)
	var optional []string
	for _, op := range full {
		if !slices.Contains(always, op) {
			optional = append(optional, op)
		}
	}

	opsMap := make(map[string]contractOpSpec, len(full))
	typesMap := map[string]*contractField{}
	recordType := func(name string, typ reflect.Type) {
		if name == "" || typ == nil {
			return
		}
		typesMap[name] = describeType(typ)
	}
	for _, compat := range protocolCompatTopLevelTypes {
		recordType(compat.name, compat.typ)
	}
	noParamsType := reflect.TypeFor[NoParams]()
	for _, op := range full {
		if dep, isDep := deprecatedProtocol1Operations[op]; isDep {
			opsMap[op] = dep.spec
			recordType(dep.spec.Params, dep.paramsType)
			continue
		}
		meta, ok := routerMeta[op]
		if !ok {
			t.Errorf("served op %q was registered without RegisterTyped / RegisterTypedRaw metadata", op)
			continue
		}
		if meta.Passthrough != "" {
			opsMap[op] = contractOpSpec{Passthrough: meta.Passthrough, Deprecated: meta.Deprecated}
			continue
		}
		var paramsName string
		if meta.ReqType != nil && meta.ReqType != noParamsType {
			paramsName = meta.ParamsName
			if paramsName == "" {
				paramsName = meta.ReqType.Name()
			}
			recordType(paramsName, meta.ReqType)
		}
		var resultName string
		if meta.RespType != nil {
			resultName = meta.ResultName
			if resultName == "" {
				resultName = meta.RespType.Name()
			}
			recordType(resultName, meta.RespType)
		}
		opsMap[op] = contractOpSpec{Params: paramsName, Result: resultName, Deprecated: meta.Deprecated}
	}
	reverseOpsMap := make(map[string]contractOpSpec, len(reverseRPCOperations))
	for _, rev := range reverseRPCOperations {
		recordType(rev.paramsName, rev.paramsType)
		recordType(rev.resultName, rev.resultType)
		reverseOpsMap[rev.op] = contractOpSpec{Params: rev.paramsName, Result: rev.resultName}
	}
	errs := scanServeErrorCodes(t)

	unknownRequestFields := make(map[string]string, len(full))
	for _, op := range full {
		if meta, ok := routerMeta[op]; ok && meta.StrictUnknownFields {
			unknownRequestFields[op] = unknownRequestFieldsReject
		} else {
			unknownRequestFields[op] = unknownRequestFieldsIgnore
		}
	}
	c := serveContract{
		Comment: "Generated from the Go types in manvi/serve by TestServeContractMatchesGoTypes; " +
			"regenerate with MANVI_UPDATE_CONTRACT=1. Hosts mirror it and fail when they send a " +
			"field or name an op this file does not declare. Additive-only within a protocol version.",
		Protocol:             ProtocolVersion,
		Ops:                  contractOps{Always: always, Optional: optional},
		Operations:           opsMap,
		ReverseOperations:    reverseOpsMap,
		Errors:               errs,
		UnknownRequestFields: unknownRequestFields,
		Types:                typesMap,
	}
	// Verify 100% coverage: every served op has an operations entry, no stale
	// op exists, and every referenced params/result type is declared in Types.
	for _, op := range full {
		spec, ok := c.Operations[op]
		if !ok {
			t.Errorf("served op %q has no operations entry from Router.Metadata()", op)
			continue
		}
		if spec.Passthrough == "" && spec.Result == "" {
			t.Errorf("op %q declares neither result type nor passthrough", op)
		}
		if spec.Params != "" && c.Types[spec.Params] == nil {
			t.Errorf("op %q references undeclared params type %q", op, spec.Params)
		}
		if spec.Result != "" && c.Types[spec.Result] == nil {
			t.Errorf("op %q references undeclared result type %q", op, spec.Result)
		}
	}
	for op := range c.Operations {
		if !slices.Contains(full, op) {
			t.Errorf("operations entry %q is not advertised by any serve module", op)
		}
	}
	for op, spec := range c.ReverseOperations {
		if slices.Contains(always, op) || slices.Contains(optional, op) {
			t.Errorf("reverse op %q must not appear in host-to-harness ops.always or ops.optional", op)
		}
		if spec.Params == "" || c.Types[spec.Params] == nil {
			t.Errorf("reverse op %q references undeclared params type %q", op, spec.Params)
		}
		if spec.Result != "" && c.Types[spec.Result] == nil {
			t.Errorf("reverse op %q references undeclared result type %q", op, spec.Result)
		}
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
func contractDigestHex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func contractDigestGoSource(digest string) []byte {
	return []byte(fmt.Sprintf(`package serve

import "strings"

// compiledContractDigest is the lowercase hex SHA-256 digest of
// contracts/serve.ops.schema.json compiled into this binary. It is generated
// alongside contracts/serve.ops.schema.json by TestServeContractMatchesGoTypes
// (MANVI_UPDATE_CONTRACT=1) and verified on every test run so the embedded
// digest cannot drift from the published contract.
var compiledContractDigest = %q

// ContractDigest returns the compiled SHA-256 hex digest of
// contracts/serve.ops.schema.json advertised in hello responses.
func ContractDigest() string {
	return strings.TrimSpace(compiledContractDigest)
}
`, digest))
}

func TestServeContractMatchesGoTypes(t *testing.T) {
	want := encodeContract(t, currentContract(t))
	wantDigest := contractDigestHex(want)
	if os.Getenv("MANVI_UPDATE_CONTRACT") == "1" {
		// #nosec G306 -- regenerates a tracked, published contract file; it is
		// world-readable like every other file in the repository.
		if err := os.WriteFile(contractPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
		// #nosec G306 -- regenerates tracked Go source carrying the compiled SHA-256 digest.
		if err := os.WriteFile("contract_digest.go", contractDigestGoSource(wantDigest), 0o644); err != nil {
			t.Fatal(err)
		}
		updateServeHostPlaneDoc(t)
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
	if gotDigest := ContractDigest(); gotDigest != wantDigest {
		t.Fatalf("ContractDigest() = %q, want %q (sha256 of %s).\n"+
			"Regenerate: MANVI_UPDATE_CONTRACT=1 go test ./serve -run TestServeContractMatchesGoTypes",
			gotDigest, wantDigest, contractPath)
	}
}

func TestHelloAdvertisesContractDigest(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := contractDigestHex(raw)
	srv := New(io.Discard, Options{Posture: PostureHost})
	res, wireErr := srv.hello(json.RawMessage(`{"protocol":1,"host":"waylode"}`))
	if wireErr != nil {
		t.Fatalf("hello failed: %+v", wireErr)
	}
	hello, ok := res.(HelloResult)
	if !ok {
		t.Fatalf("hello returned %T, want HelloResult", res)
	}
	if hello.ContractDigest != wantDigest {
		t.Fatalf("hello.ContractDigest = %q, want %q", hello.ContractDigest, wantDigest)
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
		{"ManagedContinueParams", "queue_action", false},
		{"ManagedContinueResult", "state", true},
		{"ManagedContinueResult", "turn", true},
		{"ManagedContinueResult", "max_turns", true},
		{"ManagedContinueResult", "idle_deadline", false},
		{"ManagedContinueResult", "queued_count", false},
		{"ManagedContinueResult", "queued_request_ids", false},
		{"ManagedContinueResult", "queue_paused", false},
		{"ManagedContinueResult", "last_refusal", false},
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
		{"ServeStatusResult", "has_controller", false},
		{"ServeStatusResult", "controller_state", false},
		{"ServeStatusResult", "waiting_clients", false},
		{"ServeStatusResult", "jobs", true},
		{"ServeStatusResult", "armed_follows", false},
		{"ServeStatusResult", "blocked_checkouts", false},
		{"ServeStatusResult", "idle_exit_ms", true},
		{"ServeArmedFollow", "run_id", true},
		{"ServeArmedFollow", "thread_id", true},
		{"ServeArmedFollow", "provider", false},
		{"ServeArmedFollow", "cwd", false},
		{"ServeArmedFollow", "mode", false},
		{"ServeArmedFollow", "state", true},
		{"ServeArmedFollow", "armed_at", false},
		{"ServeBlockedCheckout", "root", false},
		{"ServeBlockedCheckout", "kind", true},
		{"ServeBlockedCheckout", "run_id", false},
		{"ServeBlockedCheckout", "since", false},
		{"ServeBlockedCheckout", "gave_up", false},
		{"ServeBlockedCheckout", "reason", false},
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

func TestServeContractDeclaresSupervisorAndBudgetPoolAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{
		OpBudgetRegister, OpBudgetStatus, OpBudgetRecord, OpBudgetRelease,
		OpMaviStart, OpMaviSend, OpMaviPoll, OpMaviAnswer, OpMaviInterrupt, OpMaviStop, OpMaviSetModel, OpMaviFingerprint,
	} {
		if !slices.Contains(committed.Ops.Optional, op) || slices.Contains(committed.Ops.Always, op) {
			t.Errorf("%s must be under ops.optional and not ops.always in the committed contract", op)
		}
	}
	for _, c := range []struct {
		typ, field string
		required   bool
	}{
		{"HelloResult", "managed_capabilities", false},
		{"ManagedPrepareParams", "max_turns", false},
		{"ManagedPrepareParams", "max_budget_usd", false},
		{"ManagedPrepareParams", "stall_limit", false},
		{"ManagedPrepareParams", "budget_group", false},
		{"ManagedContinueResult", "stalled", false},
		{"ManagedContinueResult", "no_progress_steps", false},
		{"ManagedContinueResult", "repeated", false},
		{"ManagedContinueResult", "truncated_by_steps", false},
		{"ManagedContinueResult", "cost_usd", false},
		{"ManagedContinueResult", "budget_exceeded", false},
		{"BudgetRegisterParams", "group_id", true},
		{"BudgetRegisterParams", "max_budget_usd", true},
		{"BudgetGroupStatus", "group_id", true},
		{"BudgetGroupStatus", "max_budget_usd", true},
		{"BudgetGroupStatus", "spent_usd", true},
		{"BudgetGroupStatus", "remaining_usd", true},
		{"BudgetGroupStatus", "exhausted", true},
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

const serveHostPlaneDocPath = "../../docs/SERVE_HOST_PLANE.md"

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

func extractMarkdownJSONObjects(md string) ([]json.RawMessage, error) {
	var objs []json.RawMessage
	lines := strings.Split(md, "\n")
	inJSON := false
	var block strings.Builder
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inJSON {
			if trimmed == "```json" {
				inJSON = true
				block.Reset()
			}
			continue
		}
		if trimmed == "```" {
			inJSON = false
			dec := json.NewDecoder(strings.NewReader(block.String()))
			for {
				var raw json.RawMessage
				err := dec.Decode(&raw)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, err
				}
				objs = append(objs, raw)
			}
			continue
		}
		block.WriteString(line)
		block.WriteByte('\n')
	}
	return objs, nil
}

// TestServeHostPlaneDocExamplesMatchRuntimeSchemas pins the JSON request and
// response examples in docs/SERVE_HOST_PLANE.md against the live Go wire types
// so documentation examples cannot drift from the runtime schemas.
func TestServeHostPlaneDocExamplesMatchRuntimeSchemas(t *testing.T) {
	rawDoc, err := os.ReadFile(serveHostPlaneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", serveHostPlaneDocPath, err)
	}
	objs, err := extractMarkdownJSONObjects(string(rawDoc))
	if err != nil {
		t.Fatalf("parse json blocks in %s: %v", serveHostPlaneDocPath, err)
	}

	type docFrame struct {
		ID     string          `json:"id"`
		Op     string          `json:"op"`
		Params json.RawMessage `json:"params"`
		OK     *bool           `json:"ok"`
		Result json.RawMessage `json:"result"`
	}

	reqOpByID := map[string]string{}
	fileParamsByID := map[string]FileCheckParams{}
	cmdParamsByID := map[string]CommandCheckParams{}
	seenReq := map[string]int{}
	seenResp := map[string]int{}

	for i, raw := range objs {
		var frame docFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("json object #%d in %s: %v", i, serveHostPlaneDocPath, err)
		}
		if frame.Op != "" {
			if frame.ID != "" {
				reqOpByID[frame.ID] = frame.Op
			}
			switch frame.Op {
			case OpPolicyCheckFile:
				var p FileCheckParams
				if err := decodeStrictJSON(frame.Params, &p); err != nil {
					t.Errorf("%s request %q params failed strict decode into FileCheckParams: %v", frame.Op, frame.ID, err)
					continue
				}
				if p.Root == "" {
					t.Errorf("%s request %q must include non-empty root", frame.Op, frame.ID)
				}
				if p.Path == "" {
					t.Errorf("%s request %q must include non-empty path", frame.Op, frame.ID)
				}
				fileParamsByID[frame.ID] = p
				seenReq[frame.Op]++
			case OpPolicyCheckCommand:
				var p CommandCheckParams
				if err := decodeStrictJSON(frame.Params, &p); err != nil {
					t.Errorf("%s request %q params failed strict decode into CommandCheckParams: %v", frame.Op, frame.ID, err)
					continue
				}
				if p.Command == "" {
					t.Errorf("%s request %q must include non-empty command", frame.Op, frame.ID)
				}
				cmdParamsByID[frame.ID] = p
				seenReq[frame.Op]++
			}
			continue
		}

		if frame.OK == nil || !*frame.OK {
			continue
		}
		op := reqOpByID[frame.ID]
		switch op {
		case OpPolicyCheckFile, OpPolicyCheckCommand:
			var got policy.Decision
			if err := decodeStrictJSON(frame.Result, &got); err != nil {
				t.Errorf("%s response %q result failed strict decode into policy.Decision: %v", op, frame.ID, err)
				continue
			}
			if got.Action != policy.Allow && got.Action != policy.Warn && got.Action != policy.Deny {
				t.Errorf("%s response %q has invalid action %q", op, frame.ID, got.Action)
			}
			if got.Severity != policy.None && got.Severity != policy.Soft && got.Severity != policy.Hard && got.Severity != policy.WarnSeverity {
				t.Errorf("%s response %q has invalid severity %q", op, frame.ID, got.Severity)
			}
			if got.Target == "" {
				t.Errorf("%s response %q must include non-empty target", op, frame.ID)
			}

			// Verify the documented response matches live runtime evaluation.
			var reqParams any
			if op == OpPolicyCheckFile {
				p := fileParamsByID[frame.ID]
				p.Root = t.TempDir()
				reqParams = p
			} else {
				p := cmdParamsByID[frame.ID]
				p.Root = t.TempDir()
				reqParams = p
			}
			rawParams, err := json.Marshal(reqParams)
			if err != nil {
				t.Fatalf("marshal %s params: %v", op, err)
			}
			resp := roundTrip(t, Options{HardRules: true, Posture: PostureHost}, Request{
				ID: frame.ID, Op: op, Params: rawParams,
			})[0]
			if !resp.OK {
				t.Errorf("%s live evaluation failed: %+v", op, resp.Error)
				continue
			}
			var live policy.Decision
			if err := decodeStrictJSON(resp.Result, &live); err != nil {
				t.Fatalf("%s live result decode: %v", op, err)
			}
			if got.Action != live.Action || got.Rule != live.Rule || got.Severity != live.Severity || got.Target != live.Target || got.TaskID != live.TaskID {
				t.Errorf("%s documented decision does not match live runtime output:\n doc:  %+v\n live: %+v", op, got, live)
			}
			seenResp[op]++
		}
	}

	for _, op := range []string{OpPolicyCheckFile, OpPolicyCheckCommand} {
		if seenReq[op] == 0 {
			t.Errorf("%s has no request example checked in %s", op, serveHostPlaneDocPath)
		}
	}
	for _, op := range []string{OpPolicyCheckFile, OpPolicyCheckCommand} {
		if seenResp[op] == 0 {
			t.Errorf("%s has no response example checked in %s", op, serveHostPlaneDocPath)
		}
	}
}

func TestDescribeTypeEmbeddedStructs(t *testing.T) {
	type innerBase struct {
		BaseID string `json:"base_id"`
		Shared string `json:"shared"`
	}
	type middle struct {
		innerBase
		Mid int `json:"mid,omitempty"`
	}
	type ptrEmbed struct {
		PtrField string `json:"ptr_field"`
	}
	type outer struct {
		middle
		*ptrEmbed
		Shared string `json:"shared,omitempty"`
		Direct bool   `json:"direct"`
	}

	got := describeType(reflect.TypeFor[outer]())
	if got.Type != "object" {
		t.Fatalf("outer type = %q, want object", got.Type)
	}
	for _, want := range []struct {
		name      string
		typ       string
		required  bool
		omitEmpty bool
	}{
		{"base_id", "string", true, false},
		{"mid", "integer", false, true},
		{"ptr_field", "string", false, false},
		{"shared", "string", false, true}, // outer overrides embedded innerBase.Shared
		{"direct", "boolean", true, false},
	} {
		f, ok := got.Fields[want.name]
		if !ok {
			t.Errorf("missing flattened field %q", want.name)
			continue
		}
		if f.Type != want.typ || f.Required != want.required || f.OmitEmpty != want.omitEmpty {
			t.Errorf("field %q = {type:%q required:%t omitempty:%t}, want {type:%q required:%t omitempty:%t}",
				want.name, f.Type, f.Required, f.OmitEmpty, want.typ, want.required, want.omitEmpty)
		}
	}

	// Real wire type: RefineImpact embeds RefineCount anonymously.
	impact := describeType(reflect.TypeFor[RefineImpact]())
	for _, name := range []string{"total", "shown", "truncated", "walk_incomplete"} {
		if impact.Fields[name] == nil {
			t.Errorf("RefineImpact missing field %q (embedded RefineCount not flattened)", name)
		}
	}
}

func TestDescribeTypeNullableSlicesAndMaps(t *testing.T) {
	type sample struct {
		Items []string          `json:"items"`
		Meta  map[string]string `json:"meta,omitempty"`
		Raw   json.RawMessage   `json:"raw,omitempty"`
	}
	got := describeType(reflect.TypeFor[sample]())
	if !got.Fields["items"].Nullable || got.Fields["items"].Type != "array" {
		t.Errorf("slice field = %+v, want type=array nullable=true", got.Fields["items"])
	}
	if !got.Fields["meta"].Nullable || got.Fields["meta"].Type != "map" {
		t.Errorf("map field = %+v, want type=map nullable=true", got.Fields["meta"])
	}
	if got.Fields["raw"].Type != "any" || got.Fields["raw"].Nullable {
		t.Errorf("json.RawMessage field = %+v, want type=any nullable=false", got.Fields["raw"])
	}
}

func TestDescribeTypeOptionalVsOmitEmpty(t *testing.T) {
	type sample struct {
		DefaultReq  string `json:"default_req"`
		DefaultOpt  string `json:"default_opt,omitempty"`
		ExplicitOpt int    `json:"explicit_opt" contract:"optional"`
		ExplicitReq string `json:"explicit_req,omitempty" contract:"required"`
	}
	got := describeType(reflect.TypeFor[sample]())
	for _, tc := range []struct {
		name      string
		required  bool
		omitEmpty bool
	}{
		{"default_req", true, false},
		{"default_opt", false, true},
		{"explicit_opt", false, false},
		{"explicit_req", true, true},
	} {
		f := got.Fields[tc.name]
		if f.Required != tc.required || f.OmitEmpty != tc.omitEmpty {
			t.Errorf("%s = {required:%t omitempty:%t}, want {required:%t omitempty:%t}",
				tc.name, f.Required, f.OmitEmpty, tc.required, tc.omitEmpty)
		}
	}
}

func TestDescribeTypeEnums(t *testing.T) {
	type tagged struct {
		Mode string `json:"mode" contract:"enum=fast|thorough"`
	}
	gotTagged := describeType(reflect.TypeFor[tagged]())
	if !slices.Equal(gotTagged.Fields["mode"].Enum, []string{"fast", "thorough"}) {
		t.Errorf("tagged enum = %v, want [fast thorough]", gotTagged.Fields["mode"].Enum)
	}

	decision := describeType(reflect.TypeFor[policy.Decision]())
	if !slices.Equal(decision.Fields["action"].Enum, []string{"allow", "warn", "deny"}) {
		t.Errorf("policy.Decision.action enum = %v, want [allow warn deny]", decision.Fields["action"].Enum)
	}
	if !slices.Equal(decision.Fields["severity"].Enum, []string{"hard", "soft", "warn", "none"}) {
		t.Errorf("policy.Decision.severity enum = %v, want [hard soft warn none]", decision.Fields["severity"].Enum)
	}

	hello := describeType(reflect.TypeFor[HelloResult]())
	if !slices.Equal(hello.Fields["posture"].Enum, []string{"devcouncil", "host"}) {
		t.Errorf("HelloResult.posture enum = %v, want [devcouncil host]", hello.Fields["posture"].Enum)
	}
}

// TestServeContractCoversAllOpsEnvelopesAndErrorCodes verifies that the
// committed contract covers all 8 always ops, all Go-owned optional ops, all
// dc-store passthrough ops, Request/Response/Error envelopes, and every E_*
// error code constant declared in manvi/serve/*.go.
func TestServeContractCoversAllOpsEnvelopesAndErrorCodes(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}

	// Envelopes.
	for _, env := range []string{"Request", "Response", "Error"} {
		if committed.Types[env] == nil {
			t.Errorf("committed contract missing wire envelope type %q", env)
		}
	}

	// All 10 always ops must have non-passthrough schemas.
	if len(committed.Ops.Always) != len(ops) {
		t.Errorf("ops.always count = %d, want %d: %v", len(committed.Ops.Always), len(ops), committed.Ops.Always)
	}
	for _, op := range committed.Ops.Always {
		spec, ok := committed.Operations[op]
		if !ok {
			t.Errorf("always op %q missing from operations map", op)
			continue
		}
		if spec.Params == "" || committed.Types[spec.Params] == nil {
			t.Errorf("always op %q missing params type %q", op, spec.Params)
		}
		if spec.Result == "" || committed.Types[spec.Result] == nil {
			t.Errorf("always op %q missing result type %q", op, spec.Result)
		}
	}

	// Every optional op is either Go-owned (with declared result type) or
	// explicitly marked as an opaque dc-store passthrough.
	var passthroughCount int
	for _, op := range committed.Ops.Optional {
		spec, ok := committed.Operations[op]
		if !ok {
			t.Errorf("optional op %q missing from operations map", op)
			continue
		}
		if spec.Passthrough == "dc-store" {
			passthroughCount++
			continue
		}
		if spec.Result == "" || committed.Types[spec.Result] == nil {
			t.Errorf("optional op %q missing result type %q", op, spec.Result)
		}
		if spec.Params != "" && committed.Types[spec.Params] == nil {
			t.Errorf("optional op %q references undeclared params type %q", op, spec.Params)
		}
	}
	if want := len(legacyWorkbenchCRUDMethods); passthroughCount != want {
		t.Errorf("dc-store passthrough count = %d, want %d (deprecated protocol 1 legacy CRUD proxies must stay in ops.optional)", passthroughCount, want)
	}

	// Every E_* constant declared in non-test manvi/serve/*.go files must be
	// listed in committed.Errors.
	declaredCodes := scanServeErrorCodes(t)
	if !slices.Equal(committed.Errors, declaredCodes) {
		t.Errorf("committed errors mismatch:\n got  %v\n want %v", committed.Errors, declaredCodes)
	}
}

func scanServeErrorCodes(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]struct{}{}
	allConsts := map[string]string{}
	type parsedFile struct {
		name string
		file *ast.File
	}
	var parsed []parsedFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		parsed = append(parsed, parsedFile{name: name, file: file})
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, val := range vs.Values {
					lit, ok := val.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						continue
					}
					if i < len(vs.Names) {
						allConsts[vs.Names[i].Name] = s
					}
					if strings.HasPrefix(s, "E_") {
						seen[s] = struct{}{}
					}
				}
			}
		}
	}
	for _, pf := range parsed {
		for _, violation := range verifyServeErrorLiteralsInFile(fset, pf.file, seen, allConsts) {
			t.Errorf("%s: %s", pf.name, violation)
		}
	}
	out := make([]string, 0, len(seen))
	for code := range seen {
		out = append(out, code)
	}
	slices.Sort(out)
	return out
}

// verifyServeErrorLiteralsInFile inspects every Error{Code: ...} and
// store.WorkbenchError{Code: ...} composite literal in a non-test serve file
// and returns a list of violations for any literal or constant that does not
// resolve to a declared E_* error code.
func verifyServeErrorLiteralsInFile(fset *token.FileSet, file *ast.File, declared map[string]struct{}, allConsts map[string]string) []string {
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		kind := compositeErrorKind(cl.Type)
		if kind == "" {
			return true
		}
		for _, elt := range cl.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "Code" {
				continue
			}
			pos := fset.Position(kv.Value.Pos())
			switch v := kv.Value.(type) {
			case *ast.BasicLit:
				if v.Kind != token.STRING {
					continue
				}
				code, err := strconv.Unquote(v.Value)
				if err != nil {
					continue
				}
				if kind == "Error" {
					if _, ok := declared[code]; !ok {
						violations = append(violations, fmt.Sprintf("line %d: &Error{Code: %q} is not a declared E_* constant in contracts/serve.ops.schema.json", pos.Line, code))
					} else {
						violations = append(violations, fmt.Sprintf("line %d: &Error{Code: %q} uses a raw string literal instead of a declared E_* constant", pos.Line, code))
					}
				} else if kind == "WorkbenchError" {
					wireCode, _, mapped := canonicalWorkbenchError(code)
					if !mapped {
						violations = append(violations, fmt.Sprintf("line %d: &store.WorkbenchError{Code: %q} is not mapped by canonicalWorkbenchError", pos.Line, code))
					} else if _, ok := declared[wireCode]; !ok {
						violations = append(violations, fmt.Sprintf("line %d: &store.WorkbenchError{Code: %q} maps to undeclared code %q", pos.Line, code, wireCode))
					}
				}
			case *ast.Ident:
				if kind == "Error" {
					if constVal, isConst := allConsts[v.Name]; isConst {
						if _, ok := declared[constVal]; !ok {
							violations = append(violations, fmt.Sprintf("line %d: &Error{Code: %s} resolves to %q which is not a declared E_* constant", pos.Line, v.Name, constVal))
						}
					}
				}
			}
		}
		return true
	})
	return violations
}

func compositeErrorKind(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		if t.Name == "Error" {
			return "Error"
		}
	case *ast.SelectorExpr:
		if pkg, ok := t.X.(*ast.Ident); ok && pkg.Name == "store" && t.Sel.Name == "WorkbenchError" {
			return "WorkbenchError"
		}
	}
	return ""
}

func TestVerifyServeErrorLiteralsRejectsUndeclaredCodes(t *testing.T) {
	src := `package serve

const errBogus = "bogus_const"

func bad() {
	_ = &Error{Code: "invalid_input", Message: "nope"}
	_ = &Error{Code: errBogus, Message: "nope"}
	_ = &Error{Code: "E_BAD_REQUEST", Message: "raw literal"}
	_ = &store.WorkbenchError{Code: "unmapped_workbench_code", Message: "nope"}
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "synthetic.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]struct{}{
		ErrBadRequest: {},
	}
	allConsts := map[string]string{
		"ErrBadRequest": ErrBadRequest,
		"errBogus":      "bogus_const",
	}
	violations := verifyServeErrorLiteralsInFile(fset, file, declared, allConsts)
	if len(violations) != 4 {
		t.Fatalf("got %d violations %v, want 4", len(violations), violations)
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

// checkProtocol1Additive compares a candidate serveContract against a protocol 1
// baseline snapshot and returns every backward-incompatible change. Within a
// major protocol version, contracts are strictly additive: ops and types must
// not be removed, always ops must not be demoted to optional, field types must
// not change, existing fields must not be removed or become required, and newly
// added fields on existing types must be optional (required: false).
func checkProtocol1Additive(baseline, current serveContract) []string {
	if current.Protocol != baseline.Protocol {
		return nil
	}
	var violations []string

	currentAlways := make(map[string]bool, len(current.Ops.Always))
	currentAll := make(map[string]bool, len(current.Ops.Always)+len(current.Ops.Optional))
	for _, op := range current.Ops.Always {
		currentAlways[op] = true
		currentAll[op] = true
	}
	for _, op := range current.Ops.Optional {
		currentAll[op] = true
	}

	for _, op := range baseline.Ops.Always {
		if !currentAlways[op] {
			violations = append(violations, fmt.Sprintf("always op %q removed or demoted from ops.always within protocol %d", op, baseline.Protocol))
		}
	}
	for _, op := range baseline.Ops.Optional {
		if !currentAll[op] {
			violations = append(violations, fmt.Sprintf("optional op %q removed from contract within protocol %d (keep as deprecated optional until protocol %d)", op, baseline.Protocol, baseline.Protocol+1))
		}
	}

	baselineTypeNames := make([]string, 0, len(baseline.Types))
	for name := range baseline.Types {
		baselineTypeNames = append(baselineTypeNames, name)
	}
	slices.Sort(baselineTypeNames)

	for _, typeName := range baselineTypeNames {
		baseType := baseline.Types[typeName]
		currType, ok := current.Types[typeName]
		if !ok || currType == nil {
			violations = append(violations, fmt.Sprintf("type %q removed from contract within protocol %d (keep deprecated schema until protocol %d)", typeName, baseline.Protocol, baseline.Protocol+1))
			continue
		}
		checkFieldAdditive(typeName, baseType, currType, &violations)
	}

	return violations
}

func checkFieldAdditive(path string, base, curr *contractField, violations *[]string) {
	if base == nil || curr == nil {
		return
	}
	if base.Type != curr.Type {
		*violations = append(*violations, fmt.Sprintf("%s: type changed from %q to %q", path, base.Type, curr.Type))
		return
	}
	if len(base.Fields) > 0 || len(curr.Fields) > 0 {
		baseNames := make([]string, 0, len(base.Fields))
		for k := range base.Fields {
			baseNames = append(baseNames, k)
		}
		slices.Sort(baseNames)
		for _, k := range baseNames {
			bf := base.Fields[k]
			cf, ok := curr.Fields[k]
			if !ok || cf == nil {
				*violations = append(*violations, fmt.Sprintf("%s.%s: field removed", path, k))
				continue
			}
			if !bf.Required && cf.Required {
				*violations = append(*violations, fmt.Sprintf("%s.%s: field became required: true (add omitempty or contract:\"optional\")", path, k))
			}
			checkFieldAdditive(path+"."+k, bf, cf, violations)
		}

		currNames := make([]string, 0, len(curr.Fields))
		for k := range curr.Fields {
			currNames = append(currNames, k)
		}
		slices.Sort(currNames)
		for _, k := range currNames {
			if _, existed := base.Fields[k]; !existed && curr.Fields[k] != nil && curr.Fields[k].Required {
				*violations = append(*violations, fmt.Sprintf("%s.%s: new field is required: true within protocol 1 (add omitempty or contract:\"optional\")", path, k))
			}
		}
	}
	if base.Items != nil && curr.Items != nil {
		checkFieldAdditive(path+"[]", base.Items, curr.Items, violations)
	}
}

// TestServeContractProtocol1AdditiveOnly fails CI if any op is removed, any
// type is removed, any field is removed or changes type, or any new/existing
// field becomes required: true relative to the committed protocol 1 baseline.
func TestServeContractProtocol1AdditiveOnly(t *testing.T) {
	raw, err := os.ReadFile(protocol1BaselinePath)
	if err != nil {
		t.Fatalf("read protocol 1 baseline %s: %v", protocol1BaselinePath, err)
	}
	var baseline serveContract
	if err := json.Unmarshal(raw, &baseline); err != nil {
		t.Fatalf("parse protocol 1 baseline %s: %v", protocol1BaselinePath, err)
	}
	current := currentContract(t)
	if violations := checkProtocol1Additive(baseline, current); len(violations) > 0 {
		t.Fatalf("protocol %d contract is not strictly additive relative to %s:\n  - %s",
			baseline.Protocol, protocol1BaselinePath, strings.Join(violations, "\n  - "))
	}
}

func TestCheckProtocol1AdditiveDetectsBreakingChanges(t *testing.T) {
	makeBase := func() serveContract {
		return serveContract{
			Protocol: 1,
			Ops: contractOps{
				Always:   []string{"hello"},
				Optional: []string{"devmap.status", "work.items.list"},
			},
			Types: map[string]*contractField{
				"HelloResult": {
					Type: "object",
					Fields: map[string]*contractField{
						"protocol":   {Type: "integer", Required: true},
						"hard_rules": {Type: "boolean", Required: false},
					},
				},
				"DevmapStatusParams": {
					Type: "object",
					Fields: map[string]*contractField{
						"root": {Type: "string", Required: true},
					},
				},
			},
		}
	}

	t.Run("additive changes pass", func(t *testing.T) {
		base := makeBase()
		next := makeBase()
		next.Ops.Optional = append(next.Ops.Optional, "new.optional.op")
		next.Types["HelloResult"].Fields["new_optional"] = &contractField{Type: "string", Required: false}
		next.Types["NewType"] = &contractField{
			Type:   "object",
			Fields: map[string]*contractField{"id": {Type: "string", Required: true}},
		}
		if v := checkProtocol1Additive(base, next); len(v) != 0 {
			t.Fatalf("expected additive changes to pass, got violations: %v", v)
		}
	})

	t.Run("removed optional op fails", func(t *testing.T) {
		base := makeBase()
		next := makeBase()
		next.Ops.Optional = []string{"devmap.status"}
		if v := checkProtocol1Additive(base, next); len(v) == 0 {
			t.Fatal("expected violation for removed optional op")
		}
	})

	t.Run("removed type fails", func(t *testing.T) {
		base := makeBase()
		next := makeBase()
		delete(next.Types, "DevmapStatusParams")
		if v := checkProtocol1Additive(base, next); len(v) == 0 {
			t.Fatal("expected violation for removed type")
		}
	})

	t.Run("new required field fails", func(t *testing.T) {
		base := makeBase()
		next := makeBase()
		next.Types["HelloResult"].Fields["breaking_field"] = &contractField{Type: "string", Required: true}
		if v := checkProtocol1Additive(base, next); len(v) == 0 {
			t.Fatal("expected violation for new required field")
		}
	})

	t.Run("optional field becoming required fails", func(t *testing.T) {
		base := makeBase()
		next := makeBase()
		next.Types["HelloResult"].Fields["hard_rules"].Required = true
		if v := checkProtocol1Additive(base, next); len(v) == 0 {
			t.Fatal("expected violation for optional field becoming required")
		}
	})

	t.Run("protocol bump allows breaking changes", func(t *testing.T) {
		base := makeBase()
		next := makeBase()
		next.Protocol = 2
		next.Ops.Optional = nil
		delete(next.Types, "DevmapStatusParams")
		if v := checkProtocol1Additive(base, next); len(v) != 0 {
			t.Fatalf("expected protocol 2 to bypass protocol 1 baseline guard, got: %v", v)
		}
	})
}

func TestServeContractDeclaresStrictOpsAdditively(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	if committed.Protocol != ProtocolVersion || ProtocolVersion != 1 {
		t.Fatalf("protocol = %d: strict_ops is additive within protocol 1", committed.Protocol)
	}
	helloType := committed.Types["HelloResult"]
	if helloType == nil || helloType.Fields["strict_ops"] == nil {
		t.Fatalf("HelloResult.strict_ops is missing from %s", contractPath)
	}
	if helloType.Fields["strict_ops"].Required {
		t.Fatalf("HelloResult.strict_ops must be optional within protocol 1")
	}

	// Stock server with HarnessModule advertises harness.resolve in strict_ops.
	harnessOpts := Options{
		Modules: []Module{
			HarnessModule{Resolver: &HarnessResolver{Reserved: func(string) []string { return nil }}},
		},
	}
	resp := roundTrip(t, harnessOpts, Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	if !resp.OK {
		t.Fatalf("hello failed: %+v", resp.Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hello.StrictOps, []string{OpHarnessResolve}) {
		t.Fatalf("hello.strict_ops = %v, want [%s]", hello.StrictOps, OpHarnessResolve)
	}

	// Server with no strict modules omits strict_ops cleanly.
	bareResp := roundTrip(t, Options{}, Request{ID: "h2", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	if !bareResp.OK {
		t.Fatalf("bare hello failed: %+v", bareResp.Error)
	}
	var bareHello HelloResult
	if err := json.Unmarshal(bareResp.Result, &bareHello); err != nil {
		t.Fatal(err)
	}
	if len(bareHello.StrictOps) != 0 {
		t.Fatalf("bare hello.strict_ops = %v, want empty", bareHello.StrictOps)
	}
}

// TestServeContractUnknownRequestFieldsMatchRuntime sends an unknown additive
// JSON field to every registered v1 operation and verifies that runtime
// unknown-field rejection matches Router.Metadata(), hello.strict_ops, and
// contracts/serve.ops.schema.json. Any handler that adds strict unknown-field
// rejection without declaring WithStrictUnknownFields() fails this test.
func TestServeContractUnknownRequestFieldsMatchRuntime(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	failure := func(err error) string { return err.Error() }
	managed, err := NewManagedRunner(t.Context(), client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("contract test starts no session")
	}, failure)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = managed.Close() })
	harnessResolver := newTestResolver(t)
	if err := managed.SetHarness(harnessResolver); err != nil {
		t.Fatal(err)
	}
	runner, err := NewEnhancementRunner(client, func(context.Context, string, string) (llm.Provider, error) {
		return nil, errors.New("contract test resolves no provider")
	}, failure)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	verify, err := NewVerifyRunner(VerifyDeps{
		Client: client, Critic: &scriptedCritic{}, Devmap: func(context.Context, string) DevmapClient { return &fakeDevmap{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = verify.Close() })
	scan, err := NewScanRunner(ScanDeps{
		Devmap: func(context.Context, string) ScanDevmap { return &scanFakeDevmap{} },
		Text:   func(context.Context, string) ScanText { return &scanFakeText{} },
		Board:  &scanFakeBoard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scan.Close() })

	fullOpts := Options{
		HardRules: true,
		Modules: []Module{
			WorkbenchModule{
				Client: client, Runner: runner, Managed: managed, Scan: scan, Verify: verify,
				Configuration:   &EnhancementConfiguration{OK: true, Provider: "local", Model: "test"},
				LegacyCRUDProxy: true,
			},
			HarnessModule{Resolver: harnessResolver},
			ControlModule{Control: noServerControl{}},
			ScheduleModule{Runner: &ScheduleRunner{}},
			PRModule{Workbench: client},
			&PRReviewModule{},
		},
	}
	srv := New(io.Discard, fullOpts)
	if srv.configErr != nil {
		t.Fatalf("configure full server: %v", srv.configErr)
	}
	meta := srv.router.Metadata()
	servedOps := srv.router.operations()

	// 1. Verify hello.strict_ops matches Router.Metadata() and committed contract.
	helloResp := roundTrip(t, fullOpts, Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	if !helloResp.OK {
		t.Fatalf("hello failed: %+v", helloResp.Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(helloResp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	var expectedStrict []string
	for _, op := range servedOps {
		if meta[op].StrictUnknownFields {
			expectedStrict = append(expectedStrict, op)
		}
	}
	slices.Sort(expectedStrict)
	if !slices.Equal(hello.StrictOps, expectedStrict) {
		t.Fatalf("hello.strict_ops = %v, want %v", hello.StrictOps, expectedStrict)
	}

	committed := loadCommittedContract(t)
	for _, op := range servedOps {
		wantPolicy := unknownRequestFieldsIgnore
		if meta[op].StrictUnknownFields {
			wantPolicy = unknownRequestFieldsReject
		}
		if got := committed.UnknownRequestFields[op]; got != wantPolicy {
			t.Errorf("committed contract unknown_request_fields[%q] = %q, want %q", op, got, wantPolicy)
		}
	}

	// 2. Send a request containing an unknown additive field to EVERY registered op.
	const unknownField = "__manvi_unknown_additive_field"
	repoRoot := devmapRoot(t)
	basePayloads := map[string]string{
		OpHello:                     `{"protocol":1,"` + unknownField + `":true}`,
		OpPolicyCheckFile:           `{"root":` + quote(repoRoot) + `,"path":"a.go","op":"write","` + unknownField + `":true}`,
		OpPolicyCheckCommand:        `{"root":` + quote(repoRoot) + `,"command":"go test ./...","` + unknownField + `":true}`,
		OpChatForget:                `{"session_id":"s1","` + unknownField + `":true}`,
		OpServeCancel:               `{"id":"missing","` + unknownField + `":true}`,
		OpServeStopAll:              `{"wait_ms":1,"` + unknownField + `":true}`,
		OpHarnessResolve:            `{"session_id":"s1","provider":"local","spec":{"kind":"named","name":"registered"},"` + unknownField + `":true}`,
		OpWorkReviewPR:              `{"checkout_path":` + quote(repoRoot) + `,"base_sha":"` + strings.Repeat("a", 40) + `","head_sha":"` + strings.Repeat("b", 40) + `","budget_envelope":{"max_spend_nano_usd":1000},"repo":"o/r","pr_number":1,"` + unknownField + `":true}`,
		"work.runs.managed.prepare": `{"id":"run-missing","request_id":"req-1","expected_revision":1,"` + unknownField + `":true}`,
		OpWorkAssistComplete:        `{"system":"s","user":"u","max_output_tokens":16,"dry_run":true,"` + unknownField + `":true}`,
	}

	isUnknownFieldError := func(e *Error) bool {
		if e == nil {
			return false
		}
		msg := strings.ToLower(e.Message)
		return strings.Contains(msg, unknownField) ||
			strings.Contains(msg, "unknown object member") ||
			strings.Contains(msg, "unknown field")
	}

	ctx := context.Background()
	for _, op := range servedOps {
		payload := basePayloads[op]
		if payload == "" {
			payload = `{"` + unknownField + `":true}`
		}
		_, opErr := srv.handle(ctx, Request{ID: "u-" + op, Op: op, Params: json.RawMessage(payload)})
		if meta[op].Passthrough == "dc-store" && opErr != nil && strings.Contains(opErr.Message, "request_id is required") {
			payload = `{"request_id":"req-contract-1","id":"id-contract-1","expected_revision":0,"` + unknownField + `":true}`
			_, opErr = srv.handle(ctx, Request{ID: "u-" + op + "-reqid", Op: op, Params: json.RawMessage(payload)})
		}
		strict := meta[op].StrictUnknownFields
		rejectedUnknown := isUnknownFieldError(opErr)
		if strict {
			// Deprecated dc-store passthrough operations (WorkbenchModule.LegacyCRUDProxy)
			// intentionally forward raw dc-store error codes (such as "not_found" and
			// "invalid_input") during protocol 1 via legacyStorePassthroughError so
			// legacy callers do not break before sunsetting. All Go-owned handlers emit
			// canonical uppercase E_* error codes declared in contracts/serve.ops.schema.json.
			if meta[op].Passthrough == "dc-store" && opErr != nil && opErr.Code == "not_found" {
				// Deprecated dc-store passthrough mutations look up the target
				// record before calling Input::fields; skip record seeding here.
				continue
			}
			if !rejectedUnknown {
				t.Errorf("declared strict op %q did not reject unknown field %q (err=%v)", op, unknownField, opErr)
			}
			wantCode := ErrBadRequest
			if meta[op].Passthrough == "dc-store" {
				wantCode = "invalid_input"
			}
			if opErr == nil || opErr.Code != wantCode {
				t.Errorf("declared strict op %q error code = %v, want %q", op, opErr, wantCode)
			}
		} else if rejectedUnknown {
			t.Errorf("lenient op %q rejected unknown additive field %q without declaring WithStrictUnknownFields() (err=%v)", op, unknownField, opErr)
		}
	}

	// 3. Verify work.runs.managed.prepare accepts unknown top-level fields while
	//    rejecting unknown fields inside its nested security-widening harness object.
	_, nestedErr := srv.handle(ctx, Request{
		ID:     "managed-nested-harness",
		Op:     "work.runs.managed.prepare",
		Params: json.RawMessage(`{"id":"run-1","request_id":"req-1","expected_revision":1,"harness":{"kind":"named","name":"registered","` + unknownField + `":true}}`),
	})
	if nestedErr == nil || nestedErr.Code != ErrBadRequest || !isUnknownFieldError(nestedErr) {
		t.Fatalf("work.runs.managed.prepare nested harness unknown field = %v, want E_BAD_REQUEST rejecting unknown field", nestedErr)
	}
}

// TestServeContractDeclaresReverseBudgetRPCsAdditively verifies that all five
// harness-to-host budget.* reverse-RPC operations, their parameter/result types,
// and E_BUDGET_EXHAUSTED are declared in contracts/serve.ops.schema.json under
// reverse_operations (separate from host-to-harness ops.always / ops.optional)
// without moving ProtocolVersion.
func TestServeContractDeclaresReverseBudgetRPCsAdditively(t *testing.T) {
	if ErrBudgetExhausted != budget.ErrCodeBudgetExhausted {
		t.Fatalf("ErrBudgetExhausted = %q, want %q", ErrBudgetExhausted, budget.ErrCodeBudgetExhausted)
	}
	committed := loadCommittedContract(t)
	if committed.Protocol != ProtocolVersion || ProtocolVersion != 1 {
		t.Fatalf("protocol = %d: reverse_operations is additive within protocol 1", committed.Protocol)
	}
	if !slices.Contains(committed.Errors, budget.ErrCodeBudgetExhausted) {
		t.Fatalf("committed contract errors missing %q", budget.ErrCodeBudgetExhausted)
	}
	for _, rev := range reverseRPCOperations {
		if slices.Contains(committed.Ops.Always, rev.op) || slices.Contains(committed.Ops.Optional, rev.op) {
			t.Errorf("reverse op %q must not be listed in ops.always or ops.optional", rev.op)
		}
		if _, ok := committed.Operations[rev.op]; ok {
			t.Errorf("reverse op %q must not be listed in host-to-harness operations", rev.op)
		}
		spec, ok := committed.ReverseOperations[rev.op]
		if !ok {
			t.Errorf("reverse op %q missing from reverse_operations in %s", rev.op, contractPath)
			continue
		}
		if spec.Params != rev.paramsName {
			t.Errorf("reverse op %q params = %q, want %q", rev.op, spec.Params, rev.paramsName)
		}
		if spec.Result != rev.resultName {
			t.Errorf("reverse op %q result = %q, want %q", rev.op, spec.Result, rev.resultName)
		}
		if rev.paramsType != nil {
			want, _ := json.Marshal(describeType(rev.paramsType))
			got, _ := json.Marshal(committed.Types[rev.paramsName])
			if !bytes.Equal(want, got) {
				t.Errorf("%s in %s differs from Go type:\n got  %s\n want %s", rev.paramsName, contractPath, got, want)
			}
		}
		if rev.resultType != nil {
			want, _ := json.Marshal(describeType(rev.resultType))
			got, _ := json.Marshal(committed.Types[rev.resultName])
			if !bytes.Equal(want, got) {
				t.Errorf("%s in %s differs from Go type:\n got  %s\n want %s", rev.resultName, contractPath, got, want)
			}
		}
	}
}
