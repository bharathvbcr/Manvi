package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// This file is the one place an adapter is constructed.
//
// It exists because there were two: `manvi probe` had a switch and the TUI had
// another, and a provider was wired into the harness only when someone
// remembered both. The local adapter is the case that proved it — its settings
// and its credential entry were added, `manvi providers` listed it, and it
// still answered "unknown provider" everywhere that mattered, because neither
// switch had a case for it. Adding headless mode would have made a third.

// buildProvider constructs the adapter for a provider name.
//
// The credential is resolved here rather than inside each adapter so that a
// missing one is reported before a request is assembled, and so that the one
// provider whose credential is optional does not need every caller to know
// that it is.
func buildProvider(ctx context.Context, name string, reg *flags.Registry, resolver *credentials.Resolver, notes io.Writer, preferredModel string) (llm.Provider, error) {
	// The name is checked before the credential, because resolving first makes a
	// typo report itself as a credentials fault. `manvi probe not-a-provider`
	// answered `credentials: no requirement registered for provider
	// "not-a-provider"`, which sends an operator to look for an API key for a
	// provider that does not exist. The first question is whether this harness
	// has such an adapter at all, and the answer names the ones it does.
	if !knownProvider(name) {
		return nil, fmt.Errorf("unknown provider %q (%s)", name, strings.Join(providerNames(), ", "))
	}
	secret, err := resolver.Resolve(name)
	if err != nil {
		return nil, err
	}
	resolve := func() (credentials.Secret, error) { return secret, nil }

	switch name {
	case anthropic.Name:
		adapter, err := anthropic.NewForWorkspace(env("ANTHROPIC_BASE_URL", ""), anthropicWorkspace(anthropic.Name), resolve)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", credentials.AnthropicWorkspaceEnv, err)
		}
		if err := armAnthropicFallback(adapter, resolver, notes); err != nil {
			return nil, err
		}
		if err := applyWebSearch(adapter, reg); err != nil {
			return nil, err
		}
		return meterHostedProvider(ctx, adapter)
	case xai.Name:
		base, _, err := reg.String(flags.LLMXAIBaseURL)
		if err != nil {
			return nil, err
		}
		return meterHostedProvider(ctx, xai.New(base, resolve))
	case gemini.Name:
		base, _, err := reg.String(flags.LLMGeminiBaseURL)
		if err != nil {
			return nil, err
		}
		return meterHostedProvider(ctx, gemini.New(base, resolve))
	case local.Name:
		cfg, err := localConfig(reg)
		if err != nil {
			return nil, err
		}
		var adapterCredential func() (credentials.Secret, error)
		cfg.BaseURL, adapterCredential = resolveLocalEndpoint(ctx, reg, cfg.BaseURL, resolve, notes, preferredModel)
		// Local models are explicitly zero-cost so USD caps never block them.
		return local.New(cfg, adapterCredential), nil
	case labs.Name:
		socketPath := env(labs.SocketEnvVar, labs.DefaultSocketPath)
		adapter, err := labs.New(socketPath, resolve)
		if err != nil {
			return nil, err
		}
		return meterHostedProvider(ctx, adapter)
	case bedrock.Name:
		region, _, err := reg.String(bedrockRegionKey)
		if err != nil || strings.TrimSpace(region) == "" {
			region = bedrock.DefaultRegion
		}
		// Metered like every hosted provider: bedrock.Adapter routes every HTTP
		// attempt through transport.Client's admission gate and publishes catalog
		// pricing (failing closed for unpriced models).
		return meterHostedProvider(ctx, bedrock.New(bedrock.Config{
			Region: strings.TrimSpace(region),
		}, resolve))
	default:
		return nil, fmt.Errorf("unknown provider %q (%s)", name, strings.Join(providerNames(), ", "))
	}
}

// buildTeamRegistry is the provider registry a session's children are placed
// against: the session's own adapter, and every provider the operator's tiers
// and team name, each built here by buildProvider like the first.
//
// It builds only what was named. A provider no tier and no member names is
// never constructed, so its credential is never required and — for local — no
// server is probed. A provider that was named and cannot be built refuses the
// session, naming the provider: a team whose scouts silently ran on the parent
// because their provider had no key would bill the wrong account and report
// nothing.
//
// Once every adapter exists, each row and member that names a provider is
// checked against the adapter itself. For anthropic, gemini and xai that
// repeats what planTiers checked against the shipped catalogue; for local it is
// the only check there is, because what a local server serves is known only by
// asking it.
func buildTeamRegistry(ctx context.Context, reg *flags.Registry, resolver *credentials.Resolver, notes io.Writer,
	session llm.Provider, table tierTable) (*llm.Registry, error) {
	registry := llm.NewRegistry()
	if err := registry.Register(session); err != nil {
		return nil, err
	}
	for _, name := range table.extraProviders() {
		p, err := buildProvider(ctx, name, reg, resolver, notes, "")
		if err != nil {
			return nil, fmt.Errorf("provider %s, named by the tier profile or team (%s): %w", name, flags.EnvKey(tierPrefix), err)
		}
		if err := registry.Register(p); err != nil {
			return nil, err
		}
	}
	var errs []error
	served := func(what, provider, model string) {
		p, ok := registry.Get(provider)
		if !ok {
			errs = append(errs, fmt.Errorf("%s runs on provider %q, which this session did not build", what, provider))
			return
		}
		if _, ok := p.Capability(model); !ok {
			errs = append(errs, fmt.Errorf("%s runs %q, which provider %q does not serve", what, model, provider))
		}
	}
	for _, r := range table.Rows {
		if r.active(table) && r.Provider != "" {
			served(fmt.Sprintf("tier %s (%s)", r.Tier, r.ModelKey), r.Provider, r.Model)
		}
	}
	for _, m := range table.Roster.Members() {
		served(fmt.Sprintf("team member %q (%s)", m.Name, rosterKey), m.Spec.Provider, m.Spec.Model)
	}
	for _, r := range table.Rows {
		if r.Fallback.Model != "" {
			served(fmt.Sprintf("tier %s fallback (%s)", r.Tier, tierFallbackKey(r.Tier)), r.Fallback.Provider, r.Fallback.Model)
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return registry, nil
}

// armAnthropicFallback gives the adapter the second key when one is set. An
// unset fallback is the ordinary case and changes nothing; a set one with a
// malformed workspace is refused here, as the primary's is, rather than found
// on the turn that needed it.
func armAnthropicFallback(adapter *anthropic.Adapter, resolver *credentials.Resolver, notes io.Writer) error {
	secret, err := resolver.Resolve(credentials.AnthropicFallback)
	var missing *credentials.ErrMissing
	switch {
	case errors.As(err, &missing):
		return nil
	case err != nil:
		return err
	case !secret.Present():
		return nil
	}
	err = adapter.SetFallback(anthropic.Fallback{
		Workspace: anthropicWorkspace(credentials.AnthropicFallback),
		Resolve:   func() (credentials.Secret, error) { return secret, nil },
		OnFailover: func() {
			if notes != nil {
				_, _ = fmt.Fprintf(notes, "anthropic: the primary key's organisation is out of credit; "+
					"this session now sends requests on %s\n", credentials.AnthropicFallbackKeyEnv)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("%s: %w", credentials.AnthropicFallbackWorkspaceEnv, err)
	}
	return nil
}

// localConfig reads the operator's declarations about their own server.
// localConfig assembles the local adapter's declarations from settings.
func localConfig(reg *flags.Registry) (local.Config, error) {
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
		BaseURL:                base,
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

// resolveLocalEndpoint decides which local server this run will talk to.
//
// The shipped llm.local.base_url points at vLLM's port, and most operators
// running a local model are running Ollama on a different one. That default is
// a guess this harness made, not a statement anyone made about their machine,
// so when it is still in force the well-known addresses are scanned and an
// unambiguous answer is used. An address the operator set is used as set: the
// scan does not run at all, because probing alternatives to a value someone
// typed is the harness arguing with its operator about their own machine.
//
// Whatever it decides is written to notes, because an address that was found
// and one that was configured produce the same requests and warrant very
// different confidence — the same reason a discovered context window reports
// its provenance.
//
// The second result is the credential the adapter may use for that address, and
// it is the other half of the rule the scan keeps: a credential goes only to an
// address the operator named. A named address (set by a flag, the environment
// or 'manvi use local', which saves it in the user config) gets the resolver
// unchanged. An address the harness guessed or found never does, so adopting a
// listener cannot also hand it a key; see unnamedEndpointCredential.
func resolveLocalEndpoint(ctx context.Context, reg *flags.Registry, declared string, resolve func() (credentials.Secret, error), notes io.Writer, preferredModel string) (string, func() (credentials.Secret, error)) {
	_, origin, err := reg.String(flags.LLMLocalBaseURL)
	if err != nil {
		// Unreadable settings are not this function's failure to report; the
		// caller already read the same key and would have returned the error.
		// Nothing was established about the address, so nothing is sent to it.
		return declared, nil
	}
	named := localBaseURLNamed(declared, origin)
	res := local.ResolveEndpoint(ctx, local.ResolveOptions{
		Declared:           declared,
		DeclaredByOperator: named,
		Model:              preferredLocalModel(reg, preferredModel),
	})
	if note := res.Note(); note != "" && notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi: %s\n", note)
	}
	if named {
		return res.BaseURL, resolve
	}
	return res.BaseURL, unnamedEndpointCredential(res, resolve, notes)
}

// unnamedEndpointCredential is the credential for an address the operator did
// not name, which is none.
//
// It is not a silent nil. When a credential is configured and a server was
// adopted, the operator is told it was withheld and the one command that
// confirms the address and saves it. When that server answered 401 or 403 it
// needs a key, so a nil resolver would only turn this into an unexplained
// refusal on the first turn; the resolver returned instead fails the request
// with the same explanation. When nothing was adopted there is no destination
// to protect and nothing to say.
func unnamedEndpointCredential(res local.Resolution, resolve func() (credentials.Secret, error), notes io.Writer) func() (credentials.Secret, error) {
	if res.Found == nil {
		return nil
	}
	secret, err := resolve()
	if err != nil || !secret.Present() {
		return nil
	}
	refusal := fmt.Sprintf("not sending the credential in %s to %s: you did not name this address, "+
		"and a key goes only to one you did. To confirm it and send the key, run: manvi use local --base-url %s",
		secret.Source(), res.Found.BaseURL, res.Found.BaseURL)
	if res.Found.AuthRequired {
		return func() (credentials.Secret, error) { return credentials.Secret{}, errors.New("refusing: " + refusal) }
	}
	if notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi: %s\n", refusal)
	}
	return nil
}

// localBaseURLNamed reports whether llm.local.base_url is an address the
// operator wrote down. A setting that is not at its default but is blank (an
// exported-but-empty MANVI_LLM_LOCAL_BASE_URL) names nothing: the address in
// force is then the shipped guess, and treating it as named would send a key to
// it and switch off the scan.
func localBaseURLNamed(base string, origin flags.Origin) bool {
	return origin != flags.OriginDefault && strings.TrimSpace(base) != ""
}

// preferredLocalModel prefers an explicit request model (enhancement record)
// over the operator's named setting. Empty preferred falls back to namedLocalModel.
func preferredLocalModel(reg *flags.Registry, preferred string) string {
	if m := strings.TrimSpace(preferred); m != "" {
		return m
	}
	return namedLocalModel(reg)
}

// namedLocalModel is the model id the operator wrote down, or empty.
//
// Only the explicit sources, in the same order resolveModelFor reads them.
// Discovery is deliberately not consulted: a discovered model is one a server
// offered, and this is called to decide which server to ask.
func namedLocalModel(reg *flags.Registry) string {
	if m := strings.TrimSpace(os.Getenv("MANVI_MODEL")); m != "" {
		return m
	}
	if m, _, err := reg.String(flags.LLMLocalModel); err == nil {
		return strings.TrimSpace(m)
	}
	return ""
}

// knownProvider reports whether this binary has an adapter for a name.
func knownProvider(name string) bool {
	for _, n := range providerNames() {
		if n == name {
			return true
		}
	}
	return false
}

// providerNames lists every provider this binary can construct.
func providerNames() []string {
	return []string{anthropic.Name, bedrock.Name, gemini.Name, labs.Name, local.Name, xai.Name}
}

// probeModel names a model to send `manvi probe` at when the operator did not
// choose one.
//
// The hosted providers have a documented cheap model. The local provider has no
// such thing — the served set is whatever the operator pulled — so it returns
// empty and probe resolves a model the same way a session does.
func probeModel(name string) string {
	switch name {
	case anthropic.Name:
		return "claude-haiku-5-5"
	case bedrock.Name:
		return bedrock.DefaultModel
	case xai.Name:
		return "grok-4.6"
	case gemini.Name:
		return "gemini-3.5-flash-lite"
	case labs.Name:
		return labs.ProbeModel
	default:
		return ""
	}
}

// ModelSource names where a run's model id came from.
//
// It exists for the same reason flags.Origin does: a model someone typed and a
// model the harness worked out lead to the same request and warrant different
// confidence. Once discovery can supply one, a report that cannot say which
// happened is a report that hides its own reasoning.
type ModelSource string

const (
	// SourceEnv is MANVI_MODEL, named for this run.
	SourceEnv ModelSource = "MANVI_MODEL"
	// SourceSetting is the provider's own standing configuration.
	SourceSetting ModelSource = "llm.local.model"
	// SourceTierMain is the main tier of the operator's tier profile, which is
	// the standing answer on anthropic.
	SourceTierMain ModelSource = "llm.tier.main"
	// SourceDiscovered is the server's own answer: it serves exactly one model
	// that could drive a coding turn, so there was nothing to choose.
	SourceDiscovered ModelSource = "discovered"
	// SourceNone accompanies an error, where no model was resolved at all.
	SourceNone ModelSource = ""
)

// resolveModelFor decides which model a run will send.
//
// Precedence is explicit-beats-ambient: MANVI_MODEL is what an operator typed
// for this run, the provider's own setting is standing configuration — the main
// tier on anthropic, llm.local.model on local — and neither being present is an
// error that names what the provider serves rather than a default this harness
// invented. The one model id this binary defaults is the tier profile's, and
// every id in it is checked against the transcribed catalogue before a session
// starts (checkTiers), so it is read from what exists rather than from memory.
func resolveModelFor(ctx context.Context, name string, provider llm.Provider, reg *flags.Registry) (string, ModelSource, error) {
	if m := strings.TrimSpace(os.Getenv("MANVI_MODEL")); m != "" {
		return m, SourceEnv, nil
	}
	if name == anthropic.Name {
		model, _, _, err := mainModel(reg)
		if err != nil {
			return "", SourceNone, err
		}
		if model != "" {
			return model, SourceTierMain, nil
		}
	}
	if name == labs.Name {
		return labs.DefaultModel, SourceSetting, nil
	}
	if name == bedrock.Name {
		if m, _, err := reg.String(bedrockModelKey); err == nil && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), ModelSource(bedrockModelKey), nil
		}
		return bedrock.DefaultModel, ModelSource(bedrockModelKey), nil
	}
	if name == local.Name {
		if m, _, err := reg.String(flags.LLMLocalModel); err == nil && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), SourceSetting, nil
		}
		// A local server that serves exactly one model an agent could run
		// leaves nothing to choose, and refusing to start until the operator
		// types that one name back is ceremony. Where there is a genuine
		// choice this still refuses — picking which weights someone's work
		// runs against is not a default worth holding — but the refusal now
		// says which models were rejected and why, instead of listing every id
		// including the embedding models that were never candidates.
		if adapter, ok := provider.(*local.Adapter); ok {
			survey, err := adapter.Survey(ctx, true)
			if err != nil {
				return "", SourceNone, err
			}
			model, why := local.SoleUsableModel(survey)
			if model != "" {
				return model, SourceDiscovered, nil
			}
			return "", SourceNone, fmt.Errorf("set %s or MANVI_MODEL — %s",
				flags.EnvKey(flags.LLMLocalModel), why)
		}
	}
	models := modelsFor(ctx, name, provider)
	if len(models) == 0 {
		return "", SourceNone, fmt.Errorf("set MANVI_MODEL: provider %q has no catalogued models", name)
	}
	const limit = 12
	shown := models
	suffix := ""
	if len(shown) > limit {
		shown, suffix = shown[:limit], fmt.Sprintf(" and %d more", len(models)-limit)
	}
	remedy := "MANVI_MODEL"
	if name == anthropic.Name {
		remedy += " or " + flags.EnvKey(tierModelKey(agents.TierMain))
	}
	return "", SourceNone, fmt.Errorf("set %s — %s serves: %s%s",
		remedy, name, strings.Join(shown, ", "), suffix)
}

// modelsFor lists what a provider serves, for an error that can name the
// alternatives.
//
// For the hosted adapters this is a transcribed catalogue. For the local one it
// is a live question put to the server, which is why this takes a context and
// a provider rather than just a name: there is no catalogue to read.
func modelsFor(ctx context.Context, name string, provider llm.Provider) []string {
	var models []string
	switch name {
	case anthropic.Name:
		models = anthropic.Models()
	case bedrock.Name:
		models = bedrock.Models()
	case xai.Name:
		models = xai.Models()
	case gemini.Name:
		models = gemini.Models()
	case labs.Name:
		models = labs.Models()
	case local.Name:
		if adapter, ok := provider.(*local.Adapter); ok {
			served, err := adapter.Models(ctx)
			if err != nil {
				// Deliberately dropped: the caller is already building an error
				// about a missing model, and a discovery failure is reported by
				// the adapter itself when the request is assembled. Returning
				// nil here yields "has no catalogued models", which is true.
				return nil
			}
			models = served
		}
	}
	sort.Strings(models)
	return models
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
// Both facts are load-bearing, and localConfig already states why a few lines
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

// --- providers ---

// showProviders reports which model backends could actually be used. It prints
// the source variable and the key's length, never the key: a diagnostic that
// discloses the thing it is diagnosing is a diagnostic nobody can paste into a
// bug report.
func showProviders(ctx context.Context, out io.Writer, reg *flags.Registry) error {
	profile := outputProfile(out)
	th := outputTheme(profile)
	lines := providerLines(providerRows(ctx, reg), th)
	if footer := activeProviderLine(reg, th); footer != nil {
		lines = append(lines, nil, footer)
	}
	return writeStyled(out, profile, lines)
}

// describeActiveModel reports the configured model and its origin for provider
// without issuing network probes. An empty model means none is explicitly set
// (e.g. local auto-discovery or unset MANVI_MODEL on gemini/xai).
func describeActiveModel(reg *flags.Registry, provider string) (model, origin string) {
	if m := strings.TrimSpace(os.Getenv("MANVI_MODEL")); m != "" {
		return m, "env MANVI_MODEL"
	}
	if reg == nil {
		return "", ""
	}
	switch provider {
	case anthropic.Name:
		if _, ok := reg.Def(tierModelKey(agents.TierMain)); ok {
			if m, _, from, err := mainModel(reg); err == nil && m != "" {
				return m, from
			}
		}
		if def, ok := agents.DefaultTierProfile()[agents.TierMain]; ok && def.Model != "" {
			return def.Model, string(flags.OriginDefault)
		}
	case labs.Name:
		return labs.DefaultModel, string(flags.OriginDefault)
	case local.Name:
		if m, orig, err := reg.String(flags.LLMLocalModel); err == nil && strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m), string(orig)
		}
	}
	return "", ""
}

func activeProviderLine(reg *flags.Registry, th tui.Theme) render.Line {
	if reg == nil {
		return nil
	}
	provider, origin, err := reg.String(flags.LLMDefaultProvider)
	if err != nil || provider == "" {
		return nil
	}
	base, strong := render.Style{}, render.Style{Attrs: render.Bold}
	muted := onTerminal(th.Muted())
	line := render.Styled("  default provider: ", muted).Append(provider, strong)
	model, modelOrigin := describeActiveModel(reg, provider)
	if model != "" {
		line = line.Append(" · ", muted).Append(model, base).Append(fmt.Sprintf(" (%s)", modelOrigin), muted)
	} else {
		line = line.Append(fmt.Sprintf(" (%s)", origin), muted)
	}
	return line
}

// anthropicAccountsHint returns a hint when anthropic has no API key in the
// environment but ~/.anthropic-accounts exists on this machine — the common
// case when ~/.local/bin/manvi is invoked directly rather than through the
// shell wrapper or anthropic-account exec.
func anthropicAccountsHint() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	path := filepath.Join(home, ".anthropic-accounts")
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	return fmt.Sprintf("accounts found in %s; run via 'manvi' shell wrapper or 'anthropic-account exec -- manvi ...' to inject Keychain credentials", path)
}

// stateNotSet is a provider whose credential is simply absent: not a fault,
// so it is drawn quieter than unavailable or misconfigured.
const stateNotSet = "not set"

// providerRow is what `manvi providers` found for one backend, before any of
// it is styled.
type providerRow struct {
	name  string
	state string
	// source is the variable the credential came from; facts follow it.
	source string
	facts  []string
	// setVars are the variables any one of which would supply the missing
	// credential, and doc is where such a key is issued.
	setVars []string
	doc     string
	hint    string
}

// providerRows answers for every registered provider, ready ones first.
func providerRows(ctx context.Context, reg *flags.Registry) []providerRow {
	statuses := credentials.NewResolver().Statuses()
	rows := make([]providerRow, 0, len(statuses))
	for _, status := range statuses {
		if status.Provider == credentials.AnthropicFallback {
			// A second key the anthropic adapter holds, not a backend: it is
			// reported on the anthropic row, below, rather than counted as a
			// provider that could be "ready".
			continue
		}
		row := providerRow{name: status.Provider}
		switch {
		case status.Provider == labs.Name:
			r := labsReadiness()
			row.state, row.facts = r.State, []string{r.Detail}
		case status.Provider == local.Name:
			// The local provider's readiness is not a credential question. Its
			// servers are on loopback and ignore authorisation, so a credential
			// line reported "unavailable" for a provider that was working — the
			// one report an operator most needed to be right, since local is the
			// provider they are least likely to have configured on purpose.
			r := localReadiness(ctx, reg)
			row.state, row.facts = r.State, []string{r.Detail}
		case status.Present:
			row.state, row.source = stateReady, status.Source
			if status.Length > 0 {
				// A key found by its presence (the Keychain's) was not read, so
				// it has no length to report.
				row.facts = []string{plural(status.Length, "char")}
			}
			if status.Provider == anthropic.Name {
				// Reported here because a workspace the API will refuse is the
				// difference between a key that works and one that 400s.
				id, err := anthropic.ParseWorkspaceID(anthropicWorkspace(anthropic.Name))
				switch {
				case err != nil:
					row.state, row.facts = stateMisconfigured, []string{credentials.AnthropicWorkspaceEnv + ": " + err.Error()}
				case id != "":
					row.facts = append(row.facts, "workspace "+id)
				}
			}
		case len(status.EnvVars) > 0:
			row.state, row.setVars, row.doc = stateNotSet, status.EnvVars, status.Doc
			if status.Provider == anthropic.Name {
				row.hint = anthropicAccountsHint()
			}
		default:
			row.state, row.facts = stateUnavailable, []string{status.Detail}
		}
		if status.Provider == anthropic.Name {
			// Outside the Present case so a fallback set beside a missing
			// primary is still reported, as doctor reports it.
			if facts, fault := anthropicFallbackFacts(statuses, status.Present); fault != "" {
				row.state = stateMisconfigured
				row.facts = append(row.facts, fault)
			} else {
				row.facts = append(row.facts, facts...)
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return rows[i].state == stateReady && rows[j].state != stateReady
	})
	return rows
}

// anthropicFallbackFacts describes the second Anthropic key from the statuses
// — where it came from, its length and its workspace, never its value — or
// names the fault that would make buildProvider refuse it. It answers for
// both `manvi providers` and `manvi doctor`, so the two cannot disagree.
// primaryPresent says whether the anthropic key itself is set: "no fallback"
// is worth saying only about a key that could otherwise be used, and a
// fallback beside no primary is never reached.
func anthropicFallbackFacts(statuses []credentials.Status, primaryPresent bool) (facts []string, fault string) {
	var fallback credentials.Status
	for _, s := range statuses {
		if s.Provider == credentials.AnthropicFallback {
			fallback = s
		}
	}
	if !fallback.Present {
		switch {
		case strings.TrimSpace(os.Getenv(credentials.AnthropicFallbackWorkspaceEnv)) != "":
			return nil, credentials.AnthropicFallbackWorkspaceEnv + " is set but " +
				credentials.AnthropicFallbackKeyEnv + " is not, so there is no fallback for it to scope"
		case primaryPresent:
			return []string{"no fallback key (" + credentials.AnthropicFallbackKeyEnv + ")"}, ""
		}
		return nil, ""
	}
	if !primaryPresent {
		return nil, credentials.AnthropicFallbackKeyEnv + " is set but the primary key is not; " +
			"the fallback is used only after the primary is refused for credit"
	}
	id, err := anthropic.ParseWorkspaceID(anthropicWorkspace(credentials.AnthropicFallback))
	if err != nil {
		return nil, credentials.AnthropicFallbackWorkspaceEnv + ": " + err.Error()
	}
	fact := "fallback from " + fallback.Source
	if fallback.Length > 0 {
		fact += " (" + plural(fallback.Length, "char") + ")"
	}
	if id != "" {
		fact += " in workspace " + id
	}
	return []string{fact}, ""
}

// providerLines lays the rows out as a table: a status mark, the provider, its
// state, and what was found or what to set — with where to get a key on a
// line of its own beneath.
func providerLines(rows []providerRow, th tui.Theme) []render.Line {
	g := th.Glyphs()
	// Body text keeps the terminal's own foreground: the theme's is chosen for
	// the face's painted background, and on a light terminal the dark theme's
	// near-white would vanish.
	base, strong := render.Style{}, render.Style{Attrs: render.Bold}
	accent, muted, subtle := onTerminal(th.AccentStyle()), onTerminal(th.Muted()), onTerminal(th.Subtle())

	mark := func(state string) (string, render.Style) {
		switch state {
		case stateReady:
			return g.Pass, onTerminal(th.Status(tui.StatusPass))
		case stateNotSet:
			return g.Bullet, subtle
		}
		return g.Warn, onTerminal(th.Status(tui.StatusWarn))
	}

	ready, markW, nameW, stateW := 0, 0, 0, 0
	for _, row := range rows {
		if row.state == stateReady {
			ready++
		}
		glyph, _ := mark(row.state)
		markW = max(markW, render.StringWidth(glyph))
		nameW = max(nameW, render.StringWidth(row.name))
		stateW = max(stateW, render.StringWidth(row.state))
	}

	lines := []render.Line{
		render.Styled("providers", accent).Append("  ", base).
			Append(fmt.Sprintf("%d of %d ready", ready, len(rows)), muted),
		nil,
	}
	for _, row := range rows {
		glyph, glyphStyle := mark(row.state)
		stateStyle := glyphStyle
		if row.state == stateNotSet {
			stateStyle = muted
		}
		line := render.Styled("  ", base).
			Concat(render.Styled(glyph, glyphStyle).Pad(markW, base)).Append(" ", base).
			Concat(render.Styled(row.name, strong).Pad(nameW, base)).Append("  ", base).
			Concat(render.Styled(row.state, stateStyle).Pad(stateW, base)).Append("  ", base)
		indent := line.Width()

		sep := ""
		if row.source != "" {
			line = line.Append(row.source, base)
			sep = " · "
		}
		for _, fact := range row.facts {
			line = line.Append(sep+fact, muted)
			sep = " · "
		}
		for i, v := range row.setVars {
			switch {
			case i == 0:
				// After a fact, the same separator the facts use; run straight on
				// it read as one sentence ("…manvi …'set ANTHROPIC_API_KEY").
				line = line.Append(sep+"set ", muted)
			case i == len(row.setVars)-1:
				line = line.Append(" or ", muted)
			default:
				line = line.Append(", ", muted)
			}
			line = line.Append(v, base)
		}
		lines = append(lines, line)
		if row.doc != "" {
			lines = append(lines, render.Styled(strings.Repeat(" ", indent), base).Append(row.doc, subtle))
		}
		if row.hint != "" {
			lines = append(lines, render.Styled(strings.Repeat(" ", indent), base).Append(row.hint, subtle))
		}
	}
	return lines
}

// plural is "1 char" and "2 chars".
func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// readiness is one provider's answer to "could a turn run on this now": a
// one-word state and the detail behind it.
type readiness struct {
	State  string // stateReady, stateUnavailable or stateMisconfigured
	Detail string
}

const (
	stateReady         = "ready"
	stateUnavailable   = "unavailable"
	stateMisconfigured = "misconfigured"
)

// String is the one-line form doctor prints.
func (r readiness) String() string { return r.State + " — " + r.Detail }

// describeLocalReadiness is localReadiness as one line.
func describeLocalReadiness(ctx context.Context, reg *flags.Registry) string {
	return localReadiness(ctx, reg).String()
}

// localReadiness reports whether a local model server can be reached, which is
// what "ready" means for this provider.
//
// It is bounded tightly and never fails the command: `manvi providers` is a
// configuration report, and a scan that could not finish must degrade to
// saying so rather than turn the whole listing into an error.
func localReadiness(ctx context.Context, reg *flags.Registry) readiness {
	// Settings first, before any server is contacted.
	//
	// doctor is the one command whose whole job is "is my configuration
	// sound", and it used to answer "ready" for a configuration no turn could
	// use: MANVI_LLM_LOCAL_TEMPERATURE=0.7x reported two healthy servers and
	// exited 0, leaving the failure to arrive on the first turn instead. A
	// server answering on a port says nothing about whether the sampling
	// settings will encode, so both questions are asked and the one that
	// cannot be satisfied is the one reported.
	//
	// localConfig is the same resolution a real run performs, so this cannot
	// drift from what it is certifying.
	if _, err := localConfig(reg); err != nil {
		return readiness{stateMisconfigured, err.Error()}
	}

	declared, origin, err := reg.String(flags.LLMLocalBaseURL)
	if err != nil {
		return readiness{stateUnavailable, err.Error()}
	}
	resolver := credentials.NewResolver()
	resolve := func() (credentials.Secret, error) { return resolver.Resolve(local.Name) }

	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	// A pinned address is asked through Scan rather than surveyed directly, so
	// that it inherits the one-attempt policy speculative probes use. A
	// readiness report is not a request that has to succeed, and retrying a
	// refused loopback connection four times made `manvi doctor` sit for three
	// seconds to print a line it already knew.
	pinned := localBaseURLNamed(declared, origin)
	opts := local.ScanOptions{Credential: resolve, IncludeIdle: true}
	if pinned {
		opts.Endpoints = []local.Endpoint{{BaseURL: declared, Named: true}}
	}
	return localReadinessOf(local.Scan(probeCtx, opts), declared, origin, pinned)
}

// localReadinessOf judges what a scan found, apart from the scan so the
// judgement can be tested on servers that are not running.
func localReadinessOf(servers []local.Server, declared string, origin flags.Origin, pinned bool) readiness {
	switch {
	case len(servers) == 0 && pinned:
		return readiness{stateUnavailable, fmt.Sprintf("nothing answered %s (%s)", declared, origin)}
	case len(servers) == 0:
		return readiness{stateUnavailable, "no local server answered; run 'manvi local'"}
	case len(servers) == 1 && servers[0].AuthRequired && pinned:
		return readiness{stateUnavailable, fmt.Sprintf("%s answered but refused the request (401/403); check the key the local provider reads (%s)",
			declared, local.DedicatedCredentialEnvVar)}
	case len(servers) == 1 && servers[0].AuthRequired:
		return readiness{stateUnavailable, fmt.Sprintf("%s requires a credential; run 'manvi use local --base-url %s' to confirm it",
			servers[0].BaseURL, servers[0].BaseURL)}
	case len(servers) == 1 && len(servers[0].Models) == 0:
		// Answered, which is not the same as nothing answering: the fix is a
		// pulled or loaded model, not a started server.
		return readiness{stateUnavailable, fmt.Sprintf("%s answered but serves no models; pull or load a model", servers[0].BaseURL)}
	case len(servers) == 1:
		return readiness{stateReady, fmt.Sprintf("%s, %d model(s)", servers[0].Describe(), len(servers[0].Models))}
	}
	serving := 0
	for _, s := range servers {
		if len(s.Models) > 0 {
			serving++
		}
	}
	if serving == 0 {
		// Every one answered with nothing loaded (or wants a key first): no
		// turn can run on any of them, which is not ready.
		return readiness{stateUnavailable, fmt.Sprintf("%d servers answered but none listed models (no models loaded, or a credential is needed); run 'manvi local'", len(servers))}
	}
	return readiness{stateReady, fmt.Sprintf("%d servers found, %d serving models; run 'manvi local'", len(servers), serving)}
}

// labsReadiness reports whether the VM-local metered Bedrock proxy Unix socket
// is present and reachable. On a local laptop the socket is absent and labs-vm
// reports as not set (sandboxed VM only).
func labsReadiness() readiness {
	raw := env(labs.SocketEnvVar, labs.DefaultSocketPath)
	clean, err := labs.ValidateSocketPath(raw)
	if err != nil {
		return readiness{stateMisconfigured, err.Error()}
	}
	if err := labs.CheckSocketAvailable(clean); err != nil {
		return readiness{stateNotSet, "sandboxed Labs VM only (" + clean + " absent)"}
	}
	return readiness{stateReady, "metered Bedrock proxy socket " + clean}
}
