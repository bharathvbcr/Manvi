package ui

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func record(t *testing.T, typ session.Type, payload any) session.Event {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return session.Event{Seq: 1, Type: typ, Data: raw}
}

func TestProjectStreamsTextAndSuppressesTheAssembledMessage(t *testing.T) {
	// The chunks already rendered the response. Emitting the assembled message
	// as well would double every reply in the transcript.
	chunk := record(t, session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "hello"})
	got := Project(chunk)
	if len(got) != 1 || got[0].Kind != KindText || got[0].Text != "hello" {
		t.Fatalf("got %#v", got)
	}

	msg := record(t, session.AssistantMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
	})
	if got := Project(msg); len(got) != 0 {
		t.Fatalf("the assembled message projected to %#v", got)
	}
}

func TestProjectSeparatesReasoningFromText(t *testing.T) {
	got := Project(record(t, session.AssistantChunk,
		llm.Chunk{Kind: llm.ChunkReasoning, Text: "thinking"}))
	if len(got) != 1 || got[0].Kind != KindReasoning {
		t.Fatalf("got %#v", got)
	}
}

func TestProjectPreservesThinkingLifecycleChunks(t *testing.T) {
	for _, state := range []llm.ReasoningState{llm.ReasoningStarted, llm.ReasoningOmitted, llm.ReasoningRedacted} {
		got := Project(record(t, session.AssistantChunk,
			llm.Chunk{Kind: llm.ChunkReasoning, ReasoningState: state}))
		if len(got) != 1 || got[0].Kind != KindReasoning || got[0].Text != "" || got[0].ReasoningState != state {
			t.Fatalf("state %q: got %#v", state, got)
		}
	}
	// Plain empty reasoning chunks with no lifecycle state are still dropped.
	if got := Project(record(t, session.AssistantChunk, llm.Chunk{Kind: llm.ChunkReasoning})); len(got) != 0 {
		t.Fatalf("plain empty reasoning chunk projected to %#v, want nil", got)
	}
}

func TestProjectCarriesPolicyDenials(t *testing.T) {
	got := Project(record(t, session.PolicyDenied, session.DenialData{
		Tool: "devcouncil_write_file", Rule: "secret.path",
		Severity: "hard", Reason: "credential path",
	}))
	if len(got) != 1 {
		t.Fatalf("got %#v", got)
	}
	if got[0].Kind != KindPolicy || got[0].Rule != "secret.path" || got[0].Severity != "hard" {
		t.Fatalf("got %#v", got[0])
	}
}

func TestProjectRendersAGrantAsAQualifiedAllowNeverABareSuccess(t *testing.T) {
	// A face that showed the cleared operation without the grant that cleared
	// it would report an override as a clean pass.
	got := Project(record(t, session.GrantApplied, session.GrantData{
		GrantID: "GRANT-3", GrantedBy: "human", Rule: "scope.unplanned",
		Target: "src/helper.go", Reason: "the plan omitted it",
	}))
	if len(got) != 1 {
		t.Fatalf("got %#v", got)
	}
	e := got[0]
	if e.GrantID != "GRANT-3" || e.GrantedBy != "human" || e.Rule != "scope.unplanned" {
		t.Fatalf("the grant did not travel with the event: %#v", e)
	}
	if !e.Qualified() {
		t.Fatal("a granted allow did not report as qualified")
	}
}

func TestProjectReportsDroppedProvenanceAsADegradedCheck(t *testing.T) {
	// Provider state that could not be replayed is history the next call does
	// not have — a fact about the run's fidelity, not a log line.
	for _, drop := range []llm.Drop{
		// A genuine crossing.
		{Blocks: []string{"reasoning"}, FromProvider: "anthropic", FromModel: "a",
			ToProvider: "gemini", ToModel: "b"},
		// And one whose provenance nobody recorded: unnamed is not the same as
		// same, and must take the louder reading.
		{Blocks: []string{"reasoning"}},
	} {
		got := Project(record(t, session.ProvenanceDropped, session.DropData{
			Drops: []llm.Drop{drop},
		}))
		if len(got) != 1 {
			t.Fatalf("got %#v", got)
		}
		if len(got[0].Degraded) != 1 {
			t.Fatalf("the drop was not reported as degraded: %#v", got[0])
		}
		if !got[0].Qualified() {
			t.Fatal("a lossy handoff did not report as qualified")
		}
	}
}

// TestAModelThatCannotReplayItsOwnReasoningIsNotADegradedHandoff.
//
// gemini's adapter reports no reasoning as replayable at all — its only
// mechanism for carrying thought across turns is server-side conversation
// state, which this harness deliberately opts out of so the session log stays
// the complete record. The consequence is that every step of every
// reasoning-enabled run drops reasoning, and every one of them was being
// reported as a degraded check in a lossy handoff.
//
// Nothing was handed off, and marking it degraded made the one signal that is
// supposed to mean "look at this" fire on 100% of steps. It is still reported,
// because the next call genuinely does not carry that reasoning — as a notice,
// which is what a standing property of a provider is.
func TestAModelThatCannotReplayItsOwnReasoningIsNotADegradedHandoff(t *testing.T) {
	got := Project(record(t, session.ProvenanceDropped, session.DropData{
		Drops: []llm.Drop{{
			Blocks:       []string{"reasoning"},
			FromProvider: "gemini", FromModel: "gemini-3.7-flash",
			ToProvider: "gemini", ToModel: "gemini-3.7-flash",
		}},
	}))
	if len(got) != 1 {
		t.Fatalf("got %#v", got)
	}
	if len(got[0].Degraded) != 0 {
		t.Errorf("a provider that cannot replay its own reasoning was reported as a degraded "+
			"handoff: %#v", got[0])
	}
	if !strings.Contains(got[0].Text, "gemini/gemini-3.7-flash") {
		t.Errorf("the notice does not name the model it is about: %q", got[0].Text)
	}
	if strings.Contains(got[0].Text, "handoff") {
		t.Errorf("the notice calls a same-model drop a handoff: %q", got[0].Text)
	}
}

func TestProjectSurfacesAMalformedRecordRatherThanSkippingIt(t *testing.T) {
	// A record that cannot be read is a hole in the evidence trail. Dropping it
	// silently shows a transcript that looks complete.
	bad := session.Event{Seq: 9, Type: session.ToolResult, Data: json.RawMessage(`{"text":`)}
	got := Project(bad)
	if len(got) != 1 || got[0].Kind != KindError {
		t.Fatalf("got %#v", got)
	}
	if !strings.Contains(got[0].Text, "could not be decoded") {
		t.Fatalf("got %q", got[0].Text)
	}
}

// TestProjectCoversTheRecordsHeadlessCallersNeverSaw is one case per record
// type that used to project to nothing, so `manvi run --json` never carried it.
func TestProjectCoversTheRecordsHeadlessCallersNeverSaw(t *testing.T) {
	cases := []struct {
		name    string
		typ     session.Type
		payload any
		kind    Kind
		check   func(t *testing.T, e Event)
	}{
		{"step end", session.StepEnd, session.StepEndData{
			Usage:       llm.Usage{InputTokens: 10, OutputTokens: 2, ReasoningTokens: 3, CacheReadTokens: 4, CacheWriteTokens: 5},
			CostNanoUSD: 77, Priced: true,
		}, KindStepUsage, func(t *testing.T, e Event) {
			if e.InputTokens != 10 || e.OutputTokens != 2 || e.ReasoningTokens != 3 ||
				e.CacheReadTokens != 4 || e.CacheWriteTokens != 5 || e.CostNanoUSD != 77 || e.UnpricedSteps != 0 {
				t.Errorf("step usage = %+v", e)
			}
		}},
		{"unpriced step end", session.StepEnd, session.StepEndData{
			Usage: llm.Usage{InputTokens: 1},
		}, KindStepUsage, func(t *testing.T, e Event) {
			if e.UnpricedSteps != 1 || e.CostNanoUSD != 0 {
				t.Errorf("an unpriced step reads as %+v", e)
			}
		}},
		{"verify passed", session.VerifyReport, session.VerifyReportData{
			Verdict: "passed", Source: "command", Paths: []string{"a.go"},
			Findings: []string{"ok"}, Degraded: []string{"lint"}, Bounce: 2,
		}, KindVerifyReport, func(t *testing.T, e Event) {
			if e.Verdict != "passed" || e.Source != "command" || len(e.Paths) != 1 ||
				len(e.Findings) != 1 || len(e.Degraded) != 1 || e.Bounce != 2 {
				t.Errorf("verify report = %+v", e)
			}
		}},
		{"prompt assembled", session.PromptAssembled, session.PromptAssembledData{
			Included: []string{"identity"}, Dropped: []string{"x: over budget"},
			Tokens: 9, Budget: 100, Digest: "abc",
		}, KindDiagnostic, func(t *testing.T, e Event) { wantData(t, e, "system/prompt_assembled", "abc") }},
		{"compaction", session.ToolResultCompacted, session.CompactionData{
			ToolCallID: "c1", Text: "SHORT-FORM", FromBytes: 900, ToBytes: 90,
		}, KindDiagnostic, func(t *testing.T, e Event) {
			wantData(t, e, "context/tool_result_compacted", "900")
			// The compacted text is the tool result's own and already on the
			// wire as tool.result; repeating it would double the largest field.
			if strings.Contains(string(e.Data), "SHORT-FORM") {
				t.Errorf("compaction diagnostic repeats the result text: %s", e.Data)
			}
		}},
		{"overflow", session.ContextOverflow, session.OverflowData{
			EstimatedTokens: 5000, Threshold: 4000, ContextWindow: 4096,
		}, KindDiagnostic, func(t *testing.T, e Event) { wantData(t, e, "context/overflow", "5000") }},
		{"malformed call", session.MalformedToolCall, session.MalformedCallData{
			ToolCallID: "c1", Tool: "write", Reason: "cut off",
		}, KindDiagnostic, func(t *testing.T, e Event) { wantData(t, e, "tool/malformed", "cut off") }},
		{"decoding", session.DecodingCompensated, session.DecodingData{
			FallbackFormat: "xml", PrefillDisproved: true,
		}, KindDiagnostic, func(t *testing.T, e Event) { wantData(t, e, "llm/decoding_compensated", "xml") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Project(record(t, tc.typ, tc.payload))
			wantLen := 1
			if tc.typ == session.ToolResultCompacted || tc.typ == session.ContextOverflow {
				wantLen = 2
			}
			if len(got) != wantLen {
				t.Fatalf("projected %d events, want %d: %#v", len(got), wantLen, got)
			}
			if got[0].Kind != tc.kind {
				t.Fatalf("kind = %q, want %q", got[0].Kind, tc.kind)
			}
			tc.check(t, got[0])
			if wantLen == 2 {
				if got[1].Kind != KindStatus || got[1].Phase != "compacting" {
					t.Errorf("second projected event = %+v, want KindStatus phase=compacting", got[1])
				}
			}
		})
	}
}

func wantData(t *testing.T, e Event, typ, contains string) {
	t.Helper()
	if e.Type != typ {
		t.Errorf("type = %q, want %q", e.Type, typ)
	}
	if !json.Valid(e.Data) || !strings.Contains(string(e.Data), contains) {
		t.Errorf("data = %s, want valid JSON containing %q", e.Data, contains)
	}
}

// A record the projection newly reads and cannot decode is an error on the
// wire, as every other malformed record is, not a silent gap.
func TestMalformedObservabilityRecordsProjectToAnError(t *testing.T) {
	for _, typ := range []session.Type{
		session.StepEnd, session.VerifyReport, session.PromptAssembled,
		session.ToolActivated, session.ToolDeactivated,
		session.ToolResultCompacted, session.ContextOverflow,
		session.MalformedToolCall, session.MalformedRecovery, session.DecodingCompensated,
	} {
		got := Project(session.Event{Seq: 3, Type: typ, Data: json.RawMessage(`{"nope":`)})
		if len(got) != 1 || got[0].Kind != KindError {
			t.Errorf("%s with a truncated payload projected to %#v, want one error", typ, got)
		}
	}
}

// Logs written before step/end carried a payload hold it with no data at all.
// That is a step whose usage was not recorded, not a malformed record.
func TestAStepEndWithNoPayloadProjectsToNothing(t *testing.T) {
	if got := Project(session.Event{Seq: 1, Type: session.StepEnd}); len(got) != 0 {
		t.Fatalf("an old step/end projected to %#v", got)
	}
}

// A step that ended without a response is not an unpriced one: counting it
// would overstate Outcome.UnpricedSteps, so it carries its own marker instead.
func TestAStepWithNoResponseIsNotCountedUnpriced(t *testing.T) {
	got := Project(record(t, session.StepEnd, session.StepEndData{NoResponse: true}))
	if len(got) != 1 || got[0].Kind != KindStepUsage {
		t.Fatalf("got %#v", got)
	}
	if !got[0].NoResponse || got[0].UnpricedSteps != 0 {
		t.Errorf("no-response step = %+v, want no_response set and unpriced_steps 0", got[0])
	}
}

// Whatever the producer did, a diagnostic payload over the cap is replaced by
// its size and the event says so.
func TestAnOversizeDiagnosticPayloadIsWithheldAndSaysSo(t *testing.T) {
	huge := strings.Repeat("A", 4<<20)
	got := Project(record(t, session.MalformedToolCall, session.MalformedCallData{Tool: huge, Reason: "x"}))
	if len(got) != 1 || got[0].Kind != KindDiagnostic {
		t.Fatalf("got %d events", len(got))
	}
	if len(got[0].Data) > maxDiagnosticData || !json.Valid(got[0].Data) {
		t.Errorf("data is %d bytes, valid=%v", len(got[0].Data), json.Valid(got[0].Data))
	}
	if !strings.Contains(got[0].Text, "withheld") || !strings.Contains(string(got[0].Data), "truncated_bytes") {
		t.Errorf("the cut is not stated: text %q data %s", got[0].Text, got[0].Data)
	}
}

func TestProjectSinkFeedsASink(t *testing.T) {
	var seen []Event
	fn := ProjectSink(SinkFunc(func(e Event) { seen = append(seen, e) }))
	fn(record(t, session.ToolCall, session.ToolCallData{Name: "devcouncil_read_file"}))
	fn(record(t, session.StepStart, nil))
	if len(seen) != 1 || seen[0].Tool != "devcouncil_read_file" {
		t.Fatalf("got %#v", seen)
	}
}

func TestLogObserverRendersWhatTheModelSaw(t *testing.T) {
	// The bridge: the loop writes to the log because it must, and the face
	// reads what the log recorded — so the two cannot disagree.
	log := session.NewLog()
	var seen []Event
	log.Observe(ProjectSink(SinkFunc(func(e Event) { seen = append(seen, e) })))

	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("observer saw %d events: %#v", len(seen), seen)
	}
	if seen[0].Kind != KindTurnStart || seen[1].Kind != KindText {
		t.Fatalf("got %#v", seen)
	}
}

func TestProjectCarriesCallIDAndOmitsWhenEmpty(t *testing.T) {
	cases := []struct {
		name    string
		typ     session.Type
		payload any
		wantID  string
	}{
		{
			name:    "tool call",
			typ:     session.ToolCall,
			payload: session.ToolCallData{ID: "call-1", Name: "devcouncil_read_file"},
			wantID:  "call-1",
		},
		{
			name:    "tool result",
			typ:     session.ToolResult,
			payload: session.ToolResultData{ToolCallID: "call-1", Text: "ok"},
			wantID:  "call-1",
		},
		{
			name:    "policy denied",
			typ:     session.PolicyDenied,
			payload: session.DenialData{ToolCallID: "call-2", Tool: "devcouncil_write_file", Rule: "secret.path", Severity: "hard", Reason: "blocked"},
			wantID:  "call-2",
		},
		{
			name:    "policy qualified",
			typ:     session.PolicyQualified,
			payload: session.QualificationData{ToolCallID: "call-3", Tool: "devcouncil_write_file", Rule: "scope.unplanned", Severity: "soft", Reason: "allowed", Demoted: "posture=relaxed"},
			wantID:  "call-3",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Project(record(t, tc.typ, tc.payload))
			if len(got) != 1 {
				t.Fatalf("got %d events, want 1", len(got))
			}
			if got[0].CallID != tc.wantID {
				t.Fatalf("CallID = %q, want %q", got[0].CallID, tc.wantID)
			}
			raw, err := json.Marshal(got[0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"call_id":"`+tc.wantID+`"`) {
				t.Fatalf("marshaled JSON %s missing call_id", raw)
			}
		})
	}

	// Empty CallID must be omitted from JSON for backwards compatibility.
	empty := Project(record(t, session.ToolCall, session.ToolCallData{Name: "devcouncil_read_file"}))
	if len(empty) != 1 || empty[0].CallID != "" {
		t.Fatalf("got %#v", empty)
	}
	raw, err := json.Marshal(empty[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "call_id") {
		t.Fatalf("marshaled JSON %s unexpectedly contains call_id when empty", raw)
	}
}

func TestStepEndProjectsSettledChargeAndAttribution(t *testing.T) {
	got := Project(record(t, session.StepEnd, session.StepEndData{
		Usage: llm.Usage{
			InputTokens:        120_000,
			OutputTokens:       4_000,
			CacheReadTokens:    30_000,
			CacheWriteTokens:   10_000,
			WebSearchRequests:  2,
			SettledCostNanoUSD: 77_750_000,
			PricingSource:      "manvi_budget",
			TaskID:             "task-42",
		},
		CostNanoUSD:        77_750_000,
		SettledCostNanoUSD: 77_750_000,
		PricingSource:      "manvi_budget",
		WebSearchRequests:  2,
		TaskID:             "task-42",
		Priced:             true,
	}))
	if len(got) != 1 || got[0].Kind != KindStepUsage {
		t.Fatalf("got %#v", got)
	}
	ev := got[0]
	if ev.SettledCostNanoUSD != 77_750_000 || ev.PricingSource != "manvi_budget" ||
		ev.WebSearchRequests != 2 || ev.TaskID != "task-42" || ev.UnpricedSteps != 0 {
		t.Fatalf("projected step usage = %+v, want settled=77750000 source=manvi_budget searches=2 task=task-42", ev)
	}
}

func TestStepEndProjectsPrefillAndThroughputTelemetry(t *testing.T) {
	got := Project(record(t, session.StepEnd, session.StepEndData{
		Usage: llm.Usage{
			InputTokens:           14_738,
			OutputTokens:          42,
			CacheReadTokens:       14_722,
			PromptEvalMS:          1_480.5,
			PromptTokensPerSecond: 122.6,
			OutputTokensPerSecond: 25.87,
		},
	}))
	if len(got) != 1 || got[0].Kind != KindStepUsage {
		t.Fatalf("got %#v", got)
	}
	raw, err := json.Marshal(got[0])
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]float64{
		"cache_read_tokens":        14_722,
		"prompt_eval_ms":           1_480.5,
		"prompt_tokens_per_second": 122.6,
		"output_tokens_per_second": 25.87,
	} {
		v, ok := wire[key].(float64)
		if !ok || v != want {
			t.Errorf("wire[%q] = %#v, want %v (full=%s)", key, wire[key], want, raw)
		}
	}

	// Unreported (zero) and negative timings must be omitted via omitempty.
	empty := Project(record(t, session.StepEnd, session.StepEndData{
		Usage: llm.Usage{
			InputTokens:           100,
			OutputTokens:          10,
			PromptEvalMS:          0,
			PromptTokensPerSecond: -5,
			OutputTokensPerSecond: 0,
		},
	}))
	if len(empty) != 1 || empty[0].Kind != KindStepUsage {
		t.Fatalf("empty got %#v", empty)
	}
	emptyRaw, err := json.Marshal(empty[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"cache_read_tokens", "prompt_eval_ms", "prompt_tokens_per_second", "output_tokens_per_second"} {
		if strings.Contains(string(emptyRaw), key) {
			t.Errorf("empty step.usage unexpectedly serialized %q: %s", key, emptyRaw)
		}
	}
	if finitePositive(math.NaN()) != 0 || finitePositive(math.Inf(1)) != 0 || finitePositive(math.Inf(-1)) != 0 {
		t.Error("finitePositive must reject NaN and Inf")
	}
}

func TestProjectSuppressesHarnessAssistantPlaceholders(t *testing.T) {
	placeholder := record(t, session.AssistantMessage, session.MessageData{
		Origin: session.OriginHarness,
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "[malformed tool call: write_file]"}},
		},
	})
	if got := Project(placeholder); len(got) != 0 {
		t.Fatalf("harness assistant placeholder projected to %#v, want nil so transcripts do not duplicate malformed notices", got)
	}

	malformed := Project(record(t, session.MalformedToolCall, session.MalformedCallData{
		ToolCallID: "c1", Tool: "write_file", Reason: "truncated json",
	}))
	if len(malformed) != 1 || malformed[0].Kind != KindDiagnostic {
		t.Fatalf("MalformedToolCall projected to %#v, want single diagnostic", malformed)
	}

	bad := session.Event{Seq: 2, Type: session.AssistantMessage, Data: json.RawMessage(`{"origin":`)}
	if got := Project(bad); len(got) != 1 || got[0].Kind != KindError {
		t.Fatalf("corrupt AssistantMessage projected to %#v, want single KindError", got)
	}
}

func TestProjectStreamRetriedNotice(t *testing.T) {
	ev := record(t, session.StreamRetried, session.StreamRetryData{
		Step:        2,
		Attempt:     1,
		Of:          2,
		TurnAttempt: 1,
		TurnOf:      4,
		Reason:      "stream stalled between tokens after 2m0s",
		DelayMS:     500,
	})
	got := Project(ev)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1 (%#v)", len(got), got)
	}
	if got[0].Kind != KindNotice {
		t.Fatalf("Kind = %q, want %q", got[0].Kind, KindNotice)
	}
	if !strings.Contains(got[0].Text, "discarded partial output") || !strings.Contains(got[0].Text, "1 of 2") {
		t.Errorf("unexpected notice text: %q", got[0].Text)
	}
	if len(got[0].Degraded) == 0 || !got[0].Qualified() {
		t.Errorf("stream retry notice should be marked degraded: %#v", got[0])
	}
	if !got[0].DiscardsPartial {
		t.Errorf("stream retry notice should set DiscardsPartial=true: %#v", got[0])
	}

	bad := session.Event{Seq: 3, Type: session.StreamRetried, Data: json.RawMessage(`{"step":`)}
	if got := Project(bad); len(got) != 1 || got[0].Kind != KindError {
		t.Fatalf("corrupt StreamRetried projected to %#v, want single KindError", got)
	}
}

func TestProjectPopulatesQualificationKindAndOmitemptyJSON(t *testing.T) {
	cases := []struct {
		name string
		ev   session.Event
		want QualificationKind
	}{
		{
			name: "legacy yolo demoted hard syntax-opacity",
			ev: record(t, session.PolicyQualified, session.QualificationData{
				ToolCallID: "c1",
				Tool:       "devcouncil_exec_command",
				Rule:       "command.heredoc",
				Severity:   "hard",
				Reason:     "heredoc body",
				Demoted:    "policy.hard_rules=false (harness.posture=yolo)",
				Degraded:   []string{"policy.hard_rules.disabled"},
			}),
			want: QualificationHardRule,
		},
		{
			name: "legacy mode the user chose",
			ev: record(t, session.PolicyQualified, session.QualificationData{
				ToolCallID: "c2",
				Tool:       "devcouncil_read_file",
				Severity:   "soft",
				Demoted:    "policy.command.mode=advisory (harness.posture=dev/env)",
			}),
			want: QualificationPosture,
		},
		{
			name: "legacy widened scope",
			ev: record(t, session.PolicyQualified, session.QualificationData{
				ToolCallID: "c3",
				Tool:       "devcouncil_write_file",
				Rule:       "scope.unplanned",
				Severity:   "soft",
				Widened:    "internal/helper.go",
			}),
			want: QualificationGrant,
		},
		{
			name: "unexpected degraded check alongside yolo marker",
			ev: record(t, session.PolicyQualified, session.QualificationData{
				ToolCallID: "c4",
				Tool:       "devcouncil_verify_task",
				Rule:       "verify.check",
				Severity:   "soft",
				Demoted:    "policy.hard_rules=false (harness.posture=yolo)",
				Degraded:   []string{"policy.hard_rules.disabled", "secret_scan"},
			}),
			want: QualificationDegraded,
		},
		{
			name: "explicit grant applied event",
			ev: record(t, session.GrantApplied, session.GrantData{
				GrantID:   "G-1",
				GrantedBy: "human",
				Rule:      "scope.unplanned",
				Target:    "devcouncil_write_file",
			}),
			want: QualificationGrant,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Project(tc.ev)
			if len(got) != 1 {
				t.Fatalf("got %d events, want 1", len(got))
			}
			if got[0].QualificationKind != tc.want {
				t.Fatalf("QualificationKind = %q, want %q", got[0].QualificationKind, tc.want)
			}
			raw, err := json.Marshal(got[0])
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(raw), `"qualification_kind":"`+string(tc.want)+`"`) {
				t.Fatalf("marshaled event missing qualification_kind %q: %s", tc.want, raw)
			}
		})
	}

	// Unqualified event must omit qualification_kind from JSON (additive omitempty).
	plain, err := json.Marshal(Event{Kind: KindText, Text: "hello"})
	if err != nil {
		t.Fatalf("marshal plain event: %v", err)
	}
	if strings.Contains(string(plain), "qualification_kind") {
		t.Fatalf("unqualified event should omit qualification_kind: %s", plain)
	}
}
