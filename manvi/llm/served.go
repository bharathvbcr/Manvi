package llm

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
)

// Served is what a hosted adapter serves: the catalogue it shipped with, and
// the models a host declared after that.
//
// The catalogue refuses an unknown model because a permissive default would let
// a typo reach the API. A host that has read the provider's own model list knows
// more than a typo does, and without this it could not use a model released
// after the binary was built: every new id meant a new catalogue entry, a pin
// move and a rebuild. Declare is that host's statement. It names the model and
// its limits, so nothing here is guessed.
//
// The zero value of declared is ready to use, and Served is safe for concurrent
// use.
type Served struct {
	// Adapter is the provider name every descriptor carries.
	Adapter string
	// Shipped is the verified catalogue. It always wins: a declaration for a
	// model it lists changes nothing.
	Shipped Catalogue

	mu       sync.RWMutex
	declared Catalogue
}

// ErrDeclaration is a descriptor Declare refuses.
var ErrDeclaration = errors.New("model declaration refused")

// Declare adds c to what the adapter serves, replacing an earlier declaration
// for the same model. A model the shipped catalogue lists keeps its verified
// descriptor, and that is not an error: the host's list and the catalogue will
// overlap. Both limits are required, because the budget ledger bounds a
// reservation by them.
func (s *Served) Declare(c Capability) error {
	switch {
	case c.Model == "":
		return fmt.Errorf("%w: %s: no model named", ErrDeclaration, s.Adapter)
	case c.Provider != "" && c.Provider != s.Adapter:
		return fmt.Errorf("%w: %s: %q is declared for provider %q", ErrDeclaration, s.Adapter, c.Model, c.Provider)
	case c.ContextWindow <= 0 || c.MaxOutputTokens <= 0:
		return fmt.Errorf("%w: %s: %q needs a context window and an output limit", ErrDeclaration, s.Adapter, c.Model)
	case c.MaxOutputTokens > c.ContextWindow:
		return fmt.Errorf("%w: %s: %q declares more output (%d) than context (%d)", ErrDeclaration, s.Adapter, c.Model, c.MaxOutputTokens, c.ContextWindow)
	case len(c.EffortLevels) > 0 && !c.SupportsReasoning:
		return fmt.Errorf("%w: %s: %q declares effort levels without reasoning", ErrDeclaration, s.Adapter, c.Model)
	}
	if _, ok := s.Shipped[c.Model]; ok {
		return nil
	}
	c.Provider = s.Adapter
	c.EffortLevels = slices.Clone(c.EffortLevels)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.declared == nil {
		s.declared = Catalogue{}
	}
	s.declared[c.Model] = c
	return nil
}

// Lookup returns the descriptor for a model, shipped first, or false when
// neither the catalogue nor a host names it.
func (s *Served) Lookup(model string) (Capability, bool) {
	if c, ok := s.Shipped.Lookup(model); ok {
		return c, true
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.declared.Lookup(model)
}

// Models lists every model served, declared ones included, sorted.
func (s *Served) Models() []string { return s.all().Models() }

// Validate is Catalogue.Validate over everything served.
func (s *Served) Validate(req Request) error { return s.all().Validate(s.Adapter, req) }

func (s *Served) all() Catalogue {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.declared) == 0 {
		return s.Shipped
	}
	out := maps.Clone(s.Shipped)
	maps.Copy(out, s.declared)
	return out
}
