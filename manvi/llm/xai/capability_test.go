package xai

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func req(model string) llm.Request {
	return llm.Request{Model: model}
}

func TestEndpointAndSentinelMatchTheDocumentedWire(t *testing.T) {
	if DefaultBaseURL != "https://api.x.ai/v1" {
		t.Fatalf("base URL = %q", DefaultBaseURL)
	}
	if ChatCompletionsPath != "/chat/completions" {
		t.Fatalf("path = %q", ChatCompletionsPath)
	}
	if DoneSentinel != "[DONE]" {
		t.Fatalf("sentinel = %q; the OpenAI-compatible stream ends on [DONE]", DoneSentinel)
	}
}

// TestReasoningIsPerModelNotFamilyWide is the trap in an OpenAI-compatible API:
// the request shape is uniform, the accepted parameters are not.
func TestReasoningIsPerModelNotFamilyWide(t *testing.T) {
	reasoning, ok := Capability("grok-4.3")
	if !ok || !reasoning.SupportsReasoning {
		t.Fatal("grok-4.3 is documented as supporting reasoning_effort")
	}
	plain, ok := Capability("grok-4.6")
	if !ok {
		t.Fatal("grok-4.6 must be in the catalogue")
	}
	if plain.SupportsReasoning {
		t.Fatal("reasoning_effort must not be assumed family-wide")
	}

	r := req("grok-4.6")
	r.Effort = EffortHigh
	if err := ValidateRequest(r); err == nil {
		t.Fatal("an effort on a model without reasoning must fail at assembly")
	}
}

func TestUndocumentedOutputCapIsNotInvented(t *testing.T) {
	c, _ := Capability("grok-4.6")
	if c.MaxOutputTokens != 0 {
		t.Fatalf("MaxOutputTokens = %d; xAI does not document one, and a fabricated cap "+
			"would reject requests the provider accepts", c.MaxOutputTokens)
	}
	// "Not stated" must therefore not enforce.
	r := req("grok-4.6")
	r.MaxTokens = 1 << 20
	if err := ValidateRequest(r); err != nil {
		t.Fatalf("an undocumented cap must not gate: %v", err)
	}
}

func TestContextWindowsAreNotFlattened(t *testing.T) {
	for model, want := range map[string]int{
		"grok-4.6":       500_000,
		"grok-4.3":       1_000_000,
		"grok-build-0.1": 256_000,
	} {
		c, ok := Capability(model)
		if !ok {
			t.Fatalf("%s missing from the catalogue", model)
		}
		if c.ContextWindow != want {
			t.Errorf("%s context = %d, want %d", model, c.ContextWindow, want)
		}
	}
}

func TestNonChatModelsAreNotServed(t *testing.T) {
	// xAI publishes image and video models; this adapter drives chat
	// completions, so naming one must fail at assembly.
	for _, model := range []string{"grok-imagine-image", "grok-imagine-video"} {
		if _, ok := Capability(model); ok {
			t.Errorf("%s is not a chat-completions model", model)
		}
	}
}

func TestUnknownModelIsRefused(t *testing.T) {
	err := ValidateRequest(req("grok-9"))
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("error = %v", err)
	}
}

func TestReplayabilityIsClaimedOnlyWhenDocumented(t *testing.T) {
	if ReplayableOn("grok-4.6", "grok-4.6") {
		t.Fatal("xAI documents no cross-turn reasoning replay; claiming it would " +
			"produce silent quality loss instead of a reported drop")
	}
}

func TestPricedModelsValidateAndTierAt200k(t *testing.T) {
	for _, model := range []string{
		"grok-4.6",
		"grok-4.5",
		"grok-4.3",
		"grok-4.20-0309-reasoning",
		"grok-4.20-0309-non-reasoning",
	} {
		p, ok := PriceOf(model)
		if !ok {
			t.Fatalf("%s missing from price table", model)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("%s price table invalid: %v", model, err)
		}
		if p.ReasoningInOutput {
			t.Errorf("%s sets ReasoningInOutput=true, but xAI reports reasoning_tokens separately from completion_tokens", model)
		}
		c, ok := Capability(model)
		if !ok || c.ContextWindow <= 0 {
			t.Fatalf("%s is priced but lacks positive ContextWindow: %+v", model, c)
		}
	}
	if _, ok := PriceOf("grok-build-0.1"); ok {
		t.Error("grok-build-0.1 is absent from current xAI pricing docs and should remain unpriced")
	}
	// Verify long-context step-up at exactly 200,000 prompt tokens.
	p, _ := PriceOf("grok-4.6")
	under, err := p.Charge(llm.Usage{InputTokens: 199_999, OutputTokens: 1})
	if err != nil {
		t.Fatal(err)
	}
	at, err := p.Charge(llm.Usage{InputTokens: 200_000, OutputTokens: 1})
	if err != nil {
		t.Fatal(err)
	}
	if under != 199_999*2_000+6_000 {
		t.Errorf("under 200k charge = %d", under)
	}
	if at != 200_000*4_000+12_000 {
		t.Errorf("at 200k charge = %d", at)
	}
}

func TestAdapterBudgetContracts(t *testing.T) {
	a := New("", nil)
	if !a.AttemptGateSupported() {
		t.Fatal("xai.Adapter must declare AttemptGateSupported() == true")
	}
	if got := a.AppliedMaxTokens(llm.Request{Model: "grok-4.6"}); got != DefaultMaxTokens {
		t.Fatalf("AppliedMaxTokens(default) = %d, want %d", got, DefaultMaxTokens)
	}
	if got := a.AppliedMaxTokens(llm.Request{Model: "grok-4.6", MaxTokens: 1234}); got != 1234 {
		t.Fatalf("AppliedMaxTokens(explicit) = %d, want 1234", got)
	}
	for _, status := range []int{400, 401, 402, 403, 404, 405, 413, 415, 422, 429} {
		if !a.RejectionUnbilled(status) {
			t.Errorf("status %d should be marked unbilled", status)
		}
	}
	for _, status := range []int{200, 500, 502, 503, 504} {
		if a.RejectionUnbilled(status) {
			t.Errorf("status %d must fail closed (billed/uncertain)", status)
		}
	}
}
