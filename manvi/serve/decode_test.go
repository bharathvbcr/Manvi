package serve

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeWireParamsPreservesStructuralValidationWhileIgnoringUnknownKeys(t *testing.T) {
	type sample struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	// Valid object with unknown additive keys succeeds.
	var got sample
	if err := decodeWireParams(json.RawMessage(`{"name":"ok","count":3,"future_flag":true,"nested":{"x":1}}`), &got); err != nil {
		t.Fatalf("unknown keys rejected: %v", err)
	}
	if got.Name != "ok" || got.Count != 3 {
		t.Fatalf("decoded = %+v, want {Name:ok Count:3}", got)
	}

	// Structural violations are still refused.
	bad := map[string]string{
		"empty":           ``,
		"null":            `null`,
		"array":           `["ok"]`,
		"string":          `"ok"`,
		"malformed":       `{"name":`,
		"invalid utf8":    "{\"name\":\"a\xff\"}",
		"lone surrogate":  `{"name":"a\ud800"}`,
		"duplicate key":   `{"name":"a","name":"b"}`,
		"escaped dup key": `{"name":"a","nam\u0065":"b"}`,
		"trailing token":  `{"name":"a"} {}`,
	}
	for name, raw := range bad {
		var dst sample
		if err := decodeWireParams(json.RawMessage(raw), &dst); err == nil {
			t.Errorf("%s: expected error, decoded %+v", name, dst)
		}
	}

	// Byte-size limit is enforced by decodeWireObject.
	if _, err := decodeWireObject(json.RawMessage(`{"a":"`+strings.Repeat("x", 64)+`"}`), 32); err == nil {
		t.Fatal("oversize object accepted")
	}
}

func TestHelloEnforcesRequiredProtocolAndNegotiatesVersionRanges(t *testing.T) {
	// Invalid hello requests must return E_BAD_REQUEST.
	invalid := map[string]json.RawMessage{
		"omitted params":     nil,
		"empty object":       json.RawMessage(`{}`),
		"zero protocol":      json.RawMessage(`{"protocol":0}`),
		"negative protocol":  json.RawMessage(`{"protocol":-1}`),
		"negative min":       json.RawMessage(`{"protocol":1,"min_protocol":-1}`),
		"negative max":       json.RawMessage(`{"protocol":1,"max_protocol":-1}`),
		"inverted range":     json.RawMessage(`{"protocol":1,"min_protocol":2,"max_protocol":1}`),
		"protocol outside":   json.RawMessage(`{"protocol":3,"min_protocol":1,"max_protocol":2}`),
		"non-overlapping":    json.RawMessage(`{"protocol":3,"min_protocol":3,"max_protocol":4}`),
		"single mismatch":    json.RawMessage(`{"protocol":3,"host":"gitpulse"}`),
		"non-object params":  json.RawMessage(`[1]`),
		"duplicate protocol": json.RawMessage(`{"protocol":1,"protocol":1}`),
	}
	for name, params := range invalid {
		t.Run("reject/"+name, func(t *testing.T) {
			resp := roundTrip(t, hostOpts(), Request{ID: "h", Op: OpHello, Params: params})[0]
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("hello(%s) = %+v, want E_BAD_REQUEST", name, resp)
			}
		})
	}
	// Trailing token directly on hello raw params is rejected with E_BAD_REQUEST.
	if _, e := New(&strings.Builder{}, hostOpts()).hello(json.RawMessage(`{"protocol":1} {}`)); e == nil || e.Code != ErrBadRequest {
		t.Fatalf("hello(trailing token) = %+v, want E_BAD_REQUEST", e)
	}

	// Valid hello requests (including legacy Protocol 1 host, Protocol 2 host,
	// range negotiation, and unknown additive fields) succeed and negotiate
	// the highest shared protocol in [MinProtocolVersion, MaxProtocolVersion].
	valid := []struct {
		name         string
		params       json.RawMessage
		wantProtocol int
	}{
		{"legacy gitpulse", json.RawMessage(`{"protocol":1,"host":"gitpulse"}`), 1},
		{"exact v1 range", json.RawMessage(`{"protocol":1,"min_protocol":1,"max_protocol":1}`), 1},
		{"protocol 2 host", json.RawMessage(`{"protocol":2,"host":"gitpulse"}`), 2},
		{"newer host overlap", json.RawMessage(`{"protocol":2,"min_protocol":1,"max_protocol":2,"host":"gitpulse"}`), 2},
		{"future host overlap", json.RawMessage(`{"protocol":3,"min_protocol":2,"max_protocol":3,"host":"gitpulse"}`), 2},
		{"min only overlap", json.RawMessage(`{"protocol":2,"min_protocol":1}`), 2},
		{"max only overlap", json.RawMessage(`{"protocol":1,"max_protocol":2}`), 2},
		{"unknown extra field", json.RawMessage(`{"protocol":1,"host":"gitpulse","future_capability":true}`), 1},
	}
	for _, tc := range valid {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			resp := roundTrip(t, hostOpts(), Request{ID: "h", Op: OpHello, Params: tc.params})[0]
			if !resp.OK {
				t.Fatalf("hello(%s) failed: %+v", tc.name, resp.Error)
			}
			var got HelloResult
			if err := json.Unmarshal(resp.Result, &got); err != nil {
				t.Fatalf("unmarshal hello result: %v", err)
			}
			if got.Protocol != tc.wantProtocol || got.MinProtocol != MinProtocolVersion || got.MaxProtocol != MaxProtocolVersion {
				t.Fatalf("negotiated = %+v, want protocol=%d min=%d max=%d", got, tc.wantProtocol, MinProtocolVersion, MaxProtocolVersion)
			}
		})
	}
}

func TestAllWireOperationsIgnoreUnknownFields(t *testing.T) {
	// Exercise wire operations across the server with an unknown additive field
	// and assert none fail with E_BAD_REQUEST due to unknown keys.
	root := devmapRoot(t)
	harnessResolver := newTestResolver(t)

	opts := Options{
		HardRules: true,
		Modules: []Module{
			HarnessModule{Resolver: harnessResolver},
			ControlModule{Control: noServerControl{}},
		},
	}

	requests := []Request{
		{ID: "hello", Op: OpHello, Params: json.RawMessage(`{"protocol":1,"host":"gitpulse","unknown_additive":true}`)},
		{ID: "policy_file", Op: OpPolicyCheckFile, Params: json.RawMessage(`{"root":` + quote(root) + `,"path":"a.go","op":"write","unknown_additive":true}`)},
		{ID: "policy_cmd", Op: OpPolicyCheckCommand, Params: json.RawMessage(`{"root":` + quote(root) + `,"command":"go test ./...","unknown_additive":true}`)},
		{ID: "chat_forget", Op: OpChatForget, Params: json.RawMessage(`{"session_id":"s1","unknown_additive":true}`)},
		{ID: "harness_resolve", Op: OpHarnessResolve, Params: json.RawMessage(`{"session_id":"s1","provider":"local","spec":{"kind":"named","name":"registered","unknown_nested":1},"unknown_additive":true}`)},
		{ID: "serve_status", Op: OpServeStatus, Params: json.RawMessage(`{"unknown_additive":true}`)},
		{ID: "serve_stop_all", Op: OpServeStopAll, Params: json.RawMessage(`{"wait_ms":10,"unknown_additive":true}`)},
		{ID: "serve_takeover", Op: OpServeTakeover, Params: json.RawMessage(`{"unknown_additive":true}`)},
	}

	responses := roundTrip(t, opts, requests...)
	for _, resp := range responses {
		if !resp.OK {
			t.Errorf("op %s rejected request with unknown field: %+v", resp.ID, resp.Error)
		}
	}

	// Non-wire untrusted model output decoders must remain strict.
	if _, err := decodeEnhancement([]byte(`{"title":"Fix bug","unknown_model_key":true}`), enhancementRecord{
		Fields: []string{"title"},
		Source: json.RawMessage(`{"title":"bug"}`),
	}); err == nil {
		t.Fatal("non-wire decodeEnhancement accepted unknown field")
	}

	// Verify direct helper decoders for assist/suggest/organize also ignore unknown keys.
	if _, e := decodeAssistParams([]byte(`{"system":"s","user":"u","max_output_tokens":10,"unknown_additive":true}`)); e != nil {
		t.Errorf("decodeAssistParams rejected unknown field: %+v", e)
	}
	if _, err := Suggest(context.Background(), &suggestFakeStore{withLinks: true}, json.RawMessage(`{"limit":1,"unknown_additive":true}`)); err != nil {
		t.Errorf("Suggest rejected unknown field: %v", err)
	}
	if _, err := Organize(context.Background(), &organizeFakeStore{withLinks: true}, json.RawMessage(`{"unknown_additive":true}`)); err != nil {
		t.Errorf("Organize rejected unknown field: %v", err)
	}
}
