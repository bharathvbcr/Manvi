package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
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
	mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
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
		mod, _ := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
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
		mod, calls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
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
			mod, calls := newFakeBedrockModule(t, `{"summary":"full review","findings":[]}`, triager)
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
}
