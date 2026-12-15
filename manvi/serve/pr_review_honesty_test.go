package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func moduleAnswering(t *testing.T, stop func(int) string, reply func(int) string) *PRReviewModule {
	t.Helper()
	srv, _ := startFakeBedrockStopping(t, stop, func(idx int, _ recordedBedrockCall) string { return reply(idx) })
	return &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return fakeBedrockProvider(srv)
		},
		AllowBuiltinRedaction: true,
	}, noGateRigor: true}
}

// reviewOutcome runs a review and returns its result whether or not it is OK.
func reviewOutcome(t *testing.T, mod *PRReviewModule, params PRReviewParams) PRReviewResult {
	t.Helper()
	params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}
	if params.EgressConsent == nil {
		params.EgressConsent = &PRReviewEgressConsent{Approved: true}
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "r", Op: OpWorkReviewPR, Params: raw})
	if !resps[0].OK {
		t.Fatalf("work.review.pr failed: %+v", resps[0].Error)
	}
	var res PRReviewResult
	if err := json.Unmarshal(resps[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func reviewerStatuses(res PRReviewResult) []dc.ReviewerStatus {
	out := make([]dc.ReviewerStatus, 0, len(res.ReviewRecord.Reviewers))
	for _, r := range res.ReviewRecord.Reviewers {
		out = append(out, r.Status)
	}
	return out
}

// A reviewer whose answer could not be read examined nothing anybody can use,
// and it used to be counted as completed with zero findings: two unreadable
// answers made an OK review that found nothing.
func TestPRReviewUnreadableAnswerIsAFailedReviewerNotACleanOne(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(idx int) string {
		if idx == 0 {
			return "I looked at the diff and it seems fine overall."
		}
		return `{"summary":"ok","findings":[]}`
	})
	res := reviewOutcome(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	st := reviewerStatuses(res)
	if len(st) != 2 || st[0] != dc.ReviewerFailed || st[1] != dc.ReviewerCompleted {
		t.Fatalf("statuses = %v, want [failed completed]", st)
	}
	if res.OK {
		t.Fatal("a review with one readable reviewer of the two required reported OK")
	}
	if !strings.Contains(res.ReviewRecord.Reviewers[0].Error, "not the JSON") {
		t.Fatalf("failed reviewer carries no reason: %+v", res.ReviewRecord.Reviewers[0])
	}
}

// A reply cut off at max_tokens is a partial list of findings. It parsed when
// the cut happened to land after a closing brace, and was then reported as a
// complete review.
func TestPRReviewAnswerCutOffAtMaxTokensIsAFailedReviewer(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	mod := moduleAnswering(t, func(idx int) string {
		if idx == 1 {
			return "max_tokens"
		}
		return "end_turn"
	}, func(int) string { return `{"summary":"ok","findings":[]}` })
	res := reviewOutcome(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	st := reviewerStatuses(res)
	if len(st) != 2 || st[1] != dc.ReviewerFailed {
		t.Fatalf("statuses = %v, want the second reviewer failed", st)
	}
	if res.OK {
		t.Fatal("a review whose reviewer was cut off reported OK")
	}
	if !strings.Contains(res.ReviewRecord.Reviewers[1].Error, "max_tokens") {
		t.Fatalf("failed reviewer does not name the cut-off: %+v", res.ReviewRecord.Reviewers[1])
	}
}

// With no dcverify configured, nothing checked the patch, so it must not be
// reported as verified.
func TestPRReviewAutoFixWithoutAVerifierIsNotVerified(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(idx int) string {
		if idx < 2 {
			return `{"summary":"Found bug","findings":[{"id":"bug-1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Return 42 instead of 10"}]}`
		}
		return "--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n package main\n \n-func A() int { return 10 }\n+func A() int { return 42 }\n"
	})
	res := reviewOutcome(t, mod, PRReviewParams{
		CheckoutPath: root, BaseSHA: base, HeadSHA: head,
		AutoFix: &PRReviewAutoFixConfig{Enabled: true},
	})
	if res.AutoFix == nil {
		t.Fatal("auto-fix result missing")
	}
	if res.AutoFix.Verified {
		t.Fatalf("an unchecked patch was reported verified: %+v", res.AutoFix)
	}
	if !strings.Contains(res.AutoFix.SkippedReason, "dcverify") {
		t.Fatalf("skip reason does not say no verifier ran: %q", res.AutoFix.SkippedReason)
	}
}

// The isolation probe used to check the request it had built two lines
// earlier, so it could not fail. It now checks what reached the provider.
func TestPRReviewIsolationProbeJudgesWhatReachedTheProvider(t *testing.T) {
	clean := []llm.Request{
		{Messages: make([]llm.Message, 1), NoToolCalls: true},
		{Messages: make([]llm.Message, 1), NoToolCalls: true},
	}
	if ok, why := isolationHeld(clean, 2); !ok {
		t.Fatalf("clean requests failed isolation: %s", why)
	}
	cases := map[string][]llm.Request{
		"shared history": {clean[0], {Messages: make([]llm.Message, 3), NoToolCalls: true}},
		"tools offered":  {clean[0], {Messages: make([]llm.Message, 1), Tools: make([]llm.ToolSchema, 1), NoToolCalls: true}},
		"tool calls on":  {clean[0], {Messages: make([]llm.Message, 1)}},
		"call missing":   {clean[0]},
	}
	for name, reqs := range cases {
		if ok, _ := isolationHeld(reqs, 2); ok {
			t.Errorf("%s: isolation reported held", name)
		}
	}
}

// findingsReply is a reviewer reply with n distinct findings on a.go:3.
func findingsReply(n int) string {
	var fs []string
	for i := range n {
		fs = append(fs, fmt.Sprintf(`{"id":"f%d","severity":"nit","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"distinct finding %d"}`, i, i))
	}
	return `{"summary":"s","findings":[` + strings.Join(fs, ",") + `]}`
}

// A reviewer asked for at most N findings that returns N may have held more
// back, and findings_over_cap cannot see what was never sent. It used to read
// 0 for such a review, which is the same as a review that found little. The
// review now says how many reviewers reached the cap.
func TestAReviewerAtTheFindingsCapIsReported(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	for _, tc := range []struct {
		name            string
		first           int
		wantAtCap       int
		wantOverCap     int
		wantFromFirstUp int
	}{
		{"below the cap", maxPRReviewerFindings - 1, 0, 0, maxPRReviewerFindings - 1},
		{"at the cap", maxPRReviewerFindings, 1, 0, maxPRReviewerFindings},
		{"over the cap", maxPRReviewerFindings + 2, 1, 2, maxPRReviewerFindings},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(idx int) string {
				if idx == 0 {
					return findingsReply(tc.first)
				}
				return `{"summary":"s","findings":[]}`
			})
			res := reviewOutcome(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
			if res.ReviewersAtCap != tc.wantAtCap {
				t.Errorf("reviewers_at_cap = %d, want %d", res.ReviewersAtCap, tc.wantAtCap)
			}
			if res.FindingsOverCap != tc.wantOverCap {
				t.Errorf("findings_over_cap = %d, want %d", res.FindingsOverCap, tc.wantOverCap)
			}
			if got := len(res.ReviewRecord.Findings); got != tc.wantFromFirstUp {
				t.Errorf("record findings = %d, want %d", got, tc.wantFromFirstUp)
			}
		})
	}
}

func TestPRReviewBindsAcceptanceCriterionAndPassesJudgeReview(t *testing.T) {
	root, base, head, _ := makeTestGitRepo(t)
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	const keyID = "manvi-serve-test"
	signerLine, err := dc.PublicSignerLine(keyID, priv)
	if err != nil {
		t.Fatal(err)
	}
	rubricRel := ".devcouncil/review_rubric.md"
	rubricBody := "# Review rubric\nVerify correctness and invariants.\n"
	if err := os.MkdirAll(filepath.Join(root, ".devcouncil"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".devcouncil", "review_signers.json"), []byte(`{"signers":[`+signerLine+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rubricRel)), []byte(rubricBody), 0o600); err != nil {
		t.Fatal(err)
	}
	rubricSum := sha256.Sum256([]byte(rubricBody))
	rubric := &dc.ReviewRubric{
		Path:   rubricRel,
		SHA256: hex.EncodeToString(rubricSum[:]),
	}

	criterion := dc.AcceptanceCriterion{
		ID:          "AC-REVIEW-1",
		Description: "Independent reviewers verify correctness and safety",
		Method:      dc.VerifyLLMReview,
		Required:    true,
	}
	critDigest := dc.CriterionDigest(criterion)
	subjectHash := "tree-sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	signers, err := dc.LoadReviewSigners(root)
	if err != nil {
		t.Fatal(err)
	}

	runJudge := func(record dc.ReviewRecord) ([]verify.Gap, string) {
		t.Helper()
		in := verify.Input{
			Task: &store.Task{
				ID:                     "TASK-77",
				RequirementIDs:         []string{"REQ-77"},
				AcceptanceCriterionIDs: []string{criterion.ID},
				PlannedFiles:           []dc.PlannedFile{{Path: "a.go", AllowedChange: dc.ChangeModify}},
			},
			GateMode:     "enforce",
			ChangedFiles: []string{"a.go"},
			DiffContent:  "diff --git a/a.go b/a.go\n",
			WorkPresent:  true,
			Commands:     []string{"go test ./..."},
			RunCommand: func(string) verify.CommandOutcome {
				return verify.CommandOutcome{ExitCode: 0}
			},
			Requirements: store.LinkedRequirements{Requirements: []dc.Requirement{{
				ID:                 "REQ-77",
				Priority:           dc.PriorityHigh,
				Source:             dc.SourceUser,
				AcceptanceCriteria: []dc.AcceptanceCriterion{criterion},
			}}},
			Reviews: verify.ReviewEvidence{
				Subject: subjectHash,
				ByCriterion: map[string][]store.StoredReview{
					criterion.ID: {{
						ID:          1,
						SubjectHash: record.SubjectHash,
						RecordedAt:  "2026-12-15T00:00:00Z",
						Record:      record,
					}},
				},
				Root:    root,
				Signers: signers,
			},
		}
		gaps, meta := verify.Run(context.Background(), in)
		status, _ := verify.StatusFromGaps(gaps, meta.GateMode)
		return gaps, status
	}

	t.Run("honest review binds criterion metadata and passes judgeReview", func(t *testing.T) {
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string {
			return `{"summary":"clean","findings":[]}`
		})
		mod.Deps.SigningKeyID = keyID
		mod.Deps.SigningKey = priv

		res := reviewOutcome(t, mod, PRReviewParams{
			CheckoutPath:          root,
			BaseSHA:               base,
			HeadSHA:               head,
			TaskID:                "TASK-77",
			AcceptanceCriterionID: criterion.ID,
			CriterionSHA256:       critDigest,
			SubjectHash:           subjectHash,
			Rubric:                rubric,
		})
		if !res.OK {
			t.Fatalf("expected OK=true, got false: %+v", res)
		}
		rec := res.ReviewRecord
		if rec.Harness != "manvi-serve" {
			t.Fatalf("harness = %q, want manvi-serve", rec.Harness)
		}
		if rec.TaskID != "TASK-77" || rec.AcceptanceCriterionID != criterion.ID || rec.CriterionSHA256 != critDigest || rec.SubjectHash != subjectHash {
			t.Fatalf("bound metadata mismatch: %+v", rec)
		}
		if rec.Isolation.Probe != dc.IsolationPassed {
			t.Fatalf("isolation probe = %q, want %q", rec.Isolation.Probe, dc.IsolationPassed)
		}
		gaps, status := runJudge(rec)
		if status != "verified" {
			t.Fatalf("judgeReview status = %q, want verified; gaps=%+v", status, gaps)
		}
		for _, g := range gaps {
			if g.GapType == "llm_review_unproven" {
				t.Fatalf("unexpected llm_review_unproven gap: %+v", g)
			}
		}
	})

	t.Run("failed isolation probe sets IsolationFailed and blocks judgeReview", func(t *testing.T) {
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string {
			return `{"summary":"clean","findings":[]}`
		})
		mod.Deps.SigningKeyID = keyID
		mod.Deps.SigningKey = priv
		mod.mutateReviewerRequest = func(req llm.Request) llm.Request {
			// Inject shared conversation history so isolationHeld fails honestly.
			req.Messages = append(req.Messages, llm.Message{Role: llm.RoleAssistant})
			return req
		}

		res := reviewOutcome(t, mod, PRReviewParams{
			CheckoutPath:          root,
			BaseSHA:               base,
			HeadSHA:               head,
			TaskID:                "TASK-77",
			AcceptanceCriterionID: criterion.ID,
			CriterionSHA256:       critDigest,
			SubjectHash:           subjectHash,
			Rubric:                rubric,
		})
		if res.OK {
			t.Fatal("expected OK=false when isolationHeld fails")
		}
		if res.ReviewRecord.Isolation.Probe != dc.IsolationFailed {
			t.Fatalf("isolation probe = %q, want %q", res.ReviewRecord.Isolation.Probe, dc.IsolationFailed)
		}
		gaps, status := runJudge(res.ReviewRecord)
		if status != "blocked" {
			t.Fatalf("judgeReview status = %q, want blocked; gaps=%+v", status, gaps)
		}
		foundIsolationBlock := false
		for _, g := range gaps {
			if g.GapType == "llm_review_unproven" && g.Blocking && strings.Contains(strings.Join(g.Evidence, " "), "isolation probe failed") {
				foundIsolationBlock = true
			}
		}
		if !foundIsolationBlock {
			t.Fatalf("expected blocking llm_review_unproven gap naming isolation failure, got %+v", gaps)
		}
	})

	t.Run("omitting optional criterion fields preserves PR defaults", func(t *testing.T) {
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string {
			return `{"summary":"clean","findings":[]}`
		})
		res := reviewOutcome(t, mod, PRReviewParams{
			CheckoutPath: root,
			BaseSHA:      base,
			HeadSHA:      head,
		})
		if !res.OK {
			t.Fatalf("expected OK=true, got false")
		}
		wantSubjSum := sha256.Sum256([]byte(head))
		wantCritSum := sha256.Sum256([]byte("pr-review:" + base + ".." + head))
		if res.ReviewRecord.AcceptanceCriterionID != "pr-multi-persona-review" {
			t.Errorf("default acceptance_criterion_id = %q, want pr-multi-persona-review", res.ReviewRecord.AcceptanceCriterionID)
		}
		if res.ReviewRecord.SubjectHash != "commit-sha256:"+hex.EncodeToString(wantSubjSum[:]) {
			t.Errorf("default subject_hash = %q", res.ReviewRecord.SubjectHash)
		}
		if res.ReviewRecord.CriterionSHA256 != hex.EncodeToString(wantCritSum[:]) {
			t.Errorf("default criterion_sha256 = %q", res.ReviewRecord.CriterionSHA256)
		}
	})

	t.Run("invalid optional criterion fields fail with bad_request", func(t *testing.T) {
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string {
			return `{"summary":"clean","findings":[]}`
		})
		for name, params := range map[string]PRReviewParams{
			"bad criterion_sha256": {
				CheckoutPath:    root,
				BaseSHA:         base,
				HeadSHA:         head,
				CriterionSHA256: "not-a-sha256",
				BudgetEnvelope:  PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			},
			"bad subject_hash": {
				CheckoutPath:   root,
				BaseSHA:        base,
				HeadSHA:        head,
				SubjectHash:    "INVALID SUBJECT!",
				BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
			},
		} {
			t.Run(name, func(t *testing.T) {
				raw, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				resps := roundTrip(t, Options{Modules: []Module{mod}}, Request{ID: "r", Op: OpWorkReviewPR, Params: raw})
				if resps[0].OK {
					t.Fatalf("expected error for %s, got OK", name)
				}
				if resps[0].Error == nil || resps[0].Error.Code != ErrBadRequest {
					t.Fatalf("expected ErrBadRequest for %s, got %+v", name, resps[0].Error)
				}
			})
		}
	})
}
