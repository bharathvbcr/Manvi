package serve

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

func newTestTriageEgress() *redact.Provider {
	return &redact.Provider{
		DCRedact: &dcredact.Scrubber{},
	}
}

func cleanTriageInput() PRTriageInput {
	return PRTriageInput{
		Params: PRReviewParams{
			Repository: "owner/repo",
			PullNumber: 12,
			Title:      "Clean change",
		},
		DiffScope: prDiffScope{
			DiffText:      "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n",
			FilesReviewed: []string{"main.go"},
			Impact: prImpactView{
				report: PRDevMapImpact{
					Status:   PRDevMapImpactUsed,
					Complete: true,
				},
			},
		},
		Gate: prgate.Report{
			Outcome: prgate.OutcomeSuccess,
		},
		Verification: PRReviewVerification{
			Checks: []PRVerificationCheck{
				{Name: "coverage", Kind: PRCheckKindCoverage, Status: PRCheckPassed},
			},
		},
		Egress: newTestTriageEgress(),
	}
}

// Render only synthetic fixtures, never a user's repo, through the actual gate and triage path.
func TestPRTriageCurriculumFixtures(t *testing.T) {
	head := strings.Repeat("1", 40)
	fixtures := map[string]string{}
	for _, sensitive := range []bool{false, true} {
		for _, status := range []string{PRCheckPassed, PRCheckNotRun, PRCheckFailed} {
			in := cleanTriageInput()
			in.Verification.Checks = []PRVerificationCheck{{Kind: PRCheckKindAffectedTests, Status: status}}
			in.DiffScope.Impact.report.Depth = 2
			in.DiffScope.Impact.report.DirectCallers.Total = 1
			in.DiffScope.Impact.report.AffectedTests.Total = 1
			in.DiffScope.Impact.report.ChangedSymbols.Total = 1
			blast := &mapclient.Blast{Complete: true, Change: strings.Repeat("2", 40) + ".." + head,
				Seeds: []mapclient.BlastSeed{{FilePath: "main.go", QualifiedName: "compute", StartLine: 1, EndLine: 1}},
				Tests: []mapclient.BlastTest{{Path: "main_test.go", Distance: 2}}}
			input := prgate.EvalInput{Mode: prGateMode, HeadSHA: head, Blast: blast}
			input.Range.ChangedFiles = []string{"main.go"}
			blast.ChangedFiles = []mapclient.BlastChangedFile{{Path: "main.go", Status: "modified"}}
			input.Range.Status = "verified"
			input.Range.Passed = input.Range.Status == "verified"
			key := "normal/" + status
			if sensitive {
				input.Range.SensitiveFiles = []string{"main.go"}
				key = "sensitive/" + status
			}
			in.Gate = prgate.Evaluate(input)
			if in.Gate.Outcome != prgate.OutcomeSuccess {
				t.Fatalf("fixture gate: %s", in.Gate.ErrorCode)
			}
			pol, _ := PRTriagePolicyForMode(PRTriageModeShadow)
			triager := &mockLappiTriager{}
			dec, err := NewPRTriageRouter(pol, triager).Route(context.Background(), in, PRTriageCallbacks{})
			if err != nil || dec.Route != PRTriageRouteEscalateLLM || triager.calls.Load() != 1 {
				t.Fatalf("fixture %s: %v", key, err)
			}
			raw, decodeErr := base64.StdEncoding.DecodeString(triager.lastReq.ContextB64)
			summary, _, ok := strings.Cut(string(raw), "\n\n")
			if decodeErr != nil || !ok || !strings.Contains(summary, "affected_tests_run="+status) || strings.Contains(summary, "sensitive_paths=1") != sensitive || strings.Contains(summary, "main.go") {
				t.Fatalf("unexpected evidence %q", summary)
			}
			fixtures[key] = summary + "\n"
		}
	}
	if path := os.Getenv("LAPPI_SYNTHETIC_FIXTURES"); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if err := json.NewEncoder(f).Encode(fixtures); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPRTriageModuleEvidence(t *testing.T) {
	in := cleanTriageInput()
	in.Params.Description = "Original description"
	in.Gate.Summary.AdvisoryFindings = 2
	in.Gate.Summary.BreakingBrokenCallers = 1
	in.Gate.SensitivePaths = []string{"never-export-path"}
	impact := &in.DiffScope.Impact.report
	impact.Depth = 2
	impact.DirectCallers.Total = 9
	impact.AffectedTests.Total = 4
	impact.CoverageGaps = []string{"never-export-gap"}
	in.Verification.Checks = append(in.Verification.Checks,
		PRVerificationCheck{Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun, Reason: "never-export-reason"},
		PRVerificationCheck{Kind: PRCheckKindRequiredCheck, Status: PRCheckFailed, OutputExcerpt: "never-export-log"})
	triager := &mockLappiTriager{}
	pol, _ := PRTriagePolicyForMode(PRTriageModeShadow)
	dec, err := NewPRTriageRouter(pol, triager).Route(context.Background(), in, PRTriageCallbacks{})
	if err != nil || dec.Route != PRTriageRouteEscalateLLM || triager.calls.Load() != 1 {
		t.Fatalf("shadow route = %+v, err=%v", dec, err)
	}
	raw, decodeErr := base64.StdEncoding.DecodeString(triager.lastReq.ContextB64)
	if decodeErr != nil || len(raw) != triager.lastReq.ContextLen {
		t.Fatalf("context encoding: %v", decodeErr)
	}
	body := string(raw)
	for _, want := range []string{"DevCouncil", "advisory=2", "broken_callers=1", "sensitive_paths=1", "impact=incomplete", "callers=9", "affected_tests=4", "passed=1 failed=1 not_run=1", "Original description"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %q", want, body)
		}
	}
	if strings.Contains(body, "never-export") || !strings.HasSuffix(body, in.DiffScope.DiffText) {
		t.Fatal("module text leaked or diff altered")
	}
}

func TestPRTriageEvidenceLocations(t *testing.T) {
	in := cleanTriageInput()
	in.Gate.Findings = []prgate.FindingItem{
		{Path: "main.go", Line: 1, Message: "never-export-message"},
		{Path: "main.go", Line: 98}, {Path: "other.go", Line: 1},
	}
	in.DiffScope.Impact.blast = &mapclient.Blast{Seeds: []mapclient.BlastSeed{
		{FilePath: "main.go", StartLine: 1, EndLine: 3, QualifiedName: "never-export-name"},
		{FilePath: "other.go", StartLine: 1, EndLine: 3},
	}}
	in.Verification.Checks = append(in.Verification.Checks, PRVerificationCheck{Kind: PRCheckKindAffectedTests, Status: PRCheckNotRun})
	pol, _ := PRTriagePolicyForMode(PRTriageModeEnforce)
	triager := &mockLappiTriager{}
	_, err := NewPRTriageRouter(pol, triager).Route(context.Background(), in, PRTriageCallbacks{})
	raw, decErr := base64.StdEncoding.DecodeString(triager.lastReq.ContextB64)
	body := string(raw)
	if err != nil || decErr != nil || strings.Count(body, "file=1 line=1") != 2 ||
		!strings.Contains(body, "affected_tests_run=not_run") || strings.Contains(body, "never-export") || strings.Contains(body, "line=98") {
		t.Fatalf("incorrect anchored evidence: %q err=%v decode=%v", body, err, decErr)
	}
}

func TestPRTriageContradictoryRepliesEscalate(t *testing.T) {
	pol, _ := PRTriagePolicyForMode(PRTriageModeEnforce)
	for _, reply := range []lappi.PRTriageOutcome{
		{Reading: lappi.ModelAbstained, Decision: lappi.PRTriageDecisionPass, Pass: true},
		{Reading: lappi.ModelAnswered, Decision: lappi.PRTriageDecisionEscalate, Pass: true},
		{Reading: lappi.ModelAnswered, Decision: lappi.PRTriageDecisionPass, Pass: true, Escalate: true},
	} {
		triager := &mockLappiTriager{callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome { return reply }}
		dec, err := NewPRTriageRouter(pol, triager).Route(context.Background(), cleanTriageInput(), PRTriageCallbacks{})
		if err != nil || dec.Route != PRTriageRouteEscalateLLM || !dec.FirstPass.Escalated {
			t.Fatalf("inconsistent reply %+v: decision=%+v err=%v", reply, dec, err)
		}
	}
}

func TestPRTriageLocationsRespectRedactionAndDisabledModules(t *testing.T) {
	in := cleanTriageInput()
	in.Gate.Findings = []prgate.FindingItem{{Path: "main.go", Line: 1}}
	original := in.DiffScope.DiffText
	if got := lappiModuleLocations(in, original+"+another\n", original); got != "" {
		t.Fatalf("redaction changed line numbering: %q", got)
	}
	in.Params.DisableDevCouncil, in.Params.DisableDevMap = true, true
	if got := lappiModuleLocations(in, original, original); got != "" {
		t.Fatalf("disabled modules still sent anchors: %q", got)
	}
	if got := lappiModuleEvidence(in); strings.Contains(got, "outcome=success") || strings.Contains(got, "impact=complete") {
		t.Fatalf("disabled modules reported success: %q", got)
	}
}

func TestPRTriageEvidenceBudgetAndUnknowns(t *testing.T) {
	in := cleanTriageInput()
	in.DiffScope.Impact.report = PRDevMapImpact{Status: PRDevMapImpactFailed, Reason: "internal detail"}
	in.Verification.Checks[0].Status = "unexpected"
	evidence := lappiModuleEvidence(in)
	if !strings.Contains(evidence, "impact=unavailable") || strings.Contains(evidence, "internal detail") ||
		!strings.Contains(evidence, "passed=0 failed=0 not_run=1") {
		t.Fatalf("unexpected evidence: %q", evidence)
	}
	in.Params = PRReviewParams{}
	in.DiffScope.DiffText += strings.Repeat("+x\n", (lappi.MaxContextBytes-len(in.DiffScope.DiffText))/3)
	pol, _ := PRTriagePolicyForMode(PRTriageModeShadow)
	triager := &mockLappiTriager{}
	_, err := NewPRTriageRouter(pol, triager).Route(context.Background(), in, PRTriageCallbacks{})
	body, decodeErr := base64.StdEncoding.DecodeString(triager.lastReq.ContextB64)
	if err != nil || decodeErr != nil || string(body) != in.DiffScope.DiffText {
		t.Fatalf("full-budget diff changed: bytes=%d err=%v decode=%v", len(body), err, decodeErr)
	}
}

func TestResolvePRTriagePolicyAndConflicts(t *testing.T) {
	p, err := ResolvePRTriagePolicy(PRReviewParams{})
	if err != nil || p.Mode != PRTriageModeEnforce || !p.AllowFastPass || !p.AllowLLMEscalation {
		t.Fatalf("default policy = (%+v, %v), want enforce", p, err)
	}
	p, err = ResolvePRTriagePolicy(PRReviewParams{DisableLappi: true})
	if err != nil || p.Mode != PRTriageModeOff || p.AllowFastPass {
		t.Fatalf("DisableLappi policy = (%+v, %v), want off", p, err)
	}
	p, err = ResolvePRTriagePolicy(PRReviewParams{LappiShadow: true})
	if err != nil || p.Mode != PRTriageModeShadow || !p.RunInShadow || p.AllowFastPass {
		t.Fatalf("LappiShadow policy = (%+v, %v), want shadow", p, err)
	}
	p, err = ResolvePRTriagePolicy(PRReviewParams{LappiMode: PRTriageModeLocalOnly})
	if err != nil || p.Mode != PRTriageModeLocalOnly || !p.AllowFastPass || p.AllowLLMEscalation {
		t.Fatalf("local-only policy = (%+v, %v), want local-only", p, err)
	}
	if _, err := ResolvePRTriagePolicy(PRReviewParams{LappiMode: "bogus"}); err == nil {
		t.Fatalf("expected invalid lappi_mode to fail")
	}
	if _, err := ResolvePRTriagePolicy(PRReviewParams{LappiMode: PRTriageModeEnforce, DisableLappi: true}); err == nil {
		t.Fatalf("expected conflicting lappi_mode and disable_lappi to fail")
	}
	if _, err := ResolvePRTriagePolicy(PRReviewParams{LappiMode: PRTriageModeOff, LappiShadow: true}); err == nil {
		t.Fatalf("expected conflicting lappi_mode and lappi_shadow to fail")
	}
}

func TestPRTriageRouterModesAndCallbacks(t *testing.T) {
	modes := []struct {
		mode           string
		lappiPass      bool
		wantRoute      string
		wantCallbacks  bool
		wantLappiCalls int32
	}{
		{mode: PRTriageModeOff, lappiPass: true, wantRoute: PRTriageRouteEscalateLLM, wantCallbacks: true, wantLappiCalls: 0},
		{mode: PRTriageModeShadow, lappiPass: true, wantRoute: PRTriageRouteEscalateLLM, wantCallbacks: true, wantLappiCalls: 1},
		{mode: PRTriageModeEnforce, lappiPass: true, wantRoute: PRTriageRouteFastPass, wantCallbacks: false, wantLappiCalls: 1},
		{mode: PRTriageModeEnforce, lappiPass: false, wantRoute: PRTriageRouteEscalateLLM, wantCallbacks: true, wantLappiCalls: 1},
		{mode: PRTriageModeLocalOnly, lappiPass: true, wantRoute: PRTriageRouteFastPass, wantCallbacks: false, wantLappiCalls: 1},
		{mode: PRTriageModeLocalOnly, lappiPass: false, wantRoute: PRTriageRouteLocalNeedsReview, wantCallbacks: false, wantLappiCalls: 1},
	}

	for _, tc := range modes {
		name := tc.mode
		if tc.lappiPass {
			name += "/pass"
		} else {
			name += "/escalate"
		}
		t.Run(name, func(t *testing.T) {
			policy, err := PRTriagePolicyForMode(tc.mode)
			if err != nil {
				t.Fatalf("PRTriagePolicyForMode(%q): %v", tc.mode, err)
			}
			triager := &mockLappiTriager{
				callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome {
					if tc.lappiPass {
						return lappi.PRTriageOutcome{
							Reading:  lappi.ModelAnswered,
							Decision: lappi.PRTriageDecisionPass,
							Pass:     true,
							Backend:  "qd-metal/test",
							Score:    0.95,
						}
					}
					return lappi.PRTriageOutcome{
						Reading:  lappi.ModelAnswered,
						Decision: lappi.PRTriageDecisionEscalate,
						Escalate: true,
						Reason:   "model_escalated",
						Backend:  "qd-metal/test",
						Score:    0.72,
					}
				},
			}
			var consentCalls, setupCalls, ctxCalls, learnCalls, rubricCalls atomic.Int32
			router := NewPRTriageRouter(policy, triager)
			dec, rpcErr := router.Route(context.Background(), cleanTriageInput(), PRTriageCallbacks{
				ValidateEgressConsent:  func() *Error { consentCalls.Add(1); return nil },
				SetupPersonasAndBudget: func() *Error { setupCalls.Add(1); return nil },
				BuildPRContext:         func() { ctxCalls.Add(1) },
				LoadLearnings:          func() { learnCalls.Add(1) },
				ResolveRubric:          func() *Error { rubricCalls.Add(1); return nil },
			})
			if rpcErr != nil {
				t.Fatalf("Route error: %+v", rpcErr)
			}
			if dec.Route != tc.wantRoute {
				t.Fatalf("Route = %q, want %q (fp=%+v)", dec.Route, tc.wantRoute, dec.FirstPass)
			}
			if triager.calls.Load() != tc.wantLappiCalls {
				t.Fatalf("Lappi calls = %d, want %d", triager.calls.Load(), tc.wantLappiCalls)
			}
			wantCB := int32(0)
			if tc.wantCallbacks {
				wantCB = 1
			}
			if consentCalls.Load() != wantCB || setupCalls.Load() != wantCB || ctxCalls.Load() != wantCB || learnCalls.Load() != wantCB || rubricCalls.Load() != wantCB {
				t.Fatalf("callbacks = (%d,%d,%d,%d,%d), want all %d",
					consentCalls.Load(), setupCalls.Load(), ctxCalls.Load(), learnCalls.Load(), rubricCalls.Load(), wantCB)
			}
		})
	}
}

func TestPRTriageRouterDeterministicEscalationPreconditions(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*PRTriageInput)
		wantReason string
	}{
		{
			name: "pr_gate_blocking_failure_outcome",
			mutate: func(in *PRTriageInput) {
				in.Gate.Outcome = prgate.OutcomeFailure
			},
			wantReason: "pr_gate_blocking_failure",
		},
		{
			name: "pr_gate_blocking_findings",
			mutate: func(in *PRTriageInput) {
				in.Gate.Summary.BlockingFindings = 1
			},
			wantReason: "pr_gate_blocking_failure",
		},
		{
			name: "pr_gate_outcome_error",
			mutate: func(in *PRTriageInput) {
				in.Gate.Outcome = prgate.OutcomeError
			},
			wantReason: "pr_gate_error",
		},
		{
			name: "pr_gate_degraded",
			mutate: func(in *PRTriageInput) {
				in.Gate.Degraded = []prgate.DegradedItem{{Code: "blast_unavailable"}}
			},
			wantReason: "pr_gate_degraded",
		},
		{
			name: "sensitive_paths",
			mutate: func(in *PRTriageInput) {
				in.Gate.SensitivePaths = []string{"auth/jwt.go"}
			},
			wantReason: "sensitive_paths_changed",
		},
		{
			name: "dependency_paths",
			mutate: func(in *PRTriageInput) {
				in.Gate.DependencyPaths = []string{"go.sum"}
			},
			wantReason: "dependency_paths_changed",
		},
		{
			name: "verification_check_failed",
			mutate: func(in *PRTriageInput) {
				in.Verification.Checks = append(in.Verification.Checks, PRVerificationCheck{
					Name:   "affected_tests",
					Kind:   PRCheckKindAffectedTests,
					Status: PRCheckFailed,
				})
			},
			wantReason: "verification_check_failed",
		},
		{
			name: "devmap_impact_failed",
			mutate: func(in *PRTriageInput) {
				in.DiffScope.Impact.report = PRDevMapImpact{Status: PRDevMapImpactFailed}
			},
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_impact_incomplete",
			mutate: func(in *PRTriageInput) {
				in.DiffScope.Impact.report = PRDevMapImpact{Status: PRDevMapImpactUsed, Complete: false}
			},
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_impact_skipped",
			mutate: func(in *PRTriageInput) {
				in.DiffScope.Impact.report = PRDevMapImpact{Status: PRDevMapImpactSkipped, Reason: "disabled"}
			},
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "devmap_impact_not_configured",
			mutate: func(in *PRTriageInput) {
				in.DiffScope.Impact.report = PRDevMapImpact{Status: PRDevMapImpactNotConfigured, Reason: "no DevMap client"}
			},
			wantReason: "devmap_impact_incomplete",
		},
		{
			name: "files_omitted",
			mutate: func(in *PRTriageInput) {
				in.DiffScope.FilesOmitted = []PRFileOmission{{Path: "big.go", Reason: "over_budget"}}
			},
			wantReason: "files_omitted",
		},
		{
			name: "withheld_secret_paths",
			mutate: func(in *PRTriageInput) {
				in.DiffScope.DiffText = "diff --git a/.env b/.env\n--- a/.env\n+++ b/.env\n@@ -1 +1 @@\n-A=1\n+A=2\n"
			},
			wantReason: "secret_paths_withheld",
		},
	}

	for _, mode := range []string{PRTriageModeEnforce, PRTriageModeLocalOnly} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				pol, err := PRTriagePolicyForMode(mode)
				if err != nil {
					t.Fatal(err)
				}
				triager := &mockLappiTriager{} // would return pass if asked
				router := NewPRTriageRouter(pol, triager)
				in := cleanTriageInput()
				tc.mutate(&in)

				var cbCount atomic.Int32
				dec, rpcErr := router.Route(context.Background(), in, PRTriageCallbacks{
					BuildPRContext: func() { cbCount.Add(1) },
				})
				if rpcErr != nil {
					t.Fatalf("Route error: %+v", rpcErr)
				}
				wantRoute := PRTriageRouteEscalateLLM
				wantCB := int32(1)
				if mode == PRTriageModeLocalOnly {
					wantRoute = PRTriageRouteLocalNeedsReview
					wantCB = 0
				}
				if dec.Route != wantRoute {
					t.Fatalf("Route = %q, want %q", dec.Route, wantRoute)
				}
				if triager.calls.Load() != 0 {
					t.Fatalf("Lappi should not be called when deterministic preconditions fail in %s mode (got %d calls)", mode, triager.calls.Load())
				}
				if cbCount.Load() != wantCB {
					t.Fatalf("BuildPRContext calls = %d, want %d", cbCount.Load(), wantCB)
				}
				if !dec.FirstPass.Escalated || !strings.Contains(dec.FirstPass.EscalationReason, tc.wantReason) {
					t.Fatalf("FirstPass = %+v, want EscalationReason containing %q", dec.FirstPass, tc.wantReason)
				}
			})
		}
	}
}

type recordingDevmapClient struct {
	baseSHA      string
	headSHA      string
	root         string
	blastCalls   atomic.Int32
	contextCalls atomic.Int32
}

func (c *recordingDevmapClient) status() *mapclient.Status {
	return &mapclient.Status{
		IsFresh:      true,
		GenerationID: 1,
		ReaderReady:  true,
		QueryReady:   true,
	}
}

func (c *recordingDevmapClient) Status(context.Context) (*mapclient.Status, error) {
	return c.status(), nil
}

func (c *recordingDevmapClient) Advanced(context.Context, mapclient.AdvancedQuery) (mapclient.AdvancedResult, error) {
	c.contextCalls.Add(1)
	return mapclient.AdvancedResult{Data: json.RawMessage(`{}`), Index: c.status()}, nil
}

func (c *recordingDevmapClient) Extended(_ context.Context, q devmapext.Query) (mapclient.AdvancedResult, error) {
	if q.Kind == devmapext.QueryBlast {
		c.blastCalls.Add(1)
		raw, _ := json.Marshal(map[string]any{
			"change":   c.baseSHA + ".." + c.headSHA,
			"complete": true,
			"changed_files": []map[string]any{
				{"path": "main.go", "status": map[string]any{"kind": "modified"}},
			},
			"repository": map[string]any{"root": c.root},
			"seeds": []map[string]any{
				{"file_path": "main.go", "qualified_name": "main.go::Foo", "start_line": 1, "end_line": 5},
			},
			"impacted":     []any{},
			"tests":        []any{},
			"unattributed": []any{},
			"unavailable":  []any{},
		})
		return mapclient.AdvancedResult{
			Data:  json.RawMessage(raw),
			Index: c.status(),
		}, nil
	}
	if q.Kind == devmapext.QueryNeighbors { // the impact view's, not the reviewers' context
		return mapclient.AdvancedResult{Data: json.RawMessage(`{"neighbors":[{}]}`), Index: c.status()}, nil
	}
	c.contextCalls.Add(1)
	return mapclient.AdvancedResult{Data: json.RawMessage(`{}`), Index: c.status()}, nil
}

func TestPRReviewPipelineFastPassAndLocalOnlySkipContextAndConsent(t *testing.T) {
	repoDir, base, head := initAblationTestRepo(t)

	t.Run("fast_pass_skips_egress_consent_and_buildPRContext", func(t *testing.T) {
		triager := &mockLappiTriager{}
		dm := &recordingDevmapClient{baseSHA: base, headSHA: head, root: repoDir}
		mod, llmCalls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }

		// Note: EgressConsent is deliberately nil on a non-loopback Bedrock provider!
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			Repository:        "owner/repo",
			PullNumber:        99,
			Title:             "Fast-pass without consent",
			DisableDevCouncil: true,
			EgressConsent:     nil,
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("expected fast-pass to succeed without third-party LLM egress consent, got error: %+v", rpcErr)
		}
		if len(*llmCalls) != 0 {
			t.Fatalf("LLM calls = %d, want 0", len(*llmCalls))
		}
		if dm.contextCalls.Load() != 0 {
			t.Fatalf("LLM-only DevMap context queries = %d, want 0 on fast_pass", dm.contextCalls.Load())
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.Status != PRLappiStatusPassed || res.LappiFirstPass.Escalated {
			t.Fatalf("unexpected LappiFirstPass: %+v", res.LappiFirstPass)
		}
	})

	t.Run("local_only_escalation_returns_needs_review_without_consent_or_context", func(t *testing.T) {
		triager := &mockLappiTriager{
			callback: func(context.Context, lappi.Request) lappi.PRTriageOutcome {
				return lappi.PRTriageOutcome{
					Reading:  lappi.ModelAnswered,
					Decision: lappi.PRTriageDecisionEscalate,
					Escalate: true,
					Reason:   "model_escalated",
					Backend:  "qd-metal/lappi-pr-local",
					Score:    0.77,
				}
			},
		}
		dm := &recordingDevmapClient{baseSHA: base, headSHA: head, root: repoDir}
		mod, llmCalls := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, triager)
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }

		// EgressConsent is deliberately nil on a non-loopback Bedrock provider!
		res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
			CheckoutPath:      repoDir,
			BaseSHA:           base,
			HeadSHA:           head,
			Repository:        "owner/repo",
			PullNumber:        100,
			Title:             "Local-only escalation",
			LappiMode:         PRTriageModeLocalOnly,
			DisableDevCouncil: true,
			EgressConsent:     nil,
			BudgetEnvelope:    PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		})
		if rpcErr != nil {
			t.Fatalf("expected local-only escalation to return structured needs_review without egress consent error, got: %+v", rpcErr)
		}
		if len(*llmCalls) != 0 {
			t.Fatalf("LLM calls = %d, want 0 in local-only mode", len(*llmCalls))
		}
		if dm.contextCalls.Load() != 0 {
			t.Fatalf("LLM-only DevMap context queries = %d, want 0 in local-only mode", dm.contextCalls.Load())
		}
		if res.Verdict == nil || res.Verdict.Recommendation != PRVerdictNeedsReview {
			t.Fatalf("verdict = %+v, want recommendation=%q", res.Verdict, PRVerdictNeedsReview)
		}
		if res.LappiFirstPass == nil || res.LappiFirstPass.Status != PRLappiStatusEscalated || !res.LappiFirstPass.Escalated || res.LappiFirstPass.EscalationReason != "model_escalated" {
			t.Fatalf("unexpected LappiFirstPass: %+v", res.LappiFirstPass)
		}
	})
}
