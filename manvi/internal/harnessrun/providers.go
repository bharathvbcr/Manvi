package harnessrun

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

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

// DefaultLocalConfig builds a local.Config from the flag registry, reading
// server declarations, sampling parameters, penalties, seed, stop sequences,
// and stall timeout matching cmd/manvi's localConfig.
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
	assume, _, err := reg.Bool(flags.LLMLocalAssumeModelServed)
	if err != nil {
		return local.Config{}, err
	}
	trustDeclared, _, err := reg.Bool(flags.LLMLocalTrustDeclared)
	if err != nil {
		return local.Config{}, err
	}
	assumePrefill, _, err := reg.Bool(flags.LLMLocalAssumePrefill)
	if err != nil {
		return local.Config{}, err
	}

	if ctxWindow > 0 && maxOut > ctxWindow {
		return local.Config{}, fmt.Errorf(
			"%s (%d) exceeds %s (%d): a response cannot be larger than the context it is generated in",
			flags.LLMLocalMaxOutputTokens, maxOut, flags.LLMLocalContextWindow, ctxWindow)
	}

	tempPtr, err := optionalFloat(reg, flags.LLMLocalTemperature, between(0, 2))
	if err != nil {
		return local.Config{}, err
	}
	topPPtr, err := optionalFloat(reg, flags.LLMLocalTopP, between(0, 1))
	if err != nil {
		return local.Config{}, err
	}
	minPPtr, err := optionalFloat(reg, flags.LLMLocalMinP, between(0, 1))
	if err != nil {
		return local.Config{}, err
	}
	repPenPtr, err := optionalFloat(reg, flags.LLMLocalRepetitionPenalty, atLeast(0))
	if err != nil {
		return local.Config{}, err
	}
	presencePtr, err := optionalFloat(reg, flags.LLMLocalPresencePenalty, between(-2, 2))
	if err != nil {
		return local.Config{}, err
	}
	frequencyPtr, err := optionalFloat(reg, flags.LLMLocalFrequencyPenalty, between(-2, 2))
	if err != nil {
		return local.Config{}, err
	}
	topKPtr, err := optionalInt(reg, flags.LLMLocalTopK, atLeast(0))
	if err != nil {
		return local.Config{}, err
	}
	seedPtr, err := optionalInt(reg, flags.LLMLocalSeed, unbounded())
	if err != nil {
		return local.Config{}, err
	}
	stall, err := stallTimeoutSetting(reg)
	if err != nil {
		return local.Config{}, err
	}

	var stopSeqs []string
	stopStr, _, err := reg.String(flags.LLMLocalStop)
	if err != nil {
		return local.Config{}, err
	}
	for _, s := range strings.Split(stopStr, ",") {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			stopSeqs = append(stopSeqs, trimmed)
		}
	}

	return local.Config{
		BaseURL:                strings.TrimSpace(base),
		ContextWindow:          ctxWindow,
		MaxOutputTokens:        maxOut,
		SupportsTools:          supportsTools,
		SupportsReasoning:      reasoning,
		AssumeModelServed:      assume,
		TrustDeclaredContext:   trustDeclared,
		AssumeReasoningPrefill: assumePrefill,
		Temperature:            tempPtr,
		TopP:                   topPPtr,
		TopK:                   topKPtr,
		MinP:                   minPPtr,
		RepetitionPenalty:      repPenPtr,
		PresencePenalty:        presencePtr,
		FrequencyPenalty:       frequencyPtr,
		Seed:                   seedPtr,
		Stop:                   stopSeqs,
		StallTimeout:           stall,
	}, nil
}

type samplingRange struct {
	Min, Max       float64
	HasMin, HasMax bool
}

func between(min, max float64) samplingRange {
	return samplingRange{Min: min, Max: max, HasMin: true, HasMax: true}
}

func atLeast(min float64) samplingRange {
	return samplingRange{Min: min, HasMin: true}
}

func unbounded() samplingRange { return samplingRange{} }

func (r samplingRange) check(envKey, raw string, val float64) error {
	if (r.HasMin && val < r.Min) || (r.HasMax && val > r.Max) {
		return fmt.Errorf("%s=%q must be %s", envKey, raw, r.describe())
	}
	return nil
}

func (r samplingRange) describe() string {
	switch {
	case r.HasMin && r.HasMax:
		return fmt.Sprintf("between %s and %s", formatBound(r.Min), formatBound(r.Max))
	case r.HasMin:
		return fmt.Sprintf("at least %s", formatBound(r.Min))
	case r.HasMax:
		return fmt.Sprintf("at most %s", formatBound(r.Max))
	}
	return "a finite number"
}

func formatBound(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

func plainDecimal(raw string) bool {
	if raw == "" {
		return false
	}
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c >= '0' && c <= '9', c == '.', c == '+', c == '-', c == 'e', c == 'E':
		default:
			return false
		}
	}
	return true
}

func optionalFloat(reg *flags.Registry, key string, r samplingRange) (*float64, error) {
	raw, _, err := reg.String(key)
	if err != nil {
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if !plainDecimal(raw) {
		return nil, fmt.Errorf("%s=%q is not a plain decimal number", flags.EnvKey(key), raw)
	}
	val, parseErr := strconv.ParseFloat(raw, 64)
	if parseErr != nil {
		return nil, fmt.Errorf("%s=%q is not a number: %w", flags.EnvKey(key), raw, parseErr)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return nil, fmt.Errorf("%s=%q is not a finite number and cannot be encoded into a request",
			flags.EnvKey(key), raw)
	}
	if err := r.check(flags.EnvKey(key), raw, val); err != nil {
		return nil, err
	}
	return &val, nil
}

func optionalInt(reg *flags.Registry, key string, r samplingRange) (*int, error) {
	raw, _, err := reg.String(key)
	if err != nil {
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	val, parseErr := strconv.Atoi(raw)
	if parseErr != nil {
		return nil, fmt.Errorf("%s=%q is not a whole number: %w", flags.EnvKey(key), raw, parseErr)
	}
	if err := r.check(flags.EnvKey(key), raw, float64(val)); err != nil {
		return nil, err
	}
	return &val, nil
}

func stallTimeoutSetting(reg *flags.Registry) (time.Duration, error) {
	raw, _, err := reg.String(flags.LLMLocalStallTimeout)
	if err != nil {
		return 0, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	if raw == "0" || strings.EqualFold(raw, "off") || strings.EqualFold(raw, "none") {
		return -1, nil
	}
	d, parseErr := time.ParseDuration(raw)
	if parseErr != nil {
		return 0, fmt.Errorf("%s=%q is not a duration like 90s or 5m, nor 0/off to disable: %w",
			flags.EnvKey(flags.LLMLocalStallTimeout), raw, parseErr)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s=%q is negative; use 0 to disable the stall watchdog",
			flags.EnvKey(flags.LLMLocalStallTimeout), raw)
	}
	if d == 0 {
		return -1, nil
	}
	return d, nil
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
