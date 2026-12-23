package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Compaction shortens tool results to keep a turn inside the model's context
// window. Three properties make it safe, and each one is a defect this file
// was written to remove.
//
// It is *durable*. A compaction is appended to the session log and applied by
// the projection, so the history the model receives is the history the log
// describes. The previous implementation rewrote messages on the way out of the
// pre-step waterfall, which meant the log recorded a request that was never
// sent — and the model-visible-means-logged assertion, which is on by default,
// failed the moment compaction touched a multi-line tool result.
//
// It is *one-way*. A result compacted once keeps that exact text for the rest
// of the session. Recomputing it every step, as the old tiers did, changed the
// prompt prefix on every step.
//
// And it aims *past* the threshold rather than at it. A local server's KV cache
// is keyed on an unchanged token prefix: editing history invalidates it and
// costs a full re-prefill, measured at 120s for a 14.7k-token prompt on a 27B
// at 4-bit. Compaction that lands exactly on the threshold re-triggers almost
// immediately and pays that cost again. Landing well under it makes compaction
// a rare event, which is the only way it is affordable at all.

// On a provider that binds thinking to history, none of this runs.
//
// Anthropic signs each thinking block to the system prompt, the tools and every
// message before it, so rewriting an earlier tool result is an edit that
// invalidates every block after it (a 400 on an enforced account, the silent
// loss of that reasoning otherwise). The planner below is the client-side
// rewrite; for that provider the same job is done by the API's server-side
// context editing, which the history-editing check does not count as an edit
// because it compares the conversation as the client sent it (claude-api skill,
// shared/model-migration.md, "Breaking change 3": "server-side compaction and
// context editing ... don't count as edits"). The Anthropic adapter sends
// context_management with the clear_tool_uses_20250919 strategy under beta
// context-management-2025-06-27 (llm/anthropic.ContextEditsFor).
//
// What each operation of this file becomes there:
//
//	head-and-tail text cut of an old tool result   clear_tool_uses_20250919: the
//	    server replaces the whole result with placeholder text and keeps the
//	    most recent tool uses. Coarser, because the head and tail are not kept.
//	image removal with a notice (ImageRemovalMarker)   the same strategy: images
//	    are part of the cleared result and the placeholder stands in for the notice.
//	protected tail (ProtectedTail messages)   the strategy's keep, in tool uses.
//	headroom (CompactionHeadroomNum/Den)   the strategy's clear_at_least, so a
//	    clear is skipped unless it buys that much and the cache write is worth it.
//	summarisation   not an operation of this file. Loop.Summarize (/compact) and
//	    autoSummarize, which runs before anything here is due, replace the whole
//	    conversation, so no signed block is left behind an edit. The server's threshold compaction
//	    (compact_20260112) is a different feature that the docs say not to
//	    combine with this one.
//
// A client-side edit that is still present on such a conversation is made safe
// by stripping, not by avoiding it: session.Log.StripStaleReasoning removes
// every thinking and redacted_thinking block from the first edited position
// onward (a trailing run, one of the contiguous removals the docs allow: a
// block removed from the middle would invalidate the ones after it), and keeps
// the blocks before it. Two cases remain.
//
// A log written before this change replays its ToolResultCompacted records.
//
// And a request that offers no tools (a ChatOnly run) has nothing for the
// server's clear_tool_uses strategy to act on, and the adapter does not send
// context_management without tools, because that combination is not documented.
// So ServerSideClearing is false for that request, the planner below runs, and
// its edit is followed by the strip. That edit lands only at a turn boundary,
// never while the last message is a tool result (see AtTurnBoundary): the turn
// in progress must go back with its reasoning intact.
//
// Providers that do not bind thinking (OpenAI-compatible, Gemini, local) keep
// everything below unchanged.
func ServerSideEditing(p llm.Provider) bool {
	return p != nil && llm.BindsThinkingToHistory(p.Name())
}

// ServerSideClearing reports whether the server will clear tool results for the
// request that offers tools: the provider edits server-side, and there is a tool
// set for the strategy to apply to.
func ServerSideClearing(p llm.Provider, tools []llm.ToolSchema) bool {
	return ServerSideEditing(p) && len(tools) > 0
}

// AtTurnBoundary reports whether history ends where a client-side edit may
// land: it does not end in tool results. A history whose last message carries a
// tool result is mid tool round, with an assistant turn whose tool_use has just
// been answered and whose signed reasoning must go back untouched.
func AtTurnBoundary(messages []llm.Message) bool {
	if len(messages) == 0 {
		return true
	}
	for _, b := range messages[len(messages)-1].Content {
		if _, ok := b.(llm.ToolResultBlock); ok {
			return false
		}
	}
	return true
}

// serverKeepToolUses is how many of the most recent tool uses the server keeps
// when it clears, which llm/anthropic.ContextEditsFor asks for. A test holds the
// two together.
const serverKeepToolUses = 3

// clearedPlaceholder stands for the text the server puts in a cleared result.
// Its exact wording is not documented; a short one is the honest estimate.
const clearedPlaceholder = "[tool result cleared]"

// CompactionTarget identifies the provider, model, and tool-history wire mode
// a request is being budgeted for, so token counting can skip reasoning blocks
// that llm.FilterReplayHistoryFor will strip before sending and include
// <tool_call>/<tool_response> wrapper overhead when TextOnlyToolHistory is
// enabled. A zero CompactionTarget (nil Provider, native tool mode) preserves
// legacy behavior and counts all reasoning blocks with native tool scaffolding.
//
// Scope limitation: CompactionTarget accounts only for replay-filtering
// reasoning drops (and the resulting omission of emptied reasoning-only
// assistant messages) and text-fallback tool-block wrapper overhead. It does
// not mirror other Loop.assembleRequest filters such as withoutSystemMessages
// or log.StripStale.
type CompactionTarget struct {
	Provider            llm.Provider
	Model               string
	TextOnlyToolHistory bool
}

// EstimateAfterServerClearing estimates the request once the server has cleared
// every tool result but the most recent serverKeepToolUses, which is the most
// clearing can do. What is left is what only a smaller history or a bigger
// window can fix.
func EstimateAfterServerClearing(systemPrompt string, tools []llm.ToolSchema, messages []llm.Message) int {
	return EstimateAfterServerClearingFor(systemPrompt, tools, messages, CompactionTarget{})
}

// EstimateAfterServerClearingFor is EstimateAfterServerClearing with
// replayability-aware token counting for target.
func EstimateAfterServerClearingFor(systemPrompt string, tools []llm.ToolSchema, messages []llm.Message, target CompactionTarget) int {
	return estimateAfterServerClearingFor(systemPrompt, tools, messages, target, nil)
}

func estimateAfterServerClearingFor(systemPrompt string, tools []llm.ToolSchema, messages []llm.Message, target CompactionTarget, cache *TokenCache) int {
	results := 0
	for _, m := range messages {
		for _, b := range m.Content {
			if _, ok := b.(llm.ToolResultBlock); ok {
				results++
			}
		}
	}
	clear := results - serverKeepToolUses
	out := make([]llm.Message, len(messages))
	for i, m := range messages {
		out[i] = m
		if clear <= 0 {
			continue
		}
		content := make([]llm.ContentBlock, len(m.Content))
		for j, b := range m.Content {
			content[j] = b
			if tr, ok := b.(llm.ToolResultBlock); ok && clear > 0 {
				clear--
				tr.Content = []llm.ContentBlock{llm.TextBlock{Text: clearedPlaceholder}}
				content[j] = tr
			}
		}
		out[i].Content = content
	}
	return countRequestTokensFor(systemPrompt, tools, out, target, cache)
}

const (
	// ProtectedTail is how many trailing messages Pass 1 never compacts. A tool
	// loop alternates assistant and results, so this is roughly three
	// exchanges — the working set the model is actively reasoning over.
	// Only when Pass 1 still leaves history over Budget.Threshold() does Pass 2
	// shorten oversized tool results inside the tail using tailCompactFloors.
	ProtectedTail = 6

	// CompactionHeadroom is the fraction of the threshold compaction aims to
	// land at. Compacting to exactly the threshold means the next tool result
	// crosses it again and the prefix moves again.
	CompactionHeadroomNum = 7
	CompactionHeadroomDen = 10

	// The floors a tool result may be compacted to, tried widest-first so the
	// least information is destroyed that still buys the needed headroom.
	compactFloorWide   = 1200
	compactFloorMedium = 400
	compactFloorTight  = 120
)

var compactFloors = []int{compactFloorWide, compactFloorMedium, compactFloorTight}

// tailCompactFloors is the wider floor ladder used by Pass 2 when history still
// exceeds Budget.Threshold() after Pass 1. Keeping wider head-and-tail floors
// preserves as much recent working-set context as the window allows while still
// preventing single-result context overflows.
var tailCompactFloors = []int{
	16000,
	8000,
	4000,
	compactFloorWide,
	compactFloorMedium,
	compactFloorTight,
}

// Budget is what a turn has to fit inside.
type Budget struct {
	// ContextWindow is the model's total token capacity.
	ContextWindow int
	// ReservedOutput is held back for the response.
	ReservedOutput int
	// Overhead covers chat-template scaffolding the harness does not model.
	Overhead int
}

// minThreshold is the floor a budget cannot fall below, and maxThreshold the
// ceiling it cannot rise above.
//
// The ceiling exists for arithmetic rather than for policy. Threshold feeds a
// multiplication in Target, and `int` is 64-bit on the platforms this ships on
// and 32-bit on others — so a budget near the top of the range wrapped to a
// *negative* target, and a negative target is a compaction goal the planner
// treats as already met. A declared context window of MaxInt64-4096 produced
// `threshold=9223372036854771711 target=922337203685474712`: a tenth of the
// threshold rather than seven tenths, which is the wrap wearing a plausible
// number's clothes.
//
// 1<<28 tokens is two orders of magnitude past any model that exists, and
// 1<<28 × 7 still fits in a 32-bit int, so the clamp makes the multiplication
// safe everywhere rather than only where it happened to be tested.
const (
	// minThreshold is the threshold floor for context windows large enough to
	// support it (>= 12288 tokens). Smaller positive context windows scale the
	// floor proportionally (ContextWindow / 3) down to minSmallThreshold so
	// proactive compaction and overflow recovery still trigger on 2K–8K models.
	//
	// These are design constants, not measurements. The divisor 3 is chosen so
	// the 4096 floor is reached exactly at a 12288-token window (3 × 4096),
	// which keeps every larger window's Threshold() bit-for-bit unchanged.
	// minSmallThreshold = 256 is the smallest prompt budget left after a
	// system prompt and one short exchange; below it compaction has nothing
	// useful to keep, so the floor stops shrinking there.
	minThreshold      = 4096
	minSmallThreshold = 256
	maxThreshold      = 1 << 28
)

// thresholdFloor returns the minimum allowed compaction threshold for a given
// context window. Windows of 12288 tokens or more keep the 4096-token floor;
// smaller positive windows scale proportionally (ContextWindow / 3) down to
// minSmallThreshold so Budget.Target() always stays strictly positive and below
// Budget.Threshold().
func thresholdFloor(contextWindow int) int64 {
	if contextWindow <= 0 {
		return minSmallThreshold
	}
	floor := int64(contextWindow) / 3
	if floor < minSmallThreshold {
		return minSmallThreshold
	}
	if floor > minThreshold {
		return minThreshold
	}
	return floor
}

// Threshold is the point at which history must be shortened.
//
// The subtraction is done in int64 because its operands are three independent
// caller-supplied numbers: a large ContextWindow against a negative
// ReservedOutput wraps in int, and the floor below would then read the wrapped
// value as a small budget rather than as nonsense.
func (b Budget) Threshold() int {
	t := int64(b.ContextWindow) - int64(b.ReservedOutput) - int64(b.Overhead)
	floor := thresholdFloor(b.ContextWindow)
	if t < floor {
		t = floor
	}
	if b.ContextWindow >= minSmallThreshold && t > int64(b.ContextWindow) {
		t = int64(b.ContextWindow)
	}
	if t > maxThreshold {
		t = maxThreshold
	}
	return int(t)
}

// Target is what compaction aims for once it runs.
func (b Budget) Target() int {
	return int(int64(b.Threshold()) * CompactionHeadroomNum / CompactionHeadroomDen)
}

// CompactionStep is one planned change: a tool result and the text that
// replaces it.
type CompactionStep struct {
	ToolCallID llm.CallID
	// Occurrence says which of the results answering ToolCallID this is,
	// counted from 1 in history order. A call id is not unique to a result, so
	// the step names the result and not only the id. Zero names every result
	// with the id, which is what a step built by hand without it always meant.
	Occurrence int
	Text       string
	FromBytes  int
	ToBytes    int
}

// CompactionPlan is the whole decision, including the case where it is not
// enough.
type CompactionPlan struct {
	Steps []CompactionStep
	// Before and After are estimated token totals.
	Before int
	After  int
	// Insufficient reports that every eligible result was compacted as far as
	// it goes and the history still exceeds the threshold. It is surfaced
	// rather than swallowed: at that point the turn is going to overflow the
	// server's window, and a harness that carried on silently would produce a
	// truncation the operator could not explain.
	Insufficient bool
}

// Empty reports whether the plan changes anything.
func (p CompactionPlan) Empty() bool { return len(p.Steps) == 0 }

// PlanCompactionCalibrated decides what to shorten, with the estimator
// corrected against what the server has been counting. A nil Calibrator leaves
// the estimate uncorrected.
//
// A result's text is cut to a floor, and its images, which are priced in the
// request like text, are removed whole and replaced by a notice that says how
// many (ImageRemovalMarker). A result of images alone is eligible: a history of
// screenshots can be reclaimed, and the model is told it once held them. A
// result without images is shortened exactly as before.
//
// already and done name tool results that carry a compaction from an earlier
// step; they are never revisited, which is what keeps the prompt prefix stable.
// already names call ids, and covers every result with the id: it is what a
// record that named only the id means. done names single results, by call id
// and place among the results with that id, because a provider may reuse an id
// and one result's compaction says nothing about the next.
func PlanCompactionCalibrated(
	messages []llm.Message,
	systemPrompt string,
	tools []llm.ToolSchema,
	budget Budget,
	already map[llm.CallID]struct{},
	cal *Calibrator,
	done ...llm.ResultKey,
) CompactionPlan {
	return PlanCompactionFor(messages, systemPrompt, tools, budget, already, cal, CompactionTarget{}, done...)
}

// PlanCompactionFor is PlanCompactionCalibrated with replayability-aware token
// counting for target. When target.Provider is nil, all reasoning blocks are
// counted (matching PlanCompactionCalibrated).
//
// Counting runs in place without cloning or mutating messages, so ProtectedTail
// continues to count the last ProtectedTail logged messages.
func PlanCompactionFor(
	messages []llm.Message,
	systemPrompt string,
	tools []llm.ToolSchema,
	budget Budget,
	already map[llm.CallID]struct{},
	cal *Calibrator,
	target CompactionTarget,
	done ...llm.ResultKey,
) CompactionPlan {
	return planCompactionFor(messages, systemPrompt, tools, budget, already, cal, target, nil, done...)
}

func planCompactionFor(
	messages []llm.Message,
	systemPrompt string,
	toolSchemas []llm.ToolSchema,
	budget Budget,
	already map[llm.CallID]struct{},
	cal *Calibrator,
	target CompactionTarget,
	cache *TokenCache,
	done ...llm.ResultKey,
) CompactionPlan {
	scale := cal.Ratio()
	estimate := func(text string) int { return int(float64(prompt.EstimateTokens(text)) * scale) }

	before := cal.Calibrated(countRequestTokensFor(systemPrompt, toolSchemas, messages, target, cache))
	plan := CompactionPlan{Before: before, After: before}
	if before <= budget.Threshold() {
		return plan
	}

	// A candidate is a result that may be shortened: its text, which the floors
	// cut, and its images, which compaction removes whole and says so. size is
	// the bytes the result holds, so the step's saving is audited in bytes as it
	// always was.
	type candidate struct {
		id               llm.CallID
		occurrence       int
		text             string
		images           int
		size             int
		tokens           int
		inTail           bool
		alreadyCompacted bool
	}

	// evalShortened computes the byte length, scaled token estimate, and
	// truncation span of shortening c to floor without allocating the
	// concatenated string.
	evalShortened := func(c candidate, floor int) (shortLen int, shortTokens int, span tools.TruncateHeadTailSpan) {
		span = tools.PlanTruncateHeadTail(c.text, floor, compactionMarkerLen)
		if !span.Truncated && c.images == 0 {
			return len(c.text), c.tokens, span
		}
		var est prompt.TokenEstimator
		var markBuf [64]byte
		if !span.Truncated {
			est.WriteString(c.text)
			shortLen = len(c.text)
			if c.text != "" {
				est.WriteString("\n")
				shortLen++
			}
			notice := appendImageNotice(markBuf[:0], c.images)
			est.WriteBytes(notice)
			shortLen += len(notice)
			return shortLen, int(float64(est.Tokens()) * scale), span
		}
		mark := appendCompactionMarker(markBuf[:0], span.OmittedLines)
		if span.LineWise {
			est.WriteString(span.Head)
			est.WriteBytes(mark)
			est.WriteString("\n")
			est.WriteString(span.Tail)
			shortLen = len(span.Head) + len(mark) + 1 + len(span.Tail)
		} else if span.Head == "" {
			est.WriteBytes(mark)
			shortLen = len(mark)
		} else {
			est.WriteString(span.Head)
			est.WriteString("\n")
			est.WriteBytes(mark)
			shortLen = len(span.Head) + 1 + len(mark)
		}
		if c.images > 0 {
			var imgBuf [64]byte
			notice := appendImageNotice(imgBuf[:0], c.images)
			est.WriteString("\n")
			est.WriteBytes(notice)
			shortLen += 1 + len(notice)
		}
		return shortLen, int(float64(est.Tokens()) * scale), span
	}

	var compacted map[llm.ResultKey]struct{}
	if len(done) > 0 {
		compacted = make(map[llm.ResultKey]struct{}, len(done))
		for _, key := range done {
			compacted[key] = struct{}{}
		}
	}
	estCandidates := len(messages) / 2
	seen := make(map[llm.CallID]int, estCandidates)
	eligible := make([]candidate, 0, estCandidates)
	allCandidates := make([]candidate, 0, estCandidates)

	cutoff := len(messages) - ProtectedTail
	for i, msg := range messages {
		for _, block := range msg.Content {
			tr, ok := block.(llm.ToolResultBlock)
			if !ok {
				continue
			}
			// Counted before any skip: the place of a result among those that
			// share its id does not depend on whether the earlier ones were
			// compacted.
			seen[tr.ToolCallID]++
			occurrence := seen[tr.ToolCallID]
			_, skipByID := already[tr.ToolCallID]
			_, skipByKey := compacted[llm.ResultKey{ID: tr.ToolCallID, Occurrence: occurrence}]
			alreadyCompacted := skipByID || skipByKey

			var text string
			var body strings.Builder
			textCount := 0
			images, imageTokens, imageBytes := 0, 0, 0
			for _, inner := range tr.Content {
				switch b := inner.(type) {
				case llm.TextBlock:
					if textCount == 0 {
						text = b.Text
					} else {
						if textCount == 1 {
							body.WriteString(text)
						}
						body.WriteString(b.Text)
					}
					textCount++
				case llm.ImageBlock:
					// Counted in the request, so they have to be reclaimable: a
					// computer-use history is mostly screenshots, and a result
					// with nothing but images was never eligible, which left a
					// window full of them with no plan and Insufficient.
					images++
					imageTokens += cache.ImageTokens(b)
					imageBytes += len(b.Data)
				}
			}
			if textCount > 1 {
				text = body.String()
			}
			if text == "" && images == 0 {
				continue
			}
			var textTokens int
			if cache != nil && !target.TextOnlyToolHistory && len(msg.Content) == 1 && textCount == 1 && images == 0 &&
				i < len(cache.msgs) && cache.msgs[i].kind == cbToolResultText &&
				cache.msgs[i].textOnlyTools == target.TextOnlyToolHistory && cache.msgs[i].text1 == text {
				// countMessageBlocks adds nativeToolResultOverhead + 4 for message scaffolding.
				const overhead = nativeToolResultOverhead + 4
				textTokens = int(float64(cache.msgs[i].tokens-overhead) * scale)
			} else {
				textTokens = estimate(text)
			}
			cand := candidate{
				id: tr.ToolCallID, occurrence: occurrence, text: text, images: images,
				size:             len(text) + imageBytes,
				tokens:           textTokens + int(float64(imageTokens)*scale),
				inTail:           i >= cutoff,
				alreadyCompacted: alreadyCompacted,
			}
			allCandidates = append(allCandidates, cand)
			if !alreadyCompacted && !cand.inTail {
				eligible = append(eligible, cand)
			}
		}
	}

	// Pass 1 (Tier 1): compact older uncompacted tool results outside
	// ProtectedTail toward budget.Target() using compactFloors, preserving the
	// recent working set and prefix cache on normal turns.
	plannedKeys := make(map[llm.ResultKey]struct{})
	if len(eligible) > 0 {
		need := before - budget.Target()

		// Widest floor that could cover the need, so the least is destroyed. The
		// floors are tried in order rather than searched, because each candidate
		// must end this pass with exactly one final text — compacting a result
		// twice in one plan would defeat the point of the plan.
		chosen := compactFloors[len(compactFloors)-1]
		for _, floor := range compactFloors {
			total := 0
			for _, c := range eligible {
				_, shortTok, _ := evalShortened(c, floor)
				total += c.tokens - shortTok
			}
			if total >= need {
				chosen = floor
				break
			}
		}

		saved := 0
		for _, c := range eligible {
			if saved >= need {
				break
			}
			shortLen, shortTok, span := evalShortened(c, chosen)
			gain := c.tokens - shortTok
			if c.images == 0 {
				// Text alone: never longer than the input, as it always was.
				if shortLen >= len(c.text) {
					continue
				}
			} else if gain <= 0 {
				// An image smaller than its own notice is not worth removing.
				continue
			}
			short := materializeShortened(c.text, span, c.images)
			saved += gain
			plannedKeys[llm.ResultKey{ID: c.id, Occurrence: c.occurrence}] = struct{}{}
			plan.Steps = append(plan.Steps, CompactionStep{
				ToolCallID: c.id, Occurrence: c.occurrence, Text: short,
				FromBytes: c.size, ToBytes: len(short),
			})
		}
		plan.After = before - saved
	}

	// Pass 2 (Tier 2 — protected-tail relaxation & re-compaction): when Tier 1
	// still leaves history over budget.Threshold(), first compact older tool
	// results inside ProtectedTail and re-compact previously compacted
	// wide/medium results down to compactFloorTight, oldest first, until
	// history fits budget.Target(). Only if the newest tool result alone still
	// keeps the request above budget.Threshold() is it compacted as well.
	if plan.After > budget.Threshold() && len(allCandidates) > 0 {
		var newestTail *candidate
		last := allCandidates[len(allCandidates)-1]
		if last.inTail {
			newestTail = &allCandidates[len(allCandidates)-1]
		}

		var tier2Older []candidate
		for idx := range allCandidates {
			c := allCandidates[idx]
			if newestTail != nil && idx == len(allCandidates)-1 {
				continue
			}
			if _, doneInTier1 := plannedKeys[llm.ResultKey{ID: c.id, Occurrence: c.occurrence}]; doneInTier1 {
				continue
			}
			// Only already-compacted results (which may be re-compacted down to
			// compactFloorTight) and uncompacted tail results enter Tier 2a.
			if !c.alreadyCompacted && !c.inTail {
				continue
			}
			tier2Older = append(tier2Older, c)
		}

		floorFor := func(c candidate, tailFloor int) int {
			if c.alreadyCompacted {
				return compactFloorTight
			}
			return tailFloor
		}
		evalCandidate := func(c candidate, floor int) (int, tools.TruncateHeadTailSpan, bool) {
			shortLen, shortTok, span := evalShortened(c, floor)
			gain := c.tokens - shortTok
			if c.images == 0 {
				if shortLen >= len(c.text) {
					return 0, tools.TruncateHeadTailSpan{}, false
				}
			} else if gain <= 0 {
				return 0, tools.TruncateHeadTailSpan{}, false
			}
			return gain, span, true
		}

		if len(tier2Older) > 0 {
			tier2Need := plan.After - budget.Target()
			// alreadyCompacted candidates always evaluate at compactFloorTight
			// regardless of the tail floor being tried, so compute their total
			// gain once before the floor loop.
			alreadyCompactedTotal := 0
			for _, c := range tier2Older {
				if !c.alreadyCompacted {
					continue
				}
				if gain, _, ok := evalCandidate(c, compactFloorTight); ok && gain > 0 {
					alreadyCompactedTotal += gain
				}
			}
			tier2Chosen := tailCompactFloors[len(tailCompactFloors)-1]
			for _, floor := range tailCompactFloors {
				total := alreadyCompactedTotal
				for _, c := range tier2Older {
					if c.alreadyCompacted {
						continue
					}
					if gain, _, ok := evalCandidate(c, floor); ok && gain > 0 {
						total += gain
					}
				}
				if total >= tier2Need {
					tier2Chosen = floor
					break
				}
			}

			tier2Saved := 0
			for _, c := range tier2Older {
				if tier2Saved >= tier2Need {
					break
				}
				gain, span, ok := evalCandidate(c, floorFor(c, tier2Chosen))
				if !ok {
					continue
				}
				short := materializeShortened(c.text, span, c.images)
				tier2Saved += gain
				plan.Steps = append(plan.Steps, CompactionStep{
					ToolCallID: c.id, Occurrence: c.occurrence, Text: short,
					FromBytes: c.size, ToBytes: len(short),
				})
			}
			plan.After -= tier2Saved
		}

		// Tier 2b: compact the newest tool result only when it alone keeps the
		// request above budget.Threshold(), keeping its head, tail, and
		// CompactionMarker.
		if plan.After > budget.Threshold() && newestTail != nil {
			newestNeed := plan.After - budget.Threshold()
			newestChosen := tailCompactFloors[len(tailCompactFloors)-1]
			if newestTail.alreadyCompacted {
				newestChosen = compactFloorTight
			} else {
				for _, floor := range tailCompactFloors {
					if gain, _, ok := evalCandidate(*newestTail, floor); ok && gain >= newestNeed {
						newestChosen = floor
						break
					}
				}
			}
			if gain, span, ok := evalCandidate(*newestTail, newestChosen); ok {
				short := materializeShortened(newestTail.text, span, newestTail.images)
				plan.Steps = append(plan.Steps, CompactionStep{
					ToolCallID: newestTail.id, Occurrence: newestTail.occurrence, Text: short,
					FromBytes: newestTail.size, ToBytes: len(short),
				})
				plan.After -= gain
			}
		}
	}

	plan.Insufficient = plan.After > budget.Threshold()
	return plan
}

// Apply writes the plan to the log. The projection picks it up from there.
//
// Each step records the sequence number of the result it shortens, resolved
// here from the step's call id and occurrence, so the record applies to that
// result alone. A step that names no occurrence is recorded by call id, which
// applies to every result with it. A step the log cannot resolve fails the
// whole Apply before anything is written.
func (p CompactionPlan) Apply(log *session.Log) error {
	var keys []llm.ResultKey
	for _, step := range p.Steps {
		if step.Occurrence > 0 {
			keys = append(keys, llm.ResultKey{ID: step.ToolCallID, Occurrence: step.Occurrence})
		}
	}
	seqs, err := log.ResultSeqs(keys)
	if err != nil {
		return err
	}
	next := 0
	for _, step := range p.Steps {
		data := session.CompactionData{
			ToolCallID: step.ToolCallID,
			Text:       step.Text,
			FromBytes:  step.FromBytes,
			ToBytes:    step.ToBytes,
		}
		if step.Occurrence > 0 {
			data.ResultSeq = seqs[next]
			next++
		}
		if _, err := log.Append(session.ToolResultCompacted, data); err != nil {
			return err
		}
	}
	return nil
}

// CompactionMarker is the sentinel a compacted result carries. It is a single
// constant because both the compactor and anything reading a transcript need to
// agree on what an elision looks like.
const CompactionMarker = "[%d line(s) omitted to fit the context window]"

const (
	compactionMarkerPrefix = "["
	compactionMarkerSuffix = " line(s) omitted to fit the context window]"
)

// ImageRemovalMarker is the notice a compacted result carries for the images it
// held. Compaction replaces a result with text, so its images go with it, and
// the model must be told: left silent, a result that once showed a screenshot
// reads as one that never did.
const ImageRemovalMarker = "[%d image(s) removed to fit the context window]"

const (
	imageRemovalPrefix = "["
	imageRemovalSuffix = " image(s) removed to fit the context window]"
)

func decimalDigits(n int) int {
	digits := 1
	if n < 0 {
		digits++
		n = -n
	}
	for n >= 10 {
		digits++
		n /= 10
	}
	return digits
}

func compactionMarkerLen(omittedLines, _ int) int {
	return len(compactionMarkerPrefix) + decimalDigits(omittedLines) + len(compactionMarkerSuffix)
}

func appendCompactionMarker(buf []byte, omittedLines int) []byte {
	buf = append(buf, compactionMarkerPrefix...)
	buf = strconv.AppendInt(buf, int64(omittedLines), 10)
	buf = append(buf, compactionMarkerSuffix...)
	return buf
}

func appendImageNotice(buf []byte, n int) []byte {
	buf = append(buf, imageRemovalPrefix...)
	buf = strconv.AppendInt(buf, int64(n), 10)
	buf = append(buf, imageRemovalSuffix...)
	return buf
}

func materializeShortened(text string, span tools.TruncateHeadTailSpan, images int) string {
	if !span.Truncated {
		if images == 0 {
			return text
		}
		return withImageNotice(text, images)
	}
	var markBuf [64]byte
	mark := appendCompactionMarker(markBuf[:0], span.OmittedLines)
	var imgBuf [64]byte
	var notice []byte
	if images > 0 {
		notice = appendImageNotice(imgBuf[:0], images)
	}
	var totalLen int
	if span.LineWise {
		totalLen = len(span.Head) + len(mark) + 1 + len(span.Tail)
	} else if span.Head == "" {
		totalLen = len(mark)
	} else {
		totalLen = len(span.Head) + 1 + len(mark)
	}
	if len(notice) > 0 {
		totalLen += 1 + len(notice)
	}
	var b strings.Builder
	b.Grow(totalLen)
	if span.LineWise {
		b.WriteString(span.Head)
		b.Write(mark)
		b.WriteByte('\n')
		b.WriteString(span.Tail)
	} else if span.Head == "" {
		b.Write(mark)
	} else {
		b.WriteString(span.Head)
		b.WriteByte('\n')
		b.Write(mark)
	}
	if len(notice) > 0 {
		b.WriteByte('\n')
		b.Write(notice)
	}
	return b.String()
}

// withImageNotice appends the notice for n removed images to a result's text.
func withImageNotice(text string, n int) string {
	notice := fmt.Sprintf(ImageRemovalMarker, n)
	if text == "" {
		return notice
	}
	return text + "\n" + notice
}

// CompactToolResultText shortens one tool result to roughly maxChars, keeping
// the head and tail.
//
// Head and tail are kept rather than a plain prefix because tool output is
// shaped that way: a grep's first hits and last hits both matter, a compiler's
// first error and its summary line both matter, and a prefix cut keeps neither
// end of the answer. The elision is explicit so the model can tell the
// difference between a short result and a shortened one — an implicit cut reads
// as "the tool found this much", which is a fact that was never true.
func CompactToolResultText(text string, maxChars int) string {
	out, _ := tools.TruncateHeadTail(text, maxChars, func(omittedLines, _ int) string {
		return fmt.Sprintf(CompactionMarker, omittedLines)
	})
	return out
}

// CountRequestTokens estimates everything that goes out in one request.
//
// The tool schemas are included, which the previous accounting omitted. They
// are sent on every request and are not small: the shipped DevCouncil surface
// measures 1,755 tokens against a real Qwen tokenizer, so leaving them out
// understated every budget by that much in the direction that overflows.
func CountRequestTokens(systemPrompt string, tools []llm.ToolSchema, messages []llm.Message) int {
	return CountRequestTokensFor(systemPrompt, tools, messages, CompactionTarget{})
}

// CountRequestTokensFor estimates everything that goes out in one request to
// target, skipping llm.ReasoningBlock tokens that llm.PrepareHistoryFor will
// strip (and the per-message scaffolding of assistant messages emptied by that
// strip). When target.Provider is nil, all reasoning blocks are counted.
func CountRequestTokensFor(systemPrompt string, tools []llm.ToolSchema, messages []llm.Message, target CompactionTarget) int {
	return countRequestTokensFor(systemPrompt, tools, messages, target, nil)
}

func countRequestTokensFor(systemPrompt string, toolSchemas []llm.ToolSchema, messages []llm.Message, target CompactionTarget, cache *TokenCache) int {
	total := cache.SystemTokens(systemPrompt)
	total += cache.ToolTokens(toolSchemas)
	if cache == nil {
		prevTextOnlyUser := false
		for _, msg := range messages {
			tok := countMessageBlocks(msg, target, nil)
			total += tok
			if target.TextOnlyToolHistory && tok > 0 {
				curTextOnlyUser := isTextOnlyUserAfterLowering(msg)
				if prevTextOnlyUser && curTextOnlyUser {
					total -= 4
				}
				prevTextOnlyUser = curTextOnlyUser
			}
		}
		return total
	}
	return total + cache.countMessages(messages, target)
}

// CountToolTokens estimates the serialized tool array.
func CountToolTokens(tools []llm.ToolSchema) int {
	total := 0
	for _, t := range tools {
		// Name, description and schema all cross the wire, plus the JSON
		// scaffolding around each entry.
		total += prompt.EstimateTokens(t.Name)
		total += prompt.EstimateTokens(t.Description)
		total += prompt.EstimateTokensBytes(t.InputSchema)
		total += 8
	}
	return total
}

// maxImageTokens is the most visual tokens any image can cost: the
// high-resolution tier's limit (Claude 4.7 and later), which is also the
// price of an image whose size cannot be read.
const maxImageTokens = 4784

// imagePatch is the side, in pixels, of the block an image is priced in.
const imagePatch = 28

// Test-only hooks for verifying cache hits without affecting production hot
// paths. Nil in production.
var (
	onCountMessageBlocks func(msg llm.Message)
	onDecodeImageTokens  func(b llm.ImageBlock)
)

// ImageTokens estimates what one image costs in a request.
//
// Anthropic prices an image in 28x28-pixel patches: ceil(width/28) *
// ceil(height/28) visual tokens, with images beyond a model's resolution
// limits downscaled first, which caps the cost at 4,784 on the
// high-resolution tier and 1,568 on the standard tier
// (https://platform.claude.com/docs/en/build-with-claude/vision, "Resolution
// and token cost"). The estimate takes the high-resolution tier, the larger of
// the two, for every provider: it guards a context window, so it may only be
// wrong in the direction that compacts early. Other providers price images
// lower per image (Gemini tiles at 258 tokens), so the estimate stays an upper
// bound for them too, and the Calibrator corrects it from reported usage.
//
// Only the header is read, so the cost is the same on every step however many
// screenshots the history holds. An image whose size cannot be read (empty,
// truncated, or a format the standard library does not decode, such as WebP)
// costs the cap, never zero.
func ImageTokens(b llm.ImageBlock) int {
	if onDecodeImageTokens != nil {
		onDecodeImageTokens(b)
	}
	if len(b.Data) == 0 {
		return maxImageTokens
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b.Data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return maxImageTokens
	}
	w := (cfg.Width + imagePatch - 1) / imagePatch
	h := (cfg.Height + imagePatch - 1) / imagePatch
	if w > maxImageTokens/h {
		return maxImageTokens
	}
	return min(w*h, maxImageTokens)
}

const (
	nativeToolResultOverhead = 8
	nativeToolCallOverhead   = 12
)

func stripReasoningBlocks(msg llm.Message) llm.Message {
	hasReasoning := false
	for _, b := range msg.Content {
		if b.Kind() == llm.KindReasoning {
			hasReasoning = true
			break
		}
	}
	if !hasReasoning {
		return msg
	}
	filtered := make([]llm.ContentBlock, 0, len(msg.Content))
	for _, b := range msg.Content {
		if b.Kind() == llm.KindReasoning {
			continue
		}
		filtered = append(filtered, b)
	}
	msg.Content = filtered
	return msg
}

// isTextOnlyUserAfterLowering reports whether llm.LowerMessageToolBlocks(msg)
// would be a text-only RoleUser message (matching llm.isTextOnlyUser in
// lowerToolHistory) without allocating a lowered content slice.
func isTextOnlyUserAfterLowering(msg llm.Message) bool {
	if msg.Role != llm.RoleUser || len(msg.Content) == 0 {
		return false
	}
	for _, b := range msg.Content {
		switch block := b.(type) {
		case llm.TextBlock, llm.ToolCallBlock:
			// TextBlock stays TextBlock; ToolCallBlock lowers to TextBlock.
		case llm.ToolResultBlock:
			// ToolResultBlock lowers to a TextBlock plus any non-TextBlock inner blocks.
			for _, inner := range block.Content {
				if _, ok := inner.(llm.TextBlock); !ok {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func countMessageBlocks(msg llm.Message, target CompactionTarget, cache *TokenCache) int {
	if onCountMessageBlocks != nil {
		onCountMessageBlocks(msg)
	}
	replayable := llm.MessageReasoningReplayable(msg, target.Provider, target.Model)
	if target.TextOnlyToolHistory {
		if !replayable {
			msg = stripReasoningBlocks(msg)
			if len(msg.Content) == 0 {
				return 0
			}
		}
		msg = llm.LowerMessageToolBlocks(msg)
	}
	total := 0
	keptBlocks := 0
	for _, b := range msg.Content {
		if !replayable && b.Kind() == llm.KindReasoning {
			continue
		}
		keptBlocks++
		switch block := b.(type) {
		case llm.TextBlock:
			total += prompt.EstimateTokens(block.Text)
		case llm.ReasoningBlock:
			total += prompt.EstimateTokens(block.Text)
		case llm.ImageBlock:
			total += cache.ImageTokens(block)
		case llm.ToolResultBlock:
			for _, inner := range block.Content {
				switch ib := inner.(type) {
				case llm.TextBlock:
					total += prompt.EstimateTokens(ib.Text)
				case llm.ImageBlock:
					total += cache.ImageTokens(ib)
				}
			}
			total += nativeToolResultOverhead
		case llm.ToolCallBlock:
			total += prompt.EstimateTokens(block.Name)
			total += prompt.EstimateTokensBytes(block.Arguments)
			total += nativeToolCallOverhead
		}
	}
	if !replayable && keptBlocks == 0 {
		// llm.PrepareHistoryFor drops assistant messages that become empty
		// after stripping non-replayable reasoning blocks, so they carry no
		// per-message scaffolding on the wire.
		return 0
	}
	// Per-message chat-template scaffolding: role marker and delimiters.
	return total + 4
}

// maxCachedImages bounds the per-image token cache inside a TokenCache so a
// long-running session cannot accumulate unbounded image fingerprints.
const maxCachedImages = 1024

type imageCacheKey struct {
	length int
	hash   uint64
}

type cachedTool struct {
	name        string
	description string
	schema      []byte
}

type cachedBlockKind uint8

const (
	cbUncacheable cachedBlockKind = iota
	cbText
	cbReasoning
	cbImage
	cbToolCall
	cbToolResultText // fast path: ToolResultBlock holding a single TextBlock
	cbToolResult     // general ToolResultBlock
	cbMulti          // multi-block message using cachedMessage.blocks
)

type cachedBlock struct {
	kind    cachedBlockKind
	isError bool
	text1   string
	text2   string
	imgLen  int
	imgHash uint64
	inner   []cachedBlock
}

type cachedMessage struct {
	role                llm.Role
	replayable          bool
	textOnlyTools       bool
	isError             bool
	loweredTextOnlyUser bool
	tokens              int
	blockCount          int
	kind                cachedBlockKind
	text1               string
	text2               string
	imgLen              int
	imgHash             uint64
	blocks              []cachedBlock
}

// TokenCache memoizes raw (uncalibrated) token counts for the system prompt,
// tool schemas, images, and conversation messages across agent steps. A zero
// TokenCache is ready to use; a nil *TokenCache falls back to stateless
// counting with zero cache allocations.
//
// Cache entries store immutable value copies (Go strings, copied schema bytes,
// and content hashes for images) rather than aliasing caller slices, so any
// compaction rewrite, waterfall mutation, or model switch that changes
// replayability is detected and recounted accurately.
//
// Native/wire messages (TextOnlyToolHistory == false) and Stage 1 structured
// messages counted for text-only models (TextOnlyToolHistory == true) use
// separate message-cache lanes sharing one image-token decode cache so Stage 1
// compaction planning and Stage 2 lowered wire counting never evict each other.
type TokenCache struct {
	sysText      string
	sysTokens    int
	hasSys       bool
	tools        []cachedTool
	toolsTokens  int
	hasTools     bool
	seed         maphash.Seed
	hasSeed      bool
	images       map[imageCacheKey]int
	imageOwner   *TokenCache
	msgs         []cachedMessage
	textOnlyMsgs []cachedMessage
}

func (c *TokenCache) imageKey(data []byte) imageCacheKey {
	if !c.hasSeed {
		c.seed = maphash.MakeSeed()
		c.hasSeed = true
	}
	return imageCacheKey{
		length: len(data),
		hash:   maphash.Bytes(c.seed, data),
	}
}

// SystemTokens returns the raw token estimate for systemPrompt, reusing the
// cached count when systemPrompt is unchanged.
func (c *TokenCache) SystemTokens(systemPrompt string) int {
	if c == nil {
		return prompt.EstimateTokens(systemPrompt)
	}
	if c.hasSys && systemPrompt == c.sysText {
		return c.sysTokens
	}
	tok := prompt.EstimateTokens(systemPrompt)
	c.sysText = systemPrompt
	c.sysTokens = tok
	c.hasSys = true
	return tok
}

// ToolTokens returns the raw token estimate for tools, reusing the cached
// count when the tool list and schemas are unchanged.
func (c *TokenCache) ToolTokens(toolSchemas []llm.ToolSchema) int {
	if c == nil {
		return CountToolTokens(toolSchemas)
	}
	if c.hasTools && c.toolsMatch(toolSchemas) {
		return c.toolsTokens
	}
	tok := CountToolTokens(toolSchemas)
	if len(toolSchemas) == 0 {
		c.tools = nil
	} else {
		if cap(c.tools) < len(toolSchemas) {
			c.tools = make([]cachedTool, len(toolSchemas))
		} else {
			c.tools = c.tools[:len(toolSchemas)]
		}
		for i, t := range toolSchemas {
			var schemaCopy []byte
			if len(t.InputSchema) > 0 {
				schemaCopy = make([]byte, len(t.InputSchema))
				copy(schemaCopy, t.InputSchema)
			}
			c.tools[i] = cachedTool{
				name:        t.Name,
				description: t.Description,
				schema:      schemaCopy,
			}
		}
	}
	c.toolsTokens = tok
	c.hasTools = true
	return tok
}

func (c *TokenCache) toolsMatch(toolSchemas []llm.ToolSchema) bool {
	if len(toolSchemas) != len(c.tools) {
		return false
	}
	for i, t := range toolSchemas {
		prev := c.tools[i]
		if t.Name != prev.name || t.Description != prev.description || !bytes.Equal(t.InputSchema, prev.schema) {
			return false
		}
	}
	return true
}

// ImageTokens returns the token estimate for b, reusing the cached count when
// the same image bytes have already been decoded.
func (c *TokenCache) ImageTokens(b llm.ImageBlock) int {
	if c == nil {
		return ImageTokens(b)
	}
	if c.imageOwner != nil {
		return c.imageOwner.ImageTokens(b)
	}
	if len(b.Data) == 0 {
		return maxImageTokens
	}
	key := c.imageKey(b.Data)
	if c.images != nil {
		if tok, ok := c.images[key]; ok {
			return tok
		}
	}
	tok := ImageTokens(b)
	if c.images == nil {
		c.images = make(map[imageCacheKey]int)
	} else if len(c.images) >= maxCachedImages {
		clear(c.images)
	}
	c.images[key] = tok
	return tok
}

// CountRequestTokens estimates raw request tokens using c.
func (c *TokenCache) CountRequestTokens(systemPrompt string, toolSchemas []llm.ToolSchema, messages []llm.Message) int {
	return countRequestTokensFor(systemPrompt, toolSchemas, messages, CompactionTarget{}, c)
}

// CountRequestTokensFor estimates raw request tokens for target using c.
func (c *TokenCache) CountRequestTokensFor(systemPrompt string, toolSchemas []llm.ToolSchema, messages []llm.Message, target CompactionTarget) int {
	return countRequestTokensFor(systemPrompt, toolSchemas, messages, target, c)
}

// PlanCompactionCalibrated runs PlanCompactionCalibrated using c.
func (c *TokenCache) PlanCompactionCalibrated(
	messages []llm.Message,
	systemPrompt string,
	toolSchemas []llm.ToolSchema,
	budget Budget,
	already map[llm.CallID]struct{},
	cal *Calibrator,
	done ...llm.ResultKey,
) CompactionPlan {
	return planCompactionFor(messages, systemPrompt, toolSchemas, budget, already, cal, CompactionTarget{}, c, done...)
}

// PlanCompactionFor runs PlanCompactionFor using c.
func (c *TokenCache) PlanCompactionFor(
	messages []llm.Message,
	systemPrompt string,
	toolSchemas []llm.ToolSchema,
	budget Budget,
	already map[llm.CallID]struct{},
	cal *Calibrator,
	target CompactionTarget,
	done ...llm.ResultKey,
) CompactionPlan {
	return planCompactionFor(messages, systemPrompt, toolSchemas, budget, already, cal, target, c, done...)
}

func (c *TokenCache) countMessages(messages []llm.Message, target CompactionTarget) int {
	textOnlyTools := target.TextOnlyToolHistory
	lane := &c.msgs
	if textOnlyTools {
		lane = &c.textOnlyMsgs
	}
	entries := *lane
	if len(messages) < len(entries) {
		clear(entries[len(messages):])
		entries = entries[:len(messages)]
	} else if len(messages) > len(entries) {
		if cap(entries) < len(messages) {
			grown := make([]cachedMessage, len(messages))
			copy(grown, entries)
			entries = grown
		} else {
			entries = entries[:len(messages)]
		}
	}
	*lane = entries

	total := 0
	prevTextOnlyUser := false
	for i, msg := range messages {
		replayable := llm.MessageReasoningReplayable(msg, target.Provider, target.Model)
		var tok int
		var curTextOnlyUser bool
		if c.messageMatches(&entries[i], msg, replayable, textOnlyTools) {
			tok = entries[i].tokens
			curTextOnlyUser = entries[i].loweredTextOnlyUser
		} else {
			tok = countMessageBlocks(msg, target, c)
			if textOnlyTools {
				curTextOnlyUser = isTextOnlyUserAfterLowering(msg)
			}
			c.storeMessage(&entries[i], msg, replayable, textOnlyTools, curTextOnlyUser, tok)
		}
		total += tok
		if textOnlyTools && tok > 0 {
			if prevTextOnlyUser && curTextOnlyUser {
				total -= 4
			}
			prevTextOnlyUser = curTextOnlyUser
		}
	}
	return total
}

func (c *TokenCache) messageMatches(e *cachedMessage, msg llm.Message, replayable, textOnlyTools bool) bool {
	if e.kind == cbUncacheable || e.role != msg.Role || e.replayable != replayable || e.textOnlyTools != textOnlyTools || e.blockCount != len(msg.Content) {
		return false
	}
	switch e.kind {
	case cbText:
		tb, ok := msg.Content[0].(llm.TextBlock)
		return ok && tb.Text == e.text1
	case cbReasoning:
		rb, ok := msg.Content[0].(llm.ReasoningBlock)
		return ok && rb.Text == e.text1
	case cbImage:
		ib, ok := msg.Content[0].(llm.ImageBlock)
		if !ok || len(ib.Data) != e.imgLen {
			return false
		}
		if len(ib.Data) == 0 {
			return true
		}
		return c.imageKey(ib.Data).hash == e.imgHash
	case cbToolCall:
		tc, ok := msg.Content[0].(llm.ToolCallBlock)
		return ok && tc.Name == e.text1 && string(tc.Arguments) == e.text2
	case cbToolResultText:
		tr, ok := msg.Content[0].(llm.ToolResultBlock)
		if !ok || tr.IsError != e.isError || len(tr.Content) != 1 {
			return false
		}
		tb, ok := tr.Content[0].(llm.TextBlock)
		return ok && tb.Text == e.text1
	case cbMulti:
		if len(e.blocks) != len(msg.Content) {
			return false
		}
		for i, b := range msg.Content {
			if !c.blockMatches(&e.blocks[i], b) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (c *TokenCache) blockMatches(e *cachedBlock, b llm.ContentBlock) bool {
	switch e.kind {
	case cbText:
		tb, ok := b.(llm.TextBlock)
		return ok && tb.Text == e.text1
	case cbReasoning:
		rb, ok := b.(llm.ReasoningBlock)
		return ok && rb.Text == e.text1
	case cbImage:
		ib, ok := b.(llm.ImageBlock)
		if !ok || len(ib.Data) != e.imgLen {
			return false
		}
		if len(ib.Data) == 0 {
			return true
		}
		return c.imageKey(ib.Data).hash == e.imgHash
	case cbToolCall:
		tc, ok := b.(llm.ToolCallBlock)
		return ok && tc.Name == e.text1 && string(tc.Arguments) == e.text2
	case cbToolResultText:
		tr, ok := b.(llm.ToolResultBlock)
		if !ok || tr.IsError != e.isError || len(tr.Content) != 1 {
			return false
		}
		tb, ok := tr.Content[0].(llm.TextBlock)
		return ok && tb.Text == e.text1
	case cbToolResult:
		tr, ok := b.(llm.ToolResultBlock)
		if !ok || tr.IsError != e.isError || len(tr.Content) != len(e.inner) {
			return false
		}
		for i, ib := range tr.Content {
			if !c.blockMatches(&e.inner[i], ib) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (c *TokenCache) storeMessage(e *cachedMessage, msg llm.Message, replayable, textOnlyTools, loweredTextOnlyUser bool, tokens int) {
	*e = cachedMessage{
		role:                msg.Role,
		replayable:          replayable,
		textOnlyTools:       textOnlyTools,
		loweredTextOnlyUser: loweredTextOnlyUser,
		tokens:              tokens,
		blockCount:          len(msg.Content),
	}
	if len(msg.Content) == 1 {
		switch b := msg.Content[0].(type) {
		case llm.TextBlock:
			e.kind = cbText
			e.text1 = b.Text
			return
		case llm.ReasoningBlock:
			e.kind = cbReasoning
			e.text1 = b.Text
			return
		case llm.ImageBlock:
			e.kind = cbImage
			e.imgLen = len(b.Data)
			if len(b.Data) > 0 {
				e.imgHash = c.imageKey(b.Data).hash
			}
			return
		case llm.ToolCallBlock:
			e.kind = cbToolCall
			e.text1 = b.Name
			e.text2 = string(b.Arguments)
			return
		case llm.ToolResultBlock:
			if len(b.Content) == 1 {
				if tb, ok := b.Content[0].(llm.TextBlock); ok {
					e.kind = cbToolResultText
					e.isError = b.IsError
					e.text1 = tb.Text
					return
				}
			}
		}
	}
	if len(msg.Content) == 0 {
		e.kind = cbMulti
		return
	}
	blocks := make([]cachedBlock, len(msg.Content))
	for i, b := range msg.Content {
		cb, ok := c.encodeBlock(b)
		if !ok {
			e.kind = cbUncacheable
			return
		}
		blocks[i] = cb
	}
	e.kind = cbMulti
	e.blocks = blocks
}

func (c *TokenCache) encodeBlock(b llm.ContentBlock) (cachedBlock, bool) {
	switch block := b.(type) {
	case llm.TextBlock:
		return cachedBlock{kind: cbText, text1: block.Text}, true
	case llm.ReasoningBlock:
		return cachedBlock{kind: cbReasoning, text1: block.Text}, true
	case llm.ImageBlock:
		var h uint64
		if len(block.Data) > 0 {
			h = c.imageKey(block.Data).hash
		}
		return cachedBlock{kind: cbImage, imgLen: len(block.Data), imgHash: h}, true
	case llm.ToolCallBlock:
		return cachedBlock{kind: cbToolCall, text1: block.Name, text2: string(block.Arguments)}, true
	case llm.ToolResultBlock:
		if len(block.Content) == 1 {
			if tb, ok := block.Content[0].(llm.TextBlock); ok {
				return cachedBlock{kind: cbToolResultText, isError: block.IsError, text1: tb.Text}, true
			}
		}
		inner := make([]cachedBlock, len(block.Content))
		for i, ib := range block.Content {
			cb, ok := c.encodeBlock(ib)
			if !ok {
				return cachedBlock{}, false
			}
			inner[i] = cb
		}
		return cachedBlock{kind: cbToolResult, isError: block.IsError, inner: inner}, true
	default:
		return cachedBlock{}, false
	}
}

// Calibrator corrects the token estimate against what the server actually
// counted.
//
// The estimator is a heuristic over bytes; the server has the tokenizer.
// Measured against Qwen3.8-27B's own tokenizer the estimate runs about 25% high
// overall and 58% high on JSON — which is the shape of a tool result — so
// compaction fires earlier than it needs to and destroys context the model
// could have kept. The correction costs nothing: prompt_tokens already arrives
// on every response because the adapter asks for it.
//
// The ratio is smoothed rather than taken from the last sample alone. A single
// step is a noisy measurement — a cached prefix, a template change, a system
// prompt that grew — and letting one reading move the budget by a third would
// make compaction fire at a different point each step for no reason the
// operator could see.
type Calibrator struct {
	ratio   float64
	samples int
}

// CalibrationWeight is how many samples the running average is spread over.
const CalibrationWeight = 4

// CalibrationBounds keep a wild reading from making the budget nonsense.
//
// A ratio outside this range means the estimate and the count are not measuring
// the same thing — a request that was rejected, a server reporting a cumulative
// total, a proxy rewriting the prompt — and a budget derived from it would be
// worse than the uncalibrated one.
const (
	CalibrationMin = 0.4
	CalibrationMax = 2.5
)

// Observe records one (estimated, actual) pair.
func (c *Calibrator) Observe(estimated, actual int) {
	if estimated <= 0 || actual <= 0 {
		return
	}
	ratio := float64(actual) / float64(estimated)
	if ratio < CalibrationMin || ratio > CalibrationMax {
		return
	}
	if c.samples == 0 {
		c.ratio = ratio
	} else {
		weight := float64(CalibrationWeight)
		c.ratio = (c.ratio*(weight-1) + ratio) / weight
	}
	c.samples++
}

// Ratio is the multiplier to apply to an estimate, or 1 before any observation.
func (c *Calibrator) Ratio() float64 {
	if c == nil || c.samples == 0 || c.ratio <= 0 {
		return 1
	}
	return c.ratio
}

// Calibrated scales an estimate by the observed ratio.
func (c *Calibrator) Calibrated(estimate int) int {
	if c.Ratio() == 1 {
		return estimate
	}
	return int(float64(estimate) * c.Ratio())
}

// Samples reports how many observations back the ratio, so a caller can say
// whether a budget is measured or merely estimated.
func (c *Calibrator) Samples() int {
	if c == nil {
		return 0
	}
	return c.samples
}

// Tighten raises the calibration multiplier after a server context-length
// refusal so emergency compaction assumes a stricter token density. If
// estimated is below ceiling, the ratio is raised at least to
// (ceiling / estimated) * 1.15; otherwise it is bumped by 1.25x, clamped to
// CalibrationMax.
func (c *Calibrator) Tighten(estimated, ceiling int) {
	if c == nil {
		return
	}
	current := c.Ratio()
	next := current * 1.25
	if estimated > 0 && ceiling > 0 {
		implied := (float64(ceiling) / float64(estimated)) * 1.15
		if implied > next {
			next = implied
		}
	}
	if next > CalibrationMax {
		next = CalibrationMax
	}
	if next < current {
		next = current
	}
	c.ratio = next
	if c.samples == 0 {
		c.samples = 1
	}
}

// EvictionNotice formats the explicit harness notice inserted in place of
// evicted exchanges.
func EvictionNotice(omitted int) string {
	return fmt.Sprintf("[earlier conversation omitted to fit the context window: %d message(s) evicted]", omitted)
}

// EvictionPlan is a Tier 3 durable eviction decision.
type EvictionPlan struct {
	Evictions    []session.EvictionData
	Before       int
	After        int
	Insufficient bool
}

// Empty reports whether the eviction plan omits anything.
func (p EvictionPlan) Empty() bool { return len(p.Evictions) == 0 }

// Apply writes each planned HistoryEvicted event to log.
func (p EvictionPlan) Apply(log *session.Log) error {
	for _, ev := range p.Evictions {
		if _, err := log.Append(session.HistoryEvicted, ev); err != nil {
			return err
		}
	}
	return nil
}

// PlanEvictionFor plans Tier 3 durable exchange eviction when Tier 1 and Tier 2
// compaction still leave history above budget.Threshold().
//
// It preserves:
//   - the opening user task (first user message), or the summary that stands
//     for it once /compact has replaced the conversation,
//   - the latest active turn prompt (last non-tool-result user message), and
//   - the newest complete exchange (never splitting a tool call from its
//     matching tool result).
func PlanEvictionFor(
	spans []session.MessageSpan,
	systemPrompt string,
	tools []llm.ToolSchema,
	budget Budget,
	cal *Calibrator,
	target CompactionTarget,
) EvictionPlan {
	return planEvictionFor(spans, systemPrompt, tools, budget, cal, target, nil)
}

func planEvictionFor(
	spans []session.MessageSpan,
	systemPrompt string,
	tools []llm.ToolSchema,
	budget Budget,
	cal *Calibrator,
	target CompactionTarget,
	cache *TokenCache,
) EvictionPlan {
	messages := make([]llm.Message, len(spans))
	for i, s := range spans {
		messages[i] = s.Message
	}
	before := cal.Calibrated(countRequestTokensFor(systemPrompt, tools, messages, target, cache))
	plan := EvictionPlan{Before: before, After: before}
	if before <= budget.Threshold() || len(spans) <= 2 {
		plan.Insufficient = before > budget.Threshold()
		return plan
	}

	scale := cal.Ratio()
	msgTokens := func(msg llm.Message) int {
		return int(float64(countMessageBlocks(msg, target, cache)) * scale)
	}

	// Group spans into atomic exchange units so a ToolCallBlock assistant
	// message and its matching ToolResultBlock user message(s) are never split.
	type unit struct {
		start  int
		end    int // exclusive
		tokens int
	}
	var units []unit
	for i := 0; i < len(spans); {
		j := i + 1
		if spans[i].Message.Role == llm.RoleAssistant && messageHasToolCall(spans[i].Message) {
			for j < len(spans) && (messageHasToolResult(spans[j].Message) || spans[j].Message.Role == llm.RoleSystem) {
				j++
			}
		}
		tok := 0
		for k := i; k < j; k++ {
			tok += msgTokens(spans[k].Message)
		}
		units = append(units, unit{start: i, end: j, tokens: tok})
		i = j
	}
	if len(units) <= 2 {
		plan.Insufficient = true
		return plan
	}

	// Identify protected anchor units: opening user task, latest active turn
	// prompt, and newest complete exchange.
	openingUnit := -1
	if spans[0].Message.Role == llm.RoleUser && (!spans[0].IsEvictionNotice || spans[0].IsSummary) {
		openingUnit = 0
	}
	latestPromptUnit := -1
	for uIdx := len(units) - 1; uIdx >= 0; uIdx-- {
		s := spans[units[uIdx].start]
		if s.Message.Role == llm.RoleUser && !s.IsEvictionNotice && !messageHasToolResult(s.Message) {
			latestPromptUnit = uIdx
			break
		}
	}
	lastUnit := len(units) - 1

	// Build contiguous evictable unit regions in oldest-first order.
	type region struct {
		from int // inclusive unit index
		to   int // exclusive unit index
	}
	var regions []region
	startAfterOpening := 0
	if openingUnit == 0 {
		startAfterOpening = 1
	}
	if latestPromptUnit > startAfterOpening && latestPromptUnit < lastUnit {
		regions = append(regions, region{from: startAfterOpening, to: latestPromptUnit})
		if latestPromptUnit+1 < lastUnit {
			regions = append(regions, region{from: latestPromptUnit + 1, to: lastUnit})
		}
	} else {
		endBeforeLast := lastUnit
		if latestPromptUnit > openingUnit && latestPromptUnit == lastUnit {
			endBeforeLast = latestPromptUnit
		}
		if startAfterOpening < endBeforeLast {
			regions = append(regions, region{from: startAfterOpening, to: endBeforeLast})
		}
	}

	need := before - budget.Target()
	totalSaved := 0
	for _, r := range regions {
		if totalSaved >= need {
			break
		}
		fromSeq := 0
		throughSeq := 0
		omitted := 0
		newEvicted := 0
		droppedTokens := 0

		for uIdx := r.from; uIdx < r.to; uIdx++ {
			u := units[uIdx]
			for k := u.start; k < u.end; k++ {
				sp := spans[k]
				if sp.IsEvictionNotice {
					if fromSeq == 0 || sp.EvictedFromSeq < fromSeq {
						fromSeq = sp.EvictedFromSeq
					}
					if sp.EvictedThroughSeq > throughSeq {
						throughSeq = sp.EvictedThroughSeq
					}
					omitted += sp.EvictedCount
				} else {
					if fromSeq == 0 || sp.FromSeq < fromSeq {
						fromSeq = sp.FromSeq
					}
					if sp.ToSeq > throughSeq {
						throughSeq = sp.ToSeq
					}
					omitted++
					newEvicted++
				}
			}
			droppedTokens += u.tokens
			if newEvicted == 0 {
				continue
			}
			notice := EvictionNotice(omitted)
			noticeTokens := msgTokens(llm.Message{
				Role:    llm.RoleUser,
				Content: []llm.ContentBlock{llm.TextBlock{Text: notice}},
			})
			netSaved := droppedTokens - noticeTokens
			if totalSaved+netSaved >= need {
				break
			}
		}

		if newEvicted == 0 || fromSeq <= 0 || throughSeq < fromSeq {
			continue
		}
		notice := EvictionNotice(omitted)
		noticeTokens := msgTokens(llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: notice}},
		})
		netSaved := droppedTokens - noticeTokens
		if netSaved <= 0 {
			continue
		}
		plan.Evictions = append(plan.Evictions, session.EvictionData{
			FromSeq:         fromSeq,
			ThroughSeq:      throughSeq,
			OmittedMessages: omitted,
			Notice:          notice,
		})
		totalSaved += netSaved
	}

	plan.After = before - totalSaved
	plan.Insufficient = plan.After > budget.Threshold()
	return plan
}

func messageHasToolCall(msg llm.Message) bool {
	for _, b := range msg.Content {
		if _, ok := b.(llm.ToolCallBlock); ok {
			return true
		}
	}
	return false
}

func messageHasToolResult(msg llm.Message) bool {
	for _, b := range msg.Content {
		if _, ok := b.(llm.ToolResultBlock); ok {
			return true
		}
	}
	return false
}

// isContextLengthError reports whether err is a provider transport error
// indicating the request exceeded the model's context window, including HTTP
// 400/413/422/500 responses and in-stream *transport.Error failures.
func isContextLengthError(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if !te.InStream() {
		switch te.Status {
		case http.StatusBadRequest,
			http.StatusRequestEntityTooLarge,
			http.StatusUnprocessableEntity,
			http.StatusInternalServerError:
		default:
			return false
		}
	}
	body := te.Body
	if body == "" && te.Err != nil {
		body = te.Err.Error()
	}
	return transport.HasContextLengthMarker(body)
}

const (
	minParsedContextWindow = 512
	maxParsedContextWindow = 1 << 24
)

var contextLimitPatterns = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:n_ctx|num_ctx|max_model_len|max_context_length|context_length)\b\s*[:=]\s*(\d+)`),
		regexp.MustCompile(`(?i)\b(?:n_ctx|num_ctx)\s*\(\s*(\d+)\s*(?:tokens?)?\s*\)`),
		regexp.MustCompile(`(?i)(?:available\s+context(?:\s+size)?|context\s+(?:window|length|size|limit)|maximum\s+context(?:\s+length)?|max\s+context(?:\s+length)?|token\s+limit)\s*(?:is|of|:|=|\()\s*(\d+)`),
		regexp.MustCompile(`(?i)>\s*(\d+)\s*(?:tokens?\s+)?maximum\b`),
	}
})

// parseContextLimitFromError extracts an explicit server-reported context
// window limit from a transport error body when present (for example llama.cpp
// n_ctx JSON/text, vLLM maximum context length, Ollama num_ctx, or Anthropic
// maximum token diagnostics).
func parseContextLimitFromError(err error) (int, bool) {
	var te *transport.Error
	if !errors.As(err, &te) {
		return 0, false
	}
	body := strings.TrimSpace(te.Body)
	if body == "" && te.Err != nil {
		body = strings.TrimSpace(te.Err.Error())
	}
	if body == "" {
		return 0, false
	}
	if n, ok := parseContextLimitJSON(body); ok {
		return n, true
	}
	for _, re := range contextLimitPatterns() {
		if m := re.FindStringSubmatch(body); len(m) >= 2 {
			if n, convErr := strconv.Atoi(m[1]); convErr == nil && n >= minParsedContextWindow && n <= maxParsedContextWindow {
				return n, true
			}
		}
	}
	return 0, false
}

func parseContextLimitJSON(body string) (int, bool) {
	start := strings.IndexByte(body, '{')
	if start < 0 {
		return 0, false
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(body[start:]), &obj); err != nil {
		return 0, false
	}
	if n, ok := extractContextLimitFromMap(obj); ok {
		return n, true
	}
	if nested, ok := obj["error"].(map[string]any); ok {
		if n, ok := extractContextLimitFromMap(nested); ok {
			return n, true
		}
	}
	return 0, false
}

func extractContextLimitFromMap(m map[string]any) (int, bool) {
	for _, key := range []string{"n_ctx", "num_ctx", "max_model_len", "max_context_length", "context_length"} {
		raw, ok := m[key]
		if !ok {
			continue
		}
		var n int
		switch v := raw.(type) {
		case float64:
			n = int(v)
		case int:
			n = v
		case string:
			parsed, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				continue
			}
			n = parsed
		default:
			continue
		}
		if n >= minParsedContextWindow && n <= maxParsedContextWindow {
			return n, true
		}
	}
	return 0, false
}
