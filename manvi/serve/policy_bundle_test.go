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
	"os"
	"os/exec"
	"path/filepath"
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
	if len(lines) != 8 {
		t.Fatalf("expected 8 responses, got %d:\n%s", len(lines), outBuf.String())
	}

	decode := func(line string) Response {
		var r Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		return r
	}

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
	if d3.Action != policy.Deny || d3.Severity != policy.Hard || d3.Rule != policy.RuleOrgForbiddenChange {
		t.Fatalf("expected forbidden path infra/prod/main.tf to be hard-denied under %s, got %+v", policy.RuleOrgForbiddenChange, d3)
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
	if d8.Action != policy.Deny || d8.Severity != policy.Hard || d8.Rule != policy.RuleOrgForbiddenChange {
		t.Fatalf("expected prior bundle to stay hard-enforced under %s after failed apply, got %+v", policy.RuleOrgForbiddenChange, d8)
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

func TestPolicyBundleForbiddenChanges_HardRulesUnscopedCommandsAndSiblingWorktree(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	base := t.TempDir()
	mainRoot := filepath.Join(base, "main")
	siblingRoot := filepath.Join(base, "wt-sibling")
	if err := os.MkdirAll(mainRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, out)
		}
	}

	runGit(mainRoot, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRoot, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(mainRoot, "add", "README.md")
	runGit(mainRoot, "commit", "-m", "init")
	runGit(mainRoot, "worktree", "add", "-b", "feat", siblingRoot)

	bundleJSON := `{
		"execution_policy": {
			"id": "ent-prod-lock",
			"name": "Enterprise Prod Lock",
			"version": "1.0.0",
			"forbidden_changes": ["infra/prod/**"]
		}
	}`
	shaHex, validSig := signPolicyBundleForTest(t, priv, "sp_acme", 1, bundleJSON)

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

	// 1. Activate signed org bundle forbidding infra/prod/**.
	writeReq("1", OpPolicyBundleVerifyAndApply, PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            1,
		SignerDeviceID:     "dev_admin",
		PinnedPublicKeyB64: pubB64,
		SignatureB64:       validSig,
		SHA256:             shaHex,
		BundleJSON:         bundleJSON,
	})

	// 2. Unscoped git apply must be refused as hard with org-policy reason.
	writeReq("2", OpPolicyCheckCommand, CommandCheckParams{
		Command: "git apply patch.diff",
		Root:    mainRoot,
	})

	// 3. Unscoped patch must be refused as hard with org-policy reason.
	writeReq("3", OpPolicyCheckCommand, CommandCheckParams{
		Command: "patch -p1 < patch.diff",
		Root:    mainRoot,
	})

	// 4. Unscoped redirect to forbidden path must be hard-denied as org.forbidden_change.
	writeReq("4", OpPolicyCheckCommand, CommandCheckParams{
		Command: "echo x > infra/prod/main.tf",
		Root:    mainRoot,
	})

	// 5. Sibling worktree write to forbidden path must be hard-denied as org.forbidden_change.
	writeReq("5", OpPolicyCheckCommand, CommandCheckParams{
		Command: "git -C ../wt-sibling checkout -- infra/prod/main.tf",
		Root:    mainRoot,
	})

	// 6. Unscoped redirect to non-forbidden file remains allowed.
	writeReq("6", OpPolicyCheckCommand, CommandCheckParams{
		Command: "echo x > src/app.ts",
		Root:    mainRoot,
	})

	// 7. Unscoped file write to non-forbidden path remains allowed without a fake task scope.
	writeReq("7", OpPolicyCheckFile, FileCheckParams{
		Root: mainRoot,
		Path: "src/app.ts",
		Op:   "modify",
	})

	// 8. Scoped file write whose planned_files includes infra/prod/** is still hard-denied by org policy.
	writeReq("8", OpPolicyCheckFile, FileCheckParams{
		Root: mainRoot,
		Path: "infra/prod/main.tf",
		Op:   "modify",
		Scope: &HostScope{
			TaskID:       "TASK-1",
			PlannedFiles: []string{"infra/prod/**"},
		},
	})

	if err := srv.Serve(context.Background(), &in); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 8 {
		t.Fatalf("expected 8 responses, got %d:\n%s", len(lines), outBuf.String())
	}

	decodeDecisionLine := func(line string) policy.Decision {
		t.Helper()
		var r Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		if !r.OK {
			t.Fatalf("expected ok response, got err=%+v", r.Error)
		}
		var d policy.Decision
		if err := json.Unmarshal(r.Result, &d); err != nil {
			t.Fatalf("unmarshal decision %q: %v", string(r.Result), err)
		}
		return d
	}

	// 2 & 3: Opaque writers refused as Hard with enterprise policy reason.
	for i, name := range []string{"git apply patch.diff", "patch -p1 < patch.diff"} {
		d := decodeDecisionLine(lines[i+1])
		if d.Action != policy.Deny || d.Severity != policy.Hard || d.Rule != policy.RuleCommandSubstitution {
			t.Errorf("%s: got %+v; want hard %s denial", name, d, policy.RuleCommandSubstitution)
		}
		if !strings.Contains(strings.ToLower(d.Reason), "enterprise policy") {
			t.Errorf("%s: reason = %q; want enterprise policy mention", name, d.Reason)
		}
		if strings.Contains(d.Reason, "This task has a declared scope") {
			t.Errorf("%s: reason = %q; must not claim a task scope is active", name, d.Reason)
		}
	}

	// 4: Redirect to forbidden path denied as Hard org.forbidden_change.
	d4 := decodeDecisionLine(lines[3])
	if d4.Action != policy.Deny || d4.Severity != policy.Hard || d4.Rule != policy.RuleOrgForbiddenChange {
		t.Errorf("echo x > infra/prod/main.tf: got %+v; want hard %s denial", d4, policy.RuleOrgForbiddenChange)
	}

	// 5: Sibling worktree write to forbidden path denied as Hard org.forbidden_change.
	d5 := decodeDecisionLine(lines[4])
	if d5.Action != policy.Deny || d5.Severity != policy.Hard || d5.Rule != policy.RuleOrgForbiddenChange {
		t.Errorf("sibling write to infra/prod/main.tf: got %+v; want hard %s denial", d5, policy.RuleOrgForbiddenChange)
	}

	// 6: Redirect to non-forbidden path allowed.
	d6 := decodeDecisionLine(lines[5])
	if d6.Action != policy.Allow {
		t.Errorf("echo x > src/app.ts: got %+v; want allow", d6)
	}

	// 7: Direct unscoped write to non-forbidden path allowed without synthetic bundle task ID.
	d7 := decodeDecisionLine(lines[6])
	if d7.Action != policy.Allow {
		t.Errorf("src/app.ts: got %+v; want allow", d7)
	}
	if strings.HasPrefix(d7.TaskID, "bundle:") {
		t.Errorf("src/app.ts: TaskID = %q; must not synthesize a fake bundle task scope", d7.TaskID)
	}

	// 8: Scoped write to org-forbidden path still hard-denied as org.forbidden_change.
	d8 := decodeDecisionLine(lines[7])
	if d8.Action != policy.Deny || d8.Severity != policy.Hard || d8.Rule != policy.RuleOrgForbiddenChange {
		t.Errorf("scoped infra/prod/main.tf: got %+v; want hard %s denial", d8, policy.RuleOrgForbiddenChange)
	}
}

func signedTestPolicyBundleParams(t *testing.T) (PolicyBundleVerifyAndApplyParams, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	bundleJSON := `{
		"execution_policy": {
			"id": "ent-hardened",
			"name": "Enterprise Hardened",
			"version": "1.2.0",
			"allowed_commands": ["git status", "cargo test*"],
			"forbidden_changes": ["infra/prod/**", "secrets/*.yaml"]
		}
	}`
	shaHex, validSig := signPolicyBundleForTest(t, priv, "sp_acme", 3, bundleJSON)
	return PolicyBundleVerifyAndApplyParams{
		SpaceID:            "sp_acme",
		Version:            3,
		SignerDeviceID:     "dev_admin",
		PinnedPublicKeyB64: base64.StdEncoding.EncodeToString(pub),
		SignatureB64:       validSig,
		SHA256:             shaHex,
		BundleJSON:         bundleJSON,
	}, shaHex
}

func assertActivePolicyBundleSummary(t *testing.T, got *PolicyBundleSummary, wantSHA string) {
	t.Helper()
	if got == nil {
		t.Fatal("expected non-nil active_policy_bundle")
	}
	if got.SpaceID != "sp_acme" ||
		got.Version != 3 ||
		got.BundleID != "ent-hardened" ||
		got.BundleName != "Enterprise Hardened" ||
		got.BundleVersion != "1.2.0" ||
		got.SignerDeviceID != "dev_admin" ||
		got.SHA256 != wantSHA ||
		got.AllowedCommandsCount != 2 ||
		got.ForbiddenChangesCount != 2 {
		t.Fatalf("unexpected active_policy_bundle summary: %+v", got)
	}
}

func TestPolicyBundleResetsOnSocketDisconnectAndReconnect(t *testing.T) {
	root := t.TempDir()
	params, wantSHA := signedTestPolicyBundleParams(t)

	h := startSocketServer(t, SocketConfig{Options: hostOpts()})
	persistent := h.srv.server

	// Client A connects, sees no bundle initially, applies one, and observes it
	// in both governance.status and hello while enforcement blocks restricted ops.
	a := h.dial()
	helloA0 := socketResult[HelloResult](t, a.call(OpHello, HelloParams{Protocol: ProtocolVersion}))
	if helloA0.ActivePolicyBundle != nil {
		t.Fatalf("expected nil hello.active_policy_bundle before apply, got %+v", helloA0.ActivePolicyBundle)
	}
	if helloA0.Governance == nil || helloA0.Governance.ActivePolicyBundle != nil {
		t.Fatalf("expected nil hello.governance.active_policy_bundle before apply, got %+v", helloA0.Governance)
	}

	applied := socketResult[PolicyBundleApplyResult](t, a.call(OpPolicyBundleVerifyAndApply, params))
	if !applied.Applied || applied.BundleID != "ent-hardened" {
		t.Fatalf("unexpected apply result: %+v", applied)
	}

	govA := socketResult[GovernanceSummary](t, a.call(OpGovernanceStatus, GovernanceStatusParams{Root: root}))
	assertActivePolicyBundleSummary(t, govA.ActivePolicyBundle, wantSHA)

	helloA1 := socketResult[HelloResult](t, a.call(OpHello, HelloParams{Protocol: ProtocolVersion}))
	assertActivePolicyBundleSummary(t, helloA1.ActivePolicyBundle, wantSHA)
	if helloA1.Governance == nil {
		t.Fatal("expected hello.governance to be present")
	}
	assertActivePolicyBundleSummary(t, helloA1.Governance.ActivePolicyBundle, wantSHA)

	fileDenyA := socketResult[policy.Decision](t, a.call(OpPolicyCheckFile, FileCheckParams{
		Root: root,
		Path: "infra/prod/main.tf",
		Op:   "modify",
	}))
	if fileDenyA.Action != policy.Deny {
		t.Fatalf("expected client A forbidden path to be denied, got %+v", fileDenyA)
	}
	cmdDenyA := socketResult[policy.Decision](t, a.call(OpPolicyCheckCommand, CommandCheckParams{
		Command:          "curl https://example.com",
		Root:             root,
		EnforceAllowlist: false,
	}))
	if cmdDenyA.Action != policy.Deny {
		t.Fatalf("expected client A disallowed command to be denied, got %+v", cmdDenyA)
	}

	// Client A disconnects cleanly; Server instance persists, but activeBundle resets.
	a.close()
	h.awaitNoController()
	if h.srv.server != persistent {
		t.Fatal("SocketServer replaced its Server instance across disconnect")
	}

	// Client B connects and sees no inherited bundle in hello or governance.status,
	// and passes the file and command checks that client A's bundle restricted.
	b := h.dial()
	helloB := socketResult[HelloResult](t, b.call(OpHello, HelloParams{Protocol: ProtocolVersion}))
	if helloB.ActivePolicyBundle != nil {
		t.Fatalf("expected nil hello.active_policy_bundle for client B, got %+v", helloB.ActivePolicyBundle)
	}
	if helloB.Governance == nil || helloB.Governance.ActivePolicyBundle != nil {
		t.Fatalf("expected nil hello.governance.active_policy_bundle for client B, got %+v", helloB.Governance)
	}

	govB := socketResult[GovernanceSummary](t, b.call(OpGovernanceStatus, GovernanceStatusParams{Root: root}))
	if govB.ActivePolicyBundle != nil {
		t.Fatalf("expected nil governance.status active_policy_bundle for client B, got %+v", govB.ActivePolicyBundle)
	}

	fileAllowB := socketResult[policy.Decision](t, b.call(OpPolicyCheckFile, FileCheckParams{
		Root: root,
		Path: "infra/prod/main.tf",
		Op:   "modify",
	}))
	if fileAllowB.Action != policy.Allow {
		t.Fatalf("expected client B file check to be allowed after bundle reset, got %+v", fileAllowB)
	}
	cmdAllowB := socketResult[policy.Decision](t, b.call(OpPolicyCheckCommand, CommandCheckParams{
		Command:          "curl https://example.com",
		Root:             root,
		EnforceAllowlist: false,
	}))
	if cmdAllowB.Action != policy.Allow {
		t.Fatalf("expected client B command check to be allowed after bundle reset, got %+v", cmdAllowB)
	}
}

func TestPolicyBundleResetsOnSocketTakeover(t *testing.T) {
	root := t.TempDir()
	params, wantSHA := signedTestPolicyBundleParams(t)

	h := startSocketServer(t, SocketConfig{Options: hostOpts()})
	persistent := h.srv.server

	// Client A connects and applies an org policy bundle.
	a := h.dial()
	applied := socketResult[PolicyBundleApplyResult](t, a.call(OpPolicyBundleVerifyAndApply, params))
	if !applied.Applied {
		t.Fatalf("expected bundle apply to succeed: %+v", applied)
	}
	govA := socketResult[GovernanceSummary](t, a.call(OpGovernanceStatus, GovernanceStatusParams{Root: root}))
	assertActivePolicyBundleSummary(t, govA.ActivePolicyBundle, wantSHA)

	// Client B connects and takes over from client A.
	b := h.dial()
	took := socketResult[ServeTakeoverResult](t, b.call(OpServeTakeover, nil))
	if !took.Controller || !took.TookOver {
		t.Fatalf("expected takeover to succeed: %+v", took)
	}
	a.expectClosed()
	if h.srv.server != persistent {
		t.Fatal("SocketServer replaced its Server instance across takeover")
	}

	// Client B must see no inherited bundle in hello or governance.status and pass
	// the file and command checks restricted by client A's bundle.
	helloB := socketResult[HelloResult](t, b.call(OpHello, HelloParams{Protocol: ProtocolVersion}))
	if helloB.ActivePolicyBundle != nil {
		t.Fatalf("expected nil hello.active_policy_bundle after takeover, got %+v", helloB.ActivePolicyBundle)
	}
	if helloB.Governance == nil || helloB.Governance.ActivePolicyBundle != nil {
		t.Fatalf("expected nil hello.governance.active_policy_bundle after takeover, got %+v", helloB.Governance)
	}

	govB := socketResult[GovernanceSummary](t, b.call(OpGovernanceStatus, GovernanceStatusParams{Root: root}))
	if govB.ActivePolicyBundle != nil {
		t.Fatalf("expected nil governance.status active_policy_bundle after takeover, got %+v", govB.ActivePolicyBundle)
	}

	fileAllowB := socketResult[policy.Decision](t, b.call(OpPolicyCheckFile, FileCheckParams{
		Root: root,
		Path: "infra/prod/main.tf",
		Op:   "modify",
	}))
	if fileAllowB.Action != policy.Allow {
		t.Fatalf("expected client B file check to be allowed after takeover, got %+v", fileAllowB)
	}
	cmdAllowB := socketResult[policy.Decision](t, b.call(OpPolicyCheckCommand, CommandCheckParams{
		Command:          "curl https://example.com",
		Root:             root,
		EnforceAllowlist: false,
	}))
	if cmdAllowB.Action != policy.Allow {
		t.Fatalf("expected client B command check to be allowed after takeover, got %+v", cmdAllowB)
	}
}
