package main

import (
	"fmt"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
)

// The hosted web search tool is the one place query text the model chose leaves
// this machine for a third party, so both of its settings are operator scope:
// never read from the repository's config.yaml, which ships with a clone and
// can be written by an agent. Defined here, beside the tier keys, because this
// harness alone reads them.
const (
	webSearchKey        = clidocs.WebSearchKey
	webSearchMaxUsesKey = clidocs.WebSearchMaxUsesKey

	webSearchOn  = clidocs.WebSearchOn
	webSearchOff = clidocs.WebSearchOff

	// defaultWebSearchMaxUses is the per-request bound when search is on and
	// the operator named none. Single-fact lookups use one to three.
	defaultWebSearchMaxUses = clidocs.DefaultWebSearchMaxUses
)

func webSearchFlagDefs() []flags.Def {
	return clidocs.WebSearchFlagDefs()
}

// isWebSearchKey reports whether key is one of the two web search settings.
func isWebSearchKey(key string) bool { return clidocs.IsWebSearchKey(key) }

// applyWebSearch turns the adapter's hosted search tool on as the registry says.
// A registry that does not define the setting (the bare harness registry) leaves
// it off, the safe direction for a setting that widens network reach; one that
// defines it and cannot read it is an error, so a broken setting is seen. A value
// that is on and out of range is refused rather than clamped, because the bound
// is what the operator is paying for.
func applyWebSearch(adapter *anthropic.Adapter, reg *flags.Registry) error {
	if _, defined := reg.Def(webSearchKey); !defined {
		return nil
	}
	mode, _, err := reg.String(webSearchKey)
	if err != nil {
		return fmt.Errorf("%s: %w", webSearchKey, err)
	}
	if mode != webSearchOn {
		return nil
	}
	uses, _, err := reg.Int(webSearchMaxUsesKey)
	if err != nil {
		return fmt.Errorf("%s: %w", webSearchMaxUsesKey, err)
	}
	if uses < 1 || uses > anthropic.MaxWebSearchUses {
		return fmt.Errorf("%s=%d: web search is on and its bound must be 1 to %d", webSearchMaxUsesKey, uses, anthropic.MaxWebSearchUses)
	}
	return adapter.SetWebSearch(uses)
}
