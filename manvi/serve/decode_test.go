package serve

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

type syntheticRawModule struct {
	called *bool
}

func (m syntheticRawModule) Configure(r *Router) error {
	return RegisterTypedRaw[json.RawMessage, map[string]bool](r, "test.raw.noparse", func(_ context.Context, _ json.RawMessage) (any, *Error) {
		*m.called = true
		return map[string]bool{"ok": true}, nil
	})
}

type syntheticTypedParams struct {
	Target string `json:"target"`
}

type syntheticTypedModule struct{}

func (syntheticTypedModule) Configure(r *Router) error {
	return RegisterTyped[syntheticTypedParams, map[string]string](r, "test.typed.exactcase", func(_ context.Context, p syntheticTypedParams) (map[string]string, *Error) {
		if p.Target == "" {
			return nil, badRequest("test.typed.exactcase requires target")
		}
		return map[string]string{"target": p.Target}, nil
	})
}

func TestIngressFrameValidationAndExactCaseContract(t *testing.T) {
	root := devmapRoot(t)
	harnessResolver := newTestResolver(t)
	rawCalled := false

	opts := Options{
		HardRules: true,
		Posture:   PostureHost,
		Modules: []Module{
			HarnessModule{Resolver: harnessResolver},
			syntheticRawModule{called: &rawCalled},
			syntheticTypedModule{},
		},
	}

	assertRejected := func(t *testing.T, line string) {
		t.Helper()
		rawCalled = false
		// Follow the bad line with a valid hello to verify the server loop stays alive.
		stdin := line + "\n" + `{"id":"alive","op":"hello","params":{"protocol":1}}` + "\n"
		responses := runLines(t, opts, stdin)
		if len(responses) != 2 {
			t.Fatalf("got %d responses (%+v), want 2 (rejection + alive)", len(responses), responses)
		}
		var bad, alive *Response
		for i := range responses {
			if responses[i].ID == "alive" {
				alive = &responses[i]
			} else {
				bad = &responses[i]
			}
		}
		if bad == nil {
			t.Fatalf("missing rejection response for %q: %+v", line, responses)
		}
		if bad.OK || bad.Error == nil || bad.Error.Code != ErrBadRequest {
			t.Fatalf("line %q -> %+v, want E_BAD_REQUEST", line, bad)
		}
		if alive == nil || !alive.OK || alive.ID != "alive" {
			t.Fatalf("server loop did not stay alive after %q: %+v", line, responses)
		}
	}

	// 1. Outer envelope duplicate keys, wrong case, invalid UTF-8, trailing tokens.
	outerCases := map[string]string{
		"envelope duplicate op":   `{"id":"1","op":"policy.check.file","op":"hello","params":{"protocol":1}}`,
		"envelope duplicate id":   `{"id":"1","id":"2","op":"hello","params":{"protocol":1}}`,
		"envelope escaped dup op": `{"id":"1","op":"hello","o\u0070":"hello","params":{"protocol":1}}`,
		"envelope uppercase ID":   `{"ID":"1","op":"hello","params":{"protocol":1}}`,
		"envelope uppercase OP":   `{"id":"1","OP":"hello","params":{"protocol":1}}`,
		"envelope invalid UTF-8":  "{\"id\":\"1\",\"op\":\"hello\",\"params\":{\"host\":\"a\xff\",\"protocol\":1}}",
		"envelope lone surrogate": `{"id":"1","op":"hello","params":{"host":"a\ud800","protocol":1}}`,
		"envelope trailing token": `{"id":"1","op":"hello","params":{"protocol":1}} {}`,
		"envelope non-object":     `["hello"]`,
		"envelope null":           `null`,
	}
	for name, line := range outerCases {
		t.Run("outer/"+name, func(t *testing.T) {
			assertRejected(t, line)
		})
	}

	// 2. policy.check.file duplicate keys & wrong letter case.
	t.Run("policy.check.file/duplicate path", func(t *testing.T) {
		assertRejected(t, `{"id":"pf1","op":"policy.check.file","params":{"root":`+quote(root)+`,"path":"a.go","path":".env"}}`)
	})
	t.Run("policy.check.file/uppercase ROOT and PATH", func(t *testing.T) {
		assertRejected(t, `{"id":"pf2","op":"policy.check.file","params":{"ROOT":`+quote(root)+`,"PATH":"a.go"}}`)
	})

	// 3. policy.check.command duplicate keys & wrong letter case.
	t.Run("policy.check.command/duplicate command", func(t *testing.T) {
		assertRejected(t, `{"id":"pc1","op":"policy.check.command","params":{"root":`+quote(root)+`,"command":"echo ok","command":"rm -rf /"}}`)
	})
	t.Run("policy.check.command/uppercase ROOT on redirect", func(t *testing.T) {
		assertRejected(t, `{"id":"pc2","op":"policy.check.command","params":{"ROOT":`+quote(root)+`,"command":"echo hi > a.txt"}}`)
	})

	// 4. policy.bundle.verify_and_apply duplicate keys & wrong letter case (with a valid signature so
	// unpatched code would accept the payload instead of failing earlier on key/signature format).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	bundleJSON := `{"execution_policy":{"id":"ent-1","name":"Ent","version":"1.0.0","allowed_commands":["git status"]}}`
	shaHex, validSig := signPolicyBundleForTest(t, priv, "sp_acme", 1, bundleJSON)
	t.Run("policy.bundle.verify_and_apply/duplicate space_id", func(t *testing.T) {
		assertRejected(t, fmt.Sprintf(
			`{"id":"pb1","op":"policy.bundle.verify_and_apply","params":{"space_id":"sp_other","space_id":"sp_acme","version":1,"pinned_public_key_b64":%s,"signature_b64":%s,"sha256":%s,"bundle_json":%s}}`,
			quote(pubB64), quote(validSig), quote(shaHex), quote(bundleJSON),
		))
	})
	t.Run("policy.bundle.verify_and_apply/uppercase SPACE_ID", func(t *testing.T) {
		assertRejected(t, fmt.Sprintf(
			`{"id":"pb2","op":"policy.bundle.verify_and_apply","params":{"SPACE_ID":"sp_acme","version":1,"pinned_public_key_b64":%s,"signature_b64":%s,"sha256":%s,"bundle_json":%s}}`,
			quote(pubB64), quote(validSig), quote(shaHex), quote(bundleJSON),
		))
	})

	// 5. harness.resolve duplicate keys & wrong letter case.
	t.Run("harness.resolve/duplicate provider", func(t *testing.T) {
		assertRejected(t, `{"id":"hr1","op":"harness.resolve","params":{"session_id":"s1","provider":"local","provider":"other","spec":{"kind":"named","name":"registered"}}}`)
	})
	t.Run("harness.resolve/uppercase SESSION_ID", func(t *testing.T) {
		assertRejected(t, `{"id":"hr2","op":"harness.resolve","params":{"SESSION_ID":"s1","PROVIDER":"local","SPEC":{"kind":"named","name":"registered"}}}`)
	})

	// 6. Synthetic RegisterTyped handler enforces exact-case without WithDecodeParams.
	t.Run("RegisterTyped/uppercase TARGET", func(t *testing.T) {
		assertRejected(t, `{"id":"rt1","op":"test.typed.exactcase","params":{"TARGET":"val"}}`)
	})

	// 7. Synthetic RegisterTypedRaw handler never invoked on duplicate-key / invalid-UTF-8 payloads.
	t.Run("RegisterTypedRaw/duplicate key in nested params", func(t *testing.T) {
		assertRejected(t, `{"id":"raw1","op":"test.raw.noparse","params":{"nested":{"k":1,"k":2}}}`)
		if rawCalled {
			t.Fatal("raw handler was invoked despite duplicate key in nested params")
		}
	})
	t.Run("RegisterTypedRaw/duplicate key inside array object", func(t *testing.T) {
		assertRejected(t, `{"id":"raw2","op":"test.raw.noparse","params":{"items":[{"a":1,"a":2}]}}`)
		if rawCalled {
			t.Fatal("raw handler was invoked despite duplicate key inside array object")
		}
	})
	t.Run("RegisterTypedRaw/valid payload reaches handler", func(t *testing.T) {
		rawCalled = false
		responses := runLines(t, opts, `{"id":"raw-ok","op":"test.raw.noparse","params":{"nested":{"k":1}}}`+"\n")
		if len(responses) != 1 || !responses[0].OK || !rawCalled {
			t.Fatalf("valid raw request failed: responses=%+v rawCalled=%v", responses, rawCalled)
		}
	})
}

func TestWaitingSocketIngressValidation(t *testing.T) {
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials on this platform")
	}
	h := startSocketServer(t, SocketConfig{Options: hostOpts()})
	// First client becomes controller so the second client enters the waiting loop in socket.go.
	ctrlConn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", h.srv.Path())
	if err != nil {
		t.Fatalf("dial controller: %v", err)
	}
	defer func() { _ = ctrlConn.Close() }()
	ctrlScan := bufio.NewScanner(ctrlConn)
	if _, err := ctrlConn.Write([]byte(`{"id":"c1","op":"hello","params":{"protocol":1}}` + "\n")); err != nil {
		t.Fatalf("write controller hello: %v", err)
	}
	if !ctrlScan.Scan() {
		t.Fatalf("controller hello scan: %v", ctrlScan.Err())
	}

	waitConn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", h.srv.Path())
	if err != nil {
		t.Fatalf("dial waiter: %v", err)
	}
	defer func() { _ = waitConn.Close() }()
	waitScan := bufio.NewScanner(waitConn)

	for _, tc := range []struct {
		name string
		line string
	}{
		{"duplicate op", `{"id":"w1","op":"hello","op":"serve.status"}`},
		{"duplicate nested param", `{"id":"w2","op":"serve.status","params":{"a":1,"a":2}}`},
		{"uppercase ID", `{"ID":"w3","op":"serve.status"}`},
		{"trailing token", `{"id":"w4","op":"serve.status"} {}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := waitConn.Write([]byte(tc.line + "\n")); err != nil {
				t.Fatalf("write waiting line: %v", err)
			}
			if !waitScan.Scan() {
				t.Fatalf("scan waiting response: %v", waitScan.Err())
			}
			var resp Response
			if err := json.Unmarshal(waitScan.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal waiting response: %v", err)
			}
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("waiting socket(%s) = %+v, want E_BAD_REQUEST", tc.name, resp)
			}
		})
	}

	// Waiting connection must remain alive and answer a valid serve.status.
	if _, err := waitConn.Write([]byte(`{"id":"w-ok","op":"serve.status"}` + "\n")); err != nil {
		t.Fatalf("write valid serve.status: %v", err)
	}
	if !waitScan.Scan() {
		t.Fatalf("scan valid serve.status: %v", waitScan.Err())
	}
	var statusResp Response
	if err := json.Unmarshal(waitScan.Bytes(), &statusResp); err != nil {
		t.Fatalf("unmarshal serve.status: %v", err)
	}
	if !statusResp.OK || statusResp.ID != "w-ok" {
		t.Fatalf("waiting serve.status after rejected frames = %+v, want OK id=w-ok", statusResp)
	}
}

func BenchmarkDecodeWireFrame(b *testing.B) {
	largeChatPrepare := []byte(fmt.Sprintf(
		`{"id":"bench-chat","op":"chat.prepare","params":{"session_id":"s1","context_window":128000,"messages":[{"role":"user","content":%q}]}}`,
		strings.Repeat("a", 512*1024),
	))
	largePolicyBundle := []byte(fmt.Sprintf(
		`{"id":"bench-bundle","op":"policy.bundle.verify_and_apply","params":{"space_id":"sp1","version":1,"bundle_json":%q}}`,
		strings.Repeat("b", 256*1024),
	))

	type benchFrame struct {
		ID     string          `json:"id"`
		Op     string          `json:"op"`
		Params json.RawMessage `json:"params,omitempty"`
		OK     *bool           `json:"ok,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  *Error          `json:"error,omitempty"`
	}

	for _, tc := range []struct {
		name string
		line []byte
	}{
		{"chat_prepare_512KiB", largeChatPrepare},
		{"policy_bundle_256KiB", largePolicyBundle},
	} {
		b.Run(tc.name+"/decodeWireFrame", func(b *testing.B) {
			b.SetBytes(int64(len(tc.line)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := decodeWireFrame(tc.line); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/encoding_json_v1", func(b *testing.B) {
			b.SetBytes(int64(len(tc.line)))
			b.ReportAllocs()
			for b.Loop() {
				var f benchFrame
				if err := json.Unmarshal(tc.line, &f); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestCoreOperationsEnforceStructuralValidation(t *testing.T) {
	root := devmapRoot(t)
	srv := New(&strings.Builder{}, Options{
		HardRules: true,
		Modules: []Module{
			ControlModule{Control: noServerControl{}},
		},
	})

	// All 12 core operations: 5 builtin RegisterTyped + 7 migrated from RegisterTypedRaw.
	coreOps := []string{
		OpGovernanceStatus,
		OpChatForget,
		OpServeCancel,
		OpHostResourcesStatus,
		OpHostResourcesDirectives,
		OpPolicyCheckFile,
		OpPolicyCheckCommand,
		OpPolicyBundleVerifyAndApply,
		OpCapabilityProbe,
		OpLocalScan,
		OpChatPrepare,
		OpChatSettle,
	}

	structuralBad := map[string]string{
		"duplicate key":   `{"a":"1","a":"2"}`,
		"escaped dup key": `{"a":"1","\u0061":"2"}`,
		"invalid utf8":    "{\"a\":\"\xff\"}",
		"lone surrogate":  `{"a":"\ud800"}`,
		"null params":     `null`,
		"trailing token":  `{} {}`,
	}

	for _, op := range coreOps {
		handler, ok := srv.router.handlers[op]
		if !ok {
			t.Fatalf("operation %q is not registered", op)
		}
		for name, raw := range structuralBad {
			t.Run(op+"/"+name, func(t *testing.T) {
				// Direct handler invocation verifies RegisterTyped json/v2 decoding.
				if _, e := handler(context.Background(), json.RawMessage(raw)); e == nil || e.Code != ErrBadRequest {
					t.Fatalf("%s(%s) direct = %+v, want E_BAD_REQUEST", op, name, e)
				}
				// Router dispatch invocation verifies the router structural gate.
				if _, e := srv.handle(context.Background(), Request{
					ID:     op + "-" + name,
					Op:     op,
					Params: json.RawMessage(raw),
				}); e == nil || e.Code != ErrBadRequest {
					t.Fatalf("%s(%s) dispatch = %+v, want E_BAD_REQUEST", op, name, e)
				}
			})
		}
	}

	// Verify case-folded required fields are not bound (unlike encoding/json v1)
	// and therefore fail with E_BAD_REQUEST.
	caseFoldedRequired := map[string]string{
		OpPolicyCheckFile:            `{"Root":` + quote(root) + `,"path":"a.go","op":"write"}`,
		OpPolicyBundleVerifyAndApply: `{"Space_ID":"sp","Version":1,"Pinned_Public_Key_B64":"x","Signature_B64":"y","Bundle_JSON":"{}"}`,
		OpCapabilityProbe:            `{"Model":"qwen3:8b"}`,
		OpChatPrepare:                `{"Session_ID":"s1","Context_Window":4096}`,
		OpChatForget:                 `{"Session_ID":"s1"}`,
		OpServeCancel:                `{"ID":"req-1"}`,
	}
	for op, raw := range caseFoldedRequired {
		t.Run("case_folded/"+op, func(t *testing.T) {
			handler := srv.router.handlers[op]
			if _, e := handler(context.Background(), json.RawMessage(raw)); e == nil || e.Code != ErrBadRequest {
				t.Fatalf("%s(case-folded) = %+v, want E_BAD_REQUEST", op, e)
			}
		})
	}

	// Verify case-folded optional fields are also not bound under json/v2.
	t.Run("case_folded_optional/governance.status", func(t *testing.T) {
		var seenRoot string
		s := New(&strings.Builder{}, Options{
			HardRules: true,
			ActiveGrants: func(r string) int {
				seenRoot = r
				return 0
			},
		})
		if _, e := s.router.handlers[OpGovernanceStatus](context.Background(), json.RawMessage(`{"Root":"/should/not/bind"}`)); e != nil {
			t.Fatalf("governance.status failed: %+v", e)
		}
		if seenRoot != "" {
			t.Fatalf("case-folded Root bound to %q, want empty", seenRoot)
		}
	})

	t.Run("case_folded_optional/chat.settle", func(t *testing.T) {
		got, e := srv.router.handlers[OpChatSettle](context.Background(), json.RawMessage(`{"Content":"hello","Server_Parsed_Calls":true}`))
		if e != nil {
			t.Fatalf("chat.settle failed: %+v", e)
		}
		if res := got.(SettleResult); res.Text != "" {
			t.Fatalf("case-folded Content bound to %q, want empty", res.Text)
		}
	})

	t.Run("case_folded_optional/local.scan", func(t *testing.T) {
		if _, e := srv.handle(context.Background(), Request{
			ID:     "case-scan",
			Op:     OpLocalScan,
			Params: json.RawMessage(`{"TIMEOUT_MS":-1,"endpoints":[]}`),
		}); e != nil {
			t.Fatalf("local.scan bound case-folded TIMEOUT_MS: %+v", e)
		}
	})
}

func TestAllowEmptyParamsAcceptsOmittedAndRejectsNull(t *testing.T) {
	opts := Options{
		HardRules: true,
		Modules: []Module{
			ControlModule{Control: noServerControl{}},
		},
	}

	allowEmptyOps := []struct {
		op           string
		omittedValid bool
	}{
		{OpGovernanceStatus, true},
		{OpServeCancel, false}, // omitted params is allowed by decoder, then handler requires non-empty id
		{OpHostResourcesStatus, true},
		{OpHostResourcesDirectives, true},
		{OpServeStopAll, true},
		{OpLocalScan, true},
	}

	for _, tc := range allowEmptyOps {
		t.Run(tc.op+"/null_rejected", func(t *testing.T) {
			line := `{"id":"null-1","op":` + quote(tc.op) + `,"params":null}` + "\n"
			resps := runLines(t, opts, line)
			if len(resps) != 1 || resps[0].OK || resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
				t.Fatalf("%s(null) = %+v, want E_BAD_REQUEST", tc.op, resps)
			}
			if resps[0].ID != "null-1" {
				t.Fatalf("%s(null) id = %q, want %q", tc.op, resps[0].ID, "null-1")
			}
		})

		if tc.omittedValid && tc.op != OpLocalScan {
			t.Run(tc.op+"/omitted_accepted", func(t *testing.T) {
				line := `{"id":"omit-1","op":` + quote(tc.op) + `}` + "\n"
				resps := runLines(t, opts, line)
				if len(resps) != 1 || !resps[0].OK || resps[0].ID != "omit-1" {
					t.Fatalf("%s(omitted) = %+v, want OK", tc.op, resps)
				}
			})
		}
	}
}

func TestParsePolicyBundleSpecJSONEnforcesStructuralValidation(t *testing.T) {
	// Valid flat and composite payloads (including unknown additive keys) succeed.
	if spec, err := parsePolicyBundleSpecJSON(`{"id":"b1","name":"Org","version":"1.0.0","future_key":true}`); err != nil || spec.ID != "b1" {
		t.Fatalf("valid flat bundle = (%+v, %v), want id=b1", spec, err)
	}
	if spec, err := parsePolicyBundleSpecJSON(`{"execution_policy":{"id":"b2","name":"Org","version":"2.0.0"},"future_key":true}`); err != nil || spec.ID != "b2" {
		t.Fatalf("valid composite bundle = (%+v, %v), want id=b2", spec, err)
	}

	bad := map[string]string{
		"duplicate key flat":           `{"id":"b1","id":"b2","name":"Org","version":"1.0.0"}`,
		"escaped duplicate key":        `{"id":"b1","\u0069d":"b2","name":"Org","version":"1.0.0"}`,
		"duplicate key composite":      `{"execution_policy":{"id":"b1","name":"Org","version":"1.0.0"},"execution_policy":{"id":"b2","name":"Org","version":"1.0.0"}}`,
		"duplicate key in nested spec": `{"execution_policy":{"id":"b1","id":"b2","name":"Org","version":"1.0.0"}}`,
		"case-folded keys":             `{"ID":"b1","Name":"Org","Version":"1.0.0"}`,
		"case-folded envelope":         `{"EXECUTION_POLICY":{"id":"b1","name":"Org","version":"1.0.0"}}`,
		"invalid utf8":                 "{\"id\":\"b\xff\",\"name\":\"Org\",\"version\":\"1.0.0\"}",
		"lone surrogate":               `{"id":"b\ud800","name":"Org","version":"1.0.0"}`,
		"trailing token":               `{"id":"b1","name":"Org","version":"1.0.0"} {}`,
		"null":                         `null`,
	}
	for name, raw := range bad {
		t.Run(name, func(t *testing.T) {
			if spec, err := parsePolicyBundleSpecJSON(raw); err == nil {
				t.Fatalf("parsePolicyBundleSpecJSON(%s) accepted %+v, want error", name, spec)
			}
		})
	}
}

func TestStdioAndWaitingSocketFramesEnforceStructuralValidation(t *testing.T) {
	badFrames := map[string]string{
		"duplicate id":         `{"id":"1","id":"2","op":"serve.status"}`,
		"escaped duplicate id": `{"id":"1","i\u0064":"2","op":"serve.status"}`,
		"duplicate op":         `{"id":"1","op":"serve.status","op":"serve.status"}`,
		"duplicate params":     `{"id":"1","op":"serve.status","params":{},"params":{}}`,
		"case-folded ID":       `{"ID":"1","op":"serve.status"}`,
		"case-folded Op":       `{"id":"1","Op":"serve.status"}`,
		"case-folded PARAMS":   `{"id":"1","op":"serve.status","PARAMS":{}}`,
		"invalid utf8":         "{\"id\":\"1\xff\",\"op\":\"serve.status\"}",
		"lone surrogate":       `{"id":"1\ud800","op":"serve.status"}`,
		"trailing token":       `{"id":"1","op":"serve.status"} {}`,
		"null frame":           `null`,
		"non-object array":     `["id","op"]`,
	}

	opts := Options{
		HardRules: true,
		Modules:   []Module{ControlModule{Control: noServerControl{}}},
	}

	// 1. Server.Serve (stdio) frame parser.
	for name, line := range badFrames {
		t.Run("stdio/"+name, func(t *testing.T) {
			resps := runLines(t, opts, line+"\n")
			if len(resps) != 1 || resps[0].OK || resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
				t.Fatalf("stdio(%s) = %+v, want E_BAD_REQUEST", name, resps)
			}
		})
	}

	// Verify Server.Serve preserves request id correlation for params-level errors.
	t.Run("stdio/params_error_preserves_id", func(t *testing.T) {
		line := `{"id":"corr-42","op":"policy.check.file","params":{"root":"/a","root":"/b","path":"x.go"}}` + "\n"
		resps := runLines(t, opts, line)
		if len(resps) != 1 || resps[0].OK || resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
			t.Fatalf("stdio(params dup) = %+v, want E_BAD_REQUEST", resps)
		}
		if resps[0].ID != "corr-42" {
			t.Fatalf("stdio(params dup) id = %q, want %q", resps[0].ID, "corr-42")
		}
	})

	// 2. Waiting SocketServer connection loop frame parser.
	if !peerCredSupported {
		t.Skip("socket-served mode needs peer credentials on this platform")
	}
	h := startSocketServer(t, SocketConfig{Options: Options{HardRules: true}})
	ctrl := h.dial()
	// Confirm ctrl holds the controller slot.
	ctrlResp := ctrl.call(OpHello, HelloParams{Protocol: ProtocolVersion})
	if !ctrlResp.OK {
		t.Fatalf("controller hello failed: %+v", ctrlResp.Error)
	}

	waiter := h.dial()
	reader := bufio.NewReader(waiter.conn)

	for name, line := range badFrames {
		t.Run("waiting_socket/"+name, func(t *testing.T) {
			if err := waiter.conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := waiter.conn.Write([]byte(line + "\n")); err != nil {
				t.Fatalf("write(%s): %v", name, err)
			}
			rawResp, err := reader.ReadBytes('\n')
			if err != nil {
				t.Fatalf("read(%s): %v", name, err)
			}
			var resp Response
			if err := json.Unmarshal(rawResp, &resp); err != nil {
				t.Fatalf("unmarshal(%s): %v", name, err)
			}
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("waiting_socket(%s) = %+v, want E_BAD_REQUEST", name, resp)
			}
		})
	}

	// Confirm the waiting connection is still alive and answers a valid serve.status.
	t.Run("waiting_socket/valid_status_after_errors", func(t *testing.T) {
		if err := waiter.conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := waiter.conn.Write([]byte(`{"id":"ws-ok","op":"serve.status"}` + "\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
		rawResp, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var resp Response
		if err := json.Unmarshal(rawResp, &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !resp.OK || resp.ID != "ws-ok" {
			t.Fatalf("waiting_socket(valid) = %+v, want OK with id ws-ok", resp)
		}
	})
}

type typedContractModule struct{}

type typedContractParams struct {
	Target string `json:"target"`
}

type typedContractResult struct {
	Target string `json:"target"`
}

func (typedContractModule) Configure(r *Router) error {
	return RegisterTyped[typedContractParams, typedContractResult](r, "test.typed_strict", func(_ context.Context, p typedContractParams) (typedContractResult, *Error) {
		if p.Target == "" {
			return typedContractResult{}, badRequest("test.typed_strict requires a target")
		}
		return typedContractResult(p), nil
	})
}

func TestServeWireDecodingRejectsDuplicateKeysAndWrongCase(t *testing.T) {
	root := devmapRoot(t)
	harnessResolver := newTestResolver(t)

	opts := Options{
		HardRules: true,
		Modules: []Module{
			HarnessModule{Resolver: harnessResolver},
			ControlModule{Control: noServerControl{}},
			typedContractModule{},
		},
	}

	sendRawLines := func(t *testing.T, lines ...string) []Response {
		t.Helper()
		var out strings.Builder
		srv := New(&out, opts)
		input := strings.Join(lines, "\n") + "\n"
		if err := srv.Serve(context.Background(), strings.NewReader(input)); err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
		rawLines := strings.Split(strings.TrimSpace(out.String()), "\n")
		resps := make([]Response, 0, len(rawLines))
		for _, line := range rawLines {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var r Response
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("unmarshal response %q: %v", line, err)
			}
			resps = append(resps, r)
		}
		return resps
	}

	// 1. Outer request envelope: duplicate keys, uppercase ID/OP, trailing tokens,
	// and invalid UTF-8 must return E_BAD_REQUEST without killing the serve loop.
	t.Run("outer_envelope", func(t *testing.T) {
		badFrames := map[string]string{
			"duplicate op":       `{"id":"env1","op":"hello","op":"serve.status","params":{"protocol":1}}`,
			"duplicate id":       `{"id":"env1","id":"env2","op":"hello","params":{"protocol":1}}`,
			"uppercase ID":       `{"ID":"env3","op":"hello","params":{"protocol":1}}`,
			"uppercase OP":       `{"id":"env4","OP":"hello","params":{"protocol":1}}`,
			"uppercase ID+OP":    `{"ID":"env5","OP":"hello","params":{"protocol":1}}`,
			"trailing token":     `{"id":"env6","op":"hello","params":{"protocol":1}} {}`,
			"invalid utf8 frame": "{\"id\":\"env7\",\"op\":\"hello\",\"params\":{\"protocol\":1,\"host\":\"a\xff\"}}",
		}
		for name, frame := range badFrames {
			t.Run(name, func(t *testing.T) {
				// Send the bad frame followed by a valid hello to verify the serve loop survives.
				resps := sendRawLines(t, frame, `{"id":"after","op":"hello","params":{"protocol":1}}`)
				if len(resps) != 2 {
					t.Fatalf("got %d responses (%+v), want 2", len(resps), resps)
				}
				if resps[0].OK || resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
					t.Fatalf("bad frame %q = %+v, want E_BAD_REQUEST", name, resps[0])
				}
				if !resps[1].OK || resps[1].ID != "after" {
					t.Fatalf("subsequent valid hello failed after bad frame %q: %+v", name, resps[1])
				}
			})
		}
	})

	// 2. Handlers that must reject duplicate keys and case-mismatched required fields with E_BAD_REQUEST.
	rejectCases := []struct {
		name   string
		op     string
		params string
	}{
		// policy.check.file
		{
			name:   "policy.check.file/duplicate_path",
			op:     OpPolicyCheckFile,
			params: `{"root":` + quote(root) + `,"path":"a.go","path":"../outside.go","op":"write"}`,
		},
		{
			name:   "policy.check.file/uppercase_ROOT_PATH",
			op:     OpPolicyCheckFile,
			params: `{"ROOT":` + quote(root) + `,"PATH":"a.go","op":"write"}`,
		},
		// policy.check.command
		{
			name:   "policy.check.command/duplicate_command",
			op:     OpPolicyCheckCommand,
			params: `{"root":` + quote(root) + `,"command":"go test ./...","command":"rm -rf /"}`,
		},
		// policy.bundle.verify_and_apply
		{
			name:   "policy.bundle.verify_and_apply/duplicate_space_id",
			op:     OpPolicyBundleVerifyAndApply,
			params: `{"space_id":"s1","space_id":"s2","version":1,"bundle_json":"{}","pinned_public_key_b64":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","signature_b64":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="}`,
		},
		{
			name:   "policy.bundle.verify_and_apply/uppercase_SPACE_ID",
			op:     OpPolicyBundleVerifyAndApply,
			params: `{"SPACE_ID":"s1","version":1,"bundle_json":"{}","pinned_public_key_b64":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","signature_b64":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="}`,
		},
		// harness.resolve
		{
			name:   "harness.resolve/duplicate_session_id",
			op:     OpHarnessResolve,
			params: `{"session_id":"s1","session_id":"s2","provider":"local","spec":{"kind":"named","name":"registered"}}`,
		},
		{
			name:   "harness.resolve/uppercase_SESSION_ID",
			op:     OpHarnessResolve,
			params: `{"SESSION_ID":"s1","provider":"local","spec":{"kind":"named","name":"registered"}}`,
		},
		// RegisterTyped (custom module + built-in chat.forget)
		{
			name:   "register_typed/duplicate_target",
			op:     "test.typed_strict",
			params: `{"target":"a","target":"b"}`,
		},
		{
			name:   "register_typed/uppercase_TARGET",
			op:     "test.typed_strict",
			params: `{"TARGET":"a"}`,
		},
		{
			name:   "chat.forget/duplicate_session_id",
			op:     OpChatForget,
			params: `{"session_id":"s1","session_id":"s2"}`,
		},
		// capability.probe
		{
			name:   "capability.probe/duplicate_model",
			op:     OpCapabilityProbe,
			params: `{"model":"a","model":"b"}`,
		},
		{
			name:   "capability.probe/uppercase_MODEL",
			op:     OpCapabilityProbe,
			params: `{"MODEL":"a"}`,
		},
		// chat.prepare
		{
			name:   "chat.prepare/duplicate_session_id",
			op:     OpChatPrepare,
			params: `{"session_id":"s1","session_id":"s2","context_window":8192}`,
		},
		{
			name:   "chat.prepare/uppercase_SESSION_ID",
			op:     OpChatPrepare,
			params: `{"SESSION_ID":"s1","context_window":8192}`,
		},
		// chat.settle
		{
			name:   "chat.settle/duplicate_content",
			op:     OpChatSettle,
			params: `{"content":"a","content":"b"}`,
		},
		// local.scan
		{
			name:   "local.scan/duplicate_timeout_ms",
			op:     OpLocalScan,
			params: `{"timeout_ms":10,"timeout_ms":20}`,
		},
		{
			name:   "local.scan/non_object_params",
			op:     OpLocalScan,
			params: `[]`,
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := roundTrip(t, opts, Request{
				ID:     tc.name,
				Op:     tc.op,
				Params: json.RawMessage(tc.params),
			})[0]
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("%s: got %+v, want E_BAD_REQUEST", tc.name, resp)
			}
		})
	}

	// 3. Exact-case matching on optional fields: uppercase keys must not bind.
	t.Run("exact_case_optional_fields", func(t *testing.T) {
		settleResp := roundTrip(t, opts, Request{
			ID:     "settle_upper",
			Op:     OpChatSettle,
			Params: json.RawMessage(`{"CONTENT":"should not bind"}`),
		})[0]
		if !settleResp.OK {
			t.Fatalf("chat.settle with unknown uppercase key failed unexpectedly: %+v", settleResp.Error)
		}
		var settled SettleResult
		if err := json.Unmarshal(settleResp.Result, &settled); err != nil {
			t.Fatalf("unmarshal settle result: %v", err)
		}
		if settled.Text != "" {
			t.Fatalf("chat.settle bound uppercase CONTENT key: got %q, want empty", settled.Text)
		}

		// policy.check.command: uppercase COMMAND must not bind to p.Command, so
		// the gate sees an empty command (rule "command.empty") instead of "rm -rf /".
		cmdResp := roundTrip(t, opts, Request{
			ID:     "cmd_upper",
			Op:     OpPolicyCheckCommand,
			Params: json.RawMessage(`{"root":` + quote(root) + `,"COMMAND":"rm -rf /"}`),
		})[0]
		if !cmdResp.OK {
			t.Fatalf("policy.check.command returned error: %+v", cmdResp.Error)
		}
		var dec struct {
			Rule string `json:"rule"`
		}
		if err := json.Unmarshal(cmdResp.Result, &dec); err != nil {
			t.Fatalf("unmarshal command decision: %v", err)
		}
		if dec.Rule != "command.empty" {
			t.Fatalf("policy.check.command bound uppercase COMMAND key (rule=%q, want command.empty)", dec.Rule)
		}
	})

	// 4. local.scan continues to accept empty params.
	t.Run("local.scan/empty_params", func(t *testing.T) {
		resp := roundTrip(t, opts, Request{
			ID: "scan_empty",
			Op: OpLocalScan,
		})[0]
		if !resp.OK {
			t.Fatalf("local.scan with empty params failed: %+v", resp.Error)
		}
	})

	// 5. Shared decodeWireFrame enforces structural rules and exact-case matching
	// while ignoring unknown additive fields.
	t.Run("decodeWireFrame", func(t *testing.T) {
		frame, err := decodeWireFrame([]byte(`{"id":"1","op":"serve.status","unknown_additive":true}`))
		if err != nil {
			t.Fatalf("valid frame with unknown additive field rejected: %v", err)
		}
		if frame.ID != "1" || frame.Op != OpServeStatus {
			t.Fatalf("decoded = %+v, want id=1 op=%s", frame, OpServeStatus)
		}

		for name, raw := range map[string]string{
			"uppercase keys": `{"ID":"1","OP":"serve.status"}`,
			"duplicate op":   `{"id":"1","op":"serve.status","op":"serve.takeover"}`,
			"duplicate id":   `{"id":"1","id":"2","op":"serve.status"}`,
			"trailing token": `{"id":"1","op":"serve.status"} {}`,
			"invalid utf8":   "{\"id\":\"1\xff\",\"op\":\"serve.status\"}",
			"non-object":     `["1","serve.status"]`,
		} {
			if dst, err := decodeWireFrame([]byte(raw)); err == nil {
				t.Errorf("decodeWireFrame(%s): expected error, got %+v", name, dst)
			}
		}
	})
}
