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
// sharing the single provider construction switch. The local adapter's settings
// are not a hook: DefaultLocalConfig is their one reader.
type ProviderHooks struct {
	AnthropicWorkspace    func(name string) string
	ArmAnthropicFallback  func(adapter *anthropic.Adapter, resolver *credentials.Resolver, notes io.Writer) error
	ApplyWebSearch        func(adapter *anthropic.Adapter, reg *flags.Registry) error
	MeterHosted           func(ctx context.Context, provider llm.Provider) (llm.Provider, error)
	ResolveLocalEndpoint  func(ctx context.Context, reg *flags.Registry, declared string, resolve func() (credentials.Secret, error), notes io.Writer, preferredModel string) (string, func() (credentials.Secret, error))
	LocalConstrainedTools bool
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
		var workspace string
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
		cfg, err := DefaultLocalConfig(reg)
		if err != nil {
			return nil, err
		}
		if hooks.LocalConstrainedTools {
			cfg.ConstrainedTools = true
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
			Region:   strings.TrimSpace(region),
			Resolver: resolver,
		}, resolve))
	default:
		return nil, fmt.Errorf("unknown provider %q (%s)", name, strings.Join(ProviderNames(), ", "))
	}
}

// DefaultLocalConfig reads the operator's declarations about their own local
// server from settings and assembles the local adapter's config. It is the one
// owner: cmd/manvi, manvibench and every other BuildProvider caller read the
// local adapter's settings through it, so a validation added here applies to
// all of them.
func DefaultLocalConfig(reg *flags.Registry) (local.Config, error) {
	base, _, err := reg.String(flags.LLMLocalBaseURL)
	if err != nil {
		return local.Config{}, err
	}
	window, _, err := reg.Int(flags.LLMLocalContextWindow)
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

	// A declared output cap above the declared window is not a cap. Caught here
	// rather than at request time so the error names the two settings that
	// disagree instead of arriving as a refused request.
	if window > 0 && maxOut > window {
		return local.Config{}, fmt.Errorf(
			"%s (%d) exceeds %s (%d): a response cannot be larger than the context it is generated in",
			flags.LLMLocalMaxOutputTokens, maxOut, flags.LLMLocalContextWindow, window)
	}

	// A malformed sampling value is an error, not a shrug.
	//
	// These used to be parsed with the parse error discarded, so "0.7x"
	// silently meant "unset": the operator got the server's default while their
	// setting sat in the config looking applied. A setting that does not take
	// effect and does not complain is worse than one that refuses.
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
		ContextWindow:          window,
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

// samplingRange is the interval one sampling setting is accepted in.
//
// Both bounds are optional because the settings genuinely differ: some have a
// documented floor and no documented ceiling, and inventing a ceiling here
// would refuse a configuration the server would have honoured — the same
// defect as accepting one it would not, wearing the opposite sign.
//
// Where the numbers come from, read rather than recalled:
//
//   - temperature [0, 2] and top_p [0, 1] are the bounds OpenAI's own request
//     schema declares (openai/openai-openapi openapi.yaml,
//     ModelResponseProperties, which CreateChatCompletionRequest composes),
//     and presence_penalty and frequency_penalty [-2, 2] are declared on
//     CreateChatCompletionRequest itself. That schema is the contract every
//     "OpenAI-compatible" local server is emulating, so it is the right thing
//     to hold an operator's value to.
//
//   - top_k, min_p and repetition_penalty are not OpenAI fields at all, so
//     there is no schema to cite. The bounds are the ones a server that
//     implements them enforces: mlx_lm's validate_model_parameters
//     (mlx_lm/server.py) checks top_k >= 0, min_p in [0, 1] and
//     repetition_penalty >= 0, and answers anything else with a 400.
//
// Not every server checks, and that is the reason this is worth doing rather
// than leaving to the server. Measured here: mlx_vlm.server and Ollama 0.32.13
// both accepted top_p=2.5, top_k=-5 and temperature=-1 and generated normally,
// sampling as though the field had never been sent. That is the worse of the
// two failures — the operator's declaration has no effect, the run looks fine,
// and nothing anywhere reports it. Refusing here is what makes an unreachable
// value fail the same way on every server.
type samplingRange struct {
	Min, Max       float64
	HasMin, HasMax bool
}

// between bounds a setting on both sides.
func between(min, max float64) samplingRange {
	return samplingRange{Min: min, Max: max, HasMin: true, HasMax: true}
}

// atLeast bounds a setting below only, for the knobs whose implementations
// document a floor and no ceiling.
func atLeast(min float64) samplingRange {
	return samplingRange{Min: min, HasMin: true}
}

// unbounded accepts any finite value. The seed is the case: any int64 is a
// legitimate seed, and there is nothing to check beyond it being a number.
func unbounded() samplingRange { return samplingRange{} }

// check refuses a value outside the range, naming the setting and what would
// have been accepted.
//
// Both facts are load-bearing, and DefaultLocalConfig already states why a few lines
// up for the token caps: an error that arrives as a refused request does not
// name the setting, and an error that names the setting without naming the
// range leaves the operator guessing at the next value to try.
func (r samplingRange) check(envKey, raw string, val float64) error {
	if (r.HasMin && val < r.Min) || (r.HasMax && val > r.Max) {
		return fmt.Errorf("%s=%q must be %s", envKey, raw, r.describe())
	}
	return nil
}

// describe spells the range the way the refusal reads it back.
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

// formatBound prints a bound without the trailing zeros %v would add.
func formatBound(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// plainDecimal reports whether raw is a decimal number and nothing else.
//
// strconv.ParseFloat accepts the whole of Go's float literal syntax, which is
// considerably more than anyone writing a config file means. "0x1p-2" is a
// hexadecimal float that parses cleanly to 0.25 and "1_0" parses cleanly to
// 10 — so an operator who fat-fingered an underscore got a coding agent
// running at temperature 10, applied silently, with no error anywhere and
// nothing in the run pointing at the setting.
//
// Restricting the alphabet to the characters a decimal number is spelled with
// rejects those, and rejects "NaN", "nan", "Inf", "+Inf", "-Inf" and
// "infinity" along with them, before ParseFloat is ever consulted. ParseFloat
// then rejects what is left that uses only these characters and is still not a
// number: "1.2.3", "+-1", "1e".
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

// optionalFloat reads a sampling setting that may be empty, refusing a value
// that is present but unreadable, not a plain decimal, not finite, or outside
// the range the servers accept.
//
// The finiteness check is what stops a misconfiguration from reporting itself
// as a network fault. "NaN" and the infinities parse without error, land in
// local.Config, and then fail at json.Marshal on every request for the life of
// the run — reaching the operator as "local: transport failure: encoding
// request: json: unsupported value: NaN", which sends them to debug their
// server or their network. The setting they mistyped is never mentioned.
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
	// plainDecimal already rules out every value spelled as a name, but not
	// "1e400", which overflows to +Inf. Checked on the value rather than the
	// spelling so the guarantee does not rest on having enumerated the
	// spellings correctly.
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return nil, fmt.Errorf("%s=%q is not a finite number and cannot be encoded into a request",
			flags.EnvKey(key), raw)
	}
	if err := r.check(flags.EnvKey(key), raw, val); err != nil {
		return nil, err
	}
	return &val, nil
}

// optionalInt reads an integer sampling setting that may be empty.
//
// strconv.Atoi is already strict in the way ParseFloat is not: it refuses
// "1_0", "0x10", "1e3" and "12x" outright, so there is no alphabet to police
// here. Only the range needed adding.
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

// stallTimeoutSetting reads llm.local.stall_timeout and translates the
// operator's vocabulary into the adapter's.
//
// The two disagreed, and the setting described itself wrongly as a result. The
// adapter reads zero as "use the default" and a negative as "disable", which is
// a reasonable internal contract and is what its tests pin. The flag told the
// operator "Empty or 0 disables it" — and the generic duration parser turned
// empty *and* "0" into zero, which armed the five-minute watchdog, while
// rejecting the negative that would actually have disabled it. So the documented
// way to switch the watchdog off armed it, and the working way was unreachable
// from configuration at all. A setting that misreports itself is worse than one
// that refuses: an operator reads it, believes it, and does not look again.
//
// Translating here rather than changing the adapter keeps that internal contract
// and its tests intact, and puts the vocabulary an operator types where the
// operator's other settings are read.
func stallTimeoutSetting(reg *flags.Registry) (time.Duration, error) {
	raw, _, err := reg.String(flags.LLMLocalStallTimeout)
	if err != nil {
		return 0, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		// Unset: the adapter's own default applies, which is the safe direction
		// — an unconfigured harness should still not wait forever on a wedged
		// server.
		return 0, nil
	}
	if raw == "0" || strings.EqualFold(raw, "off") || strings.EqualFold(raw, "none") {
		// Deliberately off. Carried to the adapter as a negative because that
		// is how it spells "disabled"; zero would mean the opposite.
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
		// "0s" and friends mean the same as "0".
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
