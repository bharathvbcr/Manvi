package harnessrun

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// PRReviewProviderChoice validates MANVI_PR_REVIEW_PROVIDER: blank or "bedrock"
// selects AWS Bedrock, "anthropic" selects the Anthropic API, "local" selects
// the local model server, and any other value is refused wrapping
// serve.ErrPRReviewProviderNotAllowed.
func PRReviewProviderChoice(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", bedrock.Name:
		return bedrock.Name, nil
	case anthropic.Name, local.Name:
		return v, nil
	default:
		return "", fmt.Errorf("MANVI_PR_REVIEW_PROVIDER=%q: %w", raw, serve.ErrPRReviewProviderNotAllowed)
	}
}

// PRReviewProviderOptions configures the shared work.review.pr provider factory
// reused by `manvi review`, `manvi serve`, and `manvi-review-worker`.
type PRReviewProviderOptions struct {
	Registry *flags.Registry
	Scrubber *credentials.Scrubber
	Arm      func(s *credentials.Scrubber, r *credentials.Resolver)
	Getenv   func(string) string
	Hooks    ProviderHooks
	// ResolveAnthropicModel optionally resolves and validates the Anthropic
	// model (used by `manvi` CLI/serve tier checks); when nil, defaults to
	// MANVI_MODEL, flags.LLMTierMain, or "claude-sonnet-5-5".
	ResolveAnthropicModel func(ctx context.Context, reg *flags.Registry) (string, error)
}

// PRReviewProviderFactory returns the shared NewProvider callback for
// serve.PRReviewDeps, routing based on MANVI_PR_REVIEW_PROVIDER without ever
// reading the harness's default provider setting.
func PRReviewProviderFactory(opts PRReviewProviderOptions) func(context.Context) (llm.Provider, string, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	arm := opts.Arm
	if arm == nil {
		arm = func(s *credentials.Scrubber, r *credentials.Resolver) {
			if s == nil {
				return
			}
			if r == nil {
				r = credentials.NewResolver()
			}
			s.WatchAll(r)
		}
	}
	return func(ctx context.Context) (llm.Provider, string, error) {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		choice, err := PRReviewProviderChoice(getenv("MANVI_PR_REVIEW_PROVIDER"))
		if err != nil {
			return nil, "", err
		}
		reg := opts.Registry
		if reg == nil {
			if loaded, regErr := flags.NewHarnessRegistry(""); regErr == nil {
				reg = loaded
			} else {
				reg = flags.New()
			}
		}
		var model string
		switch choice {
		case bedrock.Name:
			return nil, "", nil
		case anthropic.Name:
			if opts.ResolveAnthropicModel != nil {
				resolved, err := opts.ResolveAnthropicModel(ctx, reg)
				if err != nil {
					return nil, "", err
				}
				model = resolved
			} else if envModel := strings.TrimSpace(getenv("MANVI_MODEL")); envModel != "" {
				model = envModel
			} else {
				if reg != nil {
					if m, _, err := reg.String("llm.tier.main"); err == nil {
						model = strings.TrimSpace(m)
					}
				}
				if model == "" {
					model = "claude-sonnet-5-5"
				}
			}
		case local.Name:
			if envModel := strings.TrimSpace(getenv("MANVI_MODEL")); envModel != "" {
				model = envModel
			} else if reg != nil {
				if m, _, err := reg.String(flags.LLMLocalModel); err == nil {
					model = strings.TrimSpace(m)
				}
			}
		}
		credResolver := credentials.NewResolver()
		arm(opts.Scrubber, credResolver)
		provider, err := BuildProvider(ctx, choice, reg, credResolver, io.Discard, model, opts.Hooks)
		arm(opts.Scrubber, credResolver)
		if err != nil {
			return nil, "", err
		}
		return provider, model, nil
	}
}

// PRReviewModuleOptions configures the shared serve.PRReviewModule builder
// used by `manvi-review-worker` and CLI/serve review paths.
type PRReviewModuleOptions struct {
	Registry              *flags.Registry
	Getenv                func(string) string
	ProviderHooks         ProviderHooks
	ResolveAnthropicModel func(ctx context.Context, reg *flags.Registry) (string, error)
	Scrubber              *credentials.Scrubber
	ArmScrubber           func(s *credentials.Scrubber, r *credentials.Resolver)
	DevMapBinary          string
	GrepBinary            string
	VerifierBinary        string
	RedactBinary          string
	RequireRedactBinary   bool
	AllowBuiltinRedaction bool
	AllowVerificationExec bool
	SigningKeyID          string
	SigningKey            ed25519.PrivateKey
	Timeout               time.Duration
	NewSessionLog         func() *session.Log
	SessionStore          *session.Store
	Store                 serve.PRReviewStore
}

// BuildPRReviewModule wires NewProvider, Devmap (warm pool), LappiTriage,
// CredentialsScrubber, RearmCredentials, and GrepBinary into a
// serve.PRReviewModule, returning a cleanup closure that closes the DevMap pool.
func BuildPRReviewModule(opts PRReviewModuleOptions) (*serve.PRReviewModule, func(), error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	devmapBin := strings.TrimSpace(opts.DevMapBinary)
	if devmapBin == "" {
		devmapBin = strings.TrimSpace(getenv("MANVI_MAP_BINARY"))
	}
	if devmapBin == "" {
		devmapBin = "devmap"
	}
	grepBin := strings.TrimSpace(opts.GrepBinary)
	if grepBin == "" {
		grepBin = strings.TrimSpace(getenv("MANVI_GREP_BINARY"))
	}
	if grepBin == "" {
		grepBin = "dcgrep"
	}
	verifyBin := strings.TrimSpace(opts.VerifierBinary)
	if verifyBin == "" {
		verifyBin = strings.TrimSpace(getenv("MANVI_VERIFY_BINARY"))
	}
	if verifyBin == "" {
		verifyBin = "dcverify"
	}

	devmapPool := serve.NewWarmDevmapPool(devmapBin)
	cleanup := func() {
		_ = devmapPool.Close()
	}

	scrubber := opts.Scrubber
	arm := opts.ArmScrubber
	if arm == nil {
		arm = func(s *credentials.Scrubber, r *credentials.Resolver) {
			if s == nil {
				return
			}
			if r == nil {
				r = credentials.NewResolver()
			}
			s.WatchAll(r)
		}
	}
	if scrubber == nil {
		scrubber = credentials.NewScrubber()
	}
	arm(scrubber, nil)

	var lappiTriager serve.PRLappiTriager
	if sock, sockErr := lappi.SocketPath(getenv); sockErr == nil {
		if client, clientErr := lappi.NewClient(sock, lappi.MaxExchangeTimeout); clientErr == nil {
			lappiTriager = client
		}
	}

	providerFactory := PRReviewProviderFactory(PRReviewProviderOptions{
		Registry:              opts.Registry,
		Scrubber:              scrubber,
		Arm:                   arm,
		Getenv:                getenv,
		Hooks:                 opts.ProviderHooks,
		ResolveAnthropicModel: opts.ResolveAnthropicModel,
	})

	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewProvider:           providerFactory,
			LappiTriage:           lappiTriager,
			VerifierBinary:        verifyBin,
			RedactBinary:          strings.TrimSpace(opts.RedactBinary),
			RequireRedactBinary:   opts.RequireRedactBinary,
			AllowBuiltinRedaction: opts.AllowBuiltinRedaction,
			GrepBinary:            grepBin,
			CredentialsScrubber:   scrubber,
			RearmCredentials:      func() { arm(scrubber, nil) },
			Devmap:                func(root string) serve.DevmapClient { return devmapPool.ForRoot(root) },
			NewSessionLog:         opts.NewSessionLog,
			SessionStore:          opts.SessionStore,
			Store:                 opts.Store,
			AllowVerificationExec: opts.AllowVerificationExec,
			SigningKeyID:          strings.TrimSpace(opts.SigningKeyID),
			SigningKey:            opts.SigningKey,
			Timeout:               opts.Timeout,
		},
	}
	return mod, cleanup, nil
}
