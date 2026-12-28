package serve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// fitCase sizes one two-reviewer review the way RunPRReview does, with a
// context worth dropping and a verification section in the prompt.
type fitCase struct {
	scope   prDiffScope
	pctx    prContextView
	metered *budget.Provider
	request prReviewRequester
}

func newFitCase(t *testing.T) *fitCase {
	t.Helper()
	root, base, head := budgetRepo(t, 6, 6<<10)
	scope, err := buildPRDiffScope(context.Background(), root, base, head, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	used := func() PRDevMapContextPart {
		return PRDevMapContextPart{Status: PRDevMapImpactUsed, Items: PRImpactCount{Shown: 1, Total: 1}}
	}
	verification := PRReviewVerification{Checks: []PRVerificationCheck{{
		Name: "lint", Kind: PRCheckKindRequiredCheck, Status: PRCheckFailed, Reason: strings.Repeat("reason ", 500),
	}}}
	return &fitCase{
		scope: scope,
		pctx: prContextView{
			report:    PRDevMapContext{Clones: used(), Skeletons: used()},
			clones:    []prCloneGroup{{kind: "Structural", changed: "f00.go::x", copies: []prCloneCopy{{path: "z.go", name: "x", source: strings.Repeat("clone line\n", 800)}}}},
			skeletons: []prSkeleton{{path: "big.go", lines: []string{strings.Repeat("function big.go::Handle ", 300)}}},
		},
		metered: &budget.Provider{Inner: bedrock.New(bedrock.Config{Region: "us-east-1"}, nil)},
		request: func(p PRReviewPersona, s prDiffScope, c prContextView, steps prReviewerSteps) llm.Request {
			return prReviewRequest(p, prPersonaLine(p)+buildPRReviewMaterial(prResolvedRubric{}, PRReviewParams{}, s, prgate.Report{}, PRReviewCoverage{}, verification, c, "")+steps.promptNote())
		},
	}
}

func fitPersonas() ([]PRReviewPersona, []PRReviewerAllowance) {
	limit := prReviewOutputTokens(bedrock.DefaultModel, 0)
	ps, as := []PRReviewPersona{}, []PRReviewerAllowance{}
	for _, id := range []string{"one", "two"} {
		ps = append(ps, PRReviewPersona{ID: id, Persona: id, SystemPrompt: "review", Model: bedrock.DefaultModel, MaxTokens: limit, InferenceTier: llm.ServiceTierFlex})
		as = append(as, PRReviewerAllowance{PersonaID: id, MaxTokens: limit})
	}
	return ps, as
}

// cost is what steps calls of the larger reviewer's request reserve.
func (f *fitCase) cost(t *testing.T, personas []PRReviewPersona, s prDiffScope, c prContextView, steps prReviewerSteps) int64 {
	t.Helper()
	var most int64
	for _, p := range personas {
		n, err := f.metered.Estimate(f.request(p, s, c, steps))
		if err != nil {
			t.Fatal(err)
		}
		most = max(most, n)
	}
	return most * int64(steps.granted)
}

// costAtFloor is cost with every output allowance already at its floor.
func (f *fitCase) costAtFloor(t *testing.T, c prContextView, steps prReviewerSteps) int64 {
	t.Helper()
	personas, _ := fitPersonas()
	for i := range personas {
		personas[i].MaxTokens = outputFloor(personas[i].MaxTokens)
	}
	return f.cost(t, personas, f.scope, c, steps)
}

type fitted struct {
	scope    prDiffScope
	pctx     prContextView
	steps    prReviewerSteps
	personas []PRReviewPersona
}

func (f *fitCase) fit(t *testing.T, ceiling int64, asked int) (fitted, *Error) {
	t.Helper()
	ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.json"), ceiling)
	if err != nil {
		t.Fatal(err)
	}
	personas, allowances := fitPersonas()
	mod := &PRReviewModule{}
	s, c, steps, fitErr := mod.fitPRReviewToBudget(t.Context(), ledger, f.metered, ceiling, newPRReviewerSteps(asked), personas, allowances, f.request, f.scope, f.pctx)
	return fitted{s, c, steps, personas}, fitErr
}

func (f fitted) wholeContext() bool { return len(f.pctx.clones) == 1 && len(f.pctx.skeletons) == 1 }

// Over budget, the step allowance is what goes first, only as far as needed;
// then the context, then the diff.
func TestATightBudgetLowersStepsBeforeContextAndDiff(t *testing.T) {
	f := newFitCase(t)
	at := func(granted int) prReviewerSteps { return prReviewerSteps{granted: granted, asked: 6} }
	noContext := f.pctx.withoutSkeletons().withoutClones()

	check := func(name string, ceiling int64, wantSteps int, wantContext, wantDiff bool) {
		t.Helper()
		got, fitErr := f.fit(t, ceiling, 6)
		if fitErr != nil {
			t.Fatalf("%s: refused: %+v", name, fitErr)
		}
		if got.steps != at(wantSteps) {
			t.Errorf("%s: steps = %+v, want %d of 6", name, got.steps, wantSteps)
		}
		if got.wholeContext() != wantContext {
			t.Errorf("%s: whole context kept = %v, want %v", name, got.wholeContext(), wantContext)
		}
		if whole := got.scope.DiffText == f.scope.DiffText; whole != wantDiff {
			t.Errorf("%s: whole diff kept = %v, want %v", name, whole, wantDiff)
		}
		if spend := f.cost(t, got.personas, got.scope, got.pctx, got.steps); spend > ceiling/2 {
			t.Errorf("%s: each reviewer reserves %d, over its share of %d", name, spend, ceiling/2)
		}
	}
	check("everything fits", 100*f.costAtFloor(t, f.pctx, at(6)), 6, true, true)
	check("six steps at the lowest output allowance", 2*f.costAtFloor(t, f.pctx, at(6)), 6, true, true)
	for granted := 5; granted >= minPRReviewerSteps; granted-- {
		check(fmt.Sprintf("just enough for %d steps", granted), 2*f.costAtFloor(t, f.pctx, at(granted)), granted, true, true)
	}
	check("just short of two steps with the context", 2*f.costAtFloor(t, f.pctx, at(2))-2, 2, false, true)
	check("just enough for two steps without the context", 2*f.costAtFloor(t, noContext, at(2)), 2, false, true)
	check("just short of the whole diff", 2*f.costAtFloor(t, noContext, at(2))-2, 2, false, false)
}

// One step is a review with no tools to call: nothing to lower, and nothing
// said about it.
func TestABudgetNeverLowersASingleStep(t *testing.T) {
	f := newFitCase(t)
	one := newPRReviewerSteps(1)
	got, fitErr := f.fit(t, 2*f.costAtFloor(t, f.pctx, one)-2, 1)
	if fitErr != nil {
		t.Fatalf("refused: %+v", fitErr)
	}
	if got.steps != one || got.steps.promptNote() != "" || got.steps.recordNote() != "" {
		t.Fatalf("steps = %+v (notes %q, %q), want the one step untouched", got.steps, got.steps.promptNote(), got.steps.recordNote())
	}
	if got.wholeContext() {
		t.Error("the context was kept in a review that does not fit with it")
	}
}

// The window fit does not depend on steps, and must not hand back the ones
// the budget took.
func TestAContextWindowFitKeepsTheStepsAndCountsTheVerificationSection(t *testing.T) {
	f := newFitCase(t)
	steps := prReviewerSteps{granted: 3, asked: 6}
	personas, allowances := fitPersonas()
	for i := range personas {
		personas[i].MaxTokens = outputFloor(personas[i].MaxTokens)
		allowances[i].Requested = true
	}
	whole := f.request(personas[0], f.scope, f.pctx, steps)
	window := prReviewPromptTokens(whole) + int64(whole.MaxTokens) - 1 // one token short of the whole prompt
	mod := &PRReviewModule{}
	s, c, fitErr := mod.fitPRReviewToWindowMap(map[string]int64{bedrock.DefaultModel: window}, steps, personas, allowances, f.request, f.scope, f.pctx)
	if fitErr != nil {
		t.Fatalf("refused: %+v", fitErr)
	}
	for _, p := range personas {
		req := f.request(p, s, c, steps)
		if n := prReviewPromptTokens(req) + int64(req.MaxTokens); n > window {
			t.Errorf("%s: the request needs %d tokens of a %d-token window", p.ID, n, window)
		}
	}
	if len(c.skeletons) != 0 || len(c.clones) != 1 || s.DiffText != f.scope.DiffText {
		t.Error("one token too many should cost the outlines and nothing else")
	}
}

// What the budget sizes is what is sent, verification section included. The
// section is written after the sizing prompt was, so a review near its ceiling
// used to reserve more than its share.
func TestPRReviewSizesTheVerificationSectionItSends(t *testing.T) {
	root, base, head := budgetRepo(t, 1, 1<<10)
	checks := []PRRequiredCheck{{Name: "lint", Command: []string{"true"}}}
	review := func(ceiling int64) (Response, []recordedBedrockCall) {
		mod, calls := reviewModuleWith(t, nil)
		mod.Deps.MaxReviewerSteps = 1
		mod.Deps.RunVerificationCmd = func(context.Context, string, []string, time.Duration) PRVerifyCmdResult {
			return PRVerifyCmdResult{ExitCode: 1, Output: strings.Repeat("FAIL ", 100), Err: errors.New("exit status 1")}
		}
		resp := reviewRaw(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, RequiredChecks: checks,
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: ceiling}})
		return resp, *calls
	}
	metered := &budget.Provider{Inner: bedrock.New(bedrock.Config{Region: "us-east-1"}, nil)}
	reserved := func(call recordedBedrockCall) int64 {
		t.Helper()
		req := prReviewRequest(PRReviewPersona{Model: bedrock.DefaultModel, MaxTokens: call.InferenceConfig.MaxTokens, InferenceTier: llm.ServiceTierFlex}, call.Messages[0].Content[0].Text)
		req.System = call.System[0].Text
		n, err := metered.Estimate(req)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	resp, calls := review(5_000_000_000)
	if !resp.OK || len(calls) != 2 {
		t.Fatalf("generous review: ok=%v calls=%d err=%+v", resp.OK, len(calls), resp.Error)
	}
	// The reviewer with the longer prompt is the one the fit has to satisfy.
	whole := slices.MaxFunc(calls, func(a, b recordedBedrockCall) int { return cmp.Compare(reserved(a), reserved(b)) })
	prompt := whole.Messages[0].Content[0].Text
	_, section, found := strings.Cut(prompt, "--- Verification evidence")
	if !found || len(section) < 500 {
		t.Fatalf("the verification section is %d bytes; too small for this test to tell", len(section))
	}
	// At the lowest output allowance the ceiling is all prompt, so nothing
	// else can hide a prompt that is larger than what was sized.
	whole.InferenceConfig.MaxTokens = outputFloor(whole.InferenceConfig.MaxTokens)
	need := reserved(whole)
	// Room for that prompt without the section, not with it:
	// sized without it, both would be sent and refused.
	bare := whole
	bare.Messages = slices.Clone(whole.Messages)
	bare.Messages[0].Content = slices.Clone(whole.Messages[0].Content)
	bare.Messages[0].Content[0].Text = strings.TrimSuffix(prompt, "--- Verification evidence"+section)
	ceiling := 2 * reserved(bare)
	if ceiling >= 2*need {
		t.Fatalf("the section costs nothing (%d, %d); this test could not tell", ceiling, 2*need)
	}
	if resp, calls := review(ceiling); resp.OK || len(calls) != 0 || resp.Error.Code != ErrBudgetExceeded || !strings.Contains(resp.Error.Message, "needs about") {
		t.Fatalf("ceiling %d, too small for the section: ok=%v calls=%d err=%+v; want a refusal before any call", ceiling, resp.OK, len(calls), resp.Error)
	}
	resp, calls = review(2 * need)
	if !resp.OK || len(calls) != 2 {
		t.Fatalf("ceiling %d, just enough: ok=%v calls=%d err=%+v", 2*need, resp.OK, len(calls), resp.Error)
	}
	for i, call := range calls {
		if got := reserved(call); got > need {
			t.Errorf("reviewer %d's request reserves %d, over its share of %d", i, got, need)
		}
		if !strings.HasSuffix(call.Messages[0].Content[0].Text, "--- Verification evidence"+section) {
			t.Errorf("reviewer %d was not sent the same verification section", i)
		}
	}
}

// echoGrepClient answers every search with a different short match, so no
// repeated-result guard ends a looping reviewer early.
type echoGrepClient struct{}

func (echoGrepClient) Search(_ context.Context, req dcgrep.Request) (*dcgrep.Result, error) {
	return &dcgrep.Result{OK: true, Matches: []dcgrep.Match{{Path: "a.go", LineNumber: 1, Line: "match for " + req.Pattern}}}, nil
}

// A review whose steps were lowered tells each reviewer its limit, holds it to
// that limit, checks the isolation claim against it and says so in the signed
// record.
func TestLoweredStepsBindTheReviewerAndAreRecorded(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	run := func(ceiling int64) (PRReviewResult, map[string]int, []string) {
		t.Helper()
		var (
			mu      sync.Mutex
			calls   = map[string]int{}
			prompts = []string{}
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload recordedBedrockCall
			_ = json.NewDecoder(io.LimitReader(r.Body, 16<<20)).Decode(&payload)
			who := "done"
			if strings.Contains(payload.System[0].Text, "PERSONA-LOOP") {
				who = "loop"
			}
			mu.Lock()
			calls[who]++
			n := calls[who]
			prompts = append(prompts, payload.Messages[0].Content[0].Text)
			mu.Unlock()
			frames := [][2]string{{"messageStart", `{"role":"assistant"}`}}
			if who == "loop" {
				frames = append(frames, [][2]string{
					{"contentBlockStart", fmt.Sprintf(`{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"g%d","name":"review_grep"}}}`, n)},
					{"contentBlockDelta", fmt.Sprintf(`{"contentBlockIndex":0,"delta":{"toolUse":{"input":"{\"pattern\":\"x%d\"}"}}}`, n)},
					{"contentBlockStop", `{"contentBlockIndex":0}`},
					{"messageStop", `{"stopReason":"tool_use"}`},
				}...)
			} else {
				frames = append(frames, [][2]string{
					{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"{\"summary\":\"ok\",\"findings\":[]}"}}`},
					{"messageStop", `{"stopReason":"end_turn"}`},
				}...)
			}
			frames = append(frames, [2]string{"metadata", `{"usage":{"inputTokens":100,"outputTokens":20},"serviceTier":{"type":"flex"}}`})
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			for _, f := range frames {
				_, _ = w.Write(encodeConverseFrame(t, f[0], []byte(f[1])))
			}
		}))
		defer srv.Close()
		mod := &PRReviewModule{Deps: PRReviewDeps{
			NewBedrock:            func() llm.Provider { return fakeBedrockProvider(srv) },
			AllowBuiltinRedaction: true,
			GrepClient:            func(string) PRReviewGrepClient { return echoGrepClient{} },
			MaxReviewerSteps:      6,
		}, noGateRigor: true}
		res, rpcErr := mod.RunPRReview(t.Context(), PRReviewParams{
			CheckoutPath: root, BaseSHA: base, HeadSHA: head,
			Personas: []PRReviewPersona{
				{ID: "loop", Persona: "loop", SystemPrompt: "PERSONA-LOOP reviewer: return JSON findings."},
				{ID: "done", Persona: "done", SystemPrompt: "PERSONA-DONE reviewer: return JSON findings."},
			},
			BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: ceiling},
			EgressConsent:  &PRReviewEgressConsent{Approved: true},
		})
		if rpcErr != nil {
			t.Fatalf("ceiling %d: %+v", ceiling, rpcErr)
		}
		return res, calls, prompts
	}

	res, calls, prompts := run(50_000_000_000)
	if calls["loop"] != 6 || strings.Contains(res.ReviewRecord.Isolation.Detail, "lowered") || strings.Contains(strings.Join(prompts, ""), "Reply limit") {
		t.Fatalf("generous review: %d looping calls, detail %q; want 6 and no word of a lower limit", calls["loop"], res.ReviewRecord.Isolation.Detail)
	}

	// Room for three steps of a small prompt at the lowest output allowance,
	// not for four.
	res, calls, prompts = run(2 * (3*reserveFor(t, 12<<10) + reserveFor(t, 1)/2))
	if calls["loop"] != 3 {
		t.Errorf("the looping reviewer made %d calls, want the 3 it was granted", calls["loop"])
	}
	iso := res.ReviewRecord.Isolation
	if iso.Probe != dc.IsolationPassed || !strings.Contains(iso.Detail, "from 6 steps to 3") {
		t.Errorf("isolation = %+v, want it passed and naming the lowered allowance", iso)
	}
	for _, p := range prompts {
		if !strings.Contains(p, "at most 3 replies in total") || !strings.HasPrefix(p, "Persona: ") {
			t.Errorf("a reviewer was not told its limit:\n%s", p)
		}
	}
}

// Room for lookups is not worth a line of the diff, or the review.
func TestPRWindowFitGivesUpLookupsBeforeTheDiff(t *testing.T) {
	kept := func(window int64, reserve bool) int {
		f := newFitCase(t)
		request := func(p PRReviewPersona, s prDiffScope, c prContextView, steps prReviewerSteps) llm.Request {
			r := f.request(p, s, c, steps)
			if reserve {
				r.Tools = []llm.ToolSchema{{Name: "t"}}
			}
			return r
		}
		personas, allowances := fitPersonas()
		s, _, err := (&PRReviewModule{}).fitPRReviewToWindowMap(map[string]int64{bedrock.DefaultModel: window}, newPRReviewerSteps(1), personas, allowances, request, f.scope, f.pctx)
		if err != nil {
			return -1
		}
		return len(s.DiffText)
	}
	for _, window := range []int64{20500, 24000, 27000, 32000, 36000} {
		if with, without := kept(window, true), kept(window, false); with < without-prReviewFitStep {
			t.Errorf("window %d: %d bytes of diff with tools, %d without", window, with, without)
		}
	}
}
