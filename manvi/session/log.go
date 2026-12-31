// Package session is the append-only event log and the projection derived from
// it. It is the source of truth for what the model saw.
//
// One invariant carries the whole design:
//
//	MODEL-VISIBLE MEANS LOGGED.
//	Anything that reaches a model request must be reconstructable from the log.
//
// It is asserted at runtime, not documented as a convention, because the
// failure it prevents is invisible. A prompt section injected straight into a
// request without a corresponding event produces a perfectly good response and
// an evidence trail that quietly does not describe what happened. That is the
// difference between a harness you can audit and one you can only watch — and
// it is what lets a task's evidence chain be a projection of this log rather
// than a second thing to maintain.
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Type is a session event's kind.
type Type string

// Origin names who authored a model-visible message.
type Origin string

const (
	// OriginOperator is the default and the zero value: a message the person
	// or the model at the keyboard produced. Left empty on the wire so logs
	// written before the harness could speak decode unchanged.
	OriginOperator Origin = ""
	// OriginHarness marks a message this harness wrote and put in front of the
	// model itself — a verifier's verdict at the terminal checkpoint, not
	// something anyone typed.
	OriginHarness Origin = "harness"
)

const (
	TurnStart Type = "turn/start"
	TurnEnd   Type = "turn/end"
	StepStart Type = "step/start"
	StepEnd   Type = "step/end"

	UserMessage      Type = "user/message"
	SystemPrompt     Type = "system/prompt"
	AssistantChunk   Type = "assistant/chunk"
	AssistantMessage Type = "assistant/message"

	ToolCall   Type = "tool/call"
	ToolResult Type = "tool/result"

	// PolicyDenied and GrantApplied make the gate's decisions part of the same
	// durable record as the conversation, so an evidence report reads one log.
	PolicyDenied Type = "policy/denied"
	// PolicyQualified records a call the gate allowed but did not wave through
	// cleanly — a posture or mode demoted the rule that would have blocked it,
	// an executor widened its own scope, or a check could not run.
	//
	// It exists because the alternative was recording those as PolicyDenied.
	// devcouncil.annotate carries the would-have-blocked rule onto successful
	// results so the log can say why an allow was reached, and a reader keying
	// on the rule alone turned every such allow into a refusal: in yolo posture
	// nothing is refused by construction, yet each qualified write produced a
	// denial event for a write that plainly landed. A trail that cannot tell a
	// refusal from an allow is worse than one that says nothing.
	PolicyQualified Type = "policy/qualified"
	GrantApplied    Type = "grant/applied"
	// ProvenanceDropped records history the target provider could not carry.
	ProvenanceDropped Type = "provenance/dropped"
	// ToolResultCompacted records that a tool result was shortened to fit the
	// context budget. The projection applies it, so the compacted form is what
	// the log says the model saw — rather than the loop rewriting history on
	// its way out and the log describing a request that was never sent.
	//
	// It is durable and one-way for a reason beyond bookkeeping. A local
	// server's prefix cache is keyed on an unchanged token prefix, so
	// recomputing compaction every step moves the divergence point earlier
	// every step and the cache never warms. Recorded once, the prefix settles.
	ToolResultCompacted Type = "context/tool_result_compacted"
	// ContextOverflow records that history still exceeds the budget after
	// everything compactable was compacted. The turn continues — the server's
	// own refusal says more than a pre-emptive one — but a request that is
	// going to be truncated must not be indistinguishable from one that fits.
	ContextOverflow Type = "context/overflow"
	// HistoryEvicted records that older complete exchanges were omitted from
	// the model-visible history to fit the context window. The original events
	// remain in the log for audit and evidence; the projection skips messages
	// in [FromSeq, ThroughSeq] and inserts a single harness notice in their
	// place.
	HistoryEvicted Type = "context/history_evicted"
	// ContextWindowDiscovered records an effective runtime context window
	// ceiling discovered for a specific provider and model (from a server
	// metadata probe, an operator override, or an overflow refusal), so
	// subsequent turns and resumed sessions compact proactively without
	// repeating the overflow.
	ContextWindowDiscovered Type = "context/window_discovered"
	// MalformedToolCall records a tool call the adapter could not reconstruct.
	// It is not a policy denial and not a tool result: nothing ran, and the
	// evidence trail must not imply that something did.
	MalformedToolCall Type = "tool/malformed"
	// MalformedRecovery records an adaptive recovery action taken by the
	// malformed-call controller (such as narrowing the offered tool surface to
	// core tools mid-turn or exhausting the malformed retry budget).
	MalformedRecovery Type = "tool/malformed_recovery"
	// DecodingCompensated records that an adapter had to work around how a
	// server framed its response — recovering a tool call from plain text, or
	// correcting a prefilled reasoning tag. Both mean the server is not
	// configured for the model it serves, and both are invisible otherwise.
	DecodingCompensated Type = "llm/decoding_compensated"
	// NullResponseRetried records a response the server completed having
	// generated nothing — no text, no tool call, no output tokens — which the
	// loop asked for again rather than letting it end the turn.
	//
	// It is durable because it is the difference between "the model had nothing
	// to say" and "the provider produced nothing and we asked again", and a
	// turn that quietly re-requested its way past four of them is a turn whose
	// cost and latency need an explanation.
	NullResponseRetried Type = "llm/null_response_retried"
	// StreamRetried records a mid-stream provider failure (such as a truncated
	// stream or stall timeout) that the loop retried on the same step,
	// discarding any partial chunks already streamed from the failed attempt.
	//
	// It is durable so live UI projectors and audit trails clearly separate
	// discarded partial output from the replacement attempt and explain the
	// extra latency and partial usage recorded on the step.
	StreamRetried Type = "llm/stream_retried"
	// VerifyReport records what the harness's own end-of-turn check found, and
	// is the only durable trace of it.
	//
	// The alternative was a field on the run outcome, which reaches the face
	// and nothing else. That is not enough for three separate readers: the next
	// turn's model context loses the verdict as soon as compaction replaces the
	// message carrying it, a resumed session never had it, and a trip wire on
	// "the sensor pass rate dropped" has nothing to read. A check whose result
	// is not in the log is a check that did not happen, as far as everything
	// downstream of the turn is concerned.
	VerifyReport Type = "verify/report"
	// PromptAssembled records which sections of the system prompt a turn
	// actually carried, and which the budget dropped.
	//
	// The assembler has always computed this and always thrown it away: the
	// faults went to stderr, which is invisible under the TUI's alternate
	// screen and is not part of any session. So a turn whose hypothesis and
	// hardening guidance had been displaced by an oversized instructions file
	// looked exactly like one that carried them, and the evidence trail could
	// not explain the difference in behaviour.
	PromptAssembled Type = "system/prompt_assembled"
	// ToolActivated records that dynamic tools were activated into the offered
	// set, so a resumed session can restore the active working set without
	// forcing re-discovery.
	ToolActivated Type = "tool/activated"
	// ToolDeactivated records that dynamic tools were removed from the offered
	// set (explicitly or by turn-boundary idle eviction).
	ToolDeactivated Type = "tool/deactivated"
	// SerialLookupObserved records passive telemetry when a step makes a single
	// read-only lookup, tracking consecutive run length without refusing or
	// altering tool results.
	SerialLookupObserved Type = "telemetry/serial_lookup"
	// LeaseChanged records a task lease acquisition or release for the session,
	// without ever recording the lease token credential.
	LeaseChanged Type = "lease/changed"
	// ClaimVerifyReport records the advisory turn-end claim verification
	// telemetry emitted by tools.ClaimVerifier. Strictly observational: never
	// alters blocking verify/report verdicts or model-visible history.
	ClaimVerifyReport Type = "verify/claim_report"
)

// The classes of TurnEndData.Failure.
const (
	TurnCancelled      = "cancelled"
	TurnTimedOut       = "timeout"
	TurnOverSpend      = "spend_limit"
	TurnFailedProvider = "provider"
	TurnFailedOther    = "other"
)

// Event is one durable record.
type Event struct {
	Seq  int             `json:"seq"`
	Type Type            `json:"type"`
	At   time.Time       `json:"at"`
	Turn int             `json:"turn"`
	Step int             `json:"step"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Payload shapes for the events the projection reads.
type (
	// SystemPromptData is the assembled system prompt for a step.
	SystemPromptData struct {
		Text string `json:"text"`
	}
	// NullResponseData records one empty completion and which attempt it was.
	NullResponseData struct {
		Step    int `json:"step"`
		Attempt int `json:"attempt"`
		Of      int `json:"of"`
	}
	// StreamRetryData records one retried mid-stream failure and the retry
	// budget state at the time of the retry.
	StreamRetryData struct {
		Step        int    `json:"step"`
		Attempt     int    `json:"attempt"`
		Of          int    `json:"of"`
		TurnAttempt int    `json:"turn_attempt"`
		TurnOf      int    `json:"turn_of"`
		Reason      string `json:"reason"`
		DelayMS     int64  `json:"delay_ms,omitempty"`
	}
	// VerifyReportData is one end-of-turn check, as it was decided.
	//
	// Verdict is deliberately not a boolean. "Could not run" and "ran and
	// found nothing wrong" must never serialise to the same value: that
	// equivalence is how "verified" comes to mean "unexamined", and it is the
	// specific failure this event exists to make impossible.
	VerifyReportData struct {
		// Verdict is one of passed, failed, degraded or skipped.
		Verdict string `json:"verdict"`
		// Source names what produced it — the leased task verifier, the
		// lease-free path check, or an operator-configured command.
		Source string `json:"source"`
		// Paths are the files this turn changed, which is what was checked.
		Paths []string `json:"paths,omitempty"`
		// Findings are the check's own words, already capped by the producer.
		Findings []string `json:"findings,omitempty"`
		// GateFindings counts blocking findings per verification gate name.
		GateFindings map[string]int `json:"gate_findings,omitempty"`
		// Degraded names checks that could not run, and is why a passed
		// verdict is still not a clean one.
		Degraded []string `json:"degraded,omitempty"`
		// TestSelection is the code index's answer to "which tests does this
		// change reach", in words: "selected, not run" with the index
		// generation and staleness, or that the selection did not run. It is
		// information beside the verdict. Nothing it names was executed.
		TestSelection string `json:"test_selection,omitempty"`
		// SelectedTests are the selected test files, capped; SelectedTotal is
		// how many the index reached, so a capped list is never read as whole.
		SelectedTests []string `json:"selected_tests,omitempty"`
		SelectedTotal int      `json:"selected_total,omitempty"`
		// Bounce is which attempt this was within the turn: 0 for the first
		// check, 1 for the one after an inject, and so on.
		Bounce int `json:"bounce"`
	}
	// SerialLookupData is passive telemetry for a step that made a single
	// batchable read-only lookup.
	SerialLookupData struct {
		Tool         string `json:"tool"`
		Consecutive  int    `json:"consecutive"`
		BatchOffered bool   `json:"batch_offered"`
	}
	// LeaseChangedData records a task lease acquisition or release. The lease
	// token is a credential and is never stored here.
	LeaseChangedData struct {
		TaskID string `json:"task_id"`
		Action string `json:"action"`
		Owner  string `json:"owner,omitempty"`
	}
	// PromptAssembledData is the account of one system prompt's assembly.
	PromptAssembledData struct {
		Included []string `json:"included,omitempty"`
		// Dropped names sections the budget refused, each with the reason the
		// assembler gave.
		Dropped []string `json:"dropped,omitempty"`
		// Overrun names essential sections that are in the prompt but did not
		// fit the budget, each with the assembler's reason. They are not in
		// Dropped: the model saw them.
		Overrun []string `json:"overrun,omitempty"`
		Tokens  int      `json:"tokens"`
		Budget  int      `json:"budget,omitempty"`
		// Digest is the hex SHA-256 of the exact system-prompt text this
		// assembly produced. A provider's prefix cache is keyed on an unchanged
		// prefix, so a digest that moves between turns says the cache went cold,
		// which the section list alone cannot: two assemblies can name the same
		// sections and differ in a byte. Empty on logs written before it existed.
		Digest string `json:"digest,omitempty"`
		// SpecName and SpecDigest identify the harness spec whose sections this
		// prompt carried: its name, and the hex SHA-256 of its canonical form.
		// Both are empty when no spec applied, and on logs written before they
		// existed. The digest is what shows a spec edited between two turns.
		SpecName   string `json:"spec_name,omitempty"`
		SpecDigest string `json:"spec_digest,omitempty"`
	}
	// ToolActivationData records tools activated into the dynamic working set.
	ToolActivationData struct {
		Tools  []string `json:"tools,omitempty"`
		Groups []string `json:"groups,omitempty"`
		Reason string   `json:"reason,omitempty"`
	}
	// ToolDeactivationData records tools deactivated from the dynamic working set.
	ToolDeactivationData struct {
		Tools  []string `json:"tools,omitempty"`
		Groups []string `json:"groups,omitempty"`
		Reason string   `json:"reason,omitempty"`
	}
	// StepEndData is what one step spent. It is the step's own figure, not a
	// running total: the turn's sum is the sum of these.
	//
	// A step/end with no payload is what logs written before this existed
	// contain, and reads as a step whose usage was not recorded. A step that
	// ended without a response — an early exit closing the boundaries — carries
	// the zero value, which is a valid record of having spent nothing.
	StepEndData struct {
		Usage llm.Usage `json:"usage"`
		// CostNanoUSD is the step's charge in billionths of a dollar. It is
		// meaningful only when Priced is true; an unpriced step is not a free one.
		CostNanoUSD int64 `json:"cost_nano_usd,omitempty"`
		// SettledCostNanoUSD is the authoritative charge in nano-USD settled by
		// Manvi's budget ledger via budget.Prices.Charge.
		SettledCostNanoUSD int64 `json:"settled_cost_nano_usd,omitempty"`
		// PricingSource identifies the authoritative pricer ("manvi_budget").
		PricingSource string `json:"pricing_source,omitempty"`
		// WebSearchRequests is the number of provider-hosted web searches billed
		// on this step.
		WebSearchRequests int `json:"web_search_requests,omitempty"`
		// TaskID optionally attributes this step's usage to a task identifier.
		TaskID string `json:"task_id,omitempty"`
		// Priced says a price table covered this step's usage.
		Priced bool `json:"priced,omitempty"`
		// NoResponse says the step ended without a response — an early exit
		// closed it — so its zero usage and absent price are not an unpriced
		// step's. A step that was answered never carries it.
		NoResponse bool `json:"no_response,omitempty"`
		// EstimatedInputTokens is the harness's pre-request heuristic token
		// estimate for this step, paired with Usage.InputTokens to calibrate
		// the estimator across turn boundaries and resumed sessions.
		EstimatedInputTokens int `json:"estimated_input_tokens,omitempty"`
		// Provider and Model identify the tokenizer that produced Usage.
		// Calibration only replays contiguous samples from the active
		// (provider, model) run.
		Provider string `json:"provider,omitempty"`
		Model    string `json:"model,omitempty"`
	}
	// TurnEndData is how a turn ended, for a session opened again after the
	// process that ran it is gone. A turn/end with no payload is what logs
	// written before this existed contain, and says nothing either way.
	TurnEndData struct {
		// Failure is one of the Turn... classes when the turn did not run to its
		// end, and empty when it did. It is a class and never the error's text,
		// which can quote what a provider sent.
		Failure string `json:"failure,omitempty"`
		// HTTPStatus is the status a provider refused the turn's request with.
		HTTPStatus int `json:"http_status,omitempty"`
		// StopReason and the flags below describe a turn that did run to its
		// end; each is the agent.Outcome field of that name.
		StopReason       llm.StopReason `json:"stop_reason,omitempty"`
		FinalTruncated   bool           `json:"final_truncated,omitempty"`
		FinalEmpty       bool           `json:"final_empty,omitempty"`
		TruncatedBySteps bool           `json:"truncated_by_steps,omitempty"`
		WroteTruncated   bool           `json:"wrote_truncated,omitempty"`
		BouncesExhausted bool           `json:"bounces_exhausted,omitempty"`
	}
	// MessageData carries a whole message.
	MessageData struct {
		Message llm.Message `json:"message"`
		// Origin says who put this message in the log. Empty means the
		// operator or the model, which is every message that existed before
		// the harness could speak, so an old log reads back unchanged.
		//
		// It is metadata, never content: the projection ignores it entirely,
		// so what the model sees is the same either way. It exists for the
		// faces and for resume. A checkpoint that keeps a turn open has to
		// give the model something it did not have, and the only model-visible
		// role available for that is `user` — which meant the transcript, the
		// evidence report and every resumed session showed the harness's own
		// words as though the operator had typed them. A log that cannot tell
		// those apart is a log that lies about who asked for what.
		Origin Origin `json:"origin,omitempty"`
		// ReasoningRedacted counts the signed reasoning blocks the scrubber
		// removed from this message because it would have changed their text.
		// A signed block cannot be edited and still be replayed, so it is
		// dropped whole and this says that happened; the message's other
		// blocks are as recorded. Zero for every message the scrubber left
		// whole, which is every message written before the field existed.
		ReasoningRedacted int `json:"reasoning_redacted,omitempty"`
		// ReplayStateRedacted reports that the scrubber dropped
		// message.provenance.replay_state because it rewrote this message (or,
		// during a sensitive restore, an earlier history-shaping event).
		// Provider-private continuation cannot be edited in place and may echo
		// scrubbed text, so it is dropped whole and later turns fall back to
		// neutral-message encoding.
		ReplayStateRedacted bool `json:"replay_state_redacted,omitempty"`
	}
	// ToolCallData is a tool invocation as the model asked for it.
	ToolCallData struct {
		ID        llm.CallID      `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	// ToolResultData is the single model-facing outcome of a tool call.
	ToolResultData struct {
		ToolCallID    llm.CallID           `json:"tool_call_id"`
		Text          string               `json:"text"`
		Content       llm.Content          `json:"content,omitempty"`
		IsError       bool                 `json:"is_error,omitempty"`
		ExecPlacement *tools.ExecPlacement `json:"exec_placement,omitempty"`
	}
	// DenialData records a blocked tool call.
	DenialData struct {
		ToolCallID llm.CallID `json:"tool_call_id"`
		Tool       string     `json:"tool"`
		Rule       string     `json:"rule"`
		Severity   string     `json:"severity"`
		Reason     string     `json:"reason"`
	}
	// QualificationData records a call that was allowed, and what qualified it.
	//
	// Demoted, Widened and Degraded are the reason this is not DenialData with
	// a flag: DenialData has nowhere to put them, so a resumed session could
	// see the rule but never learn what let the call through.
	QualificationData struct {
		ToolCallID        llm.CallID        `json:"tool_call_id"`
		Tool              string            `json:"tool"`
		Rule              string            `json:"rule"`
		Severity          string            `json:"severity"`
		Reason            string            `json:"reason"`
		Demoted           string            `json:"demoted,omitempty"`
		Widened           string            `json:"widened,omitempty"`
		Degraded          []string          `json:"degraded,omitempty"`
		QualificationKind QualificationKind `json:"qualification_kind,omitempty"`
	}
	// GrantData records an override that cleared a block.
	GrantData struct {
		GrantID   string `json:"grant_id"`
		GrantedBy string `json:"granted_by"`
		Rule      string `json:"rule"`
		Target    string `json:"target"`
		Reason    string `json:"reason"`
	}
	// DropData records non-portable provider state removed from history.
	DropData struct {
		Drops []llm.Drop `json:"drops"`
		// Reason says why the blocks went when it is not a provider crossing:
		// DropReasonRetentionTrim or DropReasonHistoryEdit. Empty on a record
		// written by PrepareHistoryFor.
		Reason string `json:"reason,omitempty"`
	}
	// CompactionData records one tool result shortened to fit the budget.
	//
	// The original is not deleted: the ToolResult event that carries it stays
	// in the log, and this event only changes what the projection replays. So
	// an evidence report can still show what the tool actually returned while
	// the model's history carries the short form.
	CompactionData struct {
		ToolCallID llm.CallID `json:"tool_call_id"`
		// ResultSeq is the sequence number of the ToolResult event this
		// compaction shortens. A call id is not unique to a result (a provider
		// may reuse one across responses), so the id alone would replay this
		// text over every result that shares it. Zero means the record names
		// the call id only, which is every compaction written before the field
		// existed; such a record still applies to every result with that id,
		// exactly as it did, so an old journal projects as it always did.
		ResultSeq int    `json:"result_seq,omitempty"`
		Text      string `json:"text"`
		// FromBytes and ToBytes make the saving auditable without diffing the
		// two events.
		FromBytes int `json:"from_bytes"`
		ToBytes   int `json:"to_bytes"`
	}
	// MalformedCallData records an unreconstructable tool call.
	MalformedCallData struct {
		ToolCallID llm.CallID `json:"tool_call_id"`
		Tool       string     `json:"tool,omitempty"`
		Reason     string     `json:"reason"`
	}
	// MalformedRecoveryData records a malformed-controller recovery transition.
	MalformedRecoveryData struct {
		Action      string `json:"action"`
		Reason      string `json:"reason,omitempty"`
		Consecutive int    `json:"consecutive"`
		Total       int    `json:"total"`
		BeforeTools int    `json:"before_tools,omitempty"`
		AfterTools  int    `json:"after_tools,omitempty"`
	}
	// DecodingData records adapter-level compensation for a server's framing.
	DecodingData struct {
		FallbackFormat        string `json:"fallback_format,omitempty"`
		ReasoningReclassified bool   `json:"reasoning_reclassified,omitempty"`
		PrefillDisproved      bool   `json:"prefill_disproved,omitempty"`
		ArgumentsRepaired     bool   `json:"arguments_repaired,omitempty"`
		DuplicateIDsRefused   bool   `json:"duplicate_ids_refused,omitempty"`
		// ConstrainedToolsSkipped is why constrained local tool decoding was
		// not applied while MANVI_EXP_LOCAL_CONSTRAINED_TOOLS was on.
		ConstrainedToolsSkipped string `json:"constrained_tools_skipped,omitempty"`
		// ResponseFormatOmitted is why the caller's response_format was left
		// off a text-prompt tool step.
		ResponseFormatOmitted string   `json:"response_format_omitted,omitempty"`
		UnknownKinds          []string `json:"unknown_kinds,omitempty"`
		UnknownKindsMore      int      `json:"unknown_kinds_more,omitempty"`
	}
	// ContextWindowData records a discovered effective runtime context window
	// scoped to a specific provider and model.
	ContextWindowData struct {
		Provider      string `json:"provider"`
		Model         string `json:"model"`
		ContextWindow int    `json:"context_window"`
		// Source names how the effective window was learned (for example
		// "probe", "override", "overflow_parsed", or "overflow_inferred").
		Source string `json:"source,omitempty"`
	}
	// OverflowData records history that could not be made to fit.
	OverflowData struct {
		EstimatedTokens int `json:"estimated_tokens"`
		Threshold       int `json:"threshold"`
		ContextWindow   int `json:"context_window"`
	}
	// EvictionData records a contiguous range of evicted history events and the
	// explicit harness notice shown to the model in their place.
	EvictionData struct {
		// FromSeq and ThroughSeq are the inclusive sequence-number bounds of
		// the evicted events in this log.
		FromSeq    int `json:"from_seq"`
		ThroughSeq int `json:"through_seq"`
		// OmittedMessages is how many projected messages were omitted.
		OmittedMessages int `json:"omitted_messages"`
		// Notice is the explicit harness message inserted in place of the
		// evicted exchanges so the model knows earlier history was omitted.
		Notice string `json:"notice"`
		// Summary is true when Notice is a model-written summary that stands
		// for the whole conversation before it, rather than a marker saying
		// something was dropped. Such a record covers every message the log
		// held but user messages nothing had answered yet (Append refuses one
		// that does not), so nothing before it is still replayed: reasoning
		// signed after it was signed behind the summary and stays valid.
		Summary bool `json:"summary,omitempty"`
		// Auto is true for a summary the harness asked for because the window
		// was filling up, and false for one the operator asked for.
		Auto bool `json:"auto,omitempty"`
		// BeforeTokens and AfterTokens are the estimated size of the
		// conversation before and after a summary, without the system prompt
		// and tools.
		BeforeTokens int `json:"before_tokens,omitempty"`
		AfterTokens  int `json:"after_tokens,omitempty"`
	}

	// StepStartData says what a step is for. Most steps carry none.
	StepStartData struct {
		// Summarizing marks a step that asks for a summary of the conversation
		// rather than the next move in it.
		Summarizing bool `json:"summarizing,omitempty"`
	}
)

// eventPager fetches cold Event.Data blobs from durable storage on demand.
// Implementations verify per-event integrity checksums and return *CorruptError
// if any stored row was tampered with.
type eventPager interface {
	loadEventsData(sessionID string, seqs []int) (map[int]json.RawMessage, error)
}

// logEntry is the compact in-memory header for one recorded event. Once
// persisted to SQLite, data is evicted to nil (paged=true) and reloaded on
// demand by Events(), PublicEvents(), or cold rebuildProjection().
type logEntry struct {
	seq        int
	typ        Type
	at         time.Time
	turn       int
	step       int
	data       json.RawMessage
	paged      bool
	toolCallID llm.CallID
	isError    bool
	encodedLen int
}

func (e logEntry) event(data json.RawMessage) Event {
	return Event{
		Seq:  e.seq,
		Type: e.typ,
		At:   e.at,
		Turn: e.turn,
		Step: e.step,
		Data: data,
	}
}

// Log is an append-only event log.
type Log struct {
	mu      sync.RWMutex
	entries []logEntry
	turn    int
	step    int
	// seq is the last sequence number handed out. It is held rather than
	// derived from len(entries) because a restored log may begin partway
	// through a session — retention drops whole turns off the front — and a
	// sequence number that restarted at 1 would make two different events in
	// one session's history carry the same id.
	seq int
	// observers are notified after each append.
	observers []func(Event)
	// scrub is the credential backstop, applied to every payload on its way
	// into the log.
	scrub          func(string) string
	withholdChunks bool

	// proj is the incremental projection cache, kept warm across appends.
	proj projection

	// wire is what the conversation has told its provider, folded from the
	// WireFrame and WireNotice events (see wireframe.go).
	wire wireState

	// pager and pagerSessionID back cold Event.Data blobs in SQLite once this
	// log has been saved to or loaded from a Store.
	pager          eventPager
	pagerSessionID string

	// lastSystemPrompt caches the most recently appended SystemPrompt text so
	// SystemPrompt() stays O(1) without paging from SQLite.
	lastSystemPrompt string

	// dropCache caches already-recorded provenance drop keys for the current
	// post-trim history (see provenance.go). Guarded by mu.
	dropCache provenanceDropCache
}

// projection is DeriveMessages' answer, kept warm across appends. Guarded by
// Log.mu; `messages` never contains a partially flushed tool-result group —
// those live in `pending` until a message event or a derive folds them in,
// matching the grouping the original full-replay algorithm produced.
type projection struct {
	valid bool
	// compacted is the ledger of compactions that name only a call id (those
	// written before a compaction named its result): each applies to every
	// result with that id. bySeq is the ledger of compactions that name their
	// result, keyed by its ToolResult event's sequence number, and wins when
	// both hold an entry for a result.
	compacted map[llm.CallID]string
	bySeq     map[int]keyedCompaction
	// ignored counts the compactions that name a result this log does not hold
	// under that call id: a journal's bogus sequence, or a result trimmed off
	// the front. They apply to nothing; Append refuses to write one, so only a
	// restored journal has any.
	ignored int
	// results is every ToolResult event seen, in log order: the index that turns
	// a result's place in the history into the sequence number a compaction
	// records, and back.
	results  []resultRef
	messages []llm.Message
	// meta mirrors messages in lockstep, recording each projected message's
	// event sequence number and classification flags so StripStale and Wire do
	// not have to replay and re-unmarshal l.events.
	meta    []msgMeta
	pending []llm.ContentBlock
	// pendingFirstSeq and pendingSeq are the inclusive sequence-number bounds
	// of the ToolResult events currently buffered in pending.
	pendingFirstSeq int
	pendingSeq      int
	// evicted reports whether any HistoryEvicted event was folded into this
	// projection.
	evicted bool
	// toolsPrefix is the leading stale message count set by WhyToolsAdded frames.
	toolsPrefix int
	// through is the retention trim floor folded into this projection.
	through int
	// trimmed is the count of leading entries in meta with seq <= through.
	trimmed int
	// suffixStart is the earliest projected message index made stale by a
	// ToolResultCompacted edit, or -1 when no compaction edits a held result.
	suffixStart int
	// extraFlushes counts WhyToolsAdded frames that arrived between consecutive
	// ToolResult events, matching staleSpans' eager flush on WhyToolsAdded.
	extraFlushes      int
	toolsSplitPending bool
	// strippedWire is the wire state evaluated against the stale regions,
	// updated incrementally in extendProjection and rebuilt in rebuildProjection.
	strippedWire wireState
}

// msgMeta records per-message metadata kept in lockstep with projection.messages.
type msgMeta struct {
	fromSeq  int
	seq      int
	notice   bool
	hollow   bool
	emptied  bool
	eviction *EvictionData
}

// MessageSpan describes one projected message and the inclusive event sequence
// range in the log that produced it.
type MessageSpan struct {
	Message llm.Message
	FromSeq int
	ToSeq   int
	// IsEvictionNotice is true when this message is a synthetic harness notice
	// produced by a prior HistoryEvicted event.
	IsEvictionNotice bool
	// EvictedFromSeq, EvictedThroughSeq, and EvictedCount carry the prior
	// eviction's bounds and omitted-message count when IsEvictionNotice is true.
	EvictedFromSeq    int
	EvictedThroughSeq int
	EvictedCount      int
	// IsSummary is true when the notice is a summary of the conversation
	// before it (EvictionData.Summary), which is the only copy of that history
	// the model has.
	IsSummary bool
}

// keyedCompaction is a compaction that names its result: the call id it was
// written for, checked against the result at that sequence, and its text.
type keyedCompaction struct {
	id   llm.CallID
	text string
}

// resultRef is one ToolResult event as the projection remembers it.
type resultRef struct {
	seq int
	id  llm.CallID
}

// shortened returns the compacted text for the result at seq answering id.
func (p *projection) shortened(seq int, id llm.CallID) (string, bool) {
	if c, ok := p.bySeq[seq]; ok && c.id == id {
		return c.text, true
	}
	short, ok := p.compacted[id]
	return short, ok
}

// NewLog returns an empty log.
func NewLog() *Log { return &Log{} }

// RestoreLog rebuilds a log from previously recorded events, so a later turn
// can be appended to the same history.
//
// It validates rather than trusts. A log that is accepted here becomes the
// thing DeriveMessages projects, so a malformed one would not fail at load —
// it would fail as a request that does not say what the harness thinks it
// says, or not fail at all and resume from a history missing whatever could
// not be read. Sequence numbers must be positive and strictly increasing, and
// every event must carry a type; anything else is refused by name.
//
// Observers are not notified for restored events. They are registered by a
// face that is about to render the *new* turn, and replaying a whole prior
// session into it would print history the caller did not ask for.
func RestoreLog(events []Event) (*Log, error) {
	l := &Log{}
	last := 0
	entries := make([]logEntry, len(events))
	for i, event := range events {
		if event.Type == "" {
			return nil, fmt.Errorf("session: restored event %d has no type", i)
		}
		if event.Seq <= last {
			return nil, fmt.Errorf(
				"session: restored event %d has sequence %d, which does not follow %d",
				i, event.Seq, last)
		}
		last = event.Seq
		if event.Turn < l.turn {
			return nil, fmt.Errorf(
				"session: restored event %d (seq %d) belongs to turn %d, which precedes turn %d",
				i, event.Seq, event.Turn, l.turn)
		}
		l.turn = event.Turn
		l.step = event.Step
		dataCopy := append(json.RawMessage(nil), event.Data...)
		entry := logEntry{
			seq:  event.Seq,
			typ:  event.Type,
			at:   event.At,
			turn: event.Turn,
			step: event.Step,
			data: dataCopy,
		}
		if event.Type == ToolResult && len(dataCopy) > 0 {
			var meta struct {
				ToolCallID llm.CallID `json:"tool_call_id"`
				IsError    bool       `json:"is_error"`
			}
			if json.Unmarshal(dataCopy, &meta) == nil {
				entry.toolCallID = meta.ToolCallID
				entry.isError = meta.IsError
			}
		} else if event.Type == SystemPrompt && len(dataCopy) > 0 {
			var sp SystemPromptData
			if json.Unmarshal(dataCopy, &sp) == nil {
				l.lastSystemPrompt = sp.Text
			}
		}
		entries[i] = entry
	}
	l.entries = entries
	l.seq = last
	for _, entry := range entries {
		if err := l.wire.fold(entry.seq, entry.typ, entry.data); err != nil {
			return nil, fmt.Errorf("session: restored event %d: %w", entry.seq, err)
		}
	}

	// The projection is exercised now rather than at the first request. A log
	// that cannot be projected is not a session that resumes with a shorter
	// history; it is a session that cannot be resumed, and the difference has
	// to be visible at the point the operator can still choose another one.
	if _, err := l.projected(); err != nil {
		return nil, err
	}
	return l, nil
}

// Observe registers a callback invoked after every append.
//
// The callback runs outside the log's lock, and it must not call back into the
// log recursively by appending. Each observer receives its own event bytes.
func (l *Log) Observe(fn func(Event)) {
	if fn == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.observers = append(l.observers, fn)
}

// Append records an event and returns it with its assigned sequence number.
// extendProjection folds one appended event into the warm projection, under
// the write lock Append already holds.
//
// Only three event kinds touch the projection. Everything else — per-token
// AssistantChunk above all — is history-neutral and costs nothing here,
// which is the whole point: the old derive-everything-per-step shape made a
// long streaming session quadratic in its own token count.
func (l *Log) extendProjection(t Type, seq int, payload any) {
	switch t {
	case ToolResultCompacted, HistoryEvicted:
		// A compaction or eviction changes how EARLIER events replay, so no
		// incremental extension is sound. Invalidate wholesale and release the
		// old projected message slices immediately so pre-compaction payloads
		// are GC-eligible without waiting for the next DeriveMessages call.
		l.proj.valid = false
		l.proj.messages = nil
		l.proj.meta = nil
		l.proj.pending = nil
		return
	case WireFrame:
		data, ok := payload.(FrameData)
		if !ok || data.boundary() || data.Through > 0 {
			l.proj.valid = false
			return
		}
		if !l.proj.valid {
			return
		}
		l.proj.strippedWire.foldFrame(data)
	case UserMessage, AssistantMessage:
		data, ok := payload.(MessageData)
		if !ok {
			l.proj.valid = false // unexpected payload shape; fall back to replay
			return
		}
		if t == AssistantMessage && len(data.Message.Content) == 0 {
			// Recorded for its usage but contributes nothing to history —
			// and, matching the full replay, does not even flush pending
			// results.
			return
		}
		if !l.proj.valid {
			return
		}
		l.proj.flushPending()
		if t == UserMessage {
			l.proj.appendMessage(data.Message, msgMeta{fromSeq: seq, seq: seq})
			l.proj.strippedWire.foldUser()
			return
		}
		sendable := data.Message.HasSendableContent()
		emptied := emptiedByStrip(data.Message)
		idx := len(l.proj.meta)
		l.proj.appendMessage(data.Message, msgMeta{fromSeq: seq, seq: seq, hollow: !sendable, emptied: emptied})
		prefix := max(l.proj.toolsPrefix, l.proj.trimmed)
		isStale := idx < prefix || (l.proj.suffixStart >= 0 && idx >= l.proj.suffixStart)
		l.proj.strippedWire.foldAssistant(sendable, isStale && emptied)
	case WireNotice:
		data, ok := payload.(NoticeData)
		if !ok {
			l.proj.valid = false
			return
		}
		if !l.proj.valid {
			return
		}
		l.proj.flushPending()
		l.proj.appendMessage(NoticeMessage(data), msgMeta{fromSeq: seq, seq: seq, notice: true})
		l.proj.strippedWire.foldNotice(data)
	case ToolResult:
		data, ok := payload.(ToolResultData)
		if !ok {
			l.proj.valid = false
			return
		}
		if !l.proj.valid {
			return
		}
		content := data.Content
		if len(content) == 0 {
			content = llm.Content{llm.TextBlock{Text: data.Text}}
		}
		if short, ok := l.proj.shortened(seq, data.ToolCallID); ok {
			content = llm.Content{llm.TextBlock{Text: short}}
		}
		if l.proj.toolsSplitPending {
			l.proj.extraFlushes++
			l.proj.toolsSplitPending = false
		}
		l.proj.results = append(l.proj.results, resultRef{seq: seq, id: data.ToolCallID})
		if len(l.proj.pending) == 0 {
			l.proj.pendingFirstSeq = seq
		}
		l.proj.pending = append(l.proj.pending, llm.ToolResultBlock{
			ToolCallID: data.ToolCallID,
			Content:    content,
			IsError:    data.IsError,
		})
		l.proj.pendingSeq = seq
		l.proj.strippedWire.foldUser()
	default:
		// No effect on model-visible history.
	}
}

// flushPending groups accumulated tool results into one user message.
func (p *projection) flushPending() {
	n := len(p.pending)
	if n == 0 {
		return
	}
	p.appendMessage(llm.Message{Role: llm.RoleUser, Content: p.pending[:n:n]}, msgMeta{fromSeq: p.pendingFirstSeq, seq: p.pendingSeq})
	p.pending = nil
	p.pendingFirstSeq = 0
	p.pendingSeq = 0
	p.toolsSplitPending = false
}

// appendMessage adds msg and its metadata in lockstep to a projected history. A
// mid-conversation system message that no assistant message answered before the
// next user-role message is dropped when that message arrives: its request
// failed, nothing was acted on it, and the provider refuses a system message
// followed by a user message (shared/prompt-caching.md, "Mid-conversation
// system messages": the last entry or followed by an assistant turn). Dropping
// it edits no signed block, which binds the messages before it and not the ones
// after, and a notice no assistant turn followed has no later block to
// invalidate. wireState.fold counts it as never delivered, so what it said is
// said again.
//
// "Answered" means by an assistant message that survives encoding
// (llm.Message.HasSendableContent). A reply with nothing the encoder can send
// (whitespace text, thinking cut off before its signature) is omitted from the
// wire, so the notice would be followed by the user message anyway.
func (p *projection) appendMessage(msg llm.Message, m msgMeta) {
	if msg.Role == llm.RoleUser {
		start := len(p.meta)
		for start > 0 && (p.meta[start-1].notice || p.meta[start-1].hollow) {
			start--
		}
		if start < len(p.meta) {
			for _, item := range p.meta[start:] {
				if item.notice && item.seq <= p.through {
					p.trimmed--
				}
			}
			p.messages = withoutUnansweredNotices(p.messages,
				func(msg llm.Message) bool { return msg.Role == llm.RoleSystem },
				func(msg llm.Message) bool { return msg.Role == llm.RoleAssistant && !msg.HasSendableContent() })
			p.meta = withoutUnansweredNotices(p.meta,
				func(meta msgMeta) bool { return meta.notice },
				func(meta msgMeta) bool { return meta.hollow })
		}
	}
	p.messages = append(p.messages, msg)
	p.meta = append(p.meta, m)
	if p.trimmed == len(p.meta)-1 && m.seq <= p.through {
		p.trimmed++
	}
}

// staleWindow returns the effective projected message count, stale prefix end,
// retention-trimmed count, and compaction suffix start, accounting for any
// unflushed pending tool results without mutating p.
func (p *projection) staleWindow() (projLen, prefix, trimmed, suffixStart int) {
	projLen = len(p.meta)
	trimmed = p.trimmed
	if len(p.pending) > 0 {
		dropped, droppedBeforeThrough := 0, 0
		for i := len(p.meta) - 1; i >= 0 && (p.meta[i].notice || p.meta[i].hollow); i-- {
			if p.meta[i].notice {
				dropped++
				if p.meta[i].seq <= p.through {
					droppedBeforeThrough++
				}
			}
		}
		baseLen := len(p.meta) - dropped
		trimmed -= droppedBeforeThrough
		if trimmed == baseLen && p.pendingSeq <= p.through {
			trimmed++
		}
		projLen = baseLen + 1
	}
	projLen += p.extraFlushes
	prefix = max(p.toolsPrefix, trimmed)
	return projLen, prefix, trimmed, p.suffixStart
}

// withoutUnansweredNotices removes the notices from the trailing run of items
// that holds only notices and hollow assistant messages, which is where a user
// message about to be appended finds the notices nothing answered. It is the one
// statement of that rule: the projection applies it to messages and staleSpans
// to the sequence numbers that mirror them, so their positions agree.
func withoutUnansweredNotices[T any](items []T, notice, hollow func(T) bool) []T {
	start := len(items)
	for start > 0 && (notice(items[start-1]) || hollow(items[start-1])) {
		start--
	}
	out := items[:start]
	for _, item := range items[start:] {
		if !notice(item) {
			out = append(out, item)
		}
	}
	return out
}

// rebuildProjection reproduces DeriveMessages' original full replay along with
// stale-span metadata and stripped wire state in a single pass; it runs only on
// the cold path (first derive, after a compaction, WhyToolsAdded, restore, or
// assumeTrimmedThrough). Cold Event.Data blobs are paged from SQLite on demand,
// skipping pre-compaction and evicted ToolResult payloads entirely.
func (l *Log) rebuildProjection() error {
	entries := l.entries
	pager := l.pager
	sessionID := l.pagerSessionID

	type compaction struct {
		seq int
		ref CompactionData
	}
	type wireEventKind uint8
	const (
		wireEventUser wireEventKind = iota
		wireEventAssistant
		wireEventFrame
		wireEventNotice
	)
	type wireEvent struct {
		kind     wireEventKind
		seq      int
		sendable bool
		emptied  bool
		frame    FrameData
		notice   NoticeData
	}

	proj := projection{
		valid:       true,
		compacted:   make(map[llm.CallID]string),
		bySeq:       make(map[int]keyedCompaction),
		through:     l.wire.through,
		suffixStart: -1,
	}

	// Pass 1: page any cold ToolResultCompacted and HistoryEvicted payloads so
	// we know which ToolResults are compacted or evicted before paging history.
	var metaSeqs []int
	for _, entry := range entries {
		if entry.paged && (entry.typ == ToolResultCompacted || entry.typ == HistoryEvicted) {
			metaSeqs = append(metaSeqs, entry.seq)
		}
	}
	var pagedMeta map[int]json.RawMessage
	if len(metaSeqs) > 0 && pager != nil {
		var err error
		pagedMeta, err = pager.loadEventsData(sessionID, metaSeqs)
		if err != nil {
			return err
		}
	}

	var edits []compaction
	var rawEvictions []EvictionData
	for _, entry := range entries {
		switch entry.typ {
		case ToolResultCompacted:
			raw := entry.data
			if entry.paged {
				raw = pagedMeta[entry.seq]
			}
			var data CompactionData
			if err := json.Unmarshal(raw, &data); err != nil {
				return fmt.Errorf("session: event %d: %w", entry.seq, err)
			}
			edits = append(edits, compaction{seq: entry.seq, ref: data})
			if data.ResultSeq > 0 {
				proj.bySeq[data.ResultSeq] = keyedCompaction{id: data.ToolCallID, text: data.Text}
			} else {
				proj.compacted[data.ToolCallID] = data.Text
			}
		case HistoryEvicted:
			raw := entry.data
			if entry.paged {
				raw = pagedMeta[entry.seq]
			}
			var data EvictionData
			if err := json.Unmarshal(raw, &data); err != nil {
				return fmt.Errorf("session: event %d: %w", entry.seq, err)
			}
			if err := validateEviction(data); err != nil {
				return fmt.Errorf("session: event %d: %w", entry.seq, err)
			}
			rawEvictions = append(rawEvictions, data)
		}
	}
	evictions := normalizeEvictions(rawEvictions)
	emittedEviction := make([]bool, len(evictions))
	evictionFor := func(seq int) int {
		for i, ev := range evictions {
			if seq >= ev.FromSeq && seq <= ev.ThroughSeq {
				return i
			}
		}
		return -1
	}

	// Pass 2: page only the cold payloads that actually contribute to the
	// active projection, skipping evicted messages and compacted ToolResults.
	var bodySeqs []int
	for _, entry := range entries {
		if !entry.paged {
			continue
		}
		switch entry.typ {
		case WireFrame:
			bodySeqs = append(bodySeqs, entry.seq)
		case UserMessage, AssistantMessage, WireNotice:
			if evictionFor(entry.seq) < 0 {
				bodySeqs = append(bodySeqs, entry.seq)
			}
		case ToolResult:
			if evictionFor(entry.seq) >= 0 {
				continue
			}
			if _, ok := proj.shortened(entry.seq, entry.toolCallID); ok {
				// Compacted ToolResult: header already carries toolCallID and isError.
				continue
			}
			bodySeqs = append(bodySeqs, entry.seq)
		}
	}
	var pagedBody map[int]json.RawMessage
	if len(bodySeqs) > 0 && pager != nil {
		var err error
		pagedBody, err = pager.loadEventsData(sessionID, bodySeqs)
		if err != nil {
			return err
		}
	}
	dataOf := func(entry logEntry) json.RawMessage {
		if entry.paged {
			return pagedBody[entry.seq]
		}
		return entry.data
	}

	var (
		resultAt    = map[int]int{}
		resultsBy   = map[llm.CallID][]int{}
		pendingSeqs []int
		wireEvents  []wireEvent
	)
	flushWithResults := func() {
		if len(proj.pending) == 0 {
			return
		}
		proj.flushPending()
		idx := len(proj.meta) - 1 + proj.extraFlushes
		for _, s := range pendingSeqs {
			resultAt[s] = idx
		}
		pendingSeqs = nil
	}
	emitEvictionNotice := func(idx int) {
		if emittedEviction[idx] {
			return
		}
		emittedEviction[idx] = true
		flushWithResults()
		ev := evictions[idx]
		evCopy := ev
		noticeMsg := llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: ev.Notice}},
		}
		proj.appendMessage(noticeMsg, msgMeta{
			fromSeq:  ev.FromSeq,
			seq:      ev.ThroughSeq,
			eviction: &evCopy,
		})
		wireEvents = append(wireEvents, wireEvent{kind: wireEventUser})
		proj.evicted = true
		if ev.Summary {
			// Nothing signed before the summary is replayed, and what comes
			// after it was signed behind it.
			return
		}
		pos := len(proj.meta) - 1
		if proj.suffixStart < 0 || pos < proj.suffixStart {
			proj.suffixStart = pos
		}
	}

	// emitSummariesBefore projects each summary whose whole range ends before
	// seq and has not been projected yet. A notice is otherwise emitted where
	// its first evicted message stood, and retention can have trimmed every one
	// of those off the front of the file: a marker that something was dropped
	// may go with them, a summary is the only copy of what it stands for.
	emitSummariesBefore := func(seq int) {
		for i, ev := range evictions {
			if ev.Summary && ev.ThroughSeq < seq {
				emitEvictionNotice(i)
			}
		}
	}

	for _, entry := range entries {
		switch entry.typ {
		case UserMessage, AssistantMessage, WireNotice, ToolResult:
			emitSummariesBefore(entry.seq)
		}
		switch entry.typ {
		case UserMessage, AssistantMessage:
			if evIdx := evictionFor(entry.seq); evIdx >= 0 {
				if !entry.paged {
					var data MessageData
					if err := json.Unmarshal(entry.data, &data); err != nil {
						return fmt.Errorf("session: event %d: %w", entry.seq, err)
					}
				}
				emitEvictionNotice(evIdx)
				continue
			}
			var data MessageData
			if err := json.Unmarshal(dataOf(entry), &data); err != nil {
				return fmt.Errorf("session: event %d: %w", entry.seq, err)
			}
			if entry.typ == AssistantMessage && len(data.Message.Content) == 0 {
				continue
			}
			flushWithResults()
			if entry.typ == UserMessage {
				proj.appendMessage(data.Message, msgMeta{fromSeq: entry.seq, seq: entry.seq})
				wireEvents = append(wireEvents, wireEvent{kind: wireEventUser})
			} else {
				sendable := data.Message.HasSendableContent()
				emptied := emptiedByStrip(data.Message)
				proj.appendMessage(data.Message, msgMeta{fromSeq: entry.seq, seq: entry.seq, hollow: !sendable, emptied: emptied})
				wireEvents = append(wireEvents, wireEvent{
					kind:     wireEventAssistant,
					seq:      entry.seq,
					sendable: sendable,
					emptied:  emptied,
				})
			}

		case WireNotice:
			if evIdx := evictionFor(entry.seq); evIdx >= 0 {
				if !entry.paged {
					var data NoticeData
					if err := json.Unmarshal(entry.data, &data); err != nil {
						return fmt.Errorf("session: event %d: %w", entry.seq, err)
					}
				}
				emitEvictionNotice(evIdx)
				continue
			}
			var data NoticeData
			if err := json.Unmarshal(dataOf(entry), &data); err != nil {
				return fmt.Errorf("session: event %d: %w", entry.seq, err)
			}
			flushWithResults()
			proj.appendMessage(NoticeMessage(data), msgMeta{fromSeq: entry.seq, seq: entry.seq, notice: true})
			wireEvents = append(wireEvents, wireEvent{kind: wireEventNotice, notice: data})

		case WireFrame:
			var data FrameData
			if err := json.Unmarshal(dataOf(entry), &data); err != nil {
				return fmt.Errorf("session: event %d: %w", entry.seq, err)
			}
			if data.boundary() {
				if len(proj.pending) > 0 {
					dropped := 0
					for i := len(proj.meta) - 1; i >= 0 && (proj.meta[i].notice || proj.meta[i].hollow); i-- {
						if proj.meta[i].notice {
							dropped++
						}
					}
					proj.toolsPrefix = len(proj.meta) - dropped + 1 + proj.extraFlushes
					proj.toolsSplitPending = true
				} else {
					proj.toolsPrefix = len(proj.meta) + proj.extraFlushes
				}
			}
			if data.Through > proj.through {
				proj.through = data.Through
			}
			wireEvents = append(wireEvents, wireEvent{kind: wireEventFrame, frame: data})

		case ToolResult:
			if evIdx := evictionFor(entry.seq); evIdx >= 0 {
				if !entry.paged {
					var data ToolResultData
					if err := json.Unmarshal(entry.data, &data); err != nil {
						return fmt.Errorf("session: event %d: %w", entry.seq, err)
					}
					if err := validateToolContent(data); err != nil {
						return fmt.Errorf("session: event %d: %w", entry.seq, err)
					}
				}
				emitEvictionNotice(evIdx)
				continue
			}
			var callID llm.CallID
			var isError bool
			var content llm.Content
			if entry.paged {
				if short, ok := proj.shortened(entry.seq, entry.toolCallID); ok {
					callID = entry.toolCallID
					isError = entry.isError
					content = llm.Content{llm.TextBlock{Text: short}}
				} else {
					var data ToolResultData
					if err := json.Unmarshal(dataOf(entry), &data); err != nil {
						return fmt.Errorf("session: event %d: %w", entry.seq, err)
					}
					if err := validateToolContent(data); err != nil {
						return fmt.Errorf("session: event %d: %w", entry.seq, err)
					}
					callID = data.ToolCallID
					isError = data.IsError
					content = data.Content
					if len(content) == 0 {
						content = llm.Content{llm.TextBlock{Text: data.Text}}
					}
				}
			} else {
				var data ToolResultData
				if err := json.Unmarshal(entry.data, &data); err != nil {
					return fmt.Errorf("session: event %d: %w", entry.seq, err)
				}
				if err := validateToolContent(data); err != nil {
					return fmt.Errorf("session: event %d: %w", entry.seq, err)
				}
				callID = data.ToolCallID
				isError = data.IsError
				content = data.Content
				if len(content) == 0 {
					content = llm.Content{llm.TextBlock{Text: data.Text}}
				}
				if short, ok := proj.shortened(entry.seq, data.ToolCallID); ok {
					content = llm.Content{llm.TextBlock{Text: short}}
				}
			}
			if proj.toolsSplitPending {
				proj.extraFlushes++
				proj.toolsSplitPending = false
			}
			proj.results = append(proj.results, resultRef{seq: entry.seq, id: callID})
			if len(proj.pending) == 0 {
				proj.pendingFirstSeq = entry.seq
			}
			proj.pending = append(proj.pending, llm.ToolResultBlock{
				ToolCallID: callID,
				Content:    content,
				IsError:    isError,
			})
			proj.pendingSeq = entry.seq
			pendingSeqs = append(pendingSeqs, entry.seq)
			resultsBy[callID] = append(resultsBy[callID], entry.seq)
			wireEvents = append(wireEvents, wireEvent{kind: wireEventUser})
		}
	}

	emitSummariesBefore(math.MaxInt)

	proj.trimmed = 0
	for proj.trimmed < len(proj.meta) && proj.meta[proj.trimmed].seq <= proj.through {
		proj.trimmed++
	}
	if len(pendingSeqs) > 0 {
		dropped := 0
		for i := len(proj.meta) - 1; i >= 0 && (proj.meta[i].notice || proj.meta[i].hollow); i-- {
			if proj.meta[i].notice {
				dropped++
			}
		}
		virtualIdx := len(proj.meta) - dropped + proj.extraFlushes
		for _, s := range pendingSeqs {
			resultAt[s] = virtualIdx
		}
	}
	for _, edit := range edits {
		var edited []int
		if edit.ref.ResultSeq > 0 {
			edited = []int{edit.ref.ResultSeq}
		} else {
			edited = resultsBy[edit.ref.ToolCallID]
		}
		first := -1
		for _, seq := range edited {
			if seq >= edit.seq {
				continue
			}
			if at, ok := resultAt[seq]; ok && (first < 0 || at < first) {
				first = at
			}
		}
		if first >= 0 && (proj.suffixStart < 0 || first+1 < proj.suffixStart) {
			proj.suffixStart = first + 1
		}
	}

	_, prefix, _, suffixStart := proj.staleWindow()
	var staleEmptied map[int]bool
	for i, m := range proj.meta {
		if m.emptied && (i < prefix || (suffixStart >= 0 && i >= suffixStart)) {
			if staleEmptied == nil {
				staleEmptied = make(map[int]bool)
			}
			staleEmptied[m.seq] = true
		}
	}
	for _, ev := range wireEvents {
		switch ev.kind {
		case wireEventUser:
			proj.strippedWire.foldUser()
		case wireEventAssistant:
			proj.strippedWire.foldAssistant(ev.sendable, staleEmptied[ev.seq])
		case wireEventFrame:
			proj.strippedWire.foldFrame(ev.frame)
		case wireEventNotice:
			proj.strippedWire.foldNotice(ev.notice)
		}
	}

	held := make(map[int]llm.CallID, len(proj.results))
	for _, r := range proj.results {
		held[r.seq] = r.id
	}
	for seq, c := range proj.bySeq {
		if id, ok := held[seq]; !ok || id != c.id {
			proj.ignored++
		}
	}
	l.proj = proj
	return nil
}

func (l *Log) Append(t Type, payload any) (Event, error) {
	// Everything up to the sequence number depends only on the payload and
	// the scrubbing settings, so it runs before the write lock rather than
	// under it.
	l.mu.RLock()
	scrub, withholdChunks := l.scrub, l.withholdChunks
	l.mu.RUnlock()

	var raw json.RawMessage
	var publicData json.RawMessage
	var projected any
	var compaction CompactionData
	var summary *EvictionData
	handledTyped := false

	// Typed single-pass fast paths for ToolResultData and MessageData: scrub
	// directly on the struct before marshaling once into a pre-sized buffer,
	// avoiding recursive JSON tree rewrites and the redundant json.Unmarshal
	// back into the projection struct.
	switch t {
	case ToolResult:
		var data ToolResultData
		var isTyped bool
		switch v := payload.(type) {
		case ToolResultData:
			data, isTyped = v, true
		case *ToolResultData:
			if v != nil {
				data, isTyped = *v, true
			}
		}
		if isTyped {
			if cleaned, _, ok := scrubToolResultData(data, scrub); ok {
				if err := validateToolContent(cleaned); err != nil {
					return Event{}, err
				}
				encoded, err := encodeToolResultData(cleaned)
				if err != nil {
					return Event{}, fmt.Errorf("session: encoding %s: %w", t, err)
				}
				raw = encoded
				publicData = encoded
				projected = cleaned
				handledTyped = true
			}
		}
	case UserMessage, AssistantMessage:
		var data MessageData
		var isTyped bool
		switch v := payload.(type) {
		case MessageData:
			data, isTyped = v, true
		case *MessageData:
			if v != nil {
				data, isTyped = *v, true
			}
		}
		if isTyped {
			if cleaned, _, ok := scrubMessageData(t, data, scrub); ok {
				hint := 256
				for _, b := range cleaned.Message.Content {
					switch x := b.(type) {
					case llm.TextBlock:
						hint += len(x.Text) + len(x.Text)/16 + 32
					case llm.ReasoningBlock:
						hint += len(x.Text) + len(x.Signature) + 64
					case llm.ToolCallBlock:
						hint += len(x.Arguments) + len(x.Name) + 64
					}
				}
				encoded, err := marshalSized(cleaned, hint)
				if err != nil {
					return Event{}, fmt.Errorf("session: encoding %s: %w", t, err)
				}
				raw = encoded
				if messageHasPrivateContinuation(cleaned) {
					pub, err := marshalSized(stripMessagePrivateContinuation(cleaned), len(encoded))
					if err != nil {
						return Event{}, err
					}
					publicData = pub
				} else {
					publicData = encoded
				}
				projected = cleaned
				handledTyped = true
			}
		}
	}

	if !handledTyped {
		if payload != nil {
			encoded, err := json.Marshal(payload)
			if err != nil {
				return Event{}, fmt.Errorf("session: encoding %s: %w", t, err)
			}
			raw = encoded
		}

		if t == AssistantChunk && withholdChunks {
			// Even provider-assigned identifiers may contain sensitive fragments.
			// Retain only the occurrence; complete messages carry useful content.
			raw = json.RawMessage(`{"withheld":true}`)
		}
		if scrub != nil && len(raw) > 0 {
			cleaned, _, err := scrubPayload(t, raw, scrub)
			if err != nil {
				return Event{}, fmt.Errorf("session: scrubbing %s: %w", t, err)
			}
			raw = cleaned
		}
		publicData = raw
		if t == UserMessage || t == AssistantMessage {
			public, err := (Event{Type: t, Data: raw}).Public()
			if err != nil {
				return Event{}, err
			}
			publicData = public.Data
		}
		// The projection must consume the bytes that will be persisted, never the
		// caller's mutable payload or its pre-redaction contents.
		switch t {
		case ToolResultCompacted:
			if err := json.Unmarshal(raw, &compaction); err != nil {
				return Event{}, fmt.Errorf("session: decoding %s: %w", t, err)
			}
		case HistoryEvicted:
			var data EvictionData
			if err := json.Unmarshal(raw, &data); err != nil {
				return Event{}, fmt.Errorf("session: decoding %s: %w", t, err)
			}
			if err := validateEviction(data); err != nil {
				return Event{}, err
			}
			if data.Summary {
				summary = &data
			}
		case ContextWindowDiscovered:
			var data ContextWindowData
			if err := json.Unmarshal(raw, &data); err != nil {
				return Event{}, fmt.Errorf("session: decoding %s: %w", t, err)
			}
			if data.Provider == "" || data.Model == "" || data.ContextWindow <= 0 {
				return Event{}, fmt.Errorf("session: %s requires provider, model, and positive context_window", t)
			}
		case UserMessage, AssistantMessage:
			var data MessageData
			if err := json.Unmarshal(raw, &data); err != nil {
				return Event{}, fmt.Errorf("session: decoding %s: %w", t, err)
			}
			projected = data
		case WireNotice:
			var data NoticeData
			if err := json.Unmarshal(raw, &data); err != nil {
				return Event{}, fmt.Errorf("session: decoding %s: %w", t, err)
			}
			if data.Text == "" {
				return Event{}, fmt.Errorf("session: %s has no text, so it would project an empty message", t)
			}
			projected = data
		case WireFrame:
			var probe wireState
			if err := probe.fold(0, t, raw); err != nil {
				return Event{}, err
			}
			if probe.Frame != nil {
				projected = *probe.Frame
			}
		case ToolResult:
			var data ToolResultData
			if err := json.Unmarshal(raw, &data); err != nil {
				return Event{}, fmt.Errorf("session: decoding %s: %w", t, err)
			}
			if err := validateToolContent(data); err != nil {
				return Event{}, err
			}
			projected = data
		}
	}

	l.mu.Lock()
	if t == ToolResultCompacted {
		if err := l.checkCompactionLocked(compaction); err != nil {
			l.mu.Unlock()
			return Event{}, err
		}
	}
	if summary != nil {
		if err := l.checkSummaryLocked(*summary); err != nil {
			l.mu.Unlock()
			return Event{}, err
		}
	}
	switch t {
	case TurnStart:
		l.turn++
		l.step = 0
	case StepStart:
		l.step++
	}

	l.seq++
	event := Event{
		Seq:  l.seq,
		Type: t,
		At:   time.Now().UTC(),
		Turn: l.turn,
		Step: l.step,
		Data: raw,
	}
	// Stream chunks are never persisted to SQLite; once a log is backed by a
	// store, omit AssistantChunk from l.entries so long streaming sessions do
	// not accumulate ephemeral chunk headers or payloads in RAM.
	if !(t == AssistantChunk && l.pager != nil) {
		entry := logEntry{
			seq:  event.Seq,
			typ:  t,
			at:   event.At,
			turn: event.Turn,
			step: event.Step,
			data: raw,
		}
		if tr, ok := projected.(ToolResultData); ok {
			entry.toolCallID = tr.ToolCallID
			entry.isError = tr.IsError
		}
		if t == SystemPrompt && len(raw) > 0 {
			var sp SystemPromptData
			if json.Unmarshal(raw, &sp) == nil {
				l.lastSystemPrompt = sp.Text
			}
		}
		l.entries = append(l.entries, entry)
	}
	// Decoded and checked above, so this cannot fail on what was just accepted.
	_ = l.wire.fold(event.Seq, t, raw)
	l.extendProjection(t, event.Seq, projected)
	observers := append([]func(Event){}, l.observers...)
	l.mu.Unlock()

	// Notified outside the lock, and only after the event is in the log. An
	// observer that blocked or panicked while the lock was held would take the
	// log — and with it the turn — down. The lock is not reacquired: there is
	// no shared state left to touch, and a deferred unlock here would mean
	// releasing a lock this function no longer holds.
	publicEvent := event
	publicEvent.Data = publicData
	for _, fn := range observers {
		fn(cloneEvent(publicEvent))
	}
	return cloneEvent(event), nil
}

// WithoutSupersededChunks returns events without the AssistantChunk events of
// stream attempts that a later StreamRetried discarded.
//
// The log itself is append-only: those chunks stay in it, because live
// observers were shown them and enc, dropCache and the save cursor index into
// the event slice. A projection that reads the log after the fact — a
// transcript, say — is where a failed attempt's partial text has to go, or it
// reads as part of the reply the retry replaced. An attempt's chunks are the
// ones since the last turn, step or message boundary; a StreamRetried after
// them marks them superseded, and the events around them are kept as they
// are, including the StreamRetried notice itself. The returned slice is new;
// events is not modified.
func WithoutSupersededChunks(events []Event) []Event {
	var pending []int
	var superseded map[int]struct{}
	for i, e := range events {
		switch e.Type {
		case AssistantChunk:
			pending = append(pending, i)
		case StreamRetried:
			if len(pending) > 0 {
				if superseded == nil {
					superseded = make(map[int]struct{}, len(pending))
				}
				for _, j := range pending {
					superseded[j] = struct{}{}
				}
			}
			pending = pending[:0]
		case TurnStart, TurnEnd, StepStart, StepEnd, AssistantMessage:
			pending = pending[:0]
		}
	}
	out := make([]Event, 0, len(events)-len(superseded))
	for i, e := range events {
		if _, drop := superseded[i]; drop {
			continue
		}
		out = append(out, e)
	}
	return out
}

// checkCompactionLocked refuses a compaction that names a result the log does
// not hold under that call id. Caller holds l.mu.
func (l *Log) checkCompactionLocked(c CompactionData) error {
	if c.ResultSeq == 0 {
		return nil
	}
	i := sort.Search(len(l.entries), func(i int) bool { return l.entries[i].seq >= c.ResultSeq })
	if i == len(l.entries) || l.entries[i].seq != c.ResultSeq || l.entries[i].typ != ToolResult {
		return fmt.Errorf("session: compaction names result seq %d, which is not a tool result in this log", c.ResultSeq)
	}
	gotID := l.entries[i].toolCallID
	if gotID != c.ToolCallID {
		return fmt.Errorf("session: compaction of call %q names result seq %d, which answers call %q", c.ToolCallID, c.ResultSeq, gotID)
	}
	return nil
}

// SummaryBound is the sequence number of the last event an automatic summary has
// to cover: everything up to the last thing that is not a user message. The user
// messages after it are ones nothing has answered, and they can follow a summary
// as they were written. It is 0 for a log with nothing but those.
func (l *Log) SummaryBound() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for i := len(l.entries) - 1; i >= 0; i-- {
		switch l.entries[i].typ {
		case AssistantMessage, WireNotice, ToolResult:
			return l.entries[i].seq
		}
	}
	return 0
}

// checkSummaryLocked refuses a summary that leaves a message of the log outside
// its range: the projection treats a summary as the start of the history, so a
// message it does not stand for would be replayed around it. A user message after
// the range is the exception. Nothing was signed behind it, so it may follow the
// summary (see SummaryBound). Caller holds l.mu.
func (l *Log) checkSummaryLocked(data EvictionData) error {
	for _, entry := range l.entries {
		switch entry.typ {
		case UserMessage, AssistantMessage, WireNotice, ToolResult:
			if entry.typ == UserMessage && entry.seq > data.ThroughSeq {
				continue
			}
			if entry.seq < data.FromSeq || entry.seq > data.ThroughSeq {
				return fmt.Errorf("session: summary of [%d,%d] does not cover event %d", data.FromSeq, data.ThroughSeq, entry.seq)
			}
		}
	}
	return nil
}

func validateEviction(data EvictionData) error {
	if data.FromSeq <= 0 || data.ThroughSeq < data.FromSeq {
		return fmt.Errorf("session: eviction range [%d,%d] is invalid", data.FromSeq, data.ThroughSeq)
	}
	if data.OmittedMessages <= 0 {
		return errors.New("session: eviction must omit at least one message")
	}
	if data.Notice == "" {
		return errors.New("session: eviction has no notice")
	}
	return nil
}

// normalizeEvictions resolves a chronological list of HistoryEvicted records
// into disjoint, sequence-ordered intervals. A later eviction whose range
// covers an earlier one supersedes it; overlapping ranges merge and adopt the
// later notice.
func normalizeEvictions(raw []EvictionData) []EvictionData {
	if len(raw) == 0 {
		return nil
	}
	active := make([]EvictionData, 0, len(raw))
	for _, next := range raw {
		merged := next
		kept := active[:0]
		for _, prev := range active {
			// Disjoint: keep prev as-is.
			if merged.ThroughSeq < prev.FromSeq || merged.FromSeq > prev.ThroughSeq {
				kept = append(kept, prev)
				continue
			}
			// Overlapping or contained: merge into merged (which keeps the
			// newer notice). If merged does not already cover prev, widen the
			// bounds.
			if prev.FromSeq < merged.FromSeq {
				merged.FromSeq = prev.FromSeq
			}
			if prev.ThroughSeq > merged.ThroughSeq {
				merged.ThroughSeq = prev.ThroughSeq
			}
		}
		active = append(kept, merged)
	}
	sort.Slice(active, func(i, j int) bool {
		return active[i].FromSeq < active[j].FromSeq
	})
	return active
}

func validateToolContent(data ToolResultData) error {
	if len(data.Content) > 0 && data.Text != "" {
		return errors.New("session: tool result cannot contain both text and content")
	}
	for _, block := range data.Content {
		switch block.(type) {
		case llm.TextBlock, llm.ImageBlock:
		default:
			return errors.New("session: tool result content must be text or image")
		}
	}
	return nil
}

// SetScrubber installs a backstop for decoded JSON string values, including
// escaped text. The callback takes plain text and must return plain text.
// Provider-private message.provenance.replay_state is preserved byte-for-byte
// when the scrubber leaves an assistant message unchanged; when the scrubber
// edits any string inside an assistant message, replay_state is dropped whole
// from the persisted event and replay_state_redacted is set, so scrubbed
// secrets cannot persist inside opaque continuation and later turns fall back
// to neutral-message encoding. Signed reasoning is the other half of that
// rule: a signed block the scrubber would change is dropped whole, with the
// rest of its message's signed run, and the message records the count in
// reasoning_redacted. PublicEvents and Observe omit the replay state on all
// events. Applications must retain Events/Store privately and avoid sending
// sensitive literals as model-generated signed tool arguments (use parameter
// references).
func (l *Log) SetScrubber(scrub func(string) string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.scrub = scrub
}

// SetSensitiveScrubber enables complete-message scrubbing and withholds stream
// fragments. A secret split across chunks cannot be recognized independently.
// Install before appending events; completed messages retain sanitized content.
// Private signed continuation follows the same rules as SetScrubber.
func (l *Log) SetSensitiveScrubber(scrub func(string) string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.scrub = scrub
	l.withholdChunks = true
}

// RestoreSensitiveLog sanitizes imported events before their first projection.
// Private continuation follows the same rules as SetSensitiveScrubber:
// message.provenance.replay_state is preserved byte-for-byte on unchanged
// assistant messages, and dropped whole (setting replay_state_redacted) when
// the scrubber edits an assistant message or an earlier history-shaping event.
//
// It is the restore a consumer that treats a resumed file as untrusted needs
// (Jarvis resumes discovery sessions through it): RestoreLog then
// SetSensitiveScrubber would project the unscrubbed history first, and the
// scrubber cannot reach events that are already recorded.
//
// This is the one retroactive scrub, and it is the one that edits a history the
// provider has already signed. A thinking block's signature binds the system
// prompt, the tools and every message before it (the Claude API skill's
// shared/preserved-thinking-migration.md: "each `thinking` block's `signature`
// records the conversation that produced it ... every message before the
// block"; "One edit to an earlier turn invalidates every thinking block after
// it"). So once the scrub has rewritten any string in a message that shapes the
// history, the signed reasoning and opaque replay_state of every assistant
// message after it are stale and are dropped, recording reasoning_redacted and
// replay_state_redacted respectively. A message's own signed reasoning is
// dropped only when its own reasoning text changed (handled where the scrub
// runs), whereas its replay_state is dropped whenever any string in the
// assistant message is rewritten by the scrubber. A live append needs no
// retroactive pass: the scrub runs before the next request is built, so every
// later turn is minted against the scrubbed history.
func RestoreSensitiveLog(events []Event, scrub func(string) string) (*Log, error) {
	if scrub == nil {
		return nil, errors.New("session: sensitive restore requires scrubber")
	}
	clean := cloneEvents(events)
	edited := false
	for i := range clean {
		if clean[i].Type == AssistantChunk {
			clean[i].Data = json.RawMessage(`{"withheld":true}`)
			continue
		}
		if len(clean[i].Data) == 0 {
			continue
		}
		data := clean[i].Data
		if edited && clean[i].Type == AssistantMessage {
			// Before the scrub, which re-encodes canonically: dropping after it
			// would leave bytes a second restore would encode differently.
			var err error
			if data, err = dropPrefixInvalidatedReasoning(data); err != nil {
				return nil, fmt.Errorf("session: sanitizing restored event: %w", err)
			}
			if data, err = dropReplayState(data); err != nil {
				return nil, fmt.Errorf("session: sanitizing restored event: %w", err)
			}
		}
		raw, rewrote, err := scrubPayload(clean[i].Type, data, scrub)
		if err != nil {
			return nil, fmt.Errorf("session: sanitizing restored event: %w", err)
		}
		clean[i].Data = raw
		if rewrote && shapesHistory(clean[i].Type) {
			edited = true
		}
	}
	log, err := RestoreLog(clean)
	if err != nil {
		return nil, err
	}
	log.SetSensitiveScrubber(scrub)
	return log, nil
}

// shapesHistory reports whether an event of this type is part of the history a
// request replays: a message, a tool result, the text a compaction puts in the
// place of one, a wire frame, a wire notice, or a system prompt.
func shapesHistory(t Type) bool {
	switch t {
	case UserMessage, AssistantMessage, ToolResult, ToolResultCompacted, HistoryEvicted, WireFrame, WireNotice, SystemPrompt:
		return true
	default:
		return false
	}
}

// Events returns a copy of the log, paging any cold Event.Data blobs from
// SQLite on demand.
func (l *Log) Events() []Event {
	events, _ := l.materializeAll(true)
	return events
}

// Turn returns the current turn number of the log (0 before the first turn).
func (l *Log) Turn() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.turn
}

// Step returns the current step number within the active turn (0 before the first step).
func (l *Log) Step() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.step
}

// snapshot is Events without copying in-memory payloads, paging cold blobs on
// demand for callers in this package that only read the payloads.
func (l *Log) snapshot() []Event {
	events, _ := l.materializeAll(false)
	return events
}

func (l *Log) materializeAll(clone bool) ([]Event, error) {
	l.mu.RLock()
	entries := append([]logEntry(nil), l.entries...)
	pager := l.pager
	sessionID := l.pagerSessionID
	l.mu.RUnlock()

	var pagedSeqs []int
	for _, e := range entries {
		if e.paged {
			pagedSeqs = append(pagedSeqs, e.seq)
		}
	}
	var loaded map[int]json.RawMessage
	if len(pagedSeqs) > 0 && pager != nil {
		var err error
		loaded, err = pager.loadEventsData(sessionID, pagedSeqs)
		if err != nil {
			return nil, err
		}
	}
	out := make([]Event, len(entries))
	for i, e := range entries {
		data := e.data
		if e.paged {
			data = loaded[e.seq]
		} else if clone {
			data = append(json.RawMessage(nil), data...)
		}
		out[i] = e.event(data)
	}
	return out, nil
}

// eventsOfType returns events matching typ, paging only matching cold entries
// from SQLite.
func (l *Log) eventsOfType(typ Type) ([]Event, error) {
	l.mu.RLock()
	var matched []logEntry
	var pagedSeqs []int
	for _, e := range l.entries {
		if e.typ != typ {
			continue
		}
		matched = append(matched, e)
		if e.paged {
			pagedSeqs = append(pagedSeqs, e.seq)
		}
	}
	pager := l.pager
	sessionID := l.pagerSessionID
	l.mu.RUnlock()

	var loaded map[int]json.RawMessage
	if len(pagedSeqs) > 0 && pager != nil {
		var err error
		loaded, err = pager.loadEventsData(sessionID, pagedSeqs)
		if err != nil {
			return nil, err
		}
	}
	out := make([]Event, len(matched))
	for i, e := range matched {
		data := e.data
		if e.paged {
			data = loaded[e.seq]
		}
		out[i] = e.event(data)
	}
	return out, nil
}

// persistableSince returns persistable (non-AssistantChunk) events with
// seq > sinceSeq, paging any cold entries if needed (e.g. when saving a log to
// a second Store instance).
func (l *Log) persistableSince(sinceSeq int) ([]Event, int, error) {
	l.mu.RLock()
	var selected []logEntry
	var pagedSeqs []int
	totalPersistable := 0
	for _, e := range l.entries {
		if e.typ == AssistantChunk {
			continue
		}
		totalPersistable++
		if e.seq <= sinceSeq {
			continue
		}
		selected = append(selected, e)
		if e.paged {
			pagedSeqs = append(pagedSeqs, e.seq)
		}
	}
	pager := l.pager
	sessionID := l.pagerSessionID
	l.mu.RUnlock()

	var loaded map[int]json.RawMessage
	if len(pagedSeqs) > 0 && pager != nil {
		var err error
		loaded, err = pager.loadEventsData(sessionID, pagedSeqs)
		if err != nil {
			return nil, 0, err
		}
	}
	out := make([]Event, len(selected))
	for i, e := range selected {
		data := e.data
		if e.paged {
			data = loaded[e.seq]
		}
		out[i] = e.event(data)
	}
	return out, totalPersistable, nil
}

// isBackedBy reports whether l is currently backed by pager for sessionID.
func (l *Log) isBackedBy(pager eventPager, sessionID string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pager == pager && l.pagerSessionID == sessionID
}

// attachAndEvict binds l to pager/sessionID, drops ephemeral AssistantChunk
// entries from memory, and evicts raw Event.Data blobs for persisted entries
// with seq in [minKeptSeq, maxSavedSeq] so cold payloads live only in SQLite.
func (l *Log) attachAndEvict(pager eventPager, sessionID string, minKeptSeq, maxSavedSeq int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.pager != nil && (l.pager != pager || l.pagerSessionID != sessionID) {
		return
	}
	l.pager = pager
	l.pagerSessionID = sessionID

	kept := l.entries[:0]
	for _, e := range l.entries {
		if e.typ == AssistantChunk {
			continue
		}
		if e.seq >= minKeptSeq && e.seq <= maxSavedSeq {
			e.data = nil
			e.paged = true
		}
		kept = append(kept, e)
	}
	l.entries = kept
}

// pinFromMap restores raw payloads for any paged entries whose seq appears in
// dataBySeq, marking them unpaged before their backing SQLite rows are deleted
// by retention trimming.
func (l *Log) pinFromMap(dataBySeq map[int]json.RawMessage) {
	if len(dataBySeq) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.entries {
		if !l.entries[i].paged {
			continue
		}
		if d, ok := dataBySeq[l.entries[i].seq]; ok {
			l.entries[i].data = d
			l.entries[i].paged = false
		}
	}
}

// ResidentPayloadBytes reports the total payload bytes currently held in RAM
// by this Log across both raw unpaged entries and the warm projection.
func (l *Log) ResidentPayloadBytes() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	total := 0
	for _, e := range l.entries {
		total += len(e.data)
	}
	countBlocks := func(blocks []llm.ContentBlock) {
		for _, b := range blocks {
			switch x := b.(type) {
			case llm.TextBlock:
				total += len(x.Text)
			case llm.ReasoningBlock:
				total += len(x.Text) + len(x.Signature)
			case llm.ImageBlock:
				total += len(x.MediaType) + len(x.Data)
			case llm.ToolCallBlock:
				total += len(x.ID) + len(x.Name) + len(x.Arguments)
			case llm.ToolResultBlock:
				total += len(x.ToolCallID)
				for _, ib := range x.Content {
					switch y := ib.(type) {
					case llm.TextBlock:
						total += len(y.Text)
					case llm.ImageBlock:
						total += len(y.MediaType) + len(y.Data)
					}
				}
			}
		}
	}
	for _, m := range l.proj.messages {
		countBlocks(m.Content)
		if m.Provenance != nil {
			total += len(m.Provenance.ReplayState)
		}
	}
	countBlocks(l.proj.pending)
	return total
}

// persistableEncoded returns the events a save writes — everything but stream
// chunks — and each one's JSON encoding, in order. Encodings are computed on
// demand rather than retained monotonically in memory.
func (l *Log) persistableEncoded() ([]Event, []json.RawMessage, error) {
	events, _, err := l.persistableSince(0)
	if err != nil {
		return nil, nil, err
	}
	perEvent, err := encodeEvents(events)
	if err != nil {
		return nil, nil, err
	}
	return events, perEvent, nil
}

func cloneEvent(event Event) Event {
	event.Data = append(json.RawMessage(nil), event.Data...)
	return event
}

func cloneEvents(events []Event) []Event {
	copied := make([]Event, len(events))
	for i, event := range events {
		copied[i] = cloneEvent(event)
	}
	return copied
}

// Len is the number of recorded events.
func (l *Log) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.entries)
}

// CompactedCalls returns the call ids whose results this log records as already
// compacted by a record that names only the id, so a planner can leave every
// result with that id alone. Those are the compactions written before a record
// named its result; one that does is in CompactedResults.
//
// The ledger has to live on the log rather than on the caller. A Loop is built
// per turn — cmd/manvi/tui.go builds a new one on every submission, and
// `run --resume` builds one against a log restored from disk — while the log
// spans the whole session. A ledger held on the Loop is therefore empty at the
// start of turn two, so results compacted during turn one arrive at the
// planner looking untouched and are compacted a second time.
//
// That is not merely wasted work. Compacting already-compacted text produces
// *different bytes*, so the prompt prefix diverges at the first tool result and
// the server's KV cache is invalidated from there on — the whole cost this
// design exists to avoid, paid again at every turn boundary. It also makes the
// elision notice lie: the second pass counts lines omitted from the already
// elided text, so a result that dropped 64 lines reports "[1 line(s) omitted]".
//
// Deriving it from the events rather than caching it keeps one source of truth
// and makes it survive a restore, which an in-memory map cannot.
func (l *Log) CompactedCalls() (map[llm.CallID]struct{}, error) {
	l.mu.RLock()
	if l.proj.valid {
		out := make(map[llm.CallID]struct{}, len(l.proj.compacted))
		for id := range l.proj.compacted {
			out[id] = struct{}{}
		}
		l.mu.RUnlock()
		return out, nil
	}
	l.mu.RUnlock()

	events, err := l.eventsOfType(ToolResultCompacted)
	if err != nil {
		return nil, err
	}
	out := make(map[llm.CallID]struct{})
	for _, event := range events {
		var data CompactionData
		if err := json.Unmarshal(event.Data, &data); err != nil {
			return nil, fmt.Errorf("session: event %d: %w", event.Seq, err)
		}
		if data.ResultSeq == 0 {
			out[data.ToolCallID] = struct{}{}
		}
	}
	return out, nil
}

// CalibrationSample is one (estimated, actual) input-token pair from an
// answered step, used to hydrate the token budget calibrator across turns and
// resumed sessions.
type CalibrationSample struct {
	Estimated int
	Actual    int
}

// CalibrationSamples returns the (Estimated, Actual) input-token observations
// from the trailing contiguous run of answered step/end events matching
// (provider, model).
//
// Intervening answered steps from a different provider or model reset the run
// so a new tokenizer starts uncalibrated. Steps marked NoResponse are ignored
// so a failed request does not discard earlier calibration. Records without
// positive estimated and actual counts (including legacy step/end events) are
// skipped.
func (l *Log) CalibrationSamples(provider, model string) ([]CalibrationSample, error) {
	if l == nil {
		return nil, nil
	}
	events, err := l.eventsOfType(StepEnd)
	if err != nil {
		return nil, err
	}

	var samples []CalibrationSample
	for _, event := range events {
		if len(event.Data) == 0 {
			samples = samples[:0]
			continue
		}
		var data StepEndData
		if err := json.Unmarshal(event.Data, &data); err != nil {
			return nil, fmt.Errorf("session: event %d: %w", event.Seq, err)
		}
		if data.NoResponse {
			continue
		}
		if data.Provider != provider || data.Model != model {
			samples = samples[:0]
			continue
		}
		if data.EstimatedInputTokens <= 0 || data.Usage.InputTokens <= 0 {
			continue
		}
		samples = append(samples, CalibrationSample{
			Estimated: data.EstimatedInputTokens,
			Actual:    data.Usage.InputTokens,
		})
	}
	return samples, nil
}

// EffectiveContextWindow returns the most recently recorded effective runtime
// context window for (provider, model), or (ContextWindowData{}, false, nil)
// when none has been recorded.
func (l *Log) EffectiveContextWindow(provider, model string) (ContextWindowData, bool, error) {
	if l == nil || provider == "" || model == "" {
		return ContextWindowData{}, false, nil
	}
	events, err := l.eventsOfType(ContextWindowDiscovered)
	if err != nil {
		return ContextWindowData{}, false, err
	}

	var latest ContextWindowData
	found := false
	for _, event := range events {
		if len(event.Data) == 0 {
			continue
		}
		var data ContextWindowData
		if err := json.Unmarshal(event.Data, &data); err != nil {
			return ContextWindowData{}, false, fmt.Errorf("session: event %d: %w", event.Seq, err)
		}
		if data.Provider != provider || data.Model != model || data.ContextWindow <= 0 {
			continue
		}
		latest = data
		found = true
	}
	return latest, found, nil
}

// withProjection runs read against the projection once it is warm, building it
// first when a compaction or a restore left it cold. read runs under the read
// lock and must not keep what it is handed.
func (l *Log) withProjection(read func(*projection)) error {
	for {
		l.mu.RLock()
		if l.proj.valid {
			read(&l.proj)
			l.mu.RUnlock()
			return nil
		}
		l.mu.RUnlock()
		l.mu.Lock()
		if !l.proj.valid {
			if err := l.rebuildProjection(); err != nil {
				l.mu.Unlock()
				return err
			}
		}
		l.mu.Unlock()
	}
}

// CompactedResults returns the results this log records as already compacted
// by a record that names its result, as the keys a planner skips. The key of a
// result is its call id and its place among the results with that id, which is
// what the planner can see in the messages it is given.
func (l *Log) CompactedResults() ([]llm.ResultKey, error) {
	var out []llm.ResultKey
	err := l.withProjection(func(p *projection) {
		seen := make(map[llm.CallID]int)
		for _, r := range p.results {
			seen[r.id]++
			if c, ok := p.bySeq[r.seq]; ok && c.id == r.id {
				out = append(out, llm.ResultKey{ID: r.id, Occurrence: seen[r.id]})
			}
		}
	})
	return out, err
}

// HoldsResults reports whether msgs carry exactly the tool results this log's
// projection does, by call id and in order. That is what makes a result's place
// among those sharing an id the same number in msgs as in the log, which is how
// a compaction planned over msgs names a result of the log.
func (l *Log) HoldsResults(msgs []llm.Message) (bool, error) {
	same := true
	err := l.withProjection(func(p *projection) {
		i := 0
		for _, m := range msgs {
			for _, b := range m.Content {
				tr, ok := b.(llm.ToolResultBlock)
				if !ok {
					continue
				}
				if i >= len(p.results) || p.results[i].id != tr.ToolCallID {
					same = false
					return
				}
				i++
			}
		}
		same = i == len(p.results)
	})
	return same, err
}

// IgnoredCompactions is how many compaction records name a result this log does
// not hold under their call id, so the projection ignores them. A restore stays
// lenient about them, because an old journal can carry one (a result trimmed off
// the front by retention leaves its compaction behind); Append refuses to write
// one. Store.Load reports the count in LoadReport.
func (l *Log) IgnoredCompactions() (int, error) {
	n := 0
	err := l.withProjection(func(p *projection) { n = p.ignored })
	return n, err
}

// ResultSeqs resolves result keys to the sequence numbers of their ToolResult
// events, in the order given, so a compaction can name the result it shortens.
// It refuses a key the log does not hold rather than guess which result was
// meant.
func (l *Log) ResultSeqs(keys []llm.ResultKey) ([]int, error) {
	out := make([]int, len(keys))
	var missing *llm.ResultKey
	err := l.withProjection(func(p *projection) {
		byKey := make(map[llm.ResultKey]int, len(p.results))
		seen := make(map[llm.CallID]int)
		for _, r := range p.results {
			seen[r.id]++
			byKey[llm.ResultKey{ID: r.id, Occurrence: seen[r.id]}] = r.seq
		}
		for i, key := range keys {
			seq, ok := byKey[key]
			if !ok {
				missing = &keys[i]
				return
			}
			out[i] = seq
		}
	})
	if err != nil {
		return nil, err
	}
	if missing != nil {
		return nil, fmt.Errorf("session: no tool result %d of call %q in this log", missing.Occurrence, missing.ID)
	}
	return out, nil
}

// DeriveMessages projects the log into the message history a model request is
// built from. This is the *only* sanctioned way to build that history — which
// is what makes the invariant enforceable rather than aspirational.
//
// Tool results are folded into a user message following the assistant message
// that requested them, which is the shape every current provider expects.
//
// The result is an owned deep copy, made once per call (typed, not through
// encoding/json): a provider or UI adapter may edit it freely. The cost is
// linear in the history's size, dominated by image bytes when there are any —
// measured at about 0.06 ms for 200 messages and 0.3 ms for 1000, against an
// order of magnitude more when the copy went through the JSON codec.
func (l *Log) DeriveMessages() ([]llm.Message, error) {
	// Readers receive owned blocks so a provider or UI adapter cannot alter
	// the retained evidence through a slice or image byte buffer.
	shared, err := l.projected()
	if err != nil {
		return nil, err
	}
	return llm.CloneMessages(shared)
}

// DeriveMessagesView projects the log into the message history without
// deep-cloning its content blocks.
//
// The returned top-level slice is fresh, but its ContentBlock slices,
// ImageBlock.Data, and json.RawMessage buffers are shared read-only snapshots
// of the log's projection. Callers must treat them as read-only and
// copy-on-write before editing, or call DeriveMessages for an owned deep copy.
func (l *Log) DeriveMessagesView() ([]llm.Message, error) {
	return l.projected()
}

// DeriveMessageSpans returns the projected messages alongside the inclusive
// log sequence range that produced each message. Callers must treat the
// returned message blocks as read-only, matching DeriveMessagesView.
func (l *Log) DeriveMessageSpans() ([]MessageSpan, error) {
	var spans []MessageSpan
	err := l.withProjection(func(p *projection) {
		spans = make([]MessageSpan, 0, len(p.messages)+1)
		for i, msg := range p.messages {
			m := p.meta[i]
			span := MessageSpan{
				Message: msg,
				FromSeq: m.fromSeq,
				ToSeq:   m.seq,
			}
			if m.eviction != nil {
				span.IsEvictionNotice = true
				span.EvictedFromSeq = m.eviction.FromSeq
				span.EvictedThroughSeq = m.eviction.ThroughSeq
				span.EvictedCount = m.eviction.OmittedMessages
				span.IsSummary = m.eviction.Summary
			}
			spans = append(spans, span)
		}
		if n := len(p.pending); n > 0 {
			spans = append(spans, MessageSpan{
				Message: llm.Message{Role: llm.RoleUser, Content: p.pending[:n:n]},
				FromSeq: p.pendingFirstSeq,
				ToSeq:   p.pendingSeq,
			})
		}
	})
	return spans, err
}

// projected is DeriveMessages without the copy: the returned messages share
// their blocks with the projection, so it is only for callers that treat the
// returned blocks as read-only. That is sound because the projection never
// mutates a message once it is visible — appends add messages, a flush hands
// pending over and starts a fresh slice, pending is clipped to its length so
// future ToolResult appends cannot alias caller-visible capacity, and a
// compaction replaces the whole projection rather than editing it.
func (l *Log) projected() ([]llm.Message, error) {
	// Fast path: the warm projection is extended by every Append, so a
	// steady-state step copies the slice of message headers — the blocks are
	// shared, not copied — instead of re-decoding the whole log. Callers that
	// keep or change the result take DeriveMessages' deep copy of it.
	l.mu.RLock()
	var out []llm.Message
	if l.proj.valid {
		out = make([]llm.Message, 0, len(l.proj.messages)+1)
		out = append(out, l.proj.messages...)
		if n := len(l.proj.pending); n > 0 {
			out = append(out, llm.Message{Role: llm.RoleUser, Content: l.proj.pending[:n:n]})
		}
	}
	l.mu.RUnlock()
	if out != nil {
		return out, nil
	}

	// Cold path: full replay under the write lock, stored so the next derive
	// is warm again. The read lock is dropped before the write lock is taken —
	// an RWMutex upgrade attempt would deadlock against itself.
	if err := func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.proj.valid {
			return nil // another cold derive won the race; nothing to do
		}
		return l.rebuildProjection()
	}(); err != nil {
		return nil, err
	}

	// The rebuild replayed l.events live under the write lock, so the stored
	// projection is current as of this lock's release; any later append folds
	// into it incrementally. Read it back through a fresh lock.
	l.mu.RLock()
	defer l.mu.RUnlock()
	result := make([]llm.Message, 0, len(l.proj.messages)+1)
	result = append(result, l.proj.messages...)
	if n := len(l.proj.pending); n > 0 {
		result = append(result, llm.Message{Role: llm.RoleUser, Content: l.proj.pending[:n:n]})
	}
	return result, nil
}

// SystemPrompt returns the most recently logged system prompt.
func (l *Log) SystemPrompt() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.lastSystemPrompt
}
