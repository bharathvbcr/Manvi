package serve

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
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
	personas := []PRReviewPersona{{ID: "a", Persona: "a"}, {ID: "b", Persona: "b"}}
	u1 := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review diff"}}}
	a1 := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "calling grep"}}}
	u2 := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "grep result"}}}
	clean := [][]isolationRecord{
		{
			{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1}, Tools: []llm.ToolSchema{{Name: toolReviewGrep}}}},
			{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1, a1, u2}, Tools: []llm.ToolSchema{{Name: toolReviewGrep}}}, reply: `{"summary":"bad`},
			{reviewer: "a", session: "s1", req: llm.Request{System: prReviewRepairSystem, Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: prReviewRepairHeader(personas[0]) + `{"summary":"bad`}}}}, NoToolCalls: true}},
		},
		{
			{reviewer: "b", session: "s2", req: llm.Request{System: "persona-1", Messages: []llm.Message{u1}, Tools: []llm.ToolSchema{{Name: toolReviewDevmapOutline}}}},
		},
	}
	if ok, why := isolationHeld(clean, personas, []string{"s1", "s2"}, 2); !ok {
		t.Fatalf("clean requests failed isolation: %s", why)
	}
	cases := map[string]struct {
		reqs     [][]isolationRecord
		sessions []string
		maxSteps int
	}{
		"non-user first message": {
			reqs:     [][]isolationRecord{clean[0], {{reviewer: "b", session: "s2", req: llm.Request{System: "persona-1", Messages: []llm.Message{{Role: llm.RoleAssistant}}}}}},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"pre-seeded multi-message start": {
			reqs:     [][]isolationRecord{clean[0], {{reviewer: "b", session: "s2", req: llm.Request{System: "persona-1", Messages: []llm.Message{u1, a1}}}}},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"write tool offered": {
			reqs:     [][]isolationRecord{clean[0], {{reviewer: "b", session: "s2", req: llm.Request{System: "persona-1", Messages: []llm.Message{u1}, Tools: []llm.ToolSchema{{Name: "write_file"}}}}}},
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
			reqs:     [][]isolationRecord{clean[0], nil},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"exceeded maxSteps": {
			reqs:     clean,
			sessions: []string{"s1", "s2"},
			maxSteps: 1,
		},
		"system prompt mutated mid-loop": {
			reqs: [][]isolationRecord{
				{
					{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1}}},
					{reviewer: "a", session: "s1", req: llm.Request{System: "persona-1", Messages: []llm.Message{u1, a1, u2}}},
				},
				clean[1],
			},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"non-monotonic history": {
			reqs: [][]isolationRecord{
				{
					{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1}}},
					{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1}}},
				},
				clean[1],
			},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"wrong reviewer attribution": {
			reqs:     [][]isolationRecord{clean[0], {{reviewer: "c", session: "s2", req: llm.Request{System: "persona-1", Messages: []llm.Message{u1}}}}},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"repair carries foreign text": {
			reqs: [][]isolationRecord{
				{
					{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1}}, reply: `{"summary":"own`},
					{reviewer: "a", session: "s1", req: llm.Request{System: prReviewRepairSystem, Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: prReviewRepairHeader(personas[0]) + `other reviewer reply`}}}}, NoToolCalls: true}},
				},
				clean[1],
			},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
		"repair allows tools": {
			reqs: [][]isolationRecord{
				{
					{reviewer: "a", session: "s1", req: llm.Request{System: "persona-0", Messages: []llm.Message{u1}}, reply: `{"summary":"own`},
					{reviewer: "a", session: "s1", req: llm.Request{System: prReviewRepairSystem, Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: prReviewRepairHeader(personas[0]) + `{"summary":"own`}}}}, NoToolCalls: false}},
				},
				clean[1],
			},
			sessions: []string{"s1", "s2"},
			maxSteps: 2,
		},
	}
	for name, tc := range cases {
		if ok, _ := isolationHeld(tc.reqs, personas, tc.sessions, tc.maxSteps); ok {
			t.Errorf("%s: isolation reported held", name)
		}
	}
}

// Every request is attributed to the reviewer session that sent it, and the
// record says isolation failed when one reviewer made every call, when a
// reviewer ran past its step bound, when a request was sent in another
// reviewer's session, or when a reviewer's history carries another
// reviewer's reply.
func TestPRReviewIsolationAttributesEveryRequestToItsReviewerSession(t *testing.T) {
	personas := []PRReviewPersona{{ID: "a", Persona: "a"}, {ID: "b", Persona: "b"}}
	sessions := []string{"s1", "s2"}
	user := func(text string) llm.Message {
		return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}
	}
	assistant := func(text string) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}
	}
	toolResult := func(text string) llm.Message {
		return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}}}
	}
	grep := []llm.ToolSchema{{Name: toolReviewGrep}}
	// steps is a reviewer's n agent requests in one session, each resending
	// the history before it with one more tool round appended.
	steps := func(reviewer, session, system string, n int) []isolationRecord {
		msgs := []llm.Message{user("review the diff as " + reviewer)}
		out := make([]isolationRecord, 0, n)
		for i := range n {
			out = append(out, isolationRecord{reviewer: reviewer, session: session, req: llm.Request{System: system, Messages: slices.Clone(msgs), Tools: grep}, reply: fmt.Sprintf("step %d of %s", i, reviewer)})
			msgs = append(msgs, assistant(fmt.Sprintf("step %d of %s", i, reviewer)), toolResult("grep output"))
		}
		return out
	}
	bReply := `{"summary":"reviewer b found the nil dereference in a.go","findings":[]}`
	bOnly := []isolationRecord{{reviewer: "b", session: "s2", req: llm.Request{System: "persona-b", Messages: []llm.Message{user("review the diff as b")}, Tools: grep}, reply: bReply}}

	if ok, why := isolationHeld([][]isolationRecord{steps("a", "s1", "persona-a", 6), bOnly}, personas, sessions, 6); !ok {
		t.Fatalf("six steps within a bound of six failed isolation: %s", why)
	}
	// Both reviewers gave the same unparseable reply, and each repair carries
	// its own copy: nothing crossed sessions.
	sameReply := `{"summary":"both reviewers wrote this same broken reply", "findings": [`
	sameAndRepaired := func(p PRReviewPersona, session, system string) []isolationRecord {
		first := llm.Request{System: system, Messages: []llm.Message{user("review the diff as " + p.ID)}, Tools: grep}
		return []isolationRecord{
			{reviewer: p.ID, session: session, req: first, reply: sameReply},
			{reviewer: p.ID, session: session, req: prReviewJSONRepairRequest(p, first, sameReply, 0), reply: `{"summary":"repaired","findings":[]}`},
		}
	}
	if ok, why := isolationHeld([][]isolationRecord{sameAndRepaired(personas[0], "s1", "persona-a"), sameAndRepaired(personas[1], "s2", "persona-b")}, personas, sessions, 6); !ok {
		t.Fatalf("two reviewers repairing the same reply of their own failed isolation: %s", why)
	}

	leaked := steps("a", "s1", "persona-a", 2)
	leaked[1].req.Messages[2] = toolResult("grep output\n" + bReply)
	rewritten := steps("a", "s1", "persona-a", 3)
	rewritten[2].req.Messages[1] = assistant("a different earlier answer")
	foreignSession := slices.Clone(bOnly)
	foreignSession[0].session = "s1"
	cases := map[string][][]isolationRecord{
		// Reviewer a's slot holds every call, b's own and a's both: b made none.
		"one reviewer made every call":                          {append(steps("a", "s1", "persona-a", 2), isolationRecord{reviewer: "a", session: "s1", req: llm.Request{System: "persona-b", Messages: []llm.Message{user("review the diff as b")}}}), nil},
		"a reviewer exceeded its step bound":                    {steps("a", "s1", "persona-a", 7), bOnly},
		"a request was sent in another reviewer's session":      {steps("a", "s1", "persona-a", 1), foreignSession},
		"a reviewer's history carries another reviewer's reply": {leaked, bOnly},
		"a reviewer's earlier history was rewritten":            {rewritten, bOnly},
	}
	for name, recs := range cases {
		if ok, _ := isolationHeld(recs, personas, sessions, 6); ok {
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
	// The checkout is at its last commit, which is the reviewed head: a
	// caller-named subject is recomputed from it and must match.
	root, base, _, head := makeTestGitRepo(t)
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
	if err := os.MkdirAll(filepath.Join(root, ".devcouncil"), 0o750); err != nil {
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
	subjectHash, err := verify.WorkingTreeSubject(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}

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
		t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
		dm := &fakeFullPRDevmap{
			fakeBlastDevmap: fakeBlastDevmap{
				data: blastFixture{
					root: root, since: base, head: head, complete: true,
					seeds: []blastSym{{"a.go", "A", 0}, {"b.go", "B", 0}},
				}.json(t),
				byKind: map[mapclient.QueryKind]string{
					devmapext.QueryClones:   `{"groups":{"hidden":0,"items":[]},"resolution":"Available"}`,
					devmapext.QuerySuspects: `{"complete":true,"suspects":[]}`,
				},
			},
			advByKind: map[mapclient.QueryKind]mapclient.AdvancedResult{
				mapclient.QueryTrace: {
					Data:  json.RawMessage(`{"items":[],"hidden":0,"truncated":false}`),
					Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7},
				},
			},
			deadRes: mapclient.DeadResult{
				Index: &mapclient.Status{DBPath: "/tmp/wt/.devmap/devmap.sqlite", GenerationID: 7},
			},
		}
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string {
			return `{"summary":"clean","findings":[]}`
		})
		mod.noGateRigor = false
		mod.Deps.Devmap = func(context.Context, string) DevmapClient { return dm }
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
		if rec.Verdict != dc.VerdictPassed {
			t.Fatalf("verdict = %q, want %q (pr_verdict=%+v, pr_gate=%+v)", rec.Verdict, dc.VerdictPassed, res.Verdict, res.PRGate)
		}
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

// work.review.pr signs subject_hash and the criterion binding into the review
// record, so it must not sign what it did not check: a subject that does not
// name the checkout as reviewed is refused, a criterion id travels only with
// its digest, and the attestation repeats the binding beside head_sha.
func TestPRReviewRefusesUnboundSubjectAndCriterion(t *testing.T) {
	root, base, head1, head2 := makeTestGitRepo(t)
	subject, err := verify.WorkingTreeSubject(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	const otherSubject = "tree-sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	critDigest := strings.Repeat("ab", 32)

	refused := []struct {
		name   string
		params PRReviewParams
		want   string
	}{
		{"subject that is not the checkout's", PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2, SubjectHash: otherSubject}, "does not match"},
		{"subject while the checkout is not at head_sha", PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head1, SubjectHash: subject}, "not at head_sha"},
		{"criterion id without its digest", PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2, AcceptanceCriterionID: "AC-1"}, "given together"},
		{"criterion digest without its id", PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2, CriterionSHA256: critDigest}, "given together"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls := startFakeBedrock(t, func(int, recordedBedrockCall) string { return `{"summary":"ok","findings":[]}` })
			mod := &PRReviewModule{Deps: PRReviewDeps{
				NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
				AllowBuiltinRedaction: true,
			}, noGateRigor: true}
			tc.params.BudgetEnvelope = PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}
			tc.params.EgressConsent = &PRReviewEgressConsent{Approved: true}
			raw, err := json.Marshal(tc.params)
			if err != nil {
				t.Fatal(err)
			}
			_, rpcErr := mod.handleReviewPR(t.Context(), raw)
			if rpcErr == nil || rpcErr.Code != ErrBadRequest || !strings.Contains(rpcErr.Message, tc.want) {
				t.Fatalf("got %+v, want %s mentioning %q", rpcErr, ErrBadRequest, tc.want)
			}
			if len(*calls) != 0 {
				t.Fatalf("made %d reviewer call(s) for a refused binding, want 0", len(*calls))
			}
		})
	}

	t.Run("a dirty tracked tree is refused", func(t *testing.T) {
		dirtyRoot, dBase, _, dHead := makeTestGitRepo(t)
		dSubject, err := verify.WorkingTreeSubject(t.Context(), dirtyRoot)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dirtyRoot, "a.go"), []byte("package main\n\nfunc A() int { return 99 }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string { return `{"summary":"ok","findings":[]}` })
		raw, _ := json.Marshal(PRReviewParams{CheckoutPath: dirtyRoot, BaseSHA: dBase, HeadSHA: dHead, SubjectHash: dSubject,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}, EgressConsent: &PRReviewEgressConsent{Approved: true}})
		if _, rpcErr := mod.handleReviewPR(t.Context(), raw); rpcErr == nil || rpcErr.Code != ErrBadRequest {
			t.Fatalf("got %+v, want %s for a subject named over an edited checkout", rpcErr, ErrBadRequest)
		}
	})

	t.Run("a subject that cannot be computed is refused", func(t *testing.T) {
		orig := prReviewWorkingTreeSubject
		t.Cleanup(func() { prReviewWorkingTreeSubject = orig })
		prReviewWorkingTreeSubject = func(context.Context, string) (string, error) {
			return "", errors.New("sparse checkout")
		}
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string { return `{"summary":"ok","findings":[]}` })
		raw, _ := json.Marshal(PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2, SubjectHash: subject,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000}, EgressConsent: &PRReviewEgressConsent{Approved: true}})
		if _, rpcErr := mod.handleReviewPR(t.Context(), raw); rpcErr == nil || rpcErr.Code != ErrBadRequest {
			t.Fatalf("got %+v, want %s when the subject cannot be computed", rpcErr, ErrBadRequest)
		}
	})

	t.Run("the attestation carries the binding beside head_sha", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		mod := moduleAnswering(t, func(int) string { return "end_turn" }, func(int) string { return `{"summary":"ok","findings":[]}` })
		mod.Deps.SigningKeyID = "manvi-serve-test"
		mod.Deps.SigningKey = priv
		res := reviewOutcome(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head2,
			AcceptanceCriterionID: "AC-1", CriterionSHA256: critDigest, SubjectHash: subject})
		a := res.Attestation
		if a == nil {
			t.Fatal("no attestation")
		}
		if a.HeadSHA != head2 || a.AcceptanceCriterionID != "AC-1" || a.CriterionSHA256 != critDigest || a.SubjectHash != subject {
			t.Fatalf("attestation binding = head %q criterion %q/%q subject %q", a.HeadSHA, a.AcceptanceCriterionID, a.CriterionSHA256, a.SubjectHash)
		}
		if res.ReviewRecord.SubjectHash != subject {
			t.Fatalf("record subject = %q, want %q", res.ReviewRecord.SubjectHash, subject)
		}
		if err := VerifyPRReviewAttestation(*a, res.ReviewRecord.Signature, *res.PRGate, pub); err != nil {
			t.Fatalf("attestation does not verify: %v", err)
		}
		tampered := *a
		tampered.SubjectHash = otherSubject
		if err := VerifyPRReviewAttestation(tampered, res.ReviewRecord.Signature, *res.PRGate, pub); err == nil {
			t.Fatal("an attestation whose subject_hash was rewritten still verifies")
		}
	})
}
