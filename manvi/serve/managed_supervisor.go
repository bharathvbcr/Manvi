package serve

import (
	"context"
	"errors"
	"fmt"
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
	Stalled            bool         `json:"stalled,omitempty"`
	NoProgressSteps    int          `json:"no_progress_steps,omitempty"`
	Repeated           bool         `json:"repeated,omitempty"`
	TruncatedBySteps   bool         `json:"truncated_by_steps,omitempty"`
	CostUSD            float64      `json:"cost_usd,omitempty"`
	BudgetExceeded     bool         `json:"budget_exceeded,omitempty"`
	ResourceTier       ResourceTier `json:"resource_tier,omitempty"`
	ResourceDirectives []string     `json:"resource_directives,omitempty"`
	ResourceHint       string       `json:"resource_hint,omitempty"`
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

	mu         sync.Mutex
	progress   *agent.ProgressTracker
	repeats    *agent.RepeatTracker
	toolNames  map[string]string
	seenStarts map[string]bool
	steps      int
	lastCost   float64
	telemetry  SupervisorTelemetry
}

func newSupervisedSession(inner ManagedSession, cfg SupervisorConfig) *supervisedSession {
	if cfg.StallLimit <= 0 {
		cfg.StallLimit = agent.NoProgressLimit
	}
	return &supervisedSession{
		inner:      inner,
		cfg:        cfg,
		progress:   agent.NewProgressTracker(defaultMutatingTools),
		repeats:    agent.NewRepeatTracker(),
		toolNames:  make(map[string]string),
		seenStarts: make(map[string]bool),
	}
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

// applyResourceDirectives prepends active host throttle guidance to the prompt
// or follow-up message delivered to the underlying provider session. Because
// this runs inside supervisedSession rather than claimContinuation, stored
// continuation SHA-256 idempotency digests remain untouched.
func (s *supervisedSession) applyResourceDirectives(text string) string {
	if s == nil || s.cfg.Steward == nil {
		return text
	}
	dirs := s.cfg.Steward.Directives()
	for _, d := range dirs.Directives {
		if d.Code != DirectiveThrottleConcurrency {
			continue
		}
		maxParallel := d.RecommendedMaxParallel
		if maxParallel <= 0 {
			maxParallel = 1
		}
		header := fmt.Sprintf(
			"[host-resource-directive: code=%s tier=%s recommended_max_parallel=%d] %s\n\n",
			d.Code, dirs.Tier, maxParallel, d.Message,
		)
		return header + text
	}
	return text
}

func (s *supervisedSession) resetTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progress.Reset()
	s.repeats.Reset()
	clear(s.toolNames)
	clear(s.seenStarts)
	s.steps = 0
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
	}
	return snap
}

// Next reads the next event from the wrapped ManagedSession and inspects it
// with progressTracker, repeatTracker, step ceilings, and budget accounting.
// When any threshold trips, it cancels the session context and returns a typed
// supervisor error.
func (s *supervisedSession) Next(ctx context.Context) (codingagent.Event, error) {
	e, err := s.inner.Next(ctx)
	if err != nil {
		return codingagent.Event{}, err
	}
	if tripErr := s.inspect(e); tripErr != nil {
		if s.cfg.Cancel != nil {
			s.cfg.Cancel()
		}
		return e, tripErr
	}
	return e, nil
}

func (s *supervisedSession) inspect(e codingagent.Event) error {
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
		st, tripped, _ := pool.RecordSpend(groupID, runID, deltaSpend)
		if tripped && tripErr == nil {
			s.mu.Lock()
			s.telemetry.BudgetExceeded = true
			s.mu.Unlock()
			tripErr = fmt.Errorf("%w (budget group %q spent $%.4f / $%.4f)", ErrSupervisorBudget, groupID, st.SpentUSD, st.MaxBudgetUSD)
		}
	}

	return tripErr
}
