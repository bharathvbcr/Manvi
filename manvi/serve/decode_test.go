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
		return typedContractResult{Target: p.Target}, nil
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

	// 4. local.scan continues to accept empty params via decodeOptionalWireParams.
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
		var frame wireFrame
		if err := decodeWireFrame([]byte(`{"id":"1","op":"serve.status","unknown_additive":true}`), &frame); err != nil {
			t.Fatalf("valid frame with unknown additive field rejected: %v", err)
		}
		if frame.ID != "1" || frame.Op != OpServeStatus {
			t.Fatalf("decoded = %+v, want id=1 op=%s", frame, OpServeStatus)
		}

		// Uppercase keys must not bind.
		var upper wireFrame
		if err := decodeWireFrame([]byte(`{"ID":"1","OP":"serve.status"}`), &upper); err != nil {
			t.Fatalf("unexpected error decoding unknown uppercase keys: %v", err)
		}
		if upper.ID != "" || upper.Op != "" {
			t.Fatalf("decodeWireFrame bound uppercase keys: %+v", upper)
		}

		for name, raw := range map[string]string{
			"duplicate op":   `{"id":"1","op":"serve.status","op":"serve.takeover"}`,
			"duplicate id":   `{"id":"1","id":"2","op":"serve.status"}`,
			"trailing token": `{"id":"1","op":"serve.status"} {}`,
			"invalid utf8":   "{\"id\":\"1\xff\",\"op\":\"serve.status\"}",
			"non-object":     `["1","serve.status"]`,
		} {
			var dst wireFrame
			if err := decodeWireFrame([]byte(raw), &dst); err == nil {
				t.Errorf("decodeWireFrame(%s): expected error, got %+v", name, dst)
			}
		}
	})
}
