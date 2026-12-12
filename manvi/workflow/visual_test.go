package workflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func visualDocument(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetRGBA(x, y, color.RGBA{uint8(x * 30), uint8(y * 30), 20, 255})
		}
	}
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b.Bytes())
	c := fixture(t, true).Capability()
	c.Targets["search"] = Selector{Visual: &VisualAnchor{PNGBase64: base64.StdEncoding.EncodeToString(b.Bytes()), SHA256: hex.EncodeToString(h[:]), Width: 8, Height: 8, FrameWidth: 100, FrameHeight: 100, WindowWidth: 100, WindowHeight: 100, Scale: 1, Search: PixelRect{Width: 50, Height: 50}, Click: PixelPoint{4, 4}}}
	c.Steps[0].Kind = "click"
	c.Steps[0].Effect = "change"
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVisualClickCapabilityCompiles(t *testing.T) {
	if _, err := Compile(visualDocument(t)); err != nil {
		t.Fatalf("approved visual click with observed terminal checkpoint rejected: %v", err)
	}
}
func TestVisualCompilerRejectsMixedSelectorsAndUnapprovedOrObservedPixels(t *testing.T) {
	for _, mutation := range []func(*Capability){
		func(c *Capability) { s := c.Targets["search"]; s.Name = "Search"; c.Targets["search"] = s },
		func(c *Capability) { c.Steps[0].Effect = "read" },
		func(c *Capability) { c.Steps[0].Kind = "press" },
		func(c *Capability) {
			c.Steps[0].Kind = "extract"
			c.Steps[0].Output = "pixels"
			c.Steps[0].OutputType = "string"
			c.Steps[0].Effect = "read"
		},
		func(c *Capability) { c.Targets["search"].Visual.SHA256 = strings.Repeat("0", 64) },
		func(c *Capability) { c.Targets["search"].Visual.Click.X = 8 },
		func(c *Capability) { c.Targets["search"].Visual.Search.X = ^uint32(0) },
		func(c *Capability) { c.Targets["search"].Visual.WindowWidth = 0 },
	} {
		var c Capability
		if err := json.Unmarshal(visualDocument(t), &c); err != nil {
			t.Fatal(err)
		}
		mutation(&c)
		raw, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = Compile(raw); err == nil {
			t.Fatal("unsafe visual artifact compiled")
		}
	}
}
func TestVisualProgramAndEventsOwnTheirAnchorsAndMatches(t *testing.T) {
	p, err := Compile(visualDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	c := p.Capability()
	c.Targets["search"].Visual.SHA256 = "mutated"
	if p.Capability().Targets["search"].Visual.SHA256 == "mutated" {
		t.Fatal("program exposes anchor storage")
	}
	s := start(t, p)
	a := p.Capability().Targets["search"].Visual
	e := inputEvent(s, "observed")
	e.Observation = Observation{ID: "frame", TargetID: "visual-1", Matches: 1, Complete: true, Actionable: true, Visual: &VisualMatch{TargetID: "visual-1", AnchorSHA256: a.SHA256, FrameSHA256: strings.Repeat("a", 64), Matched: PixelRect{Width: 8, Height: 8}}}
	next, _, err := Reduce(p, s, e, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.Observation.Visual.TargetID = "mutated"
	if next.Observation.Visual.TargetID != "visual-1" || next.Phase != AwaitingApproval {
		t.Fatal("visual event aliases state or bypasses approval")
	}
}

func TestCompileRejectsMixedSemanticAndVisualLadders(t *testing.T) {
	var base Capability
	if err := json.Unmarshal(visualDocument(t), &base); err != nil {
		t.Fatal(err)
	}
	anchorVal := *base.Targets["search"].Visual
	anchor := &anchorVal

	mixedCases := []struct {
		name       string
		strategies []Selector
		stability  string
	}{
		{
			name:       "semantic_then_visual",
			strategies: []Selector{{Role: "button", Name: "Search"}, {Visual: anchor}},
			stability:  "semantic",
		},
		{
			name:       "visual_then_semantic",
			strategies: []Selector{{Visual: anchor}, {Role: "button", Name: "Search"}},
			stability:  "visual",
		},
		{
			name:       "semantic_identifier_then_visual",
			strategies: []Selector{{Role: "button", Name: "Search"}, {Identifier: "search.btn"}, {Visual: anchor}},
			stability:  "semantic",
		},
	}
	for _, tc := range mixedCases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.Targets = map[string]Selector{}
			for k, v := range base.Targets {
				c.Targets[k] = v.Clone()
			}
			c.Targets["search"] = Selector{
				Strategies: tc.strategies,
				Rationale:  "mixed ladder",
				Stability:  tc.stability,
			}
			raw, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Compile(raw)
			if err == nil {
				t.Fatal("mixed semantic and visual ladder compiled")
			}
			if !strings.Contains(err.Error(), "mixes visual and semantic") {
				t.Fatalf("unexpected error for mixed ladder: %v", err)
			}
		})
	}

	// A purely visual ladder compiles on a change-effect click step,
	// and is rejected on read-effect or non-click steps.
	anchor2 := anchorVal
	visualLadder := Selector{
		Strategies: []Selector{{Visual: anchor}, {Visual: &anchor2}},
		Rationale:  "visual anchor fallback",
		Stability:  "visual",
	}
	c := base
	c.Targets = map[string]Selector{}
	for k, v := range base.Targets {
		c.Targets[k] = v.Clone()
	}
	c.Targets["search"] = visualLadder
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(raw); err != nil {
		t.Fatalf("purely visual ladder on change-effect click rejected: %v", err)
	}
	for _, mutate := range []func(*Capability){
		func(c *Capability) { c.Steps[0].Effect = "read" },
		func(c *Capability) { c.Steps[0].Kind = "press" },
	} {
		var bad Capability
		if err := json.Unmarshal(raw, &bad); err != nil {
			t.Fatal(err)
		}
		mutate(&bad)
		badRaw, err := json.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Compile(badRaw); err == nil {
			t.Fatal("visual ladder compiled on non-click or read-effect step")
		}
	}
}

func TestCompileRejectsVisualTargetsInRecoveries(t *testing.T) {
	var base Capability
	if err := json.Unmarshal(visualDocument(t), &base); err != nil {
		t.Fatal(err)
	}
	anchorVal := *base.Targets["search"].Visual
	anchor := &anchorVal
	anchor2 := anchorVal
	visualFlat := Selector{Visual: anchor}
	visualLadder := Selector{
		Strategies: []Selector{{Visual: &anchor2}},
		Rationale:  "visual recovery",
		Stability:  "visual",
	}

	for _, tc := range []struct {
		name         string
		whenTarget   Selector
		actionTarget Selector
	}{
		{name: "visual_flat_when", whenTarget: visualFlat, actionTarget: Selector{Role: "button", Name: "Dismiss"}},
		{name: "visual_ladder_when", whenTarget: visualLadder, actionTarget: Selector{Role: "button", Name: "Dismiss"}},
		{name: "visual_flat_action", whenTarget: Selector{Role: "button", Name: "Banner"}, actionTarget: visualFlat},
		{name: "visual_ladder_action", whenTarget: Selector{Role: "button", Name: "Banner"}, actionTarget: visualLadder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.Targets = map[string]Selector{}
			for k, v := range base.Targets {
				c.Targets[k] = v.Clone()
			}
			c.Targets["rec_when"] = tc.whenTarget
			c.Targets["rec_action"] = tc.actionTarget
			c.Recoveries = []Recovery{{
				ID:     "dismiss_visual",
				When:   RecoveryWhen{Target: "rec_when", Predicate: Predicate{Op: "exists"}},
				Action: RecoveryAction{Kind: "press", Target: "rec_action"},
				Max:    1,
			}}
			raw, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Compile(raw); err == nil {
				t.Fatal("recovery with visual target compiled")
			}
		})
	}
}

func TestOverlayRejectsMixedAndDisallowedVisualTargets(t *testing.T) {
	var vis Capability
	if err := json.Unmarshal(visualDocument(t), &vis); err != nil {
		t.Fatal(err)
	}
	anchorVal := *vis.Targets["search"].Visual
	anchor := &anchorVal

	// Mixed ladder overlay is rejected by DecodeOverlay.
	mixedOverlay := Overlay{
		SchemaVersion: 1,
		CapabilityID:  vis.ID,
		Revision:      vis.Revision,
		Tenant:        "acme",
		Targets: map[string]Selector{
			"search": {
				Strategies: []Selector{{Role: "button", Name: "Search"}, {Visual: anchor}},
				Rationale:  "mixed overlay",
				Stability:  "semantic",
			},
		},
	}
	rawOverlay, err := json.Marshal(mixedOverlay)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeOverlay(rawOverlay); err == nil {
		t.Fatal("mixed semantic/visual overlay decoded without error")
	}

	// Purely visual overlay applied to a read-effect press step is rejected by CompileWithOverlay.
	baseCap := fixture(t, false).Capability()
	baseRaw, err := json.Marshal(baseCap)
	if err != nil {
		t.Fatal(err)
	}
	visualOverlay := Overlay{
		SchemaVersion: 1,
		CapabilityID:  baseCap.ID,
		Revision:      baseCap.Revision,
		Tenant:        "acme",
		Targets: map[string]Selector{
			"search": {Visual: anchor},
		},
	}
	visualOverlayRaw, err := json.Marshal(visualOverlay)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CompileWithOverlay(baseRaw, visualOverlayRaw); err == nil {
		t.Fatal("visual overlay compiled onto read-effect press step")
	}
}
