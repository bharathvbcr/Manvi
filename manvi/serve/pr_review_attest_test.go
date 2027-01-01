package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// The verdict and gate outcome are signed with the record's key and bound to
// the record, and a host can check them as it received them over the wire.
// Before, neither was signed: a host could rewrite either in transit.
func TestPRReviewAttestationVerifiesAndCatchesTampering(t *testing.T) {
	root, base, _, head := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mod, _ := reviewModuleWith(t, nil)
	mod.Deps.SigningKeyID = "pinned-test-key"
	mod.Deps.SigningKey = priv
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, Repository: "o/r", PullNumber: 7})
	if res.Attestation == nil || res.PRGate == nil || res.Verdict == nil {
		t.Fatalf("attestation=%v gate=%v verdict=%v", res.Attestation, res.PRGate, res.Verdict)
	}
	raw, err := base64.StdEncoding.DecodeString(res.SigningPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Equal(ed25519.PublicKey(raw)) {
		t.Fatalf("signing_public_key does not match configured pinned key")
	}
	a, gate, recSig := *res.Attestation, *res.PRGate, res.ReviewRecord.Signature
	if err := VerifyPRReviewAttestation(a, recSig, gate, pub); err != nil {
		t.Fatalf("an untouched attestation does not verify: %v", err)
	}
	if a.Verdict.Recommendation != res.Verdict.Recommendation || a.PRGateOutcome != gate.Outcome || a.MergeBaseSHA != gate.MergeBaseSHA || a.Redaction != res.Redaction {
		t.Fatalf("attestation does not carry what the result says: %+v", a)
	}

	lifted := a
	lifted.Verdict.Recommendation = PRVerdictNoConcerns
	lifted.Verdict.DecidedBy = []string{}
	if res.Verdict.Recommendation != PRVerdictNoConcerns {
		if err := VerifyPRReviewAttestation(lifted, recSig, gate, pub); err == nil {
			t.Fatal("a verdict lifted in transit verified")
		}
	}
	passed := gate
	passed.Outcome = "success"
	if err := VerifyPRReviewAttestation(a, recSig, passed, pub); err == nil {
		t.Fatal("a gate report rewritten to success verified")
	}
	if err := VerifyPRReviewAttestation(a, "another-record", gate, pub); err == nil {
		t.Fatal("the attestation verified for a different record")
	}
	other, _, _ := ed25519.GenerateKey(nil)
	if err := VerifyPRReviewAttestation(a, recSig, gate, other); err == nil {
		t.Fatal("the attestation verified under another key")
	}
}

// PRReviewAttestation must sign the egress redaction layer and reject tampered
// or missing Redaction values. It must also reject the fallback ephemeral key
// (manvi-pr-review-ephemeral) by default unless the caller explicitly opts in
// via VerifyPRReviewAttestationWithOptions.
func TestPRReviewAttestationCoversRedactionAndRejectsEphemeralByDefault(t *testing.T) {
	root, base, _, head := makeTestGitRepo(t)

	// 1. Pinned key: Redaction is signed and tampering with it fails verification.
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pinnedMod, _ := reviewModuleWith(t, nil)
	pinnedMod.Deps.SigningKeyID = "org-pinned-key-1"
	pinnedMod.Deps.SigningKey = priv
	res := runReview(t, pinnedMod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	if res.Attestation == nil || res.PRGate == nil {
		t.Fatalf("expected attestation and pr_gate")
	}
	a, gate, recSig := *res.Attestation, *res.PRGate, res.ReviewRecord.Signature
	if a.Redaction != res.Redaction || (a.Redaction != "dcredact" && a.Redaction != "builtin") {
		t.Fatalf("attestation.Redaction = %q (result %q), want dcredact or builtin", a.Redaction, res.Redaction)
	}
	if err := VerifyPRReviewAttestation(a, recSig, gate, pub); err != nil {
		t.Fatalf("pinned attestation failed verification: %v", err)
	}

	flipped := a
	if flipped.Redaction == "builtin" {
		flipped.Redaction = "dcredact"
	} else {
		flipped.Redaction = "builtin"
	}
	if err := VerifyPRReviewAttestation(flipped, recSig, gate, pub); err == nil {
		t.Fatal("tampered attestation.Redaction (flipped layer) verified")
	}

	cleared := a
	cleared.Redaction = ""
	if err := VerifyPRReviewAttestation(cleared, recSig, gate, pub); err == nil {
		t.Fatal("tampered attestation.Redaction (empty) verified")
	}

	bogus := a
	bogus.Redaction = "none"
	if err := VerifyPRReviewAttestation(bogus, recSig, gate, pub); err == nil {
		t.Fatal("tampered attestation.Redaction (unsupported value) verified")
	}

	// 2. Ephemeral key: rejected by default, accepted only with explicit opt-in.
	ephemeralMod, _ := reviewModuleWith(t, nil)
	ephRes := runReview(t, ephemeralMod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	ephPubRaw, err := base64.StdEncoding.DecodeString(ephRes.SigningPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	ephPub := ed25519.PublicKey(ephPubRaw)
	ephA, ephGate, ephSig := *ephRes.Attestation, *ephRes.PRGate, ephRes.ReviewRecord.Signature
	if ephA.KeyID != PRReviewEphemeralKeyID {
		t.Fatalf("ephemeral attestation KeyID = %q, want %q", ephA.KeyID, PRReviewEphemeralKeyID)
	}
	if err := VerifyPRReviewAttestation(ephA, ephSig, ephGate, ephPub); err == nil {
		t.Fatal("ephemeral attestation verified by default; expected rejection")
	}
	if err := VerifyPRReviewAttestationWithOptions(ephA, ephSig, ephGate, ephPub, PRReviewAttestationVerifyOptions{AllowEphemeralKey: true}); err != nil {
		t.Fatalf("ephemeral attestation failed with AllowEphemeralKey=true: %v", err)
	}
	ephTampered := ephA
	ephTampered.Redaction = "dcredact"
	if ephA.Redaction == "dcredact" {
		ephTampered.Redaction = "builtin"
	}
	if err := VerifyPRReviewAttestationWithOptions(ephTampered, ephSig, ephGate, ephPub, PRReviewAttestationVerifyOptions{AllowEphemeralKey: true}); err == nil {
		t.Fatal("tampered Redaction on ephemeral attestation verified even with AllowEphemeralKey=true")
	}
}

func TestPRReviewAttestationValidAfterScrubbingSecretsInAttestedFields(t *testing.T) {
	root, base, _, head := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	ghpTok := "ghp_" + "1234567890abcdefghij1234567890abcdef"
	antKey := "sk-ant-" + "api03-abcdefghijklmnop123456"

	sarifPath := filepath.Join(t.TempDir(), "attest.sarif")
	sarifPayload := `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "Scanner"}},
    "results": [{
      "ruleId": "rule.` + awsKey + `",
      "level": "warning",
      "message": {"text": "warn"},
      "locations": [{
        "physicalLocation": {
          "artifactLocation": {"uri": "a.go"},
          "region": {"startLine": 3}
        }
      }]
    }]
  }]
}`
	if err := os.WriteFile(sarifPath, []byte(sarifPayload), 0o600); err != nil {
		t.Fatal(err)
	}

	mod, _ := reviewModuleWith(t, nil)
	mod.Deps.SigningKeyID = "pinned-attest-scrub-key"
	mod.Deps.SigningKey = priv
	mod.Deps.LappiTriage = &secretLappiTriager{
		outcome: lappi.PRTriageOutcome{
			Reading:  lappi.ModelAnswered,
			Decision: lappi.PRTriageDecisionEscalate,
			Escalate: true,
			Reason:   "escalated due to " + antKey,
			Backend:  "lappi-local",
		},
	}

	res := runReview(t, mod, PRReviewParams{
		CheckoutPath:          root,
		BaseSHA:               base,
		HeadSHA:               head,
		Repository:            "org/repo-" + ghpTok,
		PullNumber:            19,
		AcceptanceCriterionID: "crit-" + awsKey,
		CriterionSHA256:       strings.Repeat("a", 64),
		SARIFInputs:           []string{sarifPath},
	})
	if res.Attestation == nil || res.PRGate == nil || res.LappiFirstPass == nil {
		t.Fatalf("expected non-nil Attestation, PRGate, and LappiFirstPass")
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{awsKey, ghpTok, antKey} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("PRReviewResult leaked secret %q", secret)
		}
	}

	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
		t.Fatalf("VerifyPRReviewAttestation failed after scrubbing secrets: %v", err)
	}
	wantLappiDigest, err := lappiFirstPassDigest(res.LappiFirstPass)
	if err != nil {
		t.Fatalf("lappiFirstPassDigest: %v", err)
	}
	if res.Attestation.LappiFirstPassSHA256 != wantLappiDigest {
		t.Fatalf("LappiFirstPassSHA256 = %q, want %q", res.Attestation.LappiFirstPassSHA256, wantLappiDigest)
	}
}

// TestPRReviewAttestationSignsProvenanceAndDetectsTampering verifies that
// PRReviewResult, PRReviewProviderInfo, and PRReviewAttestation carry
// manvi_version, manvi_commit, resolved_endpoint, and models_used, and that
// mutating any single provenance field breaks Ed25519 signature verification.
func TestPRReviewAttestationSignsProvenanceAndDetectsTampering(t *testing.T) {
	root, base, _, head := makeTestGitRepo(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const wantVersion = "v0.9.1-test"
	const wantCommit = "0123456789abcdef0123456789abcdef01234567"
	const wantEndpoint = "http://127.0.0.1:18080/v1"
	const wantModel = "qwen2.5-coder:32b"

	prov := &stubBYOKProvider{
		name:    "local",
		model:   wantModel,
		baseURL: wantEndpoint + "/?token=secret#frag",
		reply:   `{"summary":"clean","findings":[]}`,
	}
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return prov, wantModel, nil
			},
			SigningKeyID: "pinned-provenance-key",
			SigningKey:   priv,
			BuildVersion: wantVersion,
			BuildCommit:  wantCommit,
		},
		noGateRigor: true,
	}

	res := runReview(t, mod, PRReviewParams{
		CheckoutPath: root,
		BaseSHA:      base,
		HeadSHA:      head,
		Repository:   "o/r",
		PullNumber:   42,
	})
	if res.Attestation == nil || res.PRGate == nil || res.Provider == nil {
		t.Fatalf("expected Attestation, PRGate, and Provider to be populated")
	}

	// Verify result and provider carry canonical provenance without query/fragment secrets.
	if res.ManviVersion != wantVersion {
		t.Fatalf("res.ManviVersion = %q, want %q", res.ManviVersion, wantVersion)
	}
	if res.ManviCommit != wantCommit {
		t.Fatalf("res.ManviCommit = %q, want %q", res.ManviCommit, wantCommit)
	}
	if res.Provider.Name != "local" || res.Provider.EndpointClass != PRReviewEndpointLoopback {
		t.Fatalf("res.Provider = %+v, want local/loopback", res.Provider)
	}
	if res.Provider.ResolvedEndpoint != wantEndpoint {
		t.Fatalf("res.Provider.ResolvedEndpoint = %q, want %q", res.Provider.ResolvedEndpoint, wantEndpoint)
	}
	if len(res.Provider.ModelsUsed) != 1 || res.Provider.ModelsUsed[0] != wantModel {
		t.Fatalf("res.Provider.ModelsUsed = %v, want [%q]", res.Provider.ModelsUsed, wantModel)
	}

	// Verify attestation matches result and verifies cleanly.
	a, gate, recSig := *res.Attestation, *res.PRGate, res.ReviewRecord.Signature
	if a.ManviVersion != wantVersion || a.ManviCommit != wantCommit ||
		a.ProviderName != "local" || a.EndpointClass != PRReviewEndpointLoopback ||
		a.ResolvedEndpoint != wantEndpoint || len(a.ModelsUsed) != 1 || a.ModelsUsed[0] != wantModel {
		t.Fatalf("attestation provenance mismatch: %+v", a)
	}
	if err := VerifyPRReviewAttestation(a, recSig, gate, pub); err != nil {
		t.Fatalf("untouched provenance attestation failed verification: %v", err)
	}

	// Altering any single provenance field must fail signature verification.
	mutations := []struct {
		name   string
		mutate func(*PRReviewAttestation)
	}{
		{"manvi_version", func(x *PRReviewAttestation) { x.ManviVersion = "v9.9.9" }},
		{"manvi_commit", func(x *PRReviewAttestation) { x.ManviCommit = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef" }},
		{"provider_name", func(x *PRReviewAttestation) { x.ProviderName = "anthropic" }},
		{"endpoint_class", func(x *PRReviewAttestation) { x.EndpointClass = PRReviewEndpointAnthropicAPI }},
		{"resolved_endpoint", func(x *PRReviewAttestation) { x.ResolvedEndpoint = "http://127.0.0.1:9999/v1" }},
		{"models_used_changed", func(x *PRReviewAttestation) { x.ModelsUsed = []string{"other-model:70b"} }},
		{"models_used_cleared", func(x *PRReviewAttestation) { x.ModelsUsed = nil }},
	}
	for _, tc := range mutations {
		t.Run("tamper_"+tc.name, func(t *testing.T) {
			tampered := a
			tampered.ModelsUsed = append([]string(nil), a.ModelsUsed...)
			tc.mutate(&tampered)
			if err := VerifyPRReviewAttestation(tampered, recSig, gate, pub); err == nil {
				t.Fatalf("attestation verified after tampering with %s", tc.name)
			}
		})
	}
}
