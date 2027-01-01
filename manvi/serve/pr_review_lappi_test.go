package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

type mockLappiTriager struct {
	calls    atomic.Int32
	lastReq  lappi.Request
	callback func(ctx context.Context, req lappi.Request) lappi.PRTriageOutcome
}

func (m *mockLappiTriager) AskPRTriage(ctx context.Context, req lappi.Request) lappi.PRTriageOutcome {
	m.calls.Add(1)
	m.lastReq = req
	if m.callback != nil {
		return m.callback(ctx, req)
	}
	return lappi.PRTriageOutcome{
		Reading:  lappi.ModelAnswered,
		Decision: lappi.PRTriageDecisionPass,
		Pass:     true,
		Escalate: false,
		Backend:  "qd-metal/lappi-pr-test",
		Score:    0.95,
		Latency:  12 * time.Millisecond,
	}
}

type failOnceCredentialCleaner struct {
	failFirst atomic.Bool
	secret    string
}

func (c *failOnceCredentialCleaner) Clean(s string) string {
	if c.failFirst.Swap(false) {
		return credentials.Withheld
	}
	if c.secret != "" {
		return strings.ReplaceAll(s, c.secret, "[REDACTED_CRED]")
	}
	return s
}

func newFakeBedrockModule(t *testing.T, reply string, triager PRLappiTriager) (*PRReviewModule, *[]recordedBedrockCall) {
	t.Helper()
	srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string {
		return reply
	})
	return &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
			LappiTriage:           triager,
			AllowBuiltinRedaction: true,
		},
		noGateRigor: true,
	}, calls
}

func TestPRReviewLappiFastPassSkipsPersonasAndSignsAttestation(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	triager := &mockLappiTriager{}
	dm := &countingPRDevmapClient{
		blastJSON: blastFixture{root: repoDir, since: base, head: head, complete: true}.json(t),
	}
	mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
	mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
	mod.Deps.SigningKeyID = "lappi-test-key"
	mod.Deps.SigningKey = priv

	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath:      repoDir,
		BaseSHA:           base,
		HeadSHA:           head,
		Repository:        "owner/repo",
		PullNumber:        7,
		Title:             "Clean tweak",
		DisableDevCouncil: true,
		EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
		BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
	})
	if rpcErr != nil {
		t.Fatalf("RunPRReview error: %+v", rpcErr)
	}
	if triager.calls.Load() != 1 {
		t.Fatalf("LappiTriage calls = %d, want 1", triager.calls.Load())
	}
	if len(*calls) != 0 {
		t.Fatalf("LLM calls = %d, want 0 when Lappi-PR fast-passes", len(*calls))
	}
	if !res.OK {
		t.Fatalf("res.OK = false, want true on Lappi-PR fast-pass")
	}
	if res.LappiFirstPass == nil {
		t.Fatalf("res.LappiFirstPass is nil")
	}
	if res.LappiFirstPass.Status != PRLappiStatusPassed ||
		res.LappiFirstPass.Decision != lappi.PRTriageDecisionPass ||
		res.LappiFirstPass.Escalated ||
		res.LappiFirstPass.Reading != lappi.ModelAnswered.String() {
		t.Fatalf("unexpected LappiFirstPass: %+v", res.LappiFirstPass)
	}
	if res.LappiFirstPass.MissedFinding != nil {
		t.Fatalf("MissedFinding should be nil when full review did not run, got %v", *res.LappiFirstPass.MissedFinding)
	}
	if res.Attestation == nil || res.PRGate == nil {
		t.Fatalf("expected attestation and pr_gate")
	}
	if res.Attestation.LappiFirstPassStatus != PRLappiStatusPassed || res.Attestation.LappiFirstPassSHA256 == "" {
		t.Fatalf("attestation missing LappiFirstPass binding: %+v", res.Attestation)
	}
	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
		t.Fatalf("VerifyPRReviewAttestation failed: %v", err)
	}
}

func TestPRReviewLappiRedactsBeforeEgressAndFailsClosedOnRedactionError(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	write("main.go", "package main\nfunc F() string { return \"\" }\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-qm", "base")
	base := gitIn(t, dir, "rev-parse", "HEAD")

	rawSecret := "AKIAIOSFODNN7EXAMPLE"
	credSecret := "SUPER-SECRET-PROCESS-TOKEN-987654321"
	write("main.go", "package main\nfunc F() string { return \""+rawSecret+"-"+credSecret+"\" }\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-qm", "head")
	head := gitIn(t, dir, "rev-parse", "HEAD")

	t.Run("redacts_secrets_before_calling_lappi", func(t *testing.T) {
		triager := &mockLappiTriager{}
		cleaner := &failOnceCredentialCleaner{secret: credSecret}
		dm := &countingPRDevmapClient{
			blastJSON: blastFixture{root: dir, since: base, head: head, complete: true}.json(t),
		}
		mod, _ := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
		mod.Deps.CredentialsScrubber = cleaner
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      dir,
			BaseSHA:           base,
			HeadSHA:           head,
			Title:             "Fix with " + credSecret,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if triager.calls.Load() != 1 {
			t.Fatalf("expected 1 Lappi call, got %d (LappiFirstPass=%+v)", triager.calls.Load(), res.LappiFirstPass)
		}
		decoded, err := base64.StdEncoding.DecodeString(triager.lastReq.ContextB64)
		if err != nil {
			t.Fatalf("decode context_b64: %v", err)
		}
		body := string(decoded)
		if strings.Contains(body, rawSecret) {
			t.Fatalf("raw AWS key leaked to Lappi-PR:\n%s", body)
		}
		if strings.Contains(body, credSecret) {
			t.Fatalf("raw process credential leaked to Lappi-PR:\n%s", body)
		}
	})

	t.Run("redaction_error_never_calls_lappi_and_escalates", func(t *testing.T) {
		triager := &mockLappiTriager{}
		cleaner := &failOnceCredentialCleaner{secret: credSecret}
		cleaner.failFirst.Store(true)
		dm := &countingPRDevmapClient{
			blastJSON: blastFixture{root: dir, since: base, head: head, complete: true}.json(t),
		}
		mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
		mod.Deps.CredentialsScrubber = cleaner
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      dir,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if triager.calls.Load() != 0 {
			t.Fatalf("LappiTriage was called %d times despite redaction failure", triager.calls.Load())
		}
		if len(*calls) < 2 {
			t.Fatalf("expected escalation to full LLM review on redaction error, got %d calls", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || !strings.Contains(res.LappiFirstPass.EscalationReason, "redaction_error") {
			t.Fatalf("unexpected LappiFirstPass: %+v", res.LappiFirstPass)
		}
	})
}

func TestPRReviewLappiFailClosedEscalationCases(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)

	cases := []struct {
		name       string
		outcome    lappi.PRTriageOutcome
		wantReason string
	}{
		{
			name: "timeout",
			outcome: lappi.PRTriageOutcome{
				Reading:  lappi.Unavailable,
				Decision: lappi.PRTriageDecisionEscalate,
				Escalate: true,
				Reason:   "unavailable:deadline",
			},
			wantReason: "unavailable:deadline",
		},
		{
			name: "refusal_calibration_entry_missing",
			outcome: lappi.PRTriageOutcome{
				Reading:  lappi.RequestRefused,
				Decision: lappi.PRTriageDecisionEscalate,
				Escalate: true,
				Reason:   "request_refused:calibration_entry_missing",
			},
			wantReason: "request_refused:calibration_entry_missing",
		},
		{
			name: "abstention",
			outcome: lappi.PRTriageOutcome{
				Reading:  lappi.ModelAbstained,
				Decision: lappi.PRTriageDecisionEscalate,
				Escalate: true,
				Reason:   "model_abstained",
			},
			wantReason: "model_abstained",
		},
		{
			name: "socket_error",
			outcome: lappi.PRTriageOutcome{
				Reading:  lappi.Unavailable,
				Decision: lappi.PRTriageDecisionEscalate,
				Escalate: true,
				Reason:   "unavailable:socket_not_found",
			},
			wantReason: "unavailable:socket_not_found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			triager := &mockLappiTriager{
				callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome {
					return tc.outcome
				},
			}
			dm := &countingPRDevmapClient{
				blastJSON: blastFixture{root: repoDir, since: base, head: head, complete: true}.json(t),
			}
			mod, calls := newFakeBedrockModule(t, `{"summary":"full review","findings":[]}`, triager)
			mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
			res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
				CheckoutPath:      repoDir,
				BaseSHA:           base,
				HeadSHA:           head,
				DisableDevCouncil: true,
				EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
				BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			})
			if rpcErr != nil {
				t.Fatalf("RunPRReview error: %+v", rpcErr)
			}
			if len(*calls) < 2 {
				t.Fatalf("LLM calls = %d, want >= 2 on escalation", len(*calls))
			}
			if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated || res.LappiFirstPass.Status != PRLappiStatusEscalated {
				t.Fatalf("expected escalated LappiFirstPass, got %+v", res.LappiFirstPass)
			}
			if res.LappiFirstPass.EscalationReason != tc.wantReason {
				t.Fatalf("EscalationReason = %q, want %q", res.LappiFirstPass.EscalationReason, tc.wantReason)
			}
		})
	}

	t.Run("truncated_or_omitted_diff_escalates", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		write := func(name, body string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
		write("main.go", "package main\n")
		gitIn(t, dir, "add", ".")
		gitIn(t, dir, "commit", "-qm", "base")
		b := gitIn(t, dir, "rev-parse", "HEAD")

		write("main.go", "package main\nfunc A() {}\n")
		write(".env", "SECRET=1\n")
		gitIn(t, dir, "add", ".")
		gitIn(t, dir, "commit", "-qm", "head")
		h := gitIn(t, dir, "rev-parse", "HEAD")

		triager := &mockLappiTriager{} // would return pass if asked
		mod, calls := newFakeBedrockModule(t, `{"summary":"full review","findings":[]}`, triager)
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      dir,
			BaseSHA:           b,
			HeadSHA:           h,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(res.FilesOmitted) == 0 {
			t.Fatalf("expected FilesOmitted to be non-empty for .env secret path")
		}
		if len(*calls) < 2 {
			t.Fatalf("LLM calls = %d, want >= 2 when FilesOmitted is non-empty", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Escalated {
			t.Fatalf("expected escalation when files omitted, got %+v", res.LappiFirstPass)
		}
	})
}

func TestPRReviewLappiDisableAndShadowMissRate(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)

	t.Run("disable_lappi_suppresses_calls_and_marks_skipped", func(t *testing.T) {
		triager := &mockLappiTriager{}
		mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableLappi:      true,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if triager.calls.Load() != 0 {
			t.Fatalf("LappiTriage called %d times with DisableLappi=true", triager.calls.Load())
		}
		if len(*calls) < 2 {
			t.Fatalf("LLM calls = %d, want >= 2 when Lappi is disabled", len(*calls))
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.Status != PRLappiStatusSkipped || !strings.Contains(res.LappiFirstPass.EscalationReason, "--no-lappi") {
			t.Fatalf("unexpected LappiFirstPass: %+v", res.LappiFirstPass)
		}
	})

	t.Run("shadow_mode_records_miss_when_full_review_flags_finding", func(t *testing.T) {
		triager := &mockLappiTriager{} // returns pass
		mod, calls := newFakeBedrockModule(t, `{"summary":"bug found","findings":[{"id":"f1","severity":"major","category":"correctness","confidence":"high","path":"main.go","line":3,"quote":"func Foo() int { return 2 }","summary":"wrong return value"}]}`, triager)
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			LappiShadow:       true,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if triager.calls.Load() != 1 {
			t.Fatalf("LappiTriage calls = %d, want 1 in shadow mode", triager.calls.Load())
		}
		if len(*calls) < 2 {
			t.Fatalf("LLM calls = %d, want >= 2 in shadow mode", len(*calls))
		}
		if res.LappiFirstPass == nil {
			t.Fatalf("LappiFirstPass is nil")
		}
		if !res.LappiFirstPass.Shadow || res.LappiFirstPass.Decision != lappi.PRTriageDecisionPass {
			t.Fatalf("unexpected shadow LappiFirstPass: %+v", res.LappiFirstPass)
		}
		if res.LappiFirstPass.MissedFinding == nil || !*res.LappiFirstPass.MissedFinding {
			t.Fatalf("expected MissedFinding=true when Lappi-PR passed a diff full review flagged, got %+v", res.LappiFirstPass)
		}
		if res.LappiFirstPass.FullReviewFindings == 0 {
			t.Fatalf("expected FullReviewFindings > 0, got %+v", res.LappiFirstPass)
		}
	})

	t.Run("shadow_mode_records_no_miss_when_full_review_clean", func(t *testing.T) {
		triager := &mockLappiTriager{} // returns pass
		mod, calls := newFakeBedrockModule(t, `{"summary":"clean","findings":[]}`, triager)
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			LappiShadow:       true,
			DisableDevCouncil: true,
			EgressConsent:     &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if len(*calls) < 2 {
			t.Fatalf("LLM calls = %d, want >= 2 in shadow mode", len(*calls))
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.MissedFinding == nil || *res.LappiFirstPass.MissedFinding {
			t.Fatalf("expected MissedFinding=false when full review found 0 findings, got %+v", res.LappiFirstPass)
		}
	})

	t.Run("shadow_mode_records_miss_when_pr_gate_reports_blocking_finding", func(t *testing.T) {
		sarifPath := filepath.Join(t.TempDir(), "semgrep.sarif")
		sarif := `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"Semgrep"}},"results":[{"ruleId":"go.sqli","level":"error","message":{"text":"blocking finding"},"locations":[{"physicalLocation":{"artifactLocation":{"uri":"main.go"},"region":{"startLine":3}}}]}]}]}`
		if err := os.WriteFile(sarifPath, []byte(sarif), 0o600); err != nil {
			t.Fatal(err)
		}

		triager := &mockLappiTriager{} // returns pass
		mod, calls := newFakeBedrockModule(t, `{"summary":"clean","findings":[]}`, triager)
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        base,
			HeadSHA:        head,
			LappiShadow:    true,
			SARIFInputs:    []string{sarifPath},
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if res.PRGate == nil || res.PRGate.Summary.BlockingFindings == 0 || !prGateHasBlockers(*res.PRGate) {
			t.Fatalf("expected pr_gate blocking finding, got %+v", res.PRGate)
		}
		if triager.calls.Load() != 1 {
			t.Fatalf("LappiTriage calls = %d, want 1 in shadow mode", triager.calls.Load())
		}
		if len(*calls) < 2 {
			t.Fatalf("LLM calls = %d, want >= 2 in shadow mode", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Shadow || res.LappiFirstPass.Decision != lappi.PRTriageDecisionPass {
			t.Fatalf("unexpected shadow LappiFirstPass: %+v", res.LappiFirstPass)
		}
		if res.LappiFirstPass.FullReviewFindings != 0 {
			t.Fatalf("FullReviewFindings = %d, want 0", res.LappiFirstPass.FullReviewFindings)
		}
		if res.LappiFirstPass.MissedFinding == nil || !*res.LappiFirstPass.MissedFinding {
			t.Fatalf("expected MissedFinding=true when pr_gate has blocking findings, got %+v", res.LappiFirstPass)
		}
	})

	t.Run("shadow_mode_records_miss_when_verification_check_fails", func(t *testing.T) {
		triager := &mockLappiTriager{} // returns pass
		mod, calls := newFakeBedrockModule(t, `{"summary":"clean","findings":[]}`, triager)
		mod.Deps.RunVerificationCmd = func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: "FAIL", Err: errors.New("exit status 1")}
		}
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:   repoDir,
			BaseSHA:        base,
			HeadSHA:        head,
			LappiShadow:    true,
			RequiredChecks: []PRRequiredCheck{{Name: "unit_tests", Command: []string{"go", "test", "./..."}}},
			EgressConsent:  &PRReviewEgressConsent{Approved: true, Provider: PRReviewEndpointAWSBedrock},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("RunPRReview error: %+v", rpcErr)
		}
		if res.Verification == nil || !prVerificationHasFailure(*res.Verification) {
			t.Fatalf("expected failed verification check, got %+v", res.Verification)
		}
		if res.Verdict.Recommendation != PRVerdictChangesRequired {
			t.Fatalf("Verdict = %q, want %q", res.Verdict.Recommendation, PRVerdictChangesRequired)
		}
		if triager.calls.Load() != 1 {
			t.Fatalf("LappiTriage calls = %d, want 1 in shadow mode", triager.calls.Load())
		}
		if len(*calls) < 2 {
			t.Fatalf("LLM calls = %d, want >= 2 in shadow mode", len(*calls))
		}
		if res.LappiFirstPass == nil || !res.LappiFirstPass.Shadow || res.LappiFirstPass.Decision != lappi.PRTriageDecisionPass {
			t.Fatalf("unexpected shadow LappiFirstPass: %+v", res.LappiFirstPass)
		}
		if res.LappiFirstPass.FullReviewFindings != 0 {
			t.Fatalf("FullReviewFindings = %d, want 0", res.LappiFirstPass.FullReviewFindings)
		}
		if res.LappiFirstPass.MissedFinding == nil || !*res.LappiFirstPass.MissedFinding {
			t.Fatalf("expected MissedFinding=true when verification check fails, got %+v", res.LappiFirstPass)
		}
	})
}

func TestFinalizeLappiMissRate(t *testing.T) {
	t.Run("preserves_nil_when_skipped_or_not_run", func(t *testing.T) {
		for _, status := range []string{PRLappiStatusSkipped, PRLappiStatusNotRun} {
			fp := &PRLappiFirstPass{Status: status, Decision: lappi.PRTriageDecisionPass}
			finalizeLappiMissRate(fp, 0, true)
			if fp.MissedFinding != nil {
				t.Fatalf("status=%s: MissedFinding = %v, want nil", status, *fp.MissedFinding)
			}
		}
	})

	t.Run("counts_deterministic_blockers_without_inflating_full_review_findings", func(t *testing.T) {
		fp := &PRLappiFirstPass{Status: PRLappiStatusPassed, Decision: lappi.PRTriageDecisionPass}
		finalizeLappiMissRate(fp, 0, true)
		if fp.FullReviewFindings != 0 {
			t.Fatalf("FullReviewFindings = %d, want 0", fp.FullReviewFindings)
		}
		if fp.MissedFinding == nil || !*fp.MissedFinding {
			t.Fatalf("MissedFinding = %v, want true", fp.MissedFinding)
		}
	})

	t.Run("clean_pass_with_zero_blockers_is_not_a_miss", func(t *testing.T) {
		fp := &PRLappiFirstPass{Status: PRLappiStatusPassed, Decision: lappi.PRTriageDecisionPass}
		finalizeLappiMissRate(fp, 0, false)
		if fp.MissedFinding == nil || *fp.MissedFinding {
			t.Fatalf("MissedFinding = %v, want false", fp.MissedFinding)
		}
	})

	t.Run("escalate_decision_with_blockers_is_not_a_miss", func(t *testing.T) {
		fp := &PRLappiFirstPass{Status: PRLappiStatusEscalated, Decision: lappi.PRTriageDecisionEscalate}
		finalizeLappiMissRate(fp, 0, true)
		if fp.MissedFinding == nil || *fp.MissedFinding {
			t.Fatalf("MissedFinding = %v, want false", fp.MissedFinding)
		}
	})
}

type countingPRDevmapClient struct {
	blastJSON    string
	blastCalls   atomic.Int32
	contextCalls atomic.Int32
}

func (c *countingPRDevmapClient) Status(context.Context) (*devmap.Status, error) {
	return &devmap.Status{
		DBPath:       "/tmp/wt/.devmap/devmap.sqlite",
		GenerationID: 1,
		IsFresh:      true,
	}, nil
}

func (c *countingPRDevmapClient) Advanced(_ context.Context, _ devmap.AdvancedQuery) (devmap.AdvancedResult, error) {
	c.contextCalls.Add(1)
	return devmap.AdvancedResult{Data: json.RawMessage(`{}`)}, nil
}

func (c *countingPRDevmapClient) Extended(_ context.Context, q devmapext.Query) (devmap.AdvancedResult, error) {
	if q.Kind == devmapext.QueryBlast {
		c.blastCalls.Add(1)
		return devmap.AdvancedResult{
			Data:  json.RawMessage(c.blastJSON),
			Index: &devmap.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 1, IsFresh: true},
		}, nil
	}
	c.contextCalls.Add(1)
	return devmap.AdvancedResult{Data: json.RawMessage(`{}`)}, nil
}

func TestPRReviewLappiFastPassSkipsEgressConsentAndBuildPRContext(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)

	t.Run("fast_pass_succeeds_without_egress_consent_and_runs_zero_context_queries", func(t *testing.T) {
		triager := &mockLappiTriager{}
		dm := &countingPRDevmapClient{
			blastJSON: blastFixture{root: repoDir, since: base, head: head, complete: true}.json(t),
		}
		mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }

		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			Repository:        "owner/repo",
			PullNumber:        99,
			Title:             "Safe change",
			DisableDevCouncil: true,
			// Intentionally omit EgressConsent on non-loopback aws_bedrock provider.
			EgressConsent:  nil,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("expected fast-pass to succeed without egress_consent, got error: %+v", rpcErr)
		}
		if !res.OK {
			t.Fatalf("res.OK = false, want true")
		}
		if triager.calls.Load() != 1 {
			t.Fatalf("LappiTriage calls = %d, want 1", triager.calls.Load())
		}
		if len(*calls) != 0 {
			t.Fatalf("LLM calls = %d, want 0 on fast-pass", len(*calls))
		}
		if dm.blastCalls.Load() == 0 {
			t.Fatalf("expected DevMap blast to run in Phase 1, got 0 calls")
		}
		if dm.contextCalls.Load() != 0 {
			t.Fatalf("buildPRContext DevMap calls = %d, want 0 on fast-pass", dm.contextCalls.Load())
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.Status != PRLappiStatusPassed || res.LappiFirstPass.Escalated {
			t.Fatalf("unexpected LappiFirstPass: %+v", res.LappiFirstPass)
		}
	})

	t.Run("escalated_review_still_requires_egress_consent", func(t *testing.T) {
		triager := &mockLappiTriager{
			callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome {
				return lappi.PRTriageOutcome{
					Reading:  lappi.ModelAnswered,
					Decision: lappi.PRTriageDecisionEscalate,
					Escalate: true,
					Reason:   "model_escalated",
				}
			},
		}
		mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		_, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			DisableDevCouncil: true,
			EgressConsent:     nil,
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr == nil {
			t.Fatal("expected refusal when escalated review lacks egress_consent on aws_bedrock")
		}
		if !strings.Contains(rpcErr.Message, "egress_consent") {
			t.Fatalf("expected egress_consent error, got: %s", rpcErr.Message)
		}
		if len(*calls) != 0 {
			t.Fatalf("LLM calls = %d, want 0 when egress_consent is refused", len(*calls))
		}
	})
}

func TestPRReviewLappiFailClosedPreconditions(t *testing.T) {
	cleanDiff := prDiffScope{
		DiffText: "diff --git a/main.go b/main.go\n@@ -1 +1 @@\n-a\n+b\n",
		Impact: prImpactView{
			report: PRDevMapImpact{
				Status:   PRDevMapImpactUsed,
				Complete: true,
			},
		},
	}
	cleanGate := prgate.Report{Outcome: prgate.OutcomeSuccess}
	cleanVerify := PRReviewVerification{
		Checks: []PRVerificationCheck{{Name: "diff_coverage", Kind: PRCheckKindCoverage, Status: PRCheckPassed}},
	}
	localScrubber, err := (&PRReviewModule{Deps: PRReviewDeps{AllowBuiltinRedaction: true}}).resolvePRReviewScrubber(t.TempDir(), PRReviewEndpointLoopback)
	if err != nil {
		t.Fatalf("resolvePRReviewScrubber: %v", err)
	}
	egress := &redact.Provider{DCRedact: localScrubber}

	cases := []struct {
		name       string
		diffScope  prDiffScope
		gate       prgate.Report
		verify     PRReviewVerification
		wantReason string
	}{
		{
			name:       "pr_gate_blocking_failure",
			diffScope:  cleanDiff,
			gate:       prgate.Report{Outcome: prgate.OutcomeFailure, Summary: prgate.SummaryCounts{BlockingFindings: 1}},
			verify:     cleanVerify,
			wantReason: "pr_gate_blocking_failure",
		},
		{
			name:       "pr_gate_error",
			diffScope:  cleanDiff,
			gate:       prgate.Report{Outcome: prgate.OutcomeError},
			verify:     cleanVerify,
			wantReason: "pr_gate_error",
		},
		{
			name:       "pr_gate_degraded",
			diffScope:  cleanDiff,
			gate:       prgate.Report{Outcome: prgate.OutcomeSuccess, Degraded: []prgate.DegradedItem{{Code: "blast_unavailable"}}},
			verify:     cleanVerify,
			wantReason: "pr_gate_degraded",
		},
		{
			name:       "sensitive_paths_touched",
			diffScope:  cleanDiff,
			gate:       prgate.Report{Outcome: prgate.OutcomeSuccess, SensitivePaths: []string{".github/workflows/ci.yml"}},
			verify:     cleanVerify,
			wantReason: "sensitive_paths_changed",
		},
		{
			name:       "dependency_paths_touched",
			diffScope:  cleanDiff,
			gate:       prgate.Report{Outcome: prgate.OutcomeSuccess, DependencyPaths: []string{"go.sum"}},
			verify:     cleanVerify,
			wantReason: "dependency_paths_changed",
		},
		{
			name:      "verification_check_failed",
			diffScope: cleanDiff,
			gate:      cleanGate,
			verify: PRReviewVerification{
				Checks: []PRVerificationCheck{{Name: "unit_tests", Kind: PRCheckKindRequiredCheck, Status: PRCheckFailed}},
			},
			wantReason: "verification_check_failed",
		},
		{
			name: "devmap_blast_failed",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact:   prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactFailed, Reason: "boom"}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_blast_skipped",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact:   prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactSkipped, Reason: "stale index"}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_blast_not_configured",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact:   prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactNotConfigured, Reason: "no DevMap client"}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_blast_not_complete",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact:   prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: false}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_blast_completeness_envelope_incomplete",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact: prImpactView{report: PRDevMapImpact{
					Status:               PRDevMapImpactUsed,
					Complete:             true,
					CompletenessEnvelope: &devmap.DevMapCompletenessEnvelope{Complete: false, DegradedReasons: []string{"partial"}},
				}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_blast_unattributed",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact:   prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: true, Unattributed: 2}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_blast_coverage_gaps",
			diffScope: prDiffScope{
				DiffText: cleanDiff.DiffText,
				Impact:   prImpactView{report: PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: true, CoverageGaps: []string{"low-confidence callers"}}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "files_omitted",
			diffScope: prDiffScope{
				DiffText:     cleanDiff.DiffText,
				Impact:       cleanDiff.Impact,
				FilesOmitted: []PRFileOmission{{Path: "big.go", Reason: "budget"}},
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "files_omitted",
		},
		{
			name: "secret_paths_withheld",
			diffScope: prDiffScope{
				DiffText: "diff --git a/.env b/.env\n--- a/.env\n+++ b/.env\n@@ -1 +1 @@\n-A=1\n+A=2\n",
				Impact:   cleanDiff.Impact,
			},
			gate:       cleanGate,
			verify:     cleanVerify,
			wantReason: "secret_paths_withheld",
		},
	}

	runTriage := func(mod *PRReviewModule, params PRReviewParams, ds prDiffScope, g prgate.Report, v PRReviewVerification) (PRLappiFirstPass, bool) {
		pol, err := ResolvePRTriagePolicy(params)
		if err != nil {
			t.Fatalf("ResolvePRTriagePolicy: %v", err)
		}
		dec, rErr := NewPRTriageRouter(pol, mod.Deps.LappiTriage).Route(context.Background(), PRTriageInput{
			Params:       params,
			DiffScope:    ds,
			Gate:         g,
			Verification: v,
			Egress:       egress,
		}, PRTriageCallbacks{})
		if rErr != nil {
			t.Fatalf("Route: %v", rErr)
		}
		return dec.FirstPass, dec.Route == PRTriageRouteFastPass
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			triager := &mockLappiTriager{}
			mod := &PRReviewModule{Deps: PRReviewDeps{LappiTriage: triager}}
			fp, fastPass := runTriage(mod, PRReviewParams{}, tc.diffScope, tc.gate, tc.verify)
			if fastPass {
				t.Fatalf("expected fastPass=false for %s, got true (fp=%+v)", tc.name, fp)
			}
			if !fp.Escalated || fp.Status != PRLappiStatusEscalated {
				t.Fatalf("expected escalated status for %s, got %+v", tc.name, fp)
			}
			if fp.EscalationReason != tc.wantReason {
				t.Fatalf("EscalationReason = %q, want %q", fp.EscalationReason, tc.wantReason)
			}
			if triager.calls.Load() != 0 {
				t.Fatalf("expected 0 Lappi calls when fail-closed precondition %q triggers before exchange, got %d", tc.wantReason, triager.calls.Load())
			}
		})
	}

	t.Run("all_preconditions_clean_allows_fast_pass", func(t *testing.T) {
		triager := &mockLappiTriager{}
		mod := &PRReviewModule{Deps: PRReviewDeps{LappiTriage: triager}}
		fp, fastPass := runTriage(mod, PRReviewParams{}, cleanDiff, cleanGate, cleanVerify)
		if !fastPass || fp.Escalated || fp.Status != PRLappiStatusPassed {
			t.Fatalf("expected clean fast-pass, got fastPass=%v fp=%+v", fastPass, fp)
		}
		if triager.calls.Load() != 1 {
			t.Fatalf("Lappi calls = %d, want 1", triager.calls.Load())
		}
	})
}
