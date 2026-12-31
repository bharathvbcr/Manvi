package computer

import (
	"errors"
	"math"
	"strings"
)

const (
	// Show verbs render non-mutating visual overlays on a transparent click-through layer.
	OverlayHighlight = "highlight"
	OverlayPointer   = "pointer"
	OverlayCallout   = "callout"
	OverlayClear     = "clear"
)

// ShowVerbs is the set of non-mutating visual overlay verbs supported by the broker.
var ShowVerbs = map[string]bool{
	OverlayHighlight: true,
	OverlayPointer:   true,
	OverlayCallout:   true,
	OverlayClear:     true,
}

// GuideVerbs is the strict allowlist of non-mutating verbs permitted in guide mode.
// Mutating desktop verbs (press, set_value, type_text, click, scroll, act, human_act)
// are deliberately excluded.
var GuideVerbs = map[string]bool{
	"observe":        true,
	"resolve":        true,
	"resolve_target": true,
	"extract":        true,
	"wait":           true,
	"branch":         true,
	"conclude":       true,
	OverlayHighlight: true,
	OverlayPointer:   true,
	OverlayCallout:   true,
	OverlayClear:     true,
}

// IsShowVerb reports whether verb is a valid non-mutating visual overlay verb.
func IsShowVerb(verb string) bool { return ShowVerbs[verb] }

// IsGuideVerb reports whether verb is allowed during non-mutating guide mode.
func IsGuideVerb(verb string) bool { return GuideVerbs[verb] }

// OverlayCommand instructs the native broker to draw or clear a non-mutating,
// click-through visual guide overlay without stealing focus or altering the
// target application's accessibility tree.
type OverlayCommand struct {
	ActionID string `json:"action_id"`
	// ObservationID, when set, must name the session's current observation.
	ObservationID string   `json:"observation_id,omitempty"`
	Verb          string   `json:"verb"`
	Bounds        *Bounds  `json:"bounds,omitempty"`
	X             *float64 `json:"x,omitempty"`
	Y             *float64 `json:"y,omitempty"`
	Label         string   `json:"label,omitempty"`
	// Color is an optional "#RRGGBB" tint. Any other value draws the default.
	Color string `json:"color,omitempty"`
	// DurationMS removes the overlay after that long. Zero leaves it up until it is
	// replaced, cleared, or the session ends.
	DurationMS uint64 `json:"duration_ms,omitempty"`
}

// Validate enforces protocol bounds and verb-specific geometry/label requirements.
func (c OverlayCommand) Validate() error {
	if c.ActionID == "" || len(c.ActionID) > 160 || strings.ContainsRune(c.ActionID, '\x00') {
		return errors.New("overlay action_id must be nonempty, bounded, and contain no NUL")
	}
	if len(c.ObservationID) > 160 || strings.ContainsRune(c.ObservationID, '\x00') {
		return errors.New("overlay observation_id must be bounded and contain no NUL")
	}
	if !IsShowVerb(c.Verb) {
		return errors.New("overlay verb must be highlight, pointer, callout, or clear")
	}
	if len(c.Label) > 1024 || strings.ContainsRune(c.Label, '\x00') {
		return errors.New("overlay label must be bounded and contain no NUL")
	}
	if len(c.Color) > 32 || strings.ContainsRune(c.Color, '\x00') {
		return errors.New("overlay color must be bounded and contain no NUL")
	}
	if c.Bounds != nil {
		b := c.Bounds
		if math.IsNaN(b.X) || math.IsInf(b.X, 0) ||
			math.IsNaN(b.Y) || math.IsInf(b.Y, 0) ||
			math.IsNaN(b.Width) || math.IsInf(b.Width, 0) || b.Width <= 0 ||
			math.IsNaN(b.Height) || math.IsInf(b.Height, 0) || b.Height <= 0 {
			return errors.New("overlay bounds must be finite with positive width and height")
		}
	}
	if (c.X != nil) != (c.Y != nil) {
		return errors.New("overlay x and y coordinates must be provided together")
	}
	if c.X != nil && (math.IsNaN(*c.X) || math.IsInf(*c.X, 0) || math.IsNaN(*c.Y) || math.IsInf(*c.Y, 0)) {
		return errors.New("overlay coordinates must be finite")
	}
	switch c.Verb {
	case OverlayHighlight:
		if c.Bounds == nil {
			return errors.New("highlight overlay requires bounds")
		}
	case OverlayPointer:
		if c.X == nil && c.Bounds == nil {
			return errors.New("pointer overlay requires coordinates or bounds")
		}
	case OverlayCallout:
		if strings.TrimSpace(c.Label) == "" {
			return errors.New("callout overlay requires a non-empty label")
		}
		if c.Bounds == nil && c.X == nil {
			return errors.New("callout overlay requires bounds or coordinates")
		}
	case OverlayClear:
		// Clear requires no geometry or label.
	}
	return nil
}

// Scrub returns a copy of c with its label passed through clean.
func (c OverlayCommand) Scrub(clean func(string) string) OverlayCommand {
	if clean == nil || c.Label == "" {
		return c
	}
	c.Label = clean(c.Label)
	return c
}

// OverlayReceipt reports a non-mutating overlay operation. The broker sends one
// only after the native overlay window confirmed the change, so Rendered means
// a mark is on the screen now and is false after clear; a failure to draw is an
// error instead.
type OverlayReceipt struct {
	ActionID       string `json:"action_id"`
	Verb           string `json:"verb"`
	Rendered       bool   `json:"rendered"`
	ClickThrough   bool   `json:"click_through"`
	FocusPreserved bool   `json:"focus_preserved"`
	DispatchedAtMS uint64 `json:"dispatched_at_ms"`
}
