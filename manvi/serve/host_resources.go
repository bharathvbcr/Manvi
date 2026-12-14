package serve

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const (
	// HostResourceEvidenceType is the dc-store evidence row type for durable
	// host_resource_state snapshots persisted across sidecar restarts and shared
	// across connected hosts.
	HostResourceEvidenceType = "waylode.host.resources"
	// HostResourceEvidenceTaskID is the synthetic task_id used to store and query
	// durable host resource state records in dc-store.
	HostResourceEvidenceTaskID = "__waylode_host_resources__"

	hostResourceEvidenceVersion = 1
	hostResourceStoreTimeout    = 5 * time.Second

	// DefaultWorkQueueConcurrencyLimit is the base work_queue concurrency limit
	// under calm host conditions (bounded 1..4).
	DefaultWorkQueueConcurrencyLimit = 4
	defaultHostSampleInterval        = 5 * time.Second
	defaultHostPersistInterval       = 30 * time.Second
	defaultHostStateStaleAfter       = 5 * time.Minute
	defaultEscalateSamples           = 2
	defaultCalmSamples               = 3
)

// HostResourceTier classifies live host resource pressure.
type HostResourceTier string

const (
	HostTierCalm     HostResourceTier = "calm"
	HostTierElevated HostResourceTier = "elevated"
	HostTierSevere   HostResourceTier = "severe"
)

func hostTierRank(t HostResourceTier) int {
	switch t {
	case HostTierSevere:
		return 2
	case HostTierElevated:
		return 1
	default:
		return 0
	}
}

func normalizeHostTier(raw string) HostResourceTier {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(HostTierSevere):
		return HostTierSevere
	case string(HostTierElevated):
		return HostTierElevated
	default:
		return HostTierCalm
	}
}

// HostResourceSample is one point-in-time measurement of host CPU, memory,
// swap, and disk headroom.
type HostResourceSample struct {
	CPUPercent         float64 `json:"cpu_percent"`
	MemoryUsedPercent  float64 `json:"memory_used_percent"`
	MemoryAvailableMiB int64   `json:"memory_available_mib"`
	MemoryTotalMiB     int64   `json:"memory_total_mib,omitempty"`
	SwapUsedPercent    float64 `json:"swap_used_percent,omitempty"`
	DiskFreeMiB        int64   `json:"disk_free_mib"`
	DiskTotalMiB       int64   `json:"disk_total_mib,omitempty"`
	DiskUsedPercent    float64 `json:"disk_used_percent"`
	NumCPU             int     `json:"num_cpu,omitempty"`
	SampledAtMS        uint64  `json:"sampled_at_ms"`
}

// HostResourceDirective is an active operational directive broadcast to
// supervised agents and hosts when host pressure rises.
type HostResourceDirective struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Summary  string `json:"summary"`
	Action   string `json:"action"`
}

// HostResourceSnapshot is the durable per-host state persisted in dc-store and
// mirrored in the lease schema's host_resource_state table.
type HostResourceSnapshot struct {
	HostID                    string                  `json:"host_id"`
	Revision                  int64                   `json:"revision"`
	Tier                      string                  `json:"tier"`
	EffectiveConcurrencyLimit int                     `json:"effective_concurrency_limit"`
	PauseNewLeases            bool                    `json:"pause_new_leases,omitempty"`
	Sample                    HostResourceSample      `json:"sample"`
	Directives                []HostResourceDirective `json:"directives,omitempty"`
	Limits                    sandbox.ResourceLimits  `json:"limits,omitzero"`
	UpdatedAtMS               uint64                  `json:"updated_at_ms"`
}

type hostResourceRecord struct {
	V        uint32               `json:"v"`
	Snapshot HostResourceSnapshot `json:"snapshot"`
}

// HostResourceSampler samples live host CPU, memory, swap, and disk telemetry.
type HostResourceSampler func(ctx context.Context) (HostResourceSample, error)

// HostResourceConfig configures the host resource steward and hysteresis filter.
type HostResourceConfig struct {
	HostID               string
	DiskPath             string
	BaseConcurrencyLimit int
	SampleInterval       time.Duration
	PersistInterval      time.Duration
	StaleAfter           time.Duration
	EscalateSamples      int
	CalmSamples          int
	Sampler              HostResourceSampler
	Now                  func() time.Time
	GOOS                 string
	CgroupAvailable      *bool
	ContainerRuntime     sandbox.ContainerRuntimeKind
	IsolationPosture     sandbox.IsolationPosture
}

// HostResourceGovernor samples host telemetry, applies hysteresis filtering,
// persists throttled snapshots to dc-store, aggregates multi-host capacity,
// computes dynamic sandbox ResourceLimits, and enforces admission gates.
type HostResourceGovernor struct {
	mu               sync.Mutex
	hostID           string
	diskPath         string
	baseConcurrency  int
	sampleInterval   time.Duration
	persistInterval  time.Duration
	staleAfter       time.Duration
	escalateRequired int
	calmRequired     int
	sampler          HostResourceSampler
	now              func() time.Time
	store            budgetEvidenceStore
	goos             string
	cgroupAvailable  bool
	containerRuntime sandbox.ContainerRuntimeKind
	isolationPosture sandbox.IsolationPosture

	// Local host state (guarded by mu).
	localRevision     int64
	localTier         HostResourceTier
	pendingEscalate   HostResourceTier
	escalateStreak    int
	calmStreak        int
	lastSample        HostResourceSample
	lastPersistAt     time.Time
	lastPersistedTier HostResourceTier
	hydratedFromStore bool

	// Multi-host table keyed by host_id (includes local host once sampled or hydrated).
	hosts map[string]HostResourceSnapshot

	// Background steward lifecycle.
	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

// NewHostResourceGovernor builds an in-memory HostResourceGovernor with no store.
func NewHostResourceGovernor(cfg HostResourceConfig) *HostResourceGovernor {
	g, _ := NewHostResourceGovernorWithStore(context.Background(), nil, cfg)
	return g
}

// NewHostResourceGovernorWithStore constructs a HostResourceGovernor backed by
// dc-store evidence records and hydrates any active host pressure state
// persisted prior to restart.
func NewHostResourceGovernorWithStore(ctx context.Context, evStore budgetEvidenceStore, cfg HostResourceConfig) (*HostResourceGovernor, error) {
	hostID := strings.TrimSpace(cfg.HostID)
	if hostID == "" {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			hostID = strings.TrimSpace(h)
		} else {
			hostID = "localhost"
		}
	}
	diskPath := strings.TrimSpace(cfg.DiskPath)
	if diskPath == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			diskPath = wd
		} else {
			diskPath = os.TempDir()
		}
	}
	baseConc := cfg.BaseConcurrencyLimit
	if baseConc < 1 || baseConc > DefaultWorkQueueConcurrencyLimit {
		baseConc = DefaultWorkQueueConcurrencyLimit
	}
	sampleInterval := cfg.SampleInterval
	if sampleInterval <= 0 {
		sampleInterval = defaultHostSampleInterval
	}
	persistInterval := cfg.PersistInterval
	if persistInterval <= 0 {
		persistInterval = defaultHostPersistInterval
	}
	staleAfter := cfg.StaleAfter
	if staleAfter <= 0 {
		staleAfter = defaultHostStateStaleAfter
	}
	escalateReq := cfg.EscalateSamples
	if escalateReq <= 0 {
		escalateReq = defaultEscalateSamples
	}
	calmReq := cfg.CalmSamples
	if calmReq <= 0 {
		calmReq = defaultCalmSamples
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	goos := cfg.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	cgroupAvail := sandbox.CgroupV2Available()
	if cfg.CgroupAvailable != nil {
		cgroupAvail = *cfg.CgroupAvailable
	}
	posture := cfg.IsolationPosture
	if !posture.Valid() {
		posture = sandbox.DefaultIsolationPosture
	}
	sampler := cfg.Sampler
	if sampler == nil {
		s := newPlatformHostSampler(diskPath)
		sampler = s.Sample
	}

	g := &HostResourceGovernor{
		hostID:            hostID,
		diskPath:          diskPath,
		baseConcurrency:   baseConc,
		sampleInterval:    sampleInterval,
		persistInterval:   persistInterval,
		staleAfter:        staleAfter,
		escalateRequired:  escalateReq,
		calmRequired:      calmReq,
		sampler:           sampler,
		now:               nowFn,
		store:             evStore,
		goos:              goos,
		cgroupAvailable:   cgroupAvail,
		containerRuntime:  cfg.ContainerRuntime,
		isolationPosture:  posture,
		localTier:         HostTierCalm,
		lastPersistedTier: HostTierCalm,
		hosts:             make(map[string]HostResourceSnapshot),
		stopCh:            make(chan struct{}),
		doneCh:            make(chan struct{}),
	}

	if evStore != nil {
		if err := g.hydrate(ctx); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func (g *HostResourceGovernor) hydrate(ctx context.Context) error {
	if g.store == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, hostResourceStoreTimeout)
	defer cancel()
	rows, _, err := g.store.EvidenceList(callCtx, HostResourceEvidenceTaskID)
	if err != nil {
		return fmt.Errorf("hydrate host resource governor from dc-store: %w", err)
	}
	slices.SortFunc(rows, func(a, b store.EvidenceRow) int {
		return cmp.Compare(a.ID, b.ID)
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, row := range rows {
		if row.Type != HostResourceEvidenceType {
			continue
		}
		var rec hostResourceRecord
		if err := json.Unmarshal(row.DataJSON, &rec); err != nil {
			continue
		}
		snap := rec.Snapshot
		if snap.HostID == "" {
			continue
		}
		snap.Tier = string(normalizeHostTier(snap.Tier))
		g.hosts[snap.HostID] = snap
		g.hydratedFromStore = true
		if snap.HostID == g.hostID {
			g.localTier = normalizeHostTier(snap.Tier)
			g.lastPersistedTier = g.localTier
			g.localRevision = snap.Revision
			g.lastSample = snap.Sample
			if snap.UpdatedAtMS > 0 {
				g.lastPersistAt = time.UnixMilli(int64(snap.UpdatedAtMS))
			}
		}
	}
	return nil
}

// Start launches the background sampling loop once. Safe to call multiple times.
func (g *HostResourceGovernor) Start(ctx context.Context) {
	if g == nil {
		return
	}
	g.startOnce.Do(func() {
		go func() {
			defer close(g.doneCh)
			_, _ = g.SampleOnce(ctx)
			ticker := time.NewTicker(g.sampleInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-g.stopCh:
					return
				case <-ticker.C:
					_, _ = g.SampleOnce(ctx)
				}
			}
		}()
	})
}

// Close stops the background sampling loop if it was started.
func (g *HostResourceGovernor) Close() {
	if g == nil {
		return
	}
	g.stopOnce.Do(func() {
		close(g.stopCh)
	})
}

// SampleOnce takes one live host sample, advances the hysteresis filter,
// updates the local snapshot, and writes to dc-store only on tier transitions
// or once every PersistInterval.
func (g *HostResourceGovernor) SampleOnce(ctx context.Context) (HostResourceSnapshot, error) {
	if g == nil {
		return HostResourceSnapshot{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sample, err := g.sampler(ctx)
	if err != nil {
		return HostResourceSnapshot{}, err
	}
	now := g.now()
	if sample.SampledAtMS == 0 {
		sample.SampledAtMS = uint64(max(0, now.UnixMilli()))
	}
	if sample.NumCPU <= 0 {
		sample.NumCPU = runtime.NumCPU()
	}

	g.mu.Lock()
	prevTier := g.localTier
	nextTier := g.evaluateHysteresisLocked(sample)
	g.localTier = nextTier
	g.lastSample = sample
	g.localRevision++
	snap := g.buildSnapshotLocked(g.hostID, g.localRevision, nextTier, sample, now)
	g.hosts[g.hostID] = snap

	tierChanged := nextTier != prevTier || nextTier != g.lastPersistedTier
	intervalElapsed := g.lastPersistAt.IsZero() || now.Sub(g.lastPersistAt) >= g.persistInterval
	shouldPersist := g.store != nil && (tierChanged || intervalElapsed)
	if shouldPersist {
		g.lastPersistAt = now
		g.lastPersistedTier = nextTier
	}
	evStore := g.store
	g.mu.Unlock()

	if shouldPersist && evStore != nil {
		if perr := g.persistSnapshot(ctx, evStore, snap); perr != nil {
			return snap, perr
		}
	}
	return snap, nil
}

// RecordRemoteSnapshot records or updates a connected host's resource snapshot
// (for multi-host fleet coordination and testing) and optionally persists it.
func (g *HostResourceGovernor) RecordRemoteSnapshot(ctx context.Context, snap HostResourceSnapshot, persist bool) error {
	if g == nil || strings.TrimSpace(snap.HostID) == "" {
		return nil
	}
	tier := normalizeHostTier(snap.Tier)
	snap.Tier = string(tier)
	if snap.EffectiveConcurrencyLimit == 0 && tier != HostTierSevere {
		snap.EffectiveConcurrencyLimit = g.effectiveConcurrencyForTier(tier)
	}
	if tier == HostTierSevere {
		snap.EffectiveConcurrencyLimit = 0
		snap.PauseNewLeases = true
	}
	if len(snap.Directives) == 0 {
		snap.Directives = directivesForTier(tier, snap.Sample)
	}
	if snap.Limits.IsZero() {
		snap.Limits = sandbox.ComputeDynamicLimits(snap.Sample.MemoryAvailableMiB, snap.Sample.DiskFreeMiB, snap.Sample.NumCPU, string(tier))
	}
	if snap.UpdatedAtMS == 0 {
		snap.UpdatedAtMS = uint64(max(0, g.now().UnixMilli()))
	}
	if snap.Revision <= 0 {
		snap.Revision = 1
	}

	g.mu.Lock()
	g.hosts[snap.HostID] = snap
	evStore := g.store
	g.mu.Unlock()

	if persist && evStore != nil {
		return g.persistSnapshot(ctx, evStore, snap)
	}
	return nil
}

func (g *HostResourceGovernor) persistSnapshot(ctx context.Context, evStore budgetEvidenceStore, snap HostResourceSnapshot) error {
	if ctx == nil {
		ctx = context.Background()
	}
	rec := hostResourceRecord{
		V:        hostResourceEvidenceVersion,
		Snapshot: snap,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode host resource snapshot: %w", err)
	}
	callCtx, cancel := context.WithTimeout(ctx, hostResourceStoreTimeout)
	defer cancel()
	if _, err := evStore.EvidenceAppend(callCtx, HostResourceEvidenceType, HostResourceEvidenceTaskID, "", "", raw); err != nil {
		return fmt.Errorf("persist host resource snapshot to dc-store: %w", err)
	}
	return nil
}

// evaluateHysteresisLocked advances the tier state machine using separate
// enter/exit thresholds and consecutive sample requirements.
func (g *HostResourceGovernor) evaluateHysteresisLocked(s HostResourceSample) HostResourceTier {
	rawTier := classifyEnterTier(s)
	cur := g.localTier

	// Escalation path: raw tier is strictly more severe than current tier.
	if hostTierRank(rawTier) > hostTierRank(cur) {
		g.calmStreak = 0
		if g.pendingEscalate == rawTier {
			g.escalateStreak++
		} else {
			g.pendingEscalate = rawTier
			g.escalateStreak = 1
		}
		if g.escalateStreak >= g.escalateRequired {
			g.pendingEscalate = ""
			g.escalateStreak = 0
			return rawTier
		}
		return cur
	}

	// Not escalating; clear any pending escalation streak.
	g.pendingEscalate = ""
	g.escalateStreak = 0

	if cur == HostTierCalm {
		g.calmStreak = 0
		return HostTierCalm
	}

	// De-escalation path requires clearing the lower recovery thresholds for
	// calmRequired consecutive samples.
	if cur == HostTierSevere {
		if clearsSevereExit(s) {
			g.calmStreak++
			if g.calmStreak >= g.calmRequired {
				g.calmStreak = 0
				if clearsElevatedExit(s) {
					return HostTierCalm
				}
				return HostTierElevated
			}
		} else {
			g.calmStreak = 0
		}
		return HostTierSevere
	}

	// cur == HostTierElevated
	if clearsElevatedExit(s) {
		g.calmStreak++
		if g.calmStreak >= g.calmRequired {
			g.calmStreak = 0
			return HostTierCalm
		}
	} else {
		g.calmStreak = 0
	}
	return HostTierElevated
}

func classifyEnterTier(s HostResourceSample) HostResourceTier {
	diskFreeSevere := s.DiskTotalMiB > 0 && s.DiskFreeMiB <= 1024
	if s.CPUPercent >= 92 || s.MemoryUsedPercent >= 90 || s.SwapUsedPercent >= 85 || s.DiskUsedPercent >= 95 || diskFreeSevere {
		return HostTierSevere
	}
	diskFreeElevated := s.DiskTotalMiB > 0 && s.DiskFreeMiB <= 4096
	if s.CPUPercent >= 75 || s.MemoryUsedPercent >= 78 || s.SwapUsedPercent >= 50 || s.DiskUsedPercent >= 85 || diskFreeElevated {
		return HostTierElevated
	}
	return HostTierCalm
}

func clearsSevereExit(s HostResourceSample) bool {
	if s.DiskTotalMiB > 0 && s.DiskFreeMiB < 2048 {
		return false
	}
	return s.CPUPercent <= 82 && s.MemoryUsedPercent <= 82 && s.SwapUsedPercent <= 70 && s.DiskUsedPercent <= 90
}

func clearsElevatedExit(s HostResourceSample) bool {
	if s.DiskTotalMiB > 0 && s.DiskFreeMiB < 6144 {
		return false
	}
	return s.CPUPercent <= 65 && s.MemoryUsedPercent <= 70 && s.SwapUsedPercent <= 35 && s.DiskUsedPercent <= 80
}

func (g *HostResourceGovernor) effectiveConcurrencyForTier(tier HostResourceTier) int {
	switch tier {
	case HostTierSevere:
		return 0
	case HostTierElevated:
		return 1
	default:
		return g.baseConcurrency
	}
}

func directivesForTier(tier HostResourceTier, s HostResourceSample) []HostResourceDirective {
	switch tier {
	case HostTierSevere:
		return []HostResourceDirective{
			{
				Code:     "pause_new_leases",
				Severity: "severe",
				Summary:  fmt.Sprintf("Host under severe resource pressure (CPU %.0f%%, mem %.0f%%, disk %.0f%%)", s.CPUPercent, s.MemoryUsedPercent, s.DiskUsedPercent),
				Action:   "New work_queue leases and managed sessions are paused until host headroom recovers.",
			},
			{
				Code:     "checkpoint_and_yield",
				Severity: "severe",
				Summary:  "Checkpoint active work and avoid spawning heavy build or test subprocesses.",
				Action:   "Finish the current step cleanly and release temporary scratch files.",
			},
		}
	case HostTierElevated:
		return []HostResourceDirective{
			{
				Code:     "reduce_concurrency",
				Severity: "elevated",
				Summary:  fmt.Sprintf("Host under elevated resource pressure (CPU %.0f%%, mem %.0f%%, disk %.0f%%)", s.CPUPercent, s.MemoryUsedPercent, s.DiskUsedPercent),
				Action:   "Work queue concurrency is throttled to 1 active lane; avoid parallel fan-out.",
			},
			{
				Code:     "limit_scratch_io",
				Severity: "elevated",
				Summary:  "Dynamic sandbox memory, CPU, PID, and disk scratch caps are tightened.",
				Action:   "Avoid large temporary artifacts and clean up scratch directories promptly.",
			},
		}
	default:
		return nil
	}
}

func (g *HostResourceGovernor) buildSnapshotLocked(hostID string, rev int64, tier HostResourceTier, sample HostResourceSample, now time.Time) HostResourceSnapshot {
	effConc := g.effectiveConcurrencyForTier(tier)
	numCPU := sample.NumCPU
	if numCPU <= 0 {
		numCPU = runtime.NumCPU()
	}
	availMem := sample.MemoryAvailableMiB
	if availMem <= 0 {
		availMem = 4096
	}
	diskFree := sample.DiskFreeMiB
	if diskFree <= 0 {
		diskFree = 10240
	}
	limits := sandbox.ComputeDynamicLimits(availMem, diskFree, numCPU, string(tier))
	return HostResourceSnapshot{
		HostID:                    hostID,
		Revision:                  rev,
		Tier:                      string(tier),
		EffectiveConcurrencyLimit: effConc,
		PauseNewLeases:            tier == HostTierSevere,
		Sample:                    sample,
		Directives:                directivesForTier(tier, sample),
		Limits:                    limits,
		UpdatedAtMS:               uint64(max(0, now.UnixMilli())),
	}
}

// Status returns the aggregated host resource status across this host and any
// connected hosts recorded in dc-store.
func (g *HostResourceGovernor) Status(hostFilter string) HostResourcesStatusResult {
	if g == nil {
		return HostResourcesStatusResult{
			Tier:                       string(HostTierCalm),
			EffectiveConcurrencyLimit:  DefaultWorkQueueConcurrencyLimit,
			ConfiguredConcurrencyLimit: DefaultWorkQueueConcurrencyLimit,
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	fleetTier := g.localTier
	effConc := g.effectiveConcurrencyForTier(g.localTier)

	localSnap, hasLocal := g.hosts[g.hostID]
	if !hasLocal {
		localSnap = g.buildSnapshotLocked(g.hostID, g.localRevision, g.localTier, g.lastSample, now)
	}

	hosts := make([]HostResourceSnapshot, 0, len(g.hosts))
	var directives []HostResourceDirective
	seenDirectives := map[string]bool{}

	for _, snap := range g.hosts {
		if hostFilter != "" && snap.HostID != hostFilter {
			continue
		}
		hosts = append(hosts, snap)
		t := normalizeHostTier(snap.Tier)
		if hostTierRank(t) > hostTierRank(fleetTier) {
			fleetTier = t
		}
		if snap.EffectiveConcurrencyLimit < effConc {
			effConc = snap.EffectiveConcurrencyLimit
		}
		for _, d := range snap.Directives {
			if !seenDirectives[d.Code] {
				seenDirectives[d.Code] = true
				directives = append(directives, d)
			}
		}
	}
	slices.SortFunc(hosts, func(a, b HostResourceSnapshot) int {
		return cmp.Compare(a.HostID, b.HostID)
	})

	if hostFilter != "" && len(hosts) == 1 {
		fleetTier = normalizeHostTier(hosts[0].Tier)
		effConc = hosts[0].EffectiveConcurrencyLimit
		localSnap = hosts[0]
	} else if len(directives) == 0 && fleetTier != HostTierCalm {
		directives = directivesForTier(fleetTier, localSnap.Sample)
	}

	// Recompute effective limits & isolation for the effective fleet tier.
	availMem := localSnap.Sample.MemoryAvailableMiB
	if availMem <= 0 {
		availMem = 4096
	}
	diskFree := localSnap.Sample.DiskFreeMiB
	if diskFree <= 0 {
		diskFree = 10240
	}
	numCPU := localSnap.Sample.NumCPU
	if numCPU <= 0 {
		numCPU = runtime.NumCPU()
	}
	limits := sandbox.ComputeDynamicLimits(availMem, diskFree, numCPU, string(fleetTier))
	pol := sandbox.DefaultIsolationPolicy()
	pol.Posture = g.isolationPosture
	pol.Runtime = g.containerRuntime
	pol.Limits = limits
	effIso := sandbox.ResolveEffectiveIsolation(pol, g.goos, g.cgroupAvailable, g.containerRuntime)

	return HostResourcesStatusResult{
		HostID:                     g.hostID,
		Tier:                       string(fleetTier),
		EffectiveConcurrencyLimit:  effConc,
		ConfiguredConcurrencyLimit: g.baseConcurrency,
		PauseNewLeases:             fleetTier == HostTierSevere || effConc == 0,
		Sample:                     localSnap.Sample,
		Limits:                     limits,
		EffectiveIsolation:         effIso,
		Directives:                 directives,
		Hosts:                      hosts,
		HydratedFromStore:          g.hydratedFromStore,
		UpdatedAtMS:                localSnap.UpdatedAtMS,
	}
}

// Directives returns the current active resource directives and dynamic sandbox caps.
func (g *HostResourceGovernor) Directives(hostFilter string) HostResourcesDirectivesResult {
	st := g.Status(hostFilter)
	return HostResourcesDirectivesResult{
		HostID:                    st.HostID,
		Tier:                      st.Tier,
		EffectiveConcurrencyLimit: st.EffectiveConcurrencyLimit,
		PauseNewLeases:            st.PauseNewLeases,
		Directives:                st.Directives,
		Limits:                    st.Limits,
		EffectiveIsolation:        st.EffectiveIsolation,
		UpdatedAtMS:               st.UpdatedAtMS,
	}
}

// CheckAdmission enforces host pressure admission control for ManagedRunner
// sessions. In calm tier it allows admission (deferring to MaxManagedSessions);
// in elevated tier it bounds active sessions to EffectiveConcurrencyLimit (1);
// in severe tier it halts all new leases.
func (g *HostResourceGovernor) CheckAdmission(activeSessions int) *Error {
	if g == nil {
		return nil
	}
	st := g.Status("")
	tier := normalizeHostTier(st.Tier)
	switch tier {
	case HostTierSevere:
		return hostResourcePressure("host resource pressure is severe: new leases and managed sessions are paused until host headroom recovers")
	case HostTierElevated:
		if activeSessions >= st.EffectiveConcurrencyLimit {
			return hostResourcePressure("host resource pressure is elevated: active concurrency is throttled to %d (currently %d active)", st.EffectiveConcurrencyLimit, activeSessions)
		}
	}
	return nil
}

// CheckQueueAdmission enforces dynamic work_queue admission across all tiers:
// calm (up to configured limit, default 4), elevated (1), severe (0 / paused).
func (g *HostResourceGovernor) CheckQueueAdmission(activeQueueLeases int) *Error {
	if g == nil {
		return nil
	}
	st := g.Status("")
	if st.PauseNewLeases || st.EffectiveConcurrencyLimit <= 0 {
		return hostResourcePressure("work_queue admission paused under %s host resource pressure", st.Tier)
	}
	if activeQueueLeases >= st.EffectiveConcurrencyLimit {
		return hostResourcePressure("work_queue concurrency limit reached (%d/%d) under %s host resource pressure", activeQueueLeases, st.EffectiveConcurrencyLimit, st.Tier)
	}
	return nil
}

func hostResourcePressure(format string, args ...any) *Error {
	return &Error{
		Code:      ErrHostResourcePressure,
		Message:   fmt.Sprintf(format, args...),
		Retryable: true,
	}
}
