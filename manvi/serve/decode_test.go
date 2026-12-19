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
	h := startSocketServer(t, SocketConfig{Options: hostOpts()})
	// First client becomes controller so the second client enters the waiting loop in socket.go.
	ctrlConn, err := net.Dial("unix", h.srv.Path())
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

	waitConn, err := net.Dial("unix", h.srv.Path())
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
				var f benchFrame
				if err := decodeWireFrame(tc.line, &f); err != nil {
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
