package workflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ScriptPolicyOverlay optionally narrows script execution rules in a tenant
// overlay. Hosts enforce that every listed binary, pattern, root, env key, and
// browser origin is a subset of the reviewed PolicyDocument.ScriptPolicy.
type ScriptPolicyOverlay struct {
	AllowedBinaries       []string `json:"allowed_binaries,omitempty"`
	AllowedArgvPatterns   []string `json:"allowed_argv_patterns,omitempty"`
	AllowedRoots          []string `json:"allowed_roots,omitempty"`
	AllowedEnvKeys        []string `json:"allowed_env_keys,omitempty"`
	AllowedBrowserOrigins []string `json:"allowed_browser_origins,omitempty"`
	MaxOutputBytes        int      `json:"max_output_bytes,omitempty"`
	TimeoutSeconds        int      `json:"timeout_seconds,omitempty"`
}

// Overlay is a compile-time tenant patch over a base capability. It may replace
// target ladders and optionally narrow limits or script policy — never widen
// budgets, script allowlists, or invent new target keys. Digest of
// CompileWithOverlay is sha256(base ‖ overlay).
//
// SchemaVersion is the overlay document's own: script_policy needs 2, and
// everything else reads the same under 1 and 2. A replaced target and a narrowed
// limit reach every execution tier of a schema_version 2 capability, so choosing
// a tier never leaves them behind.
type Overlay struct {
	SchemaVersion int                  `json:"schema_version"`
	CapabilityID  string               `json:"capability_id"`
	Revision      string               `json:"revision"`
	Tenant        string               `json:"tenant"`
	Targets       map[string]Selector  `json:"targets,omitempty"`
	Limits        *Limits              `json:"limits,omitempty"`
	ScriptPolicy  *ScriptPolicyOverlay `json:"script_policy,omitempty"`
}

// DecodeOverlay strictly decodes and validates overlay identity/shape.
func DecodeOverlay(raw []byte) (Overlay, error) {
	var o Overlay
	if err := DecodeStrict(raw, &o); err != nil {
		return Overlay{}, fmt.Errorf("overlay: %w", err)
	}
	if err := o.validate(); err != nil {
		return Overlay{}, err
	}
	return o, nil
}

func (p ScriptPolicyOverlay) validate() error {
	for _, list := range [][]string{p.AllowedBinaries, p.AllowedArgvPatterns, p.AllowedRoots, p.AllowedEnvKeys, p.AllowedBrowserOrigins} {
		if len(list) > 128 {
			return errors.New("overlay script_policy supports at most 128 entries per list")
		}
		for _, entry := range list {
			if strings.TrimSpace(entry) == "" || strings.ContainsRune(entry, 0) {
				return errors.New("overlay script_policy has an empty or invalid entry")
			}
		}
	}
	if p.MaxOutputBytes < 0 || p.TimeoutSeconds < 0 {
		return errors.New("overlay script_policy limits must not be negative")
	}
	return nil
}

func (o Overlay) validate() error {
	if o.SchemaVersion != SchemaVersion && o.SchemaVersion != SchemaVersionV2 {
		return errors.New("unsupported overlay schema")
	}
	if o.ScriptPolicy != nil {
		if o.SchemaVersion != SchemaVersionV2 {
			return errors.New("overlay script_policy requires schema_version 2")
		}
		if err := o.ScriptPolicy.validate(); err != nil {
			return err
		}
	}
	if !namePattern.MatchString(o.CapabilityID) || o.Revision == "" || o.Tenant == "" {
		return errors.New("overlay requires capability_id, revision, and tenant")
	}
	if len(o.Targets) == 0 && o.Limits == nil && o.ScriptPolicy == nil {
		return errors.New("overlay must replace targets or narrow limits or script policy")
	}
	if len(o.Targets) > 128 {
		return errors.New("overlay supports at most 128 target replacements")
	}
	for k, s := range o.Targets {
		if !namePattern.MatchString(k) {
			return fmt.Errorf("overlay target %q needs a valid name", k)
		}
		if err := validateTargetSelector(k, s); err != nil {
			return err
		}
	}
	if o.Limits != nil {
		if err := validateLimits(*o.Limits); err != nil {
			return fmt.Errorf("overlay limits: %w", err)
		}
	}
	return nil
}

func effectiveApprovalRetries(l Limits) int {
	if l.MaxApprovalRetries > 0 {
		return l.MaxApprovalRetries
	}
	return l.ObservationAttempts
}

func validateLimits(l Limits) error {
	if l.MaxActions < 1 || l.MaxActions > 1000 || l.ActiveSeconds < 1 || l.ActiveSeconds > 3600 || l.ObservationAttempts < 1 || l.ObservationAttempts > 5 || l.InterventionSeconds < 1 || l.InterventionSeconds > 3600 || l.MaxApprovalRetries < 0 || l.MaxApprovalRetries > 5 {
		return errors.New("limits are missing or outside supported bounds")
	}
	return nil
}

// ApplyOverlay returns a copy of base with overlay target replacements and
// optional narrowed limits applied. The overlay capability_id/revision must
// match base; target keys must already exist on base; limits may only shrink.
func ApplyOverlay(base Capability, o Overlay) (Capability, error) {
	if err := o.validate(); err != nil {
		return Capability{}, err
	}
	if o.CapabilityID != base.ID || o.Revision != base.Revision {
		return Capability{}, errors.New("overlay capability_id/revision does not match base")
	}
	if o.ScriptPolicy != nil && base.SchemaVersion != SchemaVersionV2 {
		return Capability{}, errors.New("overlay script_policy requires a schema_version 2 capability")
	}
	out := base
	out.Parameters = append([]Parameter(nil), base.Parameters...)
	out.Steps = cloneSteps(base.Steps)
	if len(base.Tiers) > 0 {
		out.Tiers = make([]ExecutionTier, len(base.Tiers))
		for i, t := range base.Tiers {
			out.Tiers[i] = t.Clone()
		}
	}
	out.Outputs = append([]OutputDecl(nil), base.Outputs...)
	out.Outcomes = make([]OutcomeDef, len(base.Outcomes))
	for i, oc := range base.Outcomes {
		oc.Outputs = append([]string(nil), oc.Outputs...)
		out.Outcomes[i] = oc
	}
	out.Recoveries = append([]Recovery(nil), base.Recoveries...)
	out.Targets = make(map[string]Selector, len(base.Targets))
	for k, v := range base.Targets {
		out.Targets[k] = v.Clone()
	}
	for k, replacement := range o.Targets {
		known := false
		if _, ok := out.Targets[k]; ok {
			out.Targets[k] = replacement.Clone()
			known = true
		}
		// A tier's own target of the same name shadows the shared one, so the
		// replacement has to be made there too.
		for i := range out.Tiers {
			if _, ok := out.Tiers[i].Targets[k]; ok {
				out.Tiers[i].Targets[k] = replacement.Clone()
				known = true
			}
		}
		if !known {
			return Capability{}, fmt.Errorf("overlay references unknown target %q", k)
		}
	}
	if o.Limits != nil {
		narrowed, err := narrowLimits(base.Limits, *o.Limits)
		if err != nil {
			return Capability{}, err
		}
		out.Limits = narrowed
		// A tier's limits replace the shared ones, so they are held to the
		// tenant's budget as well.
		for i := range out.Tiers {
			if out.Tiers[i].Limits != nil {
				capped := capLimits(*out.Tiers[i].Limits, narrowed)
				out.Tiers[i].Limits = &capped
			}
		}
	}
	return out, nil
}

// capLimits is l with no budget above ceiling's.
func capLimits(l, ceiling Limits) Limits {
	retries := min(effectiveApprovalRetries(l), effectiveApprovalRetries(ceiling))
	return Limits{
		MaxActions:          min(l.MaxActions, ceiling.MaxActions),
		ActiveSeconds:       min(l.ActiveSeconds, ceiling.ActiveSeconds),
		ObservationAttempts: min(l.ObservationAttempts, ceiling.ObservationAttempts),
		InterventionSeconds: min(l.InterventionSeconds, ceiling.InterventionSeconds),
		MaxApprovalRetries:  retries,
	}
}

func narrowLimits(base, over Limits) (Limits, error) {
	if err := validateLimits(over); err != nil {
		return Limits{}, err
	}
	if over.MaxActions > base.MaxActions || over.ActiveSeconds > base.ActiveSeconds || over.ObservationAttempts > base.ObservationAttempts || over.InterventionSeconds > base.InterventionSeconds || effectiveApprovalRetries(over) > effectiveApprovalRetries(base) {
		return Limits{}, errors.New("overlay limits widen base budgets")
	}
	return over, nil
}

// CompileWithOverlay merges overlay onto base, compiles the result, and sets
// Digest to sha256(baseRaw ‖ overlayRaw) so identity covers both documents.
func CompileWithOverlay(baseRaw, overlayRaw []byte) (*Program, error) {
	o, err := DecodeOverlay(overlayRaw)
	if err != nil {
		return nil, err
	}
	var base Capability
	if err = DecodeStrict(baseRaw, &base); err != nil {
		return nil, fmt.Errorf("capability: %w", err)
	}
	merged, err := ApplyOverlay(base, o)
	if err != nil {
		return nil, err
	}
	mergedRaw, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	p, err := Compile(mergedRaw)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	_, _ = h.Write(baseRaw)
	_, _ = h.Write(overlayRaw)
	p.digest = hex.EncodeToString(h.Sum(nil))
	// Preserve merged artifact bytes for callers that persist the effective program.
	p.raw = bytes.Clone(mergedRaw)
	return p, nil
}

// OverlayDigest returns sha256(base ‖ overlay) without compiling.
func OverlayDigest(baseRaw, overlayRaw []byte) string {
	h := sha256.New()
	_, _ = h.Write(baseRaw)
	_, _ = h.Write(overlayRaw)
	return hex.EncodeToString(h.Sum(nil))
}
