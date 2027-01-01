package hosttelemetry

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// Tier classifies host resource pressure. Higher severity is worse.
type Tier string

const (
	TierClear    Tier = "clear"
	TierElevated Tier = "elevated"
	TierSevere   Tier = "severe"
)

// EscalationCause distinguishes whether a non-clear Observation tier is driven
// by resource pressure thresholds, unreadable sensors, or both.
type EscalationCause string

const (
	EscalationCauseNone              EscalationCause = ""
	EscalationCausePressure          EscalationCause = "pressure"
	EscalationCauseSensorUnavailable EscalationCause = "sensor_unavailable"
	EscalationCauseMixed             EscalationCause = "mixed"
)

// Rank returns a numeric severity rank (0=clear, 1=elevated, 2=severe).
func (t Tier) Rank() int {
	switch t {
	case TierElevated:
		return 1
	case TierSevere:
		return 2
	default:
		return 0
	}
}

func tierFromRank(r int) Tier {
	switch {
	case r >= 2:
		return TierSevere
	case r == 1:
		return TierElevated
	default:
		return TierClear
	}
}

// Default hysteresis settings shared across all guards.
const (
	DefaultEnterSamples = 3
	DefaultExitSamples  = 5
)

// Reading is one evaluated sensor rule from TierPolicy.Classify.
type Reading struct {
	Name    string   `json:"name"`
	Value   *float64 `json:"value,omitempty"`
	Missing bool     `json:"missing,omitempty"`
	Tier    Tier     `json:"tier"`
}

// Classification is the stateless single-sample evaluation of a HostSnapshot.
type Classification struct {
	Tier     Tier      `json:"tier"`
	Readings []Reading `json:"readings"`
	Reasons  []string  `json:"reasons,omitempty"`
	Missing  []string  `json:"missing,omitempty"`
}

// TierPolicy defines the canonical thresholds and hysteresis parameters for
// classifying HostSnapshot readings into clear, elevated, or severe tiers.
//
// Load1PerCPU and SwapUsedMiB are shed-only: they raise the tier to elevated at
// most and never refuse new work on their own.
type TierPolicy struct {
	PressureLevelElevated int
	PressureLevelSevere   int
	Load1PerCPUElevated   float64
	MemAvailElevatedMiB   float64
	MemAvailSevereMiB     float64
	SwapUsedElevatedMiB   float64
	DiskFreeElevatedGiB   float64
	DiskFreeSevereGiB     float64
	EnterSamples          int
	ExitSamples           int
}

// DefaultTierPolicy returns the canonical policy shared by memguard, Manvi,
// and forge-route.
func DefaultTierPolicy() TierPolicy {
	return TierPolicy{
		PressureLevelElevated: PressureWarning,
		PressureLevelSevere:   PressureCritical,
		Load1PerCPUElevated:   3.0,
		MemAvailElevatedMiB:   2048,
		MemAvailSevereMiB:     1024,
		SwapUsedElevatedMiB:   2048,
		DiskFreeElevatedGiB:   10,
		DiskFreeSevereGiB:     2,
		EnterSamples:          DefaultEnterSamples,
		ExitSamples:           DefaultExitSamples,
	}
}

// WithDefaults fills any zero or negative fields with canonical defaults.
func (p TierPolicy) WithDefaults() TierPolicy {
	d := DefaultTierPolicy()
	if p.PressureLevelElevated <= 0 {
		p.PressureLevelElevated = d.PressureLevelElevated
	}
	if p.PressureLevelSevere <= 0 {
		p.PressureLevelSevere = d.PressureLevelSevere
	}
	if p.Load1PerCPUElevated <= 0 {
		p.Load1PerCPUElevated = d.Load1PerCPUElevated
	}
	if p.MemAvailElevatedMiB <= 0 {
		p.MemAvailElevatedMiB = d.MemAvailElevatedMiB
	}
	if p.MemAvailSevereMiB <= 0 {
		p.MemAvailSevereMiB = d.MemAvailSevereMiB
	}
	if p.SwapUsedElevatedMiB <= 0 {
		p.SwapUsedElevatedMiB = d.SwapUsedElevatedMiB
	}
	if p.DiskFreeElevatedGiB <= 0 {
		p.DiskFreeElevatedGiB = d.DiskFreeElevatedGiB
	}
	if p.DiskFreeSevereGiB <= 0 {
		p.DiskFreeSevereGiB = d.DiskFreeSevereGiB
	}
	if p.EnterSamples <= 0 {
		p.EnterSamples = d.EnterSamples
	}
	if p.ExitSamples <= 0 {
		p.ExitSamples = d.ExitSamples
	}
	return p
}

// Validate checks that policy thresholds and hysteresis counts are internally
// consistent (after applying defaults to zero values, or validating explicitly
// supplied values).
func (p TierPolicy) Validate() error {
	eff := p.WithDefaults()
	for _, f := range []struct {
		name string
		val  float64
	}{
		{"load1_per_cpu_elevated", eff.Load1PerCPUElevated},
		{"mem_avail_elevated_mib", eff.MemAvailElevatedMiB},
		{"mem_avail_severe_mib", eff.MemAvailSevereMiB},
		{"swap_used_elevated_mib", eff.SwapUsedElevatedMiB},
		{"disk_free_elevated_gib", eff.DiskFreeElevatedGiB},
		{"disk_free_severe_gib", eff.DiskFreeSevereGiB},
	} {
		if math.IsNaN(f.val) || math.IsInf(f.val, 0) || f.val <= 0 {
			return fmt.Errorf("invalid %s: must be a positive finite number", f.name)
		}
	}
	if eff.MemAvailSevereMiB > eff.MemAvailElevatedMiB {
		return fmt.Errorf("mem_avail_severe_mib (%.1f) must be <= mem_avail_elevated_mib (%.1f)", eff.MemAvailSevereMiB, eff.MemAvailElevatedMiB)
	}
	if eff.DiskFreeSevereGiB > eff.DiskFreeElevatedGiB {
		return fmt.Errorf("disk_free_severe_gib (%.1f) must be <= disk_free_elevated_gib (%.1f)", eff.DiskFreeSevereGiB, eff.DiskFreeElevatedGiB)
	}
	if eff.PressureLevelSevere < eff.PressureLevelElevated {
		return fmt.Errorf("pressure_level_severe (%d) must be >= pressure_level_elevated (%d)", eff.PressureLevelSevere, eff.PressureLevelElevated)
	}
	return nil
}

type rule struct {
	name     string
	elevated float64
	severe   float64
	below    bool
	shedOnly bool
	optional bool // skipped when nil and not explicitly listed in Missing (e.g. pressure_level on Linux)
	value    func(HostSnapshot) *float64
}

func (p TierPolicy) rules() []rule {
	eff := p.WithDefaults()
	return []rule{
		{
			name:     SensorPressureLevel,
			elevated: float64(eff.PressureLevelElevated),
			severe:   float64(eff.PressureLevelSevere),
			optional: true,
			value: func(s HostSnapshot) *float64 {
				if s.PressureLevel == nil {
					return nil
				}
				v := float64(*s.PressureLevel)
				return &v
			},
		},
		{
			name:     SensorLoad1PerCPU,
			elevated: eff.Load1PerCPUElevated,
			shedOnly: true,
			value:    func(s HostSnapshot) *float64 { return s.Load1PerCPU },
		},
		{
			name:     SensorMemAvailMiB,
			elevated: eff.MemAvailElevatedMiB,
			severe:   eff.MemAvailSevereMiB,
			below:    true,
			value:    func(s HostSnapshot) *float64 { return s.MemAvailMiB },
		},
		{
			name:     SensorSwapUsedMiB,
			elevated: eff.SwapUsedElevatedMiB,
			shedOnly: true,
			value:    func(s HostSnapshot) *float64 { return s.SwapUsedMiB() },
		},
		{
			name:     SensorDiskFreeGiB,
			elevated: eff.DiskFreeElevatedGiB,
			severe:   eff.DiskFreeSevereGiB,
			below:    true,
			value:    func(s HostSnapshot) *float64 { return s.DiskFreeGiB },
		},
	}
}

// Classify evaluates one HostSnapshot against p and returns the raw tier,
// per-sensor readings, threshold reasons, and normalized sorted missing-sensor
// names.
//
// Any missing required sensor (nil, NaN/Inf, or named in snap.Missing) raises
// the raw tier to at least TierElevated so an incomplete snapshot is never
// classified clear.
func (p TierPolicy) Classify(snap HostSnapshot) Classification {
	rules := p.rules()
	missingSet := make(map[string]struct{}, len(snap.Missing))
	var missing []string
	addMissing := func(name string) {
		if name == "" {
			return
		}
		if _, ok := missingSet[name]; ok {
			return
		}
		missingSet[name] = struct{}{}
		missing = append(missing, name)
	}
	for _, m := range snap.Missing {
		addMissing(strings.TrimSpace(m))
	}

	worstRank := TierClear.Rank()
	var reasons []string
	readings := make([]Reading, 0, len(rules))
	for _, r := range rules {
		ptr := r.value(snap)
		_, listedMissing := missingSet[r.name]
		if r.optional && ptr == nil && !listedMissing {
			continue
		}
		if listedMissing || ptr == nil || math.IsNaN(*ptr) || math.IsInf(*ptr, 0) {
			addMissing(r.name)
			worstRank = max(worstRank, TierElevated.Rank())
			readings = append(readings, Reading{
				Name:    r.name,
				Missing: true,
				Tier:    TierElevated,
			})
			continue
		}
		v := *ptr
		worse := func(limit float64) bool {
			if r.below {
				return v < limit
			}
			return v >= limit
		}
		t := TierClear
		switch {
		case !r.shedOnly && worse(r.severe):
			t = TierSevere
		case worse(r.elevated):
			t = TierElevated
		}
		if t != TierClear {
			if r.name == SensorPressureLevel {
				reasons = append(reasons, fmt.Sprintf("%s=%d (%s)", r.name, int(v), t))
			} else {
				reasons = append(reasons, fmt.Sprintf("%s=%.1f (%s)", r.name, v, t))
			}
		}
		worstRank = max(worstRank, t.Rank())
		vCopy := v
		readings = append(readings, Reading{
			Name:  r.name,
			Value: &vCopy,
			Tier:  t,
		})
	}

	if len(missing) > 0 {
		slices.Sort(missing)
		worstRank = max(worstRank, TierElevated.Rank())
	}
	return Classification{
		Tier:     tierFromRank(worstRank),
		Readings: readings,
		Reasons:  reasons,
		Missing:  missing,
	}
}

type sensorHistory struct {
	missingRun int
	read       bool
	lastTier   Tier
}

type governorSample struct {
	tier     Tier
	complete bool
}

// Observation is the stateful output of Governor.Observe.
type Observation struct {
	Tier     Tier            `json:"tier"`
	RawTier  Tier            `json:"raw_tier"`
	Cause    EscalationCause `json:"cause,omitempty"`
	Readings []Reading       `json:"readings"`
	Reasons  []string        `json:"reasons,omitempty"`
	Missing  []string        `json:"missing,omitempty"`
}

// Governor applies TierPolicy classification together with missing-sensor
// escalation and 3-sample enter / 5-sample exit hysteresis.
type Governor struct {
	policy   TierPolicy
	cur      Tier
	curCause EscalationCause
	hist     []governorSample
	sensors  map[string]*sensorHistory
}

// NewGovernor constructs a Governor for policy (applying defaults to any
// unspecified fields).
func NewGovernor(policy TierPolicy) *Governor {
	eff := policy.WithDefaults()
	return &Governor{
		policy:  eff,
		cur:     TierClear,
		sensors: make(map[string]*sensorHistory),
	}
}

// Current returns the governor's current hysteretic tier.
func (g *Governor) Current() Tier {
	if g == nil || g.cur == "" {
		return TierClear
	}
	return g.cur
}

// Sync aligns the governor's current tier and escalation cause with an
// externally computed tier (such as memguard's daemon tier) and clears stale
// hysteresis sample history so subsequent local Observe calls continue cleanly
// from the synchronized state without re-running enter hysteresis.
func (g *Governor) Sync(tier Tier, cause EscalationCause) {
	if g == nil {
		return
	}
	if tier == "" {
		tier = TierClear
	}
	if tier == TierClear {
		cause = EscalationCauseNone
	} else if cause == EscalationCauseNone {
		cause = EscalationCausePressure
	}
	g.cur = tier
	g.curCause = cause
	g.hist = nil
}

// Observe classifies snap, applies per-sensor missing-sensor escalation, and
// advances the enter/exit hysteresis state machine.
func (g *Governor) Observe(snap HostSnapshot) Observation {
	cls := g.policy.Classify(snap)
	rawTier := cls.Tier
	reasons := cls.Reasons
	readings := cls.Readings
	missing := cls.Missing

	pressureTier := TierClear
	for _, rd := range readings {
		if !rd.Missing && rd.Tier.Rank() > pressureTier.Rank() {
			pressureTier = rd.Tier
		}
	}

	missReasons, missSevere := g.escalateMissingSensors(readings, missing)
	if missSevere {
		rawTier = TierSevere
	}
	if len(missReasons) > 0 {
		reasons = append(missReasons, reasons...)
	}
	tier := g.observeTier(rawTier, len(missing) == 0)
	cause := g.updateCause(tier, rawTier, pressureTier, len(missing) > 0, missSevere)
	return Observation{
		Tier:     tier,
		RawTier:  rawTier,
		Cause:    cause,
		Readings: readings,
		Reasons:  reasons,
		Missing:  missing,
	}
}

func escalationCauseForTier(target, pressureTier Tier, hasMissing, missSevere bool) EscalationCause {
	switch target {
	case TierSevere:
		hasPressure := pressureTier == TierSevere
		switch {
		case hasPressure && missSevere:
			return EscalationCauseMixed
		case missSevere:
			return EscalationCauseSensorUnavailable
		case hasPressure:
			return EscalationCausePressure
		default:
			return EscalationCauseNone
		}
	case TierElevated:
		hasPressure := pressureTier.Rank() >= TierElevated.Rank()
		switch {
		case hasPressure && hasMissing:
			return EscalationCauseMixed
		case hasMissing:
			return EscalationCauseSensorUnavailable
		case hasPressure:
			return EscalationCausePressure
		default:
			return EscalationCauseNone
		}
	default:
		return EscalationCauseNone
	}
}

func (g *Governor) updateCause(tier, rawTier, pressureTier Tier, hasMissing, missSevere bool) EscalationCause {
	if tier == TierClear {
		g.curCause = EscalationCauseNone
		return g.curCause
	}
	if rawTier.Rank() >= tier.Rank() {
		if c := escalationCauseForTier(tier, pressureTier, hasMissing, missSevere); c != EscalationCauseNone {
			g.curCause = c
		}
	}
	return g.curCause
}

func (g *Governor) escalateMissingSensors(readings []Reading, missing []string) (reasons []string, severe bool) {
	entry := func(name string) *sensorHistory {
		h, ok := g.sensors[name]
		if !ok {
			h = &sensorHistory{}
			g.sensors[name] = h
		}
		return h
	}
	for _, rd := range readings {
		if rd.Missing {
			continue
		}
		h := entry(rd.Name)
		h.missingRun = 0
		h.read = true
		h.lastTier = rd.Tier
	}
	enterSamples := g.policy.EnterSamples
	for _, name := range missing {
		h := entry(name)
		h.missingRun++
		var cause string
		switch {
		case h.missingRun >= enterSamples:
			cause = fmt.Sprintf("missing for %d consecutive samples", h.missingRun)
		case !h.read:
			cause = "no successful reading since the steward started"
		case h.lastTier.Rank() >= TierElevated.Rank():
			cause = fmt.Sprintf("last reading was %s", h.lastTier)
		}
		reason := fmt.Sprintf("sensor_unavailable: %s (%d/%d)", name, h.missingRun, enterSamples)
		if cause != "" {
			severe = true
			reason += "; severe: " + cause
			for i := range readings {
				if readings[i].Name == name {
					readings[i].Tier = TierSevere
				}
			}
		}
		reasons = append(reasons, reason)
	}
	return reasons, severe
}

func (g *Governor) observeTier(t Tier, complete bool) Tier {
	n := max(g.policy.EnterSamples, g.policy.ExitSamples)
	g.hist = append(g.hist, governorSample{tier: t, complete: complete})
	if len(g.hist) > n {
		g.hist = g.hist[len(g.hist)-n:]
	}
	if !complete && t.Rank() > g.Current().Rank() {
		g.cur = t
		return g.cur
	}
	if run, ok := g.tail(g.policy.EnterSamples); ok {
		lo := run[0].tier
		allAbove := true
		for _, x := range run {
			if x.tier.Rank() < lo.Rank() {
				lo = x.tier
			}
			if x.tier.Rank() <= g.Current().Rank() {
				allAbove = false
			}
		}
		if allAbove {
			g.cur = lo
			return g.cur
		}
	}
	if run, ok := g.tail(g.policy.ExitSamples); ok {
		hi := run[0].tier
		allBelow := true
		for _, x := range run {
			if x.tier.Rank() > hi.Rank() {
				hi = x.tier
			}
			if !x.complete || x.tier.Rank() >= g.Current().Rank() {
				allBelow = false
			}
		}
		if allBelow {
			g.cur = hi
		}
	}
	return g.Current()
}

func (g *Governor) tail(k int) ([]governorSample, bool) {
	if k <= 0 || len(g.hist) < k {
		return nil, false
	}
	return g.hist[len(g.hist)-k:], true
}
