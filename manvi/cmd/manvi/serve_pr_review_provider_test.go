package main

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// TestPRReviewProviderUnsetIsBedrockWhateverTheDefaultProvider pins the
// default-off ruling: with MANVI_PR_REVIEW_PROVIDER unset (or bedrock), the
// factory hands work.review.pr no provider, so it builds Bedrock exactly as
// it does with no factory, even when `manvi use` chose another provider.
func TestPRReviewProviderUnsetIsBedrockWhateverTheDefaultProvider(t *testing.T) {
	t.Setenv(flags.EnvKey(flags.LLMDefaultProvider), "anthropic")
	reg := newTestRegistry(t)
	for _, value := range []string{"", "  ", "bedrock", "BEDROCK"} {
		t.Setenv("MANVI_PR_REVIEW_PROVIDER", value)
		provider, model, err := prReviewProviderFactory(reg, nil)(context.Background())
		if err != nil || provider != nil || model != "" {
			t.Fatalf("MANVI_PR_REVIEW_PROVIDER=%q with llm.default_provider=anthropic: got (%v, %q, %v), want the built-in Bedrock path (nil, \"\", nil)",
				value, provider, model, err)
		}
	}
}

// TestPRReviewProviderOutsideTheAllowlistIsRefused: only bedrock, anthropic
// and local may receive a pull request.
func TestPRReviewProviderOutsideTheAllowlistIsRefused(t *testing.T) {
	reg := newTestRegistry(t)
	for _, value := range []string{"xai", "gemini", "openai", "labs-vm", "anthropic,local", "local "} {
		t.Setenv("MANVI_PR_REVIEW_PROVIDER", value)
		if value == "local " {
			// Surrounding space is trimmed; this one is allowed.
			if _, err := prReviewProviderChoice(value); err != nil {
				t.Fatalf("prReviewProviderChoice(%q) = %v, want accepted", value, err)
			}
			continue
		}
		_, _, err := prReviewProviderFactory(reg, nil)(context.Background())
		if !errors.Is(err, serve.ErrPRReviewProviderNotAllowed) {
			t.Fatalf("MANVI_PR_REVIEW_PROVIDER=%q: err = %v, want serve.ErrPRReviewProviderNotAllowed", value, err)
		}
	}
	for _, value := range []string{"anthropic", "Local"} {
		if _, err := prReviewProviderChoice(value); err != nil {
			t.Fatalf("prReviewProviderChoice(%q) = %v, want accepted", value, err)
		}
	}
}
