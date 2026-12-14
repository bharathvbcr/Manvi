package serve

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
)

// The verdict and gate outcome are signed with the record's key and bound to
// the record, and a host can check them as it received them over the wire.
// Before, neither was signed: a host could rewrite either in transit.
func TestPRReviewAttestationVerifiesAndCatchesTampering(t *testing.T) {
	root, base, _, head := makeTestGitRepo(t)
	mod, _ := reviewModuleWith(t, nil)
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, Repository: "o/r", PullNumber: 7})
	if res.Attestation == nil || res.PRGate == nil || res.Verdict == nil {
		t.Fatalf("attestation=%v gate=%v verdict=%v", res.Attestation, res.PRGate, res.Verdict)
	}
	raw, err := base64.StdEncoding.DecodeString(res.SigningPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub := ed25519.PublicKey(raw)
	a, gate, recSig := *res.Attestation, *res.PRGate, res.ReviewRecord.Signature
	if err := VerifyPRReviewAttestation(a, recSig, gate, pub); err != nil {
		t.Fatalf("an untouched attestation does not verify: %v", err)
	}
	if a.Verdict.Recommendation != res.Verdict.Recommendation || a.PRGateOutcome != gate.Outcome || a.MergeBaseSHA != gate.MergeBaseSHA {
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
