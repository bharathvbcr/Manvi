package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// ErrNothingToSummarize is Summarize's answer for a conversation with no
// message in it, or one that is already nothing but a summary.
var ErrNothingToSummarize = errors.New("there is nothing to compact yet")

// maxSummaryTokens is the output bound a summary asks for when the face names a
// smaller one. A reasoning model spends the same budget on its thinking, and a
// summary cut off half way is refused, so the bound a face picked for ordinary
// replies can be too tight. It is a design constant, not a measurement, and it
// is held to what the window has left (see summaryMaxTokens).
const maxSummaryTokens = 16384

// minSummaryMaxTokens is the small positive floor summaryMaxTokens uses when
// estimated remaining room is non-positive, so local adapters never mistake a
// zero bound for "unset" and substitute a larger default output cap.
const minSummaryMaxTokens = 256

// summaryInstruction asks for the text that will stand for the conversation.
const summaryInstruction = `The conversation above is about to be replaced by a summary, to free space in the context window. Write that summary now. It is the only record of the conversation you will have when the work continues, so anything left out is lost.

Cover, in this order, leaving out a heading that has nothing under it:
1. Goal: what the user asked for, including every constraint, preference and correction they gave, in their words where the wording matters.
2. State: what has been done and verified, and what has been done but not verified.
3. Files and code: each file read, changed or created that still matters, with its path, and the exact names, signatures, commands or snippets the remaining work needs.
4. Findings: decisions made and why, errors met and how they were resolved, and approaches that were ruled out.
5. Next: what was in progress when this summary was requested, what is left, and any question still waiting on the user.

Report only what the conversation contains, and keep exact paths, identifiers, numbers and error text. Do not continue the work, do not call a tool, and reply with the summary alone.`

const (
	// An automatic summary is due once the request has taken this share of the
	// budget and the messages since the last summary are most of what fills it
	// (autoSummaryRoomy, a divisor of the budget). It is short of the whole on
	// purpose: at the budget itself results would be shortened to make room, and
	// the model would be summarizing what was left of them.
	autoSummaryNum   = 85
	autoSummaryDen   = 100
	autoSummaryRoomy = 2

	// In a window mostly taken by the system prompt and tools that rule would
	// ask for a summary every few steps, where shortening old results is free and
	// keeps the newest whole. There it waits until shortening is not enough and
	// whole exchanges would be dropped, and until the messages are at least this
	// part of the budget: below that a summary frees too little to be worth it.
	autoSummaryCramped = 8

	// minSummaryRoom is the output, in tokens, a request for a summary must have
	// left in the window to go out without dropping exchanges first.
	minSummaryRoom = 2048

	// maxQuotedPrompt bounds, in bytes, how much of the turn's prompt an
	// automatic summary quotes.
	maxQuotedPrompt = 8000
)

// summaryNotice is the message that stands for the conversation. why finishes
// "was compacted".
func summaryNotice(why string, omitted int, summary string) string {
	return fmt.Sprintf("[The conversation so far was compacted %s: %d message(s) were replaced by the summary below. "+
		"The full messages are no longer in context; read a file again before relying on its exact contents.]\n\n%s", why, omitted, summary)
}

// promptQuote restates the prompt of the turn in progress after a summary that
// covers it, so the request is not left to the model's own account of it.
func promptQuote(prompt llm.Message) string {
	text, _ := tools.TruncateHeadTail(prompt.Text(), maxQuotedPrompt, func(lines, _ int) string {
		return fmt.Sprintf("[%d line(s) of the request omitted]", lines)
	})
	images := 0
	for _, b := range prompt.Content {
		if _, ok := b.(llm.ImageBlock); ok {
			images++
		}
	}
	if images > 0 {
		text = strings.TrimSpace(fmt.Sprintf("%s\n[%d image(s) came with it and are no longer in context]", text, images))
	}
	return "\n\n[The request being worked on, as it was given:]\n" + text +
		"\n\n[The work is still in progress. Continue it from the summary.]"
}

// SummaryReport is what a Summarize did.
type SummaryReport struct {
	// Text is the summary the model wrote.
	Text string
	// Messages is how many messages it stands for, an earlier summary's
	// included.
	Messages int
	// Before and After are the estimated tokens of the conversation and of the
	// summary standing for it. Neither counts the system prompt and tools,
	// which no summary shrinks.
	Before, After int
	// Request is the estimated size of a request now, those included.
	Request int
}

// Summarize replaces the conversation with a summary written by this loop's own
// model, and returns what that did and what it cost. It is /compact: the
// operator asked for it, between turns. autoSummarize is the same thing done
// inside a turn.
//
// The summary is recorded as one HistoryEvicted event over everything the log
// holds, so the projection, a resume and the model-visible invariant all read it
// from there, and the messages it replaced stay in the log as evidence.
//
// Nothing is replaced unless a whole and smaller summary came back. A reply that
// was cut off, refused, empty, or a tool call leaves the conversation as it was,
// and its cost is still in the outcome.
func (l *Loop) Summarize(ctx context.Context) (report SummaryReport, out Outcome, err error) {
	if err := ctx.Err(); err != nil {
		return report, out, err
	}
	spans, err := l.log.DeriveMessageSpans()
	if err != nil {
		return report, out, err
	}
	if len(spans) == 0 || (len(spans) == 1 && spans[0].IsSummary) {
		return report, out, ErrNothingToSummarize
	}
	if err := CheckSpendBreaker(l.cfg.SpendConfigDir, l.sessionID); err != nil {
		return report, out, err
	}

	// A turn of its own, so its cost has a step/end record like any other and
	// retention, which drops whole turns, never splits it.
	turn, err := l.log.Append(session.TurnStart, nil)
	if err != nil {
		return report, out, err
	}
	l.turnOpen, l.currentTurn = true, turn.Turn
	l.openCalls, l.pendingShown = nil, nil
	defer func() { l.closeOpenBoundaries(err) }()

	report, err = l.summaryStep(ctx, &out, spans, 0, false, func(n int, summary string) string {
		return summaryNotice("at the user's request", n, summary)
	})
	if err != nil {
		return report, out, err
	}
	return report, out, l.endTurn(session.TurnEndData{})
}

// autoSummarize replaces the conversation with a summary when it has nearly
// filled the window, and reports whether it took a step of the turn to try.
//
// It runs between steps, when every call has its result. User messages nothing
// has answered yet stay as they are, after the summary; a prompt the turn is
// already working on is covered by it, and quoted.
//
// A summary that cannot be used never costs the turn: it is off until the next
// one, and the history is shortened and evicted as it would have been. Only a
// cancelled context or a log that refuses the step's end is an error.
func (l *Loop) autoSummarize(ctx context.Context, out *Outcome) (stepped bool, err error) {
	// The last step a turn may take is for the work, not for making room.
	if !l.cfg.AutoSummarize || l.autoSummaryOff || len(l.openCalls) > 0 || out.BudgetSpent+1 >= l.cfg.MaxSteps {
		return false, nil
	}
	spans, through, err := l.summaryDue(ctx)
	if err != nil || len(spans) == 0 {
		return false, err
	}
	if CheckSpendBreaker(l.cfg.SpendConfigDir, l.sessionID) != nil {
		// The step that follows makes the same check and ends the turn on it.
		return false, nil //nolint:nilerr // the refusal is reported by the next step, not lost
	}

	_, err = l.summaryStep(ctx, out, spans, through, true, func(n int, summary string) string {
		notice := summaryNotice("automatically because the context window was nearly full", n, summary)
		if l.promptSeq <= through {
			notice += promptQuote(l.prompt)
		}
		return notice
	})
	if l.stepOpen {
		stepped = true
		if endErr := l.endStep(); endErr != nil {
			return stepped, errors.Join(err, endErr)
		}
	}
	if ctx.Err() != nil {
		return stepped, ctx.Err()
	}
	if err != nil {
		l.autoSummaryOff = true
		out.AutoSummaryFailed = boundField(err.Error())
		return stepped, nil
	}
	out.AutoSummaries++
	// What these remember having returned is no longer in front of the model, and
	// the summary tells it to look again.
	l.repeats.Reset()
	clear(l.progress.seen)
	l.pendingShown = nil
	return true, nil
}

// summaryDue is the messages an automatic summary would stand for now and the
// last event it covers, or none when it is not time for one.
func (l *Loop) summaryDue(ctx context.Context) ([]session.MessageSpan, int, error) {
	messages, err := l.log.DeriveMessagesView()
	if err != nil {
		return nil, 0, err
	}
	prepared, err := l.prepareHistoryContext(ctx, messages)
	if err != nil {
		return nil, 0, err
	}
	schemas := l.wireSchemas(ctx)
	target, err := l.budgetTarget(ctx, schemas)
	if err != nil {
		return nil, 0, err
	}
	budget := l.budgetFor(ctx)
	threshold := budget.Threshold()
	mark := int(int64(threshold) * autoSummaryNum / autoSummaryDen)
	if l.calib.Calibrated(l.tokenCache.CountRequestTokensFor(l.cfg.SystemPrompt, schemas, prepared.messages, target)) <= mark {
		return nil, 0, nil
	}
	// A server that clears old tool results itself makes that room for free.
	if ServerSideClearing(l.cfg.Provider, schemas) &&
		l.calib.Calibrated(estimateAfterServerClearingFor(l.cfg.SystemPrompt, schemas, prepared.messages, target, &l.tokenCache)) <= mark {
		return nil, 0, nil
	}

	through := l.log.SummaryBound()
	spans, err := l.log.DeriveMessageSpans()
	if err != nil {
		return nil, 0, err
	}
	fresh := 0
	covered := spans[:0]
	for _, s := range spans {
		if !s.IsEvictionNotice && s.FromSeq > through {
			continue
		}
		covered = append(covered, s)
		if !s.IsSummary {
			fresh += countMessageBlocks(s.Message, target, nil)
		}
	}
	switch fresh = l.calib.Calibrated(fresh); {
	case fresh >= threshold/autoSummaryRoomy:
		return covered, through, nil
	case fresh < threshold/autoSummaryCramped:
		return nil, 0, nil
	}
	plan, err := l.planShortening(prepared.messages, schemas, budget, target)
	if err != nil || !plan.Insufficient {
		return nil, 0, err
	}
	return covered, through, nil
}

// summaryStep asks for the summary in one step of the open turn and puts it in
// place of covered, the messages up to the event through (0 for all of them).
//
// The conversation goes out as a turn would send it, with the same system prompt
// and tools, so a provider's prompt cache still serves it and signed reasoning
// is replayed behind the prefix it was signed under. Tool calls are off, and one
// instruction follows. A history over budget has its tool results shortened as any
// turn's has, and loses exchanges only if it would not fit the window without. The llm/request waterfall does not run: its listeners shape the turns of
// the conversation, and this request is about it.
//
// An error leaves the conversation as it was. The step may still be open then,
// for the caller to close.
func (l *Loop) summaryStep(ctx context.Context, out *Outcome, covered []session.MessageSpan, through int, auto bool,
	notice func(omitted int, summary string) string) (report SummaryReport, err error) {
	for _, s := range covered {
		if s.IsEvictionNotice {
			report.Messages += s.EvictedCount
		} else {
			report.Messages++
		}
	}

	step, err := l.log.Append(session.StepStart, session.StepStartData{Summarizing: true})
	if err != nil {
		return report, err
	}
	l.stepOpen, l.spent = true, session.StepEndData{NoResponse: true}
	if through == 0 {
		// Every message of the log is older than the step, including one the
		// projection leaves out.
		through = step.Seq
	}

	request, beforeRaw, err := l.summaryRequest(ctx)
	if err != nil {
		return report, err
	}
	var response llm.Response
	for overflowRetries := 0; ; {
		response, err = l.stream(ctx, request, func(llm.Chunk) error { return nil })
		if err == nil {
			l.recordUsage(out, step.Step, response.Usage)
			break
		}
		if hasUsage(response.Usage) {
			l.recordUsage(out, step.Step, response.Usage)
		}
		if !isContextLengthError(err) || overflowRetries >= maxOverflowRetries {
			return report, err
		}
		nextReq, recovered, recoverErr := l.recoverSummaryOverflow(ctx, request, err)
		if recoverErr != nil {
			return report, recoverErr
		}
		if !recovered {
			return report, err
		}
		overflowRetries++
		request = nextReq
	}
	if report.Text, err = summaryText(request, response); err != nil {
		return report, err
	}

	// Sized before anything is written, in the form the log will hold it.
	text := l.log.Scrubbed(notice(report.Messages, report.Text))
	after := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}}}
	kept, err := l.log.DeriveMessageSpans()
	if err != nil {
		return report, err
	}
	for _, s := range kept {
		if !s.IsEvictionNotice && s.FromSeq > through {
			after = append(after, s.Message)
		}
	}
	fixed := l.requestTokens(ctx, nil)
	report.Request = l.requestTokens(ctx, after)
	report.Before, report.After = l.calib.Calibrated(beforeRaw), report.Request-fixed
	if report.After >= report.Before {
		return report, fmt.Errorf("the summary is no smaller than the conversation (about %d tokens against %d), so the conversation was kept",
			report.After, report.Before)
	}

	if _, err := l.log.Append(session.HistoryEvicted, session.EvictionData{
		FromSeq: 1, ThroughSeq: through, OmittedMessages: report.Messages, Notice: text, Summary: true,
		Auto: auto, BeforeTokens: report.Before, AfterTokens: report.After,
	}); err != nil {
		return report, err
	}
	if err := l.reopenFrame(ctx); err != nil {
		return report, err
	}
	return report, l.endStep()
}

// summaryRequest is the request that asks for the summary, and the uncalibrated
// token estimate of the conversation messages (excluding fixed system/tool
// overhead) as it stands.
func (l *Loop) summaryRequest(ctx context.Context) (llm.Request, int, error) {
	if err := l.settleFrame(ctx); err != nil {
		return llm.Request{}, 0, err
	}
	messages, err := l.log.DeriveMessagesView()
	if err != nil {
		return llm.Request{}, 0, err
	}
	beforeRaw := l.uncalibratedRequestTokens(ctx, messages) - l.uncalibratedRequestTokens(ctx, nil)
	l.summarizing = true
	prepared, _, err := l.compactPrepared(ctx, messages)
	l.summarizing = false
	if err != nil {
		return llm.Request{}, 0, err
	}
	if l.cfg.AssertInvariant {
		if err := session.AssertModelVisibleFor(l.log, prepared.messages, false); err != nil {
			return llm.Request{}, 0, err
		}
	}

	request := l.newRequest(prepared.messages, l.schemas(), l.openingEffort())
	if frame := l.frozenFrame(ctx); frame != nil {
		request.System, request.Tools = frame.System, frame.Tools
	}
	request.NoToolCalls = true
	replay := prepared.replay
	if replay.Messages == nil {
		replay = llm.ReplayHistory{Messages: prepared.messages, Drops: prepared.drops}
	}
	request.Messages, prepared.drops = replay.LowerToolHistoryForRequest(ctx, l.cfg.Provider, request)
	if err := l.recordPreparedDrops(prepared); err != nil {
		return llm.Request{}, 0, err
	}

	// A notice nothing answered rode a request that failed. The projection drops
	// it when the next user message arrives, and the instruction is one.
	request.Messages = slices.Clone(request.Messages)
	for n := len(request.Messages); n > 0 && request.Messages[n-1].Role == llm.RoleSystem; n-- {
		request.Messages = request.Messages[:n-1]
	}
	request.Messages = append(request.Messages, llm.Message{
		Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: summaryInstruction}},
	})
	request.MaxTokens = l.summaryMaxTokens(ctx, request)
	if l.cfg.Registry != nil {
		if _, _, err := l.cfg.Registry.Resolve(l.cfg.Provider.Name(), request); err != nil {
			return llm.Request{}, 0, err
		}
	}
	return request, beforeRaw, nil
}

// recoverSummaryOverflow tightens the loop's effective context window and
// tokenizer calibration after a server context-length refusal on a summary
// request, then shrinks request.MaxTokens (or rebuilds the request with tighter
// compaction once MaxTokens is already at the floor) before retrying.
func (l *Loop) recoverSummaryOverflow(ctx context.Context, request llm.Request, overflowErr error) (llm.Request, bool, error) {
	if err := ctx.Err(); err != nil {
		return llm.Request{}, false, err
	}
	currentWindow := l.budgetFor(ctx).ContextWindow
	failedEst := l.calib.Calibrated(l.lastEstimate)

	var nextCeiling int
	var source string
	parsedLimit, hasParsedLimit := parseContextLimitFromError(overflowErr)
	if hasParsedLimit && parsedLimit > 0 {
		nextCeiling = parsedLimit
		if currentWindow > 0 && nextCeiling > currentWindow {
			nextCeiling = currentWindow
		}
		source = "overflow_parsed"
	} else {
		if failedEst > 0 {
			nextCeiling = int(float64(failedEst) * 0.85)
		}
		if currentWindow > 0 && (nextCeiling <= 0 || nextCeiling >= currentWindow) {
			nextCeiling = int(float64(currentWindow) * 0.85)
		}
		if nextCeiling < minSmallThreshold {
			nextCeiling = minSmallThreshold
		}
		source = "overflow_inferred"
	}

	windowShrank := false
	if nextCeiling > 0 && (l.effectiveWindow <= 0 || nextCeiling < l.effectiveWindow) {
		if currentWindow <= 0 || nextCeiling < currentWindow {
			windowShrank = true
		}
		l.effectiveWindow = nextCeiling
		l.effectiveWindowAuthoritative = false
		if l.log != nil {
			if _, err := l.appendEvent(session.ContextWindowDiscovered, session.ContextWindowData{
				Provider:      l.cfg.Provider.Name(),
				Model:         l.cfg.Model,
				ContextWindow: nextCeiling,
				Source:        source,
			}); err != nil {
				return llm.Request{}, false, err
			}
		}
	}

	budget := l.budgetFor(ctx)
	ceiling := budget.ContextWindow - request.MaxTokens
	if ceiling <= 0 {
		ceiling = budget.Threshold()
	}
	if !hasParsedLimit || !windowShrank || l.calib.Calibrated(l.lastEstimate) <= ceiling {
		l.calib.Tighten(l.lastEstimate, ceiling)
	}

	// First try shrinking MaxTokens without evicting exchanges the summary is
	// about to replace.
	if request.MaxTokens > minSummaryMaxTokens {
		nextMaxTokens := l.summaryMaxTokens(ctx, request)
		if nextMaxTokens >= request.MaxTokens {
			nextMaxTokens = max(minSummaryMaxTokens, request.MaxTokens/2)
		}
		if nextMaxTokens < request.MaxTokens {
			request.MaxTokens = nextMaxTokens
			return request, true, nil
		}
	}

	// MaxTokens is already at the floor; rebuild the summary request so
	// compaction can free prompt room under the tighter window/calibration.
	nextReq, _, err := l.summaryRequest(ctx)
	if err != nil {
		return llm.Request{}, false, err
	}
	return nextReq, true, nil
}

// summaryMaxTokens chooses a positive output bound for a summary request,
// clamped to the model's output capability and what remains of the context
// window so prompt_tokens + max_tokens fits even when MaxTokens is unset (0) or
// exceeds remaining room.
func (l *Loop) summaryMaxTokens(ctx context.Context, request llm.Request) int {
	limit := max(maxSummaryTokens, l.cfg.MaxTokens)
	if c, ok := llm.CapabilityFor(ctx, l.cfg.Provider, l.cfg.Model); ok && c.MaxOutputTokens > 0 {
		limit = min(limit, c.MaxOutputTokens)
	}
	budget := l.budgetFor(ctx)
	remaining := budget.ContextWindow - budget.Overhead - l.requestTokens(ctx, request.Messages)
	if remaining < minSummaryMaxTokens {
		remaining = minSummaryMaxTokens
	}
	return min(limit, remaining)
}

// uncalibratedRequestTokens estimates a request of this conversation carrying
// messages before applying the tokenizer calibration ratio.
func (l *Loop) uncalibratedRequestTokens(ctx context.Context, messages []llm.Message) int {
	system := l.cfg.SystemPrompt
	if frame := l.frozenFrame(ctx); frame != nil {
		system = frame.System
	}
	return countRequestTokensFor(system, l.wireSchemas(ctx), messages,
		CompactionTarget{Provider: l.cfg.Provider, Model: l.cfg.Model}, nil)
}

// requestTokens estimates a request of this conversation carrying messages.
func (l *Loop) requestTokens(ctx context.Context, messages []llm.Message) int {
	return l.calib.Calibrated(l.uncalibratedRequestTokens(ctx, messages))
}

// summaryText is the summary in response, or why it cannot stand for the
// conversation.
func summaryText(request llm.Request, response llm.Response) (string, error) {
	// The stop reason is a claim made by the server, and some report a reply
	// that ran into the cap as finished (see hitOutputCap).
	limit := response.MaxTokensApplied
	if limit <= 0 {
		limit = request.MaxTokens
	}
	text := strings.TrimSpace(response.Message.Text())
	switch {
	case response.StopReason == llm.StopMaxTokens || (limit > 0 && response.Usage.OutputTokens >= limit):
		return "", errors.New("the summary was cut off at the output limit, so the conversation was kept")
	case len(response.Message.ToolCalls()) > 0 || len(response.Malformed) > 0:
		return "", errors.New("the model called a tool instead of writing a summary, so the conversation was kept")
	case response.StopReason != llm.StopEndTurn:
		return "", fmt.Errorf("the model stopped with %q instead of finishing the summary, so the conversation was kept", response.StopReason)
	case text == "":
		return "", errors.New("the model returned an empty summary, so the conversation was kept")
	}
	return text, nil
}

// reopenFrame starts the wire frame again behind the summary, from the prompt and
// tools this loop holds now. The notices that had moved the model on from the old
// frame's prompt went with the conversation.
func (l *Loop) reopenFrame(ctx context.Context) error {
	frame := l.frozenFrame(ctx)
	if frame == nil {
		return nil
	}
	system := l.log.Scrubbed(l.cfg.SystemPrompt)
	if system == "" {
		system = frame.System
	}
	declared := l.declarableSchemas()
	if _, err := l.log.Append(session.WireFrame, session.FrameData{
		System: system, Tools: sortedTools(declared), Why: session.WhySummarized, Hosted: l.hostedFrame(declared),
	}); err != nil {
		return err
	}
	l.wire = l.log.Wire()
	return nil
}
