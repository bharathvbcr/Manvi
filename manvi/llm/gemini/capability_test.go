package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestWireContractMatchesTheCurrentAPI(t *testing.T) {
	if InteractionsPath != "/interactions" {
		t.Fatalf("path = %q; the current API is /v1beta/interactions", InteractionsPath)
	}
	if !strings.HasSuffix(DefaultBaseURL, "/v1beta") {
		t.Fatalf("base URL = %q", DefaultBaseURL)
	}
	// A bespoke header, not an Authorization bearer — the single easiest detail
	// to get wrong when porting an adapter from another provider.
	if APIKeyHeader != "x-goog-api-key" {
		t.Fatalf("auth header = %q", APIKeyHeader)
	}
	if StreamQuery != "alt=sse" {
		t.Fatalf("stream query = %q", StreamQuery)
	}
}

// TestNoRequestCanResumeAnEarlierInteraction is the invariant guard, and it
// replaces one that guarded the wrong thing.
//
// The old test asserted store == false, on the reasoning that server-side
// conversation state would break "the session log is the complete record of
// what the model saw". The goal was right and the mechanism was not: measured
// against the live endpoint, store=false makes every function_result a 400, so
// it did not buy statelessness -- it bought a provider that cannot use tools.
//
// What actually keeps the log complete is that this adapter sends the whole
// history every time and can never reference a stored interaction. That is
// enforced structurally: wireRequest has no previous_interaction_id field, so
// there is no value a caller could set. This test pins that absence, because a
// field added later would reintroduce the real hazard silently.
func TestNoRequestCanResumeAnEarlierInteraction(t *testing.T) {
	encoded, err := json.Marshal(wireRequest{Model: "gemini-3.7-flash"})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	for name := range fields {
		if strings.Contains(name, "previous") || strings.Contains(name, "interaction_id") {
			t.Fatalf("wireRequest carries %q: a request that can resume a stored "+
				"interaction means the session log is no longer everything the model read", name)
		}
	}
	if _, present := fields["store"]; !present {
		t.Error("store was omitted; the field must be sent explicitly, not left to a default " +
			"that may change")
	}
}

func TestStepEventVocabularyIsPresent(t *testing.T) {
	// The response is a timeline of steps, not candidates with nested parts.
	for _, event := range []string{EventStepStart, EventStepDelta, EventStepStop} {
		if !strings.HasPrefix(event, "step.") {
			t.Errorf("%q is not a step event", event)
		}
	}
	for _, event := range []string{EventInteractionCreated, EventInteractionCompleted, EventInteractionNeedsInput} {
		if !strings.HasPrefix(event, "interaction.") {
			t.Errorf("%q is not an interaction event", event)
		}
	}
	if DeltaText != "text" || DeltaArguments != "arguments" || DeltaThought != "thought" {
		t.Fatal("delta discriminators must match the documented values")
	}
	if DoneSentinel != "[DONE]" || EventDone != "done" {
		t.Fatal("done sentinel and event must match the documented interactions stream terminator")
	}
}

func TestToolWireDiscriminators(t *testing.T) {
	if TypeFunction != "function" || TypeFunctionCall != "function_call" || TypeFunctionResult != "function_result" {
		t.Fatal("tool discriminators must match the documented interactions shapes")
	}
}

func TestOnlyChatModelsAreServed(t *testing.T) {
	// Google publishes image, video, music, embedding, and robotics models on
	// the same index; naming one here must fail at assembly.
	for _, model := range []string{
		"gemini-3.1-flash-image", "veo-3.1-generate-preview",
		"gemini-embedding-001", "lyria-3-pro-preview",
	} {
		if _, ok := Capability(model); ok {
			t.Errorf("%s is not a text chat model", model)
		}
	}
	if _, ok := Capability("gemini-3.7-flash"); !ok {
		t.Fatal("gemini-3.7-flash must be served")
	}
}

func TestUndocumentedLimitsAreNotInvented(t *testing.T) {
	c, _ := Capability("gemini-3.7-flash")
	if c.ContextWindow != 0 || c.MaxOutputTokens != 0 {
		t.Fatalf("limits = %d/%d; the model index does not state them, and a "+
			"fabricated figure would gate requests the provider accepts",
			c.ContextWindow, c.MaxOutputTokens)
	}
}

func TestUnknownModelIsRefused(t *testing.T) {
	err := ValidateRequest(llm.Request{Model: "gemini-4-ultra"})
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("error = %v", err)
	}
}

// TestReplayabilityIsClaimedOnlyForTheSameModel replaces a test that asserted
// no replay path exists at all.
//
// That was true of thought *text*, which this stream never delivers, and false
// of the thing that actually has to travel: the thought signature that
// authorises sending a function_call back. Measured live, a replayed call
// without one is refused and with one is accepted — so claiming nothing is
// replayable made the adapter strip the only state it needed, and the model was
// left continuing from results for calls it could not see.
//
// A signature is minted by one model for one moment of its own reasoning, so it
// does not travel to a different model, and a cross-model handoff must still
// strip it and report the loss.
func TestReplayabilityIsClaimedOnlyForTheSameModel(t *testing.T) {
	if !ReplayableOn("gemini-3.7-flash", "gemini-3.7-flash") {
		t.Error("the same model cannot replay its own call signatures; every tool call would " +
			"be dropped from history and the model would not see what it had done")
	}
	for _, tc := range [][2]string{
		{"gemini-3.7-flash", "gemini-2.5-pro"},
		{"gemini-2.5-pro", "gemini-3.7-flash"},
		{"", "gemini-3.7-flash"},
		{"gemini-3.7-flash", ""},
	} {
		if ReplayableOn(tc[0], tc[1]) {
			t.Errorf("a signature was claimed replayable from %q to %q; it is minted for one "+
				"model's own reasoning", tc[0], tc[1])
		}
	}
}

func TestEveryModelHasValidPricesAndUnbilledRejections(t *testing.T) {
	adapter := New("", nil)
	if !adapter.AttemptGateSupported() {
		t.Fatal("gemini.Adapter must support the transport attempt gate")
	}
	for _, model := range Models() {
		p, ok := adapter.PriceOf(model)
		if !ok {
			t.Errorf("%s has no price entry", model)
			continue
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%s has invalid prices: %v", model, err)
		}
	}
	if _, ok := adapter.PriceOf("gemini-unknown"); ok {
		t.Error("unknown model must not be priced")
	}
	for status, want := range map[int]bool{
		400: true, 401: true, 402: true, 403: true, 404: true, 413: true, 429: true, 503: true,
		500: false, 504: false,
	} {
		if got := adapter.RejectionUnbilled(status); got != want {
			t.Errorf("RejectionUnbilled(%d) = %v, want %v", status, got, want)
		}
	}
}

// gemini-4-hydrogen is the model Vani triages with. Like 3.8-flash it must
// carry its stated limits, or budget.Provider cannot bound a reservation.
func TestGemini4HydrogenIsServedWithItsStatedLimits(t *testing.T) {
	c, ok := Capability("gemini-4-hydrogen")
	if !ok {
		t.Fatal("gemini-4-hydrogen is not served")
	}
	if c.ContextWindow != 1_048_576 || c.MaxOutputTokens != 65_536 {
		t.Fatalf("limits = %d/%d", c.ContextWindow, c.MaxOutputTokens)
	}
	if !c.SupportsTools || !c.SupportsReasoning {
		t.Fatalf("capabilities = %+v", c)
	}
	for _, effort := range []string{"", "low", "high"} {
		if err := ValidateRequest(llm.Request{Model: "gemini-4-hydrogen", Effort: effort}); err != nil {
			t.Fatalf("effort %q refused: %v", effort, err)
		}
	}
	// Carbon and Argon were not added: their pages were not read.
	if _, ok := Capability("gemini-4-carbon"); ok {
		t.Error("gemini-4-carbon is served without its limits having been read")
	}
}

// gemini-3.8-flash is the model Jarvis's campaign runs. It must be served, and
// its stated limits must be present, because budget.Provider refuses to meter a
// model whose limits it cannot read.
func TestGemini38FlashIsServedWithItsStatedLimits(t *testing.T) {
	c, ok := Capability("gemini-3.8-flash")
	if !ok {
		t.Fatal("gemini-3.8-flash is not served")
	}
	if c.ContextWindow != 1_048_576 || c.MaxOutputTokens != 65_536 {
		t.Fatalf("limits = %d/%d", c.ContextWindow, c.MaxOutputTokens)
	}
	if err := ValidateRequest(llm.Request{Model: "gemini-3.8-flash", Effort: "high"}); err != nil {
		t.Fatalf("a served effort level was refused: %v", err)
	}
}

// TestPublishedRates pins every Gemini price to Google AI Studio's model pages
// (read 2026-12-10) as {input, cache write, cache read, output} in $/MTok x 1000,
// and ensures only models with verified limits are priced.
func TestPublishedRates(t *testing.T) {
	wantRates := map[string][4]int64{
		"gemini-4-hydrogen": {1_500, 1_500, 75, 7_500},
		"gemini-3.8-flash":  {750, 750, 75, 3_750},
	}
	for model, want := range wantRates {
		p, ok := PriceOf(model)
		if !ok {
			t.Errorf("%s has no price", model)
			continue
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%s: invalid prices: %v", model, err)
		}
		if p.ReasoningInOutput {
			t.Errorf("%s: Interactions API reports total_thought_tokens separately from total_output_tokens", model)
		}
		if got := [4]int64{p.Input, p.CacheWrite, p.CacheRead, p.Output}; got != want {
			t.Errorf("%s rates = %v, want %v", model, got, want)
		}
	}
	for model := range prices {
		c, ok := Capability(model)
		if !ok {
			t.Errorf("%s is priced but not served", model)
			continue
		}
		if c.ContextWindow <= 0 || c.MaxOutputTokens <= 0 {
			t.Errorf("%s is priced but lacks verified limits (%d/%d)", model, c.ContextWindow, c.MaxOutputTokens)
		}
	}
	for _, model := range Models() {
		c, _ := Capability(model)
		_, priced := PriceOf(model)
		if (c.ContextWindow <= 0 || c.MaxOutputTokens <= 0) && priced {
			t.Errorf("%s has unverified limits but is priced", model)
		}
	}
	a := New("", nil)
	if got, ok := a.PriceOf("gemini-3.8-flash"); !ok || got.Input != 750 {
		t.Errorf("Adapter.PriceOf(gemini-3.8-flash) = %+v, %v", got, ok)
	}
	if _, ok := a.PriceOf("gemini-3.7-flash"); ok {
		t.Error("Adapter.PriceOf(gemini-3.7-flash) returned ok for unpriced model")
	}
}

func TestOnlyRefusalsOfTheRequestItselfAreUnbilled(t *testing.T) {
	a := New("", nil)
	for status, want := range map[int]bool{
		400: true, 401: true, 402: true, 403: true, 404: true, 413: true, 429: true,
		0: false, 200: false, 408: false, 409: false, 499: false,
		500: false, 501: false, 502: false, 503: false, 504: false, 529: false,
	} {
		if got := a.RejectionUnbilled(status); got != want {
			t.Errorf("RejectionUnbilled(%d) = %v, want %v", status, got, want)
		}
	}
}
