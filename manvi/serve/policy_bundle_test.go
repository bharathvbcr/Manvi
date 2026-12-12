package serve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func signPolicyBundleForTest(
	t *testing.T,
	priv ed25519.PrivateKey,
	spaceID string,
	version int64,
	payload string,
) (shaHex string, sigB64 string) {
	t.Helper()
	sum := sha256.Sum256([]byte(payload))
	shaHex = hex.EncodeToString(sum[:])
	msg := fmt.Sprintf("%s%s\x00%d\x00%s", policyBundleSigningPrefix, spaceID, version, shaHex)
	sig := ed25519.Sign(priv, []byte(msg))
	return shaHex, base64.StdEncoding.EncodeToString(sig)
}

func TestPolicyBundleVerifyAndApply_EnforcesRulesAndRejectsInvalidSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate wrong ed25519 key: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	root := t.TempDir()
	bundleJSON := `{
		"execution_policy": {
			"id": "ent-hardened",
			"name": "Enterprise Hardened",
			"version": "1.2.0",
			"allowed_commands": ["git status", "cargo test*"],
			"forbidden_changes": ["infra/prod/**", "secrets/*.yaml"]
		},
		"relay_policy": {
			"org_id": "org_acme",
			"tier": "enterprise",
			"remote_approval": "step_up"
		}
	}`

	shaHex, validSig := signPolicyBundleForTest(t, priv, "sp_acme", 3, bundleJSON)
	_, wrongSig := signPolicyBundleForTest(t, wrongPriv, "sp_acme", 3, bundleJSON)

	var outBuf bytes.Buffer
	srv := New(&outBuf, Options{HardRules: true, Posture: PostureHost})

	marshalParams := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		return b
	}

	var in bytes.Buffer
	writeReq := func(id, op string, params any) {
		b, err := json.Marshal(Request{ID: id, Op: op, Params: marshalParams(params)})
		if err != nil {
			t.Fatalf("marshal req: %v", err)
		}
		in.Write(b)
		in.WriteByte('\n')
	}

	// 0. Handshake first.
	writeReq("0", OpHello, HelloParams{Protocol: ProtocolVersion})

	// 1. Invalid Ed25519 signature MUST fail closed.
	writeReq("1", OpPolicyBundleVerifyAndApply, PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            3,
		SignerDeviceID:     "dev_admin",
		PinnedPublicKeyB64: pubB64,
		SignatureB64:       wrongSig,
		SHA256:             shaHex,
		BundleJSON:         bundleJSON,
	})

	// 2. Valid Ed25519 signature MUST succeed and activate rules in memory.
	writeReq("2", OpPolicyBundleVerifyAndApply, PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            3,
		SignerDeviceID:     "dev_admin",
		PinnedPublicKeyB64: pubB64,
		SignatureB64:       validSig,
		SHA256:             shaHex,
		BundleJSON:         bundleJSON,
	})

	// 3. Subsequent file check matching bundle forbidden_changes MUST be denied.
	writeReq("3", OpPolicyCheckFile, FileCheckParams{
		Root: root,
		Path: "infra/prod/main.tf",
		Op:   "modify",
	})

	// 4. Subsequent file check outside forbidden_changes MUST still be allowed.
	writeReq("4", OpPolicyCheckFile, FileCheckParams{
		Root: root,
		Path: "src/app.ts",
		Op:   "modify",
	})

	// 5. Subsequent command check in allowed_commands MUST be allowed.
	writeReq("5", OpPolicyCheckCommand, CommandCheckParams{
		Command: "git status",
		Root:    root,
	})

	// 6. Subsequent command check NOT in allowed_commands MUST be denied even with enforce_allowlist=false.
	writeReq("6", OpPolicyCheckCommand, CommandCheckParams{
		Command:          "curl https://example.com",
		Root:             root,
		EnforceAllowlist: false,
	})

	// 7. Subsequent invalid signature MUST fail closed and NOT clear the active bundle.
	writeReq("7", OpPolicyBundleVerifyAndApply, PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            4,
		SignerDeviceID:     "dev_admin",
		PinnedPublicKeyB64: pubB64,
		SignatureB64:       wrongSig,
		BundleJSON:         `{"id":"tampered","name":"Tampered","version":"9.9.9"}`,
	})

	// 8. Previous active bundle MUST still enforce forbidden_changes after failed apply.
	writeReq("8", OpPolicyCheckFile, FileCheckParams{
		Root: root,
		Path: "infra/prod/main.tf",
		Op:   "modify",
	})

	if err := srv.Serve(context.Background(), &in); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 9 {
		t.Fatalf("expected 9 responses, got %d:\n%s", len(lines), outBuf.String())
	}

	decode := func(line string) Response {
		var r Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		return r
	}

	if r0 := decode(lines[0]); !r0.OK || r0.ID != "0" {
		t.Fatalf("hello failed: %+v", r0)
	}
	lines = lines[1:]

	// 1. Invalid signature rejected
	r1 := decode(lines[0])
	if r1.OK || r1.Error == nil || r1.Error.Code != ErrSignatureInvalid {
		t.Fatalf("req 1 expected E_SIGNATURE_INVALID, got %+v", r1)
	}

	// 2. Valid signature accepted
	r2 := decode(lines[1])
	if !r2.OK {
		t.Fatalf("req 2 expected ok, got err=%+v", r2.Error)
	}
	var applied PolicyBundleApplyResult
	if err := json.Unmarshal(r2.Result, &applied); err != nil {
		t.Fatalf("unmarshal apply result: %v", err)
	}
	if !applied.Applied || applied.BundleID != "ent-hardened" || applied.Version != 3 {
		t.Fatalf("unexpected apply result: %+v", applied)
	}

	// 3. Forbidden file denied
	r3 := decode(lines[2])
	var d3 policy.Decision
	if err := json.Unmarshal(r3.Result, &d3); err != nil {
		t.Fatalf("unmarshal d3: %v", err)
	}
	if d3.Action != policy.Deny {
		t.Fatalf("expected forbidden path infra/prod/main.tf to be denied, got %+v", d3)
	}

	// 4. Non-forbidden file allowed
	r4 := decode(lines[3])
	var d4 policy.Decision
	if err := json.Unmarshal(r4.Result, &d4); err != nil {
		t.Fatalf("unmarshal d4: %v", err)
	}
	if d4.Action != policy.Allow {
		t.Fatalf("expected normal path src/app.ts to be allowed, got %+v", d4)
	}

	// 5. Allowed command allowed
	r5 := decode(lines[4])
	var d5 policy.Decision
	if err := json.Unmarshal(r5.Result, &d5); err != nil {
		t.Fatalf("unmarshal d5: %v", err)
	}
	if d5.Action != policy.Allow {
		t.Fatalf("expected git status to be allowed, got %+v", d5)
	}

	// 6. Disallowed command denied
	r6 := decode(lines[5])
	var d6 policy.Decision
	if err := json.Unmarshal(r6.Result, &d6); err != nil {
		t.Fatalf("unmarshal d6: %v", err)
	}
	if d6.Action != policy.Deny {
		t.Fatalf("expected curl to be denied by active org bundle, got %+v", d6)
	}

	// 7. Invalid update rejected
	r7 := decode(lines[6])
	if r7.OK || r7.Error == nil || r7.Error.Code != ErrSignatureInvalid {
		t.Fatalf("req 7 expected E_SIGNATURE_INVALID, got %+v", r7)
	}

	// 8. Prior bundle still enforced
	r8 := decode(lines[7])
	var d8 policy.Decision
	if err := json.Unmarshal(r8.Result, &d8); err != nil {
		t.Fatalf("unmarshal d8: %v", err)
	}
	if d8.Action != policy.Deny {
		t.Fatalf("expected prior bundle to stay enforced after failed apply, got %+v", d8)
	}
}

func TestPolicyBundleVerifyAndApply_RejectsMalformedJSONAndSHAMismatch(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	badJSON := `{"id": "", "name": "Missing ID", "version": "1.0.0"}`
	badSHA, badSig := signPolicyBundleForTest(t, priv, "sp_acme", 1, badJSON)

	var outBuf bytes.Buffer
	srv := New(&outBuf, Options{HardRules: true, Posture: PostureHost})

	// Malformed schema even with valid signature must fail closed.
	raw1, _ := json.Marshal(PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            1,
		PinnedPublicKeyB64: pubB64,
		SignatureB64:       badSig,
		SHA256:             badSHA,
		BundleJSON:         badJSON,
	})
	if _, errResp := srv.verifyAndApplyBundle(raw1); errResp == nil || errResp.Code != ErrBadRequest {
		t.Fatalf("expected E_BAD_REQUEST for invalid schema, got %+v", errResp)
	}

	// SHA mismatch must fail closed with E_SIGNATURE_INVALID.
	goodJSON := `{"id":"ok","name":"OK","version":"1.0.0"}`
	_, goodSig := signPolicyBundleForTest(t, priv, "sp_acme", 1, goodJSON)
	raw2, _ := json.Marshal(PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            1,
		PinnedPublicKeyB64: pubB64,
		SignatureB64:       goodSig,
		SHA256:             strings.Repeat("0", 64),
		BundleJSON:         goodJSON,
	})
	if _, errResp := srv.verifyAndApplyBundle(raw2); errResp == nil || errResp.Code != ErrSignatureInvalid {
		t.Fatalf("expected E_SIGNATURE_INVALID for sha256 mismatch, got %+v", errResp)
	}
}
