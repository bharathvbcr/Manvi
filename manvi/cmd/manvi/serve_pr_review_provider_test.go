package main

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// TestPRReviewProviderPrecedenceAndBedrockDefault verifies that explicit
// MANVI_PR_REVIEW_PROVIDER=bedrock overrides MANVI_LLM_PROVIDER_DEFAULT, and
// that blank MANVI_PR_REVIEW_PROVIDER + blank MANVI_LLM_PROVIDER_DEFAULT
// defaults to the built-in Bedrock path (nil, "", nil).
func TestPRReviewProviderPrecedenceAndBedrockDefault(t *testing.T) {
	reg := newTestRegistry(t)
	t.Setenv(flags.EnvKey(flags.LLMDefaultProvider), "anthropic")
	for _, value := range []string{"bedrock", "BEDROCK"} {
		t.Setenv("MANVI_PR_REVIEW_PROVIDER", value)
		provider, model, err := prReviewProviderFactory(reg, nil)(context.Background())
		if err != nil || provider != nil || model != "" {
			t.Fatalf("MANVI_PR_REVIEW_PROVIDER=%q with MANVI_LLM_PROVIDER_DEFAULT=anthropic: got (%v, %q, %v), want the built-in Bedrock path (nil, \"\", nil)",
				value, provider, model, err)
		}
	}

	t.Setenv(flags.EnvKey(flags.LLMDefaultProvider), "")
	for _, value := range []string{"", "  "} {
		t.Setenv("MANVI_PR_REVIEW_PROVIDER", value)
		provider, model, err := prReviewProviderFactory(reg, nil)(context.Background())
		if err != nil || provider != nil || model != "" {
			t.Fatalf("MANVI_PR_REVIEW_PROVIDER=%q with blank MANVI_LLM_PROVIDER_DEFAULT: got (%v, %q, %v), want the built-in Bedrock path (nil, \"\", nil)",
				value, provider, model, err)
		}
	}
}

// TestPRReviewProviderOutsideTheAllowlistIsRefused: only bedrock, anthropic
// and local may receive a pull request (both via MANVI_PR_REVIEW_PROVIDER and
// via MANVI_LLM_PROVIDER_DEFAULT fallback).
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
	t.Setenv("MANVI_PR_REVIEW_PROVIDER", "")
	t.Setenv(flags.EnvKey(flags.LLMDefaultProvider), "openai")
	if _, _, err := prReviewProviderFactory(reg, nil)(context.Background()); !errors.Is(err, serve.ErrPRReviewProviderNotAllowed) {
		t.Fatalf("MANVI_LLM_PROVIDER_DEFAULT=openai fallback: err = %v, want serve.ErrPRReviewProviderNotAllowed", err)
	}
	for _, value := range []string{"anthropic", "Local"} {
		if _, err := prReviewProviderChoice(value); err != nil {
			t.Fatalf("prReviewProviderChoice(%q) = %v, want accepted", value, err)
		}
	}
}

// TestPRReviewRedactionConfigFailsClosedForNonLocalProviders verifies that
// manvi serve defaults RequireRedactBinary to true for non-local providers
// (unset/bedrock/anthropic) and only relaxes it for local-only providers (both
// explicit and via MANVI_LLM_PROVIDER_DEFAULT fallback) or when
// MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION is explicitly enabled.
func TestPRReviewRedactionConfigFailsClosedForNonLocalProviders(t *testing.T) {
	for _, provider := range []string{"", "bedrock", "BEDROCK", "anthropic"} {
		req, allow := prReviewRedactionConfig(provider, "", "")
		if !req || allow {
			t.Errorf("provider=%q default=\"\" allowBuiltin=\"\": got (require=%v, allow=%v), want (true, false)", provider, req, allow)
		}
	}

	req, allow := prReviewRedactionConfig("local", "", "")
	if req || allow {
		t.Errorf("provider=local default=\"\" allowBuiltin=\"\": got (require=%v, allow=%v), want (false, false)", req, allow)
	}

	req, allow = prReviewRedactionConfig("", "local", "")
	if req || allow {
		t.Errorf("provider=\"\" default=local allowBuiltin=\"\": got (require=%v, allow=%v), want (false, false)", req, allow)
	}

	req, allow = prReviewRedactionConfig("bedrock", "local", "")
	if !req || allow {
		t.Errorf("provider=bedrock default=local allowBuiltin=\"\": got (require=%v, allow=%v), want (true, false)", req, allow)
	}

	for _, optIn := range []string{"1", "true", "TRUE", "yes"} {
		req, allow := prReviewRedactionConfig("bedrock", "", optIn)
		if req || !allow {
			t.Errorf("provider=bedrock allowBuiltin=%q: got (require=%v, allow=%v), want (false, true)", optIn, req, allow)
		}
	}
}
