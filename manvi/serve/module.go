package serve

import (
	"bytes"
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

// NoParams is the request type for operations that take no parameters.
type NoParams struct{}

// OpMeta records the Go request and response types registered for an operation,
// plus optional contract metadata.
type OpMeta struct {
	ReqType                   reflect.Type
	RespType                  reflect.Type
	ParamsName                string
	ResultName                string
	Passthrough               string
	Deprecated                bool
	StrictUnknownFields       bool
	DeferInlineDuplicateCheck bool
}

// TypedOption customizes how RegisterTyped or RegisterTypedRaw decodes
// requests or names contract types.
type TypedOption func(*typedConfig)

type typedConfig struct {
	paramsName                string
	resultName                string
	passthrough               string
	deprecated                bool
	strictUnknownFields       bool
	deferInlineDuplicateCheck bool
	allowEmptyParams          bool
	emptyParamsErrMsg         string
}

// WithParamsName overrides the contract type name emitted for Req.
func WithParamsName(name string) TypedOption {
	return func(c *typedConfig) { c.paramsName = name }
}

// WithResultName overrides the contract type name emitted for Resp.
func WithResultName(name string) TypedOption {
	return func(c *typedConfig) { c.resultName = name }
}

// WithPassthrough marks an operation as an opaque passthrough to a downstream
// service (such as "dc-store").
func WithPassthrough(target string) TypedOption {
	return func(c *typedConfig) { c.passthrough = target }
}

// WithDeprecated marks an operation as deprecated in the serve contract.
func WithDeprecated() TypedOption {
	return func(c *typedConfig) { c.deprecated = true }
}

// WithStrictUnknownFields declares that an operation rejects unknown top-level
// request fields instead of ignoring them under protocol v1. Declared strict
// operations are advertised in hello.strict_ops and recorded in
// contracts/serve.ops.schema.json so host expectations cannot drift from runtime
// behavior.
func WithStrictUnknownFields() TypedOption {
	return func(c *typedConfig) { c.strictUnknownFields = true }
}

// WithDeferInlineDuplicateCheck instructs the router's pre-dispatch structural
// gate to defer recursive duplicate-key rejection to the handler while still
// enforcing valid UTF-8, single JSON object framing, and no trailing tokens.
// Use this only for operations (such as harness.resolve) that enforce strict
// duplicate-key rejection on their own envelope and need nested inline
// documents to reach a domain-specific decoder with its own error code.
func WithDeferInlineDuplicateCheck() TypedOption {
	return func(c *typedConfig) { c.deferInlineDuplicateCheck = true }
}

// WithAllowEmptyParams permits empty params (treating them as zero-value Req).
func WithAllowEmptyParams() TypedOption {
	return func(c *typedConfig) { c.allowEmptyParams = true }
}

// WithDecodeParams is a compatibility no-op: RegisterTyped now always decodes
// non-empty parameters with decodeParams (UTF-8, single JSON object,
// exact case-sensitive keys, no duplicate keys, no trailing tokens).
func WithDecodeParams() TypedOption {
	return func(*typedConfig) {}
}

// WithEmptyParamsError rejects blank params with a custom E_BAD_REQUEST message.
func WithEmptyParamsError(msg string) TypedOption {
	return func(c *typedConfig) { c.emptyParamsErrMsg = msg }
}

// Router is the configuration seam for host-plane operations.
type Router struct {
	handlers map[string]Handler
	meta     map[string]OpMeta
	frozen   bool
	// managedProviders is the adapter set a configured managed lane owns, kept
	// here because the router is what `hello` already reads to describe this
	// build. Nil means no managed lane was configured; see HelloResult.
	managedProviders    []string
	managedCapabilities []string
	resourceSteward     *HostResourceSteward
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

// RegisterTyped registers a typed operation handler on r, wrapping JSON
// unmarshaling into Req, invoking handler, and recording Req/Resp reflect.Type
// metadata on the router for contract generation.
func RegisterTyped[Req, Resp any](r *Router, name string, handler func(context.Context, Req) (Resp, *Error), opts ...TypedOption) error {
	if handler == nil {
		return fmt.Errorf("operation %q has no handler", name)
	}
	var cfg typedConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	reqType := reflect.TypeFor[Req]()
	respType := reflect.TypeFor[Resp]()
	noParams := reqType == reflect.TypeFor[NoParams]()
	rawParams := reqType == reflect.TypeFor[json.RawMessage]()

	wrapped := func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		var req Req
		switch {
		case noParams:
			// Parameterless op: invoke with zero NoParams.
		case rawParams:
			// Req is json.RawMessage here, so &req is a pointer to one.
			if p, ok := any(&req).(*json.RawMessage); ok {
				*p = raw
			}
		default:
			if cfg.emptyParamsErrMsg != "" && len(bytes.TrimSpace(raw)) == 0 {
				return nil, badRequest("%s", cfg.emptyParamsErrMsg)
			}
			if !(cfg.allowEmptyParams && len(raw) == 0) {
				if e := decodeParams(raw, name, &req); e != nil {
					return nil, e
				}
			}
		}
		resp, err := handler(ctx, req)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	if err := r.Register(name, wrapped); err != nil {
		return err
	}
	r.recordMeta(name, OpMeta{
		ReqType:                   reqType,
		RespType:                  respType,
		ParamsName:                cfg.paramsName,
		ResultName:                cfg.resultName,
		Passthrough:               cfg.passthrough,
		Deprecated:                cfg.deprecated,
		StrictUnknownFields:       cfg.strictUnknownFields,
		DeferInlineDuplicateCheck: cfg.deferInlineDuplicateCheck,
	})
	return nil
}

// RegisterTypedRaw registers a raw Handler while recording its Go Req and Resp
// reflect.Type metadata on the router. Use this for handlers that require
// custom raw decoding (such as byte-bounded decoders, workbench-specific error
// codes, or downstream passthroughs).
func RegisterTypedRaw[Req, Resp any](r *Router, name string, handler Handler, opts ...TypedOption) error {
	if err := r.Register(name, handler); err != nil {
		return err
	}
	var cfg typedConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	r.recordMeta(name, OpMeta{
		ReqType:                   reflect.TypeFor[Req](),
		RespType:                  reflect.TypeFor[Resp](),
		ParamsName:                cfg.paramsName,
		ResultName:                cfg.resultName,
		Passthrough:               cfg.passthrough,
		Deprecated:                cfg.deprecated,
		StrictUnknownFields:       cfg.strictUnknownFields,
		DeferInlineDuplicateCheck: cfg.deferInlineDuplicateCheck,
	})
	return nil
}

// dispatch validates request parameter structure at the router boundary and
// invokes the registered handler for req.Op.
func (r *Router) dispatch(ctx context.Context, req Request) (any, *Error) {
	handler, ok := r.handlers[req.Op]
	if !ok {
		return nil, badRequest("unknown op %q (this build serves: %v)", req.Op, r.operations())
	}
	if len(req.Params) > 0 {
		meta := r.meta[req.Op]
		if err := validateWireParamsStructure(req.Params, meta.DeferInlineDuplicateCheck); err != nil {
			return nil, badRequest("%s params: %v", req.Op, err)
		}
	}
	return handler(ctx, req.Params)
}

func (r *Router) recordMeta(name string, meta OpMeta) {
	if r.meta == nil {
		r.meta = map[string]OpMeta{}
	}
	r.meta[name] = meta
}

// Metadata returns a copy of the registered operation type metadata.
func (r *Router) Metadata() map[string]OpMeta {
	out := make(map[string]OpMeta, len(r.meta))
	for k, v := range r.meta {
		out[k] = v
	}
	return out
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

// strictOps returns the sorted list of registered operations that reject
// unknown top-level request fields, derived directly from router metadata so
// hello.strict_ops cannot drift from runtime registration.
func (r *Router) strictOps() []string {
	var strict []string
	for name := range r.handlers {
		if r.meta[name].StrictUnknownFields {
			strict = append(strict, name)
		}
	}
	sort.Strings(strict)
	return strict
}

// managed copies the configured adapter set for `hello`. A nil result means no
// managed lane was configured, which the host must not read as "no adapters".
func (r *Router) managed() []string {
	if r.managedProviders == nil {
		return nil
	}
	return append([]string(nil), r.managedProviders...)
}

func (r *Router) managedCaps() []string {
	if r.managedCapabilities == nil {
		return nil
	}
	return append([]string(nil), r.managedCapabilities...)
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
