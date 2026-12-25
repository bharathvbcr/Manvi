package ui

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// Project turns one session-log event into the UI events that should be shown
// for it, or nothing when the record has no visible counterpart.
//
// The direction matters. The UI renders a projection of the log rather than a
// parallel stream emitted alongside it, so there is no code path by which the
// terminal could show a turn that differs from the one the model saw. A second
// stream would drift the first time an event was emitted on one and not the
// other, and the drift would be invisible: both would look plausible.
//
// Events with no visible form — step starts, the system prompt, the
// assembled assistant message that the streamed chunks already displayed —
// return nothing rather than a placeholder. The harness's own records (step
// usage, verify reports, diagnostics) do project, as kinds only the NDJSON face
// shows; see Kind.WireOnly.
func Project(e session.Event) []Event {
	base := Event{At: e.At}

	switch e.Type {
	case session.TurnStart:
		return nil

	case session.TurnEnd:
		base.Kind = KindTurnEnd
		return []Event{base}

	case session.UserMessage:
		var data session.MessageData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// Who wrote it decides how it is shown. A harness inject occupies the
		// user role because that is the only model-visible slot a natural stop
		// leaves, and rendering it as the operator's turn would put words in
		// their mouth in the one record this system reasons from.
		if data.Origin == session.OriginHarness {
			base.Kind = KindHarnessMessage
		} else {
			base.Kind = KindTurnStart
		}
		base.Text = data.Message.Text()
		for _, block := range data.Message.Content {
			if img, ok := block.(llm.ImageBlock); ok {
				base.Images = append(base.Images, ImageAttachmentFromBlock(img, "", ""))
			}
		}
		return []Event{base}

	case session.AssistantChunk:
		var chunk llm.Chunk
		if err := json.Unmarshal(e.Data, &chunk); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		switch chunk.Kind {
		case llm.ChunkText:
			if chunk.Text == "" {
				return nil
			}
			base.Kind = KindText
			base.Text = chunk.Text
			return []Event{base}
		case llm.ChunkReasoning:
			if chunk.Text == "" && chunk.ReasoningState == "" {
				return nil
			}
			base.Kind = KindReasoning
			base.Text = chunk.Text
			base.ReasoningState = chunk.ReasoningState
			return []Event{base}
		case llm.ChunkToolCallStart:
			// Deliberately not projected. session.ToolCall is logged for the
			// same call moments later and carries its arguments, so emitting
			// here as well rendered every tool call twice — once bare from the
			// stream, once again with its arguments. The duplicate was pure
			// noise in a transcript and, in a long agent turn, doubled the
			// line count a reader has to scan to find what actually happened.
			return nil
		}
		return nil

	case session.AssistantMessage:
		// The chunks already rendered model replies (a log read back from the
		// store has none, and its reader draws this message), and harness-origin
		// assistant placeholders exist only to preserve alternating roles in
		// the durable history (session.MalformedToolCall and the follow-up
		// OriginHarness UserMessage already report the malformed call).
		if len(e.Data) > 0 {
			var data session.MessageData
			if err := json.Unmarshal(e.Data, &data); err != nil {
				return []Event{decodeFailure(e, err)}
			}
			if data.Origin == session.OriginHarness {
				return nil
			}
		}
		return nil

	case session.ToolCall:
		var data session.ToolCallData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		base.Kind = KindToolStart
		base.CallID = string(data.ID)
		base.Tool = data.Name
		base.Arguments = data.Arguments
		return []Event{base}

	case session.ToolResult:
		var data session.ToolResultData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		base.Kind = KindToolResult
		base.CallID = string(data.ToolCallID)
		if len(data.Content) > 0 {
			var textParts strings.Builder
			for _, block := range data.Content {
				switch b := block.(type) {
				case llm.TextBlock:
					textParts.WriteString(b.Text)
				case llm.ImageBlock:
					base.Images = append(base.Images, ImageAttachmentFromBlock(b, "", ""))
				}
			}
			base.Text = textParts.String()
		} else {
			base.Text = data.Text
		}
		base.IsError = data.IsError
		return []Event{base}

	case session.PolicyDenied:
		var data session.DenialData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		base.Kind = KindPolicy
		base.CallID = string(data.ToolCallID)
		base.Text = data.Reason
		if extracted := PolicyDenialReason(data.Reason); extracted != "" {
			base.Text = extracted
		}
		base.Rule = data.Rule
		base.Severity = data.Severity
		base.Tool = data.Tool
		return []Event{base}

	case session.PolicyQualified:
		var data session.QualificationData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// Rendered as the qualified pass it was, never as a block. The
		// demotion travels with it so a resumed session can still say what let
		// the call through — replaying it as a bare rule would show an allowed
		// write as a refused one.
		base.Kind = KindPolicy
		base.CallID = string(data.ToolCallID)
		base.Text = data.Reason
		if data.Demoted != "" {
			if _, extracted, ok := StripAdvisorySuffix(data.Reason); ok {
				base.Text = extracted
			}
		} else if data.Rule == "" && data.Widened == "" && IsOnlyHardRulesDisabled(data.Degraded) {
			// Legacy logs copied raw tool stdout (e.g., read_file contents) into
			// PolicyQualified.Reason for yolo calls where hard rules were off.
			base.Text = ""
		}
		base.Rule = data.Rule
		base.Severity = data.Severity
		base.Tool = data.Tool
		base.Demoted = data.Demoted
		base.Degraded = data.Degraded
		base.QualificationKind = data.QualificationKind
		if base.QualificationKind == "" {
			base.QualificationKind = session.ClassifyQualification(data.Severity, data.Demoted, data.Widened, "", false, data.Degraded)
		}
		return []Event{base}

	case session.GrantApplied:
		var data session.GrantData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// Rendered as a policy decision carrying its grant, never as a bare
		// success. A face that showed the cleared operation without the grant
		// that cleared it would report an override as a clean pass.
		base.Kind = KindPolicy
		base.Text = "allowed by override: " + data.Target
		base.Rule = data.Rule
		base.GrantID = data.GrantID
		base.GrantedBy = data.GrantedBy
		base.QualificationKind = QualificationGrant
		return []Event{base}

	case session.NullResponseRetried:
		var data session.NullResponseData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// Degraded, and deliberately so: unlike a provider that cannot replay
		// its own reasoning, this is not a standing property of the wire. It is
		// the server producing nothing, and a turn that met it repeatedly cost
		// time and tokens for responses that carried no work.
		base.Kind = KindNotice
		base.Text = fmt.Sprintf(
			"the model returned nothing on step %d — no text, no tool call, no output tokens; "+
				"asked again (%d of %d)", data.Step, data.Attempt, data.Of)
		base.Degraded = []string{"empty response from the provider"}
		return []Event{base}

	case session.StreamRetried:
		var data session.StreamRetryData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// Degraded and visible live: partial AssistantChunk text from the failed
		// attempt was already streamed to the terminal, so the notice tells the
		// operator that partial output was discarded before the replacement
		// attempt begins.
		base.Kind = KindNotice
		if data.Reason != "" {
			base.Text = fmt.Sprintf(
				"stream interrupted on step %d (%s) — discarded partial output; retrying (%d of %d)",
				data.Step, data.Reason, data.Attempt, data.Of)
		} else {
			base.Text = fmt.Sprintf(
				"stream interrupted on step %d — discarded partial output; retrying (%d of %d)",
				data.Step, data.Attempt, data.Of)
		}
		base.Degraded = []string{"mid-stream failure from the provider"}
		base.DiscardsPartial = true
		return []Event{base}

	case session.ProvenanceDropped:
		var data session.DropData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		if len(data.Drops) == 0 {
			return nil
		}
		// The two reasons state is dropped are reported differently, because
		// only one of them is something an operator can act on.
		//
		// A crossing — history from one model prepared for another — is a
		// genuine fidelity loss, is avoidable by not crossing, and is reported
		// as a degraded check.
		//
		// A drop whose source and target are the same model is not a handoff.
		// It is an adapter with no documented way to replay its own reasoning,
		// which for a stateless one is permanent: it happens on every step of
		// every turn. Calling that degraded made the degraded signal fire on
		// 100% of steps against a reasoning model, and a signal that is always
		// on is a signal nobody reads. It is still reported, because it is
		// still true that the next call does not carry that reasoning — as a
		// notice, which is what a standing property of the run is.
		crossed := false
		for _, d := range data.Drops {
			if !d.SameTarget() {
				crossed = true
			}
		}
		base.Kind = KindNotice
		if crossed {
			base.Text = fmt.Sprintf("%d message(s) lost provider-private state in handoff", len(data.Drops))
			for _, d := range data.Drops {
				base.Degraded = append(base.Degraded, describeDrop(d))
			}
			return []Event{base}
		}
		model := data.Drops[0].ToProvider + "/" + data.Drops[0].ToModel
		base.Text = fmt.Sprintf(
			"%d message(s) replayed without their reasoning: %s has no way to carry its own back",
			len(data.Drops), model)
		return []Event{base}

	case session.StepEnd:
		// An old log's step/end has no payload at all. That is a step whose
		// usage was never recorded, which has nothing to report; a payload that
		// is present and unreadable is a hole and is reported as one.
		if len(e.Data) == 0 {
			return nil
		}
		var data session.StepEndData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		base.Kind = KindStepUsage
		base.InputTokens = data.Usage.InputTokens
		base.OutputTokens = data.Usage.OutputTokens
		base.ReasoningTokens = data.Usage.ReasoningTokens
		base.CacheReadTokens = data.Usage.CacheReadTokens
		base.CacheWriteTokens = data.Usage.CacheWriteTokens
		base.PromptEvalMS = finitePositive(data.Usage.PromptEvalMS)
		base.PromptTokensPerSecond = finitePositive(data.Usage.PromptTokensPerSecond)
		base.OutputTokensPerSecond = finitePositive(data.Usage.OutputTokensPerSecond)
		base.CostNanoUSD = data.CostNanoUSD
		if data.SettledCostNanoUSD > 0 {
			base.SettledCostNanoUSD = data.SettledCostNanoUSD
		} else if data.Usage.SettledCostNanoUSD > 0 {
			base.SettledCostNanoUSD = data.Usage.SettledCostNanoUSD
		}
		if data.PricingSource != "" {
			base.PricingSource = data.PricingSource
		} else if data.Usage.PricingSource != "" {
			base.PricingSource = data.Usage.PricingSource
		}
		if data.WebSearchRequests > 0 {
			base.WebSearchRequests = data.WebSearchRequests
		} else if data.Usage.WebSearchRequests > 0 {
			base.WebSearchRequests = data.Usage.WebSearchRequests
		}
		if data.TaskID != "" {
			base.TaskID = data.TaskID
		} else if data.Usage.TaskID != "" {
			base.TaskID = data.Usage.TaskID
		}
		// The same convention turn.usage uses, so a consumer that knows how to
		// read one reads the other: a step no table covered is counted, never
		// folded into a zero charge.
		//
		// Not for a step that had no response: nothing was there to price, so
		// counting it would overstate Outcome.UnpricedSteps. It says so itself.
		if data.NoResponse {
			base.NoResponse = true
		} else if !data.Priced {
			base.UnpricedSteps = 1
		}
		return []Event{base}

	case session.VerifyReport:
		var data session.VerifyReportData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// Every verdict, the passing ones included: a caller that sees only the
		// failures cannot tell a clean run from one whose check never ran.
		base.Kind = KindVerifyReport
		base.Verdict = data.Verdict
		base.Source = data.Source
		base.Paths = data.Paths
		base.Findings = data.Findings
		base.Degraded = data.Degraded
		base.TestSelection = data.TestSelection
		base.SelectedTests = data.SelectedTests
		base.Bounce = data.Bounce
		return []Event{base}

	case session.PromptAssembled:
		var data session.PromptAssembledData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.ToolActivated:
		var data session.ToolActivationData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.ToolDeactivated:
		var data session.ToolDeactivationData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.ToolResultCompacted:
		var data session.CompactionData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		// The shortened text is the model's copy of a result tool.result
		// already carried whole; the sizes are what the diagnostic is for.
		data.Text = ""
		return append(diagnostic(e, base, data), Event{
			Kind:  KindStatus,
			At:    e.At,
			Phase: "compacting",
			Text:  "compacting context",
		})

	case session.ContextOverflow:
		var data session.OverflowData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return append(diagnostic(e, base, data), Event{
			Kind:  KindStatus,
			At:    e.At,
			Phase: "compacting",
			Text:  "compacting context",
		})

	case session.StepStart:
		var data session.StepStartData
		if len(e.Data) > 0 {
			if err := json.Unmarshal(e.Data, &data); err != nil {
				return []Event{decodeFailure(e, err)}
			}
		}
		if !data.Summarizing {
			return nil
		}
		// Before the request, which streams nothing to show while it runs.
		return []Event{{
			Kind:  KindStatus,
			At:    e.At,
			Phase: "compacting",
			Text:  "summarizing the conversation to free context",
		}}

	case session.HistoryEvicted:
		var data session.EvictionData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		if data.Summary && data.Auto {
			// Said in the transcript, not only as a passing status: from here on
			// the model works from the summary. /compact prints its own account.
			base.Kind = KindNotice
			base.Text = fmt.Sprintf("context was nearly full, so the conversation was summarized automatically: "+
				"%d message(s), about %d tokens, are now about %d",
				data.OmittedMessages, data.BeforeTokens, data.AfterTokens)
			return append(diagnostic(e, base, data), base)
		}
		return append(diagnostic(e, base, data), Event{
			Kind:  KindStatus,
			At:    e.At,
			Phase: "compacting",
			Text:  "compacting context",
		})

	case session.ContextWindowDiscovered:
		var data session.ContextWindowData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.MalformedToolCall:
		var data session.MalformedCallData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.MalformedRecovery:
		var data session.MalformedRecoveryData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.DecodingCompensated:
		var data session.DecodingData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.ClaimVerifyReport:
		var data json.RawMessage
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		return diagnostic(e, base, data)

	case session.LeaseChanged:
		var data session.LeaseChangedData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return []Event{decodeFailure(e, err)}
		}
		base.Kind = KindLease
		switch data.Action {
		case "acquired":
			base.TaskID = data.TaskID
			if data.Owner != "" {
				base.Text = fmt.Sprintf("acquired lease on %s (%s)", data.TaskID, data.Owner)
			} else {
				base.Text = fmt.Sprintf("acquired lease on %s", data.TaskID)
			}
		case "released":
			base.TaskID = ""
			if data.Owner != "" {
				base.Text = fmt.Sprintf("released lease on %s (%s)", data.TaskID, data.Owner)
			} else {
				base.Text = fmt.Sprintf("released lease on %s", data.TaskID)
			}
		default:
			return nil
		}
		return []Event{base}
	}
	return nil
}

// maxDiagnosticData is the largest diagnostic payload the wire carries.
const maxDiagnosticData = 16 << 10

// diagnostic projects a harness record as a diagnostic event carrying its
// decoded payload. The payload is re-encoded from the typed value the caller
// just decoded, so what reaches the wire is exactly the shape the log defines.
func diagnostic(e session.Event, base Event, payload any) []Event {
	raw, err := json.Marshal(payload)
	if err != nil {
		return []Event{decodeFailure(e, err)}
	}
	base.Kind = KindDiagnostic
	base.Type = string(e.Type)
	// A bound on the wire that holds whatever the producer did. Some of these
	// payloads quote strings that came from a model's server, and the stream
	// repeats them into every consumer's pipe — and a parent's repeats a
	// child's. Over the cap the payload is replaced by its size and the event
	// says so, rather than being cut mid-JSON or passed whole.
	if len(raw) > maxDiagnosticData {
		base.Text = fmt.Sprintf("diagnostic payload of %d bytes withheld: over the %d-byte cap",
			len(raw), maxDiagnosticData)
		raw = json.RawMessage(fmt.Sprintf(`{"truncated_bytes":%d}`, len(raw)))
	}
	base.Data = raw
	return []Event{base}
}

func describeDrop(d llm.Drop) string {
	if len(d.Blocks) == 0 {
		return "replay state"
	}
	out := d.Blocks[0]
	for _, b := range d.Blocks[1:] {
		out += "+" + b
	}
	return out
}

// decodeFailure reports a log record that could not be read.
//
// Surfaced rather than skipped: a malformed record is a hole in the evidence
// trail, and a UI that silently drops it shows a transcript that looks complete.
func decodeFailure(e session.Event, err error) Event {
	return Event{
		Kind: KindError, At: e.At,
		Text: fmt.Sprintf("session record %d (%s) could not be decoded: %v", e.Seq, e.Type, err),
	}
}

// ProjectSink adapts a Sink to a session-log observer.
//
// This is the whole bridge between the agent loop and any live face: the loop
// writes to the log because it must, and the face reads what the log recorded.
func ProjectSink(sink Sink) func(session.Event) {
	return func(e session.Event) {
		for _, out := range Project(e) {
			sink.Emit(out)
		}
	}
}

func finitePositive(v float64) float64 {
	if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
		return v
	}
	return 0
}

// PolicyDenialReason extracts the human-readable reason from a structured
// policy refusal JSON payload (as emitted by tools.RefuseJSON or legacy
// session logs). Returns "" when text is not a policy refusal JSON object.
func PolicyDenialReason(text string) string {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return ""
	}
	var payload struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Error   string `json:"error"`
		Rule    string `json:"rule"`
		Action  string `json:"action"`
		Allowed *bool  `json:"allowed"`
		Granted *bool  `json:"granted"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	isRefusal := payload.Action != "" || payload.Rule != "" ||
		payload.Allowed != nil || payload.Granted != nil ||
		(payload.Error != "" && payload.Message != "")
	if !isRefusal {
		return ""
	}
	for _, s := range []string{payload.Reason, payload.Message, payload.Error} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

const (
	advisoryBlockedMarker = " would have blocked this: "
	advisoryAllowedMarker = " — allowed by "
)

// IsHardRule reports whether severity names a hard rule.
func IsHardRule(severity string) bool {
	return session.IsHardRule(severity)
}

// IsOnlyHardRulesDisabled reports whether degraded consists solely of the
// standing yolo-posture hard-rules-disabled marker.
func IsOnlyHardRulesDisabled(degraded []string) bool {
	return session.IsOnlyHardRulesDisabled(degraded)
}

// StripAdvisorySuffix removes trailing `[<rule> would have blocked this:
// <reason> — allowed by <demoted>]` notes appended to model-facing tool output
// by policy annotation. It returns the remaining output body, the extracted
// policy reason(s), and whether any advisory suffix was stripped.
func StripAdvisorySuffix(text string) (body, reason string, stripped bool) {
	cur := strings.TrimRight(text, "\n")
	var reasons []string
	for strings.HasSuffix(cur, "]") {
		openIdx := strings.LastIndex(cur, "\n[")
		bracketStart := openIdx + 1
		if openIdx < 0 {
			if !strings.HasPrefix(cur, "[") {
				break
			}
			bracketStart = 0
		}
		inner := cur[bracketStart+1 : len(cur)-1]
		blk := strings.Index(inner, advisoryBlockedMarker)
		if blk <= 0 {
			break
		}
		rest := inner[blk+len(advisoryBlockedMarker):]
		allow := strings.LastIndex(rest, advisoryAllowedMarker)
		if allow < 0 {
			break
		}
		if r := strings.TrimSpace(rest[:allow]); r != "" {
			reasons = append(reasons, r)
		}
		stripped = true
		if openIdx < 0 {
			cur = ""
			break
		}
		cur = strings.TrimRight(cur[:openIdx], "\n")
	}
	if !stripped {
		return text, "", false
	}
	for i, j := 0, len(reasons)-1; i < j; i, j = i+1, j-1 {
		reasons[i], reasons[j] = reasons[j], reasons[i]
	}
	return cur, strings.Join(reasons, "; "), true
}
