package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const maxActionIDBytes = 160

type Phase string

const (
	Ready            Phase = "ready"
	Observing        Phase = "observing"
	AwaitingApproval Phase = "awaiting_approval"
	Acting           Phase = "acting"
	PostAction       Phase = "post_action"
	Paused           Phase = "paused"
	Completed        Phase = "completed"
	Concluded        Phase = "concluded"
	Failed           Phase = "failed"
	Cancelled        Phase = "cancelled"
	Unknown          Phase = "outcome_unknown"
)

// FailureCode is a typed failure taxonomy. Event.FailureCode stays a plain
// string so existing computer callers keep compiling without conversion.
type FailureCode string

const (
	FailureExternalInteraction FailureCode = "external_interaction"
	FailureWindowChanged       FailureCode = "window_changed"
	FailureStateChanged        FailureCode = "state_changed"
	FailureAmbiguousTarget     FailureCode = "ambiguous_target"
	FailureIncompleteObserve   FailureCode = "incomplete_observation"
	FailureNotActionable       FailureCode = "not_actionable"
	FailureCheckpoint          FailureCode = "checkpoint_failed"
	FailureActionLimit         FailureCode = "action_limit"
	FailureDeadline            FailureCode = "deadline_exceeded"
	FailureHumanDenied         FailureCode = "human_denied"
	FailureHumanTakeover       FailureCode = "human_takeover"
	FailurePolicyDenied        FailureCode = "policy_denied"
	FailureScriptFailed        FailureCode = "script_failed"
)

type ResultKind string

const (
	ResultSuccess              ResultKind = "success"
	ResultBusinessOutcome      ResultKind = "business_outcome"
	ResultRecoverableExhausted ResultKind = "recoverable_exhausted"
	ResultHardFailure          ResultKind = "hard_failure"
	ResultCancelled            ResultKind = "cancelled"
	ResultOutcomeUnknown       ResultKind = "outcome_unknown"
)

type ResultFailure struct {
	Step     string      `json:"step,omitempty"`
	Expected string      `json:"expected,omitempty"`
	Observed string      `json:"observed,omitempty"`
	Code     FailureCode `json:"code,omitempty"`
}

type Result struct {
	Kind    ResultKind       `json:"kind"`
	Outcome string           `json:"outcome,omitempty"`
	Outputs map[string]Value `json:"outputs,omitempty"`
	Failure *ResultFailure   `json:"failure,omitempty"`
}

// ResultFromState maps reducer phase/outcome onto the Phase-1 result contract.
func ResultFromState(p *Program, s State) Result {
	out := Result{Outcome: s.Outcome}
	// Outputs is omitempty; allocate only when non-empty so the encoded form
	// and the decoded value agree (see NewState).
	if len(s.Outputs) > 0 {
		out.Outputs = make(map[string]Value, len(s.Outputs))
		for k, v := range s.Outputs {
			out.Outputs[k] = v
		}
	}
	switch s.Phase {
	case Completed:
		out.Kind = ResultSuccess
	case Concluded:
		out.Kind = ResultBusinessOutcome
	case Failed:
		out.Kind = ResultHardFailure
		out.Failure = &ResultFailure{Observed: s.Reason, Code: s.failureCode(FailureCheckpoint)}
		if p != nil && s.StepIndex >= 0 && s.StepIndex < len(p.spec.Steps) {
			out.Failure.Step = p.spec.Steps[s.StepIndex].ID
		}
	case Cancelled:
		out.Kind = ResultCancelled
		if s.Cause == FailureHumanDenied {
			out.Failure = &ResultFailure{Observed: s.Reason, Code: FailureHumanDenied}
		}
	case Unknown:
		out.Kind = ResultOutcomeUnknown
	case Paused:
		out.Kind = ResultRecoverableExhausted
		out.Failure = &ResultFailure{Observed: s.Reason, Code: s.failureCode(FailureAmbiguousTarget)}
		if p != nil && s.StepIndex >= 0 && s.StepIndex < len(p.spec.Steps) {
			out.Failure.Step = p.spec.Steps[s.StepIndex].ID
		}
		if s.Retry != nil && s.Retry.Expected != "" {
			out.Failure.Expected = s.Retry.Expected
		}
	default:
		out.Kind = ResultOutcomeUnknown
	}
	return out
}

type Observation struct {
	Visual        *VisualMatch `json:"visual,omitempty"`
	ID            string       `json:"id"`
	TargetID      string       `json:"target_id"`
	Matches       int          `json:"matches"`
	Complete      bool         `json:"complete"`
	Actionable    bool         `json:"actionable"`
	Value         Value        `json:"value"`
	Reason        string       `json:"reason,omitempty"`
	StrategyIndex int          `json:"strategy_index,omitempty"`
	Target        string       `json:"target,omitempty"`
	// LadderRung is set when learned hints changed the ladder, so StrategyIndex,
	// the position that was tried, does not name the compiled rung. It is the
	// compiled index of the rung that resolved, or len(ladder)+n for the nth
	// fallback the hints added: the numbering of computer.Record.LadderOrder.
	LadderRung *int `json:"ladder_rung,omitempty"`
	// Fallback is the rung itself when LadderRung names one the hints added. The
	// program does not hold it, so its match is checked against this one.
	Fallback *Selector `json:"fallback,omitempty"`
}

func (o Observation) Clone() Observation {
	if o.Visual != nil {
		v := *o.Visual
		o.Visual = &v
	}
	if o.Fallback != nil {
		f := o.Fallback.Clone()
		o.Fallback = &f
	}
	if o.LadderRung != nil {
		n := *o.LadderRung
		o.LadderRung = &n
	}
	return o
}

// EventTimings records monotonic sub-phase durations in milliseconds for a
// workflow event. Every field is optional so legacy traces decode unchanged.
type EventTimings struct {
	WorkerSpawnMillis       *uint64 `json:"worker_spawn_ms,omitempty"`
	TreeWalk1Millis         *uint64 `json:"tree_walk_1_ms,omitempty"`
	SettlePauseMillis       *uint64 `json:"settle_pause_ms,omitempty"`
	ScreenshotCaptureMillis *uint64 `json:"screenshot_capture_ms,omitempty"`
	TreeWalk2Millis         *uint64 `json:"tree_walk_2_ms,omitempty"`
	ObserveMillis           *uint64 `json:"observe_ms,omitempty"`
	SanitizeFrameMillis     *uint64 `json:"sanitize_frame_ms,omitempty"`
	ResolveMillis           *uint64 `json:"resolve_ms,omitempty"`
	DispatchMillis          *uint64 `json:"dispatch_ms,omitempty"`
}

func cloneUint64Ptr(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func (t *EventTimings) Clone() *EventTimings {
	if t == nil {
		return nil
	}
	return &EventTimings{
		WorkerSpawnMillis:       cloneUint64Ptr(t.WorkerSpawnMillis),
		TreeWalk1Millis:         cloneUint64Ptr(t.TreeWalk1Millis),
		SettlePauseMillis:       cloneUint64Ptr(t.SettlePauseMillis),
		ScreenshotCaptureMillis: cloneUint64Ptr(t.ScreenshotCaptureMillis),
		TreeWalk2Millis:         cloneUint64Ptr(t.TreeWalk2Millis),
		ObserveMillis:           cloneUint64Ptr(t.ObserveMillis),
		SanitizeFrameMillis:     cloneUint64Ptr(t.SanitizeFrameMillis),
		ResolveMillis:           cloneUint64Ptr(t.ResolveMillis),
		DispatchMillis:          cloneUint64Ptr(t.DispatchMillis),
	}
}

type Event struct {
	Sequence      uint64        `json:"sequence"`
	RunID         string        `json:"run_id"`
	SessionID     string        `json:"session_id"`
	Epoch         uint64        `json:"epoch"`
	NextEpoch     uint64        `json:"next_epoch,omitempty"`
	ElapsedMillis int64         `json:"elapsed_millis"`
	Kind          string        `json:"kind"`
	ActionID      string        `json:"action_id,omitempty"`
	Observation   Observation   `json:"observation"`
	Delivery      string        `json:"delivery,omitempty"`
	FailureCode   string        `json:"failure_code,omitempty"`
	Reason        string        `json:"reason,omitempty"`
	Timings       *EventTimings `json:"timings,omitempty"`
}

// RetryDiagnostic captures structured context for the most recent bounded
// observation or wait retry so paused runs identify the exact step, target,
// cause, attempt budget, backoff delay, and (for wait steps) predicate mismatch
// without disclosing sensitive input values.
type RetryDiagnostic struct {
	Step      string      `json:"step,omitempty"`
	Target    string      `json:"target,omitempty"`
	Cause     FailureCode `json:"cause,omitempty"`
	Attempt   int         `json:"attempt,omitempty"`
	Budget    int         `json:"budget,omitempty"`
	DelayMs   int64       `json:"delay_ms,omitempty"`
	Predicate string      `json:"predicate,omitempty"`
	Expected  string      `json:"expected,omitempty"`
	Observed  string      `json:"observed,omitempty"`
}

type State struct {
	RunID            string `json:"run_id"`
	SessionID        string `json:"session_id"`
	Epoch            uint64 `json:"epoch"`
	CapabilitySHA256 string `json:"capability_sha256"`
	// Tier is the execution tier this run was started on. Every tier of a
	// capability shares its digest, so the digest alone does not say which steps
	// the run is on.
	Tier          string `json:"tier,omitempty"`
	Sequence      uint64 `json:"sequence"`
	ElapsedMillis int64  `json:"elapsed_millis"`
	Phase         Phase  `json:"phase"`
	// ResumePhase prevents replaying an action whose receipt was already sent.
	ResumePhase Phase `json:"resume_phase,omitempty"`
	StepIndex   int   `json:"step_index"`
	Actions     int   `json:"actions"`
	Attempts    int   `json:"attempts"`
	// ActionAttempt advances only after explicit recoverable not_sent input.
	// It stays monotonic across pauses so a native deduplication ID is never reused.
	ActionAttempt int `json:"action_attempt,omitempty"`
	// ApprovalAttempts counts approval-revalidation state changes on the current
	// step. It is tracked separately from ActionAttempt so operators can
	// reconcile a drifting form and resume within Limits.MaxActions.
	ApprovalAttempts int `json:"approval_attempts,omitempty"`
	// DispatchSeq increments monotonically every time Reduce emits an act
	// command (normal step actions, approved actions, and recoveries) and is
	// never reset across steps or pauses so every native action ID is unique.
	DispatchSeq int         `json:"dispatch_seq,omitempty"`
	Observation Observation `json:"observation"`
	// Reuse is the id of an observation the pending "resolve" command was told
	// to resolve against. It is set only between that command and its answer;
	// empty in every terminal state and in every trace written before it existed.
	Reuse string `json:"reuse,omitempty"`
	// Captures counts the complete frames taken since the last thing that can
	// change what is on screen (an act, a resume, a window activation). It exists only
	// while the run is observing; see Reduce.
	Captures       int              `json:"captures,omitempty"`
	Outputs        map[string]Value `json:"outputs"`
	Outcome        string           `json:"outcome,omitempty"`
	RecoveryCounts map[string]int   `json:"recovery_counts,omitempty"`
	LastRecovery   string           `json:"last_recovery,omitempty"`
	ActiveRecovery string           `json:"active_recovery,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	// Cause is why Reason was set, as a code. Reason is prose for people; the
	// result code and the intervention reason code come from Cause, because
	// reading them back out of the prose misfiles any run whose native text
	// happens to mention a deadline or a takeover. Empty means no code was
	// recorded (traces written before it existed), and readers fall back to
	// the phase's default.
	Cause FailureCode      `json:"cause,omitempty"`
	Retry *RetryDiagnostic `json:"retry,omitempty"`
}

// knownFailure is code when it is in the taxonomy and empty otherwise, so an
// event from a caller cannot plant a code the result contract never defined.
func knownFailure(code string) FailureCode {
	switch c := FailureCode(code); c {
	case FailureExternalInteraction, FailureWindowChanged, FailureStateChanged, FailureAmbiguousTarget,
		FailureIncompleteObserve, FailureNotActionable, FailureCheckpoint, FailureActionLimit,
		FailureDeadline, FailureHumanDenied, FailureHumanTakeover, FailurePolicyDenied, FailureScriptFailed:
		return c
	}
	return ""
}

// failureCode is the code this state reports: the recorded cause, or fallback
// when none was recorded.
func (s State) failureCode(fallback FailureCode) FailureCode {
	if s.Cause != "" {
		return s.Cause
	}
	return fallback
}

// settle records why the run is in its present phase. Every site that writes
// Reason goes through it, so a stale cause cannot outlive the reason it
// described.
func (s *State) settle(cause FailureCode, reason string) {
	s.Cause = cause
	s.Reason = reason
	if cause == "" && reason == "" {
		s.Retry = nil
	}
}

type Command struct {
	Refocus       bool     `json:"refocus,omitempty"`
	DelayMillis   int64    `json:"delay_millis,omitempty"`
	Kind          string   `json:"kind"`
	ActionID      string   `json:"action_id"`
	Step          Step     `json:"step"`
	Selector      Selector `json:"selector"`
	ObservationID string   `json:"observation_id,omitempty"`
	TargetID      string   `json:"target_id,omitempty"`
	Epoch         uint64   `json:"epoch"`
	RecoveryID    string   `json:"recovery_id,omitempty"`
	RecoveryCount int      `json:"recovery_count,omitempty"`
}

func NewState(p *Program, runID, sessionID string, epoch uint64) (State, error) {
	if p == nil || runID == "" || sessionID == "" || epoch == 0 {
		return State{}, errors.New("program, run, session and positive epoch required")
	}
	if len(p.spec.Steps) == 0 {
		return State{}, errors.New("program has only execution tiers; select one first")
	}
	// RecoveryCounts stays nil: it is tagged omitempty, so an eagerly allocated
	// empty map would be dropped on encode and decode back as nil, breaking
	// round-trip equality for recorded traces. consultRecovery allocates it
	// before the first write. Outputs has no omitempty and so stays allocated.
	return State{RunID: runID, SessionID: sessionID, Epoch: epoch, CapabilitySHA256: p.Digest(), Tier: p.tier, Phase: Ready, Outputs: map[string]Value{}}, nil
}
func (s State) Terminal() bool {
	return s.Phase == Completed || s.Phase == Concluded || s.Phase == Failed || s.Phase == Cancelled || s.Phase == Unknown
}

// runs reports whether p is the program, tier included, this state belongs to.
func (s State) runs(p *Program) bool {
	return p != nil && s.CapabilitySHA256 == p.digest && s.Tier == p.tier
}

// ValidateResume checks policy before the host changes the native session epoch.
func (s State) ValidateResume(p *Program) error {
	if !s.runs(p) {
		return errors.New("program identity mismatch")
	}
	if s.Phase != Paused {
		return errors.New("resume requires paused phase")
	}
	if s.ActionAttempt >= p.spec.Limits.ObservationAttempts {
		return errors.New("pre-dispatch action attempt budget exhausted; start a new run after reconciliation")
	}
	return nil
}
func (s State) ActionID(p *Program) string {
	if s.StepIndex < 0 || s.StepIndex >= len(p.spec.Steps) {
		return ""
	}
	id := s.RunID + ":" + p.spec.Steps[s.StepIndex].ID
	if s.ActionAttempt > 0 {
		id += fmt.Sprintf(":attempt:%d", s.ActionAttempt+1)
	}
	if s.DispatchSeq > 0 {
		id += fmt.Sprintf(":dispatch:%d", s.DispatchSeq)
	}
	if len(id) > maxActionIDBytes {
		sum := sha256.Sum256([]byte(id))
		return "aid:" + hex.EncodeToString(sum[:])
	}
	return id
}

func (s State) legacyActionID(p *Program) string {
	s.DispatchSeq = 0
	return s.ActionID(p)
}

// Clone returns a State that shares no map or pointer with s. It is the one
// complete copy: Reduce works on a clone, and callers that hand a State to
// others clone it so their writes cannot reach the run.
func (s State) Clone() State {
	s.Observation = s.Observation.Clone()
	m := make(map[string]Value, len(s.Outputs))
	for k, v := range s.Outputs {
		m[k] = v
	}
	s.Outputs = m
	if s.RecoveryCounts != nil {
		counts := make(map[string]int, len(s.RecoveryCounts))
		for k, v := range s.RecoveryCounts {
			counts[k] = v
		}
		s.RecoveryCounts = counts
	}
	if s.Retry != nil {
		r := *s.Retry
		s.Retry = &r
	}
	return s
}

// Reduce is pure. A rejected envelope leaves the caller's state untouched.
// Clock advances, observations and human decisions must arrive as events.
func Reduce(p *Program, previous State, event Event, inputs map[string]Value) (State, []Command, error) {
	next, commands, err := reduce(p, previous, event, inputs)
	if err == nil {
		if next.Phase != Observing {
			// Reuse names a resolve that is pending, which only an observing run has.
			// Whatever ended or paused the run, the state it leaves behind carries no
			// trace of one, so a reader of the encoded state never meets the field.
			next.Reuse = ""
		}
		if next.Phase != Observing && next.Phase != PostAction {
			// Captures counts frames since the last dispatch, and a run only
			// observes between dispatches. An act command is emitted only with the
			// phase Acting (the three sites that assign it: a step's action, an
			// approved action, a recovery), and a human or assisted action is taken
			// while paused; every one of those phases is outside Observing and
			// PostAction, so every dispatch starts the count again. Nothing re-enters
			// Observing from Acting or Paused with a count in hand.
			next.Captures = 0
		}
		for _, c := range commands {
			if c.Refocus {
				// A command that activates the window first changes what is on
				// screen as surely as an act does: the frame it takes is the first
				// since a screen-affecting call, with no settle in between. Refocus
				// is the only flag a command carries that reaches the desktop other
				// than to capture or look up.
				next.Captures = 0
			}
		}
	}
	return next, commands, err
}

func reduce(p *Program, previous State, event Event, inputs map[string]Value) (State, []Command, error) {
	event.Observation = event.Observation.Clone()
	if !previous.runs(p) {
		return previous, nil, errors.New("program identity mismatch")
	}
	if previous.ActionAttempt < 0 || previous.ActionAttempt > p.spec.Limits.ObservationAttempts {
		return previous, nil, errors.New("invalid action attempt state")
	}
	if previous.ApprovalAttempts < 0 || previous.ApprovalAttempts > effectiveMaxApprovalRetries(p) {
		return previous, nil, errors.New("invalid approval attempt state")
	}
	if previous.DispatchSeq < 0 {
		return previous, nil, errors.New("invalid dispatch sequence state")
	}
	if event.RunID != previous.RunID || event.SessionID != previous.SessionID || event.Epoch != previous.Epoch {
		return previous, nil, errors.New("stale or foreign event context")
	}
	if event.Sequence == 0 || event.Sequence != previous.Sequence+1 || event.ElapsedMillis < previous.ElapsedMillis {
		return previous, nil, errors.New("event sequence or clock regressed")
	}
	if event.Kind == "fence" {
		if event.NextEpoch <= previous.Epoch {
			return previous, nil, errors.New("fence requires a newer broker epoch")
		}
		next := previous.Clone()
		next.Epoch = event.NextEpoch
		next.Sequence = event.Sequence
		next.ElapsedMillis = event.ElapsedMillis
		return next, nil, nil
	}
	if previous.Terminal() {
		return previous, nil, errors.New("run is terminal")
	}
	if previous.StepIndex < 0 || previous.StepIndex >= len(p.spec.Steps) {
		return previous, nil, errors.New("invalid step state")
	}
	s := previous.Clone()
	s.Sequence = event.Sequence
	s.ElapsedMillis = event.ElapsedMillis
	// notSent says the pending act cannot have reached the application: the host
	// refused it before dispatch, or the run's mode sends no input.
	notSent := event.Delivery == "not_sent"
	if s.ElapsedMillis > int64(p.spec.Limits.ActiveSeconds)*1000 {
		// A cancel, pause or error speaks of whatever is pending. Any other event
		// speaks of the action it names, and that name is not checked yet.
		if event.Kind != "cancel" && event.Kind != "pause" && event.Kind != "error" {
			notSent = notSent && event.ActionID == s.ActionID(p)
		}
		if (s.Phase == Acting && !notSent) || event.Delivery == "unknown" {
			s.Phase = Unknown
		} else {
			s.Phase = Failed
		}
		s.settle(FailureDeadline, "active execution deadline exceeded")
		return s, nil, nil
	}
	if event.Kind == "cancel" {
		if (s.Phase == Acting && !notSent) || event.Delivery == "unknown" {
			s.Phase = Unknown
			s.settle("", "cancelled while action delivery was unresolved")
		} else {
			s.Phase = Cancelled
			s.settle("", "cancelled")
		}
		return s, nil, nil
	}
	if event.Kind == "pause" {
		if event.NextEpoch <= s.Epoch {
			return previous, nil, errors.New("pause requires a broker-fenced newer epoch")
		}
		s.Epoch = event.NextEpoch
		s.Observation = Observation{}
		s.Reuse = ""
		if s.Phase == PostAction {
			s.ResumePhase = PostAction
		} else if s.Phase == Ready {
			s.ResumePhase = Ready
		} else if s.Phase != Paused {
			s.ResumePhase = Observing
		}
		if (s.Phase == Acting && !notSent) || event.Delivery == "unknown" {
			s.Phase = Unknown
			s.settle(FailureHumanTakeover, "takeover after possible dispatch requires outcome reconciliation")
		} else {
			s.Phase = Paused
			s.settle(knownFailure(event.FailureCode), event.Reason)
		}
		return s, nil, nil
	}
	step := p.spec.Steps[s.StepIndex]
	command := func(kind string) Command {
		sel := Selector{}
		if step.Target != "" {
			sel = p.spec.Targets[step.Target].Clone()
		}
		return Command{Kind: kind, Refocus: kind == "observe" && s.ActionAttempt > 0, ActionID: s.ActionID(p), Step: step.Clone(), Selector: sel, ObservationID: s.Observation.ID, TargetID: s.Observation.TargetID, Epoch: s.Epoch}
	}
	if !observedStep(step) {
		switch event.Kind {
		case "observed", "observe_failed", "reuse_declined", "external_interaction", "approval_changed":
			// Accepting one would let a screen decide a step that has none, and
			// carry a script past its check.
			return previous, nil, fmt.Errorf("event %q does not apply to a %s step", event.Kind, step.Kind)
		}
	}
	switch event.Kind {
	case "start":
		if s.Phase != Ready {
			return previous, nil, errors.New("start requires ready phase")
		}
		if err := p.ValidateInputs(inputs); err != nil {
			return previous, nil, err
		}
		s.Actions = 1
		return enterStep(p, s, step, "")
	case "resume":
		if err := s.ValidateResume(p); err != nil {
			return previous, nil, err
		}
		if event.NextEpoch <= s.Epoch {
			return previous, nil, errors.New("resume epoch regressed")
		}
		if event.NextEpoch > s.Epoch {
			s.Epoch = event.NextEpoch
		}
		unstarted := s.ResumePhase == Ready
		s.Phase = Observing
		kind := "observe"
		if s.ResumePhase == PostAction {
			s.Phase = PostAction
			kind = "observe_after"
		}
		s.ResumePhase = ""
		s.Attempts = 0
		s.ApprovalAttempts = 0
		s.settle("", "")
		if unstarted {
			// Paused before it started: this is the start.
			if err := p.ValidateInputs(inputs); err != nil {
				return previous, nil, err
			}
			s.Actions = 1
			return enterStep(p, s, step, "")
		}
		if !observedStep(step) {
			// There is no screen to look at again: such a step starts over at
			// its own first gate, so an approval given before the pause is
			// asked for again.
			return enterStep(p, s, step, "")
		}
		return s, []Command{command(kind)}, nil
	case "observe_failed":
		if (s.Phase != Observing && s.Phase != PostAction) || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("capture failure does not match an observation command")
		}
		return retryObservation(p, s, command("observe"), FailureIncompleteObserve, event.Reason)
	case "observed":
		if s.Phase != Observing && s.Phase != PostAction {
			return previous, nil, errors.New("unsolicited observation")
		}
		if event.ActionID != s.ActionID(p) || event.Observation.ID == "" {
			return previous, nil, errors.New("observation action binding missing")
		}
		reused := s.Reuse
		if (reused == "" || event.Observation.ID != reused) && event.Observation.Complete {
			// A complete frame was taken (an incomplete one is not a usable frame
			// and is not counted, as in the runner); a reused answer is not a frame.
			s.Captures++
		}
		if s.Reuse != "" {
			s.Reuse = ""
			if event.Observation.ID == reused && !reuseAccepted(p, step, event.Observation, inputs, s.Outputs) {
				return declineReuse(s, command("observe"))
			}
		}
		if !event.Observation.Complete {
			if s.Phase != PostAction {
				if next, cmds, applied, err := consultRecovery(p, s, step, event.Observation, inputs); applied {
					return next, cmds, err
				}
			}
			return retryObservation(p, s, command("observe"), FailureIncompleteObserve, "incomplete observation: "+event.Observation.Reason)
		}
		if s.Phase == PostAction {
			return advance(p, s, step.Next, s.settled(event.Observation.ID))
		}
		if event.Observation.Matches != 1 || event.Observation.TargetID == "" {
			if next, cmds, applied, err := consultRecovery(p, s, step, event.Observation, inputs); applied {
				return next, cmds, err
			}
			return retryObservation(p, s, command("observe"), FailureAmbiguousTarget, fmt.Sprintf("target resolves to %d elements", event.Observation.Matches))
		}
		ladder := p.spec.Targets[step.Target].Ladder()
		at, fallback := event.Observation.StrategyIndex, event.Observation.Fallback
		if at < 0 || (event.Observation.LadderRung == nil && at >= len(ladder)) {
			return previous, nil, errors.New("strategy_index out of range")
		}
		if event.Observation.LadderRung != nil {
			if at = *event.Observation.LadderRung; at < 0 {
				return previous, nil, errors.New("ladder_rung out of range")
			}
		}
		if (at >= len(ladder)) != (fallback != nil) {
			return previous, nil, errors.New("a rung outside the compiled ladder comes with its fallback selector, and no other does")
		}
		s.Observation = event.Observation
		var rung Selector
		if fallback == nil {
			rung = ladder[at]
		} else if err := fallback.ValidateFallback(step); err != nil {
			return previous, nil, err
		} else {
			rung = *fallback
		}
		if anchor := rung.Visual; anchor != nil {
			v := event.Observation.Visual
			if v == nil || v.TargetID != event.Observation.TargetID || v.AnchorSHA256 != anchor.SHA256 || len(v.FrameSHA256) != 64 || !anchor.Admits(v.Matched) {
				return previous, nil, errors.New("visual observation lacks its native match binding")
			}
		} else if event.Observation.Visual != nil {
			return previous, nil, errors.New("semantic observation contains a visual match")
		}
		if step.Kind != "wait" {
			s.Attempts = 0
		}
		switch step.Kind {
		case "extract":
			if event.Observation.Value.Type != step.OutputType || event.Observation.Value.Validate() != nil {
				return fail(s, FailureCheckpoint, "observed output has wrong type")
			}
			if step.OutputType == "money" && event.Observation.Value.Currency != step.Currency {
				return fail(s, FailureCheckpoint, "observed currency differs")
			}
			s.Outputs[step.Output] = event.Observation.Value
			return advance(p, s, step.Next, s.settled(event.Observation.ID))
		case "assert", "branch", "wait":
			var expected Value
			if step.Predicate.Op != "exists" {
				var err error
				expected, err = Resolve(step.Predicate.Expected, inputs, s.Outputs)
				if err != nil {
					return fail(s, FailureCheckpoint, err.Error())
				}
			}
			passed := Compare(event.Observation.Value, step.Predicate.Op, expected)
			if step.Kind == "branch" {
				if passed {
					return advance(p, s, step.Next, s.settled(event.Observation.ID))
				}
				return advance(p, s, step.Otherwise, s.settled(event.Observation.ID))
			}
			if !passed {
				if step.Kind == "wait" {
					expectedDisplay := expected.Display()
					observedDisplay := event.Observation.Value.Display()
					if step.Predicate.Op == "exists" {
						expectedDisplay = "exists"
					} else if isSensitiveRef(p, step.Predicate.Expected) {
						expectedDisplay = "[redacted]"
						observedDisplay = "[redacted]"
					}
					diag := &RetryDiagnostic{
						Predicate: step.Predicate.Op,
						Expected:  brief(expectedDisplay),
						Observed:  brief(observedDisplay),
					}
					reason := fmt.Sprintf("wait predicate not yet satisfied (step=%s target=%s op=%s attempt=%d/%d observed=%q expected=%q)",
						step.ID, step.Target, step.Predicate.Op, s.Attempts+1, p.spec.Limits.ObservationAttempts, diag.Observed, diag.Expected)
					return retryObservationWithDiagnostic(p, s, command("observe"), FailureCheckpoint, reason, diag)
				}
				return fail(s, FailureCheckpoint, "checkpoint predicate failed")
			}
			return advance(p, s, step.Next, s.settled(event.Observation.ID))
		default:
			if !event.Observation.Actionable {
				if next, cmds, applied, err := consultRecovery(p, s, step, event.Observation, inputs); applied {
					return next, cmds, err
				}
				s.Phase = Paused
				s.settle(FailureNotActionable, "target is not actionable: "+event.Observation.Reason)
				return s, nil, nil
			}
			if step.Effect == "change" {
				s.Phase = AwaitingApproval
				return s, []Command{command("request_approval")}, nil
			}
			s.DispatchSeq++
			s.Phase = Acting
			return s, []Command{command("act")}, nil
		}
	case "reuse_declined":
		if s.Phase != Observing || s.Reuse == "" || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("reuse decline does not match a pending resolve")
		}
		return declineReuse(s, command("observe"))
	case "approve":
		if s.Phase != AwaitingApproval || event.ActionID != s.ActionID(p) || event.Observation.ID != s.Observation.ID {
			return previous, nil, errors.New("approval does not match pending action and observation")
		}
		s.DispatchSeq++
		s.Phase = Acting
		if step.IsScript() {
			return s, []Command{command("run_script")}, nil
		}
		return s, []Command{command("act")}, nil
	case "script_checked":
		if !step.IsScript() || s.Phase != Observing || event.ActionID != s.ActionID(p) || event.Observation.ID == "" {
			return previous, nil, errors.New("script check does not match pending script step")
		}
		if event.Delivery != "allow" && event.Delivery != "needs_approval" {
			return previous, nil, fmt.Errorf("unsupported script check disposition %q", event.Delivery)
		}
		s.Observation = event.Observation
		// The host's gate can ask for an approval a read would not need. It
		// cannot waive the one a change always needs.
		if event.Delivery == "needs_approval" || step.Effect != "read" {
			s.Phase = AwaitingApproval
			s.settle("", event.Reason)
			return s, []Command{command("request_approval")}, nil
		}
		s.DispatchSeq++
		s.Phase = Acting
		return s, []Command{command("run_script")}, nil
	case "script_denied":
		if !step.IsScript() || (s.Phase != Observing && s.Phase != Acting) || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("script denial does not match pending script step")
		}
		cause := knownFailure(event.FailureCode)
		if cause == "" {
			cause = FailurePolicyDenied
		}
		reason := event.Reason
		if reason == "" {
			reason = "script denied by policy"
		}
		return fail(s, cause, reason)
	case "script_completed":
		if !step.IsScript() || s.Phase != Acting || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("script completion does not match in-flight script step")
		}
		return completeOffDesktop(p, s, step, event.Observation.Value, FailureScriptFailed)
	case "script_failed":
		if !step.IsScript() || s.Phase != Acting || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("script failure does not match in-flight script step")
		}
		cause := knownFailure(event.FailureCode)
		if cause == "" {
			cause = FailureScriptFailed
		}
		reason := event.Reason
		if reason == "" {
			reason = "script execution failed"
		}
		if event.Delivery == "unknown" {
			// The host does not vouch for the step's read label.
			s.Phase = Unknown
			s.settle(cause, reason)
			return s, nil, nil
		}
		return failOffDesktop(s, step, event.Delivery == "not_sent", cause, reason)
	case "deny":
		if s.Phase != AwaitingApproval || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("denial does not match pending action")
		}
		s.Phase = Cancelled
		s.settle(FailureHumanDenied, "human denied action")
		return s, nil, nil
	case "receipt":
		if s.Phase != Acting || event.ActionID != s.ActionID(p) {
			return previous, nil, errors.New("receipt does not match in-flight action")
		}
		if !observedStep(step) {
			switch event.Delivery {
			case "sent":
				if step.IsScript() {
					return previous, nil, errors.New("a script step completes with script_completed")
				}
				return completeOffDesktop(p, s, step, event.Observation.Value, FailureCheckpoint)
			case "dry_run":
				// The step was judged and not run, so the plan goes on, unless a
				// later step or the result was promised a value nothing produced.
				if step.Output != "" {
					return failOffDesktop(s, step, true, knownFailure(event.FailureCode), "step was planned and not run, so output "+step.Output+" has no value")
				}
				return advance(p, s, step.Next, "")
			case "not_sent":
				return failOffDesktop(s, step, true, knownFailure(event.FailureCode), "off-desktop step not dispatched: "+event.Reason)
			case "failed":
				return failOffDesktop(s, step, false, knownFailure(event.FailureCode), "off-desktop step failed: "+event.Reason)
			case "unknown":
				s.Phase = Unknown
				s.settle("", event.Reason)
				return s, nil, nil
			default:
				return previous, nil, errors.New("unsupported action disposition")
			}
		}
		switch event.Delivery {
		case "sent", "dry_run":
			if s.ActiveRecovery != "" {
				s.ActiveRecovery = ""
				s.Observation = Observation{}
				s.Attempts = 0
				s.Phase = Observing
				return s, []Command{command("observe")}, nil
			}
			s.Phase = PostAction
			cmd := command("observe_after")
			return s, []Command{cmd}, nil
		case "not_sent":
			if event.FailureCode == string(FailureExternalInteraction) {
				s.ActionAttempt++
				s.Actions++
				if s.Actions > p.spec.Limits.MaxActions {
					return fail(s, FailureActionLimit, "action limit exceeded")
				}
				s.Phase = Paused
				s.ResumePhase = Observing
				s.Observation = Observation{}
				s.Attempts = 0
				s.ActiveRecovery = ""
				s.settle(FailureExternalInteraction, "external interaction requires human reconciliation: "+event.Reason)
				return s, nil, nil
			}
			if event.FailureCode == string(FailureWindowChanged) || event.FailureCode == string(FailureStateChanged) {
				s.ActionAttempt++
				s.Observation = Observation{}
				s.Attempts = 0
				s.ActiveRecovery = ""
				s.settle(FailureCode(event.FailureCode), "pre-dispatch application change: "+event.Reason)
				if s.ActionAttempt >= p.spec.Limits.ObservationAttempts {
					s.Phase = Paused
					s.ResumePhase = Observing
					s.settle(FailureCode(event.FailureCode), "pre-dispatch action attempt budget exhausted: "+event.Reason)
					return s, nil, nil
				}
				s.Actions++
				if s.Actions > p.spec.Limits.MaxActions {
					return fail(s, FailureActionLimit, "action limit exceeded")
				}
				s.Phase = Observing
				cmd := command("observe")
				cmd.DelayMillis = 200
				return s, []Command{cmd}, nil
			}
			return fail(s, "", "action not dispatched: "+event.Reason)
		case "unknown":
			s.Phase = Unknown
			s.settle("", event.Reason)
			return s, nil, nil
		default:
			return previous, nil, errors.New("unsupported action disposition")
		}
	case "approval_changed":
		if s.Phase != Acting || event.ActionID != s.ActionID(p) || step.Effect != "change" {
			return previous, nil, errors.New("approval revalidation does not match pending action")
		}
		s.ApprovalAttempts++
		s.Actions++
		s.Observation = Observation{}
		s.Attempts = 0
		s.ActiveRecovery = ""
		if s.Actions > p.spec.Limits.MaxActions {
			return fail(s, FailureActionLimit, "action limit exceeded")
		}
		if s.ApprovalAttempts >= effectiveMaxApprovalRetries(p) {
			s.Phase = Paused
			s.ResumePhase = Observing
			s.settle(FailureStateChanged, "approval retry budget exhausted: "+event.Reason)
			return s, nil, nil
		}
		s.Phase = Observing
		s.settle(FailureStateChanged, event.Reason)
		cmd := command("observe")
		cmd.DelayMillis = 200
		cmd.Refocus = true
		return s, []Command{cmd}, nil
	case "external_interaction":
		if s.Phase != Observing && s.Phase != PostAction {
			return previous, nil, errors.New("external interaction observation does not match active capture")
		}
		s.ResumePhase = s.Phase
		s.Phase = Paused
		s.Observation = Observation{}
		s.Reuse = ""
		s.settle(FailureExternalInteraction, "external interaction requires human reconciliation: "+event.Reason)
		return s, nil, nil
	case "human_unknown":
		if s.Phase != Paused {
			return previous, nil, errors.New("human outcome requires paused run")
		}
		s.Phase = Unknown
		s.settle("", event.Reason)
		return s, nil, nil
	case "error":
		if ((s.Phase == Acting || s.Phase == PostAction) && !notSent) || event.Delivery == "unknown" {
			s.Phase = Unknown
			s.settle("", event.Reason)
			return s, nil, nil
		}
		return fail(s, "", event.Reason)
	default:
		return previous, nil, fmt.Errorf("unsupported event %q", event.Kind)
	}
}

func effectiveMaxApprovalRetries(p *Program) int {
	return effectiveApprovalRetries(p.spec.Limits)
}

func fail(s State, cause FailureCode, reason string) (State, []Command, error) {
	s.Phase = Failed
	s.settle(cause, reason)
	return s, nil, nil
}

// observedStep reports whether step is decided on what is on the screen.
func observedStep(step Step) bool {
	return !IsOffDesktopStepKind(step.Kind) && !step.IsScript()
}

// completeOffDesktop takes the result of an http_request, exec_script or script
// step that ran, and moves on.
func completeOffDesktop(p *Program, s State, step Step, value Value, cause FailureCode) (State, []Command, error) {
	if step.Output != "" {
		typ := outputType(step)
		if step.IsScript() && value.Type == "" {
			value = Value{Type: typ}
		}
		if value.Type != typ || value.Validate() != nil {
			return failOffDesktop(s, step, false, cause, "step output is not a valid "+typ+" value")
		}
		if typ == "money" && value.Currency != step.Currency {
			return failOffDesktop(s, step, false, cause, "step output currency differs")
		}
		s.Outputs[step.Output] = value
	}
	return advance(p, s, step.Next, "")
}

// failOffDesktop ends a run whose off-desktop or script step did not succeed.
// Failed tells a caller that nothing happened and another way may be tried. A
// change that was dispatched may have happened whatever it answered, so it ends
// as an unknown outcome, which a person has to reconcile.
func failOffDesktop(s State, step Step, notDispatched bool, cause FailureCode, reason string) (State, []Command, error) {
	if step.MayChange() && !notDispatched {
		s.Phase = Unknown
		s.settle(cause, reason)
		return s, nil, nil
	}
	return fail(s, cause, reason)
}

func consultRecovery(p *Program, s State, step Step, obs Observation, inputs map[string]Value) (State, []Command, bool, error) {
	if obs.Target == "" || s.ActiveRecovery != "" {
		return s, nil, false, nil
	}
	if s.RecoveryCounts == nil {
		s.RecoveryCounts = map[string]int{}
	}
	for _, r := range p.spec.Recoveries {
		if r.When.Target != obs.Target {
			continue
		}
		if s.RecoveryCounts[r.ID] >= r.Max {
			continue
		}
		var expected Value
		if r.When.Predicate.Op != "exists" {
			var err error
			expected, err = Resolve(r.When.Predicate.Expected, inputs, s.Outputs)
			if err != nil {
				continue
			}
		}
		if !Compare(obs.Value, r.When.Predicate.Op, expected) {
			continue
		}
		s.RecoveryCounts[r.ID]++
		s.LastRecovery = r.ID
		s.ActiveRecovery = r.ID
		s.Observation = obs
		s.settle("", "recovery applied: "+r.ID)
		s.Actions++
		if s.Actions > p.spec.Limits.MaxActions {
			next, _, err := fail(s, FailureActionLimit, "action limit exceeded")
			return next, nil, true, err
		}
		s.DispatchSeq++
		s.Phase = Acting
		cmd := Command{
			Kind:          "act",
			ActionID:      s.ActionID(p),
			Step:          Step{ID: step.ID, Kind: r.Action.Kind, Target: r.Action.Target, Effect: "read"},
			Selector:      p.spec.Targets[r.Action.Target].Clone(),
			Epoch:         s.Epoch,
			RecoveryID:    r.ID,
			RecoveryCount: s.RecoveryCounts[r.ID],
		}
		return s, []Command{cmd}, true, nil
	}
	return s, nil, false, nil
}

func finishConclude(p *Program, s State, step Step) (State, []Command, error) {
	s.Outcome = step.Outcome
	s.Observation = Observation{}
	s.Attempts = 0
	s.ActionAttempt = 0
	s.ApprovalAttempts = 0
	s.settle("", "")
	kind := "success"
	for _, o := range p.spec.Outcomes {
		if o.ID == step.Outcome {
			kind = o.Kind
			break
		}
	}
	if kind == "business" {
		s.Phase = Concluded
	} else {
		s.Phase = Completed
	}
	return s, nil, nil
}

// waitBackoffMillis returns a bounded exponential backoff for wait-step retries
// (250ms, 500ms, 1000ms, capped at 2000ms) so transient UI renders have time
// to settle without increasing the configured attempt budget.
func waitBackoffMillis(attempt int) int64 {
	if attempt <= 1 {
		return 250
	}
	delay := int64(250)
	for i := 1; i < attempt && delay < 2000; i++ {
		delay *= 2
	}
	if delay > 2000 {
		return 2000
	}
	return delay
}

// brief keeps a diagnostic value to a readable length: a control can hold 64 KiB.
func brief(text string) string {
	const limit = 200
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "") + "..."
}

func isSensitiveRef(p *Program, ref Ref) bool {
	if p == nil || ref.Source != "input" {
		return false
	}
	for _, param := range p.spec.Parameters {
		if param.Name == ref.Key && param.Sensitive {
			return true
		}
	}
	return false
}

func retryObservation(p *Program, s State, cmd Command, cause FailureCode, reason string) (State, []Command, error) {
	return retryObservationWithDiagnostic(p, s, cmd, cause, reason, nil)
}

func retryObservationWithDiagnostic(p *Program, s State, cmd Command, cause FailureCode, reason string, diag *RetryDiagnostic) (State, []Command, error) {
	s.Attempts++
	s.settle(cause, reason)
	delay := int64(200)
	if cmd.Step.Kind == "wait" {
		delay = waitBackoffMillis(s.Attempts)
	}
	d := RetryDiagnostic{
		Step:    cmd.Step.ID,
		Target:  cmd.Step.Target,
		Cause:   cause,
		Attempt: s.Attempts,
		Budget:  p.spec.Limits.ObservationAttempts,
	}
	if diag != nil {
		d.Predicate = diag.Predicate
		d.Expected = diag.Expected
		d.Observed = diag.Observed
	}
	if s.Attempts >= p.spec.Limits.ObservationAttempts {
		s.Retry = &d
		if s.Phase == PostAction {
			s.ResumePhase = PostAction
		} else {
			s.ResumePhase = Observing
		}
		s.Phase = Paused
		return s, nil, nil
	}
	if s.Phase == PostAction {
		cmd.Kind = "observe_after"
	}
	d.DelayMs = delay
	s.Retry = &d
	cmd.DelayMillis = delay
	return s, []Command{cmd}, nil
}

// declineReuse abandons a pending resolve and asks for a fresh observation, the
// same command the step boundary emitted before observations were reused. It
// consumes no attempt and adds no delay: nothing was wrong with the screen, the
// reused observation just could not be trusted to decide this step.
func declineReuse(s State, fresh Command) (State, []Command, error) {
	s.Reuse = ""
	s.Observation = Observation{}
	fresh.ObservationID, fresh.TargetID = "", ""
	return s, []Command{fresh}, nil
}

// The reuse invariant. The first capture taken after anything that can change
// what is on screen is never reusable, whatever kind of capture it is and
// whatever caused the change: a step's action, a recovery, an approved action, a
// human action, a resume, or a window activation (a command carrying Refocus).
// It is taken with no settle delay, so it can still show the screen as it was
// before the application repainted, and a value, a wait or a branch decided on
// it can be wrong. A capture is reusable only if at least one other capture was
// taken after the last such change and before it, which is exactly the settle
// every read got when each step observed afresh. A step may then resolve against such a
// capture only if it is itself a read step with no dispatch in between: one
// consistent snapshot read more than once. State.Captures counts the frames
// since the last dispatch; observe_after, the observe after a recovery click and
// the first observe after a resume are all "the first capture" by that count,
// with no case of their own.
//
// reusable reports whether step is one that may read such a snapshot: a read
// step (extract, assert, branch, wait) with read effect and only semantic
// locators. Approval steps are shown the freshest screen, and visual anchors are
// validated against the frame they were captured with.
func reusable(p *Program, step Step) bool {
	switch step.Kind {
	case "extract", "assert", "branch", "wait":
	default:
		return false
	}
	if step.Effect != "read" || step.Target == "" {
		return false
	}
	for _, rung := range p.spec.Targets[step.Target].Ladder() {
		if rung.Visual != nil {
			return false
		}
	}
	return true
}

// settled is id when the capture just taken is not the first since the last
// dispatch, and "" when it is: only a settled capture may be offered to a
// following read step.
func (s State) settled(id string) string {
	if s.Captures >= 2 {
		return id
	}
	return ""
}

// reuseAccepted is true when a resolve against a reused observation answered
// cleanly enough to decide the step. Anything else (ambiguity, a missing or
// disabled target, a predicate that did not hold) is re-decided on a fresh
// observation, at no cost in attempts.
func reuseAccepted(p *Program, step Step, o Observation, inputs, outputs map[string]Value) bool {
	if !o.Complete || o.Matches != 1 || o.TargetID == "" {
		return false
	}
	switch step.Kind {
	case "extract":
		return true
	case "assert", "branch", "wait":
		var expected Value
		if step.Predicate.Op != "exists" {
			var err error
			if expected, err = Resolve(step.Predicate.Expected, inputs, outputs); err != nil {
				return false
			}
		}
		return Compare(o.Value, step.Predicate.Op, expected)
	}
	return o.Actionable
}

// advance moves to the step after next. observed is the id of the fresh
// observation a read step was just decided on, or "" when the step was decided
// on a post-action capture, which is never reused (see reusable). A following
// read step resolves against observed instead of photographing the same screen
// again.
func advance(p *Program, s State, next, observed string) (State, []Command, error) {
	i := s.StepIndex + 1
	if next != "" {
		i = p.positions[next]
	}
	s.StepIndex = i
	s.Observation = Observation{}
	s.Reuse = ""
	s.Attempts = 0
	s.ActionAttempt = 0
	s.ApprovalAttempts = 0
	s.settle("", "")
	if i == len(p.spec.Steps) {
		s.Phase = Completed
		return s, nil, nil
	}
	s.Actions++
	if s.Actions > p.spec.Limits.MaxActions {
		return fail(s, FailureActionLimit, "action limit exceeded")
	}
	step := p.spec.Steps[i]
	return enterStep(p, s, step, observed)
}

func enterStep(p *Program, s State, step Step, observed string) (State, []Command, error) {
	if step.Kind == "conclude" {
		return finishConclude(p, s, step)
	}
	if step.IsScript() {
		s.Phase = Observing
		return s, []Command{{Kind: "check_script", ActionID: s.ActionID(p), Step: step.Clone(), Epoch: s.Epoch}}, nil
	}
	if IsOffDesktopStepKind(step.Kind) {
		if step.MayChange() {
			s.Phase = AwaitingApproval
			s.Observation = Observation{ID: s.ActionID(p) + ":preflight", Complete: true}
			return s, []Command{{Kind: "request_approval", ActionID: s.ActionID(p), Step: step.Clone(), ObservationID: s.Observation.ID, Epoch: s.Epoch}}, nil
		}
		s.DispatchSeq++
		s.Phase = Acting
		return s, []Command{{Kind: "act", ActionID: s.ActionID(p), Step: step.Clone(), Epoch: s.Epoch}}, nil
	}
	s.Phase = Observing
	cmd := Command{Kind: "observe", ActionID: s.ActionID(p), Step: step.Clone(), Selector: p.spec.Targets[step.Target].Clone(), Epoch: s.Epoch}
	if observed != "" && reusable(p, step) {
		cmd.Kind, cmd.ObservationID = "resolve", observed
		s.Reuse = observed
	}
	return s, []Command{cmd}, nil
}

// Replay reconstructs recorded transitions. It has no executor to dispatch the
// resulting commands, even when the original journal includes native actions.
// p may be the whole artifact, compiled from its bytes, for a run of one tier:
// the state names the tier.
func Replay(p *Program, initial State, events []Event, inputs map[string]Value) (State, error) {
	if p != nil && p.tier == "" && initial.Tier != "" {
		tiered, err := p.SelectTier(initial.Tier)
		if err != nil {
			return initial, err
		}
		p = tiered
	}
	s, err := replayStrict(p, initial, events, inputs)
	if err != nil && isLegacyTrace(initial, events) {
		if legacyState, legacyErr := replayLegacy(p, initial, events, inputs); legacyErr == nil {
			return legacyState, nil
		}
	}
	return s, err
}

func replayStrict(p *Program, initial State, events []Event, inputs map[string]Value) (State, error) {
	s := initial
	for _, e := range events {
		next, _, err := Reduce(p, s, e, inputs)
		if err != nil {
			return s, fmt.Errorf("event %d: %w", e.Sequence, err)
		}
		s = next
	}
	return s, nil
}

func isLegacyTrace(initial State, events []Event) bool {
	if initial.DispatchSeq != 0 {
		return false
	}
	for _, e := range events {
		if strings.Contains(e.ActionID, ":dispatch:") || strings.HasPrefix(e.ActionID, "aid:") {
			return false
		}
	}
	return true
}

func replayLegacy(p *Program, initial State, events []Event, inputs map[string]Value) (State, error) {
	s := initial
	for _, e := range events {
		if s.DispatchSeq > 0 && e.ActionID != "" && e.ActionID == s.legacyActionID(p) {
			e.ActionID = s.ActionID(p)
		}
		next, _, err := Reduce(p, s, e, inputs)
		if err != nil {
			return s, fmt.Errorf("event %d: %w", e.Sequence, err)
		}
		s = next
	}
	s.DispatchSeq = 0
	return s, nil
}
