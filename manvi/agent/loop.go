// Package agent is the turn/step driver — the default agent loop.
//
// The flow, ported from the reference architecture:
//
//	turn/start
//	  assemble system prompt + tool schemas
//	  agent/pre-step waterfall        reject, or rewrite the messages entering
//	  step/start
//	    llm/request waterfall          last chance to shape the request
//	    provider stream -> chunks -> assistant/message
//	    tool calls, each through the tools pipeline
//	  step/end
//	  agent/turn-stopping serial       terminal checkpoint
//	turn/end
//
// Two properties are load-bearing and neither is optional.
//
// The history sent to a model is *always* projected from the session log, never
// accumulated in a local slice. That is what makes the model-visible-means-
// logged invariant enforceable: there is no code path that could build a
// request from anything else.
//
// And the loop terminates on evidence, not on the model saying it is finished.
// It stops when the provider reports no tool calls, when a step ceiling is hit,
// or when a turn-stopping listener says so.
package agent

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// PreStep is the waterfall that runs before a step is entered. A listener may
// rewrite the messages or reject the step entirely — compaction and steering
// both live here.
type PreStep struct {
	Ctx  context.Context
	Turn int
	Step int
	// Messages is a read-only projection view of the log's history. Listeners
	// may replace or reslice Messages, but must treat message blocks and byte
	// slices as read-only and copy-on-write before editing.
	Messages []llm.Message
	// Reject, when set, abandons the step without spending it.
	Reject error

	// prepared carries the wire-prepared history and drop metadata produced by
	// the loop's PreStep compaction stage so enterStep and assembleRequest can
	// reuse it without running PrepareHistoryFor a second time.
	prepared *preparedHistory
}

// LLMRequest is the waterfall wrapping request assembly.
type LLMRequest struct {
	Ctx     context.Context
	Request llm.Request
}

// TurnStopping is the serial terminal checkpoint: the last chance to say that a
// turn which looks finished is not.
//
// It is dispatched by pointer so a listener can answer rather than only object.
// The contract it replaced was "return an error to keep the turn open", and
// that shape could not work. The loop's response to the error was to take
// another step with the *same* history, so the model was re-asked a question it
// had already answered, with nothing added; a replayed fixture obligingly
// produced a second turn and the test passed, while a live model seeing an
// unchanged history has no reason to do anything but stop again. Riding that to
// the step ceiling is not a verification gate, it is a spin.
//
// So a listener that wants another step has to supply the reason, and the loop
// is what puts it in front of the model. That split is not stylistic: appending
// through the loop is what keeps model-visible-means-logged enforceable, and a
// listener holding the log could append something the model never saw.
//
// An error now means the listener itself failed. It does not keep the turn
// open — a check that could not run has not asked for anything — and it is
// never silent: the turn closes with Outcome.Sensor degraded.
// TurnStarting is published once, before the turn takes its first step and
// therefore before any tool has run.
//
// It exists so a listener can record what the working tree looked like before
// the agent touched it. Everything downstream that asks "what did this turn
// change" needs that state, and there is exactly one moment at which it can be
// read: a listener that waits for TurnStopping is reading the answer, not the
// question.
type TurnStarting struct {
	Turn int
}

// TurnEnded is published when Run returns, on every way out of a turn whose
// TurnStarting was published: a natural stop, an error from the provider or the
// log, a cancelled context, a listener's refusal and a panic. It is the end of
// the scope TurnStarting opens.
//
// It exists so a listener that started work at TurnStarting — the pre-turn
// baseline is recorded that way — can stop and collect it. Without it the work
// outlived any turn that failed before the terminal checkpoint, with its child
// processes still running after Run had returned. It is dispatched with a
// context that is never cancelled, because the turn's own may be the reason the
// turn ended, and a listener's errors are not the turn's: the turn is already
// over, and there is nobody left to hand one to.
type TurnEnded struct {
	Turn int
}

// ToolsDispatching is published before a response's tool calls run, once per
// response that carries any. It is the last point at which nothing the turn
// asked for has touched the world.
//
// It exists for a listener that started work at TurnStarting and let the turn
// go on without it. The pre-turn baseline is taken that way, so the first model
// request is not held behind it; the price is that the baseline must still be a
// photograph of the tree before any tool of the turn has run, and this is where
// that is enforced. A listener that returns an error ends the turn, as it does
// at TurnStarting: a listener that could not hold the line must not have its
// silence read as permission.
//
// PreStep cannot serve: it runs before a step's request, so the first tool call
// of a turn is dispatched before any PreStep that could wait for it. And the
// tool pipeline's own bus is not this one — it outlives the turn, where a
// listener here dies with the loop that registered it.
type ToolsDispatching struct {
	Turn  int
	Step  int
	Calls int
}

type TurnStopping struct {
	Turn     int
	Steps    int
	Response llm.Response

	// Mutated reports that at least one tool that can change the world ran
	// without error this turn. It is the progress tracker's definition, and it
	// is deliberately wider than Wrote: a command that touched the working tree
	// through the shell sets this and names no path.
	Mutated bool
	// Wrote names the repository-relative paths whose bytes this turn changed,
	// as reported by the handlers that changed them. This is what a lease-free
	// check runs against; `git diff` is not, because it also carries whatever
	// the operator had in the tree before the turn started.
	//
	// Bounded — see tools.MaxTrackedWrites — and WroteTruncated says when the bound bit.
	Wrote []string
	// WroteTruncated is true when more paths were written than are listed. A
	// checker that reads Wrote as the complete set would certify files it never
	// looked at, so the incompleteness travels with the list.
	WroteTruncated bool
	// UnenumeratedEffects reports that a tool changed the working tree without
	// naming what it changed — the shell, in practice.
	//
	// It is the difference between "nothing was written" and "something was
	// written and no handler could say what", which Wrote alone cannot express.
	// A turn that edits a.go natively and touches b.go through a command has a
	// one-entry Wrote list, and a checker reading only that list examines a.go
	// and certifies the turn. The end-of-turn check reads this to know its own
	// coverage is partial.
	UnenumeratedEffects bool
	// Truncated reports that the response ending this turn hit the output cap.
	// A cut-off answer is not a finished one, and a checkpoint that certified it
	// would be certifying a sentence that stops mid-word.
	Truncated bool
	// Empty reports that the ending response carried no answer and no tool
	// call.
	Empty bool

	// Final is true when this is the check's last look at the turn and it will
	// not be sent back: the step ceiling ended the turn with changes the last
	// verdict had not seen. A listener still records its verdict, and does not
	// set Inject — the loop ignores it, and composing it would spend a critic on
	// advice nobody receives.
	Final bool

	// Unexamined is set by a listener whose verdict was reached without looking
	// at the turn's changes — the cut-off answer, which is sent back before any
	// file is read. The verdict stands, but it is not the check the changes are
	// owed, so the loop keeps owing it: a turn that then ends some other way is
	// closed as degraded rather than as having been examined.
	Unexamined bool

	// Inject, when a listener sets it, is appended to the log as a message from
	// the harness and the turn takes another step. Bounded by
	// MaxCheckpointBounces per turn; past that the loop ignores it and closes,
	// recording BouncesExhausted rather than pretending the turn was clean.
	Inject string
	// Verdict is what the listener's check concluded, carried onto the outcome
	// so no face can render a failed check as a completed turn. A listener that
	// leaves it empty is treated as having run no check at all.
	Verdict SensorVerdict
	// Bounce is which attempt this is within the turn: zero the first time the
	// checkpoint fires, one after a single inject, and so on. A listener that
	// wants to escalate on the second look reads this rather than keeping its
	// own counter — a counter in a listener closure outlives the turn, and the
	// two faces disagree about how long a bus does.
	Bounce int
	// Circling is how many calls this turn were refused for repeating
	// themselves or for getting nowhere. It is the same evidence the loop
	// already escalates reasoning effort on, offered here so a listener can
	// escalate on it too rather than inventing a second definition of "stuck".
	//
	// Offered rather than acted on: what to do about a circling turn is a
	// policy question, and this package deliberately holds no policy.
	Circling int
}

// SensorVerdict is what an end-of-turn check concluded.
//
// Five values, not a boolean, and the distinction between a check that passed
// and the ones that did not is the whole point: a check that could not run, or
// was never reached, must never report what a check that ran and passed reports.
type SensorVerdict string

const (
	// SensorNone means no check was attempted, because none was registered.
	SensorNone SensorVerdict = ""
	// SensorSkipped means a check was registered and deliberately did not run —
	// a turn that changed nothing has nothing to verify.
	SensorSkipped SensorVerdict = "skipped"
	// SensorPassed means a check ran and found nothing blocking.
	SensorPassed SensorVerdict = "passed"
	// SensorFailed means a check ran and found something.
	SensorFailed SensorVerdict = "failed"
	// SensorDegraded means a check was owed and could not be completed. It is
	// never a pass.
	SensorDegraded SensorVerdict = "degraded"
	// SensorInterrupted means a check was registered and owed — the turn changed
	// something — but the turn ended before the terminal checkpoint reached it:
	// the step ceiling cut it off, or it was cancelled. It is not SensorNone,
	// which says no check existed; here one existed and never looked.
	SensorInterrupted SensorVerdict = "interrupted"
)

// MaxCheckpointBounces is how many times one turn may be sent back for another
// step by the terminal checkpoint.
//
// Two. The shape it is sized for is the one the bench produces: a check fails,
// the model is told what failed and fixes it, the check runs again. A third
// bounce has never been the difference between a fixed turn and a stuck one —
// a model that has been told twice and changed nothing is not going to be told
// into it — and every bounce is a full model call plus the steps it drags
// behind it. The alternative that was rejected is riding MaxSteps, which
// defaults to 500 and charges StallCost 3 for the steps a bounced turn tends to
// produce: the same dead end, discovered an hour later.
const MaxCheckpointBounces = 2

// Config drives one loop.
type Config struct {
	Provider llm.Provider
	Registry *llm.Registry
	Model    string
	// MaxMalformedRetries bounds consecutive steps that emit only malformed
	// tool calls (no valid tool calls). Zero uses DefaultMaxMalformedRetries.
	MaxMalformedRetries int
	// MaxMalformedTotal bounds total steps carrying malformed tool calls across
	// a single turn, protecting against intermittent malformed/no-op churn.
	// Zero uses DefaultMaxMalformedTotal.
	MaxMalformedTotal int
	// MaxStreamRetriesPerStep bounds how many times a single step retries after
	// a retryable mid-stream failure (such as TruncatedStream or ErrStalled).
	// Zero uses DefaultMaxStreamRetriesPerStep.
	MaxStreamRetriesPerStep int
	// MaxStreamRetriesPerTurn bounds total mid-stream retries across a single
	// turn. Zero uses DefaultMaxStreamRetriesPerTurn.
	MaxStreamRetriesPerTurn int
	// StreamRetryBaseDelay is the initial backoff before the first mid-stream
	// retry on a step. Zero uses DefaultStreamRetryBaseDelay.
	StreamRetryBaseDelay time.Duration
	// StreamRetryMaxDelay caps exponential backoff between mid-stream retries.
	// Zero uses DefaultStreamRetryMaxDelay.
	StreamRetryMaxDelay time.Duration
	// StreamRetryJitter is the jitter fraction in [0, 1] applied to mid-stream
	// retry delays. Zero uses DefaultStreamRetryJitter.
	StreamRetryJitter float64
	// Effort is the reasoning tier a turn *starts* at. It is not necessarily
	// the tier every request carries: see EffortCeiling.
	Effort string
	// EffortCeiling is how far the loop may raise Effort within one turn when
	// that turn is going in circles, expressed as a level on the model's own
	// ladder. Empty means it never raises it, which is what every run did
	// before this existed.
	//
	// Reasoning is not uniformly worth its price. Measured on this harness
	// against Qwen3.8-27B: the same "fix the binary-search bug" task passed at
	// effort low in 238s and 2,860 generated tokens, and failed with reasoning
	// off — a wrong fix, then 41 model round trips over 674s spent defending
	// it, ending on the step ceiling with the bug still there. On a mechanical
	// task (one literal replaced by a constant at 90 sites) reasoning cost 2.6x
	// the tokens and 1.8x the wall clock for an identical result: both variants
	// passed. One static tier cannot be right for both, and the harness cannot
	// tell which kind of task it has been handed by reading the prompt.
	//
	// What it can see is a turn that has stopped getting anywhere, which is
	// already tracked for other reasons — see the repeat ledger and
	// agent/progress.go. So the tier is raised on that evidence rather than
	// guessed from the request: mechanical work never trips it and stays cheap,
	// and work that is genuinely stuck buys more thinking exactly when the
	// cheap tier has been shown not to be enough.
	EffortCeiling string
	// EndOfTurnCheck declares that a terminal-checkpoint listener is attached
	// to this loop's bus and owes every turn that changed something a verdict.
	// The loop cannot count its own listeners, so the face that attached one
	// says so. With it set, no way of ending a turn that changed files may
	// leave without a recorded verdict: the step ceiling runs the check one
	// last time, and a turn that ended some other way — an error, a
	// cancellation — is closed as degraded, because a check that was owed and
	// did not run must never read as one that ran and passed. Left false for a
	// loop that is deliberately unchecked, a sub-agent's, whose changes come
	// back through the parent's own check.
	EndOfTurnCheck bool
	// SystemPrompt is the assembled prompt for this run.
	SystemPrompt string
	// MaxSteps bounds a turn. A ceiling in code, not a prompt instruction:
	// models delegate and retry readily, and an instruction is not a bound.
	//
	// It is spent per step, but not always one at a time. A step that produced
	// observable progress costs 1; a step that ran tool calls and changed
	// nothing observable costs StallCost — see agent/progress.go for what
	// "progress" means and why it is defined that way. Because no step costs
	// less than 1, MaxSteps is still a hard ceiling on the number of steps a
	// turn can take: the budget can be spent faster than one per step, never
	// extended. A turn that is getting somewhere gets the whole ceiling; a turn
	// going in circles reaches the end of it sooner.
	MaxSteps int
	// MaxTokens is passed through to the provider.
	MaxTokens int
	// ContextWindowOverride, when positive, explicitly sets the effective
	// runtime context window for this loop and refreshes any stale persisted
	// ceiling in session.Log for (Provider, Model).
	ContextWindowOverride int
	// ReadOnly offers only non-mutating tools, for search agents.
	ReadOnly bool
	// CoreToolsOnly omits tools marked Extended — task lifecycle, code graph,
	// sub-agent dispatch. It removes capability as well as tokens, so it is a
	// deliberate choice for a model that picks badly from a long list rather
	// than something to turn on for the saving alone.
	CoreToolsOnly bool
	// ChatOnly offers the model no tools. The native tool set is still
	// constructed, so Session, RepoReader, and Roles stay available; an empty
	// schema list is what stops the model from calling them. The zero value
	// leaves tools on.
	ChatOnly bool
	// AutoSummarize has a turn summarize the conversation when it has nearly
	// filled the window, before anything has to be dropped to make it fit (see
	// autoSummarize). It costs a request, so a face opts in; left false, a full
	// window is handled by shortening and eviction alone.
	AutoSummarize bool
	// AssertInvariant enables the model-visible-means-logged check before every
	// dispatch. Mirrors flags.LogModelVisibleAssert.
	AssertInvariant bool
	// Price, when set, prices one response's usage in nano-USD. Nil means the
	// model has no price table here, and every step is counted as unpriced.
	//
	// It is called once per step, not once per turn, because a price table can
	// switch rates on the size of a single request's prompt: two short requests
	// priced as their sum would be charged at the long-prompt rate.
	Price func(llm.Usage) (int64, error)
	// SessionID identifies this session for per-session spend circuit breakers
	// and live spend attribution. When empty, NewLoop assigns a unique ID.
	SessionID string
	// RepoPath is the repository path attributed to live spend records. When
	// empty, NewLoop falls back to the process working directory.
	RepoPath string
	// SpendConfigDir overrides the Waylode config directory holding
	// spend-breakers.json, spend-snapshot.json, and spend-live.jsonl.
	SpendConfigDir string
	// TaskID optionally attributes this turn's emitted usage events to a task.
	TaskID string
}

// RepeatLimit is the maximum number of times an identical tool call may run
// in one turn before being refused.
const RepeatLimit = 3

type repeatTracker struct {
	counts map[string]int
}

func newRepeatTracker() *repeatTracker {
	return &repeatTracker{counts: make(map[string]int)}
}

// RepeatTracker is the exported handle to repeatTracker so execution
// supervisors outside package agent share the exact same repeat-detection
// implementation.
type RepeatTracker = repeatTracker

// NewRepeatTracker constructs a fresh RepeatTracker for a turn.
func NewRepeatTracker() *RepeatTracker {
	return newRepeatTracker()
}

// Seen records a tool invocation and returns how many times this exact
// (name, args) pair has been observed in the current turn.
func (r *repeatTracker) Seen(name string, args []byte) int {
	return r.seen(name, args)
}

// Reset clears the repeat ledger for a new turn.
func (r *repeatTracker) Reset() {
	if r == nil {
		return
	}
	clear(r.counts)
}

func repeatKey(name string, args []byte) string {
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) > 0 {
		v := jsontext.Value(bytes.Clone(trimmed))
		if err := v.Canonicalize(jsontext.CanonicalizeRawInts(false)); err == nil {
			return name + ":" + string(v)
		}
	}
	return name + ":" + string(trimmed)
}

// count returns the current repeat count for (name, args) without mutating the
// ledger.
func (r *repeatTracker) count(name string, args []byte) int {
	if r == nil {
		return 0
	}
	return r.counts[repeatKey(name, args)]
}

func (r *repeatTracker) seen(name string, args []byte) int {
	if r == nil {
		return 1
	}
	key := repeatKey(name, args)
	r.counts[key]++
	return r.counts[key]
}

// resetExcept clears repeat counts for every call other than (name, args).
// Preserving the mutating call's own count stops an unchanged mutating call
// from clearing its own ledger and spinning forever.
func (r *repeatTracker) resetExcept(name string, args []byte) {
	if r == nil {
		return
	}
	keep := repeatKey(name, args)
	count, ok := r.counts[keep]
	clear(r.counts)
	if ok {
		r.counts[keep] = count
	}
}

// Loop is the default turn/step driver.
type Loop struct {
	cfg Config
	bus *bus.Bus
	log *session.Log
	// appendLog is an optional test hook overriding l.log.Append for fail-closed
	// persistence tests. Nil in production.
	appendLog func(session.Type, any) (session.Event, error)
	tools     *tools.Registry
	repeats   *repeatTracker
	// serialLookups counts consecutive steps that each made exactly one
	// batchable lookup, recorded as passive telemetry in session.Log. Per-turn state.
	serialLookups int
	// progress decides whether a step got anywhere. It is rebuilt per turn,
	// after tool registration, because it reads the registry to learn which
	// tools are allowed to mutate.
	progress *progressTracker
	// containerBreaker tracks consecutive container failures per turn and
	// trips after NoProgressLimit failures to steer the model to direct lookups.
	containerBreaker *containerBreaker
	// spent is what the open step has cost, written to its step/end. Reset when
	// a step opens and when it closes.
	spent session.StepEndData
	// effortPlan is the ladder this loop may climb when a turn goes in
	// circles, resolved once against the model's declared levels.
	effortPlan EffortPlan
	// overflowed records that compaction could not make history fit. Set by
	// the compaction path, copied onto the Outcome at turn end. Reset per turn
	// alongside the other per-turn state.
	overflowed bool
	// unchecked is true from a mutation until a checkpoint has recorded a
	// verdict after it: the difference between "the check ran on this turn's
	// changes" and "the check ran on an earlier state of the tree". Reset at
	// the start of each Run.
	unchecked bool
	// effort is the tier the *next* request will carry. It is per-turn state,
	// reset by Run: a turn that had to think harder says nothing about the next
	// one, for the same reason the repeat ledger and the progress tracker do
	// not survive a turn either.
	effort string
	// turnCoreToolsOnly is a turn-scoped, one-shot fallback enabled by
	// malformedController when repeated malformed calls indicate the full tool
	// surface is overwhelming the model. Reset at the start of each Run so a
	// fallback on one turn never silently narrows later turns. Atomic because
	// Loop.Draft may inspect schemas concurrently with Loop.Run.
	turnCoreToolsOnly atomic.Bool
	// turnPinnedTools holds sorted tool names pinned for the remainder of the
	// current turn when malformed-call recovery narrows to core tools, so
	// actively retried extended tools stay offered during retry. Reset at the
	// start of each Run alongside turnCoreToolsOnly. Atomic because
	// Loop.Draft may inspect schemas concurrently with Loop.Run.
	turnPinnedTools atomic.Pointer[[]string]
	// calib corrects the token estimator against the counts the server
	// reports, so the budget converges on the tokenizer's answer instead of a
	// heuristic's.
	calib Calibrator
	// effectiveWindow is a discovered or overridden runtime context ceiling for
	// (cfg.Provider, cfg.Model), kept separate from calib.ratio so successful
	// steps calling calib.Observe never decay a learned runtime window limit.
	effectiveWindow int
	// effectiveWindowAuthoritative is true when effectiveWindow came from a
	// fresh server capability probe or explicit operator override, allowing it
	// to raise the budget above a stale persisted ceiling or fallback default.
	effectiveWindowAuthoritative bool
	// lastEstimate is what the harness thought the request it just sent would
	// cost, held so the server's reply can be compared against it.
	lastEstimate int
	// tokenCache memoizes raw token counts for system prompt, tool schemas,
	// images, and unchanged message prefixes across steps.
	tokenCache TokenCache
	// wireTokenCache memoizes raw token counts for lowered, coalesced wire
	// requests when RequiresTextOnlyToolHistory is true so streamResponse does
	// not thrash tokenCache's un-lowered compaction prefix entries.
	wireTokenCache TokenCache
	// turnOpen and stepOpen record that the log holds a turn/start or
	// step/start with no matching end yet. Run's deferred closer reads them so
	// every exit, including a failing one, leaves the log balanced.
	turnOpen, stepOpen bool
	// openCalls are the tool calls of the response in flight that no tool
	// result in the log answers yet, in the order the response made them. A
	// call joins when its response is logged and leaves when its result is. It
	// is empty on every normal path; it is what an abnormal exit has to answer.
	openCalls []llm.CallID
	// announced is the turn whose TurnStarting has been published and whose
	// TurnEnded has not, zero when there is none. Run's deferred closer reads
	// it, so the pair is balanced on every exit however early the turn failed.
	announced int
	// offered is the names of the tools the current step's request carried: the
	// set assembleRequest sent to the provider, after every waterfall had its
	// say, and nothing else. runCall refuses a call outside it. It is rebuilt
	// every step, because the set can change between steps (a tool activated
	// mid-turn is offered from the next request), and it is never widened by
	// anything a response says. The one widening is what the registry itself
	// activated while this response's calls ran: see allows. Nil before the
	// first request, which refuses every call, so a call can never run against
	// a set nobody sent.
	offered map[string]struct{}
	// candidates is the names the loop's own filters (chat-only, read-only,
	// core-only, dynamic activation) selected when the step's request was
	// assembled, before any waterfall. A name in it but not in offered was
	// withheld by a listener and stays refused; a name in neither that the same
	// filters select later became active during the response.
	candidates map[string]struct{}
	// wire is the conversation's wire frame as the turn settled it, empty on a
	// provider whose thinking is not bound to the history. See wireframe.go.
	wire session.WireState
	// sessionID and repoPath attribute live spend records and scope per-session
	// circuit breakers.
	sessionID   string
	repoPath    string
	currentTurn int
	// prompt is what the current turn was asked, and promptSeq the event that
	// recorded it: a summary made mid-turn quotes it.
	prompt    llm.Message
	promptSeq int
	// autoSummaryOff stops autoSummarize for the rest of the turn, once a
	// summary could not be used. Each attempt is a paid request.
	autoSummaryOff bool
	// summarizing is set while the request that asks for a summary is prepared.
	summarizing bool
	// pendingShown holds Result.OnShown callbacks from tool results recorded in
	// the preceding step that have not yet been shown to the model. Compaction
	// drops any entry whose result it shortens before the model sees it; step
	// commits the rest once the request containing them has been sent.
	pendingShown []pendingShown
	// prepareHistoryFor overrides llm.PrepareHistoryFor in unit tests to
	// instrument invocation counts without affecting production behavior.
	prepareHistoryFor func([]llm.Message, llm.Provider, string) ([]llm.Message, []llm.Drop)
	// batchWaitCap overrides the package batchWaitCap in unit tests, so a
	// test can reach the cap without waiting minutes. Zero in production.
	batchWaitCap time.Duration
	// streamRetrySleep and streamRetryRand override backoff sleep and jitter
	// draws in unit tests. Nil in production.
	streamRetrySleep func(context.Context, time.Duration) error
	streamRetryRand  func() float64
}

type preparedHistory struct {
	messages       []llm.Message
	staleDrops     []session.StaleDrop
	drops          []llm.Drop
	replay         llm.ReplayHistory
	customPrepared bool
}

type pendingShown struct {
	callID llm.CallID
	seq    int
	fn     func()
}

// NewLoop builds a driver.
func NewLoop(cfg Config, b *bus.Bus, log *session.Log, registry *tools.Registry) (*Loop, error) {
	return NewLoopContext(context.Background(), cfg, b, log, registry)
}

// NewLoopContext builds a driver while honouring ctx for startup capability
// checks and runtime context probing.
func NewLoopContext(ctx context.Context, cfg Config, b *bus.Bus, log *session.Log, registry *tools.Registry) (*Loop, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if b == nil {
		return nil, errors.New("agent: no bus")
	}
	if cfg.Provider == nil {
		return nil, errors.New("agent: no provider")
	}
	if cfg.Model == "" {
		return nil, errors.New("agent: no model")
	}
	if cfg.MaxSteps <= 0 {
		return nil, errors.New("agent: MaxSteps must be positive; an unbounded turn is not a turn")
	}
	if cfg.MaxMalformedRetries < 0 {
		return nil, errors.New("agent: MaxMalformedRetries must not be negative")
	}
	if cfg.MaxMalformedRetries == 0 {
		cfg.MaxMalformedRetries = DefaultMaxMalformedRetries
	}
	if cfg.MaxMalformedTotal < 0 {
		return nil, errors.New("agent: MaxMalformedTotal must not be negative")
	}
	if cfg.MaxMalformedTotal == 0 {
		cfg.MaxMalformedTotal = DefaultMaxMalformedTotal
	}
	if cfg.MaxStreamRetriesPerStep < 0 {
		return nil, errors.New("agent: MaxStreamRetriesPerStep must not be negative")
	}
	if cfg.MaxStreamRetriesPerStep == 0 {
		cfg.MaxStreamRetriesPerStep = DefaultMaxStreamRetriesPerStep
	}
	if cfg.MaxStreamRetriesPerTurn < 0 {
		return nil, errors.New("agent: MaxStreamRetriesPerTurn must not be negative")
	}
	if cfg.MaxStreamRetriesPerTurn == 0 {
		cfg.MaxStreamRetriesPerTurn = DefaultMaxStreamRetriesPerTurn
	}
	if cfg.StreamRetryBaseDelay < 0 {
		return nil, errors.New("agent: StreamRetryBaseDelay must not be negative")
	}
	if cfg.StreamRetryBaseDelay == 0 {
		cfg.StreamRetryBaseDelay = DefaultStreamRetryBaseDelay
	}
	if cfg.StreamRetryMaxDelay < 0 {
		return nil, errors.New("agent: StreamRetryMaxDelay must not be negative")
	}
	if cfg.StreamRetryMaxDelay == 0 {
		cfg.StreamRetryMaxDelay = DefaultStreamRetryMaxDelay
	}
	if math.IsNaN(cfg.StreamRetryJitter) || cfg.StreamRetryJitter < 0 || cfg.StreamRetryJitter > 1 {
		return nil, errors.New("agent: StreamRetryJitter must be in [0, 1]")
	}
	if cfg.StreamRetryJitter == 0 {
		cfg.StreamRetryJitter = DefaultStreamRetryJitter
	}

	plan, err := planEffort(ctx, cfg)
	if err != nil {
		return nil, err
	}

	sid := strings.TrimSpace(cfg.SessionID)
	if sid == "" {
		sid = nextManviSessionID()
	}
	repoPath := strings.TrimSpace(cfg.RepoPath)
	if repoPath == "" {
		if cwd, cerr := os.Getwd(); cerr == nil {
			repoPath = cwd
		}
	}

	l := &Loop{
		cfg: cfg, bus: b, log: log, tools: registry,
		repeats:          newRepeatTracker(),
		containerBreaker: newContainerBreaker(),
		effortPlan:       plan,
		effort:           cfg.Effort, // openingEffort, before the Loop exists
		sessionID:        sid,
		repoPath:         repoPath,
	}

	var persistedWindow int
	if log != nil {
		samples, err := log.CalibrationSamples(cfg.Provider.Name(), cfg.Model)
		if err != nil {
			return nil, fmt.Errorf("agent: reading calibration samples: %w", err)
		}
		for _, sample := range samples {
			l.calib.Observe(sample.Estimated, sample.Actual)
		}
		discovered, ok, err := log.EffectiveContextWindow(cfg.Provider.Name(), cfg.Model)
		if err != nil {
			return nil, fmt.Errorf("agent: reading effective context window: %w", err)
		}
		if ok && discovered.ContextWindow > 0 {
			persistedWindow = discovered.ContextWindow
			l.effectiveWindow = discovered.ContextWindow
			l.effectiveWindowAuthoritative = discovered.Source == "probe" || discovered.Source == "override"
		}
	}

	if cfg.ContextWindowOverride > 0 {
		l.effectiveWindow = cfg.ContextWindowOverride
		l.effectiveWindowAuthoritative = true
		if log != nil && cfg.ContextWindowOverride != persistedWindow {
			if _, err := l.appendEvent(session.ContextWindowDiscovered, session.ContextWindowData{
				Provider:      cfg.Provider.Name(),
				Model:         cfg.Model,
				ContextWindow: cfg.ContextWindowOverride,
				Source:        "override",
			}); err != nil {
				return nil, fmt.Errorf("agent: recording context window override: %w", err)
			}
		}
	} else if prober, ok := cfg.Provider.(llm.RuntimeContextProber); ok {
		if ctx.Err() == nil {
			probeCtx, cancel := context.WithTimeout(ctx, runtimeContextProbeTimeout)
			probedWindow, probed := prober.ProbeRuntimeContext(probeCtx, cfg.Model)
			cancel()
			if probed && probedWindow > 0 {
				l.effectiveWindow = probedWindow
				l.effectiveWindowAuthoritative = true
				if log != nil && probedWindow != persistedWindow {
					if _, err := l.appendEvent(session.ContextWindowDiscovered, session.ContextWindowData{
						Provider:      cfg.Provider.Name(),
						Model:         cfg.Model,
						ContextWindow: probedWindow,
						Source:        "probe",
					}); err != nil {
						return nil, fmt.Errorf("agent: recording probed context window: %w", err)
					}
				}
			}
		}
	}

	if registry != nil && log != nil {
		if cv := registry.ClaimVerifier(); cv != nil {
			cv.SetTelemetrySink(func(rep tools.ClaimVerifyReport) {
				// Strictly advisory: append to session log so ui.Project emits
				// a wire-only ui.KindDiagnostic event without affecting model
				// history or blocking verification verdicts.
				rep.AdvisoryOnly = true
				_, _ = log.Append(session.ClaimVerifyReport, rep)
			})
		}
	}

	// Compaction runs in the pre-step waterfall, but it does not rewrite the
	// messages travelling through it. It appends to the log and re-derives, so
	// what the model receives is what the log says — see agent/compaction.go
	// for why that is load-bearing rather than tidy.
	if b != nil {
		if _, err := bus.OnWaterfall(b, func(e PreStep, next bus.Next[PreStep]) PreStep {
			if e.Ctx != nil && e.Ctx.Err() != nil {
				e.Reject = e.Ctx.Err()
				return next(e)
			}
			prep, _, err := l.compactPrepared(e.Ctx, e.Messages)
			if err != nil {
				e.Reject = err
				return next(e)
			}
			e.Messages = prep.messages
			e.prepared = &prep
			return next(e)
		}); err != nil {
			// A compaction stage that failed to register is a turn that will
			// overflow its window with nothing standing in the way — and no
			// error anywhere saying why. Registration is construction work;
			// it fails loudly here or not at all.
			return nil, fmt.Errorf("agent: registering compaction: %w", err)
		}
	}

	return l, nil
}

const runtimeContextProbeTimeout = 1500 * time.Millisecond

// SetModel updates the model name used on subsequent turns. Callers must invoke
// this only between turns when Run is not active.
func (l *Loop) SetModel(model string) {
	if l == nil {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	l.cfg.Model = model
}

// Budget reports what this loop has to fit inside.
//
// A capability that does not state a context window is a gap in what the
// adapter could discover, not a licence to guess large: the fallback is small
// enough that being wrong costs an early compaction rather than a request the
// server truncates mid-turn.
func (l *Loop) Budget() Budget {
	return l.budgetFor(context.Background())
}

func (l *Loop) budgetFor(ctx context.Context) Budget {
	const fallbackWindow = 32768
	const fallbackOutput = 8192
	// Chat-template scaffolding, tool-call framing and the generation prompt
	// are not modelled token for token; this covers them.
	const templateOverhead = 2048

	cap, ok := llm.CapabilityFor(ctx, l.cfg.Provider, l.cfg.Model)
	window := fallbackWindow
	if ok && cap.ContextWindow > 0 {
		window = cap.ContextWindow
	}
	if l.effectiveWindow > 0 && (l.effectiveWindowAuthoritative || l.effectiveWindow < window) {
		window = l.effectiveWindow
	}
	reserved := l.effectiveMaxTokensFor(ctx)
	if reserved <= 0 {
		reserved = fallbackOutput
	}
	// A reservation at or above the window leaves nothing for history, and the
	// arithmetic would clamp to the floor without ever saying why. Hold back
	// half the window at most.
	if reserved > window/2 {
		reserved = window / 2
	}
	// window/8 is a design constant, not a measurement: it makes the overhead
	// reach templateOverhead exactly at a 16384-token window (16384 / 8 =
	// 2048), so every window from 16K up keeps the fixed 2048, and a smaller
	// window gives up an eighth of itself instead of a fixed 2048 that would
	// eat half of a 4K window before history gets any of it.
	overhead := templateOverhead
	if scaled := window / 8; scaled < overhead {
		overhead = scaled
	}
	return Budget{ContextWindow: window, ReservedOutput: reserved, Overhead: overhead}
}

const (
	// minToolResultCapBytes is the floor below which a single tool result is
	// never capped on standard context windows (threshold >= minThreshold).
	minToolResultCapBytes = 4 << 10
	// minSmallToolResultCapBytes is the safety floor for small context windows
	// (threshold < minThreshold) so a single tool result scales down with the
	// prompt budget instead of overflowing the next turn. 512 bytes and the
	// threshold/2 scaling in toolResultCapBytesFor are design constants, not
	// measurements: at the conservative toolResultBytesPerToken of 3, half a
	// threshold in bytes is about a sixth of it in tokens, so one capped
	// result cannot take over the prompt budget; 512 bytes keeps an error
	// message or a short listing readable on the smallest window.
	minSmallToolResultCapBytes = 512
	// baseToolResultCapCeiling is the ceiling for a 32K context window; larger
	// windows scale up to maxToolResultCapBytes.
	baseToolResultCapCeiling = 64 << 10
	// maxToolResultCapBytes is the global upper bound on a single tool result.
	maxToolResultCapBytes = 256 << 10
	// toolResultCapFraction is the share of remaining threshold tokens that a
	// single tool result may consume.
	toolResultCapFraction = 0.35
	// toolResultBytesPerToken is a conservative bytes-per-estimated-token
	// factor for code and JSON tool outputs.
	toolResultBytesPerToken = 3.0
)

// toolResultCapBytes computes the per-result byte cap from the loop's context
// budget, static prompt and tool schemas, and tokenizer calibration ratio.
func (l *Loop) toolResultCapBytes() int {
	return l.toolResultCapBytesFor(context.Background())
}

func (l *Loop) toolResultCapBytesFor(ctx context.Context) int {
	budget := l.budgetFor(ctx)
	threshold := budget.Threshold()
	staticTokens := l.tokenCache.SystemTokens(l.cfg.SystemPrompt) + l.tokenCache.ToolTokens(l.wireSchemas(ctx))
	remainingTokens := threshold - l.calib.Calibrated(staticTokens)
	if remainingTokens < 0 {
		remainingTokens = 0
	}

	ratio := l.calib.Ratio()
	capTokens := float64(remainingTokens) * toolResultCapFraction
	capBytes := int((capTokens / ratio) * toolResultBytesPerToken)

	window := budget.ContextWindow
	if window > maxThreshold {
		window = maxThreshold
	}
	ceiling := max(baseToolResultCapCeiling, window*2)
	if ceiling > maxToolResultCapBytes {
		ceiling = maxToolResultCapBytes
	}

	floorBytes := minToolResultCapBytes
	if threshold < minThreshold {
		floorBytes = max(minSmallToolResultCapBytes, threshold/2)
		if floorBytes > minToolResultCapBytes {
			floorBytes = minToolResultCapBytes
		}
	}
	if capBytes < floorBytes {
		return floorBytes
	}
	if capBytes > ceiling {
		return ceiling
	}
	return capBytes
}

// compact plans, records and re-derives. It returns the history to send.
//
// On a provider that binds thinking to the history before it, a request that
// offers tools is shrunk by the server, so this skips client-side edits while
// EstimateAfterServerClearingFor fits within budget.Threshold() (preserving
// ephemeral prompt caches and signed thinking). When even maximum server-side
// clearing cannot fit under budget, it falls through into client-side Tier 1,
// 2, and 3 compaction and eviction, and prepareHistoryContext strips any
// invalidated signed thinking blocks via log.StripStale.
//
// A request on such a provider that offers no tools gets no server-side
// clearing, so it is compacted proactively only at a turn boundary: never while
// the last message is a tool result, unless forced reactively after an HTTP 400
// context-length refusal in recoverFromOverflow.
func (l *Loop) compact(messages []llm.Message) ([]llm.Message, error) {
	_, changed, err := l.compactPrepared(context.Background(), messages)
	if err != nil {
		return nil, err
	}
	if !changed {
		return messages, nil
	}
	return l.log.DeriveMessagesView()
}

func (l *Loop) compactPrepared(ctx context.Context, messages []llm.Message) (preparedHistory, bool, error) {
	return l.compactPreparedWithMode(ctx, messages, false)
}

func (l *Loop) compactPreparedWithMode(ctx context.Context, messages []llm.Message, forceClientSide bool) (preparedHistory, bool, error) {
	schemas := l.wireSchemas(ctx)
	var cachedPrep preparedHistory
	hasCachedPrep := false
	if !forceClientSide {
		if ServerSideClearing(l.cfg.Provider, schemas) {
			prep, err := l.prepareHistoryContext(ctx, messages)
			if err != nil {
				return preparedHistory{}, false, err
			}
			if err := ctx.Err(); err != nil {
				return preparedHistory{}, false, err
			}
			fits, err := l.fitsAfterServerClearing(ctx, prep.messages, schemas)
			if err != nil {
				return preparedHistory{}, false, err
			}
			if fits {
				return prep, false, nil
			}
			cachedPrep = prep
			hasCachedPrep = true
		} else if ServerSideEditing(l.cfg.Provider) && !AtTurnBoundary(messages) {
			prep, err := l.prepareHistoryContext(ctx, messages)
			if err != nil {
				return preparedHistory{}, false, err
			}
			if err := ctx.Err(); err != nil {
				return preparedHistory{}, false, err
			}
			return prep, false, nil
		}
	}
	// The ledger of what is already compacted is read from the log, not held
	// on the Loop. A Loop lasts one turn; the log lasts the session, and a
	// per-turn ledger silently re-compacts everything from the previous turn.
	// See session.Log.CompactedCalls for what that costs.
	// A compaction names a result by its place among the results sharing a call
	// id, and the log resolves that to a sequence by its own count. So the
	// planner must count over the history the log holds. The messages handed in
	// are that history unless an earlier stage of the waterfall dropped or
	// rewrote part of it, and a plan over a truncated history would name the
	// wrong result of a reused id. The result of this function is the log's
	// projection whenever it compacts anyway, so in that case plan over the
	// projection: the owner is the log, not the stage that changed the messages.
	holds, err := l.log.HoldsResults(messages)
	if err != nil {
		return preparedHistory{}, false, err
	}
	plannedRaw := messages
	if !holds {
		if plannedRaw, err = l.log.DeriveMessagesView(); err != nil {
			return preparedHistory{}, false, err
		}
	}
	var planned preparedHistory
	if hasCachedPrep && holds {
		planned = cachedPrep
	} else {
		planned, err = l.prepareHistoryContext(ctx, plannedRaw)
		if err != nil {
			return preparedHistory{}, false, err
		}
		if err := ctx.Err(); err != nil {
			return preparedHistory{}, false, err
		}
	}

	budget := l.budgetFor(ctx)
	if err := ctx.Err(); err != nil {
		return preparedHistory{}, false, err
	}
	target, err := l.budgetTarget(ctx, schemas)
	if err != nil {
		return preparedHistory{}, false, err
	}
	plan, err := l.planShortening(planned.messages, schemas, budget, target)
	if err != nil {
		return preparedHistory{}, false, err
	}
	changed := false
	if !plan.Empty() {
		// Apply writes a ToolResultCompacted event per step, which *is* the ledger:
		// the next call reads it back through CompactedCalls. There is deliberately
		// no second copy held on the Loop — that copy was the bug, because it did
		// not survive the turn boundary the log does.
		if err := plan.Apply(l.log); err != nil {
			return preparedHistory{}, false, err
		}
		if len(l.pendingShown) > 0 {
			l.dropCompactedShown(plan)
		}
		changed = true
	}

	// Tier 3 (durable exchange eviction): when Tier 1 and Tier 2 still leave
	// history above budget.Threshold(), evict the oldest complete exchanges
	// via a durable HistoryEvicted event before re-deriving.
	//
	// Not for a request that asks for a summary and has room as it is: that
	// would drop exchanges the summary is about to stand for.
	if plan.Insufficient && l.summarizing && plan.After <= budget.ContextWindow-budget.Overhead-minSummaryRoom {
		plan.Insufficient = false
	}
	if plan.Insufficient {
		spans, err := l.log.DeriveMessageSpans()
		if err != nil {
			return preparedHistory{}, false, err
		}
		if len(spans) > 0 {
			evPlan := planEvictionFor(spans, l.cfg.SystemPrompt, schemas, budget, &l.calib, target, &l.tokenCache)
			if !evPlan.Empty() {
				if err := evPlan.Apply(l.log); err != nil {
					return preparedHistory{}, false, err
				}
				if len(l.pendingShown) > 0 {
					l.dropEvictedShown(evPlan)
				}
				changed = true
				plan.After = evPlan.After
				plan.Insufficient = evPlan.Insufficient
			}
		}
	}

	if !forceClientSide && plan.Insufficient {
		if err := l.reportOverflow(ctx, plan); err != nil {
			return preparedHistory{}, false, err
		}
	}

	if !changed {
		if !holds {
			prep, err := l.prepareHistoryContext(ctx, messages)
			if err != nil {
				return preparedHistory{}, false, err
			}
			return prep, false, nil
		}
		return planned, false, nil
	}

	// Re-derive rather than patching in place. The projection is the only
	// thing that decides what a compaction or eviction means, and reading it
	// back here is what guarantees the request and the log cannot disagree.
	derived, err := l.log.DeriveMessagesView()
	if err != nil {
		return preparedHistory{}, true, err
	}
	prep, err := l.prepareHistoryContext(ctx, derived)
	return prep, true, err
}

// recoverFromOverflow updates the loop's effective runtime context ceiling
// after a server context-length refusal (parsing an explicit limit from the
// error body when available or inferring a safe ceiling below the failed
// calibrated estimate), persists it to session.Log, and runs emergency tiered
// client-side compaction once — including as a reactive fallback on
// ServerSideClearing and mid-round ServerSideEditing turns, where
// prepareHistoryContext strips invalidated signed thinking blocks before retry.
func (l *Loop) recoverFromOverflow(ctx context.Context, messages []llm.Message, overflowErr error) (preparedHistory, bool, error) {
	currentWindow := l.budgetFor(ctx).ContextWindow
	if err := ctx.Err(); err != nil {
		return preparedHistory{}, false, err
	}
	failedEst := l.calib.Calibrated(l.lastEstimate)

	var nextCeiling int
	var source string
	parsedLimit, hasParsedLimit := parseContextLimitFromError(overflowErr)
	if hasParsedLimit && parsedLimit > 0 {
		nextCeiling = parsedLimit
		if currentWindow > 0 && nextCeiling > currentWindow {
			nextCeiling = currentWindow
		}
		source = "overflow_parsed"
	} else {
		if failedEst > 0 {
			nextCeiling = int(float64(failedEst) * 0.85)
		}
		if currentWindow > 0 && (nextCeiling <= 0 || nextCeiling >= currentWindow) {
			nextCeiling = int(float64(currentWindow) * 0.85)
		}
		if nextCeiling < minSmallThreshold {
			nextCeiling = minSmallThreshold
		}
		source = "overflow_inferred"
	}

	if nextCeiling > 0 && (l.effectiveWindow <= 0 || nextCeiling < l.effectiveWindow) {
		l.effectiveWindow = nextCeiling
		l.effectiveWindowAuthoritative = false
		if l.log != nil {
			if _, err := l.appendEvent(session.ContextWindowDiscovered, session.ContextWindowData{
				Provider:      l.cfg.Provider.Name(),
				Model:         l.cfg.Model,
				ContextWindow: nextCeiling,
				Source:        source,
			}); err != nil {
				return preparedHistory{}, false, err
			}
		}
	}

	newThreshold := l.budgetFor(ctx).Threshold()
	if !hasParsedLimit || l.calib.Calibrated(l.lastEstimate) <= newThreshold {
		l.calib.Tighten(l.lastEstimate, newThreshold)
	}
	return l.compactPreparedWithMode(ctx, messages, true)
}

// prepareHistory runs the wire-shaping history filters once: stripping stale
// signed reasoning on server-side-editing providers (see
// session.StripStaleReasoning), removing mid-conversation system notices when
// the target does not freeze frames, and stripping non-replayable
// provider-private state via llm.PrepareHistoryFor.
//
// It does not write to the log; assembleRequest commits staleDrops and drops
// once per step via recordPreparedDrops from the final prepared slice.
func (l *Loop) prepareHistory(messages []llm.Message) (preparedHistory, error) {
	return l.prepareHistoryContext(context.Background(), messages)
}

func (l *Loop) prepareHistoryContext(ctx context.Context, messages []llm.Message) (preparedHistory, error) {
	// A log written by a build that compacted client-side still holds edits,
	// and the projection replays them. Where thinking is bound to the history
	// that is a 400 on every block signed behind an edit, so those blocks go
	// before anything else looks at the history (see session.StripStaleReasoning).
	// Settle the wire frame first when it has not yet opened (for example when
	// openTurn deferred a pre-frame log mid tool round until the new user
	// message landed), so StripStale sees any frame boundary it records.
	if l.wire.Frame == nil && l.freezes(ctx) {
		if err := l.settleFrame(ctx); err != nil {
			return preparedHistory{}, err
		}
	}
	var staleDrops []session.StaleDrop
	if ServerSideEditing(l.cfg.Provider) {
		stripped, drops, err := l.log.StripStale(messages)
		if err != nil {
			return preparedHistory{}, err
		}
		messages = stripped
		staleDrops = drops
	}

	// A conversation that moved to a target without mid-conversation system
	// messages still holds the notices an earlier target was sent. Those are
	// addressed to the provider that took them, and a target that cannot carry
	// one gets the history without it.
	if !l.freezes(ctx) {
		messages = withoutSystemMessages(messages)
	}

	// Stage 1 (replay filtering): provider-private state that this target
	// cannot replay is stripped here while ToolCallBlock and ToolResultBlock
	// entries remain structured for compaction planning and pre-send checks.
	// Late wire tool-block lowering runs in assembleRequest right before
	// recording drops and serialization. Cross-provider handoff is explicitly
	// lossy.
	if l.prepareHistoryFor != nil {
		prepared, drops := l.prepareHistoryFor(messages, l.cfg.Provider, l.cfg.Model)
		return preparedHistory{
			messages:       prepared,
			staleDrops:     staleDrops,
			drops:          drops,
			customPrepared: true,
		}, nil
	}
	replay := llm.FilterReplayHistoryFor(messages, l.cfg.Provider, l.cfg.Model)
	return preparedHistory{
		messages:   replay.Messages,
		staleDrops: staleDrops,
		drops:      replay.Drops,
		replay:     replay,
	}, nil
}

// recordPreparedDrops appends stale-reasoning and provenance drop records for
// the step's final prepared history slice.
func (l *Loop) recordPreparedDrops(p preparedHistory) error {
	if ServerSideEditing(l.cfg.Provider) {
		if err := l.log.RecordStale(p.staleDrops, l.cfg.Provider.Name(), l.cfg.Model); err != nil {
			return err
		}
	}
	return l.log.RecordProvenanceDrops(p.drops)
}

func sameMessageSlice(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	return &a[0] == &b[0]
}

// dropCompactedShown removes pending OnShown callbacks for any tool result
// shortened by plan before the model ever saw it.
func (l *Loop) dropCompactedShown(plan CompactionPlan) {
	var keys []llm.ResultKey
	byCallID := make(map[llm.CallID]struct{})
	for _, step := range plan.Steps {
		if step.Occurrence > 0 {
			keys = append(keys, llm.ResultKey{ID: step.ToolCallID, Occurrence: step.Occurrence})
		} else {
			byCallID[step.ToolCallID] = struct{}{}
		}
	}
	bySeq := make(map[int]struct{}, len(keys))
	if len(keys) > 0 {
		seqs, err := l.log.ResultSeqs(keys)
		if err != nil {
			// Fail closed: if we cannot confirm which results were compacted,
			// do not commit any pending read marks.
			l.pendingShown = nil
			return
		}
		for _, seq := range seqs {
			bySeq[seq] = struct{}{}
		}
	}
	kept := l.pendingShown[:0]
	for _, p := range l.pendingShown {
		if _, dropped := bySeq[p.seq]; dropped {
			continue
		}
		if _, dropped := byCallID[p.callID]; dropped {
			continue
		}
		kept = append(kept, p)
	}
	l.pendingShown = kept
}

// dropEvictedShown removes pending OnShown callbacks for any tool result
// omitted by a Tier 3 eviction before the model ever saw it.
func (l *Loop) dropEvictedShown(plan EvictionPlan) {
	kept := l.pendingShown[:0]
	for _, p := range l.pendingShown {
		evicted := false
		for _, ev := range plan.Evictions {
			if p.seq >= ev.FromSeq && p.seq <= ev.ThroughSeq {
				evicted = true
				break
			}
		}
		if !evicted {
			kept = append(kept, p)
		}
	}
	l.pendingShown = kept
}

// commitPendingShown invokes deferred OnShown callbacks for tool results that
// reached the model uncompacted and clears the pending list.
func (l *Loop) commitPendingShown() {
	if len(l.pendingShown) == 0 {
		return
	}
	pending := l.pendingShown
	l.pendingShown = nil
	for _, p := range pending {
		p.fn()
	}
}

// planShortening plans Tier 1 and Tier 2 over messages, reading what is already
// shortened from the log. It changes nothing.
func (l *Loop) planShortening(messages []llm.Message, schemas []llm.ToolSchema, budget Budget, target CompactionTarget) (CompactionPlan, error) {
	already, err := l.log.CompactedCalls()
	if err != nil {
		return CompactionPlan{}, err
	}
	done, err := l.log.CompactedResults()
	if err != nil {
		return CompactionPlan{}, err
	}
	return l.tokenCache.PlanCompactionFor(messages, l.cfg.SystemPrompt, schemas, budget, already, &l.calib, target, done...), nil
}

// budgetTarget is what this loop's history is counted for when it is held
// against the budget.
func (l *Loop) budgetTarget(ctx context.Context, schemas []llm.ToolSchema) (CompactionTarget, error) {
	textOnlyTools := llm.RequiresTextOnlyToolHistoryForRequest(ctx, l.cfg.Provider, llm.Request{
		Model: l.cfg.Model,
		Tools: schemas,
	})
	return CompactionTarget{
		Provider:            l.cfg.Provider,
		Model:               l.cfg.Model,
		TextOnlyToolHistory: textOnlyTools,
	}, ctx.Err()
}

// fitsAfterServerClearing reports whether the prepared history fits within the
// loop's budget either as-is or after maximum server-side tool-result clearing
// (clearing all but the most recent serverKeepToolUses tool results). When it
// returns false, compactPrepared falls through into client-side compaction and
// eviction rather than sending an oversized request.
func (l *Loop) fitsAfterServerClearing(ctx context.Context, prepared []llm.Message, schemas []llm.ToolSchema) (bool, error) {
	budget := l.budgetFor(ctx)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	target, err := l.budgetTarget(ctx, schemas)
	if err != nil {
		return false, err
	}
	threshold := budget.Threshold()
	if l.calib.Calibrated(l.tokenCache.CountRequestTokensFor(l.cfg.SystemPrompt, schemas, prepared, target)) <= threshold {
		return true, nil
	}
	after := l.calib.Calibrated(estimateAfterServerClearingFor(l.cfg.SystemPrompt, schemas, prepared, target, &l.tokenCache))
	return after <= threshold, nil
}

// reportOverflow records that history still exceeds the window after
// compaction. It is an event rather than an error: the turn can still be
// attempted, and the server's own refusal is more informative than a
// pre-emptive one — but it must not happen silently.
//
// It is the single owner of "this turn overflowed": it appends the log event
// and sets l.overflowed, which Run copies onto the Outcome at turn end. The flag
// lives on the Loop rather than being threaded through because compaction runs
// from a helper that has no Outcome in hand, and a return value would put the
// signal on a path every caller must remember to propagate — which is how a
// non-empty insufficient plan came to log the event and leave the flag false.
// The flag is set before the Append so a log that refuses the write still
// leaves the turn marked: the overflow happened either way. The Append's own
// failure is returned, since a record that silently failed to write is exactly
// the "must not happen silently" this function exists for.
func (l *Loop) reportOverflow(ctx context.Context, plan CompactionPlan) error {
	l.overflowed = true
	budget := l.budgetFor(ctx)
	_, err := l.log.Append(session.ContextOverflow, session.OverflowData{
		EstimatedTokens: plan.After,
		Threshold:       budget.Threshold(),
		ContextWindow:   budget.ContextWindow,
	})
	return err
}

// mergeDecoding accumulates compensation flags across a turn.
//
// Each flag means "this happened at least once", so once set it stays set.
// FallbackFormat keeps the first name seen rather than the last: a server that
// needed text recovery on step 1 is the same misconfiguration whether or not
// step 6 needed it too, and the earliest evidence is the one an operator can
// still find in the log.
func mergeDecoding(into, from llm.DecodingReport) llm.DecodingReport {
	if into.FallbackFormat == "" {
		into.FallbackFormat = from.FallbackFormat
	}
	into.ReasoningReclassified = into.ReasoningReclassified || from.ReasoningReclassified
	into.PrefillDisproved = into.PrefillDisproved || from.PrefillDisproved
	into.ArgumentsRepaired = into.ArgumentsRepaired || from.ArgumentsRepaired
	into.DuplicateIDsRefused = into.DuplicateIDsRefused || from.DuplicateIDsRefused
	if into.ConstrainedToolsSkipped == "" {
		into.ConstrainedToolsSkipped = from.ConstrainedToolsSkipped
	}
	if into.ResponseFormatOmitted == "" {
		into.ResponseFormatOmitted = from.ResponseFormatOmitted
	}
	if len(into.UnknownKinds) > 0 {
		into.UnknownKinds = append([]string(nil), into.UnknownKinds...)
	}
	for _, kind := range from.UnknownKinds {
		into.NoteUnknown(kind)
	}
	into.UnknownKindsMore += from.UnknownKindsMore
	return into
}

// hitOutputCap reports whether a response ran to the end of the output budget,
// whatever the server said about why it stopped.
//
// The stop reason alone is not enough, because it is a claim made by the wire
// and servers get it wrong. Measured against omlx 0.6.2 on 2026-08-19: three
// separate responses generated exactly the requested 16,384 tokens — 495s,
// 452s and 398s of a model looping inside its reasoning block — and every one
// of them was reported as finish_reason="stop" rather than "length". Keyed on
// the stop reason alone, the harness recorded all three as models that had
// finished saying what they had to say.
//
// The token count is something the harness can check for itself: it chose the
// budget, and the usage comes back with the response. Only usable when a budget
// was actually set — a zero MaxTokens means the adapter picked its own default
// and the loop does not know the number to compare against, so that case still
// rests on the stop reason.
func (l *Loop) hitOutputCap(ctx context.Context, response llm.Response) bool {
	if response.StopReason == llm.StopMaxTokens {
		return true
	}
	// The adapter's own number first: it built the request and is the only
	// thing that knows what bound went on the wire. effectiveMaxTokens is a
	// fallback for adapters that do not report one, and it is an estimate —
	// Capability.MaxOutputTokens is the model's ceiling, which on three of the
	// four providers is a different number from the one actually sent.
	budget := response.MaxTokensApplied
	if budget <= 0 {
		budget = l.effectiveMaxTokensFor(ctx)
	}
	return budget > 0 && response.Usage.OutputTokens >= budget
}

// effectiveMaxTokens is the output budget actually in force, which is not the
// same thing as the one this loop was configured with.
//
// cfg.MaxTokens is routinely zero: `manvi run` leaves it so on purpose, because
// zero means "whatever the adapter defaults to" rather than "no budget". A
// check written against cfg.MaxTokens is therefore comparing a response to a
// number nobody used — which is how the first version of hitOutputCap came to
// be dead code on the one path that most needed it. A benchmark turn ran to
// exactly the adapter's 16,384-token default, in 410 seconds, and was reported
// as a model that had finished.
//
// Zero here means genuinely unknown — no configured value and no declared
// capability — and callers treat it as "cannot say" rather than "no limit".
func (l *Loop) effectiveMaxTokens() int {
	return l.effectiveMaxTokensFor(context.Background())
}

func (l *Loop) effectiveMaxTokensFor(ctx context.Context) int {
	if l.cfg.MaxTokens > 0 {
		return l.cfg.MaxTokens
	}
	if cap, ok := llm.CapabilityFor(ctx, l.cfg.Provider, l.cfg.Model); ok && cap.MaxOutputTokens > 0 {
		return cap.MaxOutputTokens
	}
	return 0
}

// recordMalformedEvents appends MalformedToolCall evidence entries without
// injecting a retry prompt. Used both by reportMalformed and by the exhausted
// exit path so the final unrecoverable step still leaves evidence in the log.
func (l *Loop) recordMalformedEvents(response llm.Response) error {
	for _, m := range response.Malformed {
		if _, err := l.log.Append(session.MalformedToolCall, session.MalformedCallData{
			ToolCallID: llm.CallID(boundField(string(m.ID))), Tool: boundField(m.Name), Reason: boundField(m.Reason),
		}); err != nil {
			return err
		}
	}
	return nil
}

// hasSendableNonReasoning reports whether msg already contains at least one
// sendable non-reasoning block that will survive both session projection and
// PrepareHistoryFor reasoning stripping.
func hasSendableNonReasoning(msg llm.Message) bool {
	for _, block := range msg.Content {
		if block.Kind() == llm.KindReasoning {
			continue
		}
		if llm.BlockSendable(block) {
			return true
		}
	}
	return false
}

// malformedAssistantPlaceholder formats a concise, bounded assistant message
// naming the rejected tool call(s) so malformed-only turns keep alternating
// user/assistant/user roles in the durable session history and on the wire.
func malformedAssistantPlaceholder(malformed []llm.MalformedCall) string {
	if len(malformed) == 0 {
		return "[malformed tool call: (unnamed)]"
	}
	names := make([]string, 0, len(malformed))
	for _, m := range malformed {
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = "(unnamed)"
		}
		names = append(names, name)
	}
	if len(names) == 1 {
		return fmt.Sprintf("[malformed tool call: %s]", boundField(names[0]))
	}
	return fmt.Sprintf("[malformed tool calls: %s]", boundField(strings.Join(names, ", ")))
}

// reportMalformed records the failure and hands the model a usable account of
// it, as a user message rather than a tool result: a tool result must name a
// call id the assistant message actually contains, and a call that could not be
// reconstructed was never surfaced as one.
func (l *Loop) reportMalformed(ctx context.Context, response llm.Response, narrowedNow bool, retainedPinned []string) error {
	var b strings.Builder
	b.WriteString("Your last message contained tool call(s) this harness could not read:\n")
	for _, m := range response.Malformed {
		name := boundField(m.Name)
		if name == "" {
			name = "(unnamed)"
		}
		fmt.Fprintf(&b, "  - %s: %s\n", name, boundField(m.Reason))
	}
	if l.hitOutputCap(ctx, response) {
		b.WriteString("\nThe response hit its output limit, which is what cut them off. ")
		b.WriteString("Make one call at a time, or pass smaller arguments.")
	} else {
		b.WriteString("\nSend the call again in full.")
	}
	if narrowedNow {
		b.WriteString(" " + toolNarrowingNotice(retainedPinned))
	}

	if err := l.recordMalformedEvents(response); err != nil {
		return err
	}
	if !hasSendableNonReasoning(response.Message) {
		if _, err := l.log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: malformedAssistantPlaceholder(response.Malformed)}},
			},
			Origin: session.OriginHarness,
		}); err != nil {
			return err
		}
	}
	_, err := l.log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: b.String()}},
		},
		Origin: session.OriginHarness,
	})
	return err
}

func toolNarrowingNotice(retained []string) string {
	const base = "Available tools have been narrowed to core tools for the rest of this turn to reduce schema size."
	if len(retained) == 0 {
		return base
	}
	return base + " Retained retried tool(s): " + strings.Join(retained, ", ") + "."
}

func (l *Loop) reportToolNarrowing(retained []string) error {
	_, err := l.log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: toolNarrowingNotice(retained)}},
		},
		Origin: session.OriginHarness,
	})
	return err
}

func (l *Loop) coreToolsOnly() bool {
	return l.cfg.CoreToolsOnly || l.turnCoreToolsOnly.Load()
}

func (l *Loop) setTurnPinnedTools(names []string) {
	if len(names) == 0 {
		l.turnPinnedTools.Store(nil)
		return
	}
	uniq := make(map[string]struct{}, len(names))
	pinned := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" {
			continue
		}
		if _, seen := uniq[name]; seen {
			continue
		}
		uniq[name] = struct{}{}
		pinned = append(pinned, name)
	}
	if len(pinned) == 0 {
		l.turnPinnedTools.Store(nil)
		return
	}
	sort.Strings(pinned)
	l.turnPinnedTools.Store(&pinned)
}

func (l *Loop) turnPinnedToolNames() []string {
	// Never bypass a statically configured CoreToolsOnly restriction.
	if l.cfg.CoreToolsOnly || !l.turnCoreToolsOnly.Load() {
		return nil
	}
	p := l.turnPinnedTools.Load()
	if p == nil {
		return nil
	}
	return *p
}

func retainedPinnedToolNames(offered []llm.ToolSchema, pinned []string) []string {
	if len(pinned) == 0 || len(offered) == 0 {
		return nil
	}
	offeredSet := schemaNames(offered)
	retained := make([]string, 0, len(pinned))
	for _, name := range pinned {
		if _, ok := offeredSet[name]; ok {
			retained = append(retained, name)
		}
	}
	return retained
}

func (l *Loop) schemas() []llm.ToolSchema {
	if l.cfg.ChatOnly || l.tools == nil {
		return nil
	}
	coreOnly := l.coreToolsOnly()
	pinned := l.turnPinnedToolNames()
	if l.tools.IsDynamic() {
		switch {
		case l.cfg.ReadOnly && coreOnly:
			return l.tools.ActiveCoreReadOnlySchemasWithPinned(pinned)
		case l.cfg.ReadOnly:
			return l.tools.ActiveReadOnlySchemas()
		case coreOnly:
			return l.tools.ActiveCoreSchemasWithPinned(pinned)
		default:
			return l.tools.ActiveSchemas()
		}
	}
	return l.declarableSchemas()
}

// declarableSchemas returns every tool schema this loop's filters permit,
// including tools that are currently inactive in dynamic mode. Wire frames
// declare this set up front so mid-turn activation can widen the offered set
// via notices without mutating top-level tools.
func (l *Loop) declarableSchemas() []llm.ToolSchema {
	if l.cfg.ChatOnly || l.tools == nil {
		return nil
	}
	coreOnly := l.coreToolsOnly()
	pinned := l.turnPinnedToolNames()
	switch {
	case l.cfg.ReadOnly && coreOnly:
		return l.tools.CoreReadOnlySchemasWithPinned(pinned)
	case l.cfg.ReadOnly && l.tools.IsDynamic():
		// Inactive tools are declared too: activation widens the offered set.
		return l.tools.ReadOnlySchemas()
	case l.cfg.ReadOnly:
		return l.tools.ActiveReadOnlySchemas()
	case coreOnly:
		return l.tools.CoreSchemasWithPinned(pinned)
	case l.tools.IsDynamic():
		return l.tools.Schemas()
	default:
		// Without dynamic mode the discovery-only tools are never offered.
		return l.tools.ActiveSchemas()
	}
}

// QualificationKind classifies why an allowed tool call or turn summary was
// qualified (allowed, but not on the rules alone).
type QualificationKind = session.QualificationKind

const (
	QualificationPosture  = session.QualificationPosture
	QualificationGrant    = session.QualificationGrant
	QualificationDegraded = session.QualificationDegraded
	QualificationHardRule = session.QualificationHardRule
)

// Outcome summarises a completed turn.
type Outcome struct {
	Steps      int
	StopReason llm.StopReason
	Usage      llm.Usage
	Final      llm.Message
	// CostNanoUSD is what the turn's priced steps cost, from Config.Price.
	CostNanoUSD int64
	// SettledCostNanoUSD is the authoritative charge settled by budget.Provider
	// across the turn's settled steps.
	SettledCostNanoUSD int64
	// PricingSource identifies the authoritative pricer when steps were settled
	// by budget.Provider (for example "manvi_budget").
	PricingSource string
	// TaskID optionally attributes the turn's usage to a task identifier.
	TaskID string
	// UnpricedSteps counts steps whose usage could not be priced. When it is
	// not zero, CostNanoUSD is a lower bound rather than the bill.
	UnpricedSteps int
	// ToolCalls is how many tool calls ran across the turn.
	ToolCalls int
	// Denied is how many were short-circuited by a pre-execute listener.
	Denied int

	// Qualified is how many were allowed, but not on the rules alone — a
	// demotion, a widening, or a check that could not run. Kept apart from
	// Denied because they are opposite outcomes: these calls ran and their
	// effects landed. Folding them together reported a yolo run, in which
	// nothing is refused, as one in which every write was.
	Qualified int
	// QualifiedByKind breaks down Qualified by semantic QualificationKind
	// (posture, grant, degraded) so downstream faces can distinguish standing
	// posture demotions from human grants and unexpected degraded checks.
	QualifiedByKind map[QualificationKind]int
	// HardRulesOff is how many qualified calls ran while the hard rules were
	// off, without one being known to object: nobody checked.
	HardRulesOff int
	// Repeated is how many calls were refused for being verbatim repeats. It is
	// reported rather than folded into Denied: a policy refusal and a model
	// going in circles are different problems with different fixes.
	Repeated int
	// Stalled is how many calls were refused because the turn had spent
	// NoProgressLimit consecutive steps producing nothing observable.
	//
	// Kept apart from Repeated as well as from Denied. A verbatim repeat and
	// near-duplicate churn are the same lack of progress wearing different
	// arguments, and an operator who sees them as one number cannot tell
	// whether the repeat ledger is working or being walked around. Neither is
	// a policy denial: the gate never saw these calls.
	Stalled int
	// NoProgressSteps counts steps that ran tool calls and produced nothing
	// this turn had not already been told. It is the diagnostic behind
	// BudgetSpent — the reason a turn with a 500-step ceiling can end at 170.
	NoProgressSteps int
	// BudgetSpent is how much of MaxSteps the turn consumed. It is not Steps:
	// a step that got nowhere costs StallCost. Reported so a truncated turn can
	// be read without guessing which of the two ended it.
	BudgetSpent int
	// TruncatedBySteps is true when the step ceiling ended the turn rather than
	// the model finishing. Reported, never silent: a turn that ran out of steps
	// has not completed its work, and a caller that cannot tell will treat it
	// as if it had.
	TruncatedBySteps bool
	// TruncatedByTokens is true when a response hit the output cap. It is
	// separate from TruncatedBySteps because the two have different fixes —
	// raise the output cap, or raise the step ceiling — and because a
	// max-tokens stop with no tool calls otherwise ends a turn looking exactly
	// like a model that finished.
	TruncatedByTokens bool
	// FinalTruncated is true when the response that *ended* the turn hit the
	// output cap. Kept apart from TruncatedByTokens because only one of them
	// means the caller was handed incomplete work: a turn that hit the cap
	// mid-way and then finished properly is whole, and a signal that fired on
	// both would be ignored. This one fires when there is no next step to put
	// it right — the answer stops mid-sentence and the turn ends looking
	// exactly like one that was done.
	FinalTruncated bool
	// FinalEmpty is true when the response that ended the turn carried no
	// answer and no tool call — nothing but reasoning, or nothing at all.
	//
	// Such a turn has not finished; it has run out of anything to say. It is
	// tracked separately from FinalTruncated because the harness cannot rely on
	// the stop reason to notice it. Observed against a local server: a model
	// looped inside its reasoning block, emitted exactly the 16,384-token
	// output cap over 495 seconds, and the server reported the stop reason as
	// "stop" rather than "length" — so FinalTruncated stayed false, no tool
	// calls meant a natural stop, and a turn that changed no files and produced
	// no answer exited 0.
	//
	// The check deliberately does not consult StopReason. Whether the wire told
	// the truth about why generation ended is exactly what cannot be assumed;
	// whether an answer arrived is something the harness can see for itself.
	FinalEmpty bool
	// ContextOverflowed is true when history still exceeded the budget after
	// everything compactable had been compacted.
	//
	// reportOverflow's own comment says this "must not happen silently", and
	// it did: the event it appends has no case in ui.Project, which is the only
	// bridge from the session log to either face, and there was no Outcome
	// field for it either. So the one signal saying the session has outgrown
	// its window — and that compaction can no longer save it — existed solely
	// as a JSON blob nothing read.
	ContextOverflowed bool
	// AutoSummaries counts the times the conversation was replaced by a summary
	// during the turn because the window was filling up.
	AutoSummaries int
	// AutoSummaryFailed is why such a summary could not be used, empty when none
	// failed. The turn went on without it, shortening and evicting as needed.
	AutoSummaryFailed string
	// Panicked counts calls refused because a stage of the tool pipeline
	// panicked. A defect in this harness rather than in the model or the
	// server, and the only class of refusal that is nobody's decision.
	Panicked int
	// Malformed counts tool calls the adapter could not reconstruct.
	Malformed int
	// MalformedExhausted is true when consecutive or total malformed steps
	// reached the configured cap and ended the turn early.
	MalformedExhausted bool
	// MalformedExhaustedReason identifies which cap ended the turn
	// ("consecutive" or "total") when MalformedExhausted is true.
	MalformedExhaustedReason string
	// ToolSurfaceNarrowed is true when the malformed recovery controller
	// fell back to CoreToolsOnly schemas mid-turn.
	ToolSurfaceNarrowed bool
	// Decoding reports compensations the adapter made across the turn, so a
	// misconfigured server is visible in the outcome rather than only in a log.
	Decoding llm.DecodingReport

	// EffortFrom is the reasoning tier the turn's first request carried, and
	// EffortTo the tier its last one did. They are equal unless the loop raised
	// the tier because the turn was going in circles.
	//
	// Both are reported, not just the fact that they differ: a turn that cost
	// what a high-effort turn costs while having been asked for at low is not
	// explainable from the token counts alone, and an escalation nobody can see
	// is a bill with no line item.
	EffortFrom string
	EffortTo   string
	// EffortRaised counts the steps at which the tier was raised a rung. It is
	// zero on every turn that never escalated, including every turn run without
	// a ceiling configured.
	EffortRaised int

	// Mutated reports that at least one tool that can change the world ran
	// without error. See TurnStopping.Mutated for why it is not the same
	// question as Wrote.
	Mutated bool
	// Wrote names the repository-relative paths this turn changed, as reported
	// by the handlers that changed them.
	Wrote []string
	// WroteTruncated is true when more paths were changed than Wrote lists.
	WroteTruncated bool
	// UnenumeratedEffects reports a mutation no handler named a path for. See
	// TurnStopping.UnenumeratedEffects.
	UnenumeratedEffects bool
	// Sensor is what the end-of-turn check concluded. It is on the outcome so
	// that no face can render a turn whose verification failed as a turn that
	// finished: a natural stop with text and no tool calls is otherwise
	// completely silent, and looks identical either way.
	Sensor SensorVerdict
	// InterruptLogFailed is why the verify/report entry for an interrupted turn
	// could not be written to the session log; empty when it was written or none
	// was owed.
	InterruptLogFailed string
	// Bounces counts the times the checkpoint sent this turn back for another
	// step.
	Bounces int
	// BouncesExhausted is true when the checkpoint was still asking for another
	// step at the point the cap ran out. The turn ended without the check being
	// satisfied, and saying so is the difference between a bounded gate and a
	// gate that quietly gave up.
	BouncesExhausted bool
}

// Run drives one turn to completion.
//
// Each step goes through the same phases, in order, and each phase is its own
// method: enterStep projects history and runs the pre-step waterfall, which is
// where compaction happens; step assembles the request and streams the
// response; recordUsage accounts for its tokens and cost;
// appendAssistantMessage journals the response; absorbResponse folds that
// response into the outcome; dispatchCalls runs its tool calls; chargeStep
// spends the budget. A step with no tool calls ends at closeOrBounce, the
// terminal checkpoint.
func (l *Loop) Run(ctx context.Context, prompt llm.Message) (out Outcome, runErr error) {
	// Every exit leaves the log balanced. A failed turn used to return with
	// turn/start and step/start still open, so the projected stream carried a
	// turn.start with no turn.end and the next turn began inside it. The error
	// Run returns is untouched: closing is best-effort and only runs when the
	// normal path did not already end the turn.
	defer func() { l.closeOpenBoundaries(runErr) }()
	defer l.announceTurnEnd(ctx)
	claimsVerified := false
	defer func() {
		if !claimsVerified {
			claimsVerified = true
			l.verifyTurnClaims(&out, runErr)
		}
	}()
	currentTurn, err := l.openTurn(ctx, prompt)
	if err != nil {
		return Outcome{}, err
	}

	// Registered after the deferrals above, so it runs before them: the turn's
	// boundaries are still open in the log when it records.
	l.unchecked = false
	defer l.sealUnchecked(ctx, &out, &runErr)
	out.EffortFrom, out.EffortTo = l.cfg.Effort, l.cfg.Effort
	// nullRetries counts responses that carried nothing, across the whole turn
	// rather than per step: a server producing them repeatedly is not a
	// condition more attempts will fix, and an unbounded retry would spend the
	// turn's budget on empty requests.
	nullRetries := 0
	// turnStreamRetries counts mid-stream retries across the whole turn, kept
	// strictly separate from overflowRetries and nullRetries so one failure
	// mode cannot exhaust another recovery budget.
	turnStreamRetries := 0
	// pauses counts continuations of a provider-hosted tool loop that paused,
	// across the turn, for the same reason: a provider that keeps pausing is not
	// a condition more requests will fix.
	pauses := 0
	// Reset turn-scoped fallback state and create a fresh per-turn
	// malformed-call recovery controller.
	l.turnCoreToolsOnly.Store(false)
	l.setTurnPinnedTools(nil)
	malformedCtrl := newMalformedController(l.cfg.MaxMalformedRetries, l.cfg.MaxMalformedTotal)
	// emptyBounced tracks whether this turn has already bounced once for an
	// empty-answer response (whether via a TurnStopping listener or the loop's
	// own fallback), preventing repeated or double bounces on empty turns.
	emptyBounced := false
	// truncatedBounces counts how many times this turn has already bounced on a
	// truncated non-empty answer, bounding built-in continuation alongside
	// MaxCheckpointBounces.
	truncatedBounces := 0
	for step := 1; ; step++ {
		if err := ctx.Err(); err != nil {
			return l.endedByError(ctx, &out, err)
		}
		// The budget, not the step number. They are the same for a turn that
		// keeps getting somewhere, and the ceiling still cannot be exceeded
		// either way, because the cheapest step costs 1.
		if out.BudgetSpent >= l.cfg.MaxSteps {
			out.TruncatedBySteps = true
			// The ceiling is not a reason to leave the changes unexamined: a
			// turn that wrote nine files and ran out of steps is the turn that
			// most needs to know whether they build. Where the check could not
			// be run (a cancelled context) the turn is marked interrupted.
			ran, err := l.finalCheck(ctx, &out, currentTurn)
			if err != nil {
				return out, err
			}
			if !ran {
				l.markCheckpointMissed(&out)
			}
			break
		}

		// Before the step is projected, so the step runs on the summary. The
		// summary is a step of this turn: numbered, logged and charged as one.
		summarized, err := l.autoSummarize(ctx, &out)
		if err != nil {
			return l.endedByError(ctx, &out, err)
		}
		if summarized {
			out.Steps = step
			out.BudgetSpent++
			continue
		}

		// Cleared per step, because both describe *the response that ended the
		// turn*. They are set in the no-tool-calls branch below, which is not
		// necessarily the last step: the terminal checkpoint may keep the turn
		// open, and a value left from an earlier step then described a later
		// response that did have tool calls — "the last response carried no
		// text and no tool call" printed about one that carried both.
		out.FinalTruncated, out.FinalEmpty = false, false

		prevOverflowed := l.overflowed
		prepared, err := l.enterStep(ctx, currentTurn, step)
		if err != nil {
			return l.endedByError(ctx, &out, err)
		}

		request, err := l.assembleRequest(ctx, prepared)
		if err != nil {
			return l.endedByError(ctx, &out, err)
		}

		var response llm.Response
		thinkingRejected := false
		for overflowRetries, stepStreamRetries := 0, 0; ; {
			response, err = l.sendRequest(ctx, request)
			if err == nil {
				if overflowRetries > 0 {
					l.overflowed = prevOverflowed
				}
				break
			}
			if hasUsage(response.Usage) {
				l.recordUsage(&out, step, response.Usage)
			}
			if isContextLengthError(err) {
				if overflowRetries >= maxOverflowRetries {
					if !l.overflowed {
						est := l.calib.Calibrated(l.lastEstimate)
						_ = l.reportOverflow(ctx, CompactionPlan{Before: est, After: est, Insufficient: true})
					}
					return l.endedByError(ctx, &out, err)
				}
				nextPrepared, recovered, compactErr := l.recoverFromOverflow(ctx, prepared.messages, err)
				if compactErr != nil {
					return l.endedByError(ctx, &out, compactErr)
				}
				if !recovered {
					if !l.overflowed {
						est := l.calib.Calibrated(l.lastEstimate)
						_ = l.reportOverflow(ctx, CompactionPlan{Before: est, After: est, Insufficient: true})
					}
					return l.endedByError(ctx, &out, err)
				}
				overflowRetries++
				prepared = nextPrepared
				request, err = l.assembleRequest(ctx, prepared)
				if err != nil {
					return l.endedByError(ctx, &out, err)
				}
				continue
			}
			// Once per step: a second refusal names something the strip did not
			// fix, and is reported.
			if isThinkingRejected(err) && !thinkingRejected {
				thinkingRejected = true
				nextPrepared, recovered, recoverErr := l.recoverFromRejectedThinking(ctx, request)
				if recoverErr != nil {
					return l.endedByError(ctx, &out, recoverErr)
				}
				if recovered {
					prepared = nextPrepared
					request, err = l.assembleRequest(ctx, prepared)
					if err != nil {
						return l.endedByError(ctx, &out, err)
					}
					continue
				}
			}
			if isRetryableStreamError(ctx, err) &&
				stepStreamRetries < l.cfg.MaxStreamRetriesPerStep &&
				turnStreamRetries < l.cfg.MaxStreamRetriesPerTurn {
				stepStreamRetries++
				turnStreamRetries++
				delay := l.streamRetryDelay(stepStreamRetries)
				if _, appendErr := l.log.Append(session.StreamRetried, session.StreamRetryData{
					Step:        step,
					Attempt:     stepStreamRetries,
					Of:          l.cfg.MaxStreamRetriesPerStep,
					TurnAttempt: turnStreamRetries,
					TurnOf:      l.cfg.MaxStreamRetriesPerTurn,
					Reason:      streamRetryReason(err),
					DelayMS:     delay.Milliseconds(),
				}); appendErr != nil {
					return l.endedByError(ctx, &out, appendErr)
				}
				if waitErr := l.waitForStreamRetry(ctx, delay); waitErr != nil {
					return l.endedByError(ctx, &out, waitErr)
				}
				continue
			}
			return l.endedByError(ctx, &out, err)
		}
		l.recordUsage(&out, step, response.Usage)
		if err := l.appendAssistantMessage(response); err != nil {
			return l.endedByError(ctx, &out, err)
		}
		if err := l.absorbResponse(ctx, &out, step, response); err != nil {
			return out, err
		}

		// A response that carried nothing at all is asked for again, a bounded
		// number of times, before it is allowed to end the turn.
		//
		// Not a papering-over of a bad answer: this is the response with no
		// text, no tool call, and zero output tokens — the server completed the
		// interaction having generated nothing. Measured against the live
		// Gemini endpoint on 2026-08-19, 5 of 21 responses in one benchmark
		// came back this way (status "completed", total_output_tokens 0, a lone
		// content-free thought step), which ends four of five scenarios on a
		// turn that did no work.
		//
		// It is retried rather than reported because nothing was produced to be
		// harmed by asking again — the same reason an error frame before any
		// content is retried — and because the alternative is a harness that
		// reports "the model stopped having anything to say" for a provider
		// hiccup. What is not done is hiding it: every retry is recorded, and a
		// null response that survives the budget still ends the turn as empty.
		if isNullResponse(response) && nullRetries < maxNullRetries {
			nullRetries++
			if err := l.retryNullResponse(&out, step, nullRetries); err != nil {
				return out, err
			}
			continue
		}

		calls := response.Message.ToolCalls()
		if len(calls) > 0 {
			if err := bus.Serial(l.bus, ctx, &ToolsDispatching{
				Turn: currentTurn, Step: step, Calls: len(calls),
			}); err != nil {
				return out, err
			}
		}
		tally, err := l.dispatchCalls(ctx, &out, calls)
		if err != nil {
			if tally.ran > 0 {
				l.chargeStep(&out, len(calls), len(response.Malformed), tally)
			}
			return l.endedByError(ctx, &out, err)
		}
		malformedCalls := len(response.Malformed) + tally.schemaErrors
		validCalls := max(0, len(calls)-tally.schemaErrors)
		malformedDecision := malformedCtrl.observe(
			validCalls,
			malformedCalls,
			malformedRetryTools(response.Malformed, tally.schemaErrorTools),
			l.hitOutputCap(ctx, response),
			l.coreToolsOnly(),
		)
		if malformedDecision.escalateEffort {
			tally.circling = true
		}
		l.chargeStep(&out, len(calls), len(response.Malformed), tally)

		// A call the adapter could not reconstruct — or a call rejected by
		// schema validation — feeds malformedCtrl so repeated unrecoverable
		// failures escalate effort, narrow the tool surface, or exhaust the
		// turn instead of burning steps.
		if malformedCalls > 0 {
			out.Malformed += malformedCalls
			// When a batch container just tripped its failure breaker on
			// schema-only rejections (no wire-level malformed calls), let the
			// next step deliver the breaker's direct-lookup guidance before
			// exhausting the turn.
			deferForContainerBreaker := len(response.Malformed) == 0 && l.containerBreaker.tripped()
			if malformedDecision.exhausted && !deferForContainerBreaker {
				out.MalformedExhausted = true
				out.MalformedExhaustedReason = malformedDecision.exhaustReason
				if len(response.Malformed) > 0 {
					if err := l.recordMalformedEvents(response); err != nil {
						return out, err
					}
				}
				if _, err := l.log.Append(session.MalformedRecovery, session.MalformedRecoveryData{
					Action:      malformedActionExhausted,
					Reason:      malformedDecision.exhaustReason,
					Consecutive: malformedDecision.consecutive,
					Total:       malformedDecision.total,
				}); err != nil {
					return out, err
				}
				if err := l.endStep(); err != nil {
					return out, err
				}
				ran, err := l.finalCheck(ctx, &out, currentTurn)
				if err != nil {
					return out, err
				}
				if !ran {
					l.markCheckpointMissed(&out)
				}
				break
			}
			narrowedNow := false
			var retainedPinned []string
			if malformedDecision.narrowTools {
				before := len(l.schemas())
				l.setTurnPinnedTools(malformedCtrl.pinnedTools())
				l.turnCoreToolsOnly.Store(true)
				afterSchemas := l.schemas()
				after := len(afterSchemas)
				malformedCtrl.markNarrowed()
				if after < before {
					narrowedNow = true
					out.ToolSurfaceNarrowed = true
					retainedPinned = retainedPinnedToolNames(afterSchemas, l.turnPinnedToolNames())
					if _, err := l.log.Append(session.MalformedRecovery, session.MalformedRecoveryData{
						Action:      malformedActionNarrow,
						Consecutive: malformedDecision.consecutive,
						Total:       malformedDecision.total,
						BeforeTools: before,
						AfterTools:  after,
					}); err != nil {
						return out, err
					}
				} else {
					l.turnCoreToolsOnly.Store(false)
					l.setTurnPinnedTools(nil)
				}
			}
			if len(response.Malformed) > 0 {
				if err := l.reportMalformed(ctx, response, narrowedNow, retainedPinned); err != nil {
					return out, err
				}
				if err := l.endStep(); err != nil {
					return out, err
				}
				continue
			}
			if narrowedNow {
				if err := l.reportToolNarrowing(retainedPinned); err != nil {
					return out, err
				}
			}
		}

		if err := l.endStep(); err != nil {
			return out, err
		}

		// A paused hosted-tool turn is not an answer. The history, which now ends
		// on the paused message, is the continuation request; it goes out as a
		// step of its own, so it is metered and journaled like any other. Past
		// maxPauses the turn ends on llm.StopPause rather than falling through
		// into closeOrBounce.
		if response.StopReason == llm.StopPause && len(calls) == 0 {
			if pauses < maxPauses {
				pauses++
				continue
			}
			ran, err := l.finalCheck(ctx, &out, currentTurn)
			if err != nil {
				return out, err
			}
			if !ran {
				l.markCheckpointMissed(&out)
			}
			break
		}

		if len(calls) == 0 {
			stop, err := l.closeOrBounce(ctx, &out, currentTurn, response, &emptyBounced, &truncatedBounces)
			if err != nil {
				return out, err
			}
			if stop {
				break
			}
		}
	}

	out.ContextOverflowed = l.overflowed

	if !claimsVerified {
		claimsVerified = true
		l.verifyTurnClaims(&out, nil)
	}

	if err := l.endTurn(session.TurnEndData{
		StopReason: out.StopReason, FinalTruncated: out.FinalTruncated, FinalEmpty: out.FinalEmpty,
		TruncatedBySteps: out.TruncatedBySteps, WroteTruncated: out.WroteTruncated, BouncesExhausted: out.BouncesExhausted,
	}); err != nil {
		return out, err
	}
	return out, nil
}

// verifyTurnClaims runs advisory turn-end claim verification against the
// turn's final assistant prose and resets the verifier's per-turn buffers so
// probe and receipt memory stays bounded across multi-turn sessions.
func (l *Loop) verifyTurnClaims(out *Outcome, runErr error) {
	if l.tools == nil {
		return
	}
	cv := l.tools.ClaimVerifier()
	if cv == nil {
		return
	}
	defer cv.ResetTurn()

	finalText := ""
	if out != nil {
		finalText = out.Final.Text()
	}
	if runErr == nil || strings.TrimSpace(finalText) != "" || len(cv.Probes()) > 0 || len(cv.Receipts()) > 0 {
		_ = cv.VerifyProse(finalText)
	}
}

// endStep closes the open step in the log, recording what the step spent. A
// step that never received a response — an early exit closing the boundaries —
// records zero usage marked NoResponse, because nothing was spent and, unlike
// an unpriced step, there was nothing to price.
func (l *Loop) endStep() error {
	// Taken and cleared before the append, so a refused append cannot leave
	// this step's figures behind for the next one. stepOpen stays true on a
	// refusal, as it always did: the step is still open in the log.
	spent := l.spent
	l.spent = session.StepEndData{}
	if _, err := l.log.Append(session.StepEnd, spent); err != nil {
		return err
	}
	l.stepOpen = false
	return nil
}

// endTurn closes the open turn in the log, saying how it ended when there is
// something to say.
func (l *Loop) endTurn(end session.TurnEndData) error {
	var data any
	if end != (session.TurnEndData{}) {
		data = end
	}
	if _, err := l.log.Append(session.TurnEnd, data); err != nil {
		return err
	}
	l.turnOpen = false
	return nil
}

// closeOpenBoundaries ends whatever step and turn an early exit left open. A
// log that refuses the append is already failing the caller with its own
// error; there is nothing better to do with this one than leave it. cause is what
// the turn failed with; nil is a panic, since a turn that ran to its end closed
// itself.
func (l *Loop) closeOpenBoundaries(cause error) {
	l.answerOpenCalls()
	if l.stepOpen {
		_ = l.endStep()
	}
	if l.turnOpen {
		_ = l.endTurn(turnFailure(cause))
	}
}

// turnFailure is the class of the error a turn ended on. The error's own text can
// quote a provider's response, so it is not recorded.
func turnFailure(err error) session.TurnEndData {
	var te *transport.Error
	switch {
	case errors.Is(err, context.Canceled):
		return session.TurnEndData{Failure: session.TurnCancelled}
	case errors.Is(err, context.DeadlineExceeded):
		return session.TurnEndData{Failure: session.TurnTimedOut}
	case errors.Is(err, budget.ErrExhausted), errors.Is(err, ErrSpendBreakerTripped):
		return session.TurnEndData{Failure: session.TurnOverSpend}
	case errors.As(err, &te):
		return session.TurnEndData{Failure: session.TurnFailedProvider, HTTPStatus: te.Status}
	default:
		return session.TurnEndData{Failure: session.TurnFailedOther}
	}
}

// unwoundCallText is what a call that the turn left open is answered with.
const unwoundCallText = "interrupted: the turn ended before this call returned a result, " +
	"so it may not have run, or may have run in part"

// answerOpenCalls gives every call the turn left unanswered an error result,
// before the step closes and before anything persists.
//
// An assistant message whose tool_use has no tool_result is not a history a
// provider will accept, and the save that follows an abnormal exit used to
// write exactly that over the last good copy: the next turn then failed on its
// own request. The ways out that leave calls open are a listener's refusal at
// ToolsDispatching, a log that refuses an append mid-step, and a panic anywhere
// in the step. A cancelled turn mostly does not: its calls run to a result.
//
// Each call is answered once. A call leaves openCalls when its result is
// appended, so what this sees is only what is still open, and a second call to
// it finds nothing. A refused append stops it: the log is failing the caller
// already, and answering past a hole would leave the history out of order.
func (l *Loop) answerOpenCalls() {
	for len(l.openCalls) > 0 {
		id := l.openCalls[0]
		if _, err := l.log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: id, Text: unwoundCallText, IsError: true,
		}); err != nil {
			return
		}
		l.openCalls = l.openCalls[1:]
	}
}

// answered records that a call's result is in the log.
func (l *Loop) answered(id llm.CallID) {
	for i, open := range l.openCalls {
		if open == id {
			l.openCalls = append(l.openCalls[:i], l.openCalls[i+1:]...)
			return
		}
	}
}

// announceTurnEnd publishes TurnEnded for the turn TurnStarting announced, once.
func (l *Loop) announceTurnEnd(ctx context.Context) {
	turn := l.announced
	if turn == 0 {
		return
	}
	l.announced = 0
	// Listener errors are dropped by design; see TurnEnded.
	_ = bus.Serial(l.bus, context.WithoutCancel(ctx), &TurnEnded{Turn: turn})
}

// openTurn resets the per-turn state, opens the turn in the log and records
// the prompt that starts it. It returns the turn's number.
func (l *Loop) openTurn(ctx context.Context, prompt llm.Message) (int, error) {
	if err := CheckSpendBreaker(l.cfg.SpendConfigDir, l.sessionID); err != nil {
		return 0, err
	}
	l.repeats = newRepeatTracker()
	l.progress = newProgressTracker(l.tools)
	l.containerBreaker = newContainerBreaker()
	l.serialLookups = 0
	l.overflowed = false
	l.autoSummaryOff = false
	l.openCalls = nil
	l.pendingShown = nil
	turnEvent, err := l.log.Append(session.TurnStart, nil)
	if err != nil {
		return 0, err
	}
	l.turnOpen = true
	currentTurn := turnEvent.Turn
	l.currentTurn = currentTurn
	if l.tools != nil {
		l.tools.SetTurn(currentTurn)
	}
	// Before the first step, so a listener recording the pre-turn tree records
	// it before anything can have changed. Its failure ends the turn: a
	// listener that could not establish a baseline would otherwise have its
	// silence read as "nothing had changed yet", which is the same shape as the
	// defect it exists to fix.
	//
	// Recorded before the dispatch, not after: a listener that started work and
	// then a later one that refused leaves the turn needing its end announced.
	l.announced = currentTurn
	if err := bus.Serial(l.bus, ctx, &TurnStarting{Turn: currentTurn}); err != nil {
		return 0, err
	}
	// Before the prompt event below: the frame of a conversation that predates
	// it is the prompt that event last recorded.
	if err := l.settleFrame(ctx); err != nil {
		return 0, err
	}
	if l.cfg.SystemPrompt != "" && l.log.SystemPrompt() != l.log.Scrubbed(l.cfg.SystemPrompt) {
		if _, err := l.log.Append(session.SystemPrompt,
			session.SystemPromptData{Text: l.cfg.SystemPrompt}); err != nil {
			return 0, err
		}
	}
	asked, err := l.log.Append(session.UserMessage, session.MessageData{Message: prompt})
	if err != nil {
		return 0, err
	}
	l.prompt, l.promptSeq = prompt, asked.Seq

	l.effort = l.openingEffort()
	return currentTurn, nil
}

// enterStep projects the history the step will send and runs the pre-step
// waterfall over it — which is where preparation, compaction, and the overflow
// record when compaction cannot make history fit, happen. It opens the step in
// the log.
func (l *Loop) enterStep(ctx context.Context, turn, step int) (preparedHistory, error) {
	if err := ctx.Err(); err != nil {
		return preparedHistory{}, err
	}
	if err := CheckSpendBreaker(l.cfg.SpendConfigDir, l.sessionID); err != nil {
		return preparedHistory{}, err
	}
	// History is always projected from the log. There is no other source.
	messages, err := l.log.DeriveMessagesView()
	if err != nil {
		return preparedHistory{}, err
	}

	pre, err := bus.Waterfall(l.bus, PreStep{
		Ctx: ctx, Turn: turn, Step: step, Messages: messages,
	})
	if err != nil {
		return preparedHistory{}, err
	}
	if pre.Reject != nil {
		return preparedHistory{}, fmt.Errorf("agent: step %d rejected: %w", step, pre.Reject)
	}
	if err := ctx.Err(); err != nil {
		return preparedHistory{}, err
	}

	var prep preparedHistory
	if pre.prepared != nil && sameMessageSlice(pre.Messages, pre.prepared.messages) {
		prep = *pre.prepared
	} else {
		prep, err = l.prepareHistoryContext(ctx, pre.Messages)
		if err != nil {
			return preparedHistory{}, err
		}
	}

	if _, err := l.log.Append(session.StepStart, nil); err != nil {
		return preparedHistory{}, err
	}
	// Per step, so a step that ends without a response cannot inherit the
	// previous step's figures. It reads as having had no response until
	// recordUsage replaces it.
	l.spent = session.StepEndData{NoResponse: true}
	l.stepOpen = true
	return prep, nil
}

// price adds one step's charge to the outcome, or counts the step as unpriced.
// It returns the charge it added and whether the step was priced, which is what
// the step's own log record carries: the outcome and the record are fed by this
// one call, so they cannot disagree.
func (l *Loop) price(out *Outcome, usage llm.Usage) (int64, bool) {
	if usage.PricingSource != "" && usage.SettledCostNanoUSD >= 0 {
		charge := usage.SettledCostNanoUSD
		if out.CostNanoUSD > math.MaxInt64-charge || out.SettledCostNanoUSD > math.MaxInt64-charge {
			out.UnpricedSteps++
			return 0, false
		}
		out.CostNanoUSD += charge
		out.SettledCostNanoUSD += charge
		if out.PricingSource == "" {
			out.PricingSource = usage.PricingSource
		}
		return charge, true
	}
	if l.cfg.Price == nil {
		out.UnpricedSteps++
		return 0, false
	}
	charge, err := l.cfg.Price(usage)
	if err != nil || charge < 0 || out.CostNanoUSD > math.MaxInt64-charge {
		out.UnpricedSteps++
		return 0, false
	}
	out.CostNanoUSD += charge
	return charge, true
}

// finiteRate returns v when it is a finite, non-negative rate and zero — "the
// server did not say" — otherwise.
func finiteRate(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

// maxMalformedField bounds the model-supplied strings of a malformed call.
const maxMalformedField = 256

// boundField cuts s to at most maxMalformedField runes and says that it cut.
// A tool name or call id comes off the wire from the model's server and is not
// capped by the adapter; it is recorded in the log and repeated on the NDJSON
// stream, so an unbounded one becomes an unbounded record in both.
func boundField(s string) string {
	runes := []rune(s)
	if len(runes) <= maxMalformedField {
		return s
	}
	return string(runes[:maxMalformedField]) + "… (truncated)"
}

// hasUsage reports whether any billable or countable usage was observed.
func hasUsage(u llm.Usage) bool {
	return u.InputTokens > 0 ||
		u.OutputTokens > 0 ||
		u.CacheReadTokens > 0 ||
		u.CacheWriteTokens > 0 ||
		u.ReasoningTokens > 0 ||
		u.WebSearchRequests > 0 ||
		(u.PricingSource != "" && u.SettledCostNanoUSD >= 0)
}

// recordUsage folds one step's usage and charge into the outcome and stashes
// it on the loop for the step's closing StepEnd record, clearing NoResponse.
func (l *Loop) recordUsage(out *Outcome, step int, usage llm.Usage) {
	out.Usage.InputTokens += usage.InputTokens
	out.Usage.OutputTokens += usage.OutputTokens
	out.Usage.ReasoningTokens += usage.ReasoningTokens
	out.Usage.CacheReadTokens += usage.CacheReadTokens
	out.Usage.CacheWriteTokens += usage.CacheWriteTokens
	out.Usage.WebSearchRequests += usage.WebSearchRequests
	charge, priced := l.price(out, usage)
	if priced && charge > 0 {
		_ = RecordSpendStep(
			l.cfg.SpendConfigDir,
			l.sessionID,
			l.repoPath,
			l.cfg.Model,
			usage,
			charge,
			l.currentTurn,
			step,
		)
	}
	// Throughput is a server-reported float, and the log encodes JSON, which
	// has no NaN or Inf: one such value from a server would fail the append and
	// with it an answered, paid step. The record carries a rate only when it is
	// a usable one.
	recorded := usage
	recorded.OutputTokensPerSecond = finiteRate(recorded.OutputTokensPerSecond)
	recorded.PromptTokensPerSecond = finiteRate(recorded.PromptTokensPerSecond)
	taskID := recorded.TaskID
	if taskID == "" {
		taskID = l.cfg.TaskID
		if taskID != "" {
			recorded.TaskID = taskID
		}
	}
	if taskID != "" && out.TaskID == "" {
		out.TaskID = taskID
	}
	if l.spent.NoResponse {
		l.spent = session.StepEndData{
			Usage:                recorded,
			CostNanoUSD:          charge,
			SettledCostNanoUSD:   recorded.SettledCostNanoUSD,
			PricingSource:        recorded.PricingSource,
			WebSearchRequests:    recorded.WebSearchRequests,
			TaskID:               taskID,
			Priced:               priced,
			EstimatedInputTokens: l.lastEstimate,
			Provider:             l.cfg.Provider.Name(),
			Model:                l.cfg.Model,
		}
	} else {
		l.spent.Usage.InputTokens += recorded.InputTokens
		l.spent.Usage.OutputTokens += recorded.OutputTokens
		l.spent.Usage.ReasoningTokens += recorded.ReasoningTokens
		l.spent.Usage.CacheReadTokens += recorded.CacheReadTokens
		l.spent.Usage.CacheWriteTokens += recorded.CacheWriteTokens
		l.spent.Usage.WebSearchRequests += recorded.WebSearchRequests
		if recorded.OutputTokensPerSecond > 0 {
			l.spent.Usage.OutputTokensPerSecond = recorded.OutputTokensPerSecond
		}
		if recorded.PromptTokensPerSecond > 0 {
			l.spent.Usage.PromptTokensPerSecond = recorded.PromptTokensPerSecond
		}
		l.spent.WebSearchRequests += recorded.WebSearchRequests
		if priced {
			if l.spent.CostNanoUSD <= math.MaxInt64-charge {
				l.spent.CostNanoUSD += charge
			}
			if recorded.SettledCostNanoUSD > 0 && l.spent.SettledCostNanoUSD <= math.MaxInt64-recorded.SettledCostNanoUSD {
				l.spent.SettledCostNanoUSD += recorded.SettledCostNanoUSD
			}
			l.spent.Priced = true
		}
		if l.spent.PricingSource == "" && recorded.PricingSource != "" {
			l.spent.PricingSource = recorded.PricingSource
		}
		if l.spent.TaskID == "" && taskID != "" {
			l.spent.TaskID = taskID
		}
		l.spent.EstimatedInputTokens = l.lastEstimate
	}
	// Throughput is a rate, not a total: the last step's is what an
	// operator wants to see, and summing them would be meaningless.
	if usage.OutputTokensPerSecond > 0 {
		out.Usage.OutputTokensPerSecond = usage.OutputTokensPerSecond
	}
	if usage.PromptTokensPerSecond > 0 {
		out.Usage.PromptTokensPerSecond = usage.PromptTokensPerSecond
	}
}

// absorbResponse folds one step's response into the outcome: its step count,
// stop reason, message, the decoding compensations it needed, and whether it
// hit the output cap. Usage and cost are recorded earlier by recordUsage before
// appending the assistant message.
func (l *Loop) absorbResponse(ctx context.Context, out *Outcome, step int, response llm.Response) error {
	out.Steps = step
	out.StopReason = response.StopReason
	out.Final = response.Message

	if !response.Decoding.Clean() {
		// Merged, not assigned. Outcome.Decoding is documented as reporting
		// compensations "across the turn", and plain assignment made it
		// report the last non-clean step only. A turn whose first step
		// disproved a declared prefill and whose sixth recovered a tool
		// call from text ended with the prefill flag erased — so the notice
		// that exists to get llm.local.assume_reasoning_prefill turned off
		// never printed, on exactly the turns where it was needed, and the
		// same condition recurred on the next turn.
		out.Decoding = mergeDecoding(out.Decoding, response.Decoding)
		if _, err := l.log.Append(session.DecodingCompensated, session.DecodingData{
			FallbackFormat:          response.Decoding.FallbackFormat,
			ReasoningReclassified:   response.Decoding.ReasoningReclassified,
			PrefillDisproved:        response.Decoding.PrefillDisproved,
			ArgumentsRepaired:       response.Decoding.ArgumentsRepaired,
			DuplicateIDsRefused:     response.Decoding.DuplicateIDsRefused,
			ConstrainedToolsSkipped: response.Decoding.ConstrainedToolsSkipped,
			ResponseFormatOmitted:   response.Decoding.ResponseFormatOmitted,
			UnknownKinds:            response.Decoding.UnknownKinds,
			UnknownKindsMore:        response.Decoding.UnknownKindsMore,
		}); err != nil {
			return err
		}
	}

	if l.hitOutputCap(ctx, response) {
		out.TruncatedByTokens = true
	}
	return nil
}

// retryNullResponse charges and records one retry of a response that carried
// nothing, and closes the step it spent. attempt is this retry's number within
// the turn.
func (l *Loop) retryNullResponse(out *Outcome, step, attempt int) error {
	// An empty response still consumed a provider attempt and one step.
	out.BudgetSpent++
	if _, err := l.log.Append(session.NullResponseRetried, session.NullResponseData{
		Step: step, Attempt: attempt, Of: maxNullRetries,
	}); err != nil {
		return err
	}
	// The step is over even though the turn continues: leaving its
	// start unclosed made every retried response dangle a step/start
	// in the durable log for the TUI projector, the invariant check,
	// and resume to trip over.
	return l.endStep()
}

// stepTally is what one step's tool calls amounted to, for charging the step.
type stepTally struct {
	// ran counts the calls that actually reached the pipeline, so a step
	// whose every call was refused is not mistaken for one that worked.
	ran        int
	progressed bool
	// circling records that this step refused at least one call because the
	// turn was going round — as a verbatim repeat or for making no
	// observable progress. It is per step rather than per call so a step
	// that refused three calls climbs one rung, not three.
	circling bool
	// forceNoProgress marks a zero-run step (a failed container or a tripped
	// container breaker) as no-progress so it advances the stall streak and
	// Outcome.NoProgressSteps instead of bypassing stall tracking.
	forceNoProgress bool
	// schemaErrors counts top-level tool calls in this step that failed schema
	// validation before handler execution, so Loop.Run feeds them into
	// malformedCtrl alongside adapter-level malformed calls.
	schemaErrors int
	// schemaErrorTools records the names of tools that returned SchemaError in
	// this step so Stage 2 core narrowing can pin actively retried tools.
	schemaErrorTools []string
}

func (t *stepTally) recordSchemaErrorTool(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	for _, existing := range t.schemaErrorTools {
		if existing == name {
			return
		}
	}
	t.schemaErrorTools = append(t.schemaErrorTools, name)
}

// malformedRetryTools gathers trimmed, non-empty tool names from both
// adapter-level response.Malformed entries and schema-validation rejections so
// malformedController can pin every retried tool across a consecutive streak.
func malformedRetryTools(malformed []llm.MalformedCall, schemaErrorTools []string) []string {
	if len(malformed) == 0 && len(schemaErrorTools) == 0 {
		return nil
	}
	names := make([]string, 0, len(malformed)+len(schemaErrorTools))
	for _, m := range malformed {
		if name := strings.TrimSpace(m.Name); name != "" {
			names = append(names, name)
		}
	}
	for _, name := range schemaErrorTools {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, trimmed)
		}
	}
	return names
}

// dispatchCalls runs one response's tool calls, overlapping non-conflicting
// calls through the shared read-write barrier scheduler while keeping
// admission, ToolCall logging, accounting, and ToolResult recording strictly
// serial in original call order.
func (l *Loop) dispatchCalls(ctx context.Context, out *Outcome, calls []llm.ToolCallBlock) (stepTally, error) {
	// Every path below (a lone opaque call, a scheduled wave, a slot inside
	// devcouncil_batch) derives its call context from this one, so each
	// handler sees what this step offered and can route without naming a tool
	// the model was not given.
	ctx = tools.WithOffer(ctx, l.stepOffer())
	var tally stepTally
	single := l.singleLookup(calls)
	if !single {
		l.serialLookups = 0
	}
	for i := 0; i < len(calls); {
		if l.isOpaqueCall(calls[i]) {
			if err := l.dispatchSingleOpaque(ctx, out, &tally, calls[i]); err != nil {
				return tally, err
			}
			i++
			continue
		}
		j := i + 1
		for j < len(calls) && !l.isOpaqueCall(calls[j]) {
			j++
		}
		if err := l.dispatchSegment(ctx, out, &tally, calls[i:j]); err != nil {
			return tally, err
		}
		i = j
	}
	if single {
		l.serialLookups++
		if _, err := l.log.Append(session.SerialLookupObserved, session.SerialLookupData{
			Tool:         calls[0].Name,
			Consecutive:  l.serialLookups,
			BatchOffered: l.allows(ctx, tools.BatchToolName),
		}); err != nil {
			return tally, err
		}
	}
	return tally, nil
}

// runCall runs one tool call, or refuses it through the unified admission gate,
// and returns the result the model will be shown plus any fatal recording error.
func (l *Loop) runCall(ctx context.Context, out *Outcome, tally *stepTally, call llm.ToolCallBlock) (tools.Result, error) {
	normalizedArgs, refusal, ok := l.admitCall(ctx, out, tally, scopeTopLevel, "", call.Name, call.Arguments)
	if !ok {
		return tools.Result{IsError: true, Text: refusal}, nil
	}

	if call.Name == tools.BatchToolName {
		// Expanded here, not in a handler: every inner call has to pass the
		// same offered-set, repeat and accounting path as a top-level one,
		// and those live on the loop. Run through the registry pipeline via
		// RunWith so admission, PreExecute, Execute, PostExecute, panic
		// recovery, and scrubbing apply to the outer batch call. See batch.go.
		ranBefore := tally.ran
		var batchProgressed bool
		var batchErr error
		result := l.tools.RunWith(ctx, tools.Call{
			ID: call.ID, Name: call.Name, Arguments: call.Arguments,
		}, func(ctx context.Context, call tools.Call) tools.Result {
			var res tools.Result
			res, batchProgressed, batchErr = l.runBatch(ctx, out, tally, call)
			return res
		})
		if batchErr != nil {
			return result, batchErr
		}
		if ctx.Err() == nil {
			if result.SchemaError {
				tally.schemaErrors++
				tally.recordSchemaErrorTool(call.Name)
			}
			if result.IsError {
				l.containerBreaker.observeFailure()
				if tally.ran == ranBefore {
					tally.circling = true
					tally.forceNoProgress = true
				}
			} else if batchProgressed {
				l.containerBreaker.reset()
			}
		}
		return result, nil
	}

	callCtx := ctx
	if ctx.Err() == nil {
		callCtx = tools.WithView(ctx, tools.View{MaxBytes: l.toolResultCapBytesFor(ctx)})
	}
	result := l.tools.Run(tools.WithDeferredShown(callCtx), tools.Call{
		ID: call.ID, Name: call.Name, Arguments: call.Arguments,
	})
	if result.SchemaError {
		tally.schemaErrors++
		tally.recordSchemaErrorTool(call.Name)
	}
	l.account(out, tally, call.Name, normalizedArgs, result)
	return result, nil
}

// account folds one call that actually ran into the step's tally and the
// turn's outcome, returning whether this call produced observable progress.
// Shared by top-level calls and the calls inside a batch, so the two cannot
// disagree about what counts as progress or as a mutation.
func (l *Loop) account(out *Outcome, tally *stepTally, name string, args []byte, result tools.Result) bool {
	tally.ran++
	if result.SchemaError {
		// Schema validation rejections never reached the handler and must not
		// count as observable progress even when error text varies across steps.
		return false
	}
	progressed := l.progress.observe(name, result)
	if progressed {
		tally.progressed = true
	}
	// Recorded here rather than derived later, and only for calls
	// that actually ran: a refused call changed nothing, and a
	// repeat or stall refusal above never reached a handler.
	if l.progress.mutated(name, result) {
		out.Mutated = true
		l.unchecked = true
		l.repeats.resetExcept(name, args)
		// A call that changed something and named no path leaves
		// effects nothing downstream can enumerate. Recorded here,
		// beside Mutated, because this is the only place that knows
		// both facts about the same call: by the time the paths are
		// merged into out.Wrote, a shell command that wrote nothing
		// is indistinguishable from a native write that reported.
		if len(result.Wrote) == 0 {
			out.UnenumeratedEffects = true
		}
	}
	out.Wrote, out.WroteTruncated = tools.MergeWrites(out.Wrote, out.WroteTruncated, result.Wrote)
	return progressed
}

func schemaNames(schemas []llm.ToolSchema) map[string]struct{} {
	names := make(map[string]struct{}, len(schemas))
	for _, s := range schemas {
		names[s.Name] = struct{}{}
	}
	return names
}

// allows reports whether a call to name may run: the step's request offered it,
// or the registry activated it while this response's earlier calls ran.
//
// The second case keeps an activate-then-use response working: calls run in
// order, so by the time the second one is checked the first has changed what is
// active. It is read through schemas, the same filtered selection the request
// came from, so it cannot widen what the loop's own filters exclude — a
// chat-only run selects nothing, and a read-only or core-only loop selects only
// what it would have offered anyway. A name the request's candidates already
// held but a listener withheld stays refused.
func (l *Loop) allows(ctx context.Context, name string) bool {
	if l.offered == nil {
		return false
	}
	if _, ok := l.offered[name]; ok {
		return true
	}
	if _, withheld := l.candidates[name]; withheld {
		return false
	}
	// A tool the conversation never declared cannot be called: the model was
	// not shown it, so a call to it is not an activate-then-use response.
	if !l.declares(ctx, name) {
		return false
	}
	for _, s := range l.schemas() {
		if s.Name == name {
			return true
		}
	}
	return false
}

// notOfferedText is what the model is told about a call it was not allowed to
// make. A tool that is registered but inactive gets the registry's own hint to
// activate it, but only when the activation tool was itself offered in this step
// and activating it would put it in the request (a core-only loop filters on
// more than activity, and a read-only loop only offers ReadOnly tools, so
// inactive writable tools must not receive an activation hint); otherwise the
// hint would point at something the model cannot call.
func (l *Loop) notOfferedText(name string) string {
	if note, ok := l.activationNote(name); ok {
		return note
	}
	note := ""
	if len(l.offered) == 0 {
		note = "; this request offered no tools"
	}
	return fmt.Sprintf("tool %q was not offered in this step, so it was not run. Call only the tools currently available to you%s.",
		boundField(name), note)
}

// activationWidens reports whether a call to the activation tool in this step
// can put an activated tool into the next request: the step offered the
// activation tool, and no core-only filter (static or turn-scoped) would drop
// what it activates.
func (l *Loop) activationWidens() bool {
	_, offered := l.offered[tools.ActivateToolName]
	return offered && !l.coreToolsOnly() && l.tools != nil
}

// activationNote is the registry's hint to activate name, and whether
// activating it in this step would put it in the next request: the activation
// tool was offered and widens the request, and name is registered and inactive
// (and ReadOnly, in a read-only loop, which offers nothing else).
func (l *Loop) activationNote(name string) (string, bool) {
	if !l.activationWidens() {
		return "", false
	}
	if l.cfg.ReadOnly {
		return l.tools.InactiveReadOnlyNote(name)
	}
	return l.tools.InactiveNote(name)
}

// stepOffer is what this step put in front of the model, as a handler sees it
// through tools.OfferFrom. It is read off l.offered, the request as finally
// shaped, so a listener or a turn-scoped narrowing that withheld a tool
// withheld it from every routing hint too, and a tool counts as activatable by
// the same rule notOfferedText applies, so a hint to activate a tool is given
// exactly where the loop would itself give it.
func (l *Loop) stepOffer() tools.Offer {
	names := make([]string, 0, len(l.offered))
	for name := range l.offered {
		names = append(names, name)
	}
	return tools.NewOffer(names, func(name string) bool {
		_, ok := l.activationNote(name)
		return ok
	})
}

// recordCall records what the gate made of one top-level call, any grant it
// applied, and the result the model is shown.
func (l *Loop) recordCall(out *Outcome, call llm.ToolCallBlock, result tools.Result) error {
	return l.recordCallOutcome(out, scopeTopLevel, call.ID, call.Name, result)
}

func (l *Loop) appendEvent(t session.Type, payload any) (session.Event, error) {
	if l.appendLog != nil {
		return l.appendLog(t, payload)
	}
	return l.log.Append(t, payload)
}

// recordPolicy writes what the gate made of one call — a denial, a
// qualification, a grant — as its own events. They are evidence, not wire: the
// session projection never turns them into messages, so a call inside a batch,
// which has no tool_use block of its own, can be recorded here under its
// derived ID without leaving an orphan for a provider to reject.
func (l *Loop) recordPolicy(out *Outcome, id llm.CallID, name string, result tools.Result) error {
	// A gate decision is recorded as its own event *in addition to*
	// the tool result, so the evidence trail explains the outcome
	// without the model-facing result having to carry policy detail.
	//
	// Blocked is the gate's own verdict, and the only thing that says
	// a call was refused. The loop used to infer it, first from Rule
	// alone and then from Rule with IsError, and both readings were
	// wrong in the same direction. A Rule means policy decided, not
	// which way — devcouncil.annotate puts one on *allowed* results
	// too, naming the rule that would have blocked a write the posture
	// or a grant let through. Adding IsError narrowed the misread
	// without closing it: a command the gate allowed under a demotion
	// and which then failed on its own exit code has both, and a yolo
	// run — in which nothing can be refused by construction — reported
	// it as "refused by the gate".
	//
	// Blocked first, because a refusal is a refusal however many other
	// qualifications it also carries; under a disabled hard-rule set an
	// enforcing soft rule can refuse a call whose Degraded list is not
	// empty, and that is still a denial.
	if result.PipelinePanic != "" {
		// Ahead of Qualified: a stage that could not finish did not
		// allow anything, and "allowed but not on the rules alone" is
		// the opposite of what happened.
		out.Panicked++
		// Still recorded, and deliberately as a qualification. Taking
		// this case away from Qualified() also took its log entry, and
		// that entry was the only durable trace — Outcome.Panicked is
		// in memory and the stack goes to stderr, so a resumed or
		// replayed session showed nothing at all. tools.stagePanic's
		// own comment asserts the log records this; the record is what
		// keeps that true. The claim it makes is exactly right here:
		// this outcome was not reached by the rules running cleanly.
		if _, err := l.appendEvent(session.PolicyQualified, session.QualificationData{
			ToolCallID: id, Tool: name,
			Reason: result.Text, Degraded: result.Degraded,
			QualificationKind: QualificationDegraded,
		}); err != nil {
			return err
		}
	} else {
		// Multi-target tools (such as an all-servers MCP survey) attach one
		// Denial per refused target. Recording result.Denials when non-empty
		// and falling back to the scalar result.Blocked otherwise avoids
		// double-counting when both are set.
		if len(result.Denials) > 0 {
			for _, d := range result.Denials {
				out.Denied++
				if _, err := l.appendEvent(session.PolicyDenied, session.DenialData{
					ToolCallID: id, Tool: name,
					Rule: d.Rule, Severity: d.Severity, Reason: d.Reason,
				}); err != nil {
					return err
				}
			}
		} else if result.Blocked {
			out.Denied++
			reason := result.PolicyReason
			if reason == "" {
				reason = result.Text
			}
			if _, err := l.appendEvent(session.PolicyDenied, session.DenialData{
				ToolCallID: id, Tool: name,
				Rule: result.Rule, Severity: result.Severity, Reason: reason,
			}); err != nil {
				return err
			}
		}
		// Keep PolicyQualified recording intact when a partial multi-target
		// call has both qualified allows and target refusals, while still
		// excluding fully blocked calls that also carry Degraded notes.
		if !result.Blocked && result.Qualified() {
			out.Qualified++
			kind := session.ClassifyQualification(result.Severity, result.Demoted, result.Widened, result.GrantID, len(result.Grants) > 0, result.Degraded)
			if kind != "" {
				if out.QualifiedByKind == nil {
					out.QualifiedByKind = make(map[QualificationKind]int)
				}
				out.QualifiedByKind[kind]++
			}
			if kind != QualificationHardRule && session.HardRulesOff(result.Degraded) {
				out.HardRulesOff++
			}
			if _, err := l.appendEvent(session.PolicyQualified, session.QualificationData{
				ToolCallID: id, Tool: name,
				Rule: result.Rule, Severity: result.Severity, Reason: result.PolicyReason,
				Demoted: result.Demoted, Widened: result.Widened, Degraded: result.Degraded,
				QualificationKind: kind,
			}); err != nil {
				return err
			}
		}
	}
	if len(result.Grants) > 0 {
		grantReason := result.PolicyReason
		if grantReason == "" {
			grantReason = result.Text
		}
		for _, g := range result.Grants {
			target := g.Target
			if target == "" {
				target = name
			}
			rule := g.Rule
			if rule == "" {
				rule = result.Rule
			}
			if _, err := l.appendEvent(session.GrantApplied, session.GrantData{
				GrantID: g.GrantID, GrantedBy: g.GrantedBy,
				Rule: rule, Target: target, Reason: grantReason,
			}); err != nil {
				return err
			}
		}
	} else if result.GrantID != "" {
		grantReason := result.PolicyReason
		if grantReason == "" {
			grantReason = result.Text
		}
		if _, err := l.appendEvent(session.GrantApplied, session.GrantData{
			GrantID: result.GrantID, GrantedBy: result.GrantedBy,
			Rule: result.Rule, Target: name, Reason: grantReason,
		}); err != nil {
			return err
		}
	}
	return nil
}

// chargeStep spends the step's cost from the turn's budget, and raises the
// reasoning tier when the step showed the turn going in circles.
func (l *Loop) chargeStep(out *Outcome, calls, malformed int, tally stepTally) {
	// The step is charged here, before any path that leaves the iteration,
	// so no route through the loop can take a step without paying for it.
	cost, noProgress := l.progress.endStepWith(calls, tally.ran, malformed, tally.progressed, tally.forceNoProgress)
	out.BudgetSpent += cost
	if noProgress {
		out.NoProgressSteps++
	}

	// The turn has demonstrated that the tier it is running at is not
	// getting it anywhere, so the next request buys one rung more thinking.
	// Charged against the same evidence the refusal above was made on, and
	// never on a turn that is still getting somewhere: see agent/effort.go.
	//
	// Both halves are required. A refusal says the model asked for
	// something it had already been given; the absence of progress says
	// nothing else in the step made up for it. A step that refused a repeat
	// and still moved the work forward is a model correcting itself, which
	// is the behaviour this must not tax.
	if tally.circling && !tally.progressed {
		if next, ok := l.effortPlan.Next(l.effort); ok {
			l.effort = next
			out.EffortTo = next
			out.EffortRaised++
		}
	}
}

// EmptyBouncePrompt returns the harness recovery prompt used when a model step
// produced no visible answer or tool call (e.g., a reasoning-only turn). When
// truncated is true, the prompt acknowledges that generation hit the output
// limit before emitting visible text rather than asking the model to continue
// text that was never shown.
func EmptyBouncePrompt(truncated bool) string {
	if truncated {
		return "Your previous response hit the output limit before producing a visible answer. " +
			"Provide your final answer now — concisely, without extended reasoning."
	}
	return "Your previous response produced no visible answer or tool call. " +
		"Provide your final answer now, or call a tool if more work is needed."
}

// TruncatedBouncePrompt returns the harness continuation prompt used when a
// model step stopped at the output limit after producing partial visible text.
func TruncatedBouncePrompt() string {
	return "Your previous answer stopped at the output limit, so it is cut off rather " +
		"than complete. Finish it — briefly. Do not restate what you already said."
}

// emptyAssistantPlaceholder returns a concise, sendable assistant placeholder
// logged before a bounce UserMessage when the model's step carried no sendable
// non-reasoning blocks (for example, a reasoning-only turn), preserving
// alternating user/assistant/user roles after reasoning is stripped.
func emptyAssistantPlaceholder(truncated bool) string {
	if truncated {
		return "[no visible response; output limit reached during reasoning]"
	}
	return "[no visible response]"
}

// closeOrBounce handles a step whose response made no tool calls: the turn
// looks finished, and the terminal checkpoint decides whether it is. It
// reports stop when the turn ends here, and false when the checkpoint sent it
// back for another step.
func (l *Loop) closeOrBounce(ctx context.Context, out *Outcome, turn int, response llm.Response, emptyBounced *bool, truncatedBounces *int) (bool, error) {
	// Not always a natural stop. A response with no tool calls that
	// stopped on the output cap did not finish — it ran out of room
	// mid-sentence — and the break below would end the turn as though
	// it had. Recorded before the checkpoint, which may yet keep the
	// turn open and let a later step finish the answer properly.
	out.FinalTruncated = l.hitOutputCap(ctx, response)
	// Asked of the response itself rather than of the stop reason, so
	// a server that mislabels why it stopped cannot turn a dead end
	// into a clean finish. Reasoning does not count as an answer: it is
	// stripped before the caller ever sees the message.
	out.FinalEmpty = strings.TrimSpace(response.Message.Text()) == ""

	// Natural stop. The terminal checkpoint may keep the turn open —
	// a verification gate that wants one more step, for instance.
	//
	// Cancellation short-circuits it. A cancelled turn is the operator
	// saying stop, and a bounce fired on the way out would spend
	// another model call on work nobody is waiting for. Checked before
	// the listeners run rather than after, so a sensor that shells out
	// is not started either.
	if err := ctx.Err(); err != nil {
		l.markCheckpointMissed(out)
		return true, err
	}
	checkpoint := &TurnStopping{
		Turn: turn, Steps: out.Steps, Response: response,
		Mutated: out.Mutated, Wrote: out.Wrote,
		WroteTruncated:      out.WroteTruncated,
		UnenumeratedEffects: out.UnenumeratedEffects,
		Truncated:           out.FinalTruncated, Empty: out.FinalEmpty,
		Bounce: out.Bounces, Circling: out.Repeated + out.Stalled,
	}
	listenerFailed, err := l.consult(ctx, out, checkpoint)
	if err != nil {
		return false, err
	}
	if listenerFailed {
		return true, nil
	}
	inject := strings.TrimSpace(checkpoint.Inject)
	// Bounded empty-answer fallback: when a response carried no visible text
	// (e.g., a reasoning-only turn) and no TurnStopping listener injected a
	// recovery prompt, ask once for a visible answer. Exhausted zero-token
	// null responses (isNullResponse) are handled by their own retry loop and
	// are deliberately excluded here.
	if inject == "" && out.FinalEmpty && !isNullResponse(response) && !*emptyBounced {
		inject = EmptyBouncePrompt(out.FinalTruncated)
	}
	// Bounded truncated-answer fallback: when a response stopped at the output
	// cap with partial visible text and no TurnStopping listener injected a
	// continuation prompt, ask the model to finish it. Bounded by both the
	// per-turn counter and MaxCheckpointBounces; allowing the check through at
	// *truncatedBounces == MaxCheckpointBounces lets the MaxCheckpointBounces
	// guard below record BouncesExhausted when truncation persists.
	if inject == "" && out.FinalTruncated && !out.FinalEmpty && !isNullResponse(response) && *truncatedBounces <= MaxCheckpointBounces {
		inject = TruncatedBouncePrompt()
	}
	if inject == "" {
		return true, nil
	}
	// Asked again after the listeners rather than only before them. A
	// sensor that shells out is exactly the place a turn gets
	// cancelled, and honouring an inject decided before the cancel
	// would spend the model call the cancel was meant to stop.
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if out.Bounces >= MaxCheckpointBounces {
		// Still asking, out of budget. The turn ends, and the outcome
		// says the check was not satisfied — the alternative is a turn
		// that looks complete because the thing objecting to it ran out
		// of ways to object.
		out.BouncesExhausted = true
		return true, nil
	}
	// When the step carried no sendable non-reasoning blocks (e.g., a
	// reasoning-only turn), stripping non-replayable reasoning would drop the
	// assistant turn and merge the bounce UserMessage into the prior user turn.
	// Logging a concise harness-origin assistant placeholder keeps alternating
	// user/assistant/user roles in the durable log and on the wire, matching
	// reportMalformed.
	if !hasSendableNonReasoning(response.Message) {
		if _, err := l.log.Append(session.AssistantMessage, session.MessageData{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: emptyAssistantPlaceholder(out.FinalTruncated)}},
			},
			Origin: session.OriginHarness,
		}); err != nil {
			return false, err
		}
	}
	// The loop appends, not the listener. A user-role message is the
	// only model-visible slot a natural stop leaves — there is no tool
	// call to answer, so an orphan tool result would break projection —
	// and the origin marks it as the harness's own words so no face
	// attributes it to the operator.
	if _, err := l.log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: inject}},
		},
		Origin: session.OriginHarness,
	}); err != nil {
		return false, err
	}
	if out.FinalEmpty {
		*emptyBounced = true
	} else if out.FinalTruncated {
		*truncatedBounces++
	}
	out.Bounces++
	return false, nil
}

// checkRegistered marks a bus that has a check on its checkpoint, as opposed to
// an observer of it. It is never dispatched; only its listener count is read.
type checkRegistered struct{}

// OnCheck registers fn as the turn's end-of-turn check: it is a TurnStopping
// listener, and it also tells the loop a check is owed, so a turn that ends
// before the checkpoint can say the check never ran. A plain bus.OnSerial
// listener on *TurnStopping is an observer and owes nothing.
func OnCheck(b *bus.Bus, fn func(context.Context, *TurnStopping) error) (bus.Dispose, error) {
	disposeFn, err := bus.OnSerial(b, fn)
	if err != nil {
		return nil, err
	}
	disposeMark, err := bus.OnSerial(b, func(context.Context, *checkRegistered) error { return nil })
	if err != nil {
		_ = disposeFn()
		return nil, err
	}
	return func() error {
		return errors.Join(disposeFn(), disposeMark())
	}, nil
}

// markCheckpointMissed records that the turn is ending without its terminal
// checkpoint having judged the changes it made, and leaves the same verify/report
// entry a failed checkpoint does. Only a turn that changed something owes a
// check, and only a loop with a registered check (OnCheck) has one to owe; a
// verdict already reached (an earlier bounce's failure) stands.
//
// A log that cannot take the entry does not change how the turn ended: the
// original status stands and the failure rides on the outcome
// (InterruptLogFailed), so an exit decided elsewhere is not rewritten by it.
func (l *Loop) markCheckpointMissed(out *Outcome) {
	if !out.Mutated || out.Sensor != SensorNone || bus.Listeners[*checkRegistered](l.bus) == 0 {
		return
	}
	out.Sensor = SensorInterrupted
	l.unchecked = false
	if err := l.recordCheckpointReport(out, SensorInterrupted,
		"the turn ended before its end-of-turn check ran, so this turn's changes were never checked"); err != nil {
		out.InterruptLogFailed = err.Error()
	}
}

// endedByError is how a step's failure leaves Run. A turn that was cancelled
// before its checkpoint, having changed something, is marked interrupted like
// one that hit the step ceiling; the error it returns is untouched.
func (l *Loop) endedByError(ctx context.Context, out *Outcome, err error) (Outcome, error) {
	out.ContextOverflowed = l.overflowed
	if ctx.Err() != nil {
		l.markCheckpointMissed(out)
	}
	return *out, err
}

// recordCheckpointReport is the one writer of a checkpoint-sourced verify/report
// entry: the turn closed without a verdict from its check, and the log says why.
func (l *Loop) recordCheckpointReport(out *Outcome, verdict SensorVerdict, reason string) error {
	_, err := l.log.Append(session.VerifyReport, session.VerifyReportData{
		Verdict:  string(verdict),
		Source:   "checkpoint",
		Paths:    out.Wrote,
		Degraded: []string{reason},
		Bounce:   out.Bounces,
	})
	return err
}

// consult runs the terminal checkpoint's listeners and folds what they
// concluded into the outcome. It reports whether a listener failed, in which
// case the turn is closed and the failure is on the outcome and in the log.
func (l *Loop) consult(ctx context.Context, out *Outcome, checkpoint *TurnStopping) (listenerFailed bool, err error) {
	if listenerErr := bus.Serial(l.bus, ctx, checkpoint); listenerErr != nil {
		// The listener failed. It did not ask for another step, and
		// re-sending an identical history is not a recovery — it is
		// the same request with the same answer, charged again. So the
		// turn closes, and closes loudly: a check that was owed and
		// could not be completed is degraded, never a pass. What this
		// returns is the log's own failure to say so, if it has one.
		out.Sensor = SensorDegraded
		l.unchecked = false
		appendErr := l.recordCheckpointReport(out, SensorDegraded,
			"the terminal checkpoint failed: "+listenerErr.Error())
		return appendErr == nil, appendErr
	}
	if checkpoint.Verdict != "" {
		out.Sensor = checkpoint.Verdict
		if !checkpoint.Unexamined {
			l.unchecked = false
		}
	}
	return false, nil
}

// finalCheck gives a turn that the step ceiling ended, with changes the last
// verdict had not seen, the check it was owed. It cannot send the turn back:
// there is no step left to send it to, so the verdict is the whole product.
// It reports whether the check was run. A cancelled context is not run: that
// is left to markCheckpointMissed or sealUnchecked, which say the check did not
// run rather than starting a verifier nobody is waiting for.
func (l *Loop) finalCheck(ctx context.Context, out *Outcome, turn int) (ran bool, err error) {
	if !l.cfg.EndOfTurnCheck || !out.Mutated || !l.unchecked {
		return false, nil
	}
	select {
	case <-ctx.Done():
		return false, nil
	default:
	}
	_, err = l.consult(ctx, out, &TurnStopping{
		Turn: turn, Steps: out.Steps,
		Mutated: out.Mutated, Wrote: out.Wrote,
		WroteTruncated:      out.WroteTruncated,
		UnenumeratedEffects: out.UnenumeratedEffects,
		Bounce:              out.Bounces, Circling: out.Repeated + out.Stalled,
		Final: true,
	})
	return true, err
}

// sealUnchecked is the loop's guarantee that a turn which changed something
// does not end without a verdict about it. Every exit that did not reach the
// terminal checkpoint — a provider error, a failed append, a cancellation —
// lands here, and the turn is recorded as degraded: the check was owed and did
// not run. The reason names the kind of exit and not its text, which can carry
// a provider's response and has no business in a verification record.
func (l *Loop) sealUnchecked(ctx context.Context, out *Outcome, runErr *error) {
	if !l.cfg.EndOfTurnCheck || !out.Mutated || !l.unchecked {
		return
	}
	reason := "the end-of-turn check was owed and did not run"
	switch {
	case *runErr != nil:
		reason += ": the turn failed before it ended"
	case ctx.Err() != nil:
		reason += ": the turn was cancelled"
	default:
		reason += ": no checkpoint listener reported a verdict"
	}
	out.Sensor = SensorDegraded
	l.unchecked = false
	if _, err := l.log.Append(session.VerifyReport, session.VerifyReportData{
		Verdict: string(SensorDegraded),
		Source:  "not run",
		Paths:   out.Wrote,
		Degraded: []string{
			reason + ", so this turn's changes were not verified",
		},
		Bounce: out.Bounces,
	}); err != nil && *runErr == nil {
		*runErr = err
	}
}

// maxOverflowRetries bounds how many times a single step retries after a
// server context-length refusal with emergency compaction.
const maxOverflowRetries = 2

// maxNullRetries bounds how many times a turn will re-ask for a response that
// carried nothing. Three, because the condition is transient and uncorrelated
// in what was measured — a fourth consecutive null is a provider that is not
// going to answer, and spending the whole step budget discovering that helps
// nobody.
const maxNullRetries = 3

// maxPauses bounds how many times a turn continues a provider-hosted tool loop
// that paused. Past it the turn ends on llm.StopPause and says so, unfinished.
const maxPauses = 4

// maxMalformedRetries bounds how many consecutive malformed-only steps a turn
// will retry before stopping early.
const maxMalformedRetries = DefaultMaxMalformedRetries

// DefaultMaxMalformedRetries is how many consecutive malformed-only steps a
// turn tolerates before terminating with Outcome.MalformedExhausted; it is what
// Config.MaxMalformedRetries means when left at zero.
const DefaultMaxMalformedRetries = 3

const (
	// DefaultMaxStreamRetriesPerStep bounds how many times one step retries
	// after a retryable mid-stream failure.
	DefaultMaxStreamRetriesPerStep = 2
	// DefaultMaxStreamRetriesPerTurn bounds total mid-stream retries across a
	// single turn.
	DefaultMaxStreamRetriesPerTurn = 4
	// DefaultStreamRetryBaseDelay is the initial exponential backoff delay
	// before retrying a failed stream.
	DefaultStreamRetryBaseDelay = 500 * time.Millisecond
	// DefaultStreamRetryMaxDelay caps exponential backoff between stream
	// retries.
	DefaultStreamRetryMaxDelay = 8 * time.Second
	// DefaultStreamRetryJitter is the symmetric jitter fraction applied to
	// stream retry backoff delays.
	DefaultStreamRetryJitter = 0.2
)

// isRetryableStreamError reports whether err is a transient mid-stream failure
// (a retryable in-stream *transport.Error such as TruncatedStream, or a
// *transport.ErrStalled timeout) that is safe to retry before the assistant
// message is committed. Context cancellations and deadlines are never retried.
func isRetryableStreamError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var stalled *transport.ErrStalled
	if errors.As(err, &stalled) {
		return true
	}
	var te *transport.Error
	if errors.As(err, &te) {
		return te.Retryable() && te.InStream()
	}
	return false
}

// streamRetryReason produces a bounded, human-readable summary of a retried
// mid-stream error for the durable session log and live UI notice.
func streamRetryReason(err error) string {
	var stalled *transport.ErrStalled
	if errors.As(err, &stalled) {
		if stalled.BeforeFirstToken {
			return fmt.Sprintf("stream stalled before first token after %s", stalled.Idle)
		}
		return fmt.Sprintf("stream stalled between tokens after %s", stalled.Idle)
	}
	return boundField(err.Error())
}

// streamRetryDelay computes exponential backoff with symmetric jitter for a
// 1-based mid-stream retry attempt.
func (l *Loop) streamRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := l.cfg.StreamRetryBaseDelay
	if base <= 0 {
		base = DefaultStreamRetryBaseDelay
	}
	delay := float64(base) * math.Pow(2, float64(attempt-1))
	if maxDelay := l.cfg.StreamRetryMaxDelay; maxDelay > 0 && delay > float64(maxDelay) {
		delay = float64(maxDelay)
	}
	j := l.cfg.StreamRetryJitter
	if j < 0 || math.IsNaN(j) {
		j = 0
	} else if j > 1 {
		j = 1
	}
	if j > 0 {
		rand01 := l.streamRetryRand
		if rand01 == nil {
			rand01 = rand.Float64
		}
		spread := delay * j
		delay = delay - spread/2 + rand01()*spread
	}
	if delay < 0 {
		return 0
	}
	return time.Duration(delay)
}

// waitForStreamRetry waits for d or exits immediately if ctx is canceled.
func (l *Loop) waitForStreamRetry(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l.streamRetrySleep != nil {
		return l.streamRetrySleep(ctx, d)
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// isNullResponse reports a response the server completed having generated
// nothing: no text, no tool call (valid or malformed), and no output tokens.
//
// All of these are required. Reasoning alone does not make a response non-null —
// it is stripped before the caller sees it — and a response with tool calls
// (including malformed tool calls that failed reconstruction) counts as model
// output even with no prose or usage counts. The output-token check is what
// keeps a deliberate empty answer, if a model ever gives one, from being retried
// forever: a model that generated tokens said something, whatever it was.
func isNullResponse(r llm.Response) bool {
	// Any content block at all — including a reasoning block — means the model
	// produced something. Reasoning is not an *answer*, which is why FinalEmpty
	// discounts it, but it is work: it was generated and it was billed, and
	// asking again would throw it away and pay for the replacement. The two
	// questions are genuinely different and were briefly conflated here, which
	// turned "the model thought and had nothing to say" — a real state the
	// turn's terminal checkpoint exists to handle — into a retry.
	//
	// Malformed tool calls also mean the server emitted something that belongs
	// in malformed-call handling, even if the server reported zero output tokens.
	if len(r.Message.Content) > 0 || len(r.Malformed) > 0 {
		return false
	}
	// And no tokens of any kind. This is the shape the live endpoint sends:
	// status "completed", total_output_tokens 0, total_thought_tokens 0, not a
	// single step carrying content.
	return r.Usage.OutputTokens == 0 && r.Usage.ReasoningTokens == 0
}

// step runs one model call and records it.
func (l *Loop) step(ctx context.Context, prepared preparedHistory) (llm.Response, error) {
	request, err := l.assembleRequest(ctx, prepared)
	if err != nil {
		return llm.Response{}, err
	}
	return l.sendRequest(ctx, request)
}

// sendRequest streams an already-assembled request and commits deferred OnShown
// callbacks only once the stream succeeds.
func (l *Loop) sendRequest(ctx context.Context, request llm.Request) (llm.Response, error) {
	resp, err := l.streamResponse(ctx, request)
	if err != nil {
		// The partial usage a failed stream reported travels with the error.
		return resp, err
	}
	l.commitPendingShown()
	return resp, nil
}

// assembleRequest builds the request one step sends from the already-prepared
// history, records stale/provenance drops once, shapes it through the
// llm/request waterfall, and checks it before anything goes on the wire.
func (l *Loop) assembleRequest(ctx context.Context, prepared preparedHistory) (llm.Request, error) {
	schemas := l.schemas()
	if l.wire.Frame == nil {
		// A request assembled outside a turn (Run settles the frame first).
		if err := l.settleFrame(ctx); err != nil {
			return llm.Request{}, err
		}
	}

	request := l.newRequest(prepared.messages, schemas, l.effort)

	shaped, err := bus.Waterfall(l.bus, LLMRequest{Ctx: ctx, Request: request})
	if err != nil {
		return llm.Request{}, err
	}
	request = shaped.Request

	// Stage 2 (late wire tool lowering): lower ToolCallBlock and
	// ToolResultBlock entries into <tool_call>/<tool_response> text only after
	// compaction, eviction, PreStep, and LLMRequest waterfall passes have
	// finalized the structured history, offered tools, and NoToolCalls.
	// Lowering runs before recordPreparedDrops so emptied reasoning-only
	// assistant messages between a lowered tool result and a following user
	// message record MergedAdjacentUser accurately.
	textOnlyTools := llm.RequiresTextOnlyToolHistoryForRequest(ctx, l.cfg.Provider, request)
	if !prepared.customPrepared && textOnlyTools {
		if sameMessageSlice(request.Messages, prepared.messages) {
			replay := prepared.replay
			if replay.Messages == nil && len(prepared.messages) > 0 {
				replay = llm.ReplayHistory{Messages: prepared.messages, Drops: prepared.drops}
			}
			prepared.messages, prepared.drops = replay.LowerToolHistoryForRequest(ctx, l.cfg.Provider, request)
			request.Messages = prepared.messages
		} else {
			replay := llm.ReplayHistory{Messages: request.Messages, Drops: prepared.drops}
			request.Messages, prepared.drops = replay.LowerToolHistoryForRequest(ctx, l.cfg.Provider, request)
		}
	}

	if err := l.recordPreparedDrops(prepared); err != nil {
		return llm.Request{}, err
	}

	// The offered set is read off the request as finally shaped, not off the
	// schemas computed above: a listener that narrowed the tools narrowed what
	// the model may run, and the set enforced must be the set that goes out.
	// Where the conversation's wire frame is sent, the shaped tools only decide
	// what is offered; the tools on the wire are the declared set.
	request, l.offered, err = l.freezeRequest(ctx, request)
	if err != nil {
		return llm.Request{}, err
	}
	l.candidates = schemaNames(schemas)

	// Assembly-time capability check, when a registry is available: an
	// impossible request fails here rather than as a 400 mid-turn.
	if l.cfg.Registry != nil {
		if _, _, err := l.cfg.Registry.Resolve(l.cfg.Provider.Name(), request); err != nil {
			return llm.Request{}, err
		}
	}

	if l.cfg.AssertInvariant {
		if err := session.AssertModelVisibleFor(l.log, request.Messages, textOnlyTools); err != nil {
			return llm.Request{}, err
		}
	}
	return request, nil
}

// newRequest is the one place a request's fields are assembled from the
// loop's configuration.
func (l *Loop) newRequest(messages []llm.Message, schemas []llm.ToolSchema, effort string) llm.Request {
	req := llm.Request{
		Model:     l.cfg.Model,
		System:    l.cfg.SystemPrompt,
		Messages:  messages,
		Tools:     schemas,
		MaxTokens: l.cfg.MaxTokens,
		Effort:    effort,
	}
	if l.sessionID != "" {
		if l.log != nil {
			req.CallIDPrefix = fmt.Sprintf("%s_t%d_s%d", l.sessionID, l.log.Turn(), l.log.Step())
		} else {
			req.CallIDPrefix = l.sessionID
		}
	}
	return req
}

// openingEffort is the tier a turn's first request carries: the configured one.
// l.effort starts there when a turn opens and only rises inside the turn, when it
// is shown to be circling (see agent/effort.go), so a request sized before the
// turn starts takes it from here and not from l.effort, which still holds the
// last turn's escalation until the next turn resets it.
func (l *Loop) openingEffort() string { return l.cfg.Effort }

// Draft is the request a turn opened with user would send first, before the
// waterfalls that reshape it: the same model, system prompt, tool schemas and
// output bound. It runs nothing and records nothing.
//
// It exists so a request can be sized before its turn starts — a fan-out is
// admitted against a spend cap on what its children's first requests will
// reserve, and that has to be known while the answer can still be "start
// none".
//
// Where the conversation's wire frame is sent, the system prompt and tools are
// the frame's, as the turn's settleFrame will leave it (planFrame is the one
// rule), because that is what the request carries: sizing from this Loop's own
// prompt and tool set would size a request nobody sends. It does not predict the
// mid-conversation notice a differing prompt appends.
func (l *Loop) Draft(ctx context.Context, user llm.Message) llm.Request {
	request := l.newRequest([]llm.Message{user}, l.schemas(), l.openingEffort())
	if system, tools, ok := l.draftFrame(ctx); ok {
		request.System, request.Tools = system, tools
	}
	return request
}

// partialResponse reads any usage the stream already observed before failing.
func partialResponse(stream llm.Stream) llm.Response {
	reporter, ok := stream.(llm.UsageReporter)
	if !ok {
		return llm.Response{}
	}
	partial, ok := reporter.UsageSoFar()
	if !ok {
		return llm.Response{}
	}
	return llm.Response{Usage: partial}
}

// appendAssistantMessage records the settled assistant message in the session
// log and tracks its tool calls as open only after the append succeeds.
func (l *Loop) appendAssistantMessage(response llm.Response) error {
	if _, err := l.log.Append(session.AssistantMessage,
		session.MessageData{Message: response.Message}); err != nil {
		return err
	}
	l.openCalls = l.openCalls[:0]
	for _, call := range response.Message.ToolCalls() {
		l.openCalls = append(l.openCalls, call.ID)
	}
	return nil
}

// streamResponse sends the request, records every chunk as it arrives, and
// returns the settled response the stream assembled.
func (l *Loop) streamResponse(ctx context.Context, request llm.Request) (llm.Response, error) {
	return l.stream(ctx, request, func(chunk llm.Chunk) error {
		_, err := l.log.Append(session.AssistantChunk, chunk)
		return err
	})
}

// stream sends the request, hands every chunk to onChunk as it arrives, and
// feeds the server's own prompt count back to the estimator.
func (l *Loop) stream(ctx context.Context, request llm.Request, onChunk func(llm.Chunk) error) (resp llm.Response, retErr error) {
	// Held so the server's own prompt_tokens can be compared against it below.
	// The estimate is over the request as finally shaped, after every waterfall
	// — comparing against anything else would be measuring a prompt that was
	// not sent.
	reqModel := request.Model
	if reqModel == "" {
		reqModel = l.cfg.Model
	}
	target := CompactionTarget{
		Provider:            l.cfg.Provider,
		Model:               reqModel,
		TextOnlyToolHistory: false,
	}
	reqForMode := request
	reqForMode.Model = reqModel
	if llm.RequiresTextOnlyToolHistoryForRequest(ctx, l.cfg.Provider, reqForMode) {
		if l.wireTokenCache.imageOwner == nil {
			l.wireTokenCache.imageOwner = &l.tokenCache
		}
		l.lastEstimate = l.wireTokenCache.CountRequestTokensFor(request.System, request.Tools, request.Messages, target)
	} else {
		l.lastEstimate = l.tokenCache.CountRequestTokensFor(request.System, request.Tools, request.Messages, target)
	}

	stream, err := l.cfg.Provider.Stream(ctx, request)
	if err != nil {
		return llm.Response{}, err
	}
	defer func() {
		if closeErr := stream.Close(); closeErr != nil {
			retErr = errors.Join(retErr, closeErr)
		}
	}()

	for {
		chunk, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return partialResponse(stream), err
		}
		if err := onChunk(chunk); err != nil {
			return partialResponse(stream), err
		}
	}

	response, err := stream.Response()
	if err != nil {
		if hasUsage(response.Usage) {
			return llm.Response{Usage: response.Usage}, err
		}
		return partialResponse(stream), err
	}
	// The server counted the prompt with the real tokenizer. Feeding that back
	// is what moves the budget off a byte heuristic and onto the truth.
	l.calib.Observe(l.lastEstimate, response.Usage.InputTokens)
	return response, nil
}
