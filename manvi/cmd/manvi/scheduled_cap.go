package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

// requireDollarCap refuses a run nobody is watching unless a dollar limit
// applies to every hosted model the attached session can call. Local models
// cost nothing and need none. It makes no request to any model.
func requireDollarCap(ctx context.Context, at attached) error {
	type placement struct{ provider, model string }
	calls := []placement{{at.provider.Name(), at.model}}
	add := func(s agents.TierSpec) {
		if s.Model == "" {
			return
		}
		if s.Provider == "" {
			s.Provider = at.provider.Name()
		}
		calls = append(calls, placement{s.Provider, s.Model})
	}
	for _, s := range at.tiers {
		add(s)
	}
	for _, m := range at.roster.Members() {
		add(m.Spec)
	}
	for _, s := range at.fallbacks {
		add(s)
	}
	var hosted []placement
	for _, c := range calls {
		if c.provider != local.Name {
			hosted = append(hosted, c)
		}
	}
	if len(hosted) == 0 {
		return nil
	}

	refusal := fmt.Sprintf("no dollar limit applies to the hosted model %s/%s: set %s (or %s, or %s) where manvi serve runs, or arm a Waylode spend cap",
		hosted[0].provider, hosted[0].model, envBudgetDaily, envBudgetRun, envAnthropicBudget)

	// The ledger caps. A host budget authority replaces them
	// (meterHostedProvider), and it only admits or refuses: it states no limit
	// this process can see.
	if activeHostBudgetAuthorizer() == nil {
		usable, err := ledgerCapUsable(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", refusal, err)
		}
		if usable {
			return nil
		}
	}

	// The spend breaker counts only priced steps, so it bounds nothing for a
	// model with no price.
	armed, err := agent.SpendCapSet("")
	if err != nil {
		return fmt.Errorf("%s: %w", refusal, err)
	}
	if !armed {
		return errors.New(refusal)
	}
	for _, c := range hosted {
		p := at.provider
		if c.provider != p.Name() {
			found, ok := at.registry.Get(c.provider)
			if !ok {
				return fmt.Errorf("%s: provider %s was not built", refusal, c.provider)
			}
			p = found
		}
		if stepPrice(p, c.model) == nil {
			return fmt.Errorf("%s: %s/%s has no price, so the Waylode spend cap cannot count it", refusal, c.provider, c.model)
		}
	}
	return nil
}

// ledgerCapUsable reports whether a MANVI_BUDGET_* cap is set and its ledger
// opens, by the functions meterProvider enforces it with.
func ledgerCapUsable(ctx context.Context) (bool, error) {
	limits, configured, err := resolveBudgetLimits()
	if err != nil || !configured {
		return false, err
	}
	if limits.DailyNanoUSD <= 0 && limits.RunNanoUSD <= 0 && limits.LifetimeNanoUSD <= 0 {
		return false, nil
	}
	path, err := budgetLedgerPath()
	if err != nil {
		return false, err
	}
	if _, err := budget.OpenWithLimits(ctx, path, limits); err != nil {
		return false, err
	}
	return true, nil
}

// unattendedCapWarning says at /schedule time that the wake-up would be refused
// as things stand here. The schedule is kept: the daemon decides from its own
// environment when it fires.
func (h *harnessHost) unattendedCapWarning(ctx context.Context, s *tuiSession) string {
	at := s.attachment()
	if at.provider == nil {
		var err error
		if at, err = h.wouldAttach(ctx); err != nil {
			return "warning: could not check that this wake-up has a dollar limit: " + err.Error()
		}
	}
	if err := requireDollarCap(ctx, at); err != nil {
		return "warning: this wake-up would be refused: " + err.Error()
	}
	return ""
}

// wouldAttach builds what a turn would attach, for a session with no provider
// yet, and leaves the session as it is.
func (h *harnessHost) wouldAttach(ctx context.Context) (attached, error) {
	if h.reg == nil {
		return attached{}, errors.New("no settings are loaded")
	}
	name, _, err := h.reg.String(flags.LLMDefaultProvider)
	if err != nil {
		return attached{}, err
	}
	resolver, _ := h.creds()
	provider, err := buildProvider(ctx, name, h.reg, resolver, io.Discard, "")
	if err != nil {
		return attached{}, err
	}
	tiers, err := checkTiers(h.reg, name)
	if err != nil {
		return attached{}, err
	}
	registry, err := buildTeamRegistry(ctx, h.reg, resolver, io.Discard, provider, tiers)
	if err != nil {
		return attached{}, err
	}
	h.creds()
	model, _, err := resolveModelFor(ctx, name, provider, h.reg)
	if err != nil {
		return attached{}, err
	}
	return attached{
		provider: provider, registry: registry, model: model,
		tiers: tiers.Profile(), roster: tiers.Roster, fallbacks: tiers.Fallbacks(),
	}, nil
}
