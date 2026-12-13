package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	// DefaultSummaryMaxTokens caps summary output when Config.SummaryMaxTokens
	// is left at zero.
	DefaultSummaryMaxTokens = 1024

	// MaxSummaryMaxTokens is the hard ceiling on summary output tokens so a
	// misconfigured summary budget cannot consume the entire context window.
	MaxSummaryMaxTokens = 4096

	// DefaultSummaryTimeout bounds one rolling summarization model call when
	// Config.SummaryTimeout is left at zero.
	DefaultSummaryTimeout = 60 * time.Second

	// summaryHeader prefixes every projected HistorySummary message so the
	// model clearly recognizes it as a condensed checkpoint of earlier turns.
	summaryHeader = "[Conversation Summary — earlier exchanges condensed]"

	// summarySystemPrompt instructs the summary model to produce a concise,
	// structured checkpoint preserving task state and file modifications.
	summarySystemPrompt = "You are summarizing earlier conversation history for an ongoing coding session. " +
		"Produce a concise, structured checkpoint preserving:\n" +
		"1. The user's original goal and constraints\n" +
		"2. Key findings, errors diagnosed, and decisions made\n" +
		"3. Exact file paths inspected or modified and what changed\n" +
		"4. Current state and remaining next steps\n" +
		"Be factual and compact. Do not invent details."

	// maxOverflowRetriesPerStep bounds emergency HTTP 400 context-length
	// recovery attempts for a single step.
	maxOverflowRetriesPerStep = 1

	// maxOverflowRetriesPerTurn bounds total emergency HTTP 400 context-length
	// recovery attempts across one turn so recovery can never loop indefinitely.
	maxOverflowRetriesPerTurn = 2
)

// isCleanSummaryBoundary reports whether splitting messages into messages[:k]
// (to summarize) and messages[k:] (to keep verbatim) preserves exchange and
// tool-call/result integrity.
//
// A ToolCallBlock must never be separated from its matching ToolResultBlock,
// and the kept suffix must not start on an orphaned mid-conversation system
// notice.
func isCleanSummaryBoundary(messages []llm.Message, k int) bool {
	if k <= 0 || k >= len(messages) {
		return false
	}
	if messages[k].Role == llm.RoleSystem {
		return false
	}
	if messageHasToolResult(messages[k]) {
		return false
	}
	if messageHasToolCall(messages[k-1]) {
		return false
	}
	return true
}

func messageHasToolResult(msg llm.Message) bool {
	for _, b := range msg.Content {
		if _, ok := b.(llm.ToolResultBlock); ok {
			return true
		}
	}
	return false
}

func messageHasToolCall(msg llm.Message) bool {
	for _, b := range msg.Content {
		if _, ok := b.(llm.ToolCallBlock); ok {
			return true
		}
	}
	return false
}

// findSummarySplit chooses a clean exchange boundary splitIdx (1 <= splitIdx <
// len(messages)) dividing messages into an older prefix messages[:splitIdx] to
// summarize and a recent suffix messages[splitIdx:] to retain verbatim.
//
// It aims well below budget.Threshold() — targeting budget.Target() — so
// summarization triggers rarely and the local KV cache can warm again. When
// force is false and static overhead alone already exceeds budget.Threshold(),
// it returns (0, false) so no doomed summary call is spent.
func findSummarySplit(
	messages []llm.Message,
	systemPrompt string,
	schemas []llm.ToolSchema,
	budget Budget,
	cal *Calibrator,
	target CompactionTarget,
	summaryAllowance int,
	force bool,
) (int, bool) {
	if len(messages) < 2 {
		return 0, false
	}
	scale := cal.Ratio()
	staticTokens := cal.Calibrated(prompt.EstimateTokens(systemPrompt) + CountToolTokens(schemas))
	if !force && staticTokens >= budget.Threshold() {
		return 0, false
	}

	var boundaries []int
	for k := 1; k < len(messages); k++ {
		if isCleanSummaryBoundary(messages, k) {
			boundaries = append(boundaries, k)
		}
	}
	if len(boundaries) == 0 {
		return 0, false
	}

	// Precompute calibrated per-message tokens and suffix totals in O(N).
	msgTokens := make([]int, len(messages))
	for i, m := range messages {
		msgTokens[i] = int(float64(countMessageBlocks(m, target)) * scale)
	}
	suffixTokens := make([]int, len(messages)+1)
	for i := len(messages) - 1; i >= 0; i-- {
		suffixTokens[i] = suffixTokens[i+1] + msgTokens[i]
	}
	totalMsgTokens := suffixTokens[0]

	if summaryAllowance <= 0 {
		summaryAllowance = DefaultSummaryMaxTokens
	}
	if avail := budget.Target() - staticTokens; avail > 0 && summaryAllowance > avail/2 {
		summaryAllowance = max(128, avail/2)
	}

	tailBoundary := len(messages) - ProtectedTail
	pickForLimit := func(limit int) (int, bool) {
		// Prefer keeping all of ProtectedTail while summarizing the largest
		// older prefix so the projected request lands well under threshold.
		for i := len(boundaries) - 1; i >= 0; i-- {
			k := boundaries[i]
			if k > tailBoundary {
				continue
			}
			prefixTokens := totalMsgTokens - suffixTokens[k]
			if prefixTokens <= summaryAllowance && !force {
				continue
			}
			if staticTokens+summaryAllowance+suffixTokens[k] <= limit {
				return k, true
			}
		}
		// If ProtectedTail itself is too large, shrink the suffix cleanly from
		// the oldest end of the tail until the request fits.
		for _, k := range boundaries {
			if k <= tailBoundary {
				continue
			}
			prefixTokens := totalMsgTokens - suffixTokens[k]
			if prefixTokens <= summaryAllowance && !force {
				continue
			}
			if staticTokens+summaryAllowance+suffixTokens[k] <= limit {
				return k, true
			}
		}
		return 0, false
	}

	if k, ok := pickForLimit(budget.Target()); ok {
		return k, true
	}
	if k, ok := pickForLimit(budget.Threshold()); ok {
		return k, true
	}
	if force {
		// Emergency fallback (e.g., server rejected with HTTP 400 despite
		// heuristic estimates): summarize the largest clean prefix outside
		// ProtectedTail if one exists, otherwise the largest clean prefix.
		for i := len(boundaries) - 1; i >= 0; i-- {
			if boundaries[i] <= tailBoundary {
				return boundaries[i], true
			}
		}
		return boundaries[len(boundaries)-1], true
	}
	return 0, false
}

// effectiveSummaryMaxTokens returns the bounded output token cap for a rolling
// summarization call.
func (l *Loop) effectiveSummaryMaxTokens(budget Budget, staticTokens int) int {
	capTokens := l.cfg.SummaryMaxTokens
	if capTokens <= 0 {
		capTokens = DefaultSummaryMaxTokens
	}
	if capTokens > MaxSummaryMaxTokens {
		capTokens = MaxSummaryMaxTokens
	}
	if avail := budget.Target() - staticTokens; avail > 0 && capTokens > avail/2 {
		capTokens = max(128, avail/2)
	}
	return capTokens
}

func (l *Loop) summaryProviderAndModel() (llm.Provider, string) {
	p := l.cfg.SummaryProvider
	if p == nil {
		p = l.cfg.Provider
	}
	m := strings.TrimSpace(l.cfg.SummaryModel)
	if m == "" {
		m = l.cfg.Model
	}
	return p, m
}

// buildSummaryPrompt renders the older prefix into a bounded prompt that fits
// inside the summary model's context window.
func buildSummaryPrompt(prefix []llm.Message, summaryWindow, maxOutputTokens int) string {
	if summaryWindow <= 0 {
		summaryWindow = 16384
	}
	maxInputTokens := summaryWindow - maxOutputTokens - 1024
	if maxInputTokens < 1024 {
		maxInputTokens = 1024
	}
	maxInputChars := maxInputTokens * 3

	var b strings.Builder
	for i, msg := range prefix {
		fmt.Fprintf(&b, "[%d] %s:\n", i+1, msg.Role)
		for _, block := range msg.Content {
			switch blk := block.(type) {
			case llm.TextBlock:
				text := strings.TrimSpace(blk.Text)
				if text != "" {
					b.WriteString(compactSnippet(text, 1200))
					b.WriteByte('\n')
				}
			case llm.ToolCallBlock:
				fmt.Fprintf(&b, "ToolCall %s(%s)\n", blk.Name, compactSnippet(string(blk.Arguments), 400))
			case llm.ToolResultBlock:
				var trText strings.Builder
				images := 0
				for _, inner := range blk.Content {
					switch ib := inner.(type) {
					case llm.TextBlock:
						trText.WriteString(ib.Text)
					case llm.ImageBlock:
						images++
					}
				}
				body := compactSnippet(strings.TrimSpace(trText.String()), 800)
				if images > 0 {
					body = withImageNotice(body, images)
				}
				status := "ok"
				if blk.IsError {
					status = "error"
				}
				fmt.Fprintf(&b, "ToolResult[%s %s]: %s\n", blk.ToolCallID, status, body)
			case llm.ImageBlock:
				b.WriteString("[image]\n")
			}
		}
		b.WriteByte('\n')
	}

	transcript := strings.TrimSpace(b.String())
	if len(transcript) > maxInputChars {
		transcript, _ = tools.TruncateHeadTail(transcript, maxInputChars, func(omittedLines, _ int) string {
			return fmt.Sprintf("[%d line(s) of earlier transcript omitted to fit summary window]", omittedLines)
		})
	}
	return "Summarize the following earlier conversation exchanges into a compact checkpoint:\n\n" + transcript
}

func compactSnippet(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	out, _ := tools.TruncateHeadTail(s, maxChars, func(omittedLines, _ int) string {
		return fmt.Sprintf("[%d line(s) omitted]", omittedLines)
	})
	return out
}

// deterministicSummary builds a strictly bounded, non-LLM fallback summary when
// the summary model call fails, times out, or produces empty output.
func deterministicSummary(prefix []llm.Message, maxChars int) string {
	if maxChars < 256 {
		maxChars = 256
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Condensed %d earlier message(s) via deterministic fallback:\n", len(prefix))

	var toolNames []string
	seenTools := make(map[string]struct{})
	firstUser := ""
	lastAssistant := ""
	for _, msg := range prefix {
		for _, block := range msg.Content {
			switch blk := block.(type) {
			case llm.TextBlock:
				t := strings.TrimSpace(blk.Text)
				if t == "" {
					continue
				}
				if msg.Role == llm.RoleUser && firstUser == "" {
					firstUser = t
				}
				if msg.Role == llm.RoleAssistant {
					lastAssistant = t
				}
			case llm.ToolCallBlock:
				if _, ok := seenTools[blk.Name]; !ok {
					seenTools[blk.Name] = struct{}{}
					toolNames = append(toolNames, blk.Name)
				}
			}
		}
	}
	if firstUser != "" {
		fmt.Fprintf(&b, "- Initial request: %s\n", compactSnippet(firstUser, maxChars/3))
	}
	if len(toolNames) > 0 {
		fmt.Fprintf(&b, "- Tools used: %s\n", strings.Join(toolNames, ", "))
	}
	if lastAssistant != "" {
		fmt.Fprintf(&b, "- Last summarized assistant note: %s\n", compactSnippet(lastAssistant, maxChars/3))
	}

	out := strings.TrimSpace(b.String())
	if len(out) > maxChars {
		out, _ = tools.TruncateHeadTail(out, maxChars, func(omittedLines, _ int) string {
			return fmt.Sprintf("[%d line(s) omitted]", omittedLines)
		})
	}
	return out
}

// formatAndCapSummary wraps body with summaryHeader and enforces a strict token
// cap so an oversized summary cannot defeat the checkpoint budget.
func formatAndCapSummary(body string, maxTokens int, cal *Calibrator) string {
	body = strings.TrimSpace(body)
	if !strings.HasPrefix(body, summaryHeader) {
		body = summaryHeader + "\n" + body
	}
	if maxTokens <= 0 {
		maxTokens = DefaultSummaryMaxTokens
	}
	if cal.Calibrated(prompt.EstimateTokens(body)) <= maxTokens {
		return body
	}
	ratio := cal.Ratio()
	if ratio <= 0 {
		ratio = 1
	}
	maxChars := int(float64(maxTokens)/ratio) * 3
	if maxChars < 256 {
		maxChars = 256
	}
	trimmed, _ := tools.TruncateHeadTail(body, maxChars, func(omittedLines, _ int) string {
		return fmt.Sprintf("[%d line(s) omitted to fit summary token cap]", omittedLines)
	})
	if !strings.HasPrefix(trimmed, summaryHeader) {
		trimmed = summaryHeader + "\n" + trimmed
	}
	return trimmed
}

// callSummaryModel invokes the configured summary provider with a strict
// timeout and MaxTokens cap.
func (l *Loop) callSummaryModel(
	ctx context.Context,
	provider llm.Provider,
	model string,
	promptText string,
	maxTokens int,
) (summaryText string, usage llm.Usage, retErr error) {
	timeout := l.cfg.SummaryTimeout
	if timeout <= 0 {
		timeout = DefaultSummaryTimeout
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req := llm.Request{
		Model:  model,
		System: summarySystemPrompt,
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: promptText}},
		}},
		MaxTokens: maxTokens,
	}

	stream, err := provider.Stream(sctx, req)
	if err != nil {
		return "", llm.Usage{}, err
	}
	defer func() {
		if closeErr := stream.Close(); closeErr != nil {
			retErr = errors.Join(retErr, closeErr)
		}
	}()

	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", partialResponse(stream).Usage, err
		}
	}

	resp, err := stream.Response()
	if err != nil {
		if hasUsage(resp.Usage) {
			return "", resp.Usage, err
		}
		return "", partialResponse(stream).Usage, err
	}
	return strings.TrimSpace(resp.Message.Text()), resp.Usage, nil
}

// summarizeHistory condenses an older clean-boundary prefix of the session log
// into a durable session.HistorySummary checkpoint.
//
// It returns (true, derivedMessages, nil) when a checkpoint was appended,
// (false, nil, nil) when history cannot be split or static overhead alone
// exceeds budget, or an error on parent context cancellation or log append
// failure.
func (l *Loop) summarizeHistory(
	ctx context.Context,
	schemas []llm.ToolSchema,
	budget Budget,
	force bool,
) (bool, []llm.Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}

	messages, seqs, err := l.log.DeriveMessagesWithSeqs()
	if err != nil {
		return false, nil, err
	}
	if len(messages) != len(seqs) || len(messages) < 2 {
		return false, nil, nil
	}

	target := CompactionTarget{Provider: l.cfg.Provider, Model: l.cfg.Model}
	staticTokens := l.calib.Calibrated(prompt.EstimateTokens(l.cfg.SystemPrompt) + CountToolTokens(schemas))
	maxSummaryTokens := l.effectiveSummaryMaxTokens(budget, staticTokens)

	splitIdx, ok := findSummarySplit(messages, l.cfg.SystemPrompt, schemas, budget, &l.calib, target, maxSummaryTokens, force)
	if !ok {
		return false, nil, nil
	}

	coveredSeq := seqs[splitIdx-1]
	if coveredSeq <= 0 {
		return false, nil, nil
	}

	beforeTokens := l.calib.Calibrated(CountRequestTokensFor(l.cfg.SystemPrompt, schemas, messages, target))
	prefix := messages[:splitIdx]
	suffix := messages[splitIdx:]

	// Cap the summary tightly enough to fit alongside the kept suffix under
	// budget.Target() whenever there is room.
	suffixTokens := 0
	scale := l.calib.Ratio()
	for _, m := range suffix {
		suffixTokens += int(float64(countMessageBlocks(m, target)) * scale)
	}
	effectiveCap := maxSummaryTokens
	if targetRoom := budget.Target() - staticTokens - suffixTokens - 16; targetRoom >= 128 && targetRoom < effectiveCap {
		effectiveCap = targetRoom
	}

	provider, model := l.summaryProviderAndModel()
	summaryWindow := budget.ContextWindow
	if capInfo, ok := provider.Capability(model); ok && capInfo.ContextWindow > 0 {
		summaryWindow = capInfo.ContextWindow
	}
	promptText := buildSummaryPrompt(prefix, summaryWindow, effectiveCap)

	body, usage, callErr := l.callSummaryModel(ctx, provider, model, promptText, effectiveCap)
	// If the caller's own turn context was cancelled (not our summary timeout),
	// stop immediately rather than appending a fallback checkpoint.
	if ctx.Err() != nil {
		return false, nil, ctx.Err()
	}
	if hasUsage(usage) {
		l.pendingSummaryUsage = append(l.pendingSummaryUsage, usage)
	}

	fallback := false
	if callErr != nil || strings.TrimSpace(body) == "" {
		fallback = true
		maxFallbackChars := effectiveCap * 3
		body = deterministicSummary(prefix, maxFallbackChars)
	}

	summaryText := formatAndCapSummary(body, effectiveCap, &l.calib)
	summaryMsg := llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: summaryText}},
	}
	afterMsgs := make([]llm.Message, 0, 1+len(suffix))
	afterMsgs = append(afterMsgs, summaryMsg)
	afterMsgs = append(afterMsgs, suffix...)
	afterTokens := l.calib.Calibrated(CountRequestTokensFor(l.cfg.SystemPrompt, schemas, afterMsgs, target))

	if _, err := l.log.Append(session.HistorySummary, session.HistorySummaryData{
		CoveredSeq:      coveredSeq,
		Summary:         summaryText,
		Prompt:          promptText,
		Usage:           usage,
		Provider:        provider.Name(),
		Model:           model,
		Fallback:        fallback,
		CoveredMessages: splitIdx,
		BeforeTokens:    beforeTokens,
		AfterTokens:     afterTokens,
	}); err != nil {
		return false, nil, err
	}

	if len(l.pendingShown) > 0 {
		l.dropShownThrough(coveredSeq)
	}

	derived, err := l.log.DeriveMessagesView()
	if err != nil {
		return false, nil, err
	}
	return true, derived, nil
}

// dropShownThrough removes deferred OnShown callbacks for tool results that
// were condensed into a HistorySummary before reaching the model verbatim.
func (l *Loop) dropShownThrough(coveredSeq int) {
	kept := l.pendingShown[:0]
	for _, p := range l.pendingShown {
		if p.seq <= coveredSeq {
			continue
		}
		kept = append(kept, p)
	}
	l.pendingShown = kept
}

// emergencyCompact runs one forced summarization/truncation pass after the
// provider rejected a request with an HTTP 400 context-length error.
func (l *Loop) emergencyCompact(ctx context.Context, messages []llm.Message) (bool, []llm.Message, error) {
	schemas := l.wireSchemas()
	if ServerSideClearing(l.cfg.Provider, schemas) {
		return false, messages, nil
	}
	if ServerSideEditing(l.cfg.Provider) && !AtTurnBoundary(messages) {
		return false, messages, nil
	}
	return l.summarizeHistory(ctx, schemas, l.Budget(), true)
}

// isContextLengthError reports whether err is an HTTP 400 (or 413) provider
// rejection caused by the request exceeding the model's context window.
func isContextLengthError(err error) bool {
	if err == nil {
		return false
	}
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.Status != http.StatusBadRequest && te.Status != http.StatusRequestEntityTooLarge {
		return false
	}
	haystack := strings.ToLower(te.Body + " " + te.Error())
	for _, marker := range []string{
		"context length",
		"context_length",
		"context window",
		"context size",
		"maximum context",
		"max context",
		"prompt is too long",
		"prompt too long",
		"input is too long",
		"too many tokens",
		"token limit",
		"exceeds the context",
		"exceeds the maximum number of tokens",
		"n_ctx",
	} {
		if strings.Contains(haystack, marker) {
			return true
		}
	}
	return false
}
