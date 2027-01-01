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

func TestVisualAnchorAdmitsOnlyWithinTolerance(t *testing.T) {
	a := VisualAnchor{Width: 8, Height: 8, FrameWidth: 64, FrameHeight: 64}
	scaled := PixelRect{X: 80, Y: 80, Width: 12, Height: 12}
	if a.Admits(scaled) || !a.Admits(PixelRect{X: 56, Y: 0, Width: 8, Height: 8}) {
		t.Error("an exact anchor admits only its own size, in its own frame")
	}
	a.ScaleTolerance = 0.5
	if !a.Admits(scaled) {
		t.Error("a match at 1.5 times the size was refused")
	}
	if a.Admits(PixelRect{Width: 40, Height: 8}) || a.Admits(PixelRect{X: 90, Y: 0, Width: 12, Height: 12}) {
		t.Error("a match outside the tolerance was admitted")
	}
}
