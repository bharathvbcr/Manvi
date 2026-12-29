package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

const (
	// minPRReviewFitDiffBytes is the smallest diff worth asking reviewers
	// about. A ceiling that cannot carry this much is refused, not spent on a
	// review of a few lines.
	minPRReviewFitDiffBytes = 4 << 10
	// prReviewFitStep is the granularity the diff budget is searched in.
	prReviewFitStep = 1 << 10
	// minPRReviewOutputTokens is the least a default output allowance is
	// lowered to for a tight budget. A reviewer's default is its model's whole
	// output limit, which a small ceiling cannot reserve for every reviewer;
	// the allowance is lowered before the diff is cut, and never below this.
	// Measured on four pull requests, two reviewers together wrote at most
	// about 15k (Haiku 5.5) and 22k (Sonnet 5.5) output tokens, while a
	// reasoning model filled a 64k allowance per reviewer; at the old fixed
	// 2048 every reasoning review ended at max_tokens. A reviewer that
	// reaches the lowered allowance fails as truncated, and is reported so.
	minPRReviewOutputTokens = 16_384
	// prReviewOutputStep is the granularity an allowance is searched in.
	prReviewOutputStep = 1 << 10
	// prReviewWindowSafetyMargin reserves headroom for chat template framing,
	// role tokens, and tokenizer variance when fitting against a model's
	// ContextWindow.
	prReviewWindowSafetyMargin = 512
)

// PRReviewerAllowance is the output allowance one reviewer was given.
type PRReviewerAllowance struct {
	PersonaID string `json:"persona_id"`
	MaxTokens int    `json:"max_tokens"`
	// Requested is true when the persona set max_tokens itself. A requested
	// allowance is never changed.
	Requested bool `json:"requested,omitempty"`
	// LoweredForBudget is true when the default, the model's whole output
	// limit, was lowered so the budget could carry the review.
	LoweredForBudget bool `json:"lowered_for_budget,omitempty"`
}

// largestFittingAllowance is the largest allowance, in whole
// prReviewOutputStep steps from floor up to limit, for which fits holds, and
// false when none does. fits must be monotone: a smaller allowance reserves
// less.
func largestFittingAllowance(floor, limit int, fits func(int) bool) (int, bool) {
	best := -1
	lo, top := (floor+prReviewOutputStep-1)/prReviewOutputStep, limit/prReviewOutputStep
	if floor == limit {
		lo, top = 0, -1
		if fits(limit) {
			return limit, true
		}
	}
	for lo <= top {
		mid := (lo + top) / 2
		if fits(mid * prReviewOutputStep) {
			best, lo = mid*prReviewOutputStep, mid+1
		} else {
			top = mid - 1
		}
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

// outputFloor is the least a default allowance of limit tokens is lowered to.
func outputFloor(limit int) int { return min(minPRReviewOutputTokens, limit) }

// lowerOutputAllowances lowers every default allowance, together, to the
// largest value whose reservations fit; a requested allowance stays as it
// is. It reports whether the whole diff fits at or above the floor. When it
// does not, the defaults are left at their floors for the diff to be cut.
func lowerOutputAllowances(personas []PRReviewPersona, allowances []PRReviewerAllowance, fits func() bool) bool {
	limits := make([]int, len(personas))
	hi, floor, anyDefault := 0, 0, false
	for i := range personas {
		if allowances[i].Requested {
			continue
		}
		limits[i] = personas[i].MaxTokens
		hi = max(hi, limits[i])
		if !anyDefault || outputFloor(limits[i]) < floor {
			floor = outputFloor(limits[i])
		}
		anyDefault = true
	}
	if !anyDefault {
		return false
	}
	set := func(c int) {
		for i := range personas {
			if !allowances[i].Requested {
				personas[i].MaxTokens = min(limits[i], max(c, outputFloor(limits[i])))
			}
		}
	}
	best, ok := largestFittingAllowance(floor, hi, func(c int) bool { set(c); return fits() })
	if ok {
		set(best)
	} else {
		set(floor)
	}
	for i := range personas {
		if !allowances[i].Requested {
			allowances[i].MaxTokens = personas[i].MaxTokens
			allowances[i].LoweredForBudget = allowances[i].LoweredForBudget || personas[i].MaxTokens < limits[i]
		}
	}
	return ok
}

// fitOneCallAllowance lowers req's output allowance, at most to its floor,
// until the call's reservation fits what the ceiling has left. It reports
// false when even the floor does not fit; an unpriced call is left as it is
// for the ledger to judge.
func fitOneCallAllowance(ctx context.Context, ledger *budget.Ledger, provider *budget.Provider, ceiling int64, req *llm.Request) (bool, error) {
	snap, err := ledger.Snapshot(ctx)
	if err != nil {
		return false, fmt.Errorf("read budget ledger: %w", err)
	}
	// Committed counts reservations still in flight, as the ledger does when
	// it admits the call; leaving them out let a call fit here and then be
	// refused when a smaller allowance would have run.
	left := ceiling - snap.CommittedNanoUSD()
	limit := req.MaxTokens
	fits := func(c int) bool {
		r := *req
		r.MaxTokens = c
		n, err := provider.Estimate(r)
		return err == nil && n <= left
	}
	if _, err := provider.Estimate(*req); err != nil {
		return true, nil //nolint:nilerr // an unpriced call is not resized here: the ledger reserves for it and judges it
	}
	if fits(limit) {
		return true, nil
	}
	best, ok := largestFittingAllowance(outputFloor(limit), limit, fits)
	if !ok {
		return false, nil
	}
	req.MaxTokens = best
	return true, nil
}

// prQuoteRequirement closes every reviewer's system prompt. A finding is tied
// to the code by its quote (prAnchors.locate), and a persona whose own format
// leaves `quote` out was measured to get none back from any reviewer, so every
// finding went unanchored. This op owns that contract, so it states it last,
// after whatever format the persona spells out.
const prQuoteRequirement = `Every finding object must also carry "quote": the exact text of the line it is about, copied verbatim from the diff as shown (without the leading + or space and without surrounding backticks), "category": a short lowercase defect category (such as "security", "correctness", "error-handling", "concurrency", "performance", or "maintainability"), "confidence": "high", "medium", or "low", and "suggested_patch": an optional replacement code snippet for the quoted line(s) (or "" when no direct replacement applies). A finding without a quote cannot be placed on the code.`

// prReviewJSONSchema is the strict JSON Schema matching reviewReply.
var prReviewJSONSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["summary","findings"],"properties":{"summary":{"type":"string"},"findings":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["id","severity","category","confidence","path","line","quote","summary","suggested_patch"],"properties":{"id":{"type":"string"},"severity":{"type":"string","enum":["blocker","major","nit"]},"category":{"type":"string"},"confidence":{"type":"string","enum":["high","medium","low"]},"path":{"type":"string"},"line":{"type":"integer"},"quote":{"type":"string"},"summary":{"type":"string"},"suggested_patch":{"type":"string"}}}}}}`)

// prReviewResponseFormat returns the structured-output schema for a PR review
// reply. Providers that support OpenAI-compatible json_schema enforce it on
// the wire; adapters that do not support it ignore it.
func prReviewResponseFormat() *llm.ResponseFormat {
	return &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "pr_review_reply",
			Strict: true,
			Schema: append(json.RawMessage(nil), prReviewJSONSchema...),
		},
	}
}

// prReviewRequest is the request one reviewer is sent, its persona first. A
// reviewer that shares its material with another gets prReviewSharedRequest.
func prReviewRequest(p PRReviewPersona, userPrompt string) llm.Request {
	return llm.Request{
		Model:          p.Model,
		System:         strings.TrimRight(p.SystemPrompt, " \n") + "\n\n" + prQuoteRequirement,
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: userPrompt}}}},
		MaxTokens:      p.MaxTokens,
		ServiceTier:    p.InferenceTier,
		ResponseFormat: prReviewResponseFormat(),
	}
}

// knownCost is n when it was measured, and nothing when it was not: an
// unpriced call is never reported as one that cost zero.
func knownCost(n int64, known bool) *int64 {
	if !known {
		return nil
	}
	return &n
}

// prReviewSizer is what fitPRReview fits a review to. over is how far one
// reviewer's requests, at that many steps, exceed what the reviewer may use
// (zero or less fits), and false when the request cannot be sized; refuse is
// the error when even the smallest useful diff does not fit, given the
// overshoot of that diff and of the whole one. stepsCost is true when fewer
// steps make a review smaller, so the step allowance is worth lowering.
type prReviewSizer struct {
	over      func(r llm.Request, steps int) (int64, bool)
	refuse    func(leastOver, fullOver int64) *Error
	stepsCost bool
	// dropLookups stops over from keeping room for what the reviewers look up.
	dropLookups func()
}

// fitPRReviewToBudget lowers each reviewer's step allowance, and then cuts the
// diff, until every reviewer's reservation fits its equal share of what the
// ceiling has left. The share assumes each
// reviewer spends its whole reservation, so no reviewer can be refused for
// the spend of the ones before it. The ledger still enforces the ceiling on
// every call; this only decides, before any is made, how much diff the
// ceiling can carry.
//
// Without a price table for a reviewer's model nothing can be sized, and the
// scope is returned as it is for the ledger to judge, as before.
func (m *PRReviewModule) fitPRReviewToBudget(ctx context.Context, ledger *budget.Ledger, provider *budget.Provider, ceiling int64,
	steps prReviewerSteps, personas []PRReviewPersona, allowances []PRReviewerAllowance, request prReviewRequester,
	scope prDiffScope, pctx prContextView) (prDiffScope, prContextView, prReviewerSteps, *Error) {
	snap, err := ledger.Snapshot(ctx)
	if err != nil {
		return scope, pctx, steps, &Error{Code: ErrInternal, Message: fmt.Sprintf("read budget ledger: %v", err)}
	}
	// In-flight reservations count against the ceiling, as in
	// fitOneCallAllowance.
	available := ceiling - snap.CommittedNanoUSD()
	n := int64(len(personas))
	share := available / n
	sizer := prReviewSizer{
		stepsCost: true,
		over: func(r llm.Request, granted int) (int64, bool) {
			reserve, err := provider.Estimate(r)
			if err != nil {
				return 0, false
			}
			// Size each reviewer's reservation for every agent.Loop step it
			// may take.
			var totalReserve int64
			if n := int64(granted); reserve > 0 && n > math.MaxInt64/reserve {
				totalReserve = math.MaxInt64
			} else {
				totalReserve = reserve * n
			}
			return totalReserve - share, true
		},
		refuse: func(leastOver, fullOver int64) *Error {
			least, full := leastOver+share, fullOver+share
			return &Error{Code: ErrBudgetExceeded, Message: fmt.Sprintf(
				"budget ceiling %d nano-USD leaves %d for %d reviewer(s) (at least %d step(s) each), %d each; a review of the smallest useful diff (%d bytes) needs about %d each, "+
					"and the whole diff needs about %d each (%d in total), with every default output allowance lowered to %d tokens or its model's limit "+
					"and DevMap's clones, outlines, call-graph slices and dependent code left out",
				ceiling, max(available, 0), n, steps.floor(), max(share, 0), minPRReviewFitDiffBytes, least, full, full*n, minPRReviewOutputTokens)}
		},
	}
	return m.fitPRReview(sizer, steps, personas, allowances, request, scope, pctx)
}

// prReviewPromptTokens is a conservative token count for a request's prompt:
// one token per three bytes, rounded up, the estimate the enhancement calls
// make against a local model's window.
func prReviewPromptTokens(r llm.Request) int64 {
	n := len(r.System)
	for _, msg := range r.Messages {
		for _, block := range msg.Content {
			if t, ok := block.(llm.TextBlock); ok {
				n += len(t.Text)
			}
		}
	}
	if r.ResponseFormat != nil && r.ResponseFormat.JSONSchema != nil {
		n += len(r.ResponseFormat.JSONSchema.Schema)
	}
	for _, t := range r.Tools {
		n += len(t.Name) + len(t.Description) + len(t.InputSchema)
	}
	return int64(n+2) / 3
}

// prReviewEffectiveWindow subtracts a modest prompt-overhead safety margin
// from window so chat-template framing and tokenizer variance never push an
// outbound request past the model's context limit.
func prReviewEffectiveWindow(window int64) int64 {
	margin := min(int64(prReviewWindowSafetyMargin), window/16)
	return window - margin
}

// fitPRReviewToContextWindow bounds an unpriced review (a loopback local
// model server, which publishes no prices for the ledger to size by) by each
// reviewer model's context window instead: every request's prompt plus its
// output allowance must fit the window, cut the same way a budget cuts it. A
// model whose window is not known is refused rather than sent an unbounded
// payload.
func (m *PRReviewModule) fitPRReviewToContextWindow(provider llm.Provider, steps prReviewerSteps, personas []PRReviewPersona, allowances []PRReviewerAllowance,
	request prReviewRequester, scope prDiffScope, pctx prContextView) (prDiffScope, prContextView, *Error) {
	windows := make(map[string]int64, len(personas))
	for _, p := range personas {
		c, ok := provider.Capability(p.Model)
		if !ok || c.ContextWindow <= 0 {
			return scope, pctx, badRequest("persona %q model %q on provider %q has no known context window, so its review could not be bounded; declare it (llm.local.context_window) or pick a model the server reports one for",
				p.ID, p.Model, provider.Name())
		}
		windows[p.Model] = prReviewEffectiveWindow(int64(c.ContextWindow))
	}
	return m.fitPRReviewToWindowMap(windows, steps, personas, allowances, request, scope, pctx)
}

// fitPRReviewToKnownContextWindows enforces ContextWindow bounds for metered
// providers whose models declare a positive ContextWindow. Models without a
// declared window are left unconstrained so budget-only stubs remain valid.
func (m *PRReviewModule) fitPRReviewToKnownContextWindows(provider llm.Provider, steps prReviewerSteps, personas []PRReviewPersona, allowances []PRReviewerAllowance,
	request prReviewRequester, scope prDiffScope, pctx prContextView) (prDiffScope, prContextView, *Error) {
	windows := make(map[string]int64, len(personas))
	for _, p := range personas {
		if c, ok := provider.Capability(p.Model); ok && c.ContextWindow > 0 {
			windows[p.Model] = prReviewEffectiveWindow(int64(c.ContextWindow))
		}
	}
	if len(windows) == 0 {
		return scope, pctx, nil
	}
	return m.fitPRReviewToWindowMap(windows, steps, personas, allowances, request, scope, pctx)
}

func (m *PRReviewModule) fitPRReviewToWindowMap(windows map[string]int64, steps prReviewerSteps, personas []PRReviewPersona, allowances []PRReviewerAllowance,
	request prReviewRequester, scope prDiffScope, pctx prContextView) (prDiffScope, prContextView, *Error) {
	lookups := true
	sizer := prReviewSizer{
		dropLookups: func() { lookups = false },
		over: func(r llm.Request, _ int) (int64, bool) {
			window, ok := windows[r.Model]
			if !ok {
				return 0, true
			}
			need := prReviewPromptTokens(r) + int64(r.MaxTokens)
			if lookups {
				need += prReviewToolReserve(r, window)
			}
			return need - window, true
		},
		refuse: func(leastOver, fullOver int64) *Error {
			return badRequest("the review does not fit the reviewer model's context window: the smallest useful diff (%d bytes) overshoots it by about %d tokens and the whole diff by about %d, "+
				"with every default output allowance lowered to %d tokens or its model's limit and DevMap's clones, outlines, call-graph slices and dependent code left out",
				minPRReviewFitDiffBytes, leastOver, fullOver, minPRReviewOutputTokens)
		},
	}
	scope, pctx, _, fitErr := m.fitPRReview(sizer, steps, personas, allowances, request, scope, pctx)
	return scope, pctx, fitErr
}

// fitPRReview cuts the diff until every reviewer's request fits sizer. A
// request that cannot be sized leaves the scope as it is.
func (m *PRReviewModule) fitPRReview(sizer prReviewSizer, steps prReviewerSteps, personas []PRReviewPersona, allowances []PRReviewerAllowance,
	request prReviewRequester, scope prDiffScope, pctx prContextView) (prDiffScope, prContextView, prReviewerSteps, *Error) {
	if k := len(scope.Slices); k > 0 {
		pctx.report.Slices = &PRDevMapContextPart{Status: PRDevMapImpactUsed, Files: k, Items: PRImpactCount{Shown: k, Total: k}}
	}

	// worst is the largest overshoot any reviewer's request would make, at the
	// step allowance in steps.
	worst := func(s prDiffScope, c prContextView) (int64, bool) {
		var w int64
		first := true
		for _, p := range personas {
			o, ok := sizer.over(request(p, s, c, steps), steps.granted)
			if !ok {
				return 0, false
			}
			if first || o > w {
				w, first = o, false
			}
		}
		return w, true
	}
	full, sized := worst(scope, pctx)
	if !sized || full <= 0 {
		return scope, pctx, steps, nil
	}
	// A default allowance is the model's whole output limit; lowering it
	// costs a reasoning reviewer headroom, cutting the diff costs it the code.
	// The allowance goes first, to its floor, and only then the diff.
	// lowerOutputAllowances reads each default's limit from the persona, so
	// every attempt starts from the allowances as they were given.
	given := make([]int, len(personas))
	for i := range personas {
		given[i] = personas[i].MaxTokens
	}
	fitsWhole := func(s prDiffScope, c prContextView) bool {
		for i := range personas {
			personas[i].MaxTokens = given[i]
		}
		if lowerOutputAllowances(personas, allowances, func() bool {
			w, ok := worst(s, c)
			return ok && w <= 0
		}) {
			return true
		}
		w, ok := worst(s, c)
		return ok && w <= 0
	}
	// Steps go before the context and the diff: a step a reviewer may never
	// use reserves as much as the one that reads the whole prompt. Only as
	// many are given up as the review needs, and the floor is tried first, so
	// a review that cannot fit is known at once.
	fitsAtSomeStep := func(s prDiffScope, c prContextView) bool {
		if !sizer.stepsCost {
			return fitsWhole(s, c)
		}
		steps.granted = steps.asked
		if fitsWhole(s, c) {
			return true
		}
		floor := steps.floor()
		if floor == steps.asked {
			return false
		}
		steps.granted = floor
		if !fitsWhole(s, c) {
			return false
		}
		for steps.granted = steps.asked - 1; steps.granted > floor; steps.granted-- {
			if fitsWhole(s, c) {
				return true
			}
		}
		return fitsWhole(s, c)
	}
	if fitsAtSomeStep(scope, pctx) {
		return scope, pctx, steps, nil
	}
	// The code under review comes before context about it. Outlines of files
	// already left out go first, then copies of the changed code, and the
	// diff is cut only once none of them is left. Cutting the diff first, as this
	// used to, also fed itself: every file cut gained an outline in the
	// prompt, which left less room for the diff, so on two benchmark pull
	// requests reviewers with DevMap saw 5 files where reviewers without it
	// saw 40 and 18. The caller's own call-graph slices are context too, and
	// go last of the three, before any of the diff.
	lean, leanScope := pctx, scope
	for _, drop := range []func(prDiffScope, prContextView) (prDiffScope, prContextView){
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) { return s, c.withoutSkeletons() },
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) { return s, c.withoutSuspects() },
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) { return s, c.withoutDead() },
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) { return s, c.withoutTraces() },
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) { return s, c.withoutClones() },
		withoutSlices,
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) {
			return s, c.withoutDependents(false)
		},
		func(s prDiffScope, c prContextView) (prDiffScope, prContextView) {
			return s, c.withoutDependents(true)
		},
	} {
		leanScope, lean = drop(leanScope, lean)
		if fitsAtSomeStep(leanScope, lean) {
			return leanScope, lean, steps, nil
		}
	}
	// Room for code a reviewer may look up is the last thing to go: it never
	// costs a line of the diff.
	if sizer.dropLookups != nil {
		sizer.dropLookups()
		if fitsAtSomeStep(leanScope, lean) {
			return leanScope, lean, steps, nil
		}
	}
	full, _ = worst(leanScope, lean)

	// Largest diff, in whole steps, whose prompts all fit. The context left
	// is the same for every cut, so one search settles it.
	best := -1
	lo, top := 0, len(leanScope.DiffText)/prReviewFitStep
	for lo <= top {
		mid := (lo + top) / 2
		if w, ok := worst(leanScope.repacked(mid*prReviewFitStep), lean); ok && w <= 0 {
			best, lo = mid*prReviewFitStep, mid+1
		} else {
			top = mid - 1
		}
	}
	if best < minPRReviewFitDiffBytes {
		least, _ := worst(leanScope.repacked(minPRReviewFitDiffBytes), lean)
		return scope, pctx, steps, sizer.refuse(least, full)
	}
	return leanScope.repacked(best), lean, steps, nil
}

// prContextBudgetReason is why the fit left a DevMap context part out.
const prContextBudgetReason = "left out so the budget could carry more of the diff: the code under review comes before context about it"

// withoutSkeletons is c with the outlines of left-out files dropped for the
// budget, and the report saying so.
func (c prContextView) withoutSkeletons() prContextView {
	if len(c.skeletons) == 0 && !hasPRPromptCoverageGap(c.report.Skeletons) {
		return c
	}
	c.skeletons = nil
	c.report.Skeletons = droppedForBudget(c.report.Skeletons)
	return c
}

// withoutSuspects is c with commit suspects dropped for the budget.
func (c prContextView) withoutSuspects() prContextView {
	if len(c.suspects) == 0 && (c.report.Suspects == nil || !hasPRPromptCoverageGap(*c.report.Suspects)) {
		return c
	}
	c.suspects = nil
	if c.report.Suspects != nil {
		dropped := droppedForBudget(*c.report.Suspects)
		c.report.Suspects = &dropped
	}
	return c
}

// withoutDead is c with dead-symbol context dropped for the budget.
func (c prContextView) withoutDead() prContextView {
	if len(c.dead) == 0 && (c.report.Dead == nil || !hasPRPromptCoverageGap(*c.report.Dead)) {
		return c
	}
	c.dead = nil
	if c.report.Dead != nil {
		dropped := droppedForBudget(*c.report.Dead)
		c.report.Dead = &dropped
	}
	return c
}

// withoutTraces is c with call-graph traces dropped for the budget.
func (c prContextView) withoutTraces() prContextView {
	if len(c.traces) == 0 && (c.report.Traces == nil || !hasPRPromptCoverageGap(*c.report.Traces)) {
		return c
	}
	c.traces = nil
	if c.report.Traces != nil {
		dropped := droppedForBudget(*c.report.Traces)
		c.report.Traces = &dropped
	}
	return c
}

// withoutClones is c with the copies of the changed code dropped for the
// budget, and the report saying so.
func (c prContextView) withoutClones() prContextView {
	if len(c.clones) == 0 && !hasPRPromptCoverageGap(c.report.Clones) {
		return c
	}
	c.clones = nil
	c.report.Clones = droppedForBudget(c.report.Clones)
	return c
}

// droppedForBudget reports a part that was found but not shown: what DevMap
// found stays counted in Total, nothing is shown, and the omission is recorded
// as an explicit coverage gap.
func droppedForBudget(p PRDevMapContextPart) PRDevMapContextPart {
	p.Status = PRDevMapImpactSkipped
	p.Reason = prContextBudgetReason
	p.Items.Shown = 0
	const gap = "shed for token budget: " + prContextBudgetReason
	if !slices.Contains(p.CoverageGaps, gap) {
		p.CoverageGaps = append(p.CoverageGaps, gap)
	}
	return p
}

// withoutSlices is the scope without the call-graph slices the caller sent,
// and c's report saying the budget left them out.
func withoutSlices(s prDiffScope, c prContextView) (prDiffScope, prContextView) {
	if len(s.Slices) == 0 {
		return s, c
	}
	s.Slices = nil
	if c.report.Slices != nil {
		dropped := droppedForBudget(*c.report.Slices)
		c.report.Slices = &dropped
	}
	return s, c
}

// maxPRReviewToolBytes is the most a reviewer's tools may return over a review.
const maxPRReviewToolBytes = 64 << 10

// prReviewToolReserve is the part of a window, in tokens, kept for what a
// reviewer looks up, as long as the diff fits beside it. The allowance hands out
// what is left either way.
func prReviewToolReserve(r llm.Request, window int64) int64 {
	if len(r.Tools) == 0 {
		return 0
	}
	return min(window/10, maxPRReviewToolBytes/3)
}

// prReviewToolAllowance is how many bytes each reviewer's tools may return over
// its whole review, for requests already fitted at steps each.
//
// What a tool returns is sent again on every later step. A call is admitted at
// a token a byte but, once answered, counts what it used, at most about a token
// per three bytes. So the most a tool may return is what still admits the last
// step when every earlier one was as large as it can be and used its whole
// output allowance. Both are asked of the price table, because one that charges
// more for a long prompt charges more for all of it. A model that is not priced
// is bound by its context window instead.
func (m *PRReviewModule) prReviewToolAllowance(ctx context.Context, ledger *budget.Ledger, metered *budget.Provider, provider llm.Provider,
	ceiling int64, steps int, reqs []llm.Request) (int, error) {
	allow := int64(maxPRReviewToolBytes)
	var share int64
	if metered != nil {
		if ledger == nil {
			return 0, errors.New("a metered review has no budget ledger")
		}
		snap, err := ledger.Snapshot(ctx)
		if err != nil {
			return 0, fmt.Errorf("read budget ledger: %w", err)
		}
		share = (ceiling - snap.CommittedNanoUSD()) / int64(len(reqs))
	}
	for _, r := range reqs {
		if c, ok := provider.Capability(r.Model); ok && c.ContextWindow > 0 {
			allow = min(allow, 3*(prReviewEffectiveWindow(int64(c.ContextWindow))-prReviewPromptTokens(r)-int64(r.MaxTokens)))
		}
		if metered == nil {
			continue
		}
		prices, ok := metered.PriceOf(r.Model)
		if !ok {
			continue // unpriced: the ledger judges it
		}
		// Escapes, and the messages a result travels in, count too.
		admits := func(g int64) bool {
			grown := r
			grown.System += strings.Repeat("x", int(g+g/8)+512*max(steps-1, 0))
			last, err := metered.Estimate(grown)
			if err != nil {
				return false
			}
			settled, err := prices.ReserveForTier(r.ServiceTier, int(prReviewPromptTokens(grown)), r.MaxTokens)
			return err == nil && int64(steps-1)*settled+last <= share
		}
		lo, hi := int64(0), max(allow, 0)
		for lo < hi {
			if mid := (lo + hi + 1) / 2; admits(mid) {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		allow = lo
	}
	return int(max(allow, 0)), nil
}
