package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Handler implements one host-plane operation. Implementations return a wire
// error so callers can branch on a stable code without parsing prose.
type Handler func(context.Context, json.RawMessage) (any, *Error)

// Module adds or explicitly replaces operations on one Server. Keeping the
// router per server prevents one embedding host from changing another host's
// protocol through package-global registration.
type Module interface {
	Configure(*Router) error
}

// nilInterface reports typed nils held behind an interface. Module and service
// interfaces cross application boundaries, where `value == nil` is not enough:
// a nil pointer still has a dynamic type and would otherwise panic during
// configuration or on the first request.
func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// configureModule turns an extension panic into a configuration error. The
// server has not read protocol input yet, so refusing Serve is both fail-closed
// and fully correlated: no host request has been accepted or left unanswered.
func configureModule(module Module, router *Router) (err error) {
	completed := false
	defer func() {
		if completed {
			return
		}
		if panicked := recover(); panicked != nil {
			err = fmt.Errorf("host-plane module %T panicked during configuration: %v", module, panicked)
			return
		}
		err = fmt.Errorf("host-plane module %T panicked during configuration", module)
	}()
	err = module.Configure(router)
	completed = true
	return err
}

// OpSpec declares the wire contract for one registered operation: its parameter
// type or explicit JSON Schema, its result type or explicit JSON Schema, and
// the wire error codes it may return.
type OpSpec struct {
	ParamsType   reflect.Type
	ResultType   reflect.Type
	ParamsSchema json.RawMessage
	ResultSchema json.RawMessage
	Errors       []string
}

func (s OpSpec) hasParams() bool {
	return s.ParamsType != nil || len(s.ParamsSchema) > 0
}

func (s OpSpec) hasResult() bool {
	return s.ResultType != nil || len(s.ResultSchema) > 0
}

// Router is the configuration seam for host-plane operations.
type Router struct {
	handlers map[string]Handler
	specs    map[string]OpSpec
	frozen   bool
	// managedProviders is the adapter set a configured managed lane owns, kept
	// here because the router is what `hello` already reads to describe this
	// build. Nil means no managed lane was configured; see HelloResult.
	managedProviders []string
}

// RegisterTyped adds an operation with Go parameter and result types and its
// declared wire error codes.
func RegisterTyped[P, R any](r *Router, name string, errCodes []string, handler Handler) error {
	return r.RegisterSpec(name, OpSpec{
		ParamsType: reflect.TypeFor[P](),
		ResultType: reflect.TypeFor[R](),
		Errors:     append([]string(nil), errCodes...),
	}, handler)
}

// RegisterSpec adds an operation with an explicit wire contract specification.
func (r *Router) RegisterSpec(name string, spec OpSpec, handler Handler) error {
	if !spec.hasParams() {
		return fmt.Errorf("operation %q spec has no parameter schema or type", name)
	}
	if !spec.hasResult() {
		return fmt.Errorf("operation %q spec has no result schema or type", name)
	}
	if err := r.Register(name, handler); err != nil {
		return err
	}
	if r.specs == nil {
		r.specs = map[string]OpSpec{}
	}
	r.specs[name] = spec
	return nil
}

// ReplaceSpec swaps an existing operation and its wire contract specification.
func (r *Router) ReplaceSpec(name string, spec OpSpec, handler Handler) error {
	if !spec.hasParams() {
		return fmt.Errorf("operation %q spec has no parameter schema or type", name)
	}
	if !spec.hasResult() {
		return fmt.Errorf("operation %q spec has no result schema or type", name)
	}
	if err := r.Replace(name, handler); err != nil {
		return err
	}
	if r.specs == nil {
		r.specs = map[string]OpSpec{}
	}
	r.specs[name] = spec
	return nil
}

// Specs returns a copy of the registered operation contracts.
func (r *Router) Specs() map[string]OpSpec {
	out := make(map[string]OpSpec, len(r.specs))
	for name, spec := range r.specs {
		out[name] = OpSpec{
			ParamsType:   spec.ParamsType,
			ResultType:   spec.ResultType,
			ParamsSchema: append(json.RawMessage(nil), spec.ParamsSchema...),
			ResultSchema: append(json.RawMessage(nil), spec.ResultSchema...),
			Errors:       append([]string(nil), spec.Errors...),
		}
	}
	return out
}

// Register adds an operation and refuses accidental collisions.
func (r *Router) Register(name string, handler Handler) error {
	if r.frozen {
		return fmt.Errorf("host-plane router is frozen after server configuration")
	}
	if err := validOperationName(name); err != nil {
		return err
	}
	if handler == nil {
		return fmt.Errorf("operation %q has no handler", name)
	}
	if _, exists := r.handlers[name]; exists {
		return fmt.Errorf("operation %q is already registered; use Replace to override it explicitly", name)
	}
	r.handlers[name] = handler
	return nil
}

// Replace swaps an existing operation. It refuses misspellings rather than
// silently registering a second path beside the one the host meant to replace.
func (r *Router) Replace(name string, handler Handler) error {
	if r.frozen {
		return fmt.Errorf("host-plane router is frozen after server configuration")
	}
	if name == OpHello {
		return fmt.Errorf("operation %q is reserved for protocol negotiation and cannot be replaced", name)
	}
	if err := validOperationName(name); err != nil {
		return err
	}
	if handler == nil {
		return fmt.Errorf("operation %q has no handler", name)
	}
	if _, exists := r.handlers[name]; !exists {
		return fmt.Errorf("operation %q is not registered and cannot be replaced", name)
	}
	r.handlers[name] = handler
	return nil
}

func (r *Router) freeze() { r.frozen = true }

func (r *Router) operations() []string {
	operations := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		operations = append(operations, name)
	}
	sort.Strings(operations)
	return operations
}

// managed copies the configured adapter set for `hello`. A nil result means no
// managed lane was configured, which the host must not read as "no adapters".
func (r *Router) managed() []string {
	if r.managedProviders == nil {
		return nil
	}
	return append([]string(nil), r.managedProviders...)
}

func validOperationName(name string) error {
	if name == "" || len(name) > 128 || strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid operation name %q: names must be 1..128 non-space-delimited bytes", name)
	}
	for _, part := range strings.Split(name, ".") {
		if part == "" {
			return fmt.Errorf("invalid operation name %q: dot-delimited segments must not be empty", name)
		}
		for _, ch := range part {
			if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
				return fmt.Errorf("invalid operation name %q: use lowercase letters, digits, dot, dash, or underscore", name)
			}
		}
	}
	return nil
}
