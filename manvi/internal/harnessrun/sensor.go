package harnessrun

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// The shared end-of-turn verification reporter and optional TurnStopping
// policy seam used by both `manvi` and `manvibench`.
//
// Every mutating turn runs VerifyPaths against its pre-turn baseline and
// records a structured session.VerifyReport event. By default (when no policy
// is attached), the sensor is report-only: it emits findings in VerifyReport
// without bouncing the turn or auto-spawning a critic sub-agent. An operator
// may opt into bounded bouncing or a declarative post-turn review skill via
// harness.spec (post_turn) or manvibench ablation flags.

// TurnStoppingPolicy decides what, if anything, to inject into the turn after
// end-of-turn verification has run and been recorded in session.VerifyReport.
// A nil policy on Sensor uses the default report-only behavior.
type TurnStoppingPolicy interface {
	OnTurnStopping(ctx context.Context, e *agent.TurnStopping, report devcouncil.PathReport) string
}

// PathVerifier is the end-of-turn check surface required by Sensor.
//
// In production this is satisfied by *devcouncil.Registry (from either a full
// pipeline or devcouncil.NewPathVerifier).
type PathVerifier interface {
	// VerifyPaths runs the end-of-turn check over the paths a turn changed.
	VerifyPaths(ctx context.Context, paths []string, command string, baseline devcouncil.Baseline) devcouncil.PathReport
	CaptureBaseline(ctx context.Context) devcouncil.Baseline
	// ExistingPaths splits a path list by what is still on disk, so a deleted
	// file is a stated exclusion rather than a silent one.
	ExistingPaths(paths []string) (present, missing []string)
}

// Sensor is the harness's shared end-of-turn verification reporter.
type Sensor struct {
	Native PathVerifier
	Log    *session.Log
	Flags  *flags.Registry
	// Policy is an optional pluggable TurnStopping policy. Nil uses the default
	// report-only behavior: findings are logged in session.VerifyReport without
	// bouncing or spawning any critic sub-agent.
	Policy TurnStoppingPolicy
	// Command is the operator's own verification command. See
	// OperatorVerifyCommand for why it may only come from operator scope.
	Command string

	baselineMu       sync.Mutex
	capture          *baselineCapture
	captureTurn      int
	emptyBounced     bool
	truncatedBounced bool
	turn             int
}

// VerifyCommandEnv is the only place an operator verification command is read
// from.
//
// Deliberately not a flag: settings load from .devcouncil/config.yaml inside
// the repository, which an agent under a relaxed posture could write.
const VerifyCommandEnv = "MANVI_VERIFY_COMMAND"

// OperatorVerifyCommand returns the operator's verification command, or empty.
func OperatorVerifyCommand() string {
	return strings.TrimSpace(os.Getenv(VerifyCommandEnv))
}

// AttachSensor registers the end-of-turn sensor on a loop's own bus.
func AttachSensor(b *bus.Bus, s *Sensor) error {
	if b == nil || s == nil {
		return nil
	}
	if _, err := bus.OnSerial(b, s.Begin); err != nil {
		return err
	}
	if _, err := bus.OnSerial(b, s.Dispatching); err != nil {
		return err
	}
	if _, err := bus.OnSerial(b, s.Ended); err != nil {
		return err
	}
	_, err := agent.OnCheck(b, s.Check)
	return err
}

// Check is the terminal checkpoint listener.
//
// It never returns an error for a finding. An error here means the listener
// itself broke, and the loop's answer to that is to close the turn as degraded.
func (s *Sensor) Check(ctx context.Context, e *agent.TurnStopping) error {
	_, _ = s.Await(ctx, e.Turn)

	if e.Turn != s.turn {
		s.turn = e.Turn
		s.emptyBounced = false
		s.truncatedBounced = false
	}

	if !e.Final {
		switch {
		case e.Truncated && e.Empty && !s.emptyBounced && !s.truncatedBounced:
			s.emptyBounced = true
			s.truncatedBounced = true
			e.Verdict = agent.SensorFailed
			e.Unexamined = true
			e.Inject = agent.EmptyBouncePrompt(true)
			return s.record(e, session.VerifyReportData{
				Verdict:  string(agent.SensorFailed),
				Source:   "empty output cap",
				Findings: []string{"reasoning hit the output cap before any visible answer appeared"},
				Bounce:   e.Bounce,
			})
		case e.Truncated && !e.Empty && !s.truncatedBounced:
			s.truncatedBounced = true
			e.Verdict = agent.SensorFailed
			e.Unexamined = true
			e.Inject = "Your previous answer stopped at the output limit, so it is cut off rather " +
				"than complete. Finish it — briefly. Do not restate what you already said."
			return s.record(e, session.VerifyReportData{
				Verdict: string(agent.SensorFailed), Source: "output cap",
				Findings: []string{"the answer was truncated by the output cap"},
				Bounce:   e.Bounce,
			})
		case e.Empty && !e.Truncated && !s.emptyBounced:
			s.emptyBounced = true
			e.Verdict = agent.SensorFailed
			e.Unexamined = true
			e.Inject = agent.EmptyBouncePrompt(false)
			return s.record(e, session.VerifyReportData{
				Verdict:  string(agent.SensorFailed),
				Source:   "empty response",
				Findings: []string{"the response produced no visible answer or tool call"},
				Bounce:   e.Bounce,
			})
		}
	}

	if !e.Mutated {
		e.Verdict = agent.SensorSkipped
		return s.record(e, session.VerifyReportData{
			Verdict: string(agent.SensorSkipped), Source: "no change",
			Bounce: e.Bounce,
		})
	}

	report := s.run(ctx, e)
	verdict := VerdictOf(report)
	e.Verdict = verdict

	data := session.VerifyReportData{
		Verdict: string(verdict), Source: report.Source,
		Paths: report.Examined, Findings: report.Findings,
		GateFindings: report.GateFindings,
		Degraded:     report.Degraded, Bounce: e.Bounce,
	}
	if sel := report.Selection; sel != nil {
		data.TestSelection = sel.Summary()
		data.SelectedTests = sel.Tests
		data.SelectedTotal = sel.Total
	}
	if e.WroteTruncated {
		data.Degraded = append(data.Degraded,
			"this turn changed more paths than it tracked, so the examined set is incomplete")
	}
	if err := s.record(e, data); err != nil {
		return err
	}

	if verdict == agent.SensorPassed {
		return nil
	}
	if verdict == agent.SensorDegraded {
		return nil
	}
	if e.Final || s.Policy == nil {
		return nil
	}

	e.Inject = s.Policy.OnTurnStopping(ctx, e, report)
	return nil
}

type baselineCapture struct {
	done     chan struct{}
	cancel   context.CancelFunc
	baseline devcouncil.Baseline
}

// Begin starts recording the tree before the turn changes anything.
func (s *Sensor) Begin(ctx context.Context, e *agent.TurnStarting) error {
	native := s.Native
	if native == nil {
		return nil
	}
	captureCtx, cancel := context.WithCancel(ctx)
	c := &baselineCapture{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer cancel()
		defer close(c.done)
		defer func() {
			if r := recover(); r != nil {
				c.baseline = devcouncil.Baseline{Note: fmt.Sprintf(
					"the pre-turn baseline could not be recorded (%v), so this turn's changes are "+
						"attributed against the last commit and may include work that was already "+
						"in the tree", r)}
			}
		}()
		c.baseline = native.CaptureBaseline(captureCtx)
	}()

	s.baselineMu.Lock()
	previous := s.capture
	s.capture, s.captureTurn = c, e.Turn
	s.baselineMu.Unlock()
	if previous != nil {
		previous.cancel()
	}
	return nil
}

// Dispatching holds a turn's tool calls until its baseline is recorded.
func (s *Sensor) Dispatching(ctx context.Context, e *agent.ToolsDispatching) error {
	if _, err := s.Await(ctx, e.Turn); err != nil {
		return fmt.Errorf("the pre-turn baseline was not recorded before this turn's tools were due to run: %w", err)
	}
	return nil
}

// Await returns the baseline of turn once its recording has finished, or ctx's
// error if ctx ends first.
func (s *Sensor) Await(ctx context.Context, turn int) (devcouncil.Baseline, error) {
	s.baselineMu.Lock()
	c := s.capture
	if s.captureTurn != turn {
		c = nil
	}
	s.baselineMu.Unlock()
	if c == nil {
		return devcouncil.Baseline{}, nil
	}
	select {
	case <-c.done:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return devcouncil.Baseline{}, err
	}
	return c.baseline, nil
}

// Ended stops the turn's baseline recording and waits for it to finish.
func (s *Sensor) Ended(_ context.Context, e *agent.TurnEnded) error {
	s.baselineMu.Lock()
	c := s.capture
	if s.captureTurn != e.Turn {
		c = nil
	}
	s.baselineMu.Unlock()
	if c == nil {
		return nil
	}
	c.cancel()
	select {
	case <-c.done:
		return nil
	case <-time.After(captureStopWait):
		return fmt.Errorf("the pre-turn baseline capture did not stop within %s of the turn ending", captureStopWait)
	}
}

const captureStopWait = 10 * time.Second

// CaptureTurn returns the turn number of the most recent baseline capture.
func (s *Sensor) CaptureTurn() int {
	s.baselineMu.Lock()
	defer s.baselineMu.Unlock()
	return s.captureTurn
}

// CaptureDone returns the completion channel of the current baseline capture,
// or nil if no capture has been started.
func (s *Sensor) CaptureDone() <-chan struct{} {
	s.baselineMu.Lock()
	c := s.capture
	s.baselineMu.Unlock()
	if c == nil {
		return nil
	}
	return c.done
}

// BaselineFor returns the baseline recorded when turn began, waiting for the
// recording if it is still running.
func (s *Sensor) BaselineFor(ctx context.Context, turn int) devcouncil.Baseline {
	b, err := s.Await(ctx, turn)
	if err != nil {
		return devcouncil.Baseline{Note: fmt.Sprintf(
			"the pre-turn baseline was still being recorded when the check stopped waiting for it (%v), "+
				"so this turn's changes are attributed against the last commit and may include work "+
				"that was already in the tree", err)}
	}
	if !b.Captured() && b.Note == "" {
		b.Note = "no pre-turn baseline was recorded, so this turn's changes are attributed " +
			"against the last commit and may include work that was already in the tree"
	}
	return b
}

func (s *Sensor) run(ctx context.Context, e *agent.TurnStopping) devcouncil.PathReport {
	if s.Native == nil {
		return devcouncil.PathReport{
			Verdict: devcouncil.VerdictDegraded, Source: "unconfigured",
			Degraded: []string{"no verifier is attached to this harness, so nothing was checked"},
		}
	}

	report := devcouncil.VerifyPresent(ctx, s.Native, e.Wrote, s.Command, s.BaselineFor(ctx, e.Turn))

	if e.UnenumeratedEffects {
		report.Selection.Caveat("This turn also changed files through a command that could not be listed, " +
			"so the selection covers only the listed paths")
	}
	if e.WroteTruncated {
		report.Selection.Caveat("This turn changed more paths than it tracked, so the selection covers only the tracked ones")
	}
	if e.UnenumeratedEffects && s.Command == "" {
		report.Verdict = devcouncil.VerdictDegraded
		report.Degraded = append(report.Degraded,
			"this turn changed something through a command, so the changed files could not be "+
				"listed and this check does not cover them; set "+VerifyCommandEnv+
				" to have the project's own check run here")
	}
	return report
}

// specPostTurnPolicy implements TurnStoppingPolicy from an operator-selected
// harness.PostTurnPolicy.
type specPostTurnPolicy struct {
	maxBounces  int
	reviewSkill string
	flags       *flags.Registry
}

// PostTurnPolicyFromSpec builds a TurnStoppingPolicy from a validated spec
// policy, or returns nil (the default report-only policy) when none is active.
func PostTurnPolicyFromSpec(cfg *harness.PostTurnPolicy, reg *flags.Registry) TurnStoppingPolicy {
	if cfg == nil || cfg.MaxBounces <= 0 {
		return nil
	}
	return &specPostTurnPolicy{
		maxBounces:  cfg.MaxBounces,
		reviewSkill: cfg.ReviewSkill,
		flags:       reg,
	}
}

func (p *specPostTurnPolicy) OnTurnStopping(_ context.Context, e *agent.TurnStopping, report devcouncil.PathReport) string {
	if e.Bounce >= p.maxBounces && e.Bounce < agent.MaxCheckpointBounces {
		return ""
	}
	var b strings.Builder
	b.WriteString("The end-of-turn check ran against the files this turn changed and did not pass. " +
		"This is the harness reporting, not the operator.\n\n")
	for _, f := range report.Findings {
		b.WriteString("  - ")
		b.WriteString(f)
		b.WriteString("\n")
	}
	if report.Selection != nil {
		b.WriteString("\n")
		b.WriteString(report.Selection.Summary())
		b.WriteString("\n")
	}
	if p.reviewSkill != "" {
		bounds := agents.ResolveBounds(p.flags)
		fmt.Fprintf(&b, "\nPost-turn review policy: load the %q skill via devcouncil_load_skill and follow its review steps before finishing.", p.reviewSkill)
		if bounds.MaxDepth < 1 {
			b.WriteString(" Sub-agent delegation is disabled by operator bounds (agents.max_spawn_depth=0), so perform the review locally without spawning sub-agents.")
		}
		b.WriteString("\n")
	}
	b.WriteString("\nFix what is listed above, or say plainly that you cannot and why. " +
		"Do not repeat the previous answer.")
	return b.String()
}

func (s *Sensor) record(_ *agent.TurnStopping, data session.VerifyReportData) error {
	if s.Log == nil {
		return nil
	}
	_, err := s.Log.Append(session.VerifyReport, data)
	return err
}

// VerdictOf maps the verifier's own words onto the loop's.
func VerdictOf(report devcouncil.PathReport) agent.SensorVerdict {
	switch report.Verdict {
	case devcouncil.VerdictPassed:
		return agent.SensorPassed
	case devcouncil.VerdictFailed:
		return agent.SensorFailed
	case devcouncil.VerdictDegraded:
		return agent.SensorDegraded
	default:
		return agent.SensorDegraded
	}
}
