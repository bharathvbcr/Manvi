package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func makeFakeDCRedactForServe(t *testing.T, customToken string, failAfterCalls int) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	pyPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for fake dcredact script")
	}
	stateFile := filepath.Join(t.TempDir(), "calls.count")
	bin := filepath.Join(t.TempDir(), "dcredact")
	script := "#!/bin/sh\nexec " + pyPath + ` -c '
import json, os, sys
state_file = sys.argv[1]
custom_tok = sys.argv[2]
fail_after = int(sys.argv[3])
count = 0
if os.path.exists(state_file):
    with open(state_file, "r") as f:
        count = int(f.read().strip() or "0")
count += 1
with open(state_file, "w") as f:
    f.write(str(count))
if fail_after > 0 and count > fail_after:
    sys.stderr.write("injected dcredact failure\n")
    sys.exit(1)
req = json.loads(sys.stdin.read())
t = req["text"]
out = t.replace(custom_tok, "[REDACTED:custom]") if custom_tok else t
print(json.dumps({
    "ok": True,
    "id": "dcredact",
    "component": "dc-redact",
    "schema_version": 1,
    "redaction_ran": True,
    "text": out,
    "redacted_lines": 1 if out != t else 0,
    "redacted_spans": 1 if out != t else 0,
    "kinds": ["custom"] if out != t else [],
    "input_bytes": len(t.encode("utf-8")),
    "output_bytes": len(out.encode("utf-8")),
}))
' "` + stateFile + `" "` + customToken + `" ` + jsonIntStr(failAfterCalls) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // G306: test stub executable in TempDir
		t.Fatal(err)
	}
	return bin
}

func jsonIntStr(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestPRReviewEgressScrubsAllResultSurfacesAndPersistedRecord(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)

	// Synthetic secrets: standard tokens + a custom token only fake dcredact knows,
	// proving both dcredact and fallback run across every egress field.
	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	ghpTok := "ghp_" + "1234567890abcdefghij1234567890abcdef"
	antKey := "sk-ant-" + "api03-abcdefghijklmnop123456"
	customSecret := "CUSTOM_EGRESS_SECRET_XYZ987654"
	allSecrets := []string{awsKey, ghpTok, antKey, customSecret}

	fakeDCRedact := makeFakeDCRedactForServe(t, customSecret, 0)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	checker := &fakeAutoFixChecker{verdict: devcouncil.VerdictPassed}
	fakeStore := &fakePRReviewStore{}
	srv, _ := startFakeBedrock(t, func(idx int, _ recordedBedrockCall) string {
		if idx < 2 {
			return `{"summary":"Summary leaked ` + awsKey + ` and ` + customSecret + `","findings":[{"id":"bug-1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Finding leaked ` + ghpTok + ` and ` + customSecret + `"}]}`
		}
		// AutoFix patch embeds a comment with a secret token.
		return "--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n package main\n \n-func A() int { return 10 }\n+func A() int { return 42 } // " + antKey + " " + customSecret + "\n"
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:          func() llm.Provider { return fakeBedrockProvider(srv) },
			RedactBinary:        fakeDCRedact,
			RequireRedactBinary: true,
			SigningKeyID:        "egress-test-key",
			SigningKey:          priv,
			Store:               fakeStore,
			NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) {
				return checker, nil
			},
			Devmap: func(context.Context, string) DevmapClient { return &fakeDevmap{} },
			RunVerificationCmd: func(_ context.Context, _ string, _ []string, _ time.Duration) PRVerifyCmdResult {
				return PRVerifyCmdResult{
					ExitCode: 0,
					Output:   "check output leaked " + awsKey + " and " + customSecret,
				}
			},
		},
		noGateRigor: true,
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
		AutoFix:        &PRReviewAutoFixConfig{Enabled: true, IsFork: false},
		RequiredChecks: []PRRequiredCheck{
			{Name: "unit-check", Command: []string{"echo", "ok"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR failed: %+v", rpcErr)
	}
	res := out.(PRReviewResult)

	if res.AutoFix == nil || !res.AutoFix.Verified {
		t.Fatalf("expected verified auto-fix result, got %+v", res.AutoFix)
	}
	if len(res.Comments) == 0 {
		t.Fatalf("expected inline comments, got 0")
	}
	if len(res.ReviewRecord.Findings) == 0 {
		t.Fatalf("expected review record findings, got 0")
	}
	if res.Verification == nil || len(res.Verification.Checks) == 0 {
		t.Fatalf("expected verification checks, got %+v", res.Verification)
	}
	if len(fakeStore.appended) != 1 {
		t.Fatalf("expected 1 persisted review record in dcstore, got %d", len(fakeStore.appended))
	}

	// Verify zero seeded secrets leak in the full JSON result or persisted record.
	fullJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	persistedJSON, err := json.Marshal(fakeStore.appended[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range allSecrets {
		if strings.Contains(string(fullJSON), secret) {
			t.Errorf("PRReviewResult JSON leaked secret %q:\n%s", secret, string(fullJSON))
		}
		if strings.Contains(string(persistedJSON), secret) {
			t.Errorf("persisted dc.ReviewRecord leaked secret %q:\n%s", secret, string(persistedJSON))
		}
	}

	// Verify cryptographic signatures and allowlisted SHAs remain intact after scrubbing.
	signerLine, err := dc.PublicSignerLine("egress-test-key", priv)
	if err != nil {
		t.Fatalf("PublicSignerLine: %v", err)
	}
	signerRoot := t.TempDir()
	signerDir := filepath.Join(signerRoot, ".devcouncil")
	if err := os.MkdirAll(signerDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(signerDir, "review_signers.json"), []byte(`{"signers":[`+signerLine+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signers, err := dc.LoadReviewSigners(signerRoot)
	if err != nil {
		t.Fatalf("LoadReviewSigners: %v", err)
	}
	if err := res.ReviewRecord.VerifySignature(signers); err != nil {
		t.Fatalf("ReviewRecord signature invalid after egress scrubbing: %v", err)
	}
	if err := fakeStore.appended[0].VerifySignature(signers); err != nil {
		t.Fatalf("persisted ReviewRecord signature invalid: %v", err)
	}
	if res.Attestation == nil || res.PRGate == nil {
		t.Fatal("expected non-nil Attestation and PRGate")
	}
	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
		t.Fatalf("Attestation signature invalid after egress scrubbing: %v", err)
	}
	if res.ReviewedHeadSHA != head1SHA || res.Attestation.BaseSHA != baseSHA || res.Attestation.HeadSHA != head1SHA {
		t.Fatalf("allowlisted SHAs altered: reviewed=%q base=%q head=%q", res.ReviewedHeadSHA, res.Attestation.BaseSHA, res.Attestation.HeadSHA)
	}
}

func TestPRReviewEgressFailsClosedWhenDCRedactErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	ghpTok := "ghp_" + "1234567890abcdefghij1234567890abcdef"

	// Fail on the 3rd dcredact call: the 2 reviewer LLM prompt redactions succeed,
	// and then egress scrubbing of dc.ReviewRecord fails closed before signing/persistence.
	flakyDCRedact := makeFakeDCRedactForServe(t, "", 2)
	fakeStore := &fakePRReviewStore{}
	srv, _ := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		return `{"summary":"Summary with ` + ghpTok + `","findings":[{"id":"bug-1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Secret ` + ghpTok + `"}]}`
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:          func() llm.Provider { return fakeBedrockProvider(srv) },
			RedactBinary:        flakyDCRedact,
			RequireRedactBinary: true,
			Store:               fakeStore,
			Devmap:              func(context.Context, string) DevmapClient { return &fakeDevmap{} },
		},
		noGateRigor: true,
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
	if rpcErr == nil {
		t.Fatal("expected handleReviewPR to fail closed when dcredact errors during egress scrubbing")
	}
	if len(fakeStore.appended) != 0 {
		t.Fatalf("must not persist unredacted ReviewRecord to dcstore on scrubber error, got %d record(s)", len(fakeStore.appended))
	}
	// Ensure dc.ReviewRecord import is referenced cleanly.
	_ = dc.VerdictPassed
}

type secretLappiTriager struct {
	outcome lappi.PRTriageOutcome
}

func (s *secretLappiTriager) AskPRTriage(_ context.Context, _ lappi.Request) lappi.PRTriageOutcome {
	return s.outcome
}

// TestPRReviewEgressScrubsAttestationInputsBeforeSigning verifies that secrets
// present in PRGate.Findings, Degraded, UnanchoredFindings, and LappiFirstPass
// are redacted BEFORE computing prGateDigest, lappiFirstPassDigest, and signing
// PRReviewAttestation, so post-signing egress scrubbing never mutates signed
// fields or breaks VerifyPRReviewAttestation.
func TestPRReviewEgressScrubsAttestationInputsBeforeSigning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	repoDir, baseSHA, head1SHA, _ := makeTestGitRepo(t)

	awsKey := "AKIA" + "IOSFODNN7EXAMPLE"
	ghpTok := "ghp_" + "1234567890abcdefghij1234567890abcdef"
	antKey := "sk-ant-" + "api03-abcdefghijklmnop123456"
	customTok := "CUSTOM_ATTEST_" + "TOKEN_XYZ123456"
	allSecrets := []string{awsKey, ghpTok, antKey, customTok}

	// Commit a malformed .devcouncil/review_learnings.yaml at the base commit
	// whose parse error embeds a secret into PRReviewResult.Degraded.
	gitIn(t, repoDir, "checkout", baseSHA)
	learningsPath := filepath.Join(repoDir, ".devcouncil", "review_learnings.yaml")
	if err := os.MkdirAll(filepath.Dir(learningsPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(learningsPath, []byte("schema: bad-"+ghpTok+"-"+customTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repoDir, "add", ".devcouncil/review_learnings.yaml")
	gitIn(t, repoDir, "commit", "-m", "add malformed learnings with secret")
	newBaseSHA := gitIn(t, repoDir, "rev-parse", "HEAD")

	// Cherry-pick head1SHA onto newBaseSHA so merge-base is newBaseSHA.
	gitIn(t, repoDir, "cherry-pick", head1SHA)
	newHeadSHA := gitIn(t, repoDir, "rev-parse", "HEAD")

	// Seed a secret into PRGate.Findings via a SARIF input file.
	sarifPath := filepath.Join(t.TempDir(), "gate.sarif")
	sarifPayload := `{
  "version": "2.1.0",
  "runs": [{
    "tool": {"driver": {"name": "Semgrep-` + customTok + `"}},
    "results": [{
      "ruleId": "sec.rule.` + awsKey + `",
      "level": "warning",
      "message": {"text": "finding"},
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

	fakeDCRedact := makeFakeDCRedactForServe(t, customTok, 0)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	// Return one unanchored finding (nonexistent file path) so UnanchoredFindings
	// is populated and bound inside PRReviewAttestation.
	srv, _ := startFakeBedrock(t, func(_ int, _ recordedBedrockCall) string {
		return `{"summary":"Summary ` + awsKey + `","findings":[{"id":"unanchored-1","severity":"major","path":"nonexistent_` + customTok + `.go","line":99,"quote":"missing line","summary":"Unanchored finding ` + ghpTok + `"}]}`
	})

	triager := &secretLappiTriager{
		outcome: lappi.PRTriageOutcome{
			Reading:  lappi.ModelAnswered,
			Decision: lappi.PRTriageDecisionEscalate,
			Escalate: true,
			Reason:   "lappi escalation leaked " + antKey + " and " + customTok,
			Backend:  "lappi-" + awsKey,
			Latency:  12 * time.Millisecond,
		},
	}

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:          func() llm.Provider { return fakeBedrockProvider(srv) },
			LappiTriage:         triager,
			RedactBinary:        fakeDCRedact,
			RequireRedactBinary: true,
			SigningKeyID:        "attest-egress-key",
			SigningKey:          priv,
			Devmap:              func(context.Context, string) DevmapClient { return &fakeDevmap{} },
		},
		noGateRigor: true,
	}

	paramsRaw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repoDir,
		BaseSHA:        newBaseSHA,
		HeadSHA:        newHeadSHA,
		Repository:     "owner/repo-" + customTok,
		PullNumber:     42,
		SARIFInputs:    []string{sarifPath},
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	out, rpcErr := mod.handleReviewPR(t.Context(), paramsRaw)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR failed: %+v", rpcErr)
	}
	res, ok := out.(PRReviewResult)
	if !ok {
		t.Fatalf("expected PRReviewResult, got %T", out)
	}

	if res.Attestation == nil || res.PRGate == nil || res.LappiFirstPass == nil || res.Verdict == nil {
		t.Fatalf("expected non-nil Attestation, PRGate, LappiFirstPass, and Verdict")
	}
	if len(res.PRGate.Findings) == 0 {
		t.Fatalf("expected PRGate.Findings to be populated from SARIF input")
	}
	if len(res.Degraded) == 0 {
		t.Fatalf("expected Degraded to be populated from malformed learnings file")
	}
	if len(res.UnanchoredFindings) == 0 {
		t.Fatalf("expected UnanchoredFindings to be populated")
	}

	// Zero secret leakage across the entire serialized PRReviewResult.
	fullJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range allSecrets {
		if strings.Contains(string(fullJSON), secret) {
			t.Errorf("PRReviewResult JSON leaked secret %q:\n%s", secret, string(fullJSON))
		}
	}

	// Attestation signature and PRGateSHA256 must verify against the scrubbed result.
	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
		t.Fatalf("VerifyPRReviewAttestation failed after scrubbing attestation inputs: %v", err)
	}

	// LappiFirstPassSHA256 must match the scrubbed LappiFirstPass telemetry.
	wantLappiDigest, err := lappiFirstPassDigest(res.LappiFirstPass)
	if err != nil {
		t.Fatalf("lappiFirstPassDigest: %v", err)
	}
	if res.Attestation.LappiFirstPassSHA256 == "" || res.Attestation.LappiFirstPassSHA256 != wantLappiDigest {
		t.Fatalf("LappiFirstPassSHA256 mismatch: got %q, want %q", res.Attestation.LappiFirstPassSHA256, wantLappiDigest)
	}

	// Scrubbed result fields must remain identical to the values bound inside Attestation.
	resDegradedJSON, _ := json.Marshal(res.Degraded)
	attDegradedJSON, _ := json.Marshal(res.Attestation.Degraded)
	if string(resDegradedJSON) != string(attDegradedJSON) {
		t.Fatalf("Degraded mismatch between result and attestation:\nres=%s\natt=%s", resDegradedJSON, attDegradedJSON)
	}
	resVerdictJSON, _ := json.Marshal(res.Verdict)
	attVerdictJSON, _ := json.Marshal(&res.Attestation.Verdict)
	if string(resVerdictJSON) != string(attVerdictJSON) {
		t.Fatalf("Verdict mismatch between result and attestation:\nres=%s\natt=%s", resVerdictJSON, attVerdictJSON)
	}
	resUnanchoredJSON, _ := json.Marshal(res.UnanchoredFindings)
	attUnanchoredJSON, _ := json.Marshal(res.Attestation.UnanchoredFindings)
	if string(resUnanchoredJSON) != string(attUnanchoredJSON) {
		t.Fatalf("UnanchoredFindings mismatch between result and attestation:\nres=%s\natt=%s", resUnanchoredJSON, attUnanchoredJSON)
	}
}

// The digests and signatures an attestation binds are text a scrubber may take
// for a credential. Every one of them must come through as it was.
func TestAttestationScrubKeepsItsBindings(t *testing.T) {
	const marked = "QUtJQUlPU0ZPRE5ON0VYQU1QTEU"
	scrubber := &dcredact.Scrubber{Client: dcredact.New(makeFakeDCRedactForServe(t, marked, 0)), RequireBinary: true}
	att := PRReviewAttestation{
		RecordSignature:      marked,
		PRGateSHA256:         marked,
		LearningsSHA256:      marked,
		LappiFirstPassSHA256: marked,
		PriorRecordSignature: marked,
		UnanchoredFindings:   []string{"leaked " + marked},
	}
	if err := scrubber.ScrubStructured(t.Context(), &att, prAttestationScrubOptions()); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{
		"record_signature": att.RecordSignature, "pr_gate_sha256": att.PRGateSHA256,
		"learnings_sha256": att.LearningsSHA256, "lappi_first_pass_sha256": att.LappiFirstPassSHA256,
		"prior_record_signature": att.PriorRecordSignature,
	} {
		if got != marked {
			t.Errorf("%s was rewritten to %q", name, got)
		}
	}
	if strings.Contains(att.UnanchoredFindings[0], marked) {
		t.Errorf("prose was not scrubbed: %q", att.UnanchoredFindings)
	}
}
