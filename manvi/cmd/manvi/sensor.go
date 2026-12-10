package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// The end-of-turn check, and the escalation ladder above it.
//
// What this replaces is a sentence in the system prompt. devcouncil_verify_task
// carries the advice "call this before claiming done", and a model that does
// not call it finishes anyway — the harness registered no terminal checkpoint
// listener at all, so a turn that wrote nine files and verified none of them
// ended looking exactly like one that verified all of them. Advice is not a
// gate. Nagging harder is not a gate either; the fix is that the harness runs
// the check itself and the producer cannot skip it.
//
// The ladder is deliberately the one agent/effort.go already argued for, rather
// than a second one with different reasoning. That file considered classifying
// the prompt up front to decide how hard to think, and rejected it: it would be
// a judgement made on the least information the harness will ever have, before
// a single token has been generated. It escalates on evidence instead — the
// repeat ledger and the progress tracker, both of which only exist *after* the
// turn has demonstrated something.
//
// The same rule decides when a second opinion is worth its price here. Every
// turn starts alone. A check that fails once is answered by telling the model
// what failed, which is cheap and is usually enough. Only a turn that has been
// told and has failed again — or one already going in circles by the loop's own
// measure — is worth a critic, and by then "this turn is stuck" is a fact
// rather than a guess about the prompt.

// pathVerifier is the check itself, named here by what this file needs rather
// than by the type that provides it.
//
// One production implementation — *devcouncil.Registry, which owns the gates
// and the repository root — and it is declared as an interface for a reason
// this package cares about: the sensor's own decisions (when to skip, when to
// bounce, when to escalate, what to record) are the part most likely to be
// wrong, and testing them through a real repository and a real Rust binary
// would test the wrong thing slowly.
type pathVerifier interface {
	// VerifyPaths runs the end-of-turn check over the paths a turn changed.
	VerifyPaths(ctx context.Context, paths []string, command string, baseline devcouncil.Baseline) devcouncil.PathReport
	CaptureBaseline(ctx context.Context) devcouncil.Baseline
	// ExistingPaths splits a path list by what is still on disk, so a deleted
	// file is a stated exclusion rather than a silent one.
	ExistingPaths(paths []string) (present, missing []string)
}

// sensor is the harness's own end-of-turn check.
type sensor struct {
	native pathVerifier
	log    *session.Log
	// command is the operator's own verification command. See
	// operatorVerifyCommand for why it may only come from operator scope.
	command string
	// capture is the baseline of the turn captureTurn, recorded in the
	// background from the turn's start event and replaced by the next turn's
	// start. Guarded because the events reach this listener on the bus and
	// nothing promises they arrive on one goroutine.
	baselineMu  sync.Mutex
	capture     *baselineCapture
	captureTurn int
}

// verifyCommandEnv is the only place an operator verification command is read
// from.
//
// Deliberately not a flag. This harness's settings load from
// .devcouncil/config.yaml; the restricted-path rung that keeps an agent out of
// that file is inside the hard-rules block, and a relaxed posture switches that
// block off. A verification command sourced from the settings registry would
// therefore be a command the agent can write into the repository and the
// harness then executes with its own authority at the end of every mutating
// turn, outside the gate the agent's own commands pass. Reading it from the
// process environment puts it back where the operator is: a value the agent
// cannot reach from inside the repository.
const verifyCommandEnv = "MANVI_VERIFY_COMMAND"

// operatorVerifyCommand returns the operator's verification command, or empty.
func operatorVerifyCommand() string {
	return strings.TrimSpace(os.Getenv(verifyCommandEnv))
}

// fetchHostsEnv is the only place the documentation-lookup allowlist is read
// from, for exactly the reason above: a settings file inside the repository is
// a file the agent can write under a relaxed posture, and an allowlist the
// agent can extend is not an allowlist.
const fetchHostsEnv = "MANVI_FETCH_HOSTS"

// operatorFetchHosts returns the hosts this harness may reach, comma or
// space separated. Empty means no network access, which is the default.
func operatorFetchHosts() []string {
	raw := os.Getenv(fetchHostsEnv)
	var hosts []string
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	}) {
		if host := strings.TrimSpace(field); host != "" {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

// attachSensor registers the check on a loop's own bus.
//
// It returns whether anything was registered, so a caller can tell "no check
// was configured" from "the check passed" — the two look identical from the
// outcome alone, and only one of them is good news.
func attachSensor(b *bus.Bus, s *sensor) error {
	if b == nil || s == nil {
		return nil
	}
	if _, err := bus.OnSerial(b, s.begin); err != nil {
		return err
	}
	if _, err := bus.OnSerial(b, s.dispatching); err != nil {
		return err
	}
	if _, err := bus.OnSerial(b, s.ended); err != nil {
		return err
	}
	_, err := agent.OnCheck(b, s.check)
	return err
}

// check is the terminal checkpoint listener.
//
// It never returns an error for a finding. An error here means the listener
// itself broke, and the loop's answer to that is to close the turn as degraded
// — which is right for a broken listener and wrong for a failed verification,
// because a failed verification is exactly the case that wants another step.
func (s *sensor) check(ctx context.Context, e *agent.TurnStopping) error {
	// A turn does not end with its own git children still running. A turn that
	// answered without touching anything never asked for its baseline, so the
	// recording may still be in flight here, writing objects into a repository
	// the caller is about to be done with; waiting costs nothing when it has
	// finished, which after any model round trip it nearly always has. Cancelled
	// is not a failure of the check: a cancelled turn does not reach it.
	_, _ = s.await(ctx, e.Turn)

	// A cut-off answer is not a finished one. Handled before the mutation test
	// because it applies to a question as much as to an edit: a turn that ran
	// out of room mid-sentence has not answered, whatever else it did.
	if e.Truncated {
		e.Verdict = agent.SensorFailed
		// Nothing was read: the answer stopped before the files were verified.
		e.Unexamined = true
		return s.record(e, session.VerifyReportData{
			Verdict:  string(agent.SensorFailed),
			Source:   "output cap",
			Findings: []string{"the answer was truncated by the output cap"},
		})
	}

	if !e.Mutated {
		// Nothing was changed, so there is nothing to verify. Recorded rather
		// than passed over in silence: "the check was not owed" and "the check
		// did not happen" are different facts about a turn, and only the log
		// can carry the difference to a reader who was not there.
		e.Verdict = agent.SensorSkipped
		return s.record(e, session.VerifyReportData{
			Verdict: string(agent.SensorSkipped), Source: "no change",
		})
	}

	report := s.run(ctx, e)
	verdict := verdictOf(report)
	e.Verdict = verdict

	data := session.VerifyReportData{
		Verdict: string(verdict), Source: report.Source,
		Paths: report.Examined, Findings: report.Findings,
		Degraded: report.Degraded,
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
	return s.record(e, data)
}

// baselineCapture is one turn's baseline while it is being recorded and after.
// It is written once, by the goroutine that records it, before done is closed;
// readers wait on done, so it needs no lock of its own. A late finisher can
// therefore only ever fill its own turn's capture, never a newer one.
type baselineCapture struct {
	done     chan struct{}
	cancel   context.CancelFunc
	baseline devcouncil.Baseline
}

// begin starts recording the tree before the turn changes anything.
//
// It runs on the turn-start event rather than lazily at check time for the one
// reason that matters: by check time the changes have happened, and a baseline
// captured then is a photograph of the finish line.
//
// The recording runs beside the turn instead of in front of it, which keeps it
// off the path to the first model request. That is safe only because no tool of
// the turn can run before the recording is finished: dispatching holds the
// turn there, see dispatching. Nothing else the loop does between this event
// and its first tool call touches the working tree — it appends to the in-memory
// log, compacts history, and asks the model — and what runs before the loop
// (harness scaffolding, a task checkout) is already in the tree being recorded.
//
// The recording is bound to the turn's context, and so are the git children it
// starts: a cancelled turn takes them with it. A newer turn's start cancels an
// older recording that nobody waited for.
func (s *sensor) begin(ctx context.Context, e *agent.TurnStarting) error {
	native := s.native
	if native == nil {
		return nil
	}
	captureCtx, cancel := context.WithCancel(ctx)
	c := &baselineCapture{done: make(chan struct{}), cancel: cancel}
	go func() {
		defer cancel()
		defer close(c.done)
		// A panic in the capture is a baseline that could not be recorded, said
		// as such; left alone it would take the process down from a goroutine
		// nothing above can recover.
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

// dispatching holds a turn's tool calls until its baseline is recorded.
//
// This is the gate that makes recording the baseline beside the turn correct
// rather than merely fast. It returns at once when the recording is already
// done, which after the first model response it nearly always is. An error ends
// the turn: dispatching a tool over a baseline still being taken would let the
// tool's own change into the photograph of the tree before it.
func (s *sensor) dispatching(ctx context.Context, e *agent.ToolsDispatching) error {
	if _, err := s.await(ctx, e.Turn); err != nil {
		return fmt.Errorf("the pre-turn baseline was not recorded before this turn's tools were due to run: %w", err)
	}
	return nil
}

// await returns the baseline of turn once its recording has finished, or
// ctx's error if ctx ends first. A turn with no recording — its start event
// never arrived — has nothing to wait for and gets the zero baseline.
//
// A cancelled context is an error even when the recording had already finished.
// The gate relies on that: a select between a finished capture and a cancelled
// context picks at random, and a cancelled turn must never be the one that
// dispatches.
func (s *sensor) await(ctx context.Context, turn int) (devcouncil.Baseline, error) {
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

// ended is the end of the scope begin opened: it stops the turn's baseline
// recording and waits for it to be gone, on every way out of the turn. A
// recording that has finished is left alone; one still running is cancelled,
// which takes its git children with it, and awaited, so the temp directory it
// owns has been removed by the time Run returns. The wait is bounded because a
// capture that ignored its context must not be able to hold a turn's exit.
func (s *sensor) ended(_ context.Context, e *agent.TurnEnded) error {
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

// captureStopWait bounds how long a turn's exit waits for a cancelled baseline
// capture to finish unwinding. A capture's git children are killed with their
// process group when its context ends, so this is the time to reap them.
const captureStopWait = 10 * time.Second

// baselineFor returns the baseline recorded when turn began, waiting for the
// recording if it is still running. It is keyed by turn and not consumed on
// read: a failed check bounces and the loop re-checks inside the same turn, and
// that re-check, the one whose result matters, must see the same tree. A turn
// whose start event never arrived gets an uncaptured baseline, and is told so,
// rather than inheriting an earlier turn's tree, which would attribute this
// turn's changes to a state two turns old.
func (s *sensor) baselineFor(ctx context.Context, turn int) devcouncil.Baseline {
	b, err := s.await(ctx, turn)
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

// run performs the check itself.
func (s *sensor) run(ctx context.Context, e *agent.TurnStopping) devcouncil.PathReport {
	if s.native == nil {
		return devcouncil.PathReport{
			Verdict: devcouncil.VerdictDegraded, Source: "unconfigured",
			Degraded: []string{"no verifier is attached to this harness, so nothing was checked"},
		}
	}

	report := devcouncil.VerifyPresent(ctx, s.native, e.Wrote, s.command, s.baselineFor(ctx, e.Turn))

	// A turn that changed something through a command is a turn whose effects no
	// handler could enumerate. The operator's own command still covers it;
	// nothing else does, and that gap is stated rather than passed over.
	//
	// The test is on UnenumeratedEffects rather than on an empty Wrote list,
	// and the difference is the whole point. A turn that edits a.go natively
	// and touches b.go through the shell has a one-entry list, so the empty
	// test passed it: the gates read a.go, found nothing wrong, and certified a
	// turn half of whose changes nothing had looked at. A non-empty list is
	// evidence about the paths in it and about nothing else.
	if e.UnenumeratedEffects {
		report.Selection.Caveat("This turn also changed files through a command that could not be listed, " +
			"so the selection covers only the listed paths")
	}
	if e.WroteTruncated {
		report.Selection.Caveat("This turn changed more paths than it tracked, so the selection covers only the tracked ones")
	}
	if e.UnenumeratedEffects && s.command == "" {
		report.Verdict = devcouncil.VerdictDegraded
		report.Degraded = append(report.Degraded,
			"this turn changed something through a command, so the changed files could not be "+
				"listed and this check does not cover them; set "+verifyCommandEnv+
				" to have the project's own check run here")
	}
	return report
}

// record writes the check's own account into the session log.
func (s *sensor) record(e *agent.TurnStopping, data session.VerifyReportData) error {
	if s.log == nil {
		return nil
	}
	_, err := s.log.Append(session.VerifyReport, data)
	return err
}

// verdictOf maps the verifier's own words onto the loop's.
//
// Written as an exhaustive switch with an explicit default rather than a map,
// so a verdict this does not recognise becomes degraded — a value nobody
// anticipated is not evidence that anything passed.
func verdictOf(report devcouncil.PathReport) agent.SensorVerdict {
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

// criticRoleName is the built-in critic role name in agents.Registry.
const criticRoleName = "critic"
