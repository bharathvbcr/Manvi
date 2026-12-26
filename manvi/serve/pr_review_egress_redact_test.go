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
