package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// runEnv is what a command that drives a model needs and that does not depend on
// what it asks the model: the provider, the model registry, where the session's
// model and effort resolve to, the tier profile, and the scrubber that guards
// what comes back.
//
// It is the one owner of that setup. `manvi run` and `manvi reflect` both build
// it here, so a check added to it — the effort validation was the last — reaches
// both, instead of one of them quietly lacking it.
type runEnv struct {
	providerName  string
	provider      llm.Provider
	tiers         tierTable
	models        *llm.Registry
	model         string
	effort        string
	effortCeiling string
	scrubber      *credentials.Scrubber
}

// subAgentConfig is what a sub-agent runner is attached with for this run: the
// provider, models and tool surface every child shares. The caller adds what
// only it knows — the system prompt a child inherits and the sink its evidence
// is forwarded to.
func (e runEnv) subAgentConfig(reg *flags.Registry, pipeline *tools.Registry, native *devcouncil.Registry,
	meter *subAgentMeter, coreOnly bool) subAgentConfig {
	return subAgentConfig{
		provider:        e.provider,
		models:          e.models,
		model:           e.model,
		effort:          e.effort,
		effortCeiling:   e.effortCeiling,
		tiers:           e.tiers.Profile(),
		roster:          e.tiers.Roster,
		fallbacks:       e.tiers.Fallbacks(),
		registry:        pipeline,
		native:          native,
		meter:           meter,
		coreToolsOnly:   coreOnly,
		assertInvariant: assertInvariant(reg),
	}
}

// buildRunEnv resolves a run's provider and model from the flag registry and
// registers the provider on pipeline. It validates what can be validated before
// any model is contacted: a tier the provider cannot serve, price or run at its
// effort, and an effort or effort ceiling the model does not accept, are
// configuration mistakes, and found here they name the setting instead of
// arriving as a refused request mid-way through the work.
//
// ctx bounds the provider build, which can probe a local server for its address
// and wait on the spend ledger's lock.
func buildRunEnv(ctx context.Context, notes io.Writer, reg *flags.Registry, pipeline *tools.Registry) (runEnv, error) {
	var tiers tierTable
	shared, err := harnessrun.BuildRunEnv(ctx, notes, reg, pipeline, harnessrun.RunEnvHooks{
		ProviderHooks: harnessrun.ProviderHooks{
			AnthropicWorkspace:   anthropicWorkspace,
			ArmAnthropicFallback: armAnthropicFallback,
			ApplyWebSearch:       applyWebSearch,
			MeterHosted:          meterHostedProvider,
			LocalConfig:          localConfig,
			ResolveLocalEndpoint: resolveLocalEndpoint,
		},
		AfterProvider: func(ctx context.Context, providerName string, provider llm.Provider, resolver *credentials.Resolver) (*llm.Registry, error) {
			var tErr error
			tiers, tErr = checkTiers(reg, providerName)
			if tErr != nil {
				return nil, tErr
			}
			if set := tiers.inactiveOverrides(); len(set) > 0 {
				if _, wErr := fmt.Fprintf(notes, "manvi: %s set, but the tier profile applies on %s only and this run is on %s\n",
					strings.Join(set, ", "), anthropic.Name, providerName); wErr != nil {
					return nil, wErr
				}
			}
			return buildTeamRegistry(ctx, reg, resolver, notes, provider, tiers)
		},
		RegisterLLM: registerSessionLLM,
		ResolveModel: func(ctx context.Context, providerName string, provider llm.Provider, reg *flags.Registry) (string, error) {
			model, _, mErr := resolveModelFor(ctx, providerName, provider, reg)
			return model, mErr
		},
		ResolveEffort: func(reg *flags.Registry, providerName string) (string, error) {
			effort, _, _, eErr := mainEffort(reg, providerName)
			return effort, eErr
		},
		NewScrubber: newArmedScrubber,
	})
	if err != nil {
		return runEnv{}, err
	}
	return runEnv{
		providerName:  shared.ProviderName,
		provider:      shared.Provider,
		tiers:         tiers,
		models:        shared.Models,
		model:         shared.Model,
		effort:        shared.Effort,
		effortCeiling: shared.EffortCeiling,
		scrubber:      shared.Scrubber,
	}, nil
}
