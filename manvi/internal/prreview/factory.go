// Package prreview provides the shared serve.PRReviewModule and LLM provider
// factory reused by `manvi review`, `manvi serve`, and `manvi-review-worker`.
package prreview

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const (
	// ProviderEnv selects the LLM provider for work.review.pr.
	ProviderEnv = "MANVI_PR_REVIEW_PROVIDER"
	// DefaultProviderEnv is the fallback LLM provider env var consulted when
	// ProviderEnv is unset or blank.
	DefaultProviderEnv = "MANVI_LLM_PROVIDER_DEFAULT"
	// SigningKeyFileEnv names the path to the 0600 JSON Ed25519 signing key file.
	SigningKeyFileEnv = "MANVI_PR_REVIEW_SIGNING_KEY_FILE"
	// DefaultAnthropicModel is the default Anthropic model used by
	// work.review.pr when MANVI_MODEL is unset and no CLI tier resolver is
	// supplied.
	DefaultAnthropicModel = "claude-sonnet-5-5"
)

// EffectiveProviderRaw resolves the raw provider selection for work.review.pr:
// MANVI_PR_REVIEW_PROVIDER takes precedence when non-blank, otherwise
// MANVI_LLM_PROVIDER_DEFAULT is used as a fallback.
func EffectiveProviderRaw(providerEnv, defaultProviderEnv string) string {
	if strings.TrimSpace(providerEnv) != "" {
		return providerEnv
	}
	return defaultProviderEnv
}

// ProviderChoice validates the effective PR review provider value: blank is
// bedrock, and only bedrock, anthropic, and local are accepted. Any other value
// is refused, wrapping serve.ErrPRReviewProviderNotAllowed.
func ProviderChoice(raw string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", bedrock.Name:
		return bedrock.Name, nil
	case anthropic.Name, local.Name:
		return v, nil
	default:
		return "", fmt.Errorf("%s=%q: %w", ProviderEnv, raw, serve.ErrPRReviewProviderNotAllowed)
	}
}

// RedactionConfig returns (requireRedactBinary, allowBuiltinRedaction) for
// PRReviewDeps using the same effective provider resolution as
// NewProviderFactory (MANVI_PR_REVIEW_PROVIDER first, falling back to
// MANVI_LLM_PROVIDER_DEFAULT when blank, defaulting to bedrock when both are
// blank). Non-local providers default to requiring dcredact (fail closed)
// unless MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION is explicitly set. Local
// loopback providers may run without dcredact unless MANVI_REDACT_BINARY is
// explicitly configured.
func RedactionConfig(providerEnv, defaultProviderEnv, allowBuiltinEnv string) (requireBinary, allowBuiltin bool) {
	switch strings.ToLower(strings.TrimSpace(allowBuiltinEnv)) {
	case "1", "true", "yes":
		allowBuiltin = true
	}
	choice, err := ProviderChoice(EffectiveProviderRaw(providerEnv, defaultProviderEnv))
	isLocal := err == nil && choice == local.Name
	return !allowBuiltin && !isLocal, allowBuiltin
}

// LoadSigningKey loads an Ed25519 signing key from path. When required is true,
// an empty path fails closed. Keys with the reserved ephemeral key ID or invalid
// key lengths are always rejected fail-closed.
func LoadSigningKey(path string, required bool) (string, ed25519.PrivateKey, error) {
	raw := strings.TrimSpace(path)
	if raw == "" {
		if required {
			return "", nil, fmt.Errorf("--signing-key-file (or %s) is required (fail-closed)", SigningKeyFileEnv)
		}
		return "", nil, nil
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", nil, fmt.Errorf("invalid signing key path: contains NUL byte")
	}
	keyID, privKey, err := dc.LoadSigningKey(filepath.Clean(raw))
	if err != nil {
		return "", nil, fmt.Errorf("load signing key %q: %w", raw, err)
	}
	if strings.TrimSpace(keyID) == serve.PRReviewEphemeralKeyID {
		return "", nil, fmt.Errorf("signing key %q: key_id %q is reserved for ephemeral keys", raw, keyID)
	}
	if len(privKey) != ed25519.PrivateKeySize {
		return "", nil, fmt.Errorf("signing key %q: invalid ed25519 private key length %d", raw, len(privKey))
	}
	return keyID, privKey, nil
}

// ProviderFactoryConfig configures NewProviderFactory.
type ProviderFactoryConfig struct {
	Registry      *flags.Registry
	Scrubber      *credentials.Scrubber
	ArmScrubber   func(s *credentials.Scrubber, r *credentials.Resolver)
	Getenv        func(string) string
	ResolveModel  func(ctx context.Context, providerName string, reg *flags.Registry) (string, error)
	BuildProvider func(ctx context.Context, choice string, reg *flags.Registry, resolver *credentials.Resolver, notes io.Writer, model string) (llm.Provider, error)
}

// NewProviderFactory builds the provider factory for serve.PRReviewDeps.NewProvider.
// It resolves the effective provider from MANVI_PR_REVIEW_PROVIDER first,
// falling back to MANVI_LLM_PROVIDER_DEFAULT when MANVI_PR_REVIEW_PROVIDER is
// blank, and defaults to bedrock only when both are blank. Disallowed values
// fail closed with serve.ErrPRReviewProviderNotAllowed. Settings-file
// llm.default_provider (`manvi use`) is not read here; headless operators who
// set MANVI_LLM_PROVIDER_DEFAULT without MANVI_PR_REVIEW_PROVIDER will route PR
// reviews to that default provider instead of Bedrock unless they explicitly
// set MANVI_PR_REVIEW_PROVIDER=bedrock.
func NewProviderFactory(cfg ProviderFactoryConfig) func(context.Context) (llm.Provider, string, error) {
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	reg := cfg.Registry
	if reg == nil {
		reg = flags.New()
	}
	arm := cfg.ArmScrubber
	if arm == nil {
		arm = defaultArmScrubber
	}
	build := cfg.BuildProvider
	if build == nil {
		build = func(ctx context.Context, choice string, reg *flags.Registry, resolver *credentials.Resolver, notes io.Writer, model string) (llm.Provider, error) {
			return harnessrun.BuildProvider(ctx, choice, reg, resolver, notes, model, harnessrun.ProviderHooks{})
		}
	}

	return func(ctx context.Context) (llm.Provider, string, error) {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		choice, err := ProviderChoice(EffectiveProviderRaw(getenv(ProviderEnv), getenv(DefaultProviderEnv)))
		if err != nil {
			return nil, "", err
		}
		var model string
		switch choice {
		case bedrock.Name:
			return nil, "", nil
		case anthropic.Name:
			if cfg.ResolveModel != nil {
				resolved, err := cfg.ResolveModel(ctx, anthropic.Name, reg)
				if err != nil {
					return nil, "", err
				}
				model = resolved
			} else if envModel := strings.TrimSpace(getenv("MANVI_MODEL")); envModel != "" {
				model = envModel
			} else {
				model = DefaultAnthropicModel
			}
		case local.Name:
			if envModel := strings.TrimSpace(getenv("MANVI_MODEL")); envModel != "" {
				model = envModel
			} else {
				m, _, err := reg.String(flags.LLMLocalModel)
				if err != nil {
					return nil, "", err
				}
				model = strings.TrimSpace(m)
			}
		}

		credResolver := credentials.NewResolver()
		arm(cfg.Scrubber, credResolver)
		provider, err := build(ctx, choice, reg, credResolver, io.Discard, model)
		arm(cfg.Scrubber, credResolver)
		if err != nil {
			return nil, "", err
		}
		return provider, model, nil
	}
}

// ModuleConfig configures NewModule for building a fully wired serve.PRReviewModule.
type ModuleConfig struct {
	Getenv                func(string) string
	Provider              ProviderFactoryConfig
	NewProvider           func(context.Context) (llm.Provider, string, error)
	MapBinary             string
	Devmap                func(ctx context.Context, root string) serve.DevmapClient
	LappiTriage           serve.PRLappiTriager
	VerifierBinary        string
	RedactBinary          string
	RequireRedactBinary   bool
	AllowBuiltinRedaction bool
	GrepBinary            string
	// Chosen flags say the person named the binary beside them.
	MapChosen, VerifierChosen, GrepChosen bool
	// Refused fields, when set, say why the person's setting runs nothing.
	MapRefused, VerifierRefused, GrepRefused string
	// VerifierRejected says a dcverify was found at start and not taken.
	VerifierRejected      bool
	Scrubber              *credentials.Scrubber
	ArmScrubber           func(s *credentials.Scrubber, r *credentials.Resolver)
	NewSessionLog         func() *session.Log
	SessionStore          *session.Store
	Store                 serve.PRReviewStore
	AllowVerificationExec bool
	SigningKeyID          string
	SigningKey            ed25519.PrivateKey
	BuildVersion          string
	BuildCommit           string
	BudgetKey             *[32]byte
	Timeout               time.Duration
	Now                   func() time.Time
	ExtraCleanups         []func()
}

// NewModule constructs a serve.PRReviewModule wired with shared provider
// routing, WarmDevmapPool, Lappi-PR triage client (when configured), armed
// credentials scrubber, and helper binaries. The returned cleanup function is
// idempotent and releases WarmDevmapPool and any extra cleanups in LIFO order.
func NewModule(cfg ModuleConfig) (*serve.PRReviewModule, func(), error) {
	getenv := cfg.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	var cleanups []func()
	cleanups = append(cleanups, cfg.ExtraCleanups...)

	var devmapFn func(context.Context, string) serve.DevmapClient
	if cfg.Devmap != nil {
		devmapFn = cfg.Devmap
	} else {
		mapBin := strings.TrimSpace(cfg.MapBinary)
		if mapBin == "" && cfg.MapRefused == "" {
			mapBin = "devmap"
		}
		devmapPool := serve.NewWarmDevmapPoolComponent(hostprogram.Component{
			Path:    mapBin,
			Chosen:  cfg.MapChosen,
			Refused: cfg.MapRefused,
		})
		cleanups = append(cleanups, func() { _ = devmapPool.Close() })
		devmapFn = func(ctx context.Context, root string) serve.DevmapClient { return devmapPool.ForRoot(ctx, root) }
	}

	arm := cfg.ArmScrubber
	if arm == nil {
		arm = defaultArmScrubber
	}
	scrubber := cfg.Scrubber
	if scrubber == nil {
		scrubber = credentials.NewScrubber()
		arm(scrubber, nil)
	}

	lappiTriager := cfg.LappiTriage
	if lappiTriager == nil {
		if sock, sockErr := lappi.SocketPath(getenv); sockErr == nil {
			if client, clientErr := lappi.NewClient(sock, lappi.MaxExchangeTimeout); clientErr == nil {
				lappiTriager = client
			}
		}
	}

	providerFn := cfg.NewProvider
	if providerFn == nil {
		provCfg := cfg.Provider
		if provCfg.Getenv == nil {
			provCfg.Getenv = getenv
		}
		if provCfg.Scrubber == nil {
			provCfg.Scrubber = scrubber
		}
		if provCfg.ArmScrubber == nil {
			provCfg.ArmScrubber = arm
		}
		providerFn = NewProviderFactory(provCfg)
	}

	mod := &serve.PRReviewModule{
		Deps: serve.PRReviewDeps{
			NewProvider:           providerFn,
			LappiTriage:           lappiTriager,
			VerifierBinary:        cfg.VerifierBinary,
			VerifierChosen:        cfg.VerifierChosen,
			VerifierRejected:      cfg.VerifierRejected,
			VerifierRefused:       cfg.VerifierRefused,
			RedactBinary:          cfg.RedactBinary,
			RequireRedactBinary:   cfg.RequireRedactBinary,
			AllowBuiltinRedaction: cfg.AllowBuiltinRedaction,
			GrepBinary:            cfg.GrepBinary,
			GrepChosen:            cfg.GrepChosen,
			GrepRefused:           cfg.GrepRefused,
			CredentialsScrubber:   scrubber,
			RearmCredentials:      func() { arm(scrubber, nil) },
			Devmap:                devmapFn,
			NewSessionLog:         cfg.NewSessionLog,
			SessionStore:          cfg.SessionStore,
			Store:                 cfg.Store,
			AllowVerificationExec: cfg.AllowVerificationExec,
			SigningKeyID:          cfg.SigningKeyID,
			SigningKey:            cfg.SigningKey,
			BuildVersion:          cfg.BuildVersion,
			BuildCommit:           cfg.BuildCommit,
			BudgetKey:             cfg.BudgetKey,
			Timeout:               cfg.Timeout,
			Now:                   cfg.Now,
		},
	}

	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(func() {
			for i := len(cleanups) - 1; i >= 0; i-- {
				if cleanups[i] != nil {
					cleanups[i]()
				}
			}
		})
	}
	return mod, cleanup, nil
}

func defaultArmScrubber(s *credentials.Scrubber, r *credentials.Resolver) {
	if s == nil {
		return
	}
	if r == nil {
		r = credentials.NewResolver()
	}
	s.WatchAll(r)
}
