package serve

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ResourceTier classifies host resource pressure. Higher severity is worse.
type ResourceTier string

const (
	ResourceTierClear    ResourceTier = "clear"
	ResourceTierElevated ResourceTier = "elevated"
	ResourceTierSevere   ResourceTier = "severe"
)

func (t ResourceTier) rank() int {
	switch t {
	case ResourceTierElevated:
		return 1
	case ResourceTierSevere:
		return 2
	default:
		return 0
	}
}

func tierFromRank(r int) ResourceTier {
	switch {
	case r >= 2:
		return ResourceTierSevere
	case r == 1:
		return ResourceTierElevated
	default:
		return ResourceTierClear
	}
}

// Host resource directive codes emitted by the embedded steward.
const (
	// DirectiveThrottleConcurrency advises active agents to lower build/test
	// parallelism and avoid spawning extra concurrent subprocesses during
	// elevated or severe host pressure, without terminating in-flight turns.
	DirectiveThrottleConcurrency = "throttle_concurrency"
	// DirectivePauseNewLaunches indicates new managed and Mavi session launches
	// are rejected with retryable E_BUSY while host pressure is severe.
	DirectivePauseNewLaunches = "pause_new_launches"
)

// Sensor names reported in HostResourceSample.Missing and HostResourceReading.Name.
const (
	sensorLoad1PerCPU = "load1_per_cpu"
	sensorMemAvailMiB = "mem_avail_mib"
	sensorSwapUsedMiB = "swap_used_mib"
	sensorDiskFreeGiB = "disk_free_gib"
)

// Default hysteresis and polling settings for the embedded host resource steward.
const (
	defaultStewardEnterSamples = 3
	defaultStewardExitSamples  = 5
	defaultStewardPollInterval = 5 * time.Second
)

// HostResourceStatusParams is host.resources.status's request (currently empty).
type HostResourceStatusParams struct{}

// HostResourceDirectivesParams is host.resources.directives's request (currently empty).
type HostResourceDirectivesParams struct{}

// HostResourceSample is one reading of host CPU load, memory, swap, and free
// disk space. Any sensor that could not be read is left nil (never zero) and
// named explicitly in Missing so callers never confuse an unreadable sensor
// with a clear reading.
type HostResourceSample struct {
	Load1           *float64 `json:"load1,omitempty"`
	Load1PerCPU     *float64 `json:"load1_per_cpu,omitempty"`
	MemAvailMiB     *float64 `json:"mem_avail_mib,omitempty"`
	SwapUsedMiB     *float64 `json:"swap_used_mib,omitempty"`
	DiskFreeGiB     *float64 `json:"disk_free_gib,omitempty"`
	Missing         []string `json:"missing,omitempty"`
	SampledAtUnixMS int64    `json:"sampled_at_unix_ms,omitempty"`
}

// HostResourceReading is one threshold rule's evaluated result.
type HostResourceReading struct {
	Name    string       `json:"name"`
	Value   *float64     `json:"value,omitempty"`
	Missing bool         `json:"missing,omitempty"`
	Tier    ResourceTier `json:"tier"`
}

// HostResourceDirective is one active advisory or admission directive issued by
// the embedded steward.
type HostResourceDirective struct {
	Code                   string       `json:"code"`
	Tier                   ResourceTier `json:"tier"`
	Message                string       `json:"message"`
	RecommendedMaxParallel int          `json:"recommended_max_parallel,omitempty"`
}

// HostResourceStatusResult is host.resources.status's cached inline answer.
type HostResourceStatusResult struct {
	Active         bool                    `json:"active"`
	Tier           ResourceTier            `json:"tier"`
	RawTier        ResourceTier            `json:"raw_tier"`
	Sample         HostResourceSample      `json:"sample"`
	Readings       []HostResourceReading   `json:"readings"`
	Reasons        []string                `json:"reasons,omitempty"`
	MissingSensors []string                `json:"missing_sensors,omitempty"`
	Directives     []HostResourceDirective `json:"directives"`
}

// HostResourceDirectivesResult is host.resources.directives's cached inline answer.
type HostResourceDirectivesResult struct {
	Tier             ResourceTier            `json:"tier"`
	Directives       []HostResourceDirective `json:"directives"`
	Codes            []string                `json:"codes,omitempty"`
	Hint             string                  `json:"hint,omitempty"`
	PauseNewLaunches bool                    `json:"pause_new_launches"`
}

// HostResourceThresholds configures when host metrics enter elevated or severe
// tiers. Load average and swap usage are shed-only (they raise the tier to
// elevated at most and never refuse new work on their own).
type HostResourceThresholds struct {
	Load1PerCPUElevated float64
	MemAvailElevatedMiB float64
	MemAvailSevereMiB   float64
	SwapUsedElevatedMiB float64
	DiskFreeElevatedGiB float64
	DiskFreeSevereGiB   float64
}

// DefaultHostResourceThresholds returns conservative defaults suitable for
// developer workstations and build hosts.
func DefaultHostResourceThresholds() HostResourceThresholds {
	return HostResourceThresholds{
		Load1PerCPUElevated: 3.0,
		MemAvailElevatedMiB: 2048,
		MemAvailSevereMiB:   1024,
		SwapUsedElevatedMiB: 2048,
		DiskFreeElevatedGiB: 10,
		DiskFreeSevereGiB:   2,
	}
}

func (t HostResourceThresholds) withDefaults() HostResourceThresholds {
	d := DefaultHostResourceThresholds()
	if t.Load1PerCPUElevated <= 0 {
		t.Load1PerCPUElevated = d.Load1PerCPUElevated
	}
	if t.MemAvailElevatedMiB <= 0 {
		t.MemAvailElevatedMiB = d.MemAvailElevatedMiB
	}
	if t.MemAvailSevereMiB <= 0 {
		t.MemAvailSevereMiB = d.MemAvailSevereMiB
	}
	if t.SwapUsedElevatedMiB <= 0 {
		t.SwapUsedElevatedMiB = d.SwapUsedElevatedMiB
	}
	if t.DiskFreeElevatedGiB <= 0 {
		t.DiskFreeElevatedGiB = d.DiskFreeElevatedGiB
	}
	if t.DiskFreeSevereGiB <= 0 {
		t.DiskFreeSevereGiB = d.DiskFreeSevereGiB
	}
	return t
}

// HostResourceSampler reads one host resource snapshot.
type HostResourceSampler func(ctx context.Context) HostResourceSample

// HostResourceConfig configures an embedded HostResourceSteward.
type HostResourceConfig struct {
	Thresholds   HostResourceThresholds
	EnterSamples int
	ExitSamples  int
	PollInterval time.Duration
	DiskPath     string
	Sampler      HostResourceSampler
	Now          func() time.Time
	// SkipInitialSample skips the synchronous initial sample in
	// NewHostResourceSteward so tests can drive samples deterministically.
	SkipInitialSample bool
}

type resourceRule struct {
	name     string
	elevated float64
	severe   float64
	below    bool // lower values are worse (available memory, free disk)
	shedOnly bool // raises tier to elevated at most
	value    func(HostResourceSample) *float64
}

func rulesForThresholds(th HostResourceThresholds) []resourceRule {
	th = th.withDefaults()
	return []resourceRule{
		{
			name:     sensorLoad1PerCPU,
			elevated: th.Load1PerCPUElevated,
			shedOnly: true,
			value:    func(s HostResourceSample) *float64 { return s.Load1PerCPU },
		},
		{
			name:     sensorMemAvailMiB,
			elevated: th.MemAvailElevatedMiB,
			severe:   th.MemAvailSevereMiB,
			below:    true,
			value:    func(s HostResourceSample) *float64 { return s.MemAvailMiB },
		},
		{
			name:     sensorSwapUsedMiB,
			elevated: th.SwapUsedElevatedMiB,
			shedOnly: true,
			value:    func(s HostResourceSample) *float64 { return s.SwapUsedMiB },
		},
		{
			name:     sensorDiskFreeGiB,
			elevated: th.DiskFreeElevatedGiB,
			severe:   th.DiskFreeSevereGiB,
			below:    true,
			value:    func(s HostResourceSample) *float64 { return s.DiskFreeGiB },
		},
	}
}

// ClassifyHostResources evaluates one sample against thresholds and returns the
// raw tier, per-sensor readings, human-readable threshold reasons, and the
// normalized, sorted missing-sensor list.
//
// A missing sensor (nil, NaN or infinite value, or named in sample.Missing)
// raises the raw tier to elevated and its reading is marked Missing with tier
// elevated: a sample with a sensor missing is never clear. Whether the miss is
// severe depends on that sensor's history (how long it has been missing, and
// what its last successful reading was), which one sample cannot show; the
// steward applies that rule in Observe.
func ClassifyHostResources(sample HostResourceSample, th HostResourceThresholds) (ResourceTier, []HostResourceReading, []string, []string) {
	rules := rulesForThresholds(th)
	missingSet := make(map[string]struct{}, len(sample.Missing))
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
	for _, m := range sample.Missing {
		addMissing(strings.TrimSpace(m))
	}

	worstRank := ResourceTierClear.rank()
	var reasons []string
	readings := make([]HostResourceReading, 0, len(rules))
	for _, r := range rules {
		ptr := r.value(sample)
		_, listedMissing := missingSet[r.name]
		if listedMissing || ptr == nil || math.IsNaN(*ptr) || math.IsInf(*ptr, 0) {
			addMissing(r.name)
			worstRank = max(worstRank, ResourceTierElevated.rank())
			readings = append(readings, HostResourceReading{
				Name:    r.name,
				Missing: true,
				Tier:    ResourceTierElevated,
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
		t := ResourceTierClear
		switch {
		case !r.shedOnly && worse(r.severe):
			t = ResourceTierSevere
		case worse(r.elevated):
			t = ResourceTierElevated
		}
		if t != ResourceTierClear {
			reasons = append(reasons, fmt.Sprintf("%s=%.1f (%s)", r.name, v, t))
		}
		worstRank = max(worstRank, t.rank())
		vCopy := v
		readings = append(readings, HostResourceReading{
			Name:  r.name,
			Value: &vCopy,
			Tier:  t,
		})
	}

	if len(missing) > 0 {
		slices.Sort(missing)
		worstRank = max(worstRank, ResourceTierElevated.rank())
	}
	return tierFromRank(worstRank), readings, reasons, missing
}

// sensorHistory is what the steward remembers about one sensor between samples.
type sensorHistory struct {
	// missingRun counts consecutive samples in which the sensor was missing.
	missingRun int
	// read is set once the sensor has produced a successful reading.
	read bool
	// lastTier is the tier of the sensor's last successful reading.
	lastTier ResourceTier
}

// escalateMissingSensors applies the missing-sensor rule to one classified
// sample and updates each sensor's history. Every missing sensor gets a
// "sensor_unavailable: <name> (k/n)" reason, where k is how many consecutive
// samples it has been missing and n is enterSamples. A missing sensor is severe
// (its reading's tier is raised to severe and severe is returned true) when it
// has been missing for enterSamples consecutive samples, when it has never been
// read since the steward started, or when its last successful reading was
// already elevated or severe; otherwise it stays elevated, as classified.
func escalateMissingSensors(hist map[string]*sensorHistory, enterSamples int, readings []HostResourceReading, missing []string) (reasons []string, severe bool) {
	entry := func(name string) *sensorHistory {
		h, ok := hist[name]
		if !ok {
			h = &sensorHistory{}
			hist[name] = h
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
	for _, name := range missing {
		h := entry(name)
		h.missingRun++
		var cause string
		switch {
		case h.missingRun >= enterSamples:
			cause = fmt.Sprintf("missing for %d consecutive samples", h.missingRun)
		case !h.read:
			cause = "no successful reading since the steward started"
		case h.lastTier.rank() >= ResourceTierElevated.rank():
			cause = fmt.Sprintf("last reading was %s", h.lastTier)
		}
		reason := fmt.Sprintf("sensor_unavailable: %s (%d/%d)", name, h.missingRun, enterSamples)
		if cause != "" {
			severe = true
			reason += "; severe: " + cause
			for i := range readings {
				if readings[i].Name == name {
					readings[i].Tier = ResourceTierSevere
				}
			}
		}
		reasons = append(reasons, reason)
	}
	return reasons, severe
}

// resourceGovernor applies 3-sample enter / 5-sample exit hysteresis, matching
// forge-sched's verdict.Governor. An incomplete sample (a sensor missing)
// escalates immediately without waiting for EnterSamples, and never counts
// toward the ExitSamples run: leaving a tier takes ExitSamples consecutive
// complete samples below it.
type resourceGovernor struct {
	enterSamples int
	exitSamples  int
	cur          ResourceTier
	hist         []governorSample
}

type governorSample struct {
	tier     ResourceTier
	complete bool
}

func newResourceGovernor(enterSamples, exitSamples int) *resourceGovernor {
	if enterSamples <= 0 {
		enterSamples = defaultStewardEnterSamples
	}
	if exitSamples <= 0 {
		exitSamples = defaultStewardExitSamples
	}
	return &resourceGovernor{
		enterSamples: enterSamples,
		exitSamples:  exitSamples,
		cur:          ResourceTierClear,
	}
}

func (g *resourceGovernor) current() ResourceTier {
	if g.cur == "" {
		return ResourceTierClear
	}
	return g.cur
}

// observe feeds one sample's raw tier into the governor. complete is false
// when any sensor was missing: such a sample escalates to its tier at once and
// resets the exit run.
func (g *resourceGovernor) observe(t ResourceTier, complete bool) ResourceTier {
	n := max(g.enterSamples, g.exitSamples)
	g.hist = append(g.hist, governorSample{tier: t, complete: complete})
	if len(g.hist) > n {
		g.hist = g.hist[len(g.hist)-n:]
	}
	if !complete && t.rank() > g.current().rank() {
		g.cur = t
		return g.cur
	}
	if run, ok := g.tail(g.enterSamples); ok {
		lo := run[0].tier
		allAbove := true
		for _, x := range run {
			if x.tier.rank() < lo.rank() {
				lo = x.tier
			}
			if x.tier.rank() <= g.current().rank() {
				allAbove = false
			}
		}
		if allAbove {
			g.cur = lo
			return g.cur
		}
	}
	if run, ok := g.tail(g.exitSamples); ok {
		hi := run[0].tier
		allBelow := true
		for _, x := range run {
			if x.tier.rank() > hi.rank() {
				hi = x.tier
			}
			if !x.complete || x.tier.rank() >= g.current().rank() {
				allBelow = false
			}
		}
		if allBelow {
			g.cur = hi
		}
	}
	return g.current()
}

func (g *resourceGovernor) tail(k int) ([]governorSample, bool) {
	if k <= 0 || len(g.hist) < k {
		return nil, false
	}
	return g.hist[len(g.hist)-k:], true
}

func directivesForTier(tier ResourceTier) ([]HostResourceDirective, []string, string) {
	switch tier {
	case ResourceTierElevated:
		hint := "Host resource pressure is elevated; reduce build/test parallelism and avoid spawning extra concurrent tools."
		dirs := []HostResourceDirective{
			{
				Code:                   DirectiveThrottleConcurrency,
				Tier:                   ResourceTierElevated,
				Message:                hint,
				RecommendedMaxParallel: 1,
			},
		}
		return dirs, []string{DirectiveThrottleConcurrency}, hint
	case ResourceTierSevere:
		hint := "Host resource pressure is severe; new session launches are paused and active turns should minimize concurrency."
		dirs := []HostResourceDirective{
			{
				Code:    DirectivePauseNewLaunches,
				Tier:    ResourceTierSevere,
				Message: "Host resource pressure is severe; new session launches are paused until pressure clears.",
			},
			{
				Code:                   DirectiveThrottleConcurrency,
				Tier:                   ResourceTierSevere,
				Message:                "Host resource pressure is severe; minimize concurrency and avoid memory- or disk-intensive operations.",
				RecommendedMaxParallel: 1,
			},
		}
		return dirs, []string{DirectivePauseNewLaunches, DirectiveThrottleConcurrency}, hint
	default:
		return []HostResourceDirective{}, nil, ""
	}
}

// HostResourceSteward samples host CPU, memory, swap, and disk metrics in the
// background, maintains a cached tier/directive snapshot for instant inline
// reads, and gates new session launches during severe pressure. It never sends
// SIGKILL or terminates OS processes.
type HostResourceSteward struct {
	cfg     HostResourceConfig
	sampler HostResourceSampler
	now     func() time.Time

	mu      sync.RWMutex
	gov     *resourceGovernor
	sensors map[string]*sensorHistory
	status  HostResourceStatusResult
	dirs    HostResourceDirectivesResult
	runMu   sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	running bool
	// inactive is set when the platform has no sensors and no sampler was
	// injected; Start then does nothing and CheckAdmission never refuses.
	inactive bool
}

// NewHostResourceSteward constructs an embedded host resource steward. Unless
// SkipInitialSample is true, it captures one initial snapshot synchronously so
// cached inline reads have live data immediately without blocking future calls.
//
// On a platform with no sensor implementation (anything but linux and darwin)
// and no injected Sampler, the steward is inactive: it reports Active=false,
// names every sensor as missing with the reason, never samples, and never
// refuses admission. An unsupported platform is not a failed reading.
func NewHostResourceSteward(cfg HostResourceConfig) *HostResourceSteward {
	return newHostResourceSteward(cfg, hostResourceSensorsSupported)
}

func newHostResourceSteward(cfg HostResourceConfig, sensorsSupported bool) *HostResourceSteward {
	cfg.Thresholds = cfg.Thresholds.withDefaults()
	if cfg.EnterSamples <= 0 {
		cfg.EnterSamples = defaultStewardEnterSamples
	}
	if cfg.ExitSamples <= 0 {
		cfg.ExitSamples = defaultStewardExitSamples
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultStewardPollInterval
	}
	diskPath := strings.TrimSpace(cfg.DiskPath)
	if diskPath == "" {
		diskPath = "."
	}
	cfg.DiskPath = diskPath
	sampler := cfg.Sampler
	if sampler == nil {
		sampler = func(ctx context.Context) HostResourceSample {
			return samplePlatformHostResources(ctx, diskPath)
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	s := &HostResourceSteward{
		cfg:     cfg,
		sampler: sampler,
		now:     nowFn,
		gov:     newResourceGovernor(cfg.EnterSamples, cfg.ExitSamples),
		sensors: make(map[string]*sensorHistory),
		status: HostResourceStatusResult{
			Active:     true,
			Tier:       ResourceTierClear,
			RawTier:    ResourceTierClear,
			Readings:   []HostResourceReading{},
			Directives: []HostResourceDirective{},
		},
		dirs: HostResourceDirectivesResult{
			Tier:       ResourceTierClear,
			Directives: []HostResourceDirective{},
		},
	}
	if cfg.Sampler == nil && !sensorsSupported {
		missing := []string{sensorDiskFreeGiB, sensorLoad1PerCPU, sensorMemAvailMiB, sensorSwapUsedMiB}
		s.inactive = true
		s.status.Active = false
		s.status.MissingSensors = missing
		s.status.Sample.Missing = slices.Clone(missing)
		s.status.Reasons = []string{"sensors_unsupported: no host resource sensors on " + runtime.GOOS + "; launches are not gated"}
		return s
	}
	if !cfg.SkipInitialSample {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		s.Tick(ctx)
		cancel()
	}
	return s
}

// Start launches the background sampling loop until ctx is cancelled or Stop is
// called. Calling Start while already running is a no-op.
func (s *HostResourceSteward) Start(ctx context.Context) {
	if s == nil {
		return
	}
	if s.inactive {
		return
	}
	s.runMu.Lock()
	if s.running {
		s.runMu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.cancel = cancel
	s.done = done
	s.running = true
	interval := s.cfg.PollInterval
	s.runMu.Unlock()

	go func() {
		defer func() {
			s.runMu.Lock()
			s.running = false
			s.runMu.Unlock()
			close(done)
		}()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				s.Tick(loopCtx)
			}
		}
	}()
}

// Stop terminates the background sampling loop and waits for it to exit.
func (s *HostResourceSteward) Stop() {
	if s == nil {
		return
	}
	s.runMu.Lock()
	cancel := s.cancel
	done := s.done
	s.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// Tick runs the configured sampler once and feeds the resulting sample into the
// hysteresis governor.
func (s *HostResourceSteward) Tick(ctx context.Context) HostResourceStatusResult {
	sample := s.sampler(ctx)
	if sample.SampledAtUnixMS == 0 {
		sample.SampledAtUnixMS = s.now().UnixMilli()
	}
	return s.Observe(sample)
}

// Observe classifies one sample, applies the per-sensor missing-sensor rule,
// advances the hysteresis governor, and atomically updates the cached status
// and directives snapshots.
func (s *HostResourceSteward) Observe(sample HostResourceSample) HostResourceStatusResult {
	if sample.SampledAtUnixMS == 0 {
		sample.SampledAtUnixMS = s.now().UnixMilli()
	}
	rawTier, readings, reasons, missing := ClassifyHostResources(sample, s.cfg.Thresholds)
	sampleCopy := cloneSample(sample, missing)

	s.mu.Lock()
	missReasons, missSevere := escalateMissingSensors(s.sensors, s.cfg.EnterSamples, readings, missing)
	if missSevere {
		rawTier = ResourceTierSevere
	}
	if len(missReasons) > 0 {
		reasons = append(missReasons, reasons...)
	}
	tier := s.gov.observe(rawTier, len(missing) == 0)
	directives, codes, hint := directivesForTier(tier)
	status := HostResourceStatusResult{
		Active:         true,
		Tier:           tier,
		RawTier:        rawTier,
		Sample:         sampleCopy,
		Readings:       readings,
		Reasons:        reasons,
		MissingSensors: missing,
		Directives:     directives,
	}
	dirs := HostResourceDirectivesResult{
		Tier:             tier,
		Directives:       directives,
		Codes:            codes,
		Hint:             hint,
		PauseNewLaunches: tier == ResourceTierSevere,
	}
	s.status = status
	s.dirs = dirs
	s.mu.Unlock()
	return cloneStatusResult(status)
}

// Status returns a deep copy of the cached host resource status immediately
// without running OS syscalls or blocking the serve read loop.
func (s *HostResourceSteward) Status() HostResourceStatusResult {
	if s == nil {
		return HostResourceStatusResult{
			Active:     false,
			Tier:       ResourceTierClear,
			RawTier:    ResourceTierClear,
			Readings:   []HostResourceReading{},
			Directives: []HostResourceDirective{},
		}
	}
	s.mu.RLock()
	st := s.status
	s.mu.RUnlock()
	return cloneStatusResult(st)
}

// Directives returns a deep copy of the cached host resource directives
// immediately without blocking.
func (s *HostResourceSteward) Directives() HostResourceDirectivesResult {
	if s == nil {
		return HostResourceDirectivesResult{
			Tier:       ResourceTierClear,
			Directives: []HostResourceDirective{},
		}
	}
	s.mu.RLock()
	d := s.dirs
	s.mu.RUnlock()
	return cloneDirectivesResult(d)
}

// CheckAdmission returns a retryable E_BUSY error when the steward's current
// tier is severe, pausing new managed and Mavi session launches until pressure
// clears.
func (s *HostResourceSteward) CheckAdmission() *Error {
	if s == nil || s.inactive {
		return nil
	}
	s.mu.RLock()
	tier := s.status.Tier
	reasons := slices.Clone(s.status.Reasons)
	s.mu.RUnlock()
	if tier != ResourceTierSevere {
		return nil
	}
	msg := "host resource pressure is severe; new session launches are paused until pressure clears"
	if len(reasons) > 0 {
		msg = fmt.Sprintf("%s (%s)", msg, strings.Join(reasons, "; "))
	}
	return &Error{
		Code:      ErrBusy,
		Message:   msg,
		Retryable: true,
	}
}

func float64Ptr(v float64) *float64 {
	return &v
}

func cloneFloat64Ptr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneSample(s HostResourceSample, missing []string) HostResourceSample {
	return HostResourceSample{
		Load1:           cloneFloat64Ptr(s.Load1),
		Load1PerCPU:     cloneFloat64Ptr(s.Load1PerCPU),
		MemAvailMiB:     cloneFloat64Ptr(s.MemAvailMiB),
		SwapUsedMiB:     cloneFloat64Ptr(s.SwapUsedMiB),
		DiskFreeGiB:     cloneFloat64Ptr(s.DiskFreeGiB),
		Missing:         slices.Clone(missing),
		SampledAtUnixMS: s.SampledAtUnixMS,
	}
}

func cloneStatusResult(st HostResourceStatusResult) HostResourceStatusResult {
	readings := make([]HostResourceReading, len(st.Readings))
	for i, r := range st.Readings {
		readings[i] = HostResourceReading{
			Name:    r.Name,
			Value:   cloneFloat64Ptr(r.Value),
			Missing: r.Missing,
			Tier:    r.Tier,
		}
	}
	return HostResourceStatusResult{
		Active:         st.Active,
		Tier:           st.Tier,
		RawTier:        st.RawTier,
		Sample:         cloneSample(st.Sample, st.Sample.Missing),
		Readings:       readings,
		Reasons:        slices.Clone(st.Reasons),
		MissingSensors: slices.Clone(st.MissingSensors),
		Directives:     slices.Clone(st.Directives),
	}
}

func cloneDirectivesResult(d HostResourceDirectivesResult) HostResourceDirectivesResult {
	return HostResourceDirectivesResult{
		Tier:             d.Tier,
		Directives:       slices.Clone(d.Directives),
		Codes:            slices.Clone(d.Codes),
		Hint:             d.Hint,
		PauseNewLaunches: d.PauseNewLaunches,
	}
}

// Cross-platform raw parser helpers kept build-tag neutral so Linux CI tests
// both Linux and macOS parsing paths deterministically.

func parseProcLoadavg(content string) (float64, bool) {
	fields := strings.Fields(content)
	if len(fields) < 1 {
		return 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

func parseProcMeminfo(content string) (memAvailMiB *float64, swapUsedMiB *float64) {
	var (
		hasMemAvail  bool
		memAvailKB   float64
		hasSwapTotal bool
		swapTotalKB  float64
		hasSwapFree  bool
		swapFreeKB   float64
	)
	for line := range strings.SplitSeq(content, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		val, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
			continue
		}
		switch strings.TrimSpace(key) {
		case "MemAvailable":
			memAvailKB = val
			hasMemAvail = true
		case "SwapTotal":
			swapTotalKB = val
			hasSwapTotal = true
		case "SwapFree":
			swapFreeKB = val
			hasSwapFree = true
		}
	}
	if hasMemAvail {
		memAvailMiB = float64Ptr(memAvailKB / 1024.0)
	}
	if hasSwapTotal && hasSwapFree {
		usedKB := swapTotalKB - swapFreeKB
		if usedKB < 0 {
			usedKB = 0
		}
		swapUsedMiB = float64Ptr(usedKB / 1024.0)
	}
	return memAvailMiB, swapUsedMiB
}

// parseDarwinLoadavg parses the raw bytes returned by sysctl vm.loadavg
// (struct loadavg: uint32 ldavg[3], padding/long fscale).
func parseDarwinLoadavg(raw []byte) (float64, bool) {
	if len(raw) < 24 {
		return 0, false
	}
	ld0 := binary.LittleEndian.Uint32(raw[0:4])
	fscale := binary.LittleEndian.Uint64(raw[16:24])
	if fscale == 0 {
		return 0, false
	}
	return float64(ld0) / float64(fscale), true
}

// parseDarwinSwapUsage parses the raw bytes returned by sysctl vm.swapusage
// (struct xsw_usage: uint64 total, uint64 avail, uint64 used, ...).
func parseDarwinSwapUsage(raw []byte) (float64, bool) {
	if len(raw) < 24 {
		return 0, false
	}
	usedBytes := binary.LittleEndian.Uint64(raw[16:24])
	return float64(usedBytes) / (1024.0 * 1024.0), true
}

// parseDarwinVMStat parses `/usr/bin/vm_stat` output into available memory in
// MiB (free + inactive + purgeable pages * page size).
func parseDarwinVMStat(content string) (float64, bool) {
	var (
		pageSize  uint64
		freePages uint64
		inactive  uint64
		purgeable uint64
		hasFree   bool
	)
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if pageSize == 0 && strings.Contains(line, "page size of ") {
			_, after, ok := strings.Cut(line, "page size of ")
			if ok {
				numStr, _, _ := strings.Cut(after, " ")
				if ps, err := strconv.ParseUint(strings.TrimSpace(numStr), 10, 64); err == nil && ps > 0 {
					pageSize = ps
				}
			}
			continue
		}
		key, valStr, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		valStr = strings.TrimSuffix(strings.TrimSpace(valStr), ".")
		val, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Pages free":
			freePages = val
			hasFree = true
		case "Pages inactive":
			inactive = val
		case "Pages purgeable":
			purgeable = val
		}
	}
	if pageSize == 0 || !hasFree {
		return 0, false
	}
	availBytes := float64(freePages+inactive+purgeable) * float64(pageSize)
	return availBytes / (1024.0 * 1024.0), true
}
