package serve

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func signTestPolicyBundle(
	t *testing.T,
	priv ed25519.PrivateKey,
	spaceID string,
	version int64,
	spec PolicyBundleSpec,
) PolicyBundleLoadParams {
	t.Helper()
	rawSpec, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal spec: %v", err)
	}
	sum := sha256.Sum256(rawSpec)
	shaHex := hex.EncodeToString(sum[:])
	msg := policyBundleSigningMessage(spaceID, version, shaHex)
	sig := ed25519.Sign(priv, msg)
	pub := priv.Public().(ed25519.PublicKey)
	return PolicyBundleLoadParams{
		SpaceID:            spaceID,
		Version:            version,
		BundleJSON:         string(rawSpec),
		SignatureB64:       base64.StdEncoding.EncodeToString(sig),
		SignerDeviceID:     "dev_admin_1",
		PinnedPublicKeyB64: base64.StdEncoding.EncodeToString(pub),
		SHA256:             shaHex,
	}
}

func runServeRequests(t *testing.T, opts Options, reqs []Request) []Response {
	t.Helper()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, req := range reqs {
		if err := enc.Encode(req); err != nil {
			t.Fatalf("encode request %s: %v", req.ID, err)
		}
	}
	var out bytes.Buffer
	srv := New(&out, opts)
	if err := srv.Serve(context.Background(), &in); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(reqs) {
		t.Fatalf("expected %d responses, got %d:\n%s", len(reqs), len(lines), out.String())
	}
	// Responses are correlated by id, not by position: policy.check.file runs
	// on the multi-worker policy lane (laneWidth("policy")), so its answers
	// may be written after those of inline ops sent later on the same stream.
	byID := make(map[string]Response, len(lines))
	for i, line := range lines {
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("decode response %d (%s): %v", i, line, err)
		}
		if _, dup := byID[resp.ID]; dup {
			t.Fatalf("duplicate response for id %q:\n%s", resp.ID, out.String())
		}
		byID[resp.ID] = resp
	}
	resps := make([]Response, len(reqs))
	for i, req := range reqs {
		resp, ok := byID[req.ID]
		if !ok {
			t.Fatalf("no response for request id %q:\n%s", req.ID, out.String())
		}
		resps[i] = resp
	}
	return resps
}

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return b
}

func TestPolicyBundleLoadVerifyStatusAndEnforce(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	otherPub, otherPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate other key: %v", err)
	}
	_ = otherPub

	repoRoot := t.TempDir()

	v1Spec := PolicyBundleSpec{
		ID:               "ent-strict",
		Name:             "Enterprise Strict",
		Version:          "1.0.0",
		AllowedCommands:  []string{"git status", "cargo test*"},
		ForbiddenChanges: []string{"secrets/**", "infra/prod.yaml"},
		RemoteControls: &PolicyBundleRemoteControls{
			RelayURL:       "wss://relay.acme.internal",
			RemoteApproval: "step_up",
			AllowPTYInput:  false,
		},
	}
	v2Spec := PolicyBundleSpec{
		ID:               "ent-strict",
		Name:             "Enterprise Strict v2",
		Version:          "2.0.0",
		AllowedCommands:  []string{"git status"},
		ForbiddenChanges: []string{"secrets/**", "deploy/**"},
	}

	loadV1 := signTestPolicyBundle(t, priv, "sp_acme", 1, v1Spec)
	loadV2 := signTestPolicyBundle(t, priv, "sp_acme", 2, v2Spec)

	// Forged signature (signed with wrong key).
	forged := signTestPolicyBundle(t, otherPriv, "sp_acme", 3, v2Spec)
	forged.PinnedPublicKeyB64 = base64.StdEncoding.EncodeToString(pub)

	// Equivocation (same version 2, different payload).
	equivSpec := v2Spec
	equivSpec.Name = "Tampered Name"
	equiv := signTestPolicyBundle(t, priv, "sp_acme", 2, equivSpec)

	// Rollback (v1 after v2).
	rollback := loadV1

	reqs := []Request{
		{ID: "1", Op: OpPolicyBundleStatus},
		{ID: "2", Op: OpPolicyBundleLoad, Params: mustRaw(t, loadV1)},
		{ID: "3", Op: OpPolicyBundleStatus},
		{ID: "4", Op: OpPolicyCheckFile, Params: mustRaw(t, FileCheckParams{
			Root: repoRoot,
			Path: "secrets/api.yaml",
			Op:   "modify",
		})},
		{ID: "5", Op: OpPolicyCheckFile, Params: mustRaw(t, FileCheckParams{
			Root: repoRoot,
			Path: "src/main.go",
			Op:   "modify",
		})},
		{ID: "6", Op: OpPolicyCheckCommand, Params: mustRaw(t, CommandCheckParams{
			Root:    repoRoot,
			Command: "git status",
		})},
		{ID: "7", Op: OpPolicyCheckCommand, Params: mustRaw(t, CommandCheckParams{
			Root:    repoRoot,
			Command: "curl https://evil.example",
		})},
		{ID: "8", Op: OpPolicyBundleLoad, Params: mustRaw(t, forged)},
		{ID: "9", Op: OpPolicyBundleLoad, Params: mustRaw(t, loadV2)},
		{ID: "10", Op: OpPolicyBundleLoad, Params: mustRaw(t, rollback)},
		{ID: "11", Op: OpPolicyBundleLoad, Params: mustRaw(t, equiv)},
		{ID: "12", Op: OpPolicyCheckFile, Params: mustRaw(t, FileCheckParams{
			Root: repoRoot,
			Path: "deploy/prod.yml",
			Op:   "write",
		})},
		{ID: "13", Op: OpPolicyCheckCommand, Params: mustRaw(t, CommandCheckParams{
			Root:    repoRoot,
			Command: "cargo test",
		})},
	}

	resps := runServeRequests(t, Options{
		HardRules: true,
		Posture:   PostureHost,
		PinnedOrgPolicyKeys: map[string][]byte{
			"sp_acme": pub,
		},
	}, reqs)

	// 1: initial status is inactive.
	if !resps[0].OK {
		t.Fatalf("req 1 failed: %+v", resps[0].Error)
	}
	var st0 PolicyBundleStatusResult
	if err := json.Unmarshal(resps[0].Result, &st0); err != nil {
		t.Fatalf("unmarshal st0: %v", err)
	}
	if st0.Active {
		t.Fatalf("expected inactive before load, got %+v", st0)
	}

	// 2 & 3: load v1 succeeds and status reflects v1.
	if !resps[1].OK {
		t.Fatalf("req 2 (load v1) failed: %+v", resps[1].Error)
	}
	var st1 PolicyBundleStatusResult
	if err := json.Unmarshal(resps[2].Result, &st1); err != nil {
		t.Fatalf("unmarshal st1: %v", err)
	}
	if !st1.Active || st1.Version != 1 || st1.BundleID != "ent-strict" || st1.AllowedCommandsCount != 2 || st1.ForbiddenChangesCount != 2 {
		t.Fatalf("unexpected v1 status: %+v", st1)
	}

	// 4: forbidden file path is denied.
	var d4 policy.Decision
	if err := json.Unmarshal(resps[3].Result, &d4); err != nil {
		t.Fatalf("unmarshal d4: %v", err)
	}
	if !d4.Blocked() {
		t.Fatalf("expected secrets/api.yaml to be denied by org bundle, got %+v", d4)
	}

	// 5: non-forbidden file path is allowed.
	var d5 policy.Decision
	if err := json.Unmarshal(resps[4].Result, &d5); err != nil {
		t.Fatalf("unmarshal d5: %v", err)
	}
	if d5.Blocked() {
		t.Fatalf("expected src/main.go to be allowed, got %+v", d5)
	}

	// 6: allowed command passes.
	var d6 policy.Decision
	if err := json.Unmarshal(resps[5].Result, &d6); err != nil {
		t.Fatalf("unmarshal d6: %v", err)
	}
	if d6.Blocked() {
		t.Fatalf("expected git status to be allowed, got %+v", d6)
	}

	// 7: disallowed command is blocked by org bundle allowlist.
	var d7 policy.Decision
	if err := json.Unmarshal(resps[6].Result, &d7); err != nil {
		t.Fatalf("unmarshal d7: %v", err)
	}
	if !d7.Blocked() {
		t.Fatalf("expected curl to be denied by org bundle allowed_commands, got %+v", d7)
	}

	// 8: forged signature is rejected fail-closed.
	if resps[7].OK || resps[7].Error == nil || !strings.Contains(resps[7].Error.Message, "signature") {
		t.Fatalf("expected forged signature rejection, got %+v", resps[7])
	}

	// 9: v2 load succeeds.
	if !resps[8].OK {
		t.Fatalf("req 9 (load v2) failed: %+v", resps[8].Error)
	}

	// 10: rollback to v1 is refused.
	if resps[9].OK || resps[9].Error == nil || !strings.Contains(resps[9].Error.Message, "rollback") {
		t.Fatalf("expected rollback rejection, got %+v", resps[9])
	}

	// 11: equivocation on v2 is refused.
	if resps[10].OK || resps[10].Error == nil || !strings.Contains(resps[10].Error.Message, "equivocation") {
		t.Fatalf("expected equivocation rejection, got %+v", resps[10])
	}

	// 12: v2 forbidden_changes (deploy/**) is enforced.
	var d12 policy.Decision
	if err := json.Unmarshal(resps[11].Result, &d12); err != nil {
		t.Fatalf("unmarshal d12: %v", err)
	}
	if !d12.Blocked() {
		t.Fatalf("expected deploy/prod.yml to be denied by v2 org bundle, got %+v", d12)
	}

	// 13: v2 narrowed allowed_commands (cargo test removed) is enforced.
	var d13 policy.Decision
	if err := json.Unmarshal(resps[12].Result, &d13); err != nil {
		t.Fatalf("unmarshal d13: %v", err)
	}
	if !d13.Blocked() {
		t.Fatalf("expected cargo test to be denied after v2 narrowed allowed_commands, got %+v", d13)
	}
}
