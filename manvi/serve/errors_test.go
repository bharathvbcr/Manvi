package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

func TestHelloRejectsProtocolV1AndAcceptsV2(t *testing.T) {
	v1Resp := roundTrip(t, Options{}, Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)})[0]
	if v1Resp.OK || v1Resp.Error == nil {
		t.Fatalf("protocol v1 hello succeeded: %+v", v1Resp)
	}
	if err := validateWireError(v1Resp.Error); err != nil {
		t.Fatalf("v1 mismatch error failed schema validation: %v", err)
	}
	if v1Resp.Error.Code != ErrBadRequest {
		t.Errorf("code = %q, want %q", v1Resp.Error.Code, ErrBadRequest)
	}
	if v1Resp.Error.Category != CategoryValidation || v1Resp.Error.Retryable || v1Resp.Error.SideEffects != SideEffectsNone {
		t.Errorf("unexpected v2 error metadata: %+v", v1Resp.Error)
	}

	v2Resp := roundTrip(t, Options{}, Request{ID: "h2", Op: OpHello, Params: json.RawMessage(`{"protocol":2}`)})[0]
	if !v2Resp.OK {
		t.Fatalf("protocol v2 hello failed: %+v", v2Resp.Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(v2Resp.Result, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Protocol != 2 {
		t.Fatalf("hello.Protocol = %d, want 2", hello.Protocol)
	}
}

func TestWireErrorRegistrySchemaContract(t *testing.T) {
	for code, spec := range errorRegistry {
		t.Run(code, func(t *testing.T) {
			errObj := newWireError(code, "example failure message")
			if err := validateWireError(errObj); err != nil {
				t.Fatalf("validateWireError(%s): %v", code, err)
			}
			if errObj.Category != spec.Category || errObj.Retryable != spec.Retryable || errObj.SideEffects != spec.SideEffects {
				t.Fatalf("registry mismatch for %s: got %+v, want %+v", code, errObj, spec)
			}
			raw, err := json.Marshal(errObj)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			for _, required := range []string{"code", "category", "retryable", "side_effects", "message"} {
				if _, ok := fields[required]; !ok {
					t.Errorf("marshaled JSON for %s is missing required field %q: %s", code, required, raw)
				}
			}
			if _, ok := fields["retryable"].(bool); !ok {
				t.Errorf("retryable for %s is not a boolean in JSON: %s", code, raw)
			}
		})
	}
}

func TestTranslateStoreErrorCoversAllCodes(t *testing.T) {
	cases := []struct {
		storeCode   string
		wantCode    string
		wantCat     ErrorCategory
		wantRetry   bool
		wantEffects ErrorSideEffects
	}{
		{"invalid_input", ErrBadRequest, CategoryValidation, false, SideEffectsNone},
		{"invalid_scope", ErrBadRequest, CategoryValidation, false, SideEffectsNone},
		{"unknown_method", ErrBadRequest, CategoryValidation, false, SideEffectsNone},
		{"not_found", ErrNotFound, CategoryValidation, false, SideEffectsNone},
		{"revision_conflict", ErrConflict, CategoryConflict, false, SideEffectsNone},
		{"request_conflict", ErrConflict, CategoryConflict, false, SideEffectsNone},
		{"idempotency_conflict", ErrConflict, CategoryConflict, false, SideEffectsNone},
		{"busy", ErrBusy, CategoryBusy, true, SideEffectsNone},
		{"repository_busy", ErrBusy, CategoryBusy, true, SideEffectsNone},
		{"capacity_reached", ErrBusy, CategoryBusy, true, SideEffectsNone},
		{"closed", ErrBusy, CategoryBusy, false, SideEffectsNone},
		{"schema_upgrade_required", ErrSchemaUpgradeRequired, CategoryDependency, false, SideEffectsNone},
		{"response_too_large", ErrTooLarge, CategoryValidation, false, SideEffectsNone},
		{"store_error", ErrDependency, CategoryDependency, false, SideEffectsNone},
		{"unreadable_remainder", ErrDependency, CategoryDependency, false, SideEffectsNone},
		{"future_unknown_store_code", ErrDependency, CategoryDependency, false, SideEffectsUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.storeCode, func(t *testing.T) {
			got := translateStoreError(&store.WorkbenchError{Code: tc.storeCode, Message: "detail"})
			if err := validateWireError(got); err != nil {
				t.Fatalf("validateWireError: %v", err)
			}
			if got.Code != tc.wantCode || got.Category != tc.wantCat || got.Retryable != tc.wantRetry || got.SideEffects != tc.wantEffects {
				t.Fatalf("translateStoreError(%q) = %+v, want code=%s cat=%s retry=%v effects=%s",
					tc.storeCode, got, tc.wantCode, tc.wantCat, tc.wantRetry, tc.wantEffects)
			}
		})
	}
}

func TestStandardizedRetryableAndSideEffects(t *testing.T) {
	hb := harnessBusy("checkout busy")
	if hb.Code != ErrHarnessBusy || hb.Category != CategoryBusy || !hb.Retryable || hb.SideEffects != SideEffectsNone {
		t.Fatalf("harnessBusy = %+v, want busy/retryable=true/side_effects=none", hb)
	}

	sd := shuttingDownError(ErrBusy, "shutting down")
	if sd.Code != ErrBusy || sd.Category != CategoryBusy || sd.Retryable || sd.SideEffects != SideEffectsNone {
		t.Fatalf("shuttingDownError = %+v, want busy/retryable=false/side_effects=none", sd)
	}

	continueCases := []struct {
		code        string
		wantCat     ErrorCategory
		wantRetry   bool
		wantEffects ErrorSideEffects
	}{
		{ErrContinueUnsupported, CategoryValidation, false, SideEffectsNone},
		{ErrTurnInFlight, CategoryBusy, true, SideEffectsNone},
		{ErrContinueLimit, CategoryConflict, false, SideEffectsNone},
		{ErrContinueRate, CategoryBusy, true, SideEffectsNone},
		{ErrContinueUnresolved, CategoryConflict, false, SideEffectsUnknown},
		{ErrContinuePending, CategoryBusy, true, SideEffectsUnknown},
		{ErrRunEnded, CategoryConflict, false, SideEffectsNone},
	}
	for _, tc := range continueCases {
		got := newWireError(tc.code, "reason")
		if got.Category != tc.wantCat || got.Retryable != tc.wantRetry || got.SideEffects != tc.wantEffects {
			t.Errorf("%s = %+v, want cat=%s retry=%v effects=%s",
				tc.code, got, tc.wantCat, tc.wantRetry, tc.wantEffects)
		}
	}
}

type panicTestModule struct{}

func (panicTestModule) Configure(r *Router) error {
	if err := r.Register("test.panic", func(context.Context, json.RawMessage) (any, *Error) {
		panic("secret-panic-payload-/etc/passwd")
	}); err != nil {
		return err
	}
	return r.Register("test.unmarshalable", func(context.Context, json.RawMessage) (any, *Error) {
		return make(chan int), nil
	})
}

func TestPanicAndMarshalFailuresCorrelateDiagnosticIDWithoutLeaking(t *testing.T) {
	var diag bytes.Buffer
	var out bytes.Buffer
	s := New(&out, Options{
		Modules:     []Module{panicTestModule{}},
		Diagnostics: &diag,
	})
	input := `{"id":"p1","op":"test.panic"}` + "\n" + `{"id":"m1","op":"test.unmarshalable"}` + "\n"
	if err := s.Serve(context.Background(), strings.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d responses, want 2: %s", len(lines), out.String())
	}

	// Verify panic response
	var panicResp Response
	if err := json.Unmarshal([]byte(lines[0]), &panicResp); err != nil {
		t.Fatal(err)
	}
	if panicResp.OK || panicResp.Error == nil {
		t.Fatalf("panic response unexpectedly succeeded: %+v", panicResp)
	}
	if err := validateWireError(panicResp.Error); err != nil {
		t.Fatalf("panic wire error invalid: %v", err)
	}
	if panicResp.Error.Code != ErrInternal || panicResp.Error.Category != CategoryInternal || panicResp.Error.Retryable || panicResp.Error.SideEffects != SideEffectsUnknown {
		t.Fatalf("unexpected panic error metadata: %+v", panicResp.Error)
	}
	if !strings.HasPrefix(panicResp.Error.DiagnosticID, "diag-") || len(panicResp.Error.DiagnosticID) < 10 {
		t.Fatalf("diagnostic_id = %q, want opaque diag-* id", panicResp.Error.DiagnosticID)
	}
	if strings.Contains(lines[0], "secret-panic-payload") || strings.Contains(lines[0], "/etc/passwd") {
		t.Fatalf("raw panic text leaked onto wire: %s", lines[0])
	}
	if !strings.Contains(diag.String(), panicResp.Error.DiagnosticID) {
		t.Fatalf("diagnostics missing panic diagnostic_id %q:\n%s", panicResp.Error.DiagnosticID, diag.String())
	}
	if !strings.Contains(diag.String(), "secret-panic-payload-/etc/passwd") {
		t.Fatalf("diagnostics missing raw panic payload:\n%s", diag.String())
	}

	// Verify marshal failure response
	var marshalResp Response
	if err := json.Unmarshal([]byte(lines[1]), &marshalResp); err != nil {
		t.Fatal(err)
	}
	if marshalResp.OK || marshalResp.Error == nil {
		t.Fatalf("marshal response unexpectedly succeeded: %+v", marshalResp)
	}
	if err := validateWireError(marshalResp.Error); err != nil {
		t.Fatalf("marshal wire error invalid: %v", err)
	}
	if marshalResp.Error.Code != ErrInternal || marshalResp.Error.DiagnosticID == "" {
		t.Fatalf("unexpected marshal error: %+v", marshalResp.Error)
	}
	if marshalResp.Error.DiagnosticID == panicResp.Error.DiagnosticID {
		t.Fatalf("diagnostic_id reused across incidents: %q", marshalResp.Error.DiagnosticID)
	}
	if strings.Contains(lines[1], "chan int") {
		t.Fatalf("raw marshal error leaked onto wire: %s", lines[1])
	}
	if !strings.Contains(diag.String(), marshalResp.Error.DiagnosticID) {
		t.Fatalf("diagnostics missing marshal diagnostic_id %q:\n%s", marshalResp.Error.DiagnosticID, diag.String())
	}
}

func TestServeContractDeclaresV2ErrorEnvelope(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var committed serveContract
	if err := json.Unmarshal(raw, &committed); err != nil {
		t.Fatal(err)
	}
	if committed.Protocol != 2 {
		t.Fatalf("committed contract protocol = %d, want 2", committed.Protocol)
	}
	want, _ := json.Marshal(describeType(reflect.TypeFor[Error]()))
	got, _ := json.Marshal(committed.Types["Error"])
	if !bytes.Equal(want, got) {
		t.Fatalf("Error in %s differs from Go type:\n got  %s\n want %s", contractPath, got, want)
	}
	errType := committed.Types["Error"]
	for _, reqField := range []string{"code", "category", "retryable", "side_effects", "message"} {
		f := errType.Fields[reqField]
		if f == nil || !f.Required {
			t.Errorf("Error.%s must be required in contract, got %+v", reqField, f)
		}
	}
	if f := errType.Fields["diagnostic_id"]; f == nil || f.Required {
		t.Errorf("Error.diagnostic_id must be optional in contract, got %+v", f)
	}
}
