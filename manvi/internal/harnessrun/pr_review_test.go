package harnessrun

import (
	"context"
	"errors"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestPRReviewProviderChoiceAndFactoryRouting(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{"", bedrock.Name, false},
		{"bedrock", bedrock.Name, false},
		{"anthropic", anthropic.Name, false},
		{"local", local.Name, false},
		{"openai", "", true},
		{"gemini", "", true},
	}
	for _, tc := range cases {
		got, err := PRReviewProviderChoice(tc.raw)
		if tc.wantErr {
			if !errors.Is(err, serve.ErrPRReviewProviderNotAllowed) {
				t.Fatalf("raw=%q: expected ErrPRReviewProviderNotAllowed, got %v", tc.raw, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("raw=%q: got (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	// Default (blank) routes to nil provider (Bedrock default in PRReviewModule).
	factory := PRReviewProviderFactory(PRReviewProviderOptions{
		Getenv: func(string) string { return "" },
	})
	prov, model, err := factory(context.Background())
	if err != nil || prov != nil || model != "" {
		t.Fatalf("default provider: got (%v, %q, %v), want (nil, \"\", nil)", prov, model, err)
	}

	// Disallowed provider fails closed with ErrPRReviewProviderNotAllowed.
	badFactory := PRReviewProviderFactory(PRReviewProviderOptions{
		Getenv: func(k string) string {
			if k == "MANVI_PR_REVIEW_PROVIDER" {
				return "xai"
			}
			return ""
		},
	})
	if _, _, err := badFactory(context.Background()); !errors.Is(err, serve.ErrPRReviewProviderNotAllowed) {
		t.Fatalf("expected ErrPRReviewProviderNotAllowed for xai, got %v", err)
	}
}

func TestBuildPRReviewModuleWiresDependencies(t *testing.T) {
	mod, cleanup, err := BuildPRReviewModule(PRReviewModuleOptions{
		Getenv: func(k string) string {
			switch k {
			case "MANVI_MAP_BINARY":
				return "/usr/local/bin/devmap"
			case "MANVI_GREP_BINARY":
				return "/usr/local/bin/dcgrep"
			default:
				return ""
			}
		},
		RedactBinary:          "/usr/local/bin/dcredact",
		RequireRedactBinary:   true,
		AllowBuiltinRedaction: false,
		AllowVerificationExec: false,
	})
	if err != nil {
		t.Fatalf("BuildPRReviewModule: %v", err)
	}
	defer cleanup()

	if mod.Deps.NewProvider == nil {
		t.Fatalf("expected NewProvider to be wired")
	}
	if mod.Deps.Devmap == nil {
		t.Fatalf("expected Devmap to be wired")
	}
	if mod.Deps.CredentialsScrubber == nil || mod.Deps.RearmCredentials == nil {
		t.Fatalf("expected CredentialsScrubber and RearmCredentials to be wired")
	}
	if mod.Deps.GrepBinary != "/usr/local/bin/dcgrep" {
		t.Fatalf("expected GrepBinary=/usr/local/bin/dcgrep, got %q", mod.Deps.GrepBinary)
	}
	if mod.Deps.AllowVerificationExec {
		t.Fatalf("expected AllowVerificationExec=false")
	}
}
