package serve

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

// ResourceTier classifies host resource pressure. Higher severity is worse.
type ResourceTier = hosttelemetry.Tier

const (
	ResourceTierClear    ResourceTier = hosttelemetry.TierClear
	ResourceTierElevated ResourceTier = hosttelemetry.TierElevated
	ResourceTierSevere   ResourceTier = hosttelemetry.TierSevere
)

// EscalationCause distinguishes whether a non-clear host resource tier is
// driven by resource pressure thresholds, unreadable sensors, or both.
type EscalationCause = hosttelemetry.EscalationCause

const (
	EscalationCauseNone              EscalationCause = hosttelemetry.EscalationCauseNone
	EscalationCausePressure          EscalationCause = hosttelemetry.EscalationCausePressure
	EscalationCauseSensorUnavailable EscalationCause = hosttelemetry.EscalationCauseSensorUnavailable
	EscalationCauseMixed             EscalationCause = hosttelemetry.EscalationCauseMixed
)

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
	sensorPressureLevel = hosttelemetry.SensorPressureLevel
	sensorLoad1PerCPU   = hosttelemetry.SensorLoad1PerCPU
	sensorMemAvailMiB   = hosttelemetry.SensorMemAvailMiB
	sensorSwapUsedMiB   = hosttelemetry.SensorSwapUsedMiB
	sensorDiskFreeGiB   = hosttelemetry.SensorDiskFreeGiB
)

// Default hysteresis and polling settings for the embedded host resource steward.
const (
	defaultStewardEnterSamples = hosttelemetry.DefaultEnterSamples
	defaultStewardExitSamples  = hosttelemetry.DefaultExitSamples
	defaultStewardPollInterval = 5 * time.Second
)

// MinHostResourceEnterSamples and MinHostResourceExitSamples are the least
// hysteresis an operator may configure: the 3-sample enter and 5-sample exit
// runs #467 set. Operators may raise them, never lower them.
const (
	MinHostResourceEnterSamples = defaultStewardEnterSamples
	MinHostResourceExitSamples  = defaultStewardExitSamples
)

// HostResourceStatusParams is host.resources.status's request (currently empty).
type HostResourceStatusParams struct{}

// HostResourceDirectivesParams is host.resources.directives's request (currently empty).
type HostResourceDirectivesParams struct{}

// HostResourceSample is one reading of host CPU load, memory, swap, and free
// disk space, aligned with hosttelemetry.HostSnapshot. Any sensor that could
// not be read is left nil (never zero) and named explicitly in Missing so
// callers never confuse an unreadable sensor with a clear reading.
type HostResourceSample struct {
	PressureLevel   *int     `json:"pressure_level,omitempty"`
	Load1           *float64 `json:"load1,omitempty"`
	Load1PerCPU     *float64 `json:"load1_per_cpu,omitempty"`
	CPUs            int      `json:"cpus,omitempty"`
	SwapUsedBytes   *uint64  `json:"swap_used_bytes,omitempty"`
	SwapUsedFrac    *float64 `json:"swap_used_frac,omitempty"`
	PhysBytes       *uint64  `json:"phys_bytes,omitempty"`
	MemAvailMiB     *float64 `json:"mem_avail_mib,omitempty"`
	SwapUsedMiB     *float64 `json:"swap_used_mib,omitempty"`
	DiskFreeGiB     *float64 `json:"disk_free_gib,omitempty"`
	Missing         []string `json:"missing,omitempty"`
	SampledAtUnixMS int64    `json:"sampled_at_unix_ms,omitempty"`
}

// ToSnapshot converts a HostResourceSample into a canonical
// hosttelemetry.HostSnapshot, preserving SwapUsedMiB when SwapUsedBytes is nil.
func (s HostResourceSample) ToSnapshot() hosttelemetry.HostSnapshot {
	snap := hosttelemetry.HostSnapshot{
		PressureLevel:   cloneIntPtr(s.PressureLevel),
		Load1:           cloneFloat64Ptr(s.Load1),
		Load1PerCPU:     cloneFloat64Ptr(s.Load1PerCPU),
		CPUs:            s.CPUs,
		SwapUsedBytes:   cloneUint64Ptr(s.SwapUsedBytes),
		SwapUsedFrac:    cloneFloat64Ptr(s.SwapUsedFrac),
		PhysBytes:       cloneUint64Ptr(s.PhysBytes),
		MemAvailMiB:     cloneFloat64Ptr(s.MemAvailMiB),
		DiskFreeGiB:     cloneFloat64Ptr(s.DiskFreeGiB),
		Missing:         slices.Clone(s.Missing),
		SampledAtUnixMS: s.SampledAtUnixMS,
	}
	if snap.SwapUsedBytes == nil && s.SwapUsedMiB != nil && !math.IsNaN(*s.SwapUsedMiB) && !math.IsInf(*s.SwapUsedMiB, 0) && *s.SwapUsedMiB >= 0 {
		b := uint64(*s.SwapUsedMiB * 1024.0 * 1024.0)
		snap.SwapUsedBytes = &b
	}
	return snap
}

// SampleFromSnapshot converts a canonical hosttelemetry.HostSnapshot into a
// HostResourceSample with SwapUsedMiB populated from SwapUsedBytes.
func SampleFromSnapshot(snap hosttelemetry.HostSnapshot) HostResourceSample {
	cp := snap.Clone()
	return HostResourceSample{
		PressureLevel:   cp.PressureLevel,
		Load1:           cp.Load1,
		Load1PerCPU:     cp.Load1PerCPU,
		CPUs:            cp.CPUs,
		SwapUsedBytes:   cp.SwapUsedBytes,
		SwapUsedFrac:    cp.SwapUsedFrac,
		PhysBytes:       cp.PhysBytes,
		MemAvailMiB:     cp.MemAvailMiB,
		SwapUsedMiB:     cp.SwapUsedMiB(),
		DiskFreeGiB:     cp.DiskFreeGiB,
		Missing:         cp.Missing,
		SampledAtUnixMS: cp.SampledAtUnixMS,
	}
}

// HostResourceReading is one threshold rule's evaluated result.
type HostResourceReading = hosttelemetry.Reading

// HostResourceDirective is one active advisory or admission directive issued by
// the embedded steward.
type HostResourceDirective struct {
	Code                   string       `json:"code"`
	Tier                   ResourceTier `json:"tier"`
	Message                string       `json:"message"`
	RecommendedMaxParallel int          `json:"recommended_max_parallel,omitempty"`
	Reasons                []string     `json:"reasons,omitempty"`
	RecommendedFlags       []string     `json:"recommended_flags,omitempty"`
	ForgeOffloadStatus     string       `json:"forge_offload_status,omitempty"`
}

// HostResourceStatusResult is host.resources.status's cached inline answer.
type HostResourceStatusResult struct {
	Active         bool                    `json:"active"`
	Tier           ResourceTier            `json:"tier"`
	RawTier        ResourceTier            `json:"raw_tier"`
	Cause          EscalationCause         `json:"cause,omitempty"`
	Sample         HostResourceSample      `json:"sample"`
	Readings       []HostResourceReading   `json:"readings"`
	Reasons        []string                `json:"reasons,omitempty"`
	MissingSensors []string                `json:"missing_sensors,omitempty"`
	Directives     []HostResourceDirective `json:"directives"`
	// Memguard is the memguard socket client's state when serve has one
	// (--memguard-socket / MANVI_MEMGUARD_SOCKET), absent otherwise.
	Memguard *MemguardStatus `json:"memguard,omitempty"`
}

// HostResourceDirectivesResult is host.resources.directives's cached inline answer.
type HostResourceDirectivesResult struct {
	Tier               ResourceTier            `json:"tier"`
	Cause              EscalationCause         `json:"cause,omitempty"`
	Directives         []HostResourceDirective `json:"directives"`
	Codes              []string                `json:"codes,omitempty"`
	Hint               string                  `json:"hint,omitempty"`
	Reasons            []string                `json:"reasons,omitempty"`
	RecommendedFlags   []string                `json:"recommended_flags,omitempty"`
	ForgeOffloadStatus string                  `json:"forge_offload_status,omitempty"`
	PauseNewLaunches   bool                    `json:"pause_new_launches"`
}

// HostResourceThresholds configures when host metrics enter elevated or severe
// tiers. Load average and swap usage are shed-only (they raise the tier to
// elevated at most and never refuse new work on their own).
type HostResourceThresholds struct {
	PressureLevelElevated int
	PressureLevelSevere   int
	Load1PerCPUElevated   float64
	MemAvailElevatedMiB   float64
	MemAvailSevereMiB     float64
	SwapUsedElevatedMiB   float64
	DiskFreeElevatedGiB   float64
	DiskFreeSevereGiB     float64
}

// DefaultHostResourceThresholds returns the canonical defaults from
// hosttelemetry.DefaultTierPolicy.
func DefaultHostResourceThresholds() HostResourceThresholds {
	d := hosttelemetry.DefaultTierPolicy()
	return HostResourceThresholds{
		PressureLevelElevated: d.PressureLevelElevated,
		PressureLevelSevere:   d.PressureLevelSevere,
		Load1PerCPUElevated:   d.Load1PerCPUElevated,
		MemAvailElevatedMiB:   d.MemAvailElevatedMiB,
		MemAvailSevereMiB:     d.MemAvailSevereMiB,
		SwapUsedElevatedMiB:   d.SwapUsedElevatedMiB,
		DiskFreeElevatedGiB:   d.DiskFreeElevatedGiB,
		DiskFreeSevereGiB:     d.DiskFreeSevereGiB,
	}
}

// ToPolicy converts thresholds and hysteresis counts into the shared
// hosttelemetry.TierPolicy.
func (t HostResourceThresholds) ToPolicy(enterSamples, exitSamples int) hosttelemetry.TierPolicy {
	return (hosttelemetry.TierPolicy{
		PressureLevelElevated: t.PressureLevelElevated,
		PressureLevelSevere:   t.PressureLevelSevere,
		Load1PerCPUElevated:   t.Load1PerCPUElevated,
		MemAvailElevatedMiB:   t.MemAvailElevatedMiB,
		MemAvailSevereMiB:     t.MemAvailSevereMiB,
		SwapUsedElevatedMiB:   t.SwapUsedElevatedMiB,
		DiskFreeElevatedGiB:   t.DiskFreeElevatedGiB,
		DiskFreeSevereGiB:     t.DiskFreeSevereGiB,
		EnterSamples:          enterSamples,
		ExitSamples:           exitSamples,
	}).WithDefaults()
}

func (t HostResourceThresholds) withDefaults() HostResourceThresholds {
	p := t.ToPolicy(0, 0)
	return HostResourceThresholds{
		PressureLevelElevated: p.PressureLevelElevated,
		PressureLevelSevere:   p.PressureLevelSevere,
		Load1PerCPUElevated:   p.Load1PerCPUElevated,
		MemAvailElevatedMiB:   p.MemAvailElevatedMiB,
		MemAvailSevereMiB:     p.MemAvailSevereMiB,
		SwapUsedElevatedMiB:   p.SwapUsedElevatedMiB,
		DiskFreeElevatedGiB:   p.DiskFreeElevatedGiB,
		DiskFreeSevereGiB:     p.DiskFreeSevereGiB,
	}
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
	// StateFile is the optional atomic hosttelemetry state.json path published
	// by memguard. When empty, hosttelemetry.DefaultStatePath() is checked
	// unless DisableStateFile is true.
	StateFile        string
	StateMaxAge      time.Duration
	DisableStateFile bool
	Sampler          HostResourceSampler
	Now              func() time.Time
	// SkipInitialSample skips the synchronous initial sample in
	// NewHostResourceSteward so tests can drive samples deterministically.
	SkipInitialSample bool

	// directSample and diskFreeGiB replace the kernel sampler and the
	// statfs of DiskPath in tests; nil means the platform implementation.
	directSample func(ctx context.Context, diskPath string) hosttelemetry.HostSnapshot
	diskFreeGiB  func(diskPath string) (float64, bool)
}

// ValidateHostResourceConfig validates an operator-supplied HostResourceConfig
// before starting the steward.
func ValidateHostResourceConfig(cfg HostResourceConfig) error {
	if cfg.StateFile != "" {
		if !filepath.IsAbs(cfg.StateFile) || strings.ContainsRune(cfg.StateFile, '\x00') {
			return fmt.Errorf("host resource state file must be an absolute path: %q", cfg.StateFile)
		}
	}
	if strings.ContainsRune(cfg.DiskPath, '\x00') {
		return fmt.Errorf("host resource disk path must not contain NUL bytes")
	}
	if cfg.PollInterval < 0 {
		return fmt.Errorf("host resource poll interval must be positive, got %s", cfg.PollInterval)
	}
	if cfg.StateMaxAge < 0 {
		return fmt.Errorf("host resource state max age must be positive, got %s", cfg.StateMaxAge)
	}
	if cfg.EnterSamples != 0 && cfg.EnterSamples < MinHostResourceEnterSamples {
		return fmt.Errorf("host resource enter samples must be >= %d, got %d", MinHostResourceEnterSamples, cfg.EnterSamples)
	}
	if cfg.ExitSamples != 0 && cfg.ExitSamples < MinHostResourceExitSamples {
		return fmt.Errorf("host resource exit samples must be >= %d, got %d", MinHostResourceExitSamples, cfg.ExitSamples)
	}
	return cfg.Thresholds.ToPolicy(cfg.EnterSamples, cfg.ExitSamples).Validate()
}

// ClassifyHostResources evaluates one sample against thresholds using the
// shared hosttelemetry.TierPolicy and returns the raw tier, per-sensor
// readings, human-readable threshold reasons, and the normalized, sorted
// missing-sensor list.
func ClassifyHostResources(sample HostResourceSample, th HostResourceThresholds) (ResourceTier, []HostResourceReading, []string, []string) {
	cls := th.ToPolicy(0, 0).Classify(sample.ToSnapshot())
	return cls.Tier, cls.Readings, cls.Reasons, cls.Missing
}

func recommendedParallelFlags(maxParallel int) []string {
	if maxParallel <= 0 {
		maxParallel = 1
	}
	return []string{
		fmt.Sprintf("GOFLAGS=-p=%d", maxParallel),
		fmt.Sprintf("CARGO_BUILD_JOBS=%d", maxParallel),
		fmt.Sprintf("MAKEFLAGS=-j%d", maxParallel),
	}
}

func sanitizeDirectiveLine(raw string) string {
	var line string
	for _, candidate := range strings.Split(strings.ReplaceAll(raw, "\r", "\n"), "\n") {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			line = trimmed
			break
		}
	}
	if line == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(line), 160))
	prevSpace := false
	for _, r := range line {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := strings.TrimSpace(b.String())
	if len(cleaned) > 160 {
		cleaned = strings.TrimSpace(cleaned[:157]) + "..."
	}
	return cleaned
}

func sanitizeDirectiveReasons(reasons []string) []string {
	if len(reasons) == 0 {
		return nil
	}
	out := make([]string, 0, len(reasons))
	for _, r := range reasons {
		if clean := sanitizeDirectiveLine(r); clean != "" {
			out = append(out, clean)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatDirectiveMessage(base string, reasons, flags []string, forgeStatus string) string {
	var b strings.Builder
	b.WriteString(base)
	if len(reasons) > 0 {
		b.WriteString(" Reasons: ")
		b.WriteString(strings.Join(reasons, "; "))
		b.WriteByte('.')
	}
	if len(flags) > 0 {
		b.WriteString(" Recommended flags: ")
		b.WriteString(strings.Join(flags, ", "))
		b.WriteByte('.')
	}
	if forgeStatus != "" {
		b.WriteString(" Forge offload: ")
		b.WriteString(forgeStatus)
		b.WriteByte('.')
	}
	return b.String()
}

func directivesForTier(tier ResourceTier, cause EscalationCause, reasons []string, forgeStatus string) ([]HostResourceDirective, []string, string, []string) {
	cleanReasons := sanitizeDirectiveReasons(reasons)
	cleanForge := sanitizeDirectiveLine(forgeStatus)
	switch tier {
	case ResourceTierElevated:
		const maxParallel = 1
		flags := recommendedParallelFlags(maxParallel)
		baseHint := "Host resource pressure is elevated; reduce build/test parallelism and avoid spawning extra concurrent tools."
		switch cause {
		case EscalationCauseSensorUnavailable:
			baseHint = "Host telemetry sensors are unavailable; reduce build/test parallelism and check host sensor health until readings recover."
		case EscalationCauseMixed:
			baseHint = "Host resource pressure is elevated and telemetry sensors are unavailable; reduce build/test parallelism and check host sensor health."
		}
		hint := formatDirectiveMessage(baseHint, cleanReasons, flags, cleanForge)
		dirs := []HostResourceDirective{
			{
				Code:                   DirectiveThrottleConcurrency,
				Tier:                   ResourceTierElevated,
				Message:                hint,
				RecommendedMaxParallel: maxParallel,
				Reasons:                slices.Clone(cleanReasons),
				RecommendedFlags:       slices.Clone(flags),
				ForgeOffloadStatus:     cleanForge,
			},
		}
		return dirs, []string{DirectiveThrottleConcurrency}, hint, flags
	case ResourceTierSevere:
		const maxParallel = 1
		flags := recommendedParallelFlags(maxParallel)
		baseHint := "Host resource pressure is severe; new session launches are paused and active turns should minimize concurrency."
		basePause := "Host resource pressure is severe; new session launches are paused until pressure clears."
		baseThrottle := "Host resource pressure is severe; minimize concurrency and avoid memory- or disk-intensive operations."
		switch cause {
		case EscalationCauseSensorUnavailable:
			baseHint = "Host telemetry sensors are unavailable; new session launches are paused fail-closed until sensor readings recover, and active turns should minimize concurrency."
			basePause = "Host telemetry sensors are unavailable; new session launches are paused fail-closed until sensor readings recover."
			baseThrottle = "Host telemetry sensors are unavailable; minimize concurrency and check host sensor health until readings recover."
		case EscalationCauseMixed:
			baseHint = "Host resource pressure is severe and telemetry sensors are unavailable; new session launches are paused and active turns should minimize concurrency."
			basePause = "Host resource pressure is severe and telemetry sensors are unavailable; new session launches are paused until pressure and sensor health recover."
			baseThrottle = "Host resource pressure is severe and telemetry sensors are unavailable; minimize concurrency and avoid memory- or disk-intensive operations."
		}
		hint := formatDirectiveMessage(baseHint, cleanReasons, flags, cleanForge)
		pauseMsg := formatDirectiveMessage(basePause, cleanReasons, nil, cleanForge)
		throttleMsg := formatDirectiveMessage(baseThrottle, cleanReasons, flags, cleanForge)
		dirs := []HostResourceDirective{
			{
				Code:               DirectivePauseNewLaunches,
				Tier:               ResourceTierSevere,
				Message:            pauseMsg,
				Reasons:            slices.Clone(cleanReasons),
				ForgeOffloadStatus: cleanForge,
			},
			{
				Code:                   DirectiveThrottleConcurrency,
				Tier:                   ResourceTierSevere,
				Message:                throttleMsg,
				RecommendedMaxParallel: maxParallel,
				Reasons:                slices.Clone(cleanReasons),
				RecommendedFlags:       slices.Clone(flags),
				ForgeOffloadStatus:     cleanForge,
			},
		}
		return dirs, []string{DirectivePauseNewLaunches, DirectiveThrottleConcurrency}, hint, flags
	default:
		return []HostResourceDirective{}, nil, "", nil
	}
}

// HostResourceSteward samples host CPU, memory, swap, and disk metrics in the
// background, maintains a cached tier/directive snapshot for instant inline
// reads, and gates new session launches during severe pressure. It never sends
// SIGKILL or terminates OS processes.
type HostResourceSteward struct {
	cfg     HostResourceConfig
	policy  hosttelemetry.TierPolicy
	sampler HostResourceSampler
	now     func() time.Time

	mu        sync.RWMutex
	gov       *hosttelemetry.Governor
	localDisk localDiskAssessment
	status    HostResourceStatusResult
	dirs      HostResourceDirectivesResult
	runMu     sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
	running   bool
	// inactive is set when the platform has no sensors and no sampler was
	// injected; Start then does nothing and CheckAdmission never refuses.
	inactive bool
	// lastObservedMS is the newest sampled_at fed to the governor (under mu).
	// A state-file snapshot no newer than it is not fed again, so re-reading
	// one published snapshot cannot count toward the enter or exit runs.
	lastObservedMS int64
	// memguard reports the memguard client's state into Status (under mu).
	memguard func() MemguardStatus
	// memguardTier supplies the live daemon-computed tier over IPC (under mu).
	memguardTier func() MemguardTierSnapshot
	// memguardSnapshot returns the latest verified HostSnapshot received over
	// memguard's Unix socket while connected (under mu).
	memguardSnapshot func() (hosttelemetry.HostSnapshot, bool)
	// forgeStatus reports cached Forge offload availability into Directives (under mu).
	forgeStatus func() ForgeStatus
}

// SetMemguardStatusSource makes Status report the memguard client's state, so
// a refused or unverified memguard peer is visible to the host instead of
// reading as a quiet "no gate".
func (s *HostResourceSteward) SetMemguardStatusSource(fn func() MemguardStatus) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.memguard = fn
	s.mu.Unlock()
}

// SetMemguardTierSource wires a live daemon tier reader (typically
// MemguardClient.TierState) so HostResourceSteward obeys memguard's canonical
// tier immediately when connected and falls back cleanly to state.json or its
// local hosttelemetry.Governor on disconnect.
func (s *HostResourceSteward) SetMemguardTierSource(fn func() MemguardTierSnapshot) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.memguardTier = fn
	s.mu.Unlock()
}

// SetMemguardSnapshotSource supplies verified HostSnapshot readings streamed
// over memguard's Unix socket so the steward can consume them directly while
// connected and fall back to the user-owned state.json mirror when disconnected.
func (s *HostResourceSteward) SetMemguardSnapshotSource(fn func() (hosttelemetry.HostSnapshot, bool)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.memguardSnapshot = fn
	s.mu.Unlock()
}

// SetForgeStatusSource configures how the steward reads cached Forge offload
// availability without performing synchronous SSH or network probes.
func (s *HostResourceSteward) SetForgeStatusSource(fn func() ForgeStatus) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.forgeStatus = fn
	s.mu.Unlock()
}

func formatForgeOffloadStatus(st ForgeStatus) string {
	if st.Available {
		if tier := sanitizeDirectiveLine(st.Tier); tier != "" {
			return fmt.Sprintf("available (tier %s)", tier)
		}
		return "available"
	}
	if reason := sanitizeDirectiveLine(st.Reason); reason != "" {
		return "unavailable: " + reason
	}
	return "unavailable"
}

// ForgeStatusSnapshot returns the structured Forge offload availability and
// cached occupancy without performing synchronous SSH or network I/O. The
// second return value reports whether Forge offload is configured/enabled.
func (s *HostResourceSteward) ForgeStatusSnapshot(now time.Time) (ForgeStatus, bool) {
	if s == nil {
		return ForgeStatus{Available: false, Reason: "disabled"}, false
	}
	s.mu.RLock()
	fn := s.forgeStatus
	s.mu.RUnlock()
	if fn != nil {
		return fn(), true
	}
	if !ForgeOffloadEnabled() {
		return ForgeStatus{Available: false, Reason: "disabled"}, false
	}
	return ReadCachedForgeStatus("", now, defaultForgeCacheMaxAge), true
}

func (s *HostResourceSteward) readForgeOffloadStatus(now time.Time) string {
	if s == nil {
		return ""
	}
	st, enabled := s.ForgeStatusSnapshot(now)
	if !enabled {
		return "disabled"
	}
	return formatForgeOffloadStatus(st)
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
	return newHostResourceSteward(cfg, hosttelemetry.SensorsSupported())
}

func newHostResourceSteward(cfg HostResourceConfig, sensorsSupported bool) *HostResourceSteward {
	cfg.Thresholds = cfg.Thresholds.withDefaults()
	// The #467 hysteresis counts are floors: a config may only make the
	// steward slower to enter or leave a tier, never quicker.
	if cfg.EnterSamples < defaultStewardEnterSamples {
		cfg.EnterSamples = defaultStewardEnterSamples
	}
	if cfg.ExitSamples < defaultStewardExitSamples {
		cfg.ExitSamples = defaultStewardExitSamples
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultStewardPollInterval
	}
	if cfg.StateMaxAge <= 0 {
		cfg.StateMaxAge = hosttelemetry.DefaultMaxAge
	}
	diskPath := strings.TrimSpace(cfg.DiskPath)
	if diskPath == "" {
		diskPath = "."
	}
	cfg.DiskPath = diskPath
	stateFile := strings.TrimSpace(cfg.StateFile)
	if stateFile == "" && !cfg.DisableStateFile {
		stateFile = hosttelemetry.DefaultStatePath()
	}
	cfg.StateFile = stateFile

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	policy := cfg.Thresholds.ToPolicy(cfg.EnterSamples, cfg.ExitSamples)
	s := &HostResourceSteward{
		cfg:     cfg,
		policy:  policy,
		sampler: cfg.Sampler,
		now:     nowFn,
		gov:     hosttelemetry.NewGovernor(policy),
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
	if s.sampler == nil {
		s.sampler = s.defaultSample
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
// hysteresis governor. When using the default sampler and a fresh versioned
// memguard state.json is present, Tick adopts the daemon-computed tier directly
// instead of running a second hysteresis window on top.
func (s *HostResourceSteward) Tick(ctx context.Context) HostResourceStatusResult {
	if s.cfg.Sampler == nil {
		sample, daemonSnap := s.sampleStateOrDirect(ctx)
		if sample.SampledAtUnixMS == 0 {
			sample.SampledAtUnixMS = s.now().UnixMilli()
		}
		if daemonSnap != nil && daemonSnap.HasDaemonTier() {
			return s.observeDaemonSnapshot(sample, *daemonSnap)
		}
		return s.Observe(sample)
	}
	sample := s.sampler(ctx)
	if sample.SampledAtUnixMS == 0 {
		sample.SampledAtUnixMS = s.now().UnixMilli()
	}
	return s.Observe(sample)
}

type localDiskAssessment struct {
	tier    ResourceTier
	cause   EscalationCause
	reasons []string
}

type composedTierState struct {
	tier    ResourceTier
	rawTier ResourceTier
	cause   EscalationCause
	reasons []string
}

func assessLocalDisk(readings []HostResourceReading, reasons []string) localDiskAssessment {
	out := localDiskAssessment{tier: ResourceTierClear}
	for i := range readings {
		rd := &readings[i]
		if rd.Name != sensorDiskFreeGiB {
			continue
		}
		if rd.Missing {
			rd.Tier = ResourceTierSevere
			out.tier = ResourceTierSevere
			out.cause = EscalationCauseSensorUnavailable
			for _, r := range reasons {
				if strings.Contains(r, sensorDiskFreeGiB) {
					out.reasons = append(out.reasons, r)
				}
			}
			if len(out.reasons) == 0 {
				out.reasons = []string{fmt.Sprintf("sensor_unavailable: %s (statfs failed)", sensorDiskFreeGiB)}
			}
			return out
		}
		out.tier = rd.Tier
		if rd.Tier != ResourceTierClear {
			out.cause = EscalationCausePressure
			for _, r := range reasons {
				if strings.HasPrefix(r, sensorDiskFreeGiB+"=") {
					out.reasons = append(out.reasons, r)
				}
			}
			if len(out.reasons) == 0 && rd.Value != nil {
				out.reasons = []string{fmt.Sprintf("%s=%.1f (%s)", sensorDiskFreeGiB, *rd.Value, rd.Tier)}
			}
		}
		return out
	}
	return out
}

func combineEscalationCauses(a, b EscalationCause) EscalationCause {
	if a == EscalationCauseNone {
		return b
	}
	if b == EscalationCauseNone || a == b {
		return a
	}
	return EscalationCauseMixed
}

func mergeUniqueReasons(primary, extra []string) []string {
	if len(primary) == 0 && len(extra) == 0 {
		return nil
	}
	out := slices.Clone(primary)
	for _, r := range extra {
		if r == "" || slices.Contains(out, r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func composeDaemonAndDisk(daemonTier, daemonRawTier ResourceTier, daemonCause EscalationCause, daemonReasons []string, disk localDiskAssessment) composedTierState {
	if daemonTier == "" {
		daemonTier = ResourceTierClear
	}
	if daemonRawTier == "" {
		daemonRawTier = daemonTier
	}
	if daemonTier != ResourceTierClear && daemonCause == EscalationCauseNone {
		daemonCause = EscalationCausePressure
	}
	diskTier := disk.tier
	if diskTier == "" {
		diskTier = ResourceTierClear
	}

	tier := daemonTier
	if diskTier.Rank() > tier.Rank() {
		tier = diskTier
	}
	rawTier := daemonRawTier
	if diskTier.Rank() > rawTier.Rank() {
		rawTier = diskTier
	}
	if tier.Rank() > rawTier.Rank() {
		rawTier = tier
	}

	cause := EscalationCauseNone
	if tier != ResourceTierClear {
		if daemonTier == tier {
			cause = combineEscalationCauses(cause, daemonCause)
		}
		if diskTier == tier {
			cause = combineEscalationCauses(cause, disk.cause)
		}
		if cause == EscalationCauseNone {
			cause = EscalationCausePressure
		}
	}

	return composedTierState{
		tier:    tier,
		rawTier: rawTier,
		cause:   cause,
		reasons: mergeUniqueReasons(daemonReasons, disk.reasons),
	}
}

func (s *HostResourceSteward) composeLiveMemguardLocked(ts MemguardTierSnapshot) composedTierState {
	var daemonTier, daemonRawTier ResourceTier
	var daemonCause EscalationCause
	var daemonReasons []string
	if ts.SchemaErr != "" {
		daemonTier = ResourceTierSevere
		daemonRawTier = ResourceTierSevere
		daemonCause = EscalationCauseSensorUnavailable
		daemonReasons = []string{"memguard_schema_error: " + ts.SchemaErr}
	} else {
		daemonTier = ts.Tier
		daemonRawTier = ts.RawTier
		daemonCause = deriveEscalationCause(ts.Tier, ts.Reasons)
		daemonReasons = ts.Reasons
	}
	composed := composeDaemonAndDisk(daemonTier, daemonRawTier, daemonCause, daemonReasons, s.localDisk)
	if s.gov != nil {
		s.gov.Sync(composed.tier, composed.cause)
	}
	return composed
}

func (s *HostResourceSteward) observeDaemonSnapshot(sample HostResourceSample, snap hosttelemetry.HostSnapshot) HostResourceStatusResult {
	cls := s.policy.Classify(sample.ToSnapshot())
	disk := assessLocalDisk(cls.Readings, cls.Reasons)
	composed := composeDaemonAndDisk(snap.Tier, snap.RawTier, deriveEscalationCause(snap.Tier, snap.Reasons), snap.Reasons, disk)
	forgeStatus := s.readForgeOffloadStatus(s.now())
	cleanReasons := sanitizeDirectiveReasons(composed.reasons)
	directives, codes, hint, recFlags := directivesForTier(composed.tier, composed.cause, cleanReasons, forgeStatus)

	s.mu.Lock()
	if sample.SampledAtUnixMS > s.lastObservedMS {
		s.lastObservedMS = sample.SampledAtUnixMS
	}
	s.localDisk = disk
	if s.gov != nil {
		s.gov.Sync(composed.tier, composed.cause)
	}
	sampleCopy := cloneSample(sample, cls.Missing)
	status := HostResourceStatusResult{
		Active:         true,
		Tier:           composed.tier,
		RawTier:        composed.rawTier,
		Cause:          composed.cause,
		Sample:         sampleCopy,
		Readings:       cls.Readings,
		Reasons:        composed.reasons,
		MissingSensors: cls.Missing,
		Directives:     directives,
	}
	dirs := HostResourceDirectivesResult{
		Tier:               composed.tier,
		Cause:              composed.cause,
		Directives:         directives,
		Codes:              codes,
		Hint:               hint,
		Reasons:            cleanReasons,
		RecommendedFlags:   recFlags,
		ForgeOffloadStatus: forgeStatus,
		PauseNewLaunches:   composed.tier == ResourceTierSevere,
	}
	s.status = status
	s.dirs = dirs
	s.mu.Unlock()
	return cloneStatusResult(status)
}

func (s *HostResourceSteward) liveMemguardTier() (MemguardTierSnapshot, bool) {
	s.mu.RLock()
	fn := s.memguardTier
	s.mu.RUnlock()
	if fn == nil {
		return MemguardTierSnapshot{}, false
	}
	ts := fn()
	if !ts.Connected || (!ts.HasTier && ts.SchemaErr == "") {
		return MemguardTierSnapshot{}, false
	}
	return ts, true
}

// Observe classifies one sample, applies the per-sensor missing-sensor rule,
// advances the hysteresis governor, and atomically updates the cached status
// and directives snapshots.
func (s *HostResourceSteward) Observe(sample HostResourceSample) HostResourceStatusResult {
	if sample.SampledAtUnixMS == 0 {
		sample.SampledAtUnixMS = s.now().UnixMilli()
	}
	snap := sample.ToSnapshot()
	forgeStatus := s.readForgeOffloadStatus(s.now())

	s.mu.Lock()
	if sample.SampledAtUnixMS > s.lastObservedMS {
		s.lastObservedMS = sample.SampledAtUnixMS
	}
	obs := s.gov.Observe(snap)
	s.localDisk = assessLocalDisk(slices.Clone(obs.Readings), obs.Reasons)
	sampleCopy := cloneSample(sample, obs.Missing)
	cleanReasons := sanitizeDirectiveReasons(obs.Reasons)
	directives, codes, hint, recFlags := directivesForTier(obs.Tier, obs.Cause, cleanReasons, forgeStatus)
	status := HostResourceStatusResult{
		Active:         true,
		Tier:           obs.Tier,
		RawTier:        obs.RawTier,
		Cause:          obs.Cause,
		Sample:         sampleCopy,
		Readings:       obs.Readings,
		Reasons:        obs.Reasons,
		MissingSensors: obs.Missing,
		Directives:     directives,
	}
	dirs := HostResourceDirectivesResult{
		Tier:               obs.Tier,
		Cause:              obs.Cause,
		Directives:         directives,
		Codes:              codes,
		Hint:               hint,
		Reasons:            cleanReasons,
		RecommendedFlags:   recFlags,
		ForgeOffloadStatus: forgeStatus,
		PauseNewLaunches:   obs.Tier == ResourceTierSevere,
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
	var (
		st          HostResourceStatusResult
		mg          func() MemguardStatus
		composed    composedTierState
		hasLiveTier bool
	)
	if ts, ok := s.liveMemguardTier(); ok {
		s.mu.Lock()
		st = s.status
		mg = s.memguard
		composed = s.composeLiveMemguardLocked(ts)
		s.mu.Unlock()
		hasLiveTier = true
	} else {
		s.mu.RLock()
		st = s.status
		mg = s.memguard
		s.mu.RUnlock()
	}
	out := cloneStatusResult(st)
	if hasLiveTier {
		forgeStatus := s.readForgeOffloadStatus(s.now())
		cleanReasons := sanitizeDirectiveReasons(composed.reasons)
		dirs, _, _, _ := directivesForTier(composed.tier, composed.cause, cleanReasons, forgeStatus)
		out.Tier = composed.tier
		out.RawTier = composed.rawTier
		out.Cause = composed.cause
		out.Reasons = composed.reasons
		out.Directives = dirs
	}
	if mg != nil {
		status := mg()
		out.Memguard = &status
	}
	return out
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
	if ts, ok := s.liveMemguardTier(); ok {
		s.mu.Lock()
		composed := s.composeLiveMemguardLocked(ts)
		s.mu.Unlock()
		forgeStatus := s.readForgeOffloadStatus(s.now())
		cleanReasons := sanitizeDirectiveReasons(composed.reasons)
		dirs, codes, hint, recFlags := directivesForTier(composed.tier, composed.cause, cleanReasons, forgeStatus)
		return HostResourceDirectivesResult{
			Tier:               composed.tier,
			Cause:              composed.cause,
			Directives:         dirs,
			Codes:              codes,
			Hint:               hint,
			Reasons:            cleanReasons,
			RecommendedFlags:   recFlags,
			ForgeOffloadStatus: forgeStatus,
			PauseNewLaunches:   composed.tier == ResourceTierSevere,
		}
	}
	s.mu.RLock()
	d := s.dirs
	s.mu.RUnlock()
	return cloneDirectivesResult(d)
}

func stewardAdmissionSubject(op AdmissionOperation) string {
	if op != "" {
		return admissionOpSubject(op)
	}
	return "new session launches"
}

func deriveEscalationCause(tier ResourceTier, reasons []string) EscalationCause {
	if tier == ResourceTierClear || tier == "" {
		return EscalationCauseNone
	}
	var hasSensor, hasPressure bool
	for _, raw := range reasons {
		r := strings.TrimSpace(raw)
		if r == "" {
			continue
		}
		if strings.HasPrefix(r, "sensor_unavailable:") {
			hasSensor = true
		} else {
			hasPressure = true
		}
	}
	switch {
	case hasSensor && hasPressure:
		return EscalationCauseMixed
	case hasSensor:
		return EscalationCauseSensorUnavailable
	default:
		return EscalationCausePressure
	}
}

func memguardSchemaMismatchRefusal(subject, schemaErr string) *Error {
	return &Error{
		Code:      ErrDependency,
		Message:   fmt.Sprintf("memguard IPC contract error (%s); %s are paused until memguard and Manvi versions match", schemaErr, subject),
		Retryable: false,
		Reason:    ReasonMemguardSchemaMismatch,
	}
}

func stewardSevereAdmissionRefusal(subject string, cause EscalationCause, reasons []string, pressureReason string, withForge bool) *Error {
	var msg string
	reason := pressureReason
	switch cause {
	case EscalationCauseSensorUnavailable:
		msg = fmt.Sprintf("host telemetry sensors are unavailable; %s are paused fail-closed until sensor readings recover", subject)
		reason = ReasonHostSensorUnavailable
	case EscalationCauseMixed:
		msg = fmt.Sprintf("host resource pressure is severe and telemetry sensors are unavailable; %s are paused until pressure and sensor health recover", subject)
		reason = ReasonHostSensorUnavailable
	default:
		msg = fmt.Sprintf("host resource pressure is severe; %s are paused until pressure clears", subject)
	}
	if len(reasons) > 0 {
		msg = fmt.Sprintf("%s (%s)", msg, strings.Join(reasons, "; "))
	}
	if withForge {
		switch cause {
		case EscalationCauseSensorUnavailable:
			msg += " (forge offload does not admit unavailable host telemetry sensors)"
		case EscalationCauseMixed:
			msg += " (forge offload does not admit severe host pressure or unavailable telemetry sensors)"
		default:
			msg += " (forge offload does not admit severe host resource pressure)"
		}
	}
	return &Error{
		Code:         ErrBusy,
		Message:      msg,
		Retryable:    true,
		Reason:       reason,
		RetryAfterMs: retryAfterPressureMs,
	}
}

// CheckAdmission returns a retryable E_BUSY error when the steward's current
// tier is severe, pausing new managed and Mavi session launches until pressure
// or sensor health recovers.
func (s *HostResourceSteward) CheckAdmission() *Error {
	return s.CheckAdmissionFor("")
}

// CheckAdmissionFor returns a structured refusal tailored to op when the
// steward's current tier is severe (memguard's live tier composed with the
// local disk), using EscalationCause to distinguish sensor-unavailable
// escalations from real resource pressure. A live memguard schema mismatch is
// refused as a non-retryable E_DEPENDENCY: waiting does not fix it.
func (s *HostResourceSteward) CheckAdmissionFor(op AdmissionOperation) *Error {
	if s == nil || s.inactive {
		return nil
	}
	subject := stewardAdmissionSubject(op)
	if ts, ok := s.liveMemguardTier(); ok {
		s.mu.Lock()
		composed := s.composeLiveMemguardLocked(ts)
		s.mu.Unlock()
		if ts.SchemaErr != "" {
			return memguardSchemaMismatchRefusal(subject, ts.SchemaErr)
		}
		if composed.tier != ResourceTierSevere {
			return nil
		}
		return stewardSevereAdmissionRefusal(subject, composed.cause, composed.reasons, ReasonHostPressureSevere, false)
	}
	s.mu.RLock()
	tier := s.status.Tier
	cause := s.status.Cause
	reasons := slices.Clone(s.status.Reasons)
	s.mu.RUnlock()
	if tier != ResourceTierSevere {
		return nil
	}
	return stewardSevereAdmissionRefusal(subject, cause, reasons, ReasonHostPressureSevere, false)
}

func float64Ptr(v float64) *float64 {
	return hosttelemetry.Float64Ptr(v)
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneUint64Ptr(p *uint64) *uint64 {
	if p == nil {
		return nil
	}
	v := *p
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
	swapMiB := cloneFloat64Ptr(s.SwapUsedMiB)
	if swapMiB == nil && s.SwapUsedBytes != nil {
		v := float64(*s.SwapUsedBytes) / (1024.0 * 1024.0)
		swapMiB = &v
	}
	return HostResourceSample{
		PressureLevel:   cloneIntPtr(s.PressureLevel),
		Load1:           cloneFloat64Ptr(s.Load1),
		Load1PerCPU:     cloneFloat64Ptr(s.Load1PerCPU),
		CPUs:            s.CPUs,
		SwapUsedBytes:   cloneUint64Ptr(s.SwapUsedBytes),
		SwapUsedFrac:    cloneFloat64Ptr(s.SwapUsedFrac),
		PhysBytes:       cloneUint64Ptr(s.PhysBytes),
		MemAvailMiB:     cloneFloat64Ptr(s.MemAvailMiB),
		SwapUsedMiB:     swapMiB,
		DiskFreeGiB:     cloneFloat64Ptr(s.DiskFreeGiB),
		Missing:         slices.Clone(missing),
		SampledAtUnixMS: s.SampledAtUnixMS,
	}
}

func cloneDirectives(in []HostResourceDirective) []HostResourceDirective {
	if in == nil {
		return nil
	}
	out := make([]HostResourceDirective, len(in))
	for i, d := range in {
		out[i] = HostResourceDirective{
			Code:                   d.Code,
			Tier:                   d.Tier,
			Message:                d.Message,
			RecommendedMaxParallel: d.RecommendedMaxParallel,
			Reasons:                slices.Clone(d.Reasons),
			RecommendedFlags:       slices.Clone(d.RecommendedFlags),
			ForgeOffloadStatus:     d.ForgeOffloadStatus,
		}
	}
	return out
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
		Cause:          st.Cause,
		Sample:         cloneSample(st.Sample, st.Sample.Missing),
		Readings:       readings,
		Reasons:        slices.Clone(st.Reasons),
		MissingSensors: slices.Clone(st.MissingSensors),
		Directives:     cloneDirectives(st.Directives),
	}
}

func cloneDirectivesResult(d HostResourceDirectivesResult) HostResourceDirectivesResult {
	return HostResourceDirectivesResult{
		Tier:               d.Tier,
		Cause:              d.Cause,
		Directives:         cloneDirectives(d.Directives),
		Codes:              slices.Clone(d.Codes),
		Hint:               d.Hint,
		Reasons:            slices.Clone(d.Reasons),
		RecommendedFlags:   slices.Clone(d.RecommendedFlags),
		ForgeOffloadStatus: d.ForgeOffloadStatus,
		PauseNewLaunches:   d.PauseNewLaunches,
	}
}

// Thin wrappers delegating to hosttelemetry parsers for existing unit tests.

func parseProcLoadavg(content string) (float64, bool) {
	return hosttelemetry.ParseProcLoadavg(content)
}

func parseProcMeminfo(content string) (memAvailMiB *float64, swapUsedMiB *float64) {
	_, memAvail, swapBytes, _ := hosttelemetry.ParseProcMeminfo(content)
	if swapBytes != nil {
		swapUsedMiB = float64Ptr(float64(*swapBytes) / (1024.0 * 1024.0))
	}
	return memAvail, swapUsedMiB
}

func parseDarwinLoadavg(raw []byte) (float64, bool) {
	return hosttelemetry.ParseDarwinLoadavg(raw)
}

func parseDarwinSwapUsage(raw []byte) (float64, bool) {
	_, used, ok := hosttelemetry.ParseDarwinSwapUsage(raw)
	if !ok {
		return 0, false
	}
	return float64(used) / (1024.0 * 1024.0), true
}

func parseDarwinVMStat(content string) (float64, bool) {
	return hosttelemetry.ParseDarwinVMStat(content)
}
