package bedrock

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Limits from each model's Amazon Bedrock model card, Claude included, and
// for Kimi K3, whose card has
// no output ceiling, the limit Bedrock states when asked for more.
// The Claude 5.5 and 5.6 models refuse a pinned temperature, so their capability says
// so and a caller that pins one for a repeatable answer sends none; the
// earlier models take one.
func TestCurrentClaudeRefusesPinnedSampling(t *testing.T) {
	for model, want := range map[string]bool{
		"global.anthropic.claude-opus-5-6": true,
		"us.anthropic.claude-opus-5-6":     true,
		"us.anthropic.claude-sonnet-5-6":   true,
		"us.anthropic.claude-opus-5-5":     true,
		"us.anthropic.claude-sonnet-5-5":   true,
		"us.anthropic.claude-haiku-5-5":    true,
		"us.anthropic.claude-sonnet-4-6":   false,
	} {
		got, ok := Capability(model)
		if !ok || got.RejectsSampling != want {
			t.Errorf("%s: ok=%v rejects_sampling=%v, want %v", model, ok, got.RejectsSampling, want)
		}
	}
}

func TestCatalogueLimitsAreTheModelCards(t *testing.T) {
	cases := []struct {
		model       string
		window, out int
	}{
		{"us.anthropic.claude-opus-5-6", 1_000_000, 128_000},
		{"global.anthropic.claude-opus-5-6", 1_000_000, 128_000},
		{"us.anthropic.claude-sonnet-5-6", 1_000_000, 128_000},
		{"global.anthropic.claude-sonnet-5-6", 1_000_000, 128_000},
		{"us.anthropic.claude-opus-5-5", 1_000_000, 128_000},
		{"us.anthropic.claude-sonnet-5-5", 1_000_000, 128_000},
		{"us.anthropic.claude-haiku-5-5", 1_000_000, 128_000},
		{"us.anthropic.claude-opus-4-6-v1", 1_000_000, 128_000},
		{"us.anthropic.claude-sonnet-4-6", 1_000_000, 64_000},
		{"us.anthropic.claude-haiku-4-5-20251001-v1:0", 200_000, 64_000},
		{"us.amazon.ergo-1.0", 1_000_000, 131_072},
		{"global.amazon.ergo-1.0", 1_000_000, 131_072},
		{"deepseek.v3.2", 164_000, 8_000},
		{"qwen.qwen3-coder-next", 256_000, 16_000},
		{"us.moonshotai.kimi-k3", 1_000_000, 128_000},
		{"us.openai.gpt-6.2-sol", 1_050_000, 128_000},
		{"us.openai.gpt-6-luna", 1_050_000, 128_000},
		{"us.openai.gpt-6.3-astra", 1_050_000, 130_000},
		{"global.openai.gpt-6.3-astra", 1_050_000, 130_000},
		{"us.xai.grok-4.7", 524_288, 524_288},
	}
	for _, c := range cases {
		got, ok := Capability(c.model)
		if !ok {
			t.Errorf("%s: no capability", c.model)
			continue
		}
		if got.ContextWindow != c.window || got.MaxOutputTokens != c.out {
			t.Errorf("%s: window %d output %d, want %d and %d", c.model, got.ContextWindow, got.MaxOutputTokens, c.window, c.out)
		}
		if got.Model != c.model {
			t.Errorf("%s: capability names %q", c.model, got.Model)
		}
	}
}

// Rates from the AWS Pricing API for us-east-1 at the regional rate, which a
// us. inference profile is billed: the global rate is lower, so metering at
// it under-counts every geographic call. Flex is priced only where AWS lists
// it; Claude on Bedrock lists none and refuses the flex tier. The Claude 5.6
// rows are from the AmazonBedrockFoundationModels price list for us-east-1
// published 2026-12-21.
func TestBedrockRatesAreTheRegionalPriceList(t *testing.T) {
	cases := []struct {
		model                 string
		input, output         int64
		flexInput, flexOutput int64
	}{
		{"us.anthropic.claude-opus-5-6", 4400, 22000, 0, 0},
		{"us.anthropic.claude-sonnet-5-6", 2200, 11000, 0, 0},
		{"us.anthropic.claude-opus-5-5", 4400, 22000, 0, 0},
		{"us.anthropic.claude-sonnet-5-5", 2200, 11000, 0, 0},
		{"us.anthropic.claude-haiku-5-5", 110, 550, 0, 0},
		{"us.anthropic.claude-opus-4-6-v1", 5500, 27500, 0, 0},
		{"us.anthropic.claude-sonnet-4-6", 3300, 16500, 0, 0},
		{"us.amazon.ergo-1.0", 1100, 3300, 1100, 3300},
		{"deepseek.v3.2", 620, 1850, 310, 925},
		{"qwen.qwen3-coder-next", 500, 1200, 250, 600},
		{"us.moonshotai.kimi-k3", 3300, 16500, 1650, 8250},
		{"us.openai.gpt-6.2-sol", 2200, 11000, 0, 0},
		{"us.openai.gpt-6-luna", 110, 550, 0, 0},
		{"us.openai.gpt-6.3-astra", 8800, 44000, 0, 0},
		{"us.xai.grok-4.7", 2200, 6600, 0, 0},
	}
	for _, c := range cases {
		p, ok := PriceOf(c.model)
		if !ok {
			t.Errorf("%s: not priced", c.model)
			continue
		}
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", c.model, err)
		}
		if p.Input != c.input || p.Output != c.output {
			t.Errorf("%s: standard %d/%d, want %d/%d", c.model, p.Input, p.Output, c.input, c.output)
		}
		flex, err := p.RatesForTier(llm.ServiceTierFlex, 1000)
		switch {
		case c.flexInput == 0 && err == nil:
			t.Errorf("%s: flex priced at %+v, but AWS lists no flex rate for it", c.model, flex)
		case c.flexInput != 0 && err != nil:
			t.Errorf("%s: flex not priced: %v", c.model, err)
		case c.flexInput != 0 && (flex.Input != c.flexInput || flex.Output != c.flexOutput):
			t.Errorf("%s: flex %d/%d, want %d/%d", c.model, flex.Input, flex.Output, c.flexInput, c.flexOutput)
		}
	}
	haiku, _ := PriceOf("us.anthropic.claude-haiku-5-5")
	if haiku.LongPromptAbove != 100_000 || haiku.LongRates.Input != 550 || haiku.LongRates.Output != 2750 {
		t.Errorf("Haiku 5.5 long-prompt pricing = above %d at %d/%d, want above 100000 at 550/2750",
			haiku.LongPromptAbove, haiku.LongRates.Input, haiku.LongRates.Output)
	}
	for model, want := range map[string][2]int64{"us.openai.gpt-6.2-sol": {4400, 16500}, "us.openai.gpt-6-luna": {220, 825}, "us.openai.gpt-6.3-astra": {17600, 66000}} {
		p, _ := PriceOf(model)
		if p.LongPromptAbove != 272_000 || p.LongRates.Input != want[0] || p.LongRates.Output != want[1] {
			t.Errorf("%s long-prompt pricing = above %d at %d/%d, want above 272000 at %d/%d",
				model, p.LongPromptAbove, p.LongRates.Input, p.LongRates.Output, want[0], want[1])
		}
	}
}

// InvokeModel's body schema is the model provider's own. Only anthropic.*
// models take the Anthropic Messages body; every other model was sent it on
// the standard tier and refused. Converse is the schema every model speaks.
func TestStandardTierSendsOtherProvidersThroughConverse(t *testing.T) {
	for _, c := range []struct {
		model, wantPath string
	}{
		{"deepseek.v3.2", "/model/deepseek.v3.2/converse-stream"},
		{"us.amazon.ergo-1.0", "/model/us.amazon.ergo-1.0/converse-stream"},
		{"us.anthropic.claude-haiku-5-5", "/model/us.anthropic.claude-haiku-5-5/invoke-with-response-stream"},
	} {
		var gotPath string
		var gotBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 16<<20)) // a request is a prompt; 16 MiB is past any this test sends
			_ = json.Unmarshal(raw, &gotBody)
			w.WriteHeader(http.StatusBadRequest)
		}))
		adapter := New(Config{
			Region: "us-east-1", Endpoint: srv.URL,
			AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret-example-key",
			HTTPClient: srv.Client(),
		}, nil)
		_, _ = adapter.Stream(context.Background(), llm.Request{
			Model:     c.model,
			MaxTokens: 100,
			Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		})
		srv.Close()
		if gotPath != c.wantPath {
			t.Errorf("%s: sent to %q, want %q", c.model, gotPath, c.wantPath)
		}
		if _, anthropicBody := gotBody["anthropic_version"]; anthropicBody != strings.Contains(c.model, "anthropic.") {
			t.Errorf("%s: anthropic_version in body = %v", c.model, anthropicBody)
		}
		if _, tier := gotBody["serviceTier"]; tier {
			t.Errorf("%s: a standard request named a service tier: %v", c.model, gotBody["serviceTier"])
		}
	}
}

// A flex request can wait in Bedrock's queue before the first header comes
// back, longer than the two minutes a hosted call is given by default. The
// header bound is the caller's to set, as it is for the other hosted adapters.
func TestHeaderTimeoutIsTheCallersToSet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"after the wait"}`))
	}))
	t.Cleanup(srv.Close)
	call := func(timeout time.Duration) error {
		adapter := New(Config{
			Region: "us-east-1", Endpoint: srv.URL,
			AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret-example-key",
			HTTPClient: srv.Client(), HeaderTimeout: timeout,
		}, nil)
		_, err := adapter.Stream(context.Background(), llm.Request{
			Model: "deepseek.v3.2", MaxTokens: 100,
			Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		})
		return err
	}
	if err := call(50 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "no response headers") {
		t.Fatalf("a 50ms header bound did not end a 300ms wait: %v", err)
	}
	if err := call(5 * time.Second); err == nil || strings.Contains(err.Error(), "no response headers") {
		t.Fatalf("a 5s header bound ended a 300ms wait: %v", err)
	}
}
