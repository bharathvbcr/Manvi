package serve

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

var (
	// ErrSupervisorStalled indicates the progress-aware supervisor halted a
	// managed or Mavi session after consecutive no-progress tool steps.
	ErrSupervisorStalled = errors.New("managed session stalled: consecutive steps produced no observable progress")
	// ErrSupervisorRepeated indicates the repeat tracker halted a session after
	// identical tool calls reached agent.RepeatLimit.
	ErrSupervisorRepeated = errors.New("managed session halted: identical tool call repeated past limit")
	// ErrSupervisorBudget indicates the session or its shared budget group
	// exceeded its configured USD ceiling.
	ErrSupervisorBudget = errors.New("managed session halted: dollar budget exceeded")
	// ErrSupervisorSteps indicates the session exceeded its configured max_turns
	// step ceiling.
	ErrSupervisorSteps = errors.New("managed session halted: turn/step ceiling reached")
)

// SupervisorConfig configures the stream-inspection middleware for one session.
type SupervisorConfig struct {
	RunID        string
	MaxTurns     int
	MaxBudgetUSD float64
	StallLimit   int
	BudgetGroup  string
	Pool         *BudgetPool
	Steward      *HostResourceSteward
	Cancel       context.CancelFunc
}

// SupervisorTelemetry is the structured progress, repeat, step, cost, and host
// resource state reported to GitPulse in ManagedContinueResult and Mavi poll
// responses.
type SupervisorTelemetry struct {
	Stalled                  bool         `json:"stalled,omitempty"`
	NoProgressSteps          int          `json:"no_progress_steps,omitempty"`
	Repeated                 bool         `json:"repeated,omitempty"`
	TruncatedBySteps         bool         `json:"truncated_by_steps,omitempty"`
	CostUSD                  float64      `json:"cost_usd,omitempty"`
	BudgetExceeded           bool         `json:"budget_exceeded,omitempty"`
	ResourceTier             ResourceTier `json:"resource_tier,omitempty"`
	ResourceDirectives       []string     `json:"resource_directives,omitempty"`
	ResourceHint             string       `json:"resource_hint,omitempty"`
	ResourceReasons          []string     `json:"resource_reasons,omitempty"`
	ResourceRecommendedFlags []string     `json:"resource_recommended_flags,omitempty"`
	ForgeOffloadStatus       string       `json:"forge_offload_status,omitempty"`
}

// defaultMutatingTools names provider CLI tools that can mutate repository or
// host state, mirroring agent/progress.go's rule (b) for codingagent streams.
var defaultMutatingTools = map[string]bool{
	"Edit":         true,
	"Write":        true,
	"NotebookEdit": true,
	"Bash":         true,
	"bash":         true,
	"edit":         true,
	"write":        true,
	"exec":         true,
	"apply_patch":  true,
	"MultiEdit":    true,
}

// supervisedSession wraps ManagedSession so every event read from Next passes
// through Manvi's single progressTracker and repeatTracker implementation and
// cumulative cost / budget-pool enforcement.
type supervisedSession struct {
	inner ManagedSession
	cfg   SupervisorConfig

	mu                    sync.Mutex
	progress              *agent.ProgressTracker
	repeats               *agent.RepeatTracker
	toolNames             map[string]string
	seenStarts            map[string]bool
	steps                 int
	lastCost              float64
	telemetry             SupervisorTelemetry
	lastNotifiedTier      ResourceTier
	lastNotifiedReasonKey []string
	pendingEvent          *codingagent.Event
}

func (s *supervisedSession) Unwrap() ManagedSession { return s.inner }

func newSupervisedSession(inner ManagedSession, cfg SupervisorConfig) *supervisedSession {
	if cfg.StallLimit <= 0 {
		cfg.StallLimit = agent.NoProgressLimit
	}
	s := &supervisedSession{
		inner:            inner,
		cfg:              cfg,
		progress:         agent.NewProgressTracker(defaultMutatingTools),
		repeats:          agent.NewRepeatTracker(),
		toolNames:        make(map[string]string),
		seenStarts:       make(map[string]bool),
		lastNotifiedTier: ResourceTierClear,
	}
	if cfg.Steward != nil {
		dirs := cfg.Steward.Directives()
		s.applyStewardSnapshotLocked(dirs)
		s.recordNotifiedLocked(dirs)
	}
	return s
}

func (s *supervisedSession) PID() int                             { return s.inner.PID() }
func (s *supervisedSession) Initialize(ctx context.Context) error { return s.inner.Initialize(ctx) }
func (s *supervisedSession) Effective() codingagent.Effective     { return s.inner.Effective() }
func (s *supervisedSession) Done() <-chan struct{}                { return s.inner.Done() }
func (s *supervisedSession) ValidateResponse(req codingagent.Request, resp codingagent.Response) error {
	return s.inner.ValidateResponse(req, resp)
}
func (s *supervisedSession) Respond(ctx context.Context, req codingagent.Request, resp codingagent.Response) error {
	return s.inner.Respond(ctx, req, resp)
}
func (s *supervisedSession) Close() (codingagent.Exit, error) { return s.inner.Close() }

func (s *supervisedSession) StartTurn(ctx context.Context, prompt string) error {
	s.resetTurn()
	return s.inner.StartTurn(ctx, s.applyResourceDirectives(prompt))
}

func (s *supervisedSession) ContinueTurn(ctx context.Context, message string) error {
	s.resetTurn()
	return s.inner.ContinueTurn(ctx, s.applyResourceDirectives(message))
}

type maviModelSetter interface {
	SetModel(ctx context.Context, model string) (string, error)
}

func (s *supervisedSession) SetModel(ctx context.Context, model string) (string, error) {
	setter, ok := s.inner.(maviModelSetter)
	if !ok {
		return "", errors.New("this provider session does not support live model switching")
	}
	return setter.SetModel(ctx, model)
}

// applyResourceDirectives prepends active host throttle guidance to the prompt
// or follow-up message delivered to the underlying provider session. Because
// this runs inside supervisedSession rather than claimContinuation, stored
// continuation SHA-256 idempotency digests remain untouched.
func (s *supervisedSession) applyResourceDirectives(text string) string {
	if s == nil || s.cfg.Steward == nil {
		return text
	}
	dirs := s.cfg.Steward.Directives()
	s.mu.Lock()
	s.applyStewardSnapshotLocked(dirs)
	s.recordNotifiedLocked(dirs)
	s.mu.Unlock()
	for _, d := range dirs.Directives {
		if d.Code != DirectiveThrottleConcurrency {
			continue
		}
		maxParallel := d.RecommendedMaxParallel
		if maxParallel <= 0 {
			maxParallel = 1
		}
		reasons := d.Reasons
		if len(reasons) == 0 {
			reasons = dirs.Reasons
		}
		flags := d.RecommendedFlags
		if len(flags) == 0 {
			flags = dirs.RecommendedFlags
		}
		forgeStatus := d.ForgeOffloadStatus
		if forgeStatus == "" {
			forgeStatus = dirs.ForgeOffloadStatus
		}
		header := formatResourceBanner("host-resource-directive", d.Code, dirs.Tier, maxParallel, reasons, flags, forgeStatus, d.Message)
		return header + "\n\n" + text
	}
	return text
}

func formatResourceBanner(tag, code string, tier ResourceTier, maxParallel int, reasons, flags []string, forgeStatus, message string) string {
	var fields []string
	if code != "" {
		fields = append(fields, "code="+code)
	}
	if tier != "" {
		fields = append(fields, "tier="+string(tier))
	}
	if maxParallel > 0 {
		fields = append(fields, fmt.Sprintf("recommended_max_parallel=%d", maxParallel))
	}
	if len(reasons) > 0 {
		fields = append(fields, "reasons="+strings.Join(reasons, "; "))
	}
	if len(flags) > 0 {
		fields = append(fields, "flags="+strings.Join(flags, ","))
	}
	if forgeStatus != "" {
		fields = append(fields, "forge_offload="+forgeStatus)
	}
	if message != "" {
		return fmt.Sprintf("[%s: %s] %s", tag, strings.Join(fields, " "), message)
	}
	return fmt.Sprintf("[%s: %s]", tag, strings.Join(fields, " "))
}

func (s *supervisedSession) resetTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress.Reset()
	s.repeats.Reset()
	clear(s.toolNames)
	clear(s.seenStarts)
	s.steps = 0
	s.pendingEvent = nil
}

func (s *supervisedSession) applyStewardSnapshotLocked(dirs HostResourceDirectivesResult) {
	s.telemetry.ResourceTier = dirs.Tier
	s.telemetry.ResourceDirectives = slices.Clone(dirs.Codes)
	s.telemetry.ResourceHint = dirs.Hint
	s.telemetry.ResourceReasons = slices.Clone(dirs.Reasons)
	s.telemetry.ResourceRecommendedFlags = slices.Clone(dirs.RecommendedFlags)
	s.telemetry.ForgeOffloadStatus = dirs.ForgeOffloadStatus
}

func (s *supervisedSession) recordNotifiedLocked(dirs HostResourceDirectivesResult) {
	if dirs.Tier == ResourceTierClear || dirs.Tier == "" {
		s.lastNotifiedTier = ResourceTierClear
		s.lastNotifiedReasonKey = nil
		return
	}
	s.lastNotifiedTier = dirs.Tier
	s.lastNotifiedReasonKey = canonicalReasonKeys(dirs.Reasons)
}

// canonicalReasonKeys reduces steward reasons into stable, sorted cause keys
// so minor numeric fluctuations or missing-sensor sample counters do not spam
// duplicate mid-turn advisories while distinct new causes still surface.
func canonicalReasonKeys(reasons []string) []string {
	if len(reasons) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(reasons))
	out := make([]string, 0, len(reasons))
	for _, raw := range reasons {
		r := sanitizeDirectiveLine(raw)
		if r == "" {
			continue
		}
		key := r
		switch {
		case strings.HasPrefix(r, "sensor_unavailable: "):
			// Strip trailing sample counter such as " (1/3)".
			if idx := strings.LastIndex(r, " ("); idx > 0 && strings.HasSuffix(r, ")") {
				key = strings.TrimSpace(r[:idx])
			}
		default:
			// Normalize "<sensor>=<value> (<tier>)" to "<sensor> (<tier>)".
			if name, rest, ok := strings.Cut(r, "="); ok {
				if paren := strings.Index(rest, " ("); paren >= 0 {
					key = strings.TrimSpace(name) + rest[paren:]
				} else {
					key = strings.TrimSpace(name)
				}
			}
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}

func hasNewReasonKey(current, previous []string) bool {
	for _, k := range current {
		if !slices.Contains(previous, k) {
			return true
		}
	}
	return false
}

// checkMidTurnAdvisory inspects the steward for a mid-turn tier escalation (or
// newly added cause while elevated/severe), refreshes SupervisorTelemetry, and
// returns a non-terminal advisory event when one should be emitted.
func (s *supervisedSession) checkMidTurnAdvisory() (codingagent.Event, bool) {
	if s == nil || s.cfg.Steward == nil {
		return codingagent.Event{}, false
	}
	dirs := s.cfg.Steward.Directives()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyStewardSnapshotLocked(dirs)

	if dirs.Tier != ResourceTierElevated && dirs.Tier != ResourceTierSevere {
		s.lastNotifiedTier = ResourceTierClear
		s.lastNotifiedReasonKey = nil
		return codingagent.Event{}, false
	}

	keys := canonicalReasonKeys(dirs.Reasons)
	prevRank := s.lastNotifiedTier.Rank()
	curRank := dirs.Tier.Rank()
	escalated := curRank > prevRank
	newCauseAdded := curRank == prevRank && hasNewReasonKey(keys, s.lastNotifiedReasonKey)

	// Always track the latest tier and cause set so de-escalation or partial
	// recovery resets the baseline and a later re-escalation or returning cause
	// emits again.
	s.lastNotifiedTier = dirs.Tier
	s.lastNotifiedReasonKey = keys

	if !escalated && !newCauseAdded {
		return codingagent.Event{}, false
	}

	maxParallel := 1
	code := DirectiveThrottleConcurrency
	msg := dirs.Hint
	for _, d := range dirs.Directives {
		if d.Code == DirectiveThrottleConcurrency {
			if d.RecommendedMaxParallel > 0 {
				maxParallel = d.RecommendedMaxParallel
			}
			if d.Message != "" {
				msg = d.Message
			}
			break
		}
	}
	banner := formatResourceBanner("host-resource-advisory", code, dirs.Tier, maxParallel, dirs.Reasons, dirs.RecommendedFlags, dirs.ForgeOffloadStatus, msg)
	return codingagent.Event{
		Text: banner + "\n",
		ResourceAdvisory: &codingagent.ResourceAdvisory{
			Tier:                   string(dirs.Tier),
			Codes:                  slices.Clone(dirs.Codes),
			Reasons:                slices.Clone(dirs.Reasons),
			RecommendedMaxParallel: maxParallel,
			RecommendedFlags:       slices.Clone(dirs.RecommendedFlags),
			ForgeOffloadStatus:     dirs.ForgeOffloadStatus,
			Message:                msg,
		},
	}, true
}

// Snapshot returns a thread-safe copy of the session's current telemetry,
// including the embedded host resource steward's current tier and active
// directive codes when configured.
func (s *supervisedSession) Snapshot() SupervisorTelemetry {
	if s == nil {
		return SupervisorTelemetry{}
	}
	s.mu.Lock()
	snap := s.telemetry
	steward := s.cfg.Steward
	s.mu.Unlock()
	if steward != nil {
		dirs := steward.Directives()
		snap.ResourceTier = dirs.Tier
		snap.ResourceDirectives = dirs.Codes
		snap.ResourceHint = dirs.Hint
		snap.ResourceReasons = dirs.Reasons
		snap.ResourceRecommendedFlags = dirs.RecommendedFlags
		snap.ForgeOffloadStatus = dirs.ForgeOffloadStatus
	}
	return snap
}

// Next reads the next event from the wrapped ManagedSession and inspects it
// with progressTracker, repeatTracker, step ceilings, and budget accounting.
// When host pressure escalates mid-turn, it emits a non-terminal advisory event
// and refreshes SupervisorTelemetry without cancelling the turn.
// When any supervisor threshold trips, it cancels the session context and
// returns a typed supervisor error.
func (s *supervisedSession) Next(ctx context.Context) (codingagent.Event, error) {
	if adv, ok := s.checkMidTurnAdvisory(); ok {
		return adv, nil
	}

	s.mu.Lock()
	buffered := s.pendingEvent
	s.pendingEvent = nil
	s.mu.Unlock()

	var (
		e   codingagent.Event
		err error
	)
	if buffered != nil {
		e = *buffered
	} else {
		e, err = s.inner.Next(ctx)
		if err != nil {
			return codingagent.Event{}, err
		}
		// If pressure escalated while inner.Next was blocked, buffer the
		// provider event and deliver the non-terminal advisory first.
		if adv, ok := s.checkMidTurnAdvisory(); ok {
			evCopy := e
			s.mu.Lock()
			s.pendingEvent = &evCopy
			s.mu.Unlock()
			return adv, nil
		}
	}
	if tripErr := s.inspect(ctx, e); tripErr != nil {
		if s.cfg.Cancel != nil {
			s.cfg.Cancel()
		}
		return e, tripErr
	}
	return e, nil
}

func (s *supervisedSession) inspect(ctx context.Context, e codingagent.Event) error {
	s.mu.Lock()
	var (
		tripErr    error
		deltaSpend float64
	)

	// 1. Inspect tool starts (repeat detection) and completions (progress tracking).
	var completedTools []codingagent.Tool
	for _, t := range e.Tools {
		if t.ID != "" && t.Name != "" {
			s.toolNames[t.ID] = t.Name
		}
		name := t.Name
		if name == "" && t.ID != "" {
			name = s.toolNames[t.ID]
		}
		status := strings.ToLower(strings.TrimSpace(t.Status))
		if (status == "started" || status == "running" || status == "in_progress" || (status == "" && t.Input != "")) && t.ID != "" && !s.seenStarts[t.ID] {
			s.seenStarts[t.ID] = true
			if name != "" {
				if count := s.repeats.Seen(name, []byte(t.Input)); count >= agent.RepeatLimit {
					s.telemetry.Repeated = true
					s.telemetry.Stalled = true
					tripErr = fmt.Errorf("%w (%s called %d times with identical input)", ErrSupervisorRepeated, name, count)
				}
			}
		}
		if status == "completed" || status == "error" || status == "failed" {
			completedTools = append(completedTools, t)
		}
	}

	if tripErr == nil && len(completedTools) > 0 {
		s.steps++
		progressed := false
		for _, t := range completedTools {
			name := t.Name
			if name == "" && t.ID != "" {
				name = s.toolNames[t.ID]
			}
			if name == "" {
				name = "tool"
			}
			res := tools.Result{
				Text:    t.Output,
				IsError: strings.EqualFold(t.Status, "error") || strings.EqualFold(t.Status, "failed"),
			}
			if s.progress.Observe(name, res) {
				progressed = true
			}
		}
		_, noProgress := s.progress.EndStep(len(completedTools), len(completedTools), 0, progressed)
		if noProgress {
			s.telemetry.NoProgressSteps++
		}
		if s.progress.StalledAt(s.cfg.StallLimit) {
			s.telemetry.Stalled = true
			tripErr = fmt.Errorf("%w (%d consecutive no-progress steps, limit %d)", ErrSupervisorStalled, s.progress.Streak(), s.cfg.StallLimit)
		} else if s.cfg.MaxTurns > 0 && s.steps > s.cfg.MaxTurns {
			s.telemetry.TruncatedBySteps = true
			tripErr = fmt.Errorf("%w (%d steps > max_turns %d)", ErrSupervisorSteps, s.steps, s.cfg.MaxTurns)
		}
	}

	// 2. Inspect provider-reported truncation and cumulative turn cost.
	if e.TruncatedBySteps {
		s.telemetry.TruncatedBySteps = true
	}
	if e.CostUSD > 0 {
		// Providers like Claude report cumulative session total_cost_usd on
		// each result frame; handle both cumulative and per-turn deltas safely.
		if e.CostUSD >= s.lastCost {
			deltaSpend = e.CostUSD - s.lastCost
			s.lastCost = e.CostUSD
			s.telemetry.CostUSD = e.CostUSD
		} else {
			deltaSpend = e.CostUSD
			s.telemetry.CostUSD += e.CostUSD
			s.lastCost = s.telemetry.CostUSD
		}
		if tripErr == nil && s.cfg.MaxBudgetUSD > 0 && s.telemetry.CostUSD >= s.cfg.MaxBudgetUSD {
			s.telemetry.BudgetExceeded = true
			tripErr = fmt.Errorf("%w ($%.4f >= $%.4f)", ErrSupervisorBudget, s.telemetry.CostUSD, s.cfg.MaxBudgetUSD)
		}
	}
	pool := s.cfg.Pool
	groupID := s.cfg.BudgetGroup
	runID := s.cfg.RunID
	s.mu.Unlock()

	// 3. Report spend delta to the shared budget pool outside s.mu.
	if pool != nil && groupID != "" && deltaSpend > 0 {
		st, tripped, _ := pool.RecordSpend(ctx, groupID, runID, deltaSpend)
		if tripped && tripErr == nil {
			s.mu.Lock()
			s.telemetry.BudgetExceeded = true
			s.mu.Unlock()
			tripErr = fmt.Errorf("%w (budget group %q spent $%.4f / $%.4f)", ErrSupervisorBudget, groupID, st.SpentUSD, st.MaxBudgetUSD)
		}
	}

	return tripErr
}
