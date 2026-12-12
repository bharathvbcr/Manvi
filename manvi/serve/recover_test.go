package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// A panic must become an answer, not a dead process.
//
// The host is another program — Waylode spawns this over stdio — so a panic
// costs it the session, not one command, and leaves it waiting on an id whose
// response will never arrive.
func TestAPanicBecomesAnInternalErrorRatherThanAnExit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		panic func()
	}{
		{"string", func() { panic("boom") }},
		{"error", func() { panic(errors.New("exploded")) }},
		{"nil dereference", func() {
			var p *struct{ N int }
			_ = p.N
		}},
		{"index out of range", func() {
			s := []int{}
			_ = s[3]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, opErr := recovered(func() (any, *Error) {
				tc.panic()
				return "unreachable", nil
			})
			if opErr == nil {
				t.Fatalf("a panicking operation reported success: %v", result)
			}
			if opErr.Code != ErrInternal {
				t.Errorf("code = %q, want %q: the defect is in the harness, not the request",
					opErr.Code, ErrInternal)
			}
			if opErr.Retryable {
				t.Error("a panic was reported retryable; the same bytes panic the same way")
			}
			if result != nil {
				t.Errorf("a panicking operation produced a result: %v", result)
			}
			if !strings.Contains(opErr.Message, "defect in manvi") {
				t.Errorf("the error does not say whose defect it is: %q", opErr.Message)
			}
		})
	}
}

// Recovery must not change what a healthy operation returns.
func TestRecoveredPassesNormalOutcomesThrough(t *testing.T) {
	result, opErr := recovered(func() (any, *Error) { return "fine", nil })
	if opErr != nil {
		t.Fatalf("a healthy operation was reported as an error: %v", opErr)
	}
	if result != "fine" {
		t.Fatalf("result = %v, want %q", result, "fine")
	}

	want := badRequest("no such op")
	result, opErr = recovered(func() (any, *Error) { return nil, want })
	if opErr != want {
		t.Fatalf("an operation's own error was not passed through: got %v, want %v", opErr, want)
	}
	if result != nil {
		t.Fatalf("an erroring operation produced a result: %v", result)
	}
}

// A panic carrying nil still has to be caught. `panic(nil)` is legal, and a
// recover() that only acts on a non-nil value would let it through — which,
// before Go 1.21 made it a runtime error, was a silent process exit.
func TestAPanicWithNoValueIsStillCaught(t *testing.T) {
	defer func() {
		if escaped := recover(); escaped != nil {
			t.Fatalf("a nil panic escaped recovery: %v", escaped)
		}
	}()
	_, opErr := recovered(func() (any, *Error) {
		panic(nil) //nolint:govet // exercising the nil-panic path deliberately
	})
	if opErr == nil {
		t.Fatal("a nil panic was reported as success")
	}
	if opErr.Code != ErrInternal {
		t.Errorf("code = %q, want %q", opErr.Code, ErrInternal)
	}
}

// The stack of a recovered panic goes where the process's diagnostics go, so a
// host that discards stderr can still be given one from the durable log.
func TestRecoveredToWritesTheStackToTheNamedStream(t *testing.T) {
	var diagnostics bytes.Buffer
	_, opErr := recoveredTo(&diagnostics, func() (any, *Error) { panic("boom") })
	if opErr == nil || opErr.Code != ErrInternal {
		t.Fatalf("opErr = %v", opErr)
	}
	for _, want := range []string{"manvi serve: internal defect: boom", "goroutine"} {
		if !strings.Contains(diagnostics.String(), want) {
			t.Errorf("diagnostics lack %q:\n%s", want, diagnostics.String())
		}
	}
	if strings.Contains(opErr.Message, "boom") {
		t.Errorf("wire message leaked panic value: %q", opErr.Message)
	}
}

type testHandlerModule struct {
	op string
	fn Handler
}

func (m testHandlerModule) Configure(r *Router) error { return r.Register(m.op, m.fn) }

func TestDispatchSanitizesPanicAndMarshalErrorsOnTheWire(t *testing.T) {
	t.Run("panic", func(t *testing.T) {
		var diag bytes.Buffer
		responses := roundTrip(t, Options{
			Diagnostics: &diag,
			Modules: []Module{testHandlerModule{
				op: "test.panic",
				fn: func(context.Context, json.RawMessage) (any, *Error) {
					panic("secret-internal-panic-detail")
				},
			}},
		}, Request{ID: "p1", Op: "test.panic"})
		if len(responses) != 1 {
			t.Fatalf("got %d responses, want 1", len(responses))
		}
		resp := responses[0]
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrInternal || resp.Error.Retryable {
			t.Fatalf("panic response = %+v, want non-retryable %s", resp, ErrInternal)
		}
		if strings.Contains(resp.Error.Message, "secret-internal-panic-detail") {
			t.Errorf("wire message leaked panic detail: %q", resp.Error.Message)
		}
		if !strings.Contains(diag.String(), "secret-internal-panic-detail") {
			t.Errorf("diagnostics did not record panic detail:\n%s", diag.String())
		}
	})

	t.Run("marshal error", func(t *testing.T) {
		var diag bytes.Buffer
		responses := roundTrip(t, Options{
			Diagnostics: &diag,
			Modules: []Module{testHandlerModule{
				op: "test.unmarshalable",
				fn: func(context.Context, json.RawMessage) (any, *Error) {
					return make(chan int), nil
				},
			}},
		}, Request{ID: "m1", Op: "test.unmarshalable"})
		if len(responses) != 1 {
			t.Fatalf("got %d responses, want 1", len(responses))
		}
		resp := responses[0]
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrInternal || resp.Error.Retryable {
			t.Fatalf("marshal error response = %+v, want non-retryable %s", resp, ErrInternal)
		}
		if strings.Contains(resp.Error.Message, "chan int") || strings.Contains(resp.Error.Message, "unsupported type") {
			t.Errorf("wire message leaked raw marshal error: %q", resp.Error.Message)
		}
		if !strings.Contains(diag.String(), "chan int") {
			t.Errorf("diagnostics did not record marshal error detail:\n%s", diag.String())
		}
	})
}
