package serve

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func moduleAnswering(t *testing.T, stop func(int) string, reply func(int) string) *PRReviewModule {
	t.Helper()
	srv, _ := startFakeBedrockStopping(t, stop, func(idx int, _ recordedBedrockCall) string { return reply(idx) })
	return &PRReviewModule{Deps: PRReviewDeps{
		NewBedrock: func() llm.Provider {
			return fakeBedrockProvider(srv)
		},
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
	u1 := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review diff"}}}
	a1 := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "calling grep"}}}
	u2 := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "grep result"}}}
	clean := [][]llm.Request{
		{
			{System: "persona-0", Messages: []llm.Message{u1}, Tools: []llm.ToolSchema{{Name: toolReviewGrep}}},
			{System: "persona-0", Messages: []llm.Message{u1, a1, u2}, Tools: []llm.ToolSchema{{Name: toolReviewGrep}}},
		},
		{
			{System: "persona-1", Messages: []llm.Message{u1}, Tools: []llm.ToolSchema{{Name: toolReviewDevmapOutline}}},
		},
	}
	if ok, why := isolationHeld(clean, []string{"sess-1", "sess-2"}, 2, 2); !ok {
		t.Fatalf("clean requests failed isolation: %s", why)
	}
	cases := map[string]struct {
		reqs     [][]llm.Request
		sessions []string
		maxSteps int
	}{
		"non-user first message": {
			reqs:     [][]llm.Request{clean[0], {{System: "persona-1", Messages: []llm.Message{{Role: llm.RoleAssistant}}}}},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"pre-seeded multi-message start": {
			reqs:     [][]llm.Request{clean[0], {{System: "persona-1", Messages: []llm.Message{u1, a1}}}},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"write tool offered": {
			reqs:     [][]llm.Request{clean[0], {{System: "persona-1", Messages: []llm.Message{u1}, Tools: []llm.ToolSchema{{Name: "write_file"}}}}},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"shared session log": {
			reqs:     clean,
			sessions: []string{"s1", "s1"},
			maxSteps: 2,
		},
		"empty session id": {
			reqs:     clean,
			sessions: []string{"s1", ""},
			maxSteps: 2,
		},
		"reviewer made zero calls": {
			reqs:     [][]llm.Request{clean[0], nil},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"exceeded maxSteps": {
			reqs:     clean,
			sessions: []string{"s1", "s2"},
			maxSteps: 1,
		},
		"system prompt mutated mid-loop": {
			reqs: [][]llm.Request{
				{
					{System: "persona-0", Messages: []llm.Message{u1}},
					{System: "persona-1", Messages: []llm.Message{u1, a1, u2}},
				},
				clean[1],
			},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"non-monotonic history": {
			reqs: [][]llm.Request{
				{
					{System: "persona-0", Messages: []llm.Message{u1}},
					{System: "persona-0", Messages: []llm.Message{u1}},
				},
				clean[1],
			},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
	}
	for name, tc := range cases {
		if ok, _ := isolationHeld(tc.reqs, tc.sessions, 2, tc.maxSteps); ok {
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
