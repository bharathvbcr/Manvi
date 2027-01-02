package serve

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
)

// PRReviewAttestationSchema names the layout of PRReviewAttestation.
const PRReviewAttestationSchema = "manvi.pr_review_attestation/v1"

// PRReviewEphemeralKeyID is the key_id assigned when PRReviewModule has no
// configured signing key and generates an ephemeral per-process Ed25519 keypair.
const PRReviewEphemeralKeyID = "manvi-pr-review-ephemeral"

// PRReviewAttestationVerifyOptions configures optional overrides for
// VerifyPRReviewAttestationWithOptions.
type PRReviewAttestationVerifyOptions struct {
	// AllowEphemeralKey permits attestations signed with PRReviewEphemeralKeyID
	// ("manvi-pr-review-ephemeral"). Intended only for local development and
	// tests; production hosts should verify against a pinned out-of-band key.
	AllowEphemeralKey bool
}

// PRReviewAttestation is the review's signed word on what the signed record
// does not carry: DevCouncil's gate result, Manvi's three-state PRReviewVerdict
// (recommendation and decided_by reasons; dc.ReviewRecord v2 carries only the
// binary passed/failed verdict), the egress redaction layer, and what the
// reviewers were not shown. Without this attestation a host could alter the PR
// recommendation, reasons, redaction metadata, or gate outcome in transit and
// nothing would tell. It is bound to the record by the record's own signature
// and signed with the same key.
type PRReviewAttestation struct {
	Schema string `json:"schema"`
	// RecordSignature is review_record.signature, so this attestation speaks
	// for that record and no other.
	RecordSignature string `json:"record_signature"`
	Repository      string `json:"repository,omitempty"`
	PullNumber      int    `json:"pull_number,omitempty"`
	BaseSHA         string `json:"base_sha"`
	MergeBaseSHA    string `json:"merge_base_sha"`
	HeadSHA         string `json:"head_sha"`
	// AcceptanceCriterionID, CriterionSHA256 and SubjectHash repeat the
	// signed record's criterion binding beside head_sha, so the attestation
	// alone says which criterion, at which wording, was answered for which
	// content at which commit.
	AcceptanceCriterionID string `json:"acceptance_criterion_id"`
	CriterionSHA256       string `json:"criterion_sha256"`
	SubjectHash           string `json:"subject_hash"`
	// PRGateSHA256 is the digest of the pr_gate report as returned, in its
	// canonical encoding; VerifyPRReviewAttestation recomputes it.
	PRGateSHA256       string           `json:"pr_gate_sha256"`
	PRGateOutcome      string           `json:"pr_gate_outcome"`
	Verdict            PRReviewVerdict  `json:"verdict"`
	FilesOmitted       []PRFileOmission `json:"files_omitted"`
	UnanchoredFindings []string         `json:"unanchored_findings"`
	FindingsOverCap    int              `json:"findings_over_cap"`
	// ReviewersAtCap is signed with the rest, so a relay cannot drop the
	// warning that reviewers may have held findings back.
	ReviewersAtCap int `json:"reviewers_at_cap"`
	// IncrementalFromSHA and FilesSkipped state the review's scope: an
	// incremental review read only what changed since that commit, and the
	// files it left out are named. Signed, so a relay cannot pass an
	// incremental review off as a full one.
	IncrementalFromSHA string   `json:"incremental_from_sha"`
	FilesSkipped       []string `json:"files_skipped"`
	// Redaction names the egress redaction layer ("dcredact" or "builtin")
	// applied to every outbound reviewer request. Signed with the rest of the
	// attestation so a relay cannot strip or misrepresent redaction coverage.
	Redaction string `json:"redaction,omitempty" contract:"enum=dcredact|builtin"`
	// Degraded is the result's degraded list, signed so a relay cannot drop
	// the notice that part of the review ran with less than it asked for.
	Degraded []PRReviewDegradation `json:"degraded,omitempty"`
	// LearningsPath and LearningsSHA256 record the repo-scoped review learnings
	// file digest when `.devcouncil/review_learnings.yaml` was loaded.
	LearningsPath   string `json:"learnings_path,omitempty"`
	LearningsSHA256 string `json:"learnings_sha256,omitempty"`
	// LappiFirstPassStatus and LappiFirstPassSHA256 bind Lappi-PR first-pass
	// triage telemetry into the signed attestation.
	LappiFirstPassStatus string `json:"lappi_first_pass_status,omitempty" contract:"enum=passed|escalated|skipped|not_run"`
	LappiFirstPassSHA256 string `json:"lappi_first_pass_sha256,omitempty"`
	// ReviewKind is the result's review_kind, set only when reviewer personas
	// did not read the change, so a relay cannot pass a review no model took
	// part in off as one that did.
	ReviewKind PRReviewKind `json:"review_kind,omitempty" contract:"enum=lappi_triage|deterministic"`
	// PriorRecordSignature, ChainDepth and CarriedFindings are set only on a
	// complete chained review: one whose files_skipped were read in full by the
	// earlier review whose record has that signature, and are the same now. The
	// depth counts the reviews it rests on, and the findings are the open ones
	// that came with them.
	PriorRecordSignature string `json:"prior_record_signature,omitempty"`
	ChainDepth           int    `json:"chain_depth,omitempty"`
	CarriedFindings      int    `json:"carried_findings,omitempty"`
	// ManviVersion, ManviCommit, ProviderName, EndpointClass, ResolvedEndpoint,
	// and ModelsUsed bind binary and model/endpoint provenance into the signed
	// attestation so benchmark comparators and auditors can verify which exact
	// Manvi build, endpoint, and model identifiers produced the review.
	ManviVersion     string   `json:"manvi_version,omitempty"`
	ManviCommit      string   `json:"manvi_commit,omitempty"`
	ProviderName     string   `json:"provider_name,omitempty"`
	EndpointClass    string   `json:"endpoint_class,omitempty" contract:"enum=aws_bedrock|anthropic_api|loopback"`
	ResolvedEndpoint string   `json:"resolved_endpoint,omitempty"`
	ModelsUsed       []string `json:"models_used,omitempty"`
	KeyID            string   `json:"key_id"`
	Signature        string   `json:"signature"`
}

// prAttestationScrubOptions keeps the scrubber off the attestation's own
// digests, signatures and commit ids, beyond the ones it already leaves alone.
// Base64 and hex can look like a credential, and a rewritten one would be signed
// and then match nothing.
func prAttestationScrubOptions() dcredact.StructuredOptions {
	return dcredact.StructuredOptions{
		ExtraAllowFields: []string{"lappi_first_pass_sha256", "prior_record_signature", "prior_head_sha", "manvi_commit"},
	}
}

// prGateDigest is the SHA-256 of a gate report's canonical encoding.
func prGateDigest(r prgate.Report) (string, error) {
	raw, err := json.Marshal(r, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode pr_gate report: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// attestationSigningBytes is the canonical encoding of a with no signature:
// the bytes the signature covers.
func attestationSigningBytes(a PRReviewAttestation) ([]byte, error) {
	a.Signature = ""
	return json.Marshal(a, json.Deterministic(true))
}

// signPRReviewAttestation fills KeyID and Signature.
func signPRReviewAttestation(a *PRReviewAttestation, keyID string, key ed25519.PrivateKey) error {
	if len(key) != ed25519.PrivateKeySize || keyID == "" {
		return errors.New("attestation needs a key id and an ed25519 private key")
	}
	a.KeyID = keyID
	msg, err := attestationSigningBytes(*a)
	if err != nil {
		return err
	}
	a.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(key, msg))
	return nil
}

// VerifyPRReviewAttestation checks a's signature against pub, that it speaks
// for the record whose signature is recordSignature, that gate is the report it
// attests to, that a valid egress redaction layer is signed, and that the key
// is not the fallback ephemeral key (manvi-pr-review-ephemeral). A host posting
// a review checks this before trusting the verdict or the gate outcome.
//
// pub must be a key the host already trusts, pinned out of band: the
// signing_public_key in the same reply proves nothing against whoever could
// rewrite that reply, and a module with no configured key signs with an
// ephemeral one (key id manvi-pr-review-ephemeral) that nothing outside the
// process can vouch for. Local development or test callers that explicitly want
// to verify an ephemeral key may use VerifyPRReviewAttestationWithOptions with
// AllowEphemeralKey: true.
func VerifyPRReviewAttestation(a PRReviewAttestation, recordSignature string, gate prgate.Report, pub ed25519.PublicKey) error {
	return VerifyPRReviewAttestationWithOptions(a, recordSignature, gate, pub, PRReviewAttestationVerifyOptions{})
}

// VerifyPRReviewAttestationWithOptions verifies a like VerifyPRReviewAttestation
// while allowing explicit opt-in overrides such as AllowEphemeralKey for local
// tests.
func VerifyPRReviewAttestationWithOptions(a PRReviewAttestation, recordSignature string, gate prgate.Report, pub ed25519.PublicKey, opts PRReviewAttestationVerifyOptions) error {
	if a.Schema != PRReviewAttestationSchema {
		return fmt.Errorf("attestation schema %q is not %q", a.Schema, PRReviewAttestationSchema)
	}
	if strings.TrimSpace(a.KeyID) == "" {
		return errors.New("attestation has no key_id")
	}
	if a.KeyID == PRReviewEphemeralKeyID && !opts.AllowEphemeralKey {
		return fmt.Errorf("attestation signed with ephemeral key %q is rejected by default; configure a pinned signing key", a.KeyID)
	}
	if a.Redaction != "dcredact" && a.Redaction != "builtin" {
		return fmt.Errorf("attestation redaction layer %q is missing or unsupported", a.Redaction)
	}
	if len(pub) != ed25519.PublicKeySize {
		return errors.New("no ed25519 public key to verify the attestation with")
	}
	if a.RecordSignature == "" || a.RecordSignature != recordSignature {
		return errors.New("the attestation speaks for a different review record")
	}
	digest, err := prGateDigest(gate)
	if err != nil {
		return err
	}
	if digest != a.PRGateSHA256 || gate.Outcome != a.PRGateOutcome {
		return errors.New("the pr_gate report is not the one the attestation was signed over")
	}
	sig, err := base64.StdEncoding.DecodeString(a.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("the attestation signature is not an ed25519 signature")
	}
	msg, err := attestationSigningBytes(a)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, msg, sig) {
		return errors.New("the attestation signature does not verify")
	}
	return nil
}
