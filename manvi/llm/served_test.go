package llm

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
)

func servedFixture() *Served {
	return &Served{Adapter: "fake", Shipped: Catalogue{
		"shipped": {Provider: "fake", Model: "shipped", ContextWindow: 100, MaxOutputTokens: 10},
	}}
}

func TestDeclaredModelIsServedAndUnknownStaysRefused(t *testing.T) {
	s := servedFixture()
	if err := s.Validate(Request{Model: "new"}); err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("before: %v", err)
	}
	levels := []string{"low"}
	if err := s.Declare(Capability{Model: "new", ContextWindow: 200, MaxOutputTokens: 20, SupportsReasoning: true, EffortLevels: levels}); err != nil {
		t.Fatal(err)
	}
	levels[0] = "mutated"
	c, ok := s.Lookup("new")
	if !ok || c.Provider != "fake" || !slices.Equal(c.EffortLevels, []string{"low"}) {
		t.Errorf("declared = %+v %v", c, ok)
	}
	if err := s.Validate(Request{Model: "new", MaxTokens: 20, Effort: "low"}); err != nil {
		t.Errorf("within its limits: %v", err)
	}
	if err := s.Validate(Request{Model: "new", MaxTokens: 21}); err == nil {
		t.Error("the declared output limit is not enforced")
	}
	if err := s.Validate(Request{Model: "nwe"}); err == nil {
		t.Error("a typo is served")
	}
	if got := s.Models(); !slices.Equal(got, []string{"new", "shipped"}) {
		t.Errorf("models = %v", got)
	}
	if len(s.Shipped) != 1 {
		t.Errorf("a declaration changed the shipped catalogue: %v", s.Shipped)
	}
}

func TestShippedDescriptorWinsOverADeclaration(t *testing.T) {
	s := servedFixture()
	if err := s.Declare(Capability{Model: "shipped", ContextWindow: 9999, MaxOutputTokens: 999}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Lookup("shipped"); c.ContextWindow != 100 || c.MaxOutputTokens != 10 {
		t.Errorf("shipped limits were replaced: %+v", c)
	}
}

func TestDeclarationsThatStateTooLittleAreRefused(t *testing.T) {
	s := servedFixture()
	for name, c := range map[string]Capability{
		"no model":         {ContextWindow: 1, MaxOutputTokens: 1},
		"other provider":   {Provider: "else", Model: "m", ContextWindow: 1, MaxOutputTokens: 1},
		"no window":        {Model: "m", MaxOutputTokens: 1},
		"no output limit":  {Model: "m", ContextWindow: 1},
		"negative":         {Model: "m", ContextWindow: -1, MaxOutputTokens: -2},
		"output > context": {Model: "m", ContextWindow: 1, MaxOutputTokens: 2},
		"effort, no think": {Model: "m", ContextWindow: 2, MaxOutputTokens: 1, EffortLevels: []string{"low"}},
	} {
		if err := s.Declare(c); !errors.Is(err, ErrDeclaration) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := s.Models(); len(got) != 1 {
		t.Errorf("a refused declaration is served: %v", got)
	}
}

func TestServedIsSafeForConcurrentUse(t *testing.T) {
	s := servedFixture()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				_ = s.Declare(Capability{Model: "new", ContextWindow: 2, MaxOutputTokens: 1})
				_, _ = s.Lookup("new")
				_ = s.Validate(Request{Model: "new"})
				_ = s.Models()
			}
		})
	}
	wg.Wait()
}
