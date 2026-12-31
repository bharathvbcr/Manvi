package computer

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// PrivacyPolicy is supplied by the host, never by model tool arguments.
type PrivacyPolicy struct {
	Surface          *Surface
	PID              uint32
	WindowID         uint64
	SensitiveTargets []Selector
	Watched          []string
	// memory is where masked controls lay earlier in the run. It is shared by
	// every copy of the policy and set by EffectivePolicy; without it a frame is
	// masked on its own evidence only.
	memory *maskMemory
}

func (p PrivacyPolicy) approvedSurface() (Surface, bool) {
	if p.Surface != nil {
		return *p.Surface, p.Surface.ValidIdentity()
	}
	if p.PID != 0 && p.WindowID != 0 {
		return Surface{
			Kind:     SurfaceOSWindow,
			PID:      p.PID,
			WindowID: p.WindowID,
		}, true
	}
	return Surface{}, false
}

// sensitiveInputTargets names, by node identity and role, the controls a
// program writes a sensitive parameter into. Those nodes are masked whatever
// the application echoes back into them, because an application may reformat a
// secret ("4111 1111 1111 1111") so that the literal-string Scrub no longer
// recognises it. Every ladder rung of the step's target is included, so
// whichever rung resolves is covered. A rung with no role, name, identifier or
// native path (a purely visual anchor) is skipped: an empty selector matches every node,
// and a visual rung has no semantic node to name. Such a target stays covered
// by the string match only. The learned fallbacks in hints that the run would try
// for the step are rungs like the others.
func sensitiveInputTargets(c workflow.Capability, hints ...*RuntimeHints) []Selector {
	sensitive := make(map[string]bool, len(c.Parameters))
	for _, p := range c.Parameters {
		if p.Sensitive {
			sensitive[p.Name] = true
		}
	}
	var out []Selector
	for _, step := range c.Steps {
		if step.Input.Source != "input" || !sensitive[step.Input.Key] || (step.Kind != "set_value" && step.Kind != "type_text") {
			continue
		}
		rungs := slices.Clip(c.Targets[step.Target].Ladder())
		for _, h := range hints {
			if h == nil {
				continue
			}
			for _, fallback := range h.FallbackSelectors[step.Target] {
				if fallback.ValidateFallback(step) == nil {
					rungs = append(rungs, fallback)
				}
			}
		}
		for _, rung := range rungs {
			if s := selectorFrom(rung); s.Role != "" || s.Name != "" || s.Identifier != "" || len(s.NativePath) > 0 {
				s.Visual = nil
				out = append(out, s)
			}
		}
	}
	return out
}

// Scrub redacts every watched secret from s. A literal occurrence is replaced in
// place; a reformatted one (see foldSensitive) cannot be located in the original
// text, so the whole string is redacted.
func (p PrivacyPolicy) Scrub(s string) string {
	for _, secret := range p.Watched {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, redactedText)
		}
	}
	if p.matcher().foldedCarries(s) {
		return redactedText
	}
	return s
}

// EffectivePolicy is the policy a run applies: the host's policy plus the
// controls the program writes its sensitive parameters into (masked by identity,
// whatever the application echoes back) and the sensitive parameter values
// themselves. StartRun uses it; a caller that sanitizes outside a run (an anchor
// snapshot, a capture after a fence) should too, or those controls are masked
// only by the literal string. A run that has RunOptions.Hints also writes through
// the fallbacks learned in them, so pass the same hints. The result owns its slices and carries its own
// run-scoped memory of where masked controls lay, so keep one per run.
func EffectivePolicy(program *workflow.Program, policy PrivacyPolicy, inputs map[string]workflow.Value, hints ...*RuntimeHints) PrivacyPolicy {
	if policy.Surface != nil {
		s := policy.Surface.Clone()
		policy.Surface = &s
	}
	policy.Watched = append([]string(nil), policy.Watched...)
	policy.SensitiveTargets = ownedSelectors(policy.SensitiveTargets)
	if program != nil {
		capability := program.Capability()
		policy.SensitiveTargets = append(policy.SensitiveTargets, ownedSelectors(sensitiveInputTargets(capability, hints...))...)
		for _, parameter := range capability.Parameters {
			if v, ok := inputs[parameter.Name]; parameter.Sensitive && ok {
				policy.Watched = append(policy.Watched, v.Secrets()...)
			}
		}
	}
	policy.memory = &maskMemory{}
	return policy
}

// Sanitize creates an owned observation and masks pixels before callers may
// persist them, forward them to a model, or notify journal observers. Failure
// returns no observation: raw image bytes must not become a fallback artifact.
func Sanitize(raw Observation, policy PrivacyPolicy) (Observation, error) {
	safe, _, err := sanitizeFrame(raw, policy, false)
	return safe, err
}

// frameDigests are the executor-private digests of one capture, each bound to
// where its masks landed. frame is only computed when asked for.
type frameDigests struct {
	semantic [32]byte
	frame    [32]byte
	luma     *LumaGrid // nil when the frame has no pixels
}

// sanitizeFrame is Sanitize with the raw frame decoded once. With digest set it
// also returns the executor-private digests of the capture: the frame digest of
// the unmasked pixels, computed from the same decoded image rather than from a
// second decode of the same bytes, and the semantic one. Both are bound to the
// mask rectangles that were computed, so what the person reviewed includes where
// the masks landed. A sensitive control lying fully outside the captured surface
// has no pixels in the frame: its text is scrubbed and no mask is drawn. One with
// missing or invalid bounds cannot be placed at all and fails the capture.
func sanitizeFrame(raw Observation, policy PrivacyPolicy, digest bool) (Observation, frameDigests, error) {
	expectedSurface, ok := policy.approvedSurface()
	if !ok || !raw.Surface.ValidIdentity() || !expectedSurface.SameIdentity(raw.Surface) {
		return Observation{}, frameDigests{}, errors.New("capture is outside approved surface")
	}
	if !raw.Complete || len(raw.Nodes) > 2000 {
		return Observation{}, frameDigests{}, errors.New("incomplete accessibility evidence cannot establish capture privacy")
	}
	switch raw.Mode {
	case ObservationModeSemantic:
		if raw.Screenshot != nil {
			return Observation{}, frameDigests{}, errors.New("semantic observation must not carry a screenshot")
		}
	case "", ObservationModeBracketed:
		if raw.Surface.RequiresScreenshot() && raw.Screenshot == nil {
			return Observation{}, frameDigests{}, errors.New("os_window surface requires a PNG screenshot")
		}
	default:
		return Observation{}, frameDigests{}, fmt.Errorf("unsupported observation mode %q", raw.Mode)
	}
	hasScreenshot := raw.Screenshot != nil
	var (
		config  image.Config
		decoded image.Image
		masked  *image.RGBA
		w       Bounds
	)
	if hasScreenshot {
		if raw.Screenshot.MIMEType != "image/png" || len(raw.Screenshot.Base64) > 16<<20 {
			return Observation{}, frameDigests{}, errors.New("unsupported or oversized screenshot")
		}
		b, err := base64.StdEncoding.DecodeString(raw.Screenshot.Base64)
		if err != nil {
			return Observation{}, frameDigests{}, errors.New("invalid screenshot encoding")
		}
		config, err = png.DecodeConfig(bytes.NewReader(b))
		if err != nil {
			return Observation{}, frameDigests{}, errors.New("invalid PNG screenshot")
		}
		if config.Width < 1 || config.Height < 1 || int64(config.Width)*int64(config.Height) > 8_000_000 || int64(config.Width) != int64(raw.Screenshot.Width) || int64(config.Height) != int64(raw.Screenshot.Height) {
			return Observation{}, frameDigests{}, errors.New("screenshot dimensions are invalid")
		}
		var okBounds bool
		w, okBounds = raw.Surface.EffectiveBounds()
		if !okBounds || !finite(w.X) || !finite(w.Y) || !finite(w.Width) || !finite(w.Height) || w.Width <= 0 || w.Height <= 0 {
			return Observation{}, frameDigests{}, errors.New("capture geometry is unavailable")
		}
		decoded, err = png.Decode(bytes.NewReader(b))
		if err != nil {
			return Observation{}, frameDigests{}, errors.New("screenshot decode failed")
		}
		masked = image.NewRGBA(decoded.Bounds())
		draw.Draw(masked, masked.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
	}
	out := raw
	out.Surface = raw.Surface.Clone()
	if raw.ChangedRect != nil {
		rect := append([]uint32{}, (*raw.ChangedRect)...)
		out.ChangedRect = &rect
	}
	out.Surface.Title = policy.Scrub(out.Surface.Title)
	out.Surface.URL = policy.Scrub(out.Surface.URL)
	nodes, sensitive := policy.redactNodes(raw.Nodes)
	out.Nodes = nodes
	var masks []image.Rectangle
	for i, node := range raw.Nodes {
		if !sensitive[i] || !hasScreenshot {
			continue
		}
		rect, err := sensitivePixelRect(node, w, config.Width, config.Height)
		if err != nil {
			return Observation{}, frameDigests{}, fmt.Errorf("sensitive control %s: %w", policy.describeNode(node), err)
		}
		if !rect.Empty() {
			draw.Draw(masked, rect, image.NewUniform(color.RGBA{20, 20, 24, 255}), image.Point{}, draw.Src)
			masks = append(masks, rect)
		}
	}
	if hasScreenshot {
		var result bytes.Buffer
		if err := png.Encode(&result, masked); err != nil {
			return Observation{}, frameDigests{}, err
		}
		shot := *raw.Screenshot
		shot.Base64 = base64.StdEncoding.EncodeToString(result.Bytes())
		out.Screenshot = &shot
		grid := SampleLumaGrid(masked)
		digests := frameDigests{semantic: bindMasks(semanticFingerprint(raw), masks), luma: &grid}
		if digest {
			if decoded == nil {
				return Observation{}, frameDigests{}, errors.New("screenshot was not decoded")
			}
			// Taken from the unmasked decode: masked is a separate image, so decoded
			// still holds every original pixel.
			frame, err := frameDigest(raw, nrgbaPix(decoded))
			if err != nil {
				return Observation{}, frameDigests{}, err
			}
			digests.frame = bindMasks(frame, masks)
		}
		return out, digests, nil
	}
	out.Screenshot = nil
	semantic := bindMasks(semanticFingerprint(raw), nil)
	digests := frameDigests{semantic: semantic}
	// A surface without pixels is reviewed by its state. A semantic observation is
	// not: the pixels exist and were not read, so it has no frame digest.
	if digest && raw.Mode != ObservationModeSemantic {
		digests.frame = semantic
	}
	return out, digests, nil
}

// redactNodes returns copies of nodes that share nothing with them, with every
// secret and the value of every sensitive control hidden, and which nodes are
// sensitive.
func (p PrivacyPolicy) redactNodes(nodes []Node) ([]Node, []bool) {
	out := make([]Node, len(nodes))
	plan := p.plan(nodes)
	for i, node := range nodes {
		n := node
		n.Actions = append([]string(nil), node.Actions...)
		n.Handle = node.Handle.Clone()
		n.Handle.Key = p.Scrub(n.Handle.Key)
		if node.Identifier != nil {
			s := p.Scrub(*node.Identifier)
			n.Identifier = &s
		}
		if node.Parent != nil {
			s := *node.Parent
			n.Parent = &s
		}
		if node.Bounds != nil {
			bounds := *node.Bounds
			n.Bounds = &bounds
		}
		if node.ToggleState != nil {
			s := *node.ToggleState
			n.ToggleState = &s
		}
		n.Name = p.Scrub(n.Name)
		if node.Secure {
			n.Value = nil
		} else if node.Value != nil {
			v := p.Scrub(*node.Value)
			n.Value = &v
		}
		hide := plan.hide[i]
		if hide.name {
			n.Name = redactedText
		}
		if hide.identifier && n.Identifier != nil {
			s := redactedText
			n.Identifier = &s
		}
		if plan.sensitive[i] || (hide.value && n.Value != nil) {
			v := redactedText
			n.Value = &v
			n.ToggleState = nil
		}
		out[i] = n
	}
	return out, plan.sensitive
}

// protects reports whether the value of n, raw or already sanitized, must not be
// read back or recorded.
func (p PrivacyPolicy) protects(n Node) bool {
	return n.Secure || p.sensitive(n) || (n.Value != nil && *n.Value == redactedText)
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// SanitizeReceipt returns a copy of r whose readback holds no secret. target is
// the node the action addressed, if known.
func (p PrivacyPolicy) SanitizeReceipt(r Receipt, target *Node) Receipt {
	out := ownedReceipt(r)
	rb := out.Readback
	if rb == nil {
		return out
	}
	m := p.matcher()
	hidden := rb.TargetSecure || (target != nil && p.protects(*target)) || p.sensitiveWith(m, Node{Role: rb.TargetRole, Name: rb.TargetName})
	for _, value := range []*string{rb.TargetValue, rb.PreviousValue} {
		hidden = hidden || (value != nil && m.carries(*value))
	}
	if hidden {
		rb.TargetSecure = true
		rb.TargetValue, rb.PreviousValue = nil, nil
		rb.ToggleState, rb.PreviousToggleState = nil, nil
		if rb.ValueSkippedReason == "" {
			rb.ValueSkippedReason = "privacy_policy"
		}
	}
	for _, value := range []**string{&rb.TargetValue, &rb.PreviousValue} {
		if *value != nil {
			v := p.Scrub(**value)
			*value = &v
		}
	}
	rb.TargetRole = p.Scrub(rb.TargetRole)
	rb.TargetName = p.Scrub(rb.TargetName)
	rb.StateDiff = p.Scrub(rb.StateDiff)
	rb.WindowTitle = p.Scrub(rb.WindowTitle)
	return out
}
