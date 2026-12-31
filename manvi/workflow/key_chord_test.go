package workflow

import (
	"encoding/json"
	"testing"
)

func TestCompileKeyChordStep(t *testing.T) {
	base := Capability{
		SchemaVersion: 1,
		ID:            "shortcut_nav",
		Revision:      "1",
		Application:   "bank",
		Targets: map[string]Selector{
			"window": {Role: "window", Name: "Bank"},
			"status": {Role: "text_field", Name: "Status"},
		},
		Limits: DefaultLimits(),
		Steps: []Step{
			{ID: "next_tab", Kind: "key_chord", Target: "window", Effect: "read", Modifiers: []string{"ctrl"}, Key: "tab"},
			{ID: "status", Kind: "extract", Target: "status", Effect: "read", Output: "status", OutputType: "string"},
		},
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatalf("expected valid key_chord capability, got: %v", err)
	}
	got := p.Capability()
	if got.Steps[0].Kind != "key_chord" || got.Steps[0].Key != "tab" || len(got.Steps[0].Modifiers) != 1 || got.Steps[0].Modifiers[0] != "ctrl" {
		t.Fatalf("unexpected compiled key_chord step: %+v", got.Steps[0])
	}
	// Mutating returned slice must not mutate Program internal state.
	got.Steps[0].Modifiers[0] = "shift"
	if p.Capability().Steps[0].Modifiers[0] != "ctrl" {
		t.Fatal("Capability() did not clone Step.Modifiers")
	}

	// Single key with no modifiers is valid.
	noMods := base
	noMods.Steps = []Step{
		{ID: "esc", Kind: "key_chord", Target: "window", Effect: "read", Key: "escape"},
		base.Steps[1],
	}
	rawNoMods, _ := json.Marshal(noMods)
	if _, err := Compile(rawNoMods); err != nil {
		t.Fatalf("expected modifier-free key_chord to compile, got: %v", err)
	}

	// Invalid cases must fail closed.
	badCases := []struct {
		name string
		step Step
	}{
		{"missing key", Step{ID: "s1", Kind: "key_chord", Target: "window", Effect: "read", Modifiers: []string{"ctrl"}}},
		{"unnormalized modifier", Step{ID: "s1", Kind: "key_chord", Target: "window", Effect: "read", Modifiers: []string{"cmd"}, Key: "f"}},
		{"duplicate modifier", Step{ID: "s1", Kind: "key_chord", Target: "window", Effect: "read", Modifiers: []string{"ctrl", "ctrl"}, Key: "f"}},
		{"unknown key", Step{ID: "s1", Kind: "key_chord", Target: "window", Effect: "read", Modifiers: []string{"ctrl"}, Key: "F99"}},
		{"stray key on press", Step{ID: "s1", Kind: "press", Target: "window", Effect: "read", Key: "tab"}},
		{"stray modifiers on click", Step{ID: "s1", Kind: "click", Target: "window", Effect: "read", Modifiers: []string{"ctrl"}}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.Steps = []Step{tc.step, base.Steps[1]}
			data, _ := json.Marshal(c)
			if _, err := Compile(data); err == nil {
				t.Fatalf("expected Compile to reject %s", tc.name)
			}
		})
	}
}
