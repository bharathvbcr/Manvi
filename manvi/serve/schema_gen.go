package serve

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

const (
	// JSONSchemaDraft202012 is the standard JSON Schema meta-schema URI emitted
	// by contracts/serve.ops.schema.json.
	JSONSchemaDraft202012 = "https://json-schema.org/draft/2020-12/schema"
	serveContractSchemaID = "https://github.com/bharathvbcr/Manvi/contracts/serve.ops.schema.json"
)

// ServeContractDocument is the top-level Draft 2020-12 JSON Schema document
// generated from the typed Router registry.
type ServeContractDocument struct {
	Schema     string                     `json:"$schema"`
	ID         string                     `json:"$id"`
	Comment    string                     `json:"$comment"`
	Title      string                     `json:"title"`
	Type       string                     `json:"type"`
	Protocol   int                        `json:"protocol"`
	ErrorCodes []string                   `json:"error_codes"`
	Envelopes  ContractEnvelopes          `json:"envelopes"`
	Ops        ContractOps                `json:"ops"`
	Operations map[string]OperationSchema `json:"operations"`
	Defs       map[string]any             `json:"$defs"`
}

// ContractEnvelopes links the top-level wire envelopes into $defs.
type ContractEnvelopes struct {
	Request  map[string]any `json:"request"`
	Response map[string]any `json:"response"`
	Error    map[string]any `json:"error"`
}

// ContractOps partitions served operations into always-present and optional.
type ContractOps struct {
	Always   []string `json:"always"`
	Optional []string `json:"optional"`
}

// OperationSchema binds one registered operation name to its Draft 2020-12
// parameter schema, result schema, availability, and declared error codes.
type OperationSchema struct {
	Availability string   `json:"availability"`
	Params       any      `json:"params"`
	Result       any      `json:"result"`
	Errors       []string `json:"errors"`
}

type schemaBuilder struct {
	defs     map[string]any
	visiting map[reflect.Type]string
}

func newSchemaBuilder() *schemaBuilder {
	return &schemaBuilder{
		defs:     map[string]any{},
		visiting: map[reflect.Type]string{},
	}
}

// wireTypeAlias provides stable PascalCase $defs names for unexported or
// aliased wire structs.
var wireTypeAlias = map[reflect.Type]string{
	reflect.TypeFor[devmapStatusParams](): "DevmapStatusParams",
	reflect.TypeFor[devmapQueryParams]():  "DevmapQueryParams",
	reflect.TypeFor[refineRequest]():      "RefineParams",
	reflect.TypeFor[followResult]():       "ManagedFollowResult",
	reflect.TypeFor[generationRequest]():  "EnhancementGenerateParams",
	reflect.TypeFor[AssistParams]():       "AssistCompleteParams",
	reflect.TypeFor[AssistResult]():       "AssistCompleteResult",
	reflect.TypeFor[managedRun]():         "ManagedRun",
}

// typeEnumValues declares explicit enum domains for named Go types.
var typeEnumValues = map[reflect.Type][]any{
	reflect.TypeFor[Posture]():         {string(PostureDevCouncil), string(PostureHost)},
	reflect.TypeFor[policy.Action]():   {string(policy.Allow), string(policy.Warn), string(policy.Deny)},
	reflect.TypeFor[policy.Severity](): {string(policy.Hard), string(policy.Soft), string(policy.WarnSeverity), string(policy.None)},
	reflect.TypeFor[mapclient.QueryKind](): {
		"affected", "blast_radius", "callers", "callees", "clones", "dead",
		"dependencies", "deps", "explore", "impact", "neighbors", "preview",
		"search", "trace",
	},
}

// fieldEnumValues declares explicit enum domains for string fields whose Go
// type is plain `string`.
var fieldEnumValues = map[string][]any{
	"HelloResult.posture":         {string(PostureDevCouncil), string(PostureHost)},
	"FileCheckParams.op":          {"create", "modify", "delete", "write"},
	"HarnessSpecRef.kind":         {HarnessKindRepo, HarnessKindNamed, HarnessKindInline},
	"ManagedHarness.kind":         {HarnessKindRepo, HarnessKindNamed},
	"ManagedContinueResult.state": {"delivered", "ended", "parked", "queued", "running", "unresolved"},
	"ServeJob.phase":              {"awaiting_activation", "cancelled", "completed", "failed", "interrupted", "preparing", "running"},
}

func (b *schemaBuilder) defName(t reflect.Type) string {
	if alias, ok := wireTypeAlias[t]; ok {
		return alias
	}
	name := t.Name()
	if name == "" {
		return ""
	}
	if pkg := t.PkgPath(); pkg != "" && !strings.HasSuffix(pkg, "/manvi/serve") {
		parts := strings.Split(pkg, "/")
		prefix := parts[len(parts)-1]
		if prefix != "" {
			prefix = strings.ToUpper(prefix[:1]) + prefix[1:]
			return prefix + name
		}
	}
	if name[0] >= 'a' && name[0] <= 'z' {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	return name
}

// registerStruct adds a named struct to $defs and returns a $ref to it.
func (b *schemaBuilder) registerStruct(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	name := b.defName(t)
	if name == "" {
		return b.describeStructObject(t)
	}
	ref := map[string]any{"$ref": "#/$defs/" + name}
	if _, ok := b.defs[name]; ok {
		return ref
	}
	if _, inProgress := b.visiting[t]; inProgress {
		return ref
	}
	b.visiting[t] = name
	b.defs[name] = b.describeStructObject(t)
	delete(b.visiting, t)
	return ref
}

// describeType converts a Go reflect.Type into a Draft 2020-12 JSON Schema
// object, flattening anonymous embedded structs, marking nullable pointers /
// slices / maps, separating JSON optionality from Go omitempty tags, and
// emitting explicit enum domains.
func (b *schemaBuilder) describeType(t reflect.Type, nonNull bool) map[string]any {
	nullable := false
	if t.Kind() == reflect.Pointer {
		nullable = true
		t = t.Elem()
	}
	if t == reflect.TypeFor[json.RawMessage]() || t.Kind() == reflect.Interface {
		return map[string]any{}
	}
	if t == reflect.TypeFor[time.Time]() {
		s := map[string]any{"format": "date-time"}
		if nullable && !nonNull {
			s["type"] = []string{"string", "null"}
		} else {
			s["type"] = "string"
		}
		return s
	}

	if enums, ok := typeEnumValues[t]; ok {
		s := map[string]any{"enum": enums}
		if nullable && !nonNull {
			s["type"] = []string{"string", "null"}
			s["enum"] = append(append([]any(nil), enums...), nil)
		} else {
			s["type"] = "string"
		}
		return s
	}

	switch {
	case t.Kind() == reflect.String:
		return primitiveSchema("string", nullable && !nonNull)
	case t.Kind() == reflect.Bool:
		return primitiveSchema("boolean", nullable && !nonNull)
	case t.Kind() >= reflect.Float32 && t.Kind() <= reflect.Float64:
		return primitiveSchema("number", nullable && !nonNull)
	case t.Kind() >= reflect.Int && t.Kind() <= reflect.Uint64:
		return primitiveSchema("integer", nullable && !nonNull)
	case t.Kind() == reflect.Map:
		// Go nil maps marshal as null on the wire unless explicitly non-null.
		s := map[string]any{
			"additionalProperties": b.describeType(t.Elem(), false),
		}
		if nonNull {
			s["type"] = "object"
		} else {
			s["type"] = []string{"object", "null"}
		}
		return s
	case t.Kind() == reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			// []byte marshals as base64 string or null in encoding/json.
			return primitiveSchema("string", !nonNull)
		}
		// Go nil slices marshal as null on the wire unless explicitly non-null.
		s := map[string]any{
			"items": b.describeType(t.Elem(), false),
		}
		if nonNull {
			s["type"] = "array"
		} else {
			s["type"] = []string{"array", "null"}
		}
		return s
	case t.Kind() == reflect.Struct:
		ref := b.registerStruct(t)
		if nullable && !nonNull {
			return map[string]any{
				"anyOf": []any{ref, map[string]any{"type": "null"}},
			}
		}
		return ref
	default:
		panic("contract: unsupported wire type " + t.String())
	}
}

func primitiveSchema(typ string, nullable bool) map[string]any {
	if nullable {
		return map[string]any{"type": []string{typ, "null"}}
	}
	return map[string]any{"type": typ}
}

func (b *schemaBuilder) describeStructObject(t reflect.Type) map[string]any {
	props := map[string]any{}
	reqSet := map[string]bool{}
	ownerName := b.defName(t)
	b.collectStructFields(t, ownerName, props, reqSet, map[string]bool{})

	obj := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(reqSet) > 0 {
		req := make([]string, 0, len(reqSet))
		for k := range reqSet {
			req = append(req, k)
		}
		sort.Strings(req)
		obj["required"] = req
	}
	return obj
}

type contractTagOpts struct {
	hasRequired bool
	required    bool
	nonNull     bool
	enumValues  []any
}

func parseContractTag(raw string) contractTagOpts {
	var out contractTagOpts
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "required":
			out.hasRequired = true
			out.required = true
		case part == "optional":
			out.hasRequired = true
			out.required = false
		case part == "nonnull":
			out.nonNull = true
		case strings.HasPrefix(part, "enum="):
			vals := strings.Split(strings.TrimPrefix(part, "enum="), "|")
			for _, v := range vals {
				out.enumValues = append(out.enumValues, v)
			}
		}
	}
	return out
}

// collectStructFields flattens anonymous embedded structs (matching Go's
// encoding/json field promotion and outer-field shadowing) and separates JSON
// wire optionality from Go's `omitempty` tag.
func (b *schemaBuilder) collectStructFields(t reflect.Type, ownerName string, props map[string]any, reqSet map[string]bool, seen map[string]bool) {
	// First pass: direct (non-embedded) fields win over embedded fields.
	var embedded []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		jsonTag, hasJSON := f.Tag.Lookup("json")
		if jsonTag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(jsonTag, ",")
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
		if !f.IsExported() || !hasJSON {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if seen[name] {
			continue
		}
		seen[name] = true

		cOpts := parseContractTag(f.Tag.Get("contract"))
		child := b.describeType(f.Type, cOpts.nonNull)
		if ownerName == "Error" && name == "code" {
			child = map[string]any{"$ref": "#/$defs/ErrorCode"}
		} else if len(cOpts.enumValues) > 0 {
			child["enum"] = cOpts.enumValues
		} else if enums, ok := fieldEnumValues[ownerName+"."+name]; ok {
			child["enum"] = enums
		}
		props[name] = child

		required := !strings.Contains(opts, "omitempty") && f.Type.Kind() != reflect.Pointer
		if cOpts.hasRequired {
			required = cOpts.required
		}
		if required {
			reqSet[name] = true
		}
	}
	// Second pass: flatten anonymous embedded structs.
	for _, ef := range embedded {
		ft := ef.Type
		isPtr := ft.Kind() == reflect.Pointer
		if isPtr {
			ft = ft.Elem()
		}
		embeddedProps := map[string]any{}
		embeddedReq := map[string]bool{}
		b.collectStructFields(ft, b.defName(ft), embeddedProps, embeddedReq, map[string]bool{})
		for k, v := range embeddedProps {
			if seen[k] {
				continue
			}
			seen[k] = true
			props[k] = v
			if embeddedReq[k] && !isPtr {
				reqSet[k] = true
			}
		}
	}
}

// BuildServeContract builds the full Draft 2020-12 JSON Schema contract from
// the typed Router registrations of a minimal (always) and full (optional)
// server. Every registered operation must have a complete OpSpec.
func BuildServeContract(alwaysOps []string, fullRouter *Router) (ServeContractDocument, error) {
	b := newSchemaBuilder()

	// Register ErrorCode enum and wire envelopes first.
	codes := AllErrorCodes()
	enumCodes := make([]any, len(codes))
	for i, c := range codes {
		enumCodes[i] = c
	}
	b.defs["ErrorCode"] = map[string]any{
		"type":        "string",
		"enum":        enumCodes,
		"description": "Stable wire error codes returned by manvi serve. Hosts must treat unknown future codes as generic failures.",
	}
	reqRef := b.registerStruct(reflect.TypeFor[Request]())
	respRef := b.registerStruct(reflect.TypeFor[Response]())
	errRef := b.registerStruct(reflect.TypeFor[Error]())

	alwaysSorted := append([]string(nil), alwaysOps...)
	slices.Sort(alwaysSorted)

	allOps := fullRouter.operations()
	specs := fullRouter.Specs()

	var optional []string
	operations := make(map[string]OperationSchema, len(allOps))
	for _, op := range allOps {
		avail := "optional"
		if slices.Contains(alwaysSorted, op) {
			avail = "always"
		} else {
			optional = append(optional, op)
		}
		spec, ok := specs[op]
		if !ok || !spec.hasParams() || !spec.hasResult() {
			return ServeContractDocument{}, fmt.Errorf("operation %q is registered without a complete OpSpec", op)
		}
		var paramsSchema any
		if len(spec.ParamsSchema) > 0 {
			if err := json.Unmarshal(spec.ParamsSchema, &paramsSchema); err != nil {
				return ServeContractDocument{}, fmt.Errorf("operation %q params schema: %w", op, err)
			}
		} else {
			paramsSchema = b.describeType(spec.ParamsType, true)
		}
		var resultSchema any
		if len(spec.ResultSchema) > 0 {
			if err := json.Unmarshal(spec.ResultSchema, &resultSchema); err != nil {
				return ServeContractDocument{}, fmt.Errorf("operation %q result schema: %w", op, err)
			}
		} else {
			resultSchema = b.describeType(spec.ResultType, true)
		}
		errList := append([]string(nil), spec.Errors...)
		slices.Sort(errList)
		errList = slices.Compact(errList)
		if errList == nil {
			errList = []string{}
		}
		operations[op] = OperationSchema{
			Availability: avail,
			Params:       paramsSchema,
			Result:       resultSchema,
			Errors:       errList,
		}
	}

	return ServeContractDocument{
		Schema:  JSONSchemaDraft202012,
		ID:      serveContractSchemaID,
		Comment: "Generated from the typed Router registry in manvi/serve by TestServeContractMatchesGoTypes; regenerate with MANVI_UPDATE_CONTRACT=1. Hosts validate payloads against this Draft 2020-12 JSON Schema. Additive-only within a protocol version.",
		Title:   "Manvi Serve Wire Contract",
		Type:    "object",
		Protocol: ProtocolVersion,
		ErrorCodes: codes,
		Envelopes: ContractEnvelopes{
			Request:  reqRef,
			Response: respRef,
			Error:    errRef,
		},
		Ops: ContractOps{
			Always:   alwaysSorted,
			Optional: optional,
		},
		Operations: operations,
		Defs:       b.defs,
	}, nil
}
