package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"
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
		"non-overlapping":    json.RawMessage(`{"protocol":2,"min_protocol":2,"max_protocol":3}`),
		"single mismatch":    json.RawMessage(`{"protocol":2,"host":"gitpulse"}`),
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

	// Valid hello requests (including legacy Protocol 1 host, range negotiation,
	// and unknown additive fields) succeed and negotiate Protocol 1.
	valid := map[string]json.RawMessage{
		"legacy gitpulse":     json.RawMessage(`{"protocol":1,"host":"gitpulse"}`),
		"exact range":         json.RawMessage(`{"protocol":1,"min_protocol":1,"max_protocol":1}`),
		"newer host overlap":  json.RawMessage(`{"protocol":2,"min_protocol":1,"max_protocol":2,"host":"gitpulse"}`),
		"min only overlap":    json.RawMessage(`{"protocol":2,"min_protocol":1}`),
		"max only overlap":    json.RawMessage(`{"protocol":1,"max_protocol":2}`),
		"unknown extra field": json.RawMessage(`{"protocol":1,"host":"gitpulse","future_capability":true}`),
	}
	for name, params := range valid {
		t.Run("accept/"+name, func(t *testing.T) {
			resp := roundTrip(t, hostOpts(), Request{ID: "h", Op: OpHello, Params: params})[0]
			if !resp.OK {
				t.Fatalf("hello(%s) failed: %+v", name, resp.Error)
			}
			var got HelloResult
			if err := json.Unmarshal(resp.Result, &got); err != nil {
				t.Fatalf("unmarshal hello result: %v", err)
			}
			if got.Protocol != ProtocolVersion || got.MinProtocol != MinProtocolVersion || got.MaxProtocol != MaxProtocolVersion {
				t.Fatalf("negotiated = %+v, want protocol=%d min=%d max=%d", got, ProtocolVersion, MinProtocolVersion, MaxProtocolVersion)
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

	// Declared strict security-widening harness surface must fail closed on unknown fields.
	strictResp := roundTrip(t, opts, Request{
		ID:     "harness_resolve_strict",
		Op:     OpHarnessResolve,
		Params: json.RawMessage(`{"session_id":"s1","provider":"local","spec":{"kind":"named","name":"registered","unknown_nested":1},"unknown_additive":true}`),
	})[0]
	if strictResp.OK || strictResp.Error == nil || strictResp.Error.Code != ErrBadRequest {
		t.Errorf("harness.resolve accepted unknown field: %+v", strictResp)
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

func TestCoreOperationsRejectStructuralViolations(t *testing.T) {
	srv := New(&strings.Builder{}, Options{HardRules: true})
	if srv.configErr != nil {
		t.Fatalf("configErr = %v", srv.configErr)
	}

	coreOps := []string{
		OpPolicyCheckFile,
		OpPolicyCheckCommand,
		OpGovernanceStatus,
		OpPolicyBundleVerifyAndApply,
		OpCapabilityProbe,
		OpLocalScan,
		OpChatPrepare,
		OpChatSettle,
		OpChatForget,
		OpServeCancel,
		OpHostResourcesStatus,
		OpHostResourcesDirectives,
	}

	badPayloads := map[string]string{
		"duplicate key":   `{"a":"1","a":"2"}`,
		"escaped dup key": `{"a":"1","\u0061":"2"}`,
		"invalid utf8":    "{\"a\":\"\xff\"}",
		"lone surrogate":  `{"a":"\ud800"}`,
		"null params":     `null`,
		"trailing data":   `{"a":"1"} {}`,
	}

	for _, op := range coreOps {
		for name, raw := range badPayloads {
			t.Run(op+"/"+name, func(t *testing.T) {
				_, opErr := srv.handle(context.Background(), Request{
					ID:     op + "-" + name,
					Op:     op,
					Params: json.RawMessage(raw),
				})
				if opErr == nil || opErr.Code != ErrBadRequest {
					t.Fatalf("%s(%s) = %+v, want E_BAD_REQUEST", op, name, opErr)
				}
			})
		}
	}
}

func TestCoreOperationsEnforceCaseSensitiveFieldNames(t *testing.T) {
	root := devmapRoot(t)
	var queriedRoot string
	srv := New(&strings.Builder{}, Options{
		HardRules: true,
		ActiveGrants: func(r string) int {
			queriedRoot = r
			return 1
		},
	})
	if srv.configErr != nil {
		t.Fatalf("configErr = %v", srv.configErr)
	}

	// Required fields with case-folded names must not bind and must fail with E_BAD_REQUEST.
	requiredFolded := map[string]string{
		OpPolicyCheckFile:            `{"ROOT":` + quote(root) + `,"path":"a.go","op":"write"}`,
		OpPolicyBundleVerifyAndApply: `{"SPACE_ID":"s1","version":1,"pinned_public_key_b64":"k","signature_b64":"s","bundle_json":"{}"}`,
		OpCapabilityProbe:            `{"MODEL":"qwen"}`,
		OpChatPrepare:                `{"SESSION_ID":"s1","context_window":4096}`,
		OpChatForget:                 `{"SESSION_ID":"s1"}`,
		OpServeCancel:                `{"ID":"req-1"}`,
	}
	for op, raw := range requiredFolded {
		t.Run("required/"+op, func(t *testing.T) {
			_, opErr := srv.handle(context.Background(), Request{
				ID:     "case-" + op,
				Op:     op,
				Params: json.RawMessage(raw),
			})
			if opErr == nil || opErr.Code != ErrBadRequest {
				t.Fatalf("%s(case-folded) = %+v, want E_BAD_REQUEST", op, opErr)
			}
		})
	}

	// Optional fields with case-folded names must not bind to Go struct fields.
	queriedRoot = ""
	if _, opErr := srv.handle(context.Background(), Request{
		ID:     "case-gov",
		Op:     OpGovernanceStatus,
		Params: json.RawMessage(`{"ROOT":` + quote(root) + `}`),
	}); opErr != nil {
		t.Fatalf("governance.status(case-folded) err = %+v", opErr)
	}
	if queriedRoot != "" {
		t.Fatalf("governance.status bound case-folded ROOT=%q", queriedRoot)
	}

	// chat.settle with case-folded CONTENT must not populate settled Content.
	res, opErr := srv.handle(context.Background(), Request{
		ID:     "case-settle",
		Op:     OpChatSettle,
		Params: json.RawMessage(`{"CONTENT":"hello"}`),
	})
	if opErr != nil {
		t.Fatalf("chat.settle(case-folded) err = %+v", opErr)
	}
	settled, ok := res.(SettleResult)
	if !ok || settled.Text != "" {
		t.Fatalf("chat.settle bound case-folded CONTENT: %+v", res)
	}

	// local.scan with case-folded TIMEOUT_MS:-1 must not bind TimeoutMS (which
	// would otherwise fail with negative timeout E_BAD_REQUEST).
	if _, opErr := srv.handle(context.Background(), Request{
		ID:     "case-scan",
		Op:     OpLocalScan,
		Params: json.RawMessage(`{"TIMEOUT_MS":-1,"endpoints":[]}`),
	}); opErr != nil {
		t.Fatalf("local.scan bound case-folded TIMEOUT_MS: %+v", opErr)
	}
}

func TestParsePolicyBundleSpecJSONRejectsStructuralAndCaseViolations(t *testing.T) {
	bad := map[string]string{
		"duplicate key":        `{"id":"b1","id":"b2","name":"n","version":"1"}`,
		"escaped dup key":      `{"id":"b1","i\u0064":"b2","name":"n","version":"1"}`,
		"case-folded field":    `{"ID":"b1","name":"n","version":"1"}`,
		"case-folded envelope": `{"EXECUTION_POLICY":{"id":"b1","name":"n","version":"1"}}`,
		"invalid utf8":         "{\"id\":\"b1\",\"name\":\"n\xff\",\"version\":\"1\"}",
		"lone surrogate":       `{"id":"b1","name":"n\ud800","version":"1"}`,
		"null":                 `null`,
		"trailing data":        `{"id":"b1","name":"n","version":"1"} {}`,
	}
	for name, raw := range bad {
		t.Run(name, func(t *testing.T) {
			if spec, err := parsePolicyBundleSpecJSON(raw); err == nil {
				t.Fatalf("parsePolicyBundleSpecJSON(%s) accepted %+v, want error", name, spec)
			}
		})
	}
}

func TestNDJSONFrameParsersRejectEnvelopeStructuralViolations(t *testing.T) {
	badLines := map[string]string{
		"duplicate id":       `{"id":"1","id":"2","op":"serve.status"}`,
		"escaped dup id":     `{"id":"1","i\u0064":"2","op":"serve.status"}`,
		"duplicate op":       `{"id":"1","op":"serve.status","op":"hello"}`,
		"duplicate params":   `{"id":"1","op":"serve.status","params":{},"params":{}}`,
		"case-folded ID":     `{"ID":"1","op":"serve.status"}`,
		"case-folded OP":     `{"id":"1","OP":"serve.status"}`,
		"case-folded PARAMS": `{"id":"1","op":"serve.status","PARAMS":{}}`,
		"invalid utf8":       "{\"id\":\"1\",\"op\":\"serve.status\",\"params\":{\"a\":\"\xff\"}}",
		"lone surrogate":     `{"id":"1","op":"serve.status","params":{"a":"\ud800"}}`,
		"null frame":         `null`,
		"trailing data":      `{"id":"1","op":"serve.status"} {}`,
	}

	// 1. Server.Serve NDJSON parser.
	for name, line := range badLines {
		t.Run("serve/"+name, func(t *testing.T) {
			var out strings.Builder
			srv := New(&out, Options{HardRules: true})
			if err := srv.Serve(context.Background(), strings.NewReader(line+"\n")); err != nil {
				t.Fatalf("Serve error = %v", err)
			}
			var resp Response
			if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", out.String(), err)
			}
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("Serve(%s) = %+v, want E_BAD_REQUEST", name, resp)
			}
		})
	}

	// 2. SocketServer waiting-connection NDJSON parser.
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials on this platform")
	}
	h := startSocketServer(t, SocketConfig{Options: Options{HardRules: true}})
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	ctrlConn, err := dialer.DialContext(t.Context(), "unix", h.srv.Path())
	if err != nil {
		t.Fatalf("dial controller: %v", err)
	}
	defer func() { _ = ctrlConn.Close() }()
	// Establish controller session with hello.
	if _, err := ctrlConn.Write([]byte(`{"id":"h","op":"hello","params":{"protocol":1}}` + "\n")); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	ctrlReader := bufio.NewReader(ctrlConn)
	if _, err := ctrlReader.ReadString('\n'); err != nil {
		t.Fatalf("read hello response: %v", err)
	}

	// Second connection enters the waiting socket loop.
	waitConn, err := dialer.DialContext(t.Context(), "unix", h.srv.Path())
	if err != nil {
		t.Fatalf("dial waiter: %v", err)
	}
	defer func() { _ = waitConn.Close() }()
	waitReader := bufio.NewReader(waitConn)

	for name, line := range badLines {
		t.Run("socket_wait/"+name, func(t *testing.T) {
			if _, err := waitConn.Write([]byte(line + "\n")); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
			_ = waitConn.SetReadDeadline(time.Now().Add(2 * time.Second))
			respLine, err := waitReader.ReadString('\n')
			if err != nil {
				t.Fatalf("read response for %s: %v", name, err)
			}
			var resp Response
			if err := json.Unmarshal([]byte(strings.TrimSpace(respLine)), &resp); err != nil {
				t.Fatalf("unmarshal waiter response %q: %v", respLine, err)
			}
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("socket wait(%s) = %+v, want E_BAD_REQUEST", name, resp)
			}
		})
	}
}
