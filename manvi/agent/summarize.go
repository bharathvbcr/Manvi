package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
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

// summaryInstruction asks for the text that will stand for the conversation.
const summaryInstruction = `The conversation above is about to be replaced by a summary, to free space in the context window. Write that summary now. It is the only record of the conversation you will have when the work continues, so anything left out is lost.

Cover, in this order, leaving out a heading that has nothing under it:
1. Goal: what the user asked for, including every constraint, preference and correction they gave, in their words where the wording matters.
2. State: what has been done and verified, and what has been done but not verified.
3. Files and code: each file read, changed or created that still matters, with its path, and the exact names, signatures, commands or snippets the remaining work needs.
4. Findings: decisions made and why, errors met and how they were resolved, and approaches that were ruled out.
5. Next: what was in progress when this summary was requested, what is left, and any question still waiting on the user.

Report only what the conversation contains, and keep exact paths, identifiers, numbers and error text. Do not continue the work, do not call a tool, and reply with the summary alone.`

// summaryNotice is the message that stands for the conversation.
func summaryNotice(omitted int, summary string) string {
	return fmt.Sprintf("[The conversation so far was compacted at the user's request: %d message(s) were replaced by the summary below. "+
		"The full messages are no longer in context; read a file again before relying on its exact contents.]\n\n%s", omitted, summary)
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
// model, and returns what that did and what it cost. It is /compact: nothing
// calls it unless the operator asked.
//
// The conversation goes out as a turn would send it, with the same system prompt
// and tools, so a provider's prompt cache still serves it and signed reasoning
// is replayed behind the prefix it was signed under. Tool calls are off, and one
// instruction follows. A history over budget is first compacted as any turn's
// is. The llm/request waterfall does not run: its listeners shape the turns of
// the conversation, and this request is about it.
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
	for _, s := range spans {
		if s.IsEvictionNotice {
			report.Messages += s.EvictedCount
		} else {
			report.Messages++
		}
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
	defer l.closeOpenBoundaries()

	request, before, err := l.summaryRequest(ctx)
	if err != nil {
		return report, out, err
	}
	step, err := l.log.Append(session.StepStart, nil)
	if err != nil {
		return report, out, err
	}
	l.stepOpen, l.spent = true, session.StepEndData{NoResponse: true}

	response, err := l.stream(ctx, request, func(llm.Chunk) error { return nil })
	if hasUsage(response.Usage) || err == nil {
		l.recordUsage(&out, step.Step, response.Usage)
	}
	if err != nil {
		return report, out, err
	}
	if err := l.endStep(); err != nil {
		return report, out, err
	}
	if report.Text, err = summaryText(request, response); err != nil {
		return report, out, err
	}

	// Sized before anything is written, in the form the log will hold it.
	notice := l.log.Scrubbed(summaryNotice(report.Messages, report.Text))
	fixed := l.requestTokens(nil)
	report.Request = l.requestTokens([]llm.Message{{
		Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: notice}},
	}})
	report.Before, report.After = before-fixed, report.Request-fixed
	if report.After >= report.Before {
		return report, out, fmt.Errorf("the summary is no smaller than the conversation (about %d tokens against %d), so the conversation was kept",
			report.After, report.Before)
	}

	// Through the step that wrote the summary: every message of the log is
	// older than it, including one the projection leaves out.
	if _, err := l.log.Append(session.HistoryEvicted, session.EvictionData{
		FromSeq: 1, ThroughSeq: step.Seq, OmittedMessages: report.Messages, Notice: notice, Summary: true,
	}); err != nil {
		return report, out, err
	}
	if err := l.reopenFrame(); err != nil {
		return report, out, err
	}
	return report, out, l.endTurn()
}

// summaryRequest is the request that asks for the summary, and the estimated
// size of a request carrying the conversation as it stands.
func (l *Loop) summaryRequest(ctx context.Context) (llm.Request, int, error) {
	if err := l.settleFrameContext(ctx); err != nil {
		return llm.Request{}, 0, err
	}
	messages, err := l.log.DeriveMessagesView()
	if err != nil {
		return llm.Request{}, 0, err
	}
	before := l.requestTokens(messages)
	prepared, _, err := l.compactPrepared(ctx, messages)
	if err != nil {
		return llm.Request{}, 0, err
	}
	if l.cfg.AssertInvariant {
		if err := session.AssertModelVisibleFor(l.log, prepared.messages, false); err != nil {
			return llm.Request{}, 0, err
		}
	}

	request := l.newRequest(prepared.messages, l.schemas(), l.openingEffort())
	if frame := l.frozenFrame(); frame != nil {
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
	return request, before, nil
}

// summaryMaxTokens raises the face's output bound to maxSummaryTokens where the
// model and what is left of the window allow it. A face that names no bound
// leaves it to the adapter, here as everywhere.
func (l *Loop) summaryMaxTokens(ctx context.Context, request llm.Request) int {
	if l.cfg.MaxTokens <= 0 || l.cfg.MaxTokens >= maxSummaryTokens {
		return l.cfg.MaxTokens
	}
	limit := maxSummaryTokens
	if c, ok := llm.CapabilityFor(ctx, l.cfg.Provider, l.cfg.Model); ok && c.MaxOutputTokens > 0 {
		limit = min(limit, c.MaxOutputTokens)
	}
	budget := l.budgetFor(ctx)
	limit = min(limit, budget.ContextWindow-budget.Overhead-l.requestTokens(request.Messages))
	return max(limit, l.cfg.MaxTokens)
}

// requestTokens estimates a request of this conversation carrying messages.
func (l *Loop) requestTokens(messages []llm.Message) int {
	system := l.cfg.SystemPrompt
	if frame := l.frozenFrame(); frame != nil {
		system = frame.System
	}
	return l.calib.Calibrated(countRequestTokensFor(system, l.wireSchemas(), messages,
		CompactionTarget{Provider: l.cfg.Provider, Model: l.cfg.Model}, nil))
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
func (l *Loop) reopenFrame() error {
	frame := l.frozenFrame()
	if frame == nil {
		return nil
	}
	system := l.log.Scrubbed(l.cfg.SystemPrompt)
	if system == "" {
		system = frame.System
	}
	tools := l.declarableSchemas()
	if _, err := l.log.Append(session.WireFrame, session.FrameData{
		System: system, Tools: sortedTools(tools), Why: session.WhySummarized, Hosted: l.hostedFrame(tools),
	}); err != nil {
		return err
	}
	l.wire = l.log.Wire()
	return nil
}
