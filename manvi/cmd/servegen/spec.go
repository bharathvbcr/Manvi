package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// OpenRPCDoc is the canonical schema-first IDL document (contracts/serve.openrpc.json).
type OpenRPCDoc struct {
	Schema     string               `json:"$schema"`
	OpenRPC    string               `json:"openrpc"`
	Info       OpenRPCInfo          `json:"info"`
	Envelopes  map[string]SchemaRef `json:"x-envelopes"`
	ErrorCodes []ErrorCodeSpec      `json:"x-error-codes"`
	Enums      []string             `json:"x-enums"`
	Methods    []MethodSpec         `json:"methods"`
	Components ComponentsSpec       `json:"components"`
}

type OpenRPCInfo struct {
	Title       string `json:"title"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Protocol    int    `json:"x-manvi-protocol"`
}

type SchemaRef struct {
	Ref string `json:"$ref"`
}

type ErrorCodeSpec struct {
	Code        string `json:"code"`
	GoName      string `json:"go_name"`
	RustName    string `json:"rust_name"`
	Retryable   bool   `json:"retryable"`
	Description string `json:"description"`
}

type MethodSpec struct {
	Name           string         `json:"name"`
	Summary        string         `json:"summary"`
	Availability   string         `json:"x-availability"`
	Passthrough    bool           `json:"x-passthrough"`
	GoConst        string         `json:"x-go-const"`
	RustConst      string         `json:"x-rust-const"`
	ParamStructure string         `json:"paramStructure"`
	Params         []ParamSpec    `json:"params"`
	Result         ResultSpec     `json:"result"`
	Errors         []SchemaRef    `json:"errors"`
}

type ParamSpec struct {
	Name     string    `json:"name"`
	Required bool      `json:"required"`
	Schema   SchemaRef `json:"schema"`
}

type ResultSpec struct {
	Name   string    `json:"name"`
	Schema SchemaRef `json:"schema"`
}

type ComponentsSpec struct {
	Schemas map[string]*JSONSchema `json:"schemas"`
	Errors  map[string]any         `json:"errors"`
}

// JSONSchema represents a Draft 2020-12 JSON Schema node in the canonical IDL.
type JSONSchema struct {
	Ref                  string                 `json:"$ref,omitempty"`
	Type                 any                    `json:"type,omitempty"`
	Description          string                 `json:"description,omitempty"`
	Required             []string               `json:"required,omitempty"`
	Properties           map[string]*JSONSchema `json:"properties,omitempty"`
	Items                *JSONSchema            `json:"items,omitempty"`
	AdditionalProperties any                    `json:"additionalProperties,omitempty"`
	Enum                 []string               `json:"enum,omitempty"`
	OneOf                []*JSONSchema          `json:"oneOf,omitempty"`
	Tristate             bool                   `json:"x-tristate,omitempty"`
}

func (s *JSONSchema) TypeList() []string {
	if s == nil || s.Type == nil {
		return nil
	}
	switch v := s.Type.(type) {
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func (s *JSONSchema) PrimaryType() (string, bool) {
	types := s.TypeList()
	nullable := false
	primary := ""
	for _, t := range types {
		if t == "null" {
			nullable = true
		} else if primary == "" {
			primary = t
		}
	}
	return primary, nullable
}

func LoadSpec(path string) (*OpenRPCDoc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read IDL %s: %w", path, err)
	}
	var doc OpenRPCDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse IDL %s: %w", path, err)
	}
	return &doc, nil
}

func refName(ref, prefix string) (string, bool) {
	if !strings.HasPrefix(ref, prefix) {
		return "", false
	}
	return strings.TrimPrefix(ref, prefix), true
}

// Validate checks structural completeness and cross-checks the 58 DevCouncil
// workbench passthrough operations against store.WorkbenchMethods().
func Validate(doc *OpenRPCDoc) []string {
	var errs []string
	if doc.OpenRPC == "" {
		errs = append(errs, "missing openrpc version")
	}
	if doc.Info.Protocol != 1 {
		errs = append(errs, fmt.Sprintf("info.x-manvi-protocol = %d, want 1", doc.Info.Protocol))
	}
	for _, env := range []string{"request", "response", "error", "version_capabilities"} {
		ref, ok := doc.Envelopes[env]
		if !ok {
			errs = append(errs, fmt.Sprintf("missing x-envelopes.%s", env))
			continue
		}
		name, ok := refName(ref.Ref, "#/components/schemas/")
		if !ok || doc.Components.Schemas[name] == nil {
			errs = append(errs, fmt.Sprintf("x-envelopes.%s references unknown schema %q", env, ref.Ref))
		}
	}
	if len(doc.ErrorCodes) != 21 {
		errs = append(errs, fmt.Sprintf("expected 21 error codes, got %d", len(doc.ErrorCodes)))
	}
	errSet := map[string]bool{}
	for _, ec := range doc.ErrorCodes {
		if !strings.HasPrefix(ec.Code, "E_") {
			errs = append(errs, fmt.Sprintf("error code %q does not start with E_", ec.Code))
		}
		if errSet[ec.Code] {
			errs = append(errs, fmt.Sprintf("duplicate error code %q", ec.Code))
		}
		errSet[ec.Code] = true
		if doc.Components.Errors[ec.Code] == nil {
			errs = append(errs, fmt.Sprintf("error code %q missing from components.errors", ec.Code))
		}
	}
	if len(doc.Enums) == 0 {
		errs = append(errs, "x-enums must not be empty")
	}
	for _, e := range doc.Enums {
		s := doc.Components.Schemas[e]
		if s == nil || len(s.Enum) == 0 {
			errs = append(errs, fmt.Sprintf("enum %q missing or has no enum values in components.schemas", e))
		}
	}

	seenOps := map[string]bool{}
	passthroughOps := map[string]bool{}
	for _, m := range doc.Methods {
		if seenOps[m.Name] {
			errs = append(errs, fmt.Sprintf("duplicate method %q", m.Name))
		}
		seenOps[m.Name] = true
		if m.Availability != "always" && m.Availability != "optional" {
			errs = append(errs, fmt.Sprintf("method %q has invalid x-availability %q", m.Name, m.Availability))
		}
		if m.GoConst == "" || m.RustConst == "" {
			errs = append(errs, fmt.Sprintf("method %q missing x-go-const or x-rust-const", m.Name))
		}
		if len(m.Params) == 0 {
			errs = append(errs, fmt.Sprintf("method %q missing params schema", m.Name))
		} else {
			pName, ok := refName(m.Params[0].Schema.Ref, "#/components/schemas/")
			if !ok || doc.Components.Schemas[pName] == nil {
				errs = append(errs, fmt.Sprintf("method %q params ref %q not found", m.Name, m.Params[0].Schema.Ref))
			}
		}
		rName, ok := refName(m.Result.Schema.Ref, "#/components/schemas/")
		if !ok || doc.Components.Schemas[rName] == nil {
			errs = append(errs, fmt.Sprintf("method %q result ref %q not found", m.Name, m.Result.Schema.Ref))
		}
		for _, er := range m.Errors {
			eName, ok := refName(er.Ref, "#/components/errors/")
			if !ok || !errSet[eName] {
				errs = append(errs, fmt.Sprintf("method %q references unknown error %q", m.Name, er.Ref))
			}
		}
		if m.Passthrough {
			passthroughOps[m.Name] = true
		}
	}

	// Verify all 58 DevCouncil workbench methods are present as work.* passthrough ops.
	wbMethods := store.WorkbenchMethods()
	for _, wm := range wbMethods {
		op := "work." + wm
		if !seenOps[op] {
			errs = append(errs, fmt.Sprintf("missing DevCouncil workbench passthrough op %q", op))
		} else if !passthroughOps[op] {
			errs = append(errs, fmt.Sprintf("workbench op %q is not marked x-passthrough: true", op))
		}
	}
	if len(passthroughOps) != len(wbMethods) {
		errs = append(errs, fmt.Sprintf("passthrough op count = %d, DevCouncil store.WorkbenchMethods() = %d", len(passthroughOps), len(wbMethods)))
	}
	if len(doc.Methods) < 91 {
		errs = append(errs, fmt.Sprintf("method count = %d, expected at least 91", len(doc.Methods)))
	}
	return errs
}

// CheckCompatibility enforces additive-only evolution within ProtocolVersion = 1.
func CheckCompatibility(base, head *OpenRPCDoc) []string {
	var breaks []string
	if head.Info.Protocol != base.Info.Protocol {
		breaks = append(breaks, fmt.Sprintf("protocol version changed from %d to %d", base.Info.Protocol, head.Info.Protocol))
		return breaks
	}

	headMethods := map[string]MethodSpec{}
	for _, m := range head.Methods {
		headMethods[m.Name] = m
	}
	for _, bm := range base.Methods {
		hm, ok := headMethods[bm.Name]
		if !ok {
			breaks = append(breaks, fmt.Sprintf("removed operation %q in protocol v%d", bm.Name, base.Info.Protocol))
			continue
		}
		if bm.Availability == "always" && hm.Availability != "always" {
			breaks = append(breaks, fmt.Sprintf("operation %q downgraded from always to %q", bm.Name, hm.Availability))
		}
	}

	headErrors := map[string]ErrorCodeSpec{}
	for _, ec := range head.ErrorCodes {
		headErrors[ec.Code] = ec
	}
	for _, bec := range base.ErrorCodes {
		if _, ok := headErrors[bec.Code]; !ok {
			breaks = append(breaks, fmt.Sprintf("removed error code %q", bec.Code))
		}
	}

	baseNames := make([]string, 0, len(base.Components.Schemas))
	for name := range base.Components.Schemas {
		baseNames = append(baseNames, name)
	}
	sort.Strings(baseNames)
	for _, name := range baseNames {
		bs := base.Components.Schemas[name]
		hs := head.Components.Schemas[name]
		if hs == nil {
			breaks = append(breaks, fmt.Sprintf("removed schema %q", name))
			continue
		}
		breaks = append(breaks, checkSchemaCompat(name, bs, hs)...)
	}
	return breaks
}

func checkSchemaCompat(path string, base, head *JSONSchema) []string {
	var breaks []string
	if base.Ref != "" || head.Ref != "" {
		if base.Ref != head.Ref {
			breaks = append(breaks, fmt.Sprintf("%s: $ref changed from %q to %q", path, base.Ref, head.Ref))
		}
		return breaks
	}
	bTypes := base.TypeList()
	hTypes := head.TypeList()
	for _, bt := range bTypes {
		if len(hTypes) > 0 && !slices.Contains(hTypes, bt) {
			breaks = append(breaks, fmt.Sprintf("%s: type %q removed (now %v)", path, bt, hTypes))
		}
	}
	for _, ev := range base.Enum {
		if len(head.Enum) > 0 && !slices.Contains(head.Enum, ev) {
			breaks = append(breaks, fmt.Sprintf("%s: enum value %q removed", path, ev))
		}
	}
	// Check required fields: adding a new required field is breaking for requests
	// and existing shapes; check both existing fields promoted to required and new required fields.
	for _, req := range head.Required {
		if !slices.Contains(base.Required, req) {
			breaks = append(breaks, fmt.Sprintf("%s: field %q became required in protocol v1", path, req))
		}
	}
	bKeys := make([]string, 0, len(base.Properties))
	for k := range base.Properties {
		bKeys = append(bKeys, k)
	}
	sort.Strings(bKeys)
	for _, k := range bKeys {
		hp, ok := head.Properties[k]
		if !ok {
			breaks = append(breaks, fmt.Sprintf("%s.%s: property removed", path, k))
			continue
		}
		breaks = append(breaks, checkSchemaCompat(path+"."+k, base.Properties[k], hp)...)
	}
	if base.Items != nil && head.Items != nil {
		breaks = append(breaks, checkSchemaCompat(path+"[]", base.Items, head.Items)...)
	}
	return breaks
}
