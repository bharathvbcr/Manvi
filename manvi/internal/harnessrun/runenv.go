package harnessrun

import (
	"context"
	"fmt"
	"io"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// RunEnv holds the validated provider, model registry, resolved model, effort
// settings, and credential scrubber for a model-driven run.
type RunEnv struct {
	ProviderName  string
	Provider      llm.Provider
	Models        *llm.Registry
	Model         string
	Effort        string
	EffortCeiling string
	Scrubber      *credentials.Scrubber
}

// RunEnvHooks allows callers to customize optional steps of BuildRunEnv
// (such as tier/team registry expansion, session LLM service registration, or
// injecting a mock/replay provider in tests) while keeping effort and
// capability validation in one shared owner.
type RunEnvHooks struct {
	// ProviderOverride, when non-nil, bypasses BuildProvider (useful for
	// deterministic replay/mock tests).
	ProviderOverride llm.Provider
	// ModelOverride, when non-empty, overrides flag/env model resolution.
	ModelOverride string
	// EffortOverride, when non-empty, overrides effort resolution.
	EffortOverride string
	// EffortCeilingOverride, when non-empty, overrides effort ceiling resolution.
	EffortCeilingOverride string
	ProviderHooks         ProviderHooks
	// AfterProvider is invoked right after the provider is constructed (for
	// tier checks and building a multi-provider team registry). When nil, a
	// single-provider llm.Registry containing provider is used.
	AfterProvider func(ctx context.Context, providerName string, provider llm.Provider, resolver *credentials.Resolver) (*llm.Registry, error)
	// RegisterLLM optionally registers team onto the session's plugin kernel.
	RegisterLLM func(pipeline *tools.Registry, team *llm.Registry) (*llm.Registry, error)
	// ResolveModel optionally overrides model resolution.
	ResolveModel func(ctx context.Context, providerName string, provider llm.Provider, reg *flags.Registry) (string, error)
	// ResolveEffort optionally overrides effort resolution.
	ResolveEffort func(reg *flags.Registry, providerName string) (string, error)
	// NewScrubber optionally overrides credential scrubber construction.
	NewScrubber func(resolver *credentials.Resolver) *credentials.Scrubber
}

// BuildRunEnv resolves a run's provider and model from the flag registry,
// registers the provider registry, and validates effort and effort ceiling
// against the model's declared capabilities before any model is contacted.
func BuildRunEnv(
	ctx context.Context,
	notes io.Writer,
	reg *flags.Registry,
	pipeline *tools.Registry,
	hooks RunEnvHooks,
) (RunEnv, error) {
	if notes == nil {
		notes = io.Discard
	}
	resolver := credentials.NewResolver()

	var (
		providerName string
		provider     llm.Provider
		err          error
	)
	if hooks.ProviderOverride != nil {
		provider = hooks.ProviderOverride
		providerName = provider.Name()
	} else {
		providerName, _, err = reg.String(flags.LLMDefaultProvider)
		if err != nil {
			return RunEnv{}, err
		}
		provider, err = BuildProvider(ctx, providerName, reg, resolver, notes, hooks.ModelOverride, hooks.ProviderHooks)
		if err != nil {
			return RunEnv{}, err
		}
	}

	var team *llm.Registry
	if hooks.AfterProvider != nil {
		team, err = hooks.AfterProvider(ctx, providerName, provider, resolver)
		if err != nil {
			return RunEnv{}, err
		}
	} else {
		team = llm.NewRegistry()
		if err := team.Register(provider); err != nil {
			return RunEnv{}, err
		}
	}

	models := team
	if hooks.RegisterLLM != nil {
		models, err = hooks.RegisterLLM(pipeline, team)
		if err != nil {
			return RunEnv{}, err
		}
	}

	model := hooks.ModelOverride
	if model == "" {
		if hooks.ResolveModel != nil {
			model, err = hooks.ResolveModel(ctx, providerName, provider, reg)
		} else {
			model, err = DefaultResolveModel(providerName, provider, reg)
		}
		if err != nil {
			return RunEnv{}, err
		}
	}

	effort := hooks.EffortOverride
	if effort == "" {
		if hooks.ResolveEffort != nil {
			effort, err = hooks.ResolveEffort(reg, providerName)
			if err != nil {
				return RunEnv{}, err
			}
		} else if e, _, rErr := reg.String(flags.LLMEffort); rErr == nil {
			effort = e
		}
	}

	effortCeiling := hooks.EffortCeilingOverride
	if effortCeiling == "" {
		effortCeiling, _, err = reg.String(flags.LLMEffortCeiling)
		if err != nil {
			return RunEnv{}, err
		}
	}

	if effort != "" || effortCeiling != "" {
		if capability, ok := provider.Capability(model); ok {
			if verr := capability.Validate(llm.Request{Model: model, Effort: effort}); verr != nil {
				return RunEnv{}, verr
			}
			if _, verr := agent.PlanEffort(capability, effort, effortCeiling); verr != nil {
				return RunEnv{}, fmt.Errorf("%s=%s: %w", flags.EnvKey(flags.LLMEffortCeiling), effortCeiling, verr)
			}
		}
	}

	var scrubber *credentials.Scrubber
	if hooks.NewScrubber != nil {
		scrubber = hooks.NewScrubber(resolver)
	} else {
		scrubber = credentials.NewScrubber()
		scrubber.WatchAll(resolver)
		awsprofile.Redact(scrubber)
	}

	return RunEnv{
		ProviderName:  providerName,
		Provider:      provider,
		Models:        models,
		Model:         model,
		Effort:        effort,
		EffortCeiling: effortCeiling,
		Scrubber:      scrubber,
	}, nil
}
