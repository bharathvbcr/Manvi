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

// TestPRReviewRedactionConfigFailsClosedForNonLocalProviders verifies that
// manvi serve defaults RequireRedactBinary to true for non-local providers
// (unset/bedrock/anthropic) and only relaxes it for local-only providers or
// when MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION is explicitly enabled.
func TestPRReviewRedactionConfigFailsClosedForNonLocalProviders(t *testing.T) {
	for _, provider := range []string{"", "bedrock", "BEDROCK", "anthropic"} {
		req, allow := prReviewRedactionConfig(provider, "")
		if !req || allow {
			t.Errorf("provider=%q allowBuiltin=\"\": got (require=%v, allow=%v), want (true, false)", provider, req, allow)
		}
	}

	req, allow := prReviewRedactionConfig("local", "")
	if req || allow {
		t.Errorf("provider=local allowBuiltin=\"\": got (require=%v, allow=%v), want (false, false)", req, allow)
	}

	for _, optIn := range []string{"1", "true", "TRUE", "yes"} {
		req, allow := prReviewRedactionConfig("bedrock", optIn)
		if req || !allow {
			t.Errorf("provider=bedrock allowBuiltin=%q: got (require=%v, allow=%v), want (false, true)", optIn, req, allow)
		}
	}
}
