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

func TestSelectorHasVisual(t *testing.T) {
	a := &VisualAnchor{SHA256: strings.Repeat("a", 64)}
	if (Selector{}).HasVisual() {
		t.Fatal("empty selector reported visual")
	}
	if (Selector{Role: "button", Name: "Go"}).HasVisual() {
		t.Fatal("flat semantic selector reported visual")
	}
	if !(Selector{Visual: a}).HasVisual() {
		t.Fatal("flat visual selector did not report visual")
	}
	if (Selector{Strategies: []Selector{{Name: "A"}, {Name: "B"}}, Rationale: "r", Stability: "semantic"}).HasVisual() {
		t.Fatal("semantic-only ladder reported visual")
	}
	if !(Selector{Strategies: []Selector{{Name: "A"}, {Visual: a}}, Rationale: "r", Stability: "visual"}).HasVisual() {
		t.Fatal("semantic-to-visual ladder did not report visual")
	}
}

func TestVisualCompilerRejectsVisualAnchorsAcrossLadderAndRecoveries(t *testing.T) {
	var base Capability
	if err := json.Unmarshal(visualDocument(t), &base); err != nil {
		t.Fatal(err)
	}
	anchorVal := *base.Targets["search"].Visual
	anchor := &anchorVal
	fallbackLadder := Selector{
		Strategies: []Selector{
			{Role: "button", Name: "Search"},
			{Visual: anchor},
		},
		Rationale: "semantic with visual fallback",
		Stability: "visual",
	}

	// Valid change-effect click with semantic primary and visual fallback compiles.
	valid := base
	valid.Targets = map[string]Selector{
		"search":  fallbackLadder,
		"balance": base.Targets["balance"],
	}
	raw, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compile(raw); err != nil {
		t.Fatalf("change-effect click with visual fallback rung rejected: %v", err)
	}

	cases := map[string]func(*Capability){
		"read click with visual fallback rung": func(c *Capability) {
			c.Targets["search"] = fallbackLadder
			c.Steps[0].Kind = "click"
			c.Steps[0].Effect = "read"
		},
		"non-click change step with visual fallback rung": func(c *Capability) {
			c.Targets["search"] = fallbackLadder
			c.Steps[0].Kind = "press"
			c.Steps[0].Effect = "change"
		},
		"recovery when.target with visual rung 0": func(c *Capability) {
			c.Targets["dismiss"] = Selector{Role: "button", Name: "Dismiss"}
			c.Recoveries = []Recovery{{
				ID:     "rec",
				When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "exists"}},
				Action: RecoveryAction{Kind: "press", Target: "dismiss"},
				Max:    1,
			}}
		},
		"recovery when.target with visual rung 1": func(c *Capability) {
			c.Targets["search"] = fallbackLadder
			c.Targets["dismiss"] = Selector{Role: "button", Name: "Dismiss"}
			c.Recoveries = []Recovery{{
				ID:     "rec",
				When:   RecoveryWhen{Target: "search", Predicate: Predicate{Op: "exists"}},
				Action: RecoveryAction{Kind: "press", Target: "dismiss"},
				Max:    1,
			}}
		},
		"recovery action.target with visual rung 0": func(c *Capability) {
			c.Targets["trigger"] = Selector{Role: "button", Name: "Trigger"}
			c.Targets["dismiss"] = Selector{Visual: anchor}
			c.Steps[0] = Step{ID: "search", Kind: "press", Target: "trigger", Effect: "read"}
			c.Recoveries = []Recovery{{
				ID:     "rec",
				When:   RecoveryWhen{Target: "trigger", Predicate: Predicate{Op: "exists"}},
				Action: RecoveryAction{Kind: "press", Target: "dismiss"},
				Max:    1,
			}}
		},
		"recovery action.target with visual rung 1": func(c *Capability) {
			c.Targets["trigger"] = Selector{Role: "button", Name: "Trigger"}
			c.Targets["dismiss"] = fallbackLadder
			c.Steps[0] = Step{ID: "search", Kind: "press", Target: "trigger", Effect: "read"}
			c.Recoveries = []Recovery{{
				ID:     "rec",
				When:   RecoveryWhen{Target: "trigger", Predicate: Predicate{Op: "exists"}},
				Action: RecoveryAction{Kind: "press", Target: "dismiss"},
				Max:    1,
			}}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var c Capability
			if err := json.Unmarshal(visualDocument(t), &c); err != nil {
				t.Fatal(err)
			}
			mutate(&c)
			b, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Compile(b); err == nil {
				t.Fatalf("%s unexpectedly compiled", name)
			}
		})
	}
}

func TestReducerRejectsVisualReadStepAndVisualRecovery(t *testing.T) {
	compiled, err := Compile(visualDocument(t))
	if err != nil {
		t.Fatal(err)
	}
	anchorVal := *compiled.Capability().Targets["search"].Visual
	anchor := &anchorVal
	fallback := Selector{
		Strategies: []Selector{
			{Role: "button", Name: "Search"},
			{Visual: anchor},
		},
		Rationale: "semantic with visual fallback",
		Stability: "visual",
	}

	// Bypass Compile to verify Reduce defense-in-depth on a read-effect step.
	readSpec := compiled.Capability()
	readSpec.Targets["search"] = fallback
	readSpec.Steps[0].Kind = "click"
	readSpec.Steps[0].Effect = "read"
	readProg := &Program{spec: readSpec, positions: map[string]int{"search": 0, "read": 1}}
	s := start(t, readProg)
	e := inputEvent(s, "observed")
	e.Observation = Observation{
		ID:            "frame",
		TargetID:      "visual-1",
		Matches:       1,
		StrategyIndex: 1,
		Complete:      true,
		Actionable:    true,
		Visual: &VisualMatch{
			TargetID:     "visual-1",
			AnchorSHA256: anchor.SHA256,
			FrameSHA256:  strings.Repeat("a", 64),
			Matched:      PixelRect{Width: 8, Height: 8},
		},
	}
	if _, cmds, err := Reduce(readProg, s, e, nil); err == nil || len(cmds) != 0 {
		t.Fatalf("Reduce accepted visual match on read step: cmds=%+v err=%v", cmds, err)
	}

	// Bypass Compile to verify consultRecovery never emits an unapproved visual act.
	recSpec := compiled.Capability()
	recSpec.Targets["trigger"] = Selector{Role: "button", Name: "Trigger"}
	recSpec.Targets["dismiss"] = fallback
	recSpec.Steps[0] = Step{ID: "search", Kind: "press", Target: "trigger", Effect: "read"}
	recSpec.Recoveries = []Recovery{{
		ID:     "dismiss_visual",
		When:   RecoveryWhen{Target: "trigger", Predicate: Predicate{Op: "exists"}},
		Action: RecoveryAction{Kind: "press", Target: "dismiss"},
		Max:    1,
	}}
	recProg := &Program{spec: recSpec, positions: map[string]int{"search": 0, "read": 1}}
	rs := start(t, recProg)
	re := inputEvent(rs, "observed")
	re.Observation = Observation{
		ID:       "frame",
		Target:   "trigger",
		Complete: true,
		Matches:  0,
		Value:    Value{Type: "string"},
	}
	if _, cmds, err := Reduce(recProg, rs, re, nil); err == nil || len(cmds) != 0 {
		t.Fatalf("consultRecovery emitted unapproved visual act: cmds=%+v err=%v", cmds, err)
	}
}
