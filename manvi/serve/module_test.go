package serve

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type testModule struct {
	name    string
	fn      Handler
	replace bool
}

type retainingModule struct{ router *Router }

type nilDerefModule struct{ operation string }

func (m *nilDerefModule) Configure(r *Router) error {
	return r.Register(m.operation, func(context.Context, json.RawMessage) (any, *Error) { return nil, nil })
}

type panickingModule struct{}

func (*panickingModule) Configure(*Router) error { panic("configure boom") }

func (m *retainingModule) Configure(r *Router) error {
	m.router = r
	return r.Register("host.one", func(context.Context, json.RawMessage) (any, *Error) { return nil, nil })
}

func (m testModule) Configure(r *Router) error {
	if m.replace {
		return r.Replace(m.name, m.fn)
	}
	return r.Register(m.name, m.fn)
}

func TestHostModuleIsNegotiatedAndDispatched(t *testing.T) {
	module := testModule{name: "host.echo", fn: func(_ context.Context, raw json.RawMessage) (any, *Error) {
		var in struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, badRequest("host.echo params: %v", err)
		}
		return in, nil
	}}
	responses := roundTrip(t, Options{HardRules: true, Modules: []Module{module}},
		Request{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
		Request{ID: "echo", Op: "host.echo", Params: json.RawMessage(`{"value":"ok"}`)})
	if !strings.Contains(string(responses[0].Result), `"host.echo"`) {
		t.Fatalf("hello did not negotiate module operation: %v", responses[0])
	}
	if !strings.Contains(string(responses[1].Result), `"value":"ok"`) {
		t.Fatalf("module response = %v", responses[1])
	}
}

func TestDuplicateModuleOperationFailsClosed(t *testing.T) {
	module := testModule{name: OpHello, fn: func(context.Context, json.RawMessage) (any, *Error) {
		return map[string]bool{"replaced": true}, nil
	}}
	var out strings.Builder
	err := New(&out, Options{HardRules: true, Modules: []Module{module}}).
		Serve(context.Background(), strings.NewReader(`{"id":"1","op":"hello"}`+"\n"))
	if err == nil || !strings.Contains(err.Error(), `operation "hello" is already registered`) {
		t.Fatalf("Serve error = %v, want duplicate registration refusal", err)
	}
	if out.Len() != 0 {
		t.Fatalf("invalid module configuration wrote protocol output: %q", out.String())
	}
}

func TestReplacementIsExplicitAndVisibleInHello(t *testing.T) {
	module := testModule{name: OpLocalScan, replace: true, fn: func(context.Context, json.RawMessage) (any, *Error) {
		return map[string]string{"source": "host"}, nil
	}}
	responses := roundTrip(t, Options{HardRules: true, Modules: []Module{module}},
		Request{ID: "1", Op: OpLocalScan})
	if !strings.Contains(string(responses[0].Result), `"source":"host"`) {
		t.Fatalf("replacement response = %v", responses[0])
	}
}

func TestModuleNamesAreBoundedAndWellFormed(t *testing.T) {
	for _, name := range []string{"", " hello", "host echo", strings.Repeat("x", 129)} {
		t.Run(name, func(t *testing.T) {
			module := testModule{name: name, fn: func(context.Context, json.RawMessage) (any, *Error) { return nil, nil }}
			err := New(&strings.Builder{}, Options{Modules: []Module{module}}).Serve(context.Background(), strings.NewReader(""))
			if err == nil {
				t.Fatalf("operation name %q was accepted", name)
			}
		})
	}
}

func TestRouterIsFrozenAfterConfiguration(t *testing.T) {
	m := &retainingModule{}
	srv := New(&strings.Builder{}, Options{Modules: []Module{m}})
	if err := m.router.Register("host.late", func(context.Context, json.RawMessage) (any, *Error) { return nil, nil }); err == nil {
		t.Fatal("retained router changed the negotiated contract after New")
	}
	if err := m.router.Replace("host.one", func(context.Context, json.RawMessage) (any, *Error) { return nil, nil }); err == nil {
		t.Fatal("retained router replaced a handler after New")
	}
	if err := srv.Serve(context.Background(), strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
}

func TestTypedNilModuleFailsConfigurationWithoutPanicking(t *testing.T) {
	var module *nilDerefModule
	var out strings.Builder
	srv := New(&out, Options{Modules: []Module{module}})
	err := srv.Serve(context.Background(), strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "nil host-plane module") {
		t.Fatalf("Serve error = %v, want typed-nil configuration refusal", err)
	}
	if out.Len() != 0 {
		t.Fatalf("invalid module configuration wrote protocol output: %q", out.String())
	}
}

func TestModuleConfigurationPanicBecomesAConfigurationError(t *testing.T) {
	var out strings.Builder
	srv := New(&out, Options{Modules: []Module{&panickingModule{}}})
	err := srv.Serve(context.Background(), strings.NewReader(""))
	if err == nil || !strings.Contains(err.Error(), "configure boom") {
		t.Fatalf("Serve error = %v, want recovered module configuration panic", err)
	}
	if out.Len() != 0 {
		t.Fatalf("panicking module wrote protocol output: %q", out.String())
	}
}

type typedTestParams struct {
	Value string `json:"value"`
}

type typedTestResult struct {
	Echo string `json:"echo"`
}

type typedTestModule struct{}

func (typedTestModule) Configure(r *Router) error {
	return RegisterTyped[typedTestParams, typedTestResult](r, "host.echo", func(_ context.Context, p typedTestParams) (typedTestResult, *Error) {
		return typedTestResult{Echo: p.Value}, nil
	})
}

func TestRegisterTypedRecordsMetadataAndDecodesParams(t *testing.T) {
	srv := New(&strings.Builder{}, Options{Modules: []Module{typedTestModule{}}})
	if srv.configErr != nil {
		t.Fatalf("configErr = %v", srv.configErr)
	}
	meta := srv.router.Metadata()
	m, ok := meta["host.echo"]
	if !ok {
		t.Fatal("host.echo missing from Router.Metadata()")
	}
	if m.ReqType.Name() != "typedTestParams" || m.RespType.Name() != "typedTestResult" {
		t.Fatalf("unexpected metadata types: req=%v resp=%v", m.ReqType, m.RespType)
	}
	resps := roundTrip(t, Options{Modules: []Module{typedTestModule{}}},
		Request{ID: "1", Op: "host.echo", Params: json.RawMessage(`{"value":"ok"}`)},
		Request{ID: "2", Op: "host.echo", Params: json.RawMessage(`{"value":123}`)},
	)
	if !resps[0].OK {
		t.Fatalf("valid request failed: %+v", resps[0].Error)
	}
	var got typedTestResult
	if err := json.Unmarshal(resps[0].Result, &got); err != nil || got.Echo != "ok" {
		t.Fatalf("result = %s, err = %v", string(resps[0].Result), err)
	}
	if resps[1].OK || resps[1].Error == nil || resps[1].Error.Code != ErrBadRequest {
		t.Fatalf("invalid JSON expected E_BAD_REQUEST, got %+v", resps[1])
	}
}

type rawGateTestModule struct {
	called *bool
}

func (m rawGateTestModule) Configure(r *Router) error {
	if err := RegisterTypedRaw[typedTestParams, typedTestResult](r, "host.raw", func(_ context.Context, raw json.RawMessage) (any, *Error) {
		*m.called = true
		var in typedTestParams
		// Intentionally uses encoding/json v1 without decodeParams to prove
		// the router pre-dispatch gate enforces structural validation.
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, badRequest("host.raw params: %v", err)
		}
		return typedTestResult{Echo: in.Value}, nil
	}); err != nil {
		return err
	}
	if err := RegisterTyped[NoParams, typedTestResult](r, "host.noparams", func(context.Context, NoParams) (typedTestResult, *Error) {
		return typedTestResult{Echo: "ok"}, nil
	}); err != nil {
		return err
	}
	return RegisterTypedRaw[typedTestParams, typedTestResult](r, "host.defer_dup", func(_ context.Context, raw json.RawMessage) (any, *Error) {
		*m.called = true
		return typedTestResult{Echo: string(raw)}, nil
	}, WithDeferInlineDuplicateCheck())
}

func TestRouterPreDispatchGateBlocksStructuralViolationsOnRawHandlers(t *testing.T) {
	called := false
	srv := New(&strings.Builder{}, Options{Modules: []Module{rawGateTestModule{called: &called}}})
	if srv.configErr != nil {
		t.Fatalf("configErr = %v", srv.configErr)
	}

	bad := map[string]string{
		"duplicate key":   `{"value":"a","value":"b"}`,
		"escaped dup key": `{"value":"a","valu\u0065":"b"}`,
		"invalid utf8":    "{\"value\":\"a\xff\"}",
		"lone surrogate":  `{"value":"a\ud800"}`,
		"null params":     `null`,
		"array params":    `["a"]`,
		"trailing token":  `{"value":"a"} {}`,
	}
	for name, raw := range bad {
		t.Run("raw/"+name, func(t *testing.T) {
			called = false
			_, opErr := srv.handle(context.Background(), Request{
				ID:     "raw-" + name,
				Op:     "host.raw",
				Params: json.RawMessage(raw),
			})
			if opErr == nil || opErr.Code != ErrBadRequest {
				t.Fatalf("host.raw(%s) = %+v, want E_BAD_REQUEST", name, opErr)
			}
			if called {
				t.Fatalf("host.raw(%s) invoked handler despite structural violation", name)
			}
		})
	}

	// Valid object with unknown additive field reaches the raw handler.
	called = false
	if _, opErr := srv.handle(context.Background(), Request{
		ID:     "raw-ok",
		Op:     "host.raw",
		Params: json.RawMessage(`{"value":"ok","future_flag":true}`),
	}); opErr != nil || !called {
		t.Fatalf("host.raw(valid) err=%+v called=%v, want nil and true", opErr, called)
	}

	// NoParams skips the gate when raw is empty, accepts a valid object, and
	// rejects non-empty structurally invalid params.
	if _, opErr := srv.handle(context.Background(), Request{ID: "np-empty", Op: "host.noparams"}); opErr != nil {
		t.Fatalf("host.noparams(empty) = %+v, want nil", opErr)
	}
	if _, opErr := srv.handle(context.Background(), Request{ID: "np-obj", Op: "host.noparams", Params: json.RawMessage(`{"future":true}`)}); opErr != nil {
		t.Fatalf("host.noparams(obj) = %+v, want nil", opErr)
	}
	for name, raw := range bad {
		t.Run("noparams/"+name, func(t *testing.T) {
			_, opErr := srv.handle(context.Background(), Request{
				ID:     "np-" + name,
				Op:     "host.noparams",
				Params: json.RawMessage(raw),
			})
			if opErr == nil || opErr.Code != ErrBadRequest {
				t.Fatalf("host.noparams(%s) = %+v, want E_BAD_REQUEST", name, opErr)
			}
		})
	}

	// WithDeferInlineDuplicateCheck skips recursive duplicate-key rejection in
	// the router gate while still enforcing UTF-8, single-object framing, and
	// trailing-token rejection.
	called = false
	if _, opErr := srv.handle(context.Background(), Request{
		ID:     "defer-dup",
		Op:     "host.defer_dup",
		Params: json.RawMessage(`{"value":"a","value":"b"}`),
	}); opErr != nil || !called {
		t.Fatalf("host.defer_dup(dup) err=%+v called=%v, want nil and true", opErr, called)
	}
	for name, raw := range map[string]string{
		"invalid utf8":   "{\"value\":\"a\xff\"}",
		"lone surrogate": `{"value":"a\ud800"}`,
		"null params":    `null`,
		"trailing token": `{"value":"a"} {}`,
	} {
		t.Run("defer_dup/"+name, func(t *testing.T) {
			called = false
			_, opErr := srv.handle(context.Background(), Request{
				ID:     "defer-" + name,
				Op:     "host.defer_dup",
				Params: json.RawMessage(raw),
			})
			if opErr == nil || opErr.Code != ErrBadRequest {
				t.Fatalf("host.defer_dup(%s) = %+v, want E_BAD_REQUEST", name, opErr)
			}
			if called {
				t.Fatalf("host.defer_dup(%s) invoked handler despite structural violation", name)
			}
		})
	}
}
