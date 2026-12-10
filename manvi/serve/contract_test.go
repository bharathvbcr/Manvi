package serve

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

const (
	idlPath        = "../../contracts/serve.openrpc.json"
	contractPath   = "../../contracts/serve.ops.schema.json"
	fixturesPath   = "../../contracts/serve.conformance.ndjson"
	checksumsPath  = "../../contracts/CHECKSUMS"
)

type contractField struct {
	Type     string                    `json:"type"`
	Required bool                      `json:"required"`
	Nullable bool                      `json:"nullable,omitempty"`
	Items    *contractField            `json:"items,omitempty"`
	Fields   map[string]*contractField `json:"fields,omitempty"`
}

type serveContract struct {
	Comment  string                    `json:"$comment"`
	Protocol int                       `json:"protocol"`
	Ops      contractOps               `json:"ops"`
	Types    map[string]*contractField `json:"types"`
}

type contractOps struct {
	Always   []string `json:"always"`
	Optional []string `json:"optional"`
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

// TestServeContractMatchesCommittedIDL verifies that generated server stubs
// (idl_gen.go), the committed canonical OpenRPC IDL (contracts/serve.openrpc.json),
// the generated legacy summary (contracts/serve.ops.schema.json), and
// contracts/CHECKSUMS are all in lockstep without using Go reflection.
func TestServeContractMatchesCommittedIDL(t *testing.T) {
	rawIDL, err := os.ReadFile(idlPath)
	if err != nil {
		t.Fatalf("read %s: %v", idlPath, err)
	}
	var idl struct {
		OpenRPC string `json:"openrpc"`
		Info    struct {
			Protocol int `json:"x-manvi-protocol"`
		} `json:"info"`
		ErrorCodes []struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"x-error-codes"`
		Enums   []string `json:"x-enums"`
		Methods []struct {
			Name         string `json:"name"`
			Availability string `json:"x-availability"`
			Passthrough  bool   `json:"x-passthrough"`
		} `json:"methods"`
	}
	if err := json.Unmarshal(rawIDL, &idl); err != nil {
		t.Fatalf("parse %s: %v", idlPath, err)
	}
	if idl.Info.Protocol != ProtocolVersion {
		t.Fatalf("IDL protocol = %d, generated ProtocolVersion = %d", idl.Info.Protocol, ProtocolVersion)
	}

	// Verify generated AllOperations() matches the canonical IDL 1-to-1.
	genOps := AllOperations()
	if len(genOps) != len(idl.Methods) {
		t.Fatalf("idl_gen.go has %d ops, %s has %d (run: go run ./cmd/servegen generate)", len(genOps), idlPath, len(idl.Methods))
	}
	var idlAlways, idlOptional []string
	idlSet := map[string]bool{}
	for i, m := range idl.Methods {
		idlSet[m.Name] = true
		if genOps[i].Name != m.Name || genOps[i].Availability != m.Availability || genOps[i].Passthrough != m.Passthrough {
			t.Fatalf("idl_gen.go op[%d] = %+v, IDL has %+v", i, genOps[i], m)
		}
		if m.Availability == "always" {
			idlAlways = append(idlAlways, m.Name)
		} else {
			idlOptional = append(idlOptional, m.Name)
		}
	}
	if len(idl.Methods) != 91 {
		t.Fatalf("canonical IDL declares %d operations, want 91", len(idl.Methods))
	}

	// Verify all 58 DevCouncil workbench passthrough methods are declared in the IDL.
	for _, method := range store.WorkbenchMethods() {
		op := "work." + method
		if !idlSet[op] {
			t.Errorf("DevCouncil workbench method %q (%s) missing from %s", method, op, idlPath)
		}
	}

	// Verify generated AllErrorCodes() matches all 21 E_* error codes in the IDL.
	genErrs := AllErrorCodes()
	if len(genErrs) != 21 || len(idl.ErrorCodes) != 21 {
		t.Fatalf("error code counts: generated=%d idl=%d, want 21", len(genErrs), len(idl.ErrorCodes))
	}
	for i, ec := range idl.ErrorCodes {
		if genErrs[i].Code != ec.Code || genErrs[i].Retryable != ec.Retryable {
			t.Fatalf("idl_gen.go error[%d] = %+v, IDL has %+v", i, genErrs[i], ec)
		}
	}

	// Verify live server's always-served ops match the IDL's always ops.
	slices.Sort(idlAlways)
	liveAlways := opsOf(t, Options{})
	if !slices.Equal(liveAlways, idlAlways) {
		t.Fatalf("live server always ops = %v, IDL always ops = %v", liveAlways, idlAlways)
	}

	// Verify contracts/CHECKSUMS covers serve.openrpc.json, serve.ops.schema.json, and serve.conformance.ndjson.
	verifyContractChecksums(t)
}

func verifyContractChecksums(t *testing.T) {
	t.Helper()
	raw, err := os.ReadFile(checksumsPath)
	if err != nil {
		t.Fatalf("read %s: %v", checksumsPath, err)
	}
	recorded := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "  ", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed CHECKSUMS line: %q", line)
		}
		recorded[parts[1]] = parts[0]
	}
	for _, name := range []string{"serve.openrpc.json", "serve.ops.schema.json", "serve.conformance.ndjson"} {
		want, ok := recorded[name]
		if !ok {
			t.Errorf("contracts/CHECKSUMS is missing %s", name)
			continue
		}
		data, err := os.ReadFile(filepath.Join("../../contracts", name))
		if err != nil {
			t.Errorf("read contracts/%s: %v", name, err)
			continue
		}
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != want {
			t.Errorf("contracts/CHECKSUMS mismatch for %s: recorded %s, actual %s", name, want, got)
		}
	}
}

// TestServeWireConformanceFixtures runs the IDL-generated black-box NDJSON
// conformance suite against a live serve.Server instance.
func TestServeWireConformanceFixtures(t *testing.T) {
	f, err := os.Open(fixturesPath)
	if err != nil {
		t.Fatalf("open %s: %v", fixturesPath, err)
	}
	defer f.Close()

	type fixture struct {
		Name      string          `json:"name"`
		Kind      string          `json:"kind"`
		Request   json.RawMessage `json:"request,omitempty"`
		ExpectOK  *bool           `json:"expect_ok,omitempty"`
		ErrorCode string          `json:"error_code,omitempty"`
	}

	sc := bufio.NewScanner(f)
	liveCount := 0
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var fx fixture
		if err := json.Unmarshal(line, &fx); err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		if fx.Kind != "live_roundtrip" {
			continue
		}
		liveCount++
		var req Request
		if err := json.Unmarshal(fx.Request, &req); err != nil {
			t.Fatalf("%s: unmarshal request: %v", fx.Name, err)
		}
		resps := roundTrip(t, Options{}, req)
		if len(resps) != 1 {
			t.Fatalf("%s: got %d responses, want 1", fx.Name, len(resps))
		}
		resp := resps[0]
		if resp.ID != req.ID {
			t.Errorf("%s: response id = %q, want %q", fx.Name, resp.ID, req.ID)
		}
		if fx.ExpectOK != nil && resp.OK != *fx.ExpectOK {
			t.Errorf("%s: ok = %t, want %t (err=%+v)", fx.Name, resp.OK, *fx.ExpectOK, resp.Error)
		}
		if fx.ErrorCode != "" && (resp.Error == nil || resp.Error.Code != fx.ErrorCode) {
			t.Errorf("%s: error = %+v, want code %q", fx.Name, resp.Error, fx.ErrorCode)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if liveCount == 0 {
		t.Fatal("no live_roundtrip fixtures found")
	}
}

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
}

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
	if laneFor(opManagedContinue) != "managed-continue" || laneFor(opManagedContinue) == laneFor("work.runs.managed.prepare") {
		t.Fatalf("%s runs on lane %q", opManagedContinue, laneFor(opManagedContinue))
	}
	if deadlineFor(opManagedContinue) <= continueSendBudget {
		t.Fatalf("the op's deadline %s does not outlast the delivery budget %s", deadlineFor(opManagedContinue), continueSendBudget)
	}
}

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

func TestServeContractDeclaresScopeAllowedCommands(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	scope, ok := committed.Types["HostScope"]
	if !ok || scope == nil {
		t.Fatal("the contract declares no HostScope type")
	}
	if _, ok := scope.Fields["allowed_commands"]; !ok {
		t.Fatal("HostScope does not declare allowed_commands")
	}
}
