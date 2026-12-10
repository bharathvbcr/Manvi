package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
)

type legacyContractField struct {
	Type     string                          `json:"type"`
	Required bool                            `json:"required"`
	Nullable bool                            `json:"nullable,omitempty"`
	Items    *legacyContractField            `json:"items,omitempty"`
	Fields   map[string]*legacyContractField `json:"fields,omitempty"`
}

type legacyContractOps struct {
	Always   []string `json:"always"`
	Optional []string `json:"optional"`
}

type legacyServeContract struct {
	Comment  string                          `json:"$comment"`
	Protocol int                             `json:"protocol"`
	Ops      legacyContractOps               `json:"ops"`
	Types    map[string]*legacyContractField `json:"types"`
}

// GenerateLegacySummary derives contracts/serve.ops.schema.json deterministically
// from the canonical OpenRPC IDL (zero Go reflection).
func GenerateLegacySummary(doc *OpenRPCDoc) ([]byte, error) {
	var always, optional []string
	for _, m := range doc.Methods {
		if m.Availability == "always" {
			always = append(always, m.Name)
		} else {
			optional = append(optional, m.Name)
		}
	}
	sort.Strings(always)
	sort.Strings(optional)

	types := map[string]*legacyContractField{}
	names := make([]string, 0, len(doc.Components.Schemas))
	for name := range doc.Components.Schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := doc.Components.Schemas[name]
		if len(s.Enum) > 0 {
			continue
		}
		types[name] = schemaToLegacyField(doc, s, false)
	}

	out := legacyServeContract{
		Comment:  "Generated deterministically from contracts/serve.openrpc.json by cmd/servegen. Do not edit by hand; edit contracts/serve.openrpc.json instead.",
		Protocol: doc.Info.Protocol,
		Ops:      legacyContractOps{Always: always, Optional: optional},
		Types:    types,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func schemaToLegacyField(doc *OpenRPCDoc, s *JSONSchema, required bool) *legacyContractField {
	if s == nil {
		return &legacyContractField{Type: "any", Required: required}
	}
	if s.Ref != "" {
		if target, ok := refName(s.Ref, "#/components/schemas/"); ok && doc.Components.Schemas[target] != nil {
			return schemaToLegacyField(doc, doc.Components.Schemas[target], required)
		}
	}
	if len(s.OneOf) > 0 {
		nullable := false
		var primary *JSONSchema
		for _, sub := range s.OneOf {
			pt, _ := sub.PrimaryType()
			if pt == "" && slices.Contains(sub.TypeList(), "null") {
				nullable = true
			} else if primary == nil {
				primary = sub
			}
		}
		f := schemaToLegacyField(doc, primary, required)
		f.Nullable = f.Nullable || nullable
		return f
	}
	pt, nullable := s.PrimaryType()
	switch pt {
	case "":
		return &legacyContractField{Type: "any", Required: required, Nullable: nullable}
	case "string", "boolean", "integer", "number":
		return &legacyContractField{Type: pt, Required: required, Nullable: nullable}
	case "array":
		return &legacyContractField{
			Type:     "array",
			Required: required,
			Nullable: nullable,
			Items:    schemaToLegacyField(doc, s.Items, false),
		}
	case "object":
		if len(s.Properties) == 0 {
			if ap, ok := s.AdditionalProperties.(map[string]any); ok {
				raw, _ := json.Marshal(ap)
				var apSchema JSONSchema
				_ = json.Unmarshal(raw, &apSchema)
				return &legacyContractField{
					Type:     "map",
					Required: required,
					Nullable: nullable,
					Items:    schemaToLegacyField(doc, &apSchema, false),
				}
			}
		}
		fields := map[string]*legacyContractField{}
		keys := make([]string, 0, len(s.Properties))
		for k := range s.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fields[k] = schemaToLegacyField(doc, s.Properties[k], slices.Contains(s.Required, k))
		}
		return &legacyContractField{
			Type:     "object",
			Required: required,
			Nullable: nullable,
			Fields:   fields,
		}
	default:
		return &legacyContractField{Type: "any", Required: required, Nullable: nullable}
	}
}

// WireFixture is one black-box NDJSON conformance test case generated from the IDL.
type WireFixture struct {
	Name      string          `json:"name"`
	Kind      string          `json:"kind"` // "live_roundtrip", "response_decode", "error_code", "version_caps"
	Request   json.RawMessage `json:"request,omitempty"`
	Response  json.RawMessage `json:"response,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	ExpectOK  *bool           `json:"expect_ok,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Notes     string          `json:"notes,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

// GenerateWireFixtures emits deterministic black-box NDJSON wire conformance fixtures
// in Manvi/contracts/serve.conformance.ndjson.
func GenerateWireFixtures(doc *OpenRPCDoc) ([]byte, error) {
	fixtures := []WireFixture{
		{
			Name:     "live_hello_v1",
			Kind:     "live_roundtrip",
			Request:  json.RawMessage(fmt.Sprintf(`{"id":"c-hello","op":"hello","params":{"protocol":%d,"host":"conformance"}}`, doc.Info.Protocol)),
			ExpectOK: boolPtr(true),
			Notes:    "ProtocolVersion = 1 handshake succeeds against live server.",
		},
		{
			Name:      "live_hello_bad_protocol",
			Kind:      "live_roundtrip",
			Request:   json.RawMessage(`{"id":"c-hello-bad","op":"hello","params":{"protocol":999}}`),
			ExpectOK:  boolPtr(false),
			ErrorCode: "E_BAD_REQUEST",
			Notes:     "Unsupported protocol version returns E_BAD_REQUEST.",
		},
		{
			Name:      "live_unknown_op",
			Kind:      "live_roundtrip",
			Request:   json.RawMessage(`{"id":"c-unknown","op":"no.such.op","params":{}}`),
			ExpectOK:  boolPtr(false),
			ErrorCode: "E_BAD_REQUEST",
			Notes:     "Unknown op returns E_BAD_REQUEST without closing the stream.",
		},
		{
			Name:     "live_chat_settle_basic",
			Kind:     "live_roundtrip",
			Request:  json.RawMessage(`{"id":"c-settle","op":"chat.settle","params":{"content":"<think>plan</think>done","server_parsed_calls":true}}`),
			ExpectOK: boolPtr(true),
			Notes:    "chat.settle separates reasoning from visible text.",
		},
		{
			Name:     "live_chat_forget_basic",
			Kind:     "live_roundtrip",
			Request:  json.RawMessage(`{"id":"c-forget","op":"chat.forget","params":{"session_id":"conformance-session"}}`),
			ExpectOK: boolPtr(true),
			Notes:    "chat.forget succeeds cleanly.",
		},
		{
			Name:     "decode_hello_tristate_absent",
			Kind:     "response_decode",
			Response: json.RawMessage(`{"id":"d-1","ok":true,"result":{"protocol":1,"ops":["hello"],"posture":"host"}}`),
			ExpectOK: boolPtr(true),
			Notes:    "Absent managed_providers/op_limits must decode as unknown/None, never empty.",
		},
		{
			Name:     "decode_hello_tristate_null",
			Kind:     "response_decode",
			Response: json.RawMessage(`{"id":"d-2","ok":true,"result":{"protocol":1,"ops":["hello"],"posture":"host","managed_providers":null,"op_limits":null,"withholds_provider_credentials":null,"withheld_provider_env":null}}`),
			ExpectOK: boolPtr(true),
			Notes:    "Explicit null managed_providers must decode as unknown/None.",
		},
		{
			Name:     "decode_hello_tristate_present_and_unknown_field",
			Kind:     "response_decode",
			Response: json.RawMessage(`{"id":"d-3","ok":true,"result":{"protocol":1,"ops":["hello","work.runs.managed.prepare"],"posture":"host","managed_providers":["codex","claude"],"op_limits":{"hello":{"lane":"inline","deadline_ms":0}},"withholds_provider_credentials":true,"withheld_provider_env":["ANTHROPIC_API_KEY"],"future_additive_field":{"v":1}}}`),
			ExpectOK: boolPtr(true),
			Notes:    "Unknown additive fields are ignored; present managed_providers decodes cleanly.",
		},
		{
			Name:     "decode_serve_status",
			Kind:     "response_decode",
			Response: json.RawMessage(`{"id":"d-4","ok":true,"result":{"protocol":1,"owner_id":"manvi-42-100-abcd","process_id":42,"controller":true,"jobs":[{"id":"run-1","owner_id":"manvi-42-100-abcd","session_id":"s1","process_id":43,"phase":"running","provider":"codex","activated":true}],"idle_exit_ms":300000}}`),
			ExpectOK: boolPtr(true),
			Notes:    "serve.status response round-trips across all SDKs.",
		},
		{
			Name:     "decode_policy_decision",
			Kind:     "response_decode",
			Response: json.RawMessage(`{"id":"d-5","ok":true,"result":{"action":"allow","rule":"scope.planned","severity":"soft","reason":"ok","target":"a.go","task_id":"t-1","demoted":"","grant_id":"","granted_by":"","widened":"","degraded":[]}}`),
			ExpectOK: boolPtr(true),
			Notes:    "Policy RawDecision round-trips across all SDKs.",
		},
		{
			Name:    "version_caps_socket_supported",
			Kind:    "version_caps",
			Payload: json.RawMessage(`{"name":"manvi","version":"0.1.0","go":"go1.27.4","platform":"linux/amd64","accepts_credential_fd":1,"withholds_provider_credentials":true,"withheld_provider_env":["ANTHROPIC_API_KEY"],"serve_protocol":1,"serve_socket":true}`),
			Notes:   "VersionCapabilities with serve_socket=true reports socket serving supported.",
		},
		{
			Name:    "version_caps_socket_absent",
			Kind:    "version_caps",
			Payload: json.RawMessage(`{"name":"manvi","go":"go1.27.4","platform":"linux/amd64"}`),
			Notes:   "Older manvi version --json without serve_socket reports socket serving unsupported.",
		},
	}

	// Emit one conformance fixture for every canonical E_* error code (all 21).
	for _, ec := range doc.ErrorCodes {
		resp, err := json.Marshal(map[string]any{
			"id": "err-" + ec.Code,
			"ok": false,
			"error": map[string]any{
				"code":      ec.Code,
				"message":   ec.Description,
				"retryable": ec.Retryable,
			},
		})
		if err != nil {
			return nil, err
		}
		fixtures = append(fixtures, WireFixture{
			Name:      "error_code_" + ec.Code,
			Kind:      "error_code",
			Response:  resp,
			ExpectOK:  boolPtr(false),
			ErrorCode: ec.Code,
			Notes:     "Canonical error code envelope fixture.",
		})
	}

	var buf bytes.Buffer
	for _, fx := range fixtures {
		line, err := json.Marshal(fx)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}
