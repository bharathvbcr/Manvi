package workflow

import (
	"encoding/json"
	"testing"
)

func TestSelectorSupportsNativePathAndBackendEnvelope(t *testing.T) {
	capDoc := Capability{
		SchemaVersion: 1,
		ID:            "selector.ext",
		Revision:      "1",
		Application:   "bank",
		Description:   "native_path and backend selector test",
		Targets: map[string]Selector{
			"by_path": {
				Role:       "button",
				NativePath: []uint32{0, 2, 1},
			},
			"by_backend": {
				Backend: &BackendSelector{
					Kind:    "dom",
					Locator: "button[data-testid='submit']",
					Fields:  map[string]string{"frame": "main"},
				},
			},
			"ladder_structural": {
				Strategies: []Selector{
					{Role: "button", Name: "Search"},
					{Role: "button", NativePath: []uint32{0, 1}},
				},
				Rationale: "fallback to structural native_path",
				Stability: "structural",
			},
		},
		Steps: []Step{
			{ID: "check", Kind: "assert", Target: "ladder_structural", Effect: "read", Predicate: Predicate{Op: "exists"}},
		},
		Limits: DefaultLimits(),
	}
	raw, err := json.Marshal(capDoc)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compile(raw)
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	got := p.Capability()
	if len(got.Targets["by_path"].NativePath) != 3 || got.Targets["by_path"].NativePath[2] != 1 {
		t.Fatalf("native_path lost on compile: %+v", got.Targets["by_path"])
	}
	if got.Targets["by_backend"].Backend == nil || got.Targets["by_backend"].Backend.Kind != "dom" {
		t.Fatalf("backend envelope lost on compile: %+v", got.Targets["by_backend"])
	}
}
