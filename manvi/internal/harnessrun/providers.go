package harnessrun

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

// ProviderHooks lets callers such as `manvi` attach optional host metering,
// Anthropic fallback/web-search configuration, or local endpoint probing while
// sharing the single provider construction switch.
type ProviderHooks struct {
	AnthropicWorkspace   func(name string) string
	ArmAnthropicFallback func(adapter *anthropic.Adapter, resolver *credentials.Resolver, notes io.Writer) error
	ApplyWebSearch       func(adapter *anthropic.Adapter, reg *flags.Registry) error
	MeterHosted          func(ctx context.Context, provider llm.Provider) (llm.Provider, error)
	LocalConfig          func(reg *flags.Registry) (local.Config, error)
	ResolveLocalEndpoint func(ctx context.Context, reg *flags.Registry, declared string, resolve func() (credentials.Secret, error), notes io.Writer, preferredModel string) (string, func() (credentials.Secret, error))
}

// ProviderNames returns the supported provider adapter names, sorted. It is the
// one list: cmd/manvi's providerNames and knownProvider delegate here, so the
// set BuildProvider accepts and the set an "unknown provider" error names
// cannot drift apart.
func ProviderNames() []string {
	return []string{anthropic.Name, bedrock.Name, gemini.Name, labs.Name, local.Name, xai.Name}
}

// KnownProvider reports whether name is a supported provider adapter.
func KnownProvider(name string) bool {
	return slices.Contains(ProviderNames(), name)
}

// BuildProvider constructs the llm.Provider adapter for name using the shared
// flag registry and credential resolver.
func BuildProvider(
	ctx context.Context,
	name string,
	reg *flags.Registry,
	resolver *credentials.Resolver,
	notes io.Writer,
	preferredModel string,
	hooks ProviderHooks,
) (llm.Provider, error) {
	if !KnownProvider(name) {
		return nil, fmt.Errorf("unknown provider %q (%s)", name, strings.Join(ProviderNames(), ", "))
	}
	if resolver == nil {
		resolver = credentials.NewResolver()
	}
	secret, err := resolver.Resolve(name)
	if err != nil {
		return nil, err
	}
	resolve := func() (credentials.Secret, error) { return secret, nil }
	meter := func(p llm.Provider) (llm.Provider, error) {
		if hooks.MeterHosted != nil {
			return hooks.MeterHosted(ctx, p)
		}
		return p, nil
	}

	switch name {
	case anthropic.Name:
		workspace := ""
		if hooks.AnthropicWorkspace != nil {
			workspace = hooks.AnthropicWorkspace(anthropic.Name)
		} else {
			workspace = strings.TrimSpace(os.Getenv(credentials.AnthropicWorkspaceEnv))
		}
		adapter, err := anthropic.NewForWorkspace(envOrDefault("ANTHROPIC_BASE_URL", ""), workspace, resolve)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", credentials.AnthropicWorkspaceEnv, err)
		}
		if hooks.ArmAnthropicFallback != nil {
			if err := hooks.ArmAnthropicFallback(adapter, resolver, notes); err != nil {
				return nil, err
			}
		}
		if hooks.ApplyWebSearch != nil {
			if err := hooks.ApplyWebSearch(adapter, reg); err != nil {
				return nil, err
			}
		}
		return meter(adapter)
	case xai.Name:
		base, _, err := reg.String(flags.LLMXAIBaseURL)
		if err != nil {
			return nil, err
		}
		return meter(xai.New(base, resolve))
	case gemini.Name:
		base, _, err := reg.String(flags.LLMGeminiBaseURL)
		if err != nil {
			return nil, err
		}
		return meter(gemini.New(base, resolve))
	case local.Name:
		var cfg local.Config
		if hooks.LocalConfig != nil {
			cfg, err = hooks.LocalConfig(reg)
			if err != nil {
				return nil, err
			}
		} else {
			cfg, err = DefaultLocalConfig(reg)
			if err != nil {
				return nil, err
			}
		}
		adapterCredential := resolve
		if hooks.ResolveLocalEndpoint != nil {
			cfg.BaseURL, adapterCredential = hooks.ResolveLocalEndpoint(ctx, reg, cfg.BaseURL, resolve, notes, preferredModel)
		}
		return local.New(cfg, adapterCredential), nil
	case labs.Name:
		socketPath := envOrDefault(labs.SocketEnvVar, labs.DefaultSocketPath)
		adapter, err := labs.New(socketPath, resolve)
		if err != nil {
			return nil, err
		}
		return meter(adapter)
	case bedrock.Name:
		region, _, err := reg.String(BedrockRegionKey)
		if err != nil || strings.TrimSpace(region) == "" {
			region = bedrock.DefaultRegion
		}
		return meter(bedrock.New(bedrock.Config{
			Region: strings.TrimSpace(region),
		}, resolve))
	default:
		return nil, fmt.Errorf("unknown provider %q (%s)", name, strings.Join(ProviderNames(), ", "))
	}
}

// DefaultLocalConfig builds a local.Config from the flag registry.
func DefaultLocalConfig(reg *flags.Registry) (local.Config, error) {
	base, _, err := reg.String(flags.LLMLocalBaseURL)
	if err != nil {
		return local.Config{}, err
	}
	ctxWindow, _, err := reg.Int(flags.LLMLocalContextWindow)
	if err != nil {
		return local.Config{}, err
	}
	maxOut, _, err := reg.Int(flags.LLMLocalMaxOutputTokens)
	if err != nil {
		return local.Config{}, err
	}
	supportsTools, _, err := reg.Bool(flags.LLMLocalSupportsTools)
	if err != nil {
		return local.Config{}, err
	}
	reasoning, _, err := reg.Bool(flags.LLMLocalSupportsReasoning)
	if err != nil {
		return local.Config{}, err
	}
	return local.Config{
		BaseURL:           strings.TrimSpace(base),
		ContextWindow:     ctxWindow,
		MaxOutputTokens:   maxOut,
		SupportsTools:     supportsTools,
		SupportsReasoning: reasoning,
	}, nil
}

// DefaultResolveModel resolves the model ID for name from MANVI_MODEL or the
// flag registry, refusing to guess when none is configured.
func DefaultResolveModel(name string, _ llm.Provider, reg *flags.Registry) (string, error) {
	if m := strings.TrimSpace(os.Getenv("MANVI_MODEL")); m != "" {
		return m, nil
	}
	switch name {
	case local.Name:
		if m, _, err := reg.String(flags.LLMLocalModel); err == nil && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), nil
		}
	case bedrock.Name:
		if m, _, err := reg.String(BedrockModelKey); err == nil && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), nil
		}
		return bedrock.DefaultModel, nil
	case labs.Name:
		return labs.DefaultModel, nil
	}
	return "", fmt.Errorf("no model configured for provider %q (set --model or MANVI_MODEL)", name)
}

// envOrDefault is cmd/manvi's env: the variable as set, untrimmed, or fallback
// when it is empty.
func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
