// Package tools is the tool registry and its guarded execution pipeline.
//
// The pipeline is three waterfalls around a tool body:
//
//	tools/pre-execute   approval, policy, budget — may deny or rewrite
//	tools/execute       around-dispatch: timeouts, retries, metrics
//	tools/post-execute  redaction, truncation, added context
//
// A pre-execute listener that returns without calling next short-circuits: the
// tool body never runs and the loop is not told which listener decided.
//
// What that seam is NOT, despite what this comment used to say: it is not where
// the policy gate lives. The DevCouncil write gate is enforced per handler —
// each of writeFile, patchFile, deleteFile and execCommand calls it directly —
// and nothing in production registers a pre-execute listener at all. The
// paragraph describing the gate and an approval prompt sitting side by side as
// ordinary listeners described a design, in the present tense, that was never
// built.
//
// It is corrected rather than deleted because the difference matters to anyone
// reasoning about where a refusal can come from. A reader who believed this
// would look for the gate here, find nothing, and conclude that writes are
// ungated — or, worse, add a second gate at this seam beside the one that is
// already deciding. The waterfall is real and is used for redaction and
// panic containment; the gate is in the handlers.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/internal/schemaval"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Group constants for logical categorization of tools.
const (
	GroupCore      = "core"
	GroupTask      = "task"
	GroupGit       = "git"
	GroupDev       = "dev"
	GroupWork      = "work"
	GroupNav       = "nav"
	GroupNavLegacy = "nav_legacy"
	GroupSubagent  = "subagent"
	GroupMCP       = "mcp"
	GroupArtifact  = "artifact"
	GroupQuestion  = "question"
	// GroupWeb is documentation lookup over the network. It is its own group
	// because it is the only one whose results come from outside this machine,
	// and an operator deciding what a child may reach needs to be able to name
	// that separately from everything else.
	GroupWeb = "web"
)

// Profile selects how many tool schemas a session exposes up front.
type Profile string

const (
	// ProfileMinimal starts dynamic mode with only bootstrap (!Extended) tools
	// and discovery tools active.
	ProfileMinimal Profile = "minimal"
	// ProfileStandard starts dynamic mode with bootstrap tools plus common
	// everyday extended groups (git, nav) active.
	ProfileStandard Profile = "standard"
	// ProfileFull disables dynamic mode, exposes every registered tool, and
	// omits discovery tools (devcouncil_search_tools, devcouncil_activate_tools).
	ProfileFull Profile = "full"
)

// IsDynamic reports whether the profile uses dynamic tool activation.
func (p Profile) IsDynamic() bool {
	return p == ProfileMinimal || p == ProfileStandard
}

// standardProfileGroups are the extended groups activated up front under
// ProfileStandard.
var standardProfileGroups = []string{GroupGit, GroupNav}

// ActivationEvent describes a change to the active dynamic tool set.
type ActivationEvent struct {
	Activated bool
	Tools     []string
	Groups    []string
	Reason    string
}

// ActivationResult describes the newly active tools produced by ActivateDetailed.
type ActivationResult struct {
	// Activated lists all newly active tools (Direct + Prerequisites, sorted).
	Activated []string
	// Direct lists requested tools that became newly active (sorted).
	Direct []string
	// Prerequisites lists transitive Requires tools that became newly active (sorted).
	Prerequisites []string
}

// ToolSummary is a compact descriptive summary of a registered tool for discovery.
type ToolSummary struct {
	Name        string `json:"name"`
	Server      string `json:"server,omitempty"`
	Group       string `json:"group,omitempty"`
	Description string `json:"description"`
	Active      bool   `json:"active"`
	ReadOnly    bool   `json:"read_only"`
	Extended    bool   `json:"extended"`
}

// Call is one tool invocation as the model asked for it.
type Call struct {
	ID        llm.CallID
	Name      string
	Arguments json.RawMessage
}

// Result is the single model-facing outcome of a call.
type Result struct {
	Text string
	// Content carries text and image results. Use either Content or legacy Text.
	Content llm.Content
	IsError bool
	// Rule and Severity are set when policy decided the outcome, so the session
	// log can record *why* without the loop having to understand policy.
	Rule     string
	Severity string
	// PolicyReason carries the human-readable policy decision reason when policy
	// denied or qualified a call, keeping it separate from model-facing Text
	// (which holds raw tool output or structured refusal JSON).
	PolicyReason string
	// GrantID is set when an override cleared a block.
	GrantID   string
	GrantedBy string
	// Grants carries structured override records for tools that evaluate
	// multiple gated targets in one call (such as an all-servers MCP survey).
	// When non-empty, Loop.recordPolicy records one session.GrantApplied event
	// per entry instead of falling back to the single GrantID scalar.
	Grants []Grant
	// Demoted is set when a gate mode or the development posture allowed
	// something the rules denied, naming the flag responsible.
	Demoted string
	// Degraded names checks that could not run. A result carrying these is not
	// a clean pass, and the session log must be able to say so later.
	Degraded []string
	// Widened is set when the write was authorised by scope an executor added
	// to its own task rather than by the plan the task was created with. It is
	// separate from GrantID because it outlives one: the grant that first
	// argued for the path expires, and this does not.
	Widened string
	// PipelinePanic names the stage of the tool pipeline that panicked, when
	// one did. It is separate from Blocked because the two are different
	// refusals: the gate deciding against a call is the system working, and a
	// stage failing to finish is a defect in this harness.
	//
	// It exists because the outcome summary could not tell them apart. A
	// panicking stage sets Degraded, which makes Qualified() true, which the
	// run summary renders as "allowed but not on the rules alone" — for a call
	// whose own text says it "was refused because a stage that could not finish
	// is not a stage that approved". Under --quiet that line is the only trace,
	// and it says the opposite of what happened.
	PipelinePanic string
	// Wrote names the repository-relative paths whose bytes this call changed —
	// created, modified, or removed. Only a handler that actually landed the
	// change sets it, and it is the difference between two questions the loop
	// had been answering with one bit.
	//
	// "A tool that is allowed to mutate ran without error" is what the progress
	// tracker means by a mutation, and for its purpose that is right: it is
	// deciding whether a step got anywhere, and over-crediting there costs at
	// most a stall it did not declare. It is the wrong answer for a verifier.
	// Under that definition `exec git log`, a task checkout and a sub-agent
	// dispatch are all mutations, so a turn that only read would be handed to a
	// sensor and bounced — and the sensor still would not know which files to
	// look at, because the tracker keys on a digest of the result and never on
	// the arguments.
	//
	// So the handler says what it touched, and says it only once the write has
	// landed. A gate refusal, a failed open, a patch whose target was not found
	// leave this empty, because none of them changed a byte.
	Wrote []string
	// Blocked reports that the gate refused this call. It is the gate's own
	// verdict, carried rather than re-derived.
	//
	// The fields above cannot reconstruct it. Rule is set on allowed results
	// too — annotate puts one on every qualified allow, naming the rule that
	// would have blocked it — and IsError is set by any tool that simply
	// failed. Their conjunction is not the verdict either: a command the gate
	// allowed under a demotion and which then exited non-zero on its own has
	// both, and was counted as a gate refusal. That misreport landed hardest in
	// the one posture where the true count is zero by construction: a --yolo
	// run, where nothing can be refused, reported "1 of 9 tool call(s) were
	// refused by the gate" for a shell command that failed on a bad cd.
	//
	// Reading a refusal that did not happen is the dangerous direction — it
	// tells an operator a gate contained something when nothing was contained.
	// Only the gate knows, so only the gate sets this.
	Blocked bool
	// SchemaError reports that the call failed JSON argument decoding or schema
	// validation before reaching the tool handler (or inner MCP tool schema
	// validation). Always paired with IsError=true, Blocked=false, and Rule="".
	// The agent loop feeds these rejections into malformedCtrl so repeated
	// unrecoverable schema failures trigger effort escalation, tool narrowing,
	// or exhaustion recovery.
	SchemaError bool
	// Denials carries structured refusal records for tools that evaluate
	// multiple gated targets in one call (such as an all-servers MCP survey).
	// When non-empty, Loop.recordPolicy records one session.PolicyDenied event
	// per entry instead of falling back to the single Blocked scalar.
	Denials []Denial
	// CancelledBeforeRun reports that the registry refused the call because
	// its context was already cancelled at admission, execution or dispatch,
	// so the tool's handler was never invoked. Only the registry sets it, and
	// only on its own "tool cancelled before ..." refusals, and Run clears it
	// when the handler was invoked at any point during that Run: a listener
	// that dispatches more than once (a retry) can end on a cancel refusal
	// after an earlier attempt already ran the handler. A container that
	// counts the calls whose handlers ran (the agent loop's batch) reads it
	// instead of matching the refusal text.
	CancelledBeforeRun bool
	// OnShown is a side effect the handler defers until the answer has reached
	// the model whole. A handler running under a View (a batch that keeps only
	// part of every answer) cannot know whether its answer survives the cut, so
	// it returns what it would have recorded here instead of recording it; the
	// agent loop calls it once, and only after it has shown the answer in full.
	// A call that was cut, errored or never folded leaves it uncalled, which is
	// the safe direction: devcouncil_read_file's mark is what lets a file be
	// overwritten, and a missing mark costs one re-read.
	//
	// The closure belongs to the registry that built the result: it commits to
	// that registry's own state and never to a second copy of it. Outside a
	// View and without DeferredShown the answer is shown as returned and
	// handlers act at once.
	OnShown func()
	// ExecPlacement records where a shell command ran (Forge, Mac, or split
	// across phases), why that route was chosen, an optional Forge job ID, and
	// per-phase execution records. Nil for non-exec tools or commands refused
	// before execution.
	ExecPlacement *ExecPlacement `json:"exec_placement,omitempty"`
}

// ExecPlacement describes where a command executed ("forge", "mac", or
// "split"), why that route was chosen, an optional Forge job ID, and per-phase
// execution details for split commands.
type ExecPlacement struct {
	Placement   string               `json:"placement"`
	RouteReason string               `json:"route_reason,omitempty"`
	ForgeJobID  string               `json:"forge_job_id,omitempty"`
	Phases      []ExecPhasePlacement `json:"phases,omitempty"`
}

// ExecPhasePlacement records the planned route, actual host, outcome, and any
// Forge job ID or fallback reason for one executed phase of a split command.
type ExecPhasePlacement struct {
	Index          int    `json:"index"`
	PlannedRoute   string `json:"planned_route,omitempty"`
	ActualHost     string `json:"actual_host"`
	Operator       string `json:"operator,omitempty"`
	RouteReason    string `json:"route_reason,omitempty"`
	ForgeJobID     string `json:"forge_job_id,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	ExitCode       int    `json:"exit_code,omitempty"`
	TimedOut       bool   `json:"timed_out,omitempty"`
	Error          string `json:"error,omitempty"`
}

// Clone returns a deep copy of p, or nil when p is nil.
func (p *ExecPlacement) Clone() *ExecPlacement {
	if p == nil {
		return nil
	}
	cp := p.deepCopy()
	return &cp
}

// deepCopy copies a placement that is known to exist.
func (p *ExecPlacement) deepCopy() ExecPlacement {
	cp := *p
	if len(p.Phases) > 0 {
		cp.Phases = slices.Clone(p.Phases)
	}
	return cp
}

// Scrub returns a deep copy of p with scrub applied to every string field,
// along with whether any field changed. When p is nil it returns (nil, false).
func (p *ExecPlacement) Scrub(scrub func(string) string) (*ExecPlacement, bool) {
	if p == nil {
		return nil, false
	}
	cp := p.deepCopy()
	if scrub == nil {
		return &cp, false
	}
	rewrote := false
	watch := func(s string) string {
		if s == "" {
			return s
		}
		out := scrub(s)
		if out != s {
			rewrote = true
		}
		return out
	}
	cp.Placement = watch(cp.Placement)
	cp.RouteReason = watch(cp.RouteReason)
	cp.ForgeJobID = watch(cp.ForgeJobID)
	for i := range cp.Phases {
		ph := &cp.Phases[i]
		ph.PlannedRoute = watch(ph.PlannedRoute)
		ph.ActualHost = watch(ph.ActualHost)
		ph.Operator = watch(ph.Operator)
		ph.RouteReason = watch(ph.RouteReason)
		ph.ForgeJobID = watch(ph.ForgeJobID)
		ph.FallbackReason = watch(ph.FallbackReason)
		ph.Error = watch(ph.Error)
	}
	return &cp, rewrote
}

// Qualified reports whether the outcome was reached by anything other than the
// rules themselves — an override, a demotion, or a check that did not run.
// A successful result that is not qualified is an ordinary pass.
func (r Result) Qualified() bool {
	return r.GrantID != "" || len(r.Grants) > 0 || r.Demoted != "" || r.Widened != "" || len(r.Degraded) > 0
}

// MaxTrackedWrites bounds a written-path set: the per-turn set the agent loop
// carries to its checkpoint, and the set one sub-agent fan-out reports upward.
//
// A turn can rewrite a thousand files, and the paths are carried into a session
// event and a checker's argument list. Capped rather than unbounded, and the
// cap is reported: a truncated list that claimed to be complete would let a
// verifier certify files nobody looked at, which is exactly the failure the
// whole checkpoint exists to prevent.
//
// One bound for both sets, because a fan-out's set lands in the loop's: a
// larger fan-out cap would carry paths the parent then discards, which is a
// truncation nobody records.
const MaxTrackedWrites = 256

// MergeWrites folds one call's changed paths (Result.Wrote) into a set.
//
// Ordered, de-duplicated and capped. Ordered because a checker's argument list
// and a session event both read better in the order the work happened;
// de-duplicated because a file edited eight times is one file to verify; capped
// because the set is carried into both, and an unbounded one is a turn that can
// make its own evidence unreadable.
//
// The cap reports itself, and once reported stays reported. A truncated list
// handed on as though it were complete is how a check that examined 256 of 900
// files comes to be recorded as having examined all of them, and "never present
// a capped sample as complete coverage" is the rule that failure breaks.
func MergeWrites(have []string, truncated bool, add []string) ([]string, bool) {
	for _, p := range add {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if slices.Contains(have, p) {
			continue
		}
		if len(have) >= MaxTrackedWrites {
			return have, true
		}
		have = append(have, p)
	}
	return have, truncated
}

// Denial records one policy refusal produced during a tool call that evaluates
// multiple gated targets in one invocation.
type Denial struct {
	Rule     string
	Severity string
	Reason   string
	Target   string
}

// Grant records one override grant applied during a tool call that evaluates
// multiple gated targets in one invocation.
type Grant struct {
	GrantID   string
	GrantedBy string
	Rule      string
	Target    string
}

// Errorf builds an error result.
func Errorf(format string, args ...any) Result {
	return Result{Text: fmt.Sprintf(format, args...), IsError: true}
}

// Refuse builds a canonical policy refusal result with IsError and Blocked
// atomically set alongside Rule and Severity.
func Refuse(rule, severity, format string, args ...any) Result {
	return Result{
		Text:     fmt.Sprintf(format, args...),
		IsError:  true,
		Blocked:  true,
		Rule:     rule,
		Severity: severity,
	}
}

// RefuseJSON builds a canonical JSON-encoded policy refusal result with
// IsError and Blocked atomically set alongside Rule and Severity.
func RefuseJSON(rule, severity string, payload any) Result {
	data, err := json.Marshal(payload)
	if err != nil {
		return Refuse(rule, severity, "encoding refusal: %v", err)
	}
	return Result{
		Text:         string(data),
		IsError:      true,
		Blocked:      true,
		Rule:         rule,
		Severity:     severity,
		PolicyReason: extractRefusalReason(data),
	}
}

func extractRefusalReason(data []byte) string {
	var body struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return ""
	}
	for _, s := range []string{body.Reason, body.Message, body.Error} {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// Handler runs a tool.
type Handler func(ctx context.Context, call Call) Result

// Tool is a registered tool.
type Tool struct {
	Schema  llm.ToolSchema
	Handler Handler
	// Group is the category/subsystem this tool belongs to.
	Group string
	// ReadOnly marks a tool that cannot mutate. Search agents get only these.
	ReadOnly bool
	// Extended marks a tool outside the core edit loop — task lifecycle, code
	// graph, sub-agent dispatch.
	//
	// Tool-selection accuracy falls as the offered set grows, and a mid-size
	// local model has to choose from the same list a frontier model does while
	// every schema also costs context on every request. Marking the periphery
	// lets a caller offer the ten tools that do the work without maintaining a
	// second list that drifts from this one.
	Extended bool
	// Requires names the tools this one's only path to success runs through.
	//
	// It exists because narrowing the offered set used to be able to produce a
	// dead end. `llm.local.core_tools_only` drops every Extended tool, and it
	// shipped offering `devcouncil_verify_task` — which cannot report anything
	// without a lease — while dropping `devcouncil_checkout_task`, the one tool
	// that takes one. The model was handed a tool that could never succeed, and
	// the refusal it produced named the tool that had just been taken away.
	//
	// Stating the prerequisite here rather than in a test's list of pairs is
	// what keeps that from happening again: a new tool that reaches a lease
	// check says so once, and UnsatisfiedIn catches any profile that would
	// strand it. A list of pairs written beside the registry is true on the day
	// it is written and quietly wrong afterwards.
	Requires []string
	// ThirdParty marks a tool whose result text is another program's or another
	// party's words — an MCP server's reply, a fetched page — and not this
	// harness's own. Run renders the invisible characters in it visible
	// (hygiene.Escape) before it is scrubbed and handed on, so a bidi override or
	// an escape sequence in it is shown to the model and to the terminal as what
	// it is instead of being obeyed.
	ThirdParty bool
	// Batchable admits the tool inside a devcouncil_batch call, where the
	// agent loop runs it concurrently with the batch's other calls.
	//
	// An opt-in, never derived from ReadOnly. ReadOnly says a tool cannot
	// mutate; Batchable also says it is safe to run concurrently and out of
	// order with its neighbours, which activation (it changes what the next
	// call may name), sub-agent dispatch and a nested batch are not, though
	// all three are marked ReadOnly. A tool added later is therefore outside
	// every batch until someone decides it belongs.
	Batchable bool
	// PathAccess, when non-nil, reports the canonical workspace-relative paths
	// a call to this tool will read or write, or Opaque=true when the paths
	// cannot be determined statically (e.g. unparseable arguments or paths
	// outside the workspace). Used by the agent scheduler to build read-write
	// dependency barriers.
	PathAccess func(args []byte) PathAccess
	// OnValidationError, when non-nil, formats a schema validation failure
	// before it is returned to the caller. Used by tools that enforce a
	// structured security refusal contract (e.g. work_* forbidden_field JSON,
	// devcouncil_define_subagent write_exceptions refusal). Schema compilation
	// and validation still run before the handler is ever invoked.
	OnValidationError func(ctx context.Context, call Call, err Result) Result

	// DynamicOnly marks a tool that exists solely to support dynamic tool
	// discovery and activation (devcouncil_search_tools,
	// devcouncil_activate_tools). It is omitted from offered schemas whenever
	// dynamic mode is off or the loop is narrowed to core tools only.
	DynamicOnly bool

	compiled *schemaval.CompiledSchema
	// Discovery marks a tool that searches or activates other tools under
	// dynamic mode (devcouncil_search_tools, devcouncil_activate_tools).
	// Discovery tools are omitted from offered schemas under ProfileFull.
	Discovery bool
}

// PreExecute is the waterfall event for the pre-execute stage. A listener may
// rewrite Call, or set Decided to short-circuit.
type PreExecute struct {
	Ctx  context.Context
	Call Call
	// Decided, when non-nil, is the outcome; the tool body is skipped.
	Decided *Result
	// panicked carries a listener panic back out of the waterfall. It is
	// unexported because it is not something a listener sets — only the
	// recovery around the stage does.
	panicked any
}

// Execute is the around-dispatch waterfall.
type Execute struct {
	Ctx    context.Context
	Call   Call
	Result Result
	// dispatch runs the registered tool body. A listener wrapping this stage
	// calls next(), which eventually reaches the body.
	dispatch func(context.Context, Call) Result
	// ran records whether the body has been dispatched. It is a pointer
	// because the event travels through the waterfall by value.
	ran *bool
}

// Dispatch runs the tool body. Listeners that want to wrap execution — a
// timeout, a retry, a metric — call this from inside their own handling.
func (e Execute) Dispatch() Result {
	if e.ran != nil {
		*e.ran = true
	}
	return e.dispatch(e.Ctx, e.Call)
}

// PostExecute is the post-execute waterfall: redaction, truncation, context.
type PostExecute struct {
	Ctx    context.Context
	Call   Call
	Result Result
}

// Registry holds tools and runs the pipeline.
type Registry struct {
	mu                 sync.RWMutex
	tools              map[string]Tool
	active             map[string]bool
	dynamicMode        bool
	profile            Profile
	activationOrder    []string
	currentTurn        int
	groupLastUsed      map[string]int
	onActivationChange func(ActivationEvent)
	bus                *bus.Bus
	outputCapEnabled   bool
	claimVerifier      *ClaimVerifier
	derived            bool
	// scrub removes watched credentials from every result text. Nil means no
	// scrubbing, which is what a registry built without a composition root
	// gets — tests, mostly.
	scrub func(string) string
}

// SetScrubber installs the credential backstop every tool result passes
// through.
//
// It belongs here rather than at the call sites because this is the one place
// every result from every tool converges, and the alternative was what the
// harness actually did: the scrubber was wired to the *display* layer only —
// the renderer and the JSON sink — so what a person saw on their terminal was
// clean while what went to disk and to the provider was not. A subprocess that
// prints its own environment is the case the scrubber's own documentation names,
// and `run_command` never sets cmd.Env, so `env` returned the harness's own API
// keys; the loop appended that text verbatim to the session file and sent it in
// the next request body.
//
// Scrubbing at the surface that renders is scrubbing the one consumer that was
// never the risk.
func (r *Registry) SetScrubber(scrub func(string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scrub = scrub
}

// thirdParty reports whether the named tool's results are third-party text.
func (r *Registry) thirdParty(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.tools[name].ThirdParty
}

// Scrub applies the installed credential scrubber to text, exactly as Run does
// to every result. A handler that needs to know whether the model's view of its
// own answer will differ from the bytes it holds asks this, rather than
// guessing: the text that leaves Run is the scrubbed text, never the raw one.
func (r *Registry) Scrub(text string) string { return r.scrubText(text) }

func (r *Registry) scrubText(text string) string {
	if text == "" {
		return text
	}
	r.mu.RLock()
	scrub := r.scrub
	r.mu.RUnlock()
	if scrub == nil {
		return text
	}
	return scrub(text)
}

// NewRegistry returns a registry bound to an event bus.
func NewRegistry(b *bus.Bus) *Registry {
	r := &Registry{
		tools:         map[string]Tool{},
		active:        map[string]bool{},
		groupLastUsed: map[string]int{},
		bus:           b,
	}
	_ = r.EnableOutputCap()
	return r
}

// Register adds a tool. A duplicate name is an error: two tools answering to
// one name would make which body ran depend on registration order. An Extended
// tool may not belong to GroupCore because core tools are always bootstrap
// active and core is never an unloaded extended group.
func (r *Registry) Register(t Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.Schema.Name == "" {
		return fmt.Errorf("tools: tool has no name")
	}
	if _, dup := r.tools[t.Schema.Name]; dup {
		return fmt.Errorf("tools: %q is already registered", t.Schema.Name)
	}
	if t.Handler == nil {
		return fmt.Errorf("tools: %q has no handler", t.Schema.Name)
	}
	if t.Extended && t.Group == GroupCore {
		return fmt.Errorf("tools: %q cannot be Extended in %q group", t.Schema.Name, GroupCore)
	}
	compiled, err := schemaval.CompileInputSchema(t.Schema.Name, t.Schema.InputSchema)
	if err != nil {
		return err
	}
	t.compiled = compiled
	r.tools[t.Schema.Name] = t
	if r.dynamicMode && bootstrapActive(t) {
		r.active[t.Schema.Name] = true
	}
	return nil
}

// bootstrapActive reports whether dynamic mode keeps t active from the start:
// every non-Extended tool is.
func bootstrapActive(t Tool) bool {
	return !t.Extended
}

// EnableDynamic turns on dynamic tool activation mode and activates the initial set of tools.
// If initial is empty, defaults to activating all non-extended (bootstrap) tools.
func (r *Registry) EnableDynamic(initial ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dynamicMode = true
	r.profile = ProfileMinimal
	r.active = make(map[string]bool)
	r.activationOrder = nil
	r.groupLastUsed = make(map[string]int)

	if len(initial) == 0 {
		for name, t := range r.tools {
			if bootstrapActive(t) {
				r.active[name] = true
			}
		}
	} else {
		var ext []string
		for _, name := range initial {
			if t, ok := r.tools[name]; ok {
				r.active[name] = true
				if t.Extended {
					ext = append(ext, name)
				}
			}
		}
		sort.Strings(ext)
		for _, name := range ext {
			r.appendActivationOrderLocked(name)
			r.touchGroupLocked(r.tools[name], r.currentTurn)
		}
	}
	r.resolveDependenciesLocked()
}

// SyncToolProfile idempotently synchronizes the registry to the requested tool
// profile. Calling it repeatedly on the same profile (e.g. every turn) preserves
// all dynamically activated tools, their activation order, and their last-used
// turn numbers. Switching to ProfileFull disables dynamic mode and omits
// discovery tools from offered schemas; switching back to a dynamic profile
// re-enables dynamic mode and restores bootstrap tools without wiping
// previously activated tools.
func (r *Registry) SyncToolProfile(profile Profile) {
	switch profile {
	case ProfileMinimal, ProfileStandard, ProfileFull:
	default:
		profile = ProfileMinimal
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.groupLastUsed == nil {
		r.groupLastUsed = make(map[string]int)
	}

	if profile == ProfileFull {
		r.profile = ProfileFull
		r.dynamicMode = false
		return
	}

	r.profile = profile
	r.dynamicMode = true

	// Always ensure bootstrap (!Extended) tools are active.
	for name, t := range r.tools {
		if bootstrapActive(t) {
			r.active[name] = true
		}
	}

	// Under ProfileStandard, ensure the standard extended groups are active.
	if profile == ProfileStandard {
		var added []string
		for _, group := range standardProfileGroups {
			for name, t := range r.tools {
				if strings.EqualFold(t.Group, group) && !r.active[name] {
					r.active[name] = true
					if t.Extended {
						added = append(added, name)
					}
				}
			}
		}
		sort.Strings(added)
		for _, name := range added {
			r.appendActivationOrderLocked(name)
			r.touchGroupLocked(r.tools[name], r.currentTurn)
		}
	}

	r.resolveDependenciesLocked()
}

// Profile returns the currently synchronized tool profile, or empty if
// SyncToolProfile/EnableDynamic has not been called.
func (r *Registry) Profile() Profile {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.profile
}

// IsDynamic reports whether dynamic tool activation is enabled.
func (r *Registry) IsDynamic() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.dynamicMode
}

// SetDynamicMode explicitly enables or disables dynamic mode.
func (r *Registry) SetDynamicMode(enabled bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dynamicMode = enabled
	if enabled && len(r.active) == 0 {
		for name, t := range r.tools {
			if !t.Extended {
				r.active[name] = true
			}
		}
		r.resolveDependenciesLocked()
	}
}

// SetTurn sets the current user turn number used for stamping tool activations
// and extended group usage.
func (r *Registry) SetTurn(turn int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if turn > 0 {
		r.currentTurn = turn
	}
}

// OnActivationChange registers a callback invoked (outside the registry lock)
// whenever tools are activated or deactivated.
func (r *Registry) OnActivationChange(fn func(ActivationEvent)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onActivationChange = fn
}

// Activate marks named tools or entire tool groups as active in the offered set.
// It also transitively activates any prerequisite tools declared in Requires
// and returns all newly active tools (both direct and prerequisites).
func (r *Registry) Activate(namesOrGroups ...string) ([]string, error) {
	res, err := r.ActivateDetailed(namesOrGroups...)
	if err != nil {
		return nil, err
	}
	return res.Activated, nil
}

// ActivateDetailed atomically validates and marks named tools or entire tool
// groups as active in the offered set. If any target is unknown, zero state is
// mutated and no activation callback is fired. Valid requests transitively
// activate any prerequisite tools declared in Requires and return Direct,
// Prerequisites, and their sorted union Activated.
func (r *Registry) ActivateDetailed(namesOrGroups ...string) (ActivationResult, error) {
	r.mu.Lock()

	// Phase 1: validate all targets and resolve direct activations without
	// mutating registry state.
	toActivate := make(map[string]bool)
	toTouch := make(map[string]bool)
	for _, target := range namesOrGroups {
		matched := false
		// Check if target is a group name
		for name, t := range r.tools {
			if strings.EqualFold(t.Group, target) {
				matched = true
				if !r.active[name] {
					toActivate[name] = true
				} else if t.Extended {
					toTouch[name] = true
				}
			}
		}
		// Check if target is a specific tool name
		if t, ok := r.tools[target]; ok {
			matched = true
			if !r.active[t.Schema.Name] {
				toActivate[t.Schema.Name] = true
			} else if t.Extended {
				toTouch[t.Schema.Name] = true
			}
		}
		if !matched {
			r.mu.Unlock()
			return ActivationResult{}, fmt.Errorf("tools: unknown tool or group %q", target)
		}
	}

	// Phase 2: commit direct activations, group freshness, and transitive prerequisites.
	if r.groupLastUsed == nil {
		r.groupLastUsed = make(map[string]int)
	}

	direct := make([]string, 0, len(toActivate))
	for name := range toActivate {
		direct = append(direct, name)
	}
	sort.Strings(direct)
	for _, name := range direct {
		r.active[name] = true
		if t, ok := r.tools[name]; ok && t.Extended {
			r.appendActivationOrderLocked(name)
			r.touchGroupLocked(t, r.currentTurn)
		}
	}
	for name := range toTouch {
		if t, ok := r.tools[name]; ok && t.Extended {
			r.touchGroupLocked(t, r.currentTurn)
		}
	}

	depActivated := r.resolveDependenciesLocked()
	sort.Strings(depActivated)

	allActivated := make([]string, 0, len(direct)+len(depActivated))
	allActivated = append(allActivated, direct...)
	allActivated = append(allActivated, depActivated...)
	sort.Strings(allActivated)

	groups := r.groupsForToolsLocked(allActivated)
	cb := r.onActivationChange
	r.mu.Unlock()

	if cb != nil && len(allActivated) > 0 {
		cb(ActivationEvent{
			Activated: true,
			Tools:     slices.Clone(allActivated),
			Groups:    groups,
			Reason:    "activate",
		})
	}
	return ActivationResult{
		Activated:     allActivated,
		Direct:        direct,
		Prerequisites: depActivated,
	}, nil
}

// HasTarget reports whether target matches any registered tool name or group
// (case-insensitively for groups).
func (r *Registry) HasTarget(target string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.tools[target]; ok {
		return true
	}
	for _, t := range r.tools {
		if t.Group != "" && strings.EqualFold(t.Group, target) {
			return true
		}
	}
	return false
}

// IsActive reports whether the named tool is registered and currently active.
// Outside dynamic mode, every registered tool is active.
func (r *Registry) IsActive(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.tools[name]; !ok {
		return false
	}
	if !r.dynamicMode {
		return true
	}
	return r.active[name]
}

// Deactivate deactivates the specified tools or groups from the offered set.
func (r *Registry) Deactivate(namesOrGroups ...string) []string {
	r.mu.Lock()

	var deactivated []string
	for _, target := range namesOrGroups {
		for name, t := range r.tools {
			if strings.EqualFold(t.Group, target) || name == target {
				if r.active[name] {
					delete(r.active, name)
					deactivated = append(deactivated, name)
				}
			}
		}
	}
	sort.Strings(deactivated)
	if len(deactivated) > 0 {
		r.pruneActivationOrderLocked()
		r.pruneUnusedGroupTrackingLocked()
	}
	groups := r.groupsForToolsLocked(deactivated)
	cb := r.onActivationChange
	r.mu.Unlock()

	if cb != nil && len(deactivated) > 0 {
		cb(ActivationEvent{
			Activated: false,
			Tools:     slices.Clone(deactivated),
			Groups:    groups,
			Reason:    "deactivate",
		})
	}
	return deactivated
}

// EvictIdle deactivates any extended tool groups whose last activation or tool
// use was more than idleWindow turns before currentTurn. It must only be called
// at turn boundaries, never mid-turn. Bootstrap (!Extended) tools are never
// evicted. When idleWindow <= 0 or dynamic mode is off, EvictIdle is a no-op.
func (r *Registry) EvictIdle(currentTurn int, idleWindow int) []string {
	r.mu.Lock()
	if currentTurn > 0 {
		r.currentTurn = currentTurn
	}
	if !r.dynamicMode || idleWindow <= 0 {
		r.mu.Unlock()
		return nil
	}

	// Collect all active extended groups and determine which are idle.
	idleGroups := map[string]bool{}
	for name, active := range r.active {
		if !active {
			continue
		}
		t, ok := r.tools[name]
		if !ok || !t.Extended || t.Group == "" {
			continue
		}
		g := strings.ToLower(t.Group)
		lastUsed := r.groupLastUsed[g]
		if currentTurn-lastUsed > idleWindow {
			idleGroups[g] = true
		}
	}
	if len(idleGroups) == 0 {
		r.mu.Unlock()
		return nil
	}

	// Determine candidate tools to evict, while preserving any tool required by
	// a tool that will remain active.
	evictSet := map[string]bool{}
	for name, active := range r.active {
		if !active {
			continue
		}
		t, ok := r.tools[name]
		if !ok || !t.Extended || t.Group == "" {
			continue
		}
		if idleGroups[strings.ToLower(t.Group)] {
			evictSet[name] = true
		}
	}
	// Transitively protect prerequisites of tools that remain active.
	changed := true
	for changed {
		changed = false
		for name, active := range r.active {
			if !active || evictSet[name] {
				continue
			}
			t, ok := r.tools[name]
			if !ok {
				continue
			}
			for _, req := range t.Requires {
				if evictSet[req] {
					delete(evictSet, req)
					changed = true
				}
			}
		}
	}
	if len(evictSet) == 0 {
		r.mu.Unlock()
		return nil
	}

	evicted := make([]string, 0, len(evictSet))
	for name := range evictSet {
		delete(r.active, name)
		evicted = append(evicted, name)
	}
	sort.Strings(evicted)
	r.pruneActivationOrderLocked()
	r.pruneUnusedGroupTrackingLocked()
	groups := r.groupsForToolsLocked(evicted)
	cb := r.onActivationChange
	r.mu.Unlock()

	if cb != nil && len(evicted) > 0 {
		cb(ActivationEvent{
			Activated: false,
			Tools:     slices.Clone(evicted),
			Groups:    groups,
			Reason:    "idle",
		})
	}
	return evicted
}

// ReplayActivation silently restores previously activated tools from a session
// log without invoking OnActivationChange. Unknown tool names are skipped so
// resuming a session after a plugin or MCP server change never fails.
func (r *Registry) ReplayActivation(names []string, turn int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.groupLastUsed == nil {
		r.groupLastUsed = make(map[string]int)
	}
	for _, name := range names {
		t, ok := r.tools[name]
		if !ok {
			continue
		}
		if !r.active[name] {
			r.active[name] = true
			if t.Extended {
				r.appendActivationOrderLocked(name)
			}
		}
		if t.Extended {
			r.touchGroupLocked(t, turn)
		}
	}
	r.resolveDependenciesLocked()
}

// ReplayDeactivation silently removes previously deactivated tools from a
// session log without invoking OnActivationChange.
func (r *Registry) ReplayDeactivation(names []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, name := range names {
		if r.active[name] {
			delete(r.active, name)
			changed = true
		}
	}
	if changed {
		r.pruneActivationOrderLocked()
		r.pruneUnusedGroupTrackingLocked()
	}
}

// ReplayToolUse updates the last-used turn of an active extended tool's group
// during session replay.
func (r *Registry) ReplayToolUse(name string, turn int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.tools[name]
	if !ok || !t.Extended || !r.active[name] {
		return
	}
	r.touchGroupLocked(t, turn)
}

func (r *Registry) appendActivationOrderLocked(name string) {
	if slices.Contains(r.activationOrder, name) {
		return
	}
	r.activationOrder = append(r.activationOrder, name)
}

func (r *Registry) pruneActivationOrderLocked() {
	kept := r.activationOrder[:0]
	for _, name := range r.activationOrder {
		if r.active[name] {
			kept = append(kept, name)
		}
	}
	r.activationOrder = kept
}

func (r *Registry) touchGroupLocked(t Tool, turn int) {
	if !t.Extended || t.Group == "" {
		return
	}
	if r.groupLastUsed == nil {
		r.groupLastUsed = make(map[string]int)
	}
	g := strings.ToLower(t.Group)
	if turn >= r.groupLastUsed[g] {
		r.groupLastUsed[g] = turn
	}
}

func (r *Registry) pruneUnusedGroupTrackingLocked() {
	if len(r.groupLastUsed) == 0 {
		return
	}
	stillActive := map[string]bool{}
	for name, active := range r.active {
		if !active {
			continue
		}
		if t, ok := r.tools[name]; ok && t.Extended && t.Group != "" {
			stillActive[strings.ToLower(t.Group)] = true
		}
	}
	for g := range r.groupLastUsed {
		if !stillActive[g] {
			delete(r.groupLastUsed, g)
		}
	}
}

func (r *Registry) groupsForToolsLocked(names []string) []string {
	seen := map[string]bool{}
	for _, name := range names {
		if t, ok := r.tools[name]; ok && t.Group != "" {
			seen[t.Group] = true
		}
	}
	out := make([]string, 0, len(seen))
	for g := range seen {
		out = append(out, g)
	}
	sort.Strings(out)
	return out
}

// resolveDependenciesLocked transitively activates prerequisites in Requires for all active tools.
func (r *Registry) resolveDependenciesLocked() []string {
	var depActivated []string
	changed := true
	for changed {
		changed = false
		var wave []string
		for name, active := range r.active {
			if !active {
				continue
			}
			t, ok := r.tools[name]
			if !ok {
				continue
			}
			for _, req := range t.Requires {
				if _, exists := r.tools[req]; exists && !r.active[req] {
					r.active[req] = true
					wave = append(wave, req)
					changed = true
				}
			}
		}
		sort.Strings(wave)
		for _, req := range wave {
			if t, ok := r.tools[req]; ok && t.Extended {
				r.appendActivationOrderLocked(req)
				r.touchGroupLocked(t, r.currentTurn)
			}
			depActivated = append(depActivated, req)
		}
	}
	return depActivated
}

// Schemas returns the tool schemas to offer a model, sorted by name so a
// request is byte-identical across runs.
func (r *Registry) Schemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.schemasLocked(func(t Tool) bool { return true })
}

// CoreSchemas returns the tools in the core edit loop, omitting those marked
// Extended or DynamicOnly, and projecting container tool descriptions to list
// only core batchable lookups.
func (r *Registry) CoreSchemas() []llm.ToolSchema {
	return r.CoreSchemasWithPinned(nil)
}

// CoreSchemasWithPinned returns core schemas plus any explicitly pinned tool
// names that still pass profile and dynamic-mode activity filters, sorted
// deterministically and with container projection intact.
func (r *Registry) CoreSchemasWithPinned(pinned []string) []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.coreSchemasLocked(r.coreWithPinnedFilterLocked(false, pinnedNameSet(pinned)))
}

// CoreReadOnlySchemas is the intersection: core tools that cannot mutate.
func (r *Registry) CoreReadOnlySchemas() []llm.ToolSchema {
	return r.CoreReadOnlySchemasWithPinned(nil)
}

// CoreReadOnlySchemasWithPinned is the read-only counterpart of
// CoreSchemasWithPinned: pinned tools that can mutate are still excluded.
func (r *Registry) CoreReadOnlySchemasWithPinned(pinned []string) []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.coreSchemasLocked(r.coreWithPinnedFilterLocked(true, pinnedNameSet(pinned)))
}

// ActiveSchemas returns schemas of all active tools when dynamic mode is on
// (bootstrap tools first in sorted order, followed by dynamically activated
// tools in activation order for prompt-cache prefix stability), or all offered
// (non-DynamicOnly) schemas, sorted by name, when dynamic mode is off.
func (r *Registry) ActiveSchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.dynamicMode {
		return r.schemasLocked(func(t Tool) bool { return !t.DynamicOnly })
	}
	return r.projectDynamicSchemasLocked(r.activeSchemasLocked(func(t Tool) bool { return true }))
}

// ActiveGroupSchemas returns schemas of all currently offered active tools
// belonging to group, sorted deterministically by tool name.
func (r *Registry) ActiveGroupSchemas(group string, coreOnly bool) []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	filter := func(t Tool) bool {
		if !strings.EqualFold(t.Group, group) {
			return false
		}
		if coreOnly {
			if t.Extended || t.DynamicOnly {
				return false
			}
			if r.dynamicMode && !r.active[t.Schema.Name] {
				return false
			}
			return true
		}
		if !r.dynamicMode {
			return !t.DynamicOnly
		}
		return r.active[t.Schema.Name]
	}
	return r.schemasLocked(filter)
}

// ActiveCoreSchemas returns core active schemas, omitting DynamicOnly tools and
// projecting container tool descriptions to list only core batchable lookups.
func (r *Registry) ActiveCoreSchemas() []llm.ToolSchema {
	return r.ActiveCoreSchemasWithPinned(nil)
}

// ActiveCoreSchemasWithPinned returns active core schemas plus any explicitly
// pinned tool names that are active (in dynamic mode) or non-DynamicOnly (in
// static mode), preserving deterministic ordering and container projection.
func (r *Registry) ActiveCoreSchemasWithPinned(pinned []string) []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	filter := r.coreWithPinnedFilterLocked(false, pinnedNameSet(pinned))
	if !r.dynamicMode {
		return r.coreSchemasLocked(filter)
	}
	return r.activeCoreSchemasLocked(filter)
}

// ActiveReadOnlySchemas returns read-only active schemas.
func (r *Registry) ActiveReadOnlySchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.dynamicMode {
		return r.schemasLocked(func(t Tool) bool { return t.ReadOnly && !t.DynamicOnly })
	}
	return r.projectDynamicSchemasLocked(r.activeSchemasLocked(func(t Tool) bool { return t.ReadOnly }))
}

// ActiveCoreReadOnlySchemas returns core read-only active schemas, omitting
// DynamicOnly tools and projecting container tool descriptions to list only
// core batchable lookups.
func (r *Registry) ActiveCoreReadOnlySchemas() []llm.ToolSchema {
	return r.ActiveCoreReadOnlySchemasWithPinned(nil)
}

// ActiveCoreReadOnlySchemasWithPinned is the read-only counterpart of
// ActiveCoreSchemasWithPinned: pinned tools that can mutate are still excluded.
func (r *Registry) ActiveCoreReadOnlySchemasWithPinned(pinned []string) []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	filter := r.coreWithPinnedFilterLocked(true, pinnedNameSet(pinned))
	if !r.dynamicMode {
		return r.coreSchemasLocked(filter)
	}
	return r.activeCoreSchemasLocked(filter)
}

func pinnedNameSet(pinned []string) map[string]struct{} {
	if len(pinned) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(pinned))
	for _, name := range pinned {
		if name != "" {
			set[name] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func (r *Registry) coreWithPinnedFilterLocked(readOnly bool, pinned map[string]struct{}) func(Tool) bool {
	return func(t Tool) bool {
		if readOnly && !t.ReadOnly {
			return false
		}
		if !t.Extended && !t.DynamicOnly {
			return true
		}
		if _, ok := pinned[t.Schema.Name]; !ok {
			return false
		}
		if r.dynamicMode {
			return r.active[t.Schema.Name]
		}
		return !t.DynamicOnly
	}
}

func (r *Registry) allowInProfileLocked(t Tool) bool {
	if r.profile == ProfileFull && t.Discovery {
		return false
	}
	return true
}

func (r *Registry) schemasLocked(filter func(Tool) bool) []llm.ToolSchema {
	out := make([]llm.ToolSchema, 0, len(r.tools))
	for _, t := range r.tools {
		if r.allowInProfileLocked(t) && filter(t) {
			out = append(out, t.Schema)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// coreSchemasLocked filters schemas like schemasLocked and projects
// the devcouncil_batch description so it advertises only
// the batchable tools that pass filter (omitting Extended lookups that
// CoreToolsOnly hides and refuses).
func (r *Registry) coreSchemasLocked(filter func(Tool) bool) []llm.ToolSchema {
	return r.projectContainersLocked(r.schemasLocked(filter), filter)
}

// activeCoreSchemasLocked is the dynamic-mode counterpart of coreSchemasLocked:
// only active tools that pass filter are emitted (in activeSchemasLocked order)
// and the container descriptions list only those batchable tools.
func (r *Registry) activeCoreSchemasLocked(filter func(Tool) bool) []llm.ToolSchema {
	active := func(t Tool) bool { return r.active[t.Schema.Name] && filter(t) }
	return r.projectContainersLocked(r.activeSchemasLocked(filter), active)
}

// projectContainersLocked rewrites the devcouncil_batch description in out so
// it advertises only the batchable tools that pass filter.
func (r *Registry) projectContainersLocked(out []llm.ToolSchema, filter func(Tool) bool) []llm.ToolSchema {
	var batchable []string
	hasContainer := false
	for _, t := range r.tools {
		if !filter(t) || !r.allowInProfileLocked(t) {
			continue
		}
		if t.Batchable {
			batchable = append(batchable, t.Schema.Name)
		}
		if t.Schema.Name == BatchToolName {
			hasContainer = true
		}
	}
	if !hasContainer {
		return out
	}
	for i := range out {
		if out[i].Name == BatchToolName {
			out[i].Description = batchToolDescription(batchable...)
		}
	}
	return out
}

// projectDynamicSchemasLocked projects schemas emitted in dynamic mode so
// devcouncil_batch uses a static generic description (preserving bootstrap
// prefix bytes across activations) and every active Batchable tool declares
// batchability on its own schema copy without mutating stored Tool schemas.
func (r *Registry) projectDynamicSchemasLocked(out []llm.ToolSchema) []llm.ToolSchema {
	for i := range out {
		if out[i].Name == BatchToolName {
			out[i].Description = dynamicBatchToolDescription()
			continue
		}
		t, ok := r.tools[out[i].Name]
		if !ok || !t.Batchable {
			continue
		}
		desc := strings.TrimRight(out[i].Description, " \t\n")
		switch {
		case desc == "":
			out[i].Description = BatchableSchemaMarker
		case strings.HasSuffix(desc, BatchableSchemaMarker):
			out[i].Description = desc
		default:
			out[i].Description = desc + " " + BatchableSchemaMarker
		}
	}
	return out
}

// activeSchemasLocked emits bootstrap (!Extended) active tools first in sorted
// order, followed by dynamically activated extended tools in activation order,
// so activating a new tool appends to the schema list rather than reshuffling
// earlier definitions.
func (r *Registry) activeSchemasLocked(filter func(Tool) bool) []llm.ToolSchema {
	var bootstrap []llm.ToolSchema
	for name, active := range r.active {
		if !active {
			continue
		}
		t, ok := r.tools[name]
		if !ok || t.Extended || !r.allowInProfileLocked(t) || !filter(t) {
			continue
		}
		bootstrap = append(bootstrap, t.Schema)
	}
	sort.Slice(bootstrap, func(i, j int) bool { return bootstrap[i].Name < bootstrap[j].Name })

	out := make([]llm.ToolSchema, 0, len(bootstrap)+len(r.activationOrder))
	out = append(out, bootstrap...)

	emitted := make(map[string]bool, len(bootstrap)+len(r.activationOrder))
	for _, s := range bootstrap {
		emitted[s.Name] = true
	}
	for _, name := range r.activationOrder {
		if !r.active[name] || emitted[name] {
			continue
		}
		t, ok := r.tools[name]
		if !ok || !r.allowInProfileLocked(t) || !filter(t) {
			continue
		}
		out = append(out, t.Schema)
		emitted[name] = true
	}

	// Defensive fallback for any active extended tool not recorded in activationOrder.
	var rest []llm.ToolSchema
	for name, active := range r.active {
		if !active || emitted[name] {
			continue
		}
		t, ok := r.tools[name]
		if !ok || !r.allowInProfileLocked(t) || !filter(t) {
			continue
		}
		rest = append(rest, t.Schema)
	}
	if len(rest) > 0 {
		sort.Slice(rest, func(i, j int) bool { return rest[i].Name < rest[j].Name })
		out = append(out, rest...)
	}
	return out
}

// TokenizeQuery splits a search query into lowercased alphanumeric tokens on
// whitespace, underscores, hyphens, and punctuation.
func TokenizeQuery(query string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, cur.String())
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(query) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

// ScoreSearchMatch evaluates whether a candidate tool matches all tokens of
// query and returns a relevance tier (lower is better):
//   - tier 0: empty query, or exact case-insensitive match on name, group,
//     server, or server:name
//   - tier 1: all query tokens match in primary identity fields (name, group, server)
//   - tier 2: at least one query token matches in primary identity fields and
//     remaining tokens match in description
//   - tier 3: description-only match (all query tokens match in description)
func ScoreSearchMatch(query, name, group, server, description string) (int, bool) {
	qTrim := strings.ToLower(strings.TrimSpace(query))
	tokens := TokenizeQuery(qTrim)
	if len(tokens) == 0 {
		return 0, true
	}

	nameLower := strings.ToLower(name)
	groupLower := strings.ToLower(group)
	serverLower := strings.ToLower(server)
	descLower := strings.ToLower(description)

	if qTrim == nameLower ||
		(groupLower != "" && qTrim == groupLower) ||
		(serverLower != "" && (qTrim == serverLower || qTrim == serverLower+":"+nameLower)) {
		return 0, true
	}

	primaryHits := 0
	for _, tok := range tokens {
		inPrimary := strings.Contains(nameLower, tok) ||
			strings.Contains(groupLower, tok) ||
			strings.Contains(serverLower, tok)
		if inPrimary {
			primaryHits++
			continue
		}
		if !strings.Contains(descLower, tok) {
			return 0, false
		}
	}

	switch {
	case primaryHits == len(tokens):
		return 1, true
	case primaryHits > 0:
		return 2, true
	default:
		// If the query is a single underscore-joined identifier (e.g. "graph_query")
		// and matched nothing in name/group/server, require the literal identifier
		// in description so unrelated prose words do not false-positive.
		if !strings.ContainsAny(qTrim, " \t\r\n") && strings.Contains(qTrim, "_") && !strings.Contains(descLower, qTrim) {
			return 0, false
		}
		return 3, true
	}
}

// RankToolSummaries sorts summaries in place by relevance tier for query, then
// by Name, then by Server.
func RankToolSummaries(query string, summaries []ToolSummary) {
	if len(summaries) <= 1 {
		return
	}
	tiers := make([]int, len(summaries))
	for i, s := range summaries {
		tier, _ := ScoreSearchMatch(query, s.Name, s.Group, s.Server, s.Description)
		tiers[i] = tier
	}
	idx := make([]int, len(summaries))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool {
		ia, ib := idx[a], idx[b]
		if tiers[ia] != tiers[ib] {
			return tiers[ia] < tiers[ib]
		}
		if summaries[ia].Name != summaries[ib].Name {
			return summaries[ia].Name < summaries[ib].Name
		}
		return summaries[ia].Server < summaries[ib].Server
	})
	ranked := make([]ToolSummary, len(summaries))
	for i, orig := range idx {
		ranked[i] = summaries[orig]
	}
	copy(summaries, ranked)
}

// Search performs a tokenized, relevance-ranked search across tool names,
// groups, and descriptions. All query tokens must match; name/group hits rank
// above description-only hits, with ties broken by tool name.
func (r *Registry) Search(query string) []ToolSummary {
	r.mu.RLock()
	defer r.mu.RUnlock()

	type scored struct {
		summary ToolSummary
		tier    int
	}
	var matches []scored
	for _, t := range r.tools {
		tier, ok := ScoreSearchMatch(query, t.Schema.Name, t.Group, "", t.Schema.Description)
		if !ok {
			continue
		}
		matches = append(matches, scored{
			summary: ToolSummary{
				Name:        t.Schema.Name,
				Group:       t.Group,
				Description: t.Schema.Description,
				Active:      !r.dynamicMode || r.active[t.Schema.Name],
				ReadOnly:    t.ReadOnly,
				Extended:    t.Extended,
			},
			tier: tier,
		})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].tier != matches[j].tier {
			return matches[i].tier < matches[j].tier
		}
		return matches[i].summary.Name < matches[j].summary.Name
	})
	out := make([]ToolSummary, len(matches))
	for i, m := range matches {
		out[i] = m.summary
	}
	return out
}

// ListSummaries returns summaries of all registered tools.
func (r *Registry) ListSummaries() []ToolSummary {
	return r.Search("")
}

// ExtendedGroups returns the sorted unique group names of all registered
// Extended tools. Deterministic ordering keeps dynamically generated schemas
// and prompt sections cache-stable across turns.
func (r *Registry) ExtendedGroups() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	seen := map[string]bool{}
	for _, t := range r.tools {
		if !t.Extended || t.Group == "" {
			continue
		}
		seen[t.Group] = true
	}
	out := make([]string, 0, len(seen))
	for group := range seen {
		out = append(out, group)
	}
	sort.Strings(out)
	return out
}

// ActiveGroups names the groups that have at least one tool in the offered set,
// sorted so two runs with the same set produce the same list.
//
// It exists so guidance can follow capability. A prompt that explains dev-map
// navigation to a model holding no navigation tools is spending context on a
// capability that is not there, and under dynamic loading the offered set is
// decided per turn — so the question cannot be answered once at startup.
//
// Outside dynamic mode every registered group is offered, so every group is
// reported: the answer stays true rather than becoming empty for callers that
// never narrowed anything.
func (r *Registry) ActiveGroups() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	seen := map[string]bool{}
	for name, t := range r.tools {
		if t.Group == "" || !r.allowInProfileLocked(t) {
			continue
		}
		if r.dynamicMode && !r.active[name] {
			continue
		}
		seen[t.Group] = true
	}
	out := make([]string, 0, len(seen))
	for group := range seen {
		out = append(out, group)
	}
	sort.Strings(out)
	return out
}

// UnsatisfiedIn reports the tools in an offered set whose declared
// prerequisites that set does not also offer, and any prerequisite naming a
// tool that is not registered at all.
func (r *Registry) UnsatisfiedIn(offered []llm.ToolSchema) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	inProfile := make(map[string]bool, len(offered))
	for _, s := range offered {
		inProfile[s.Name] = true
	}

	var gaps []string
	for _, t := range r.tools {
		if !inProfile[t.Schema.Name] {
			continue
		}
		for _, need := range t.Requires {
			if _, registered := r.tools[need]; !registered {
				gaps = append(gaps, fmt.Sprintf(
					"%s requires %q, which is not a registered tool", t.Schema.Name, need))
				continue
			}
			if !inProfile[need] {
				gaps = append(gaps, fmt.Sprintf(
					"%s is offered but %s, which it needs to succeed, is not",
					t.Schema.Name, need))
			}
		}
	}
	sort.Strings(gaps)
	return gaps
}

// ReadOnlySchemas returns only the tools that cannot mutate.
func (r *Registry) ReadOnlySchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.schemasLocked(func(t Tool) bool { return t.ReadOnly })
}

// Subset returns a registry holding only the tools that pass keep, sharing this
// registry's event bus and credential scrubber.
func (r *Registry) Subset(keep func(Tool) bool) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := &Registry{
		tools:              make(map[string]Tool, len(r.tools)),
		active:             make(map[string]bool, len(r.active)),
		dynamicMode:        r.dynamicMode,
		profile:            r.profile,
		currentTurn:        r.currentTurn,
		groupLastUsed:      make(map[string]int, len(r.groupLastUsed)),
		onActivationChange: r.onActivationChange,
		bus:                r.bus,
		outputCapEnabled:   r.outputCapEnabled,
		derived:            true,
		scrub:              r.scrub,
	}
	for name, t := range r.tools {
		if keep(t) {
			out.tools[name] = t
			if r.active[name] {
				out.active[name] = true
			}
		}
	}
	out.rebuildContainersLocked()
	for _, name := range r.activationOrder {
		if _, ok := out.tools[name]; ok && out.active[name] {
			out.activationOrder = append(out.activationOrder, name)
		}
	}
	for g, turn := range r.groupLastUsed {
		out.groupLastUsed[g] = turn
	}
	return out
}

// rebuildContainersLocked regenerates the devcouncil_batch description from
// the Batchable tools currently registered on r, so a projected subset never
// advertises excluded tools inside the container schema.
func (r *Registry) rebuildContainersLocked() {
	if _, hasBatch := r.tools[BatchToolName]; !hasBatch {
		return
	}
	var batchable []string
	for _, t := range r.tools {
		if t.Batchable {
			batchable = append(batchable, t.Schema.Name)
		}
	}
	t := r.tools[BatchToolName]
	t.Schema.Description = BatchTool(batchable...).Schema.Description
	r.tools[BatchToolName] = t
}

// CloneEmpty returns an empty registry sharing this registry's event bus and
// credential scrubber, so an isolated worktree child surface re-registers its
// own filesystem-rooted tools without dropping result redaction.
func (r *Registry) CloneEmpty() *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return &Registry{
		tools:            make(map[string]Tool, len(r.tools)),
		active:           make(map[string]bool, len(r.active)),
		groupLastUsed:    make(map[string]int),
		bus:              r.bus,
		outputCapEnabled: r.outputCapEnabled,
		derived:          true,
		scrub:            r.scrub,
	}
}

// MergeMissingFrom copies any tools registered on src whose names are not yet
// registered on r.
func (r *Registry) MergeMissingFrom(src *Registry) {
	r.MergeMissingFromExcluding(src, nil)
}

// MergeMissingFromExcluding copies any tools registered on src whose names are
// not yet registered on r and are not listed in exclude.
func (r *Registry) MergeMissingFromExcluding(src *Registry, exclude map[string]bool) {
	if src == nil {
		return
	}
	src.mu.RLock()
	extra := make([]Tool, 0, len(src.tools))
	for _, t := range src.tools {
		if exclude[t.Schema.Name] {
			continue
		}
		extra = append(extra, t)
	}
	src.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range extra {
		if _, exists := r.tools[t.Schema.Name]; !exists {
			r.tools[t.Schema.Name] = t
		}
	}
}

// CopyModeFrom copies dynamic-activation state for registered tools from src.
func (r *Registry) CopyModeFrom(src *Registry) {
	if src == nil {
		return
	}
	src.mu.RLock()
	dyn := src.dynamicMode
	profile := src.profile
	turn := src.currentTurn
	active := make(map[string]bool, len(src.active))
	for k, v := range src.active {
		if v {
			active[k] = true
		}
	}
	order := slices.Clone(src.activationOrder)
	lastUsed := make(map[string]int, len(src.groupLastUsed))
	for g, u := range src.groupLastUsed {
		lastUsed[g] = u
	}
	src.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.dynamicMode = dyn
	r.profile = profile
	r.currentTurn = turn
	r.groupLastUsed = lastUsed
	if dyn {
		r.active = make(map[string]bool, len(active))
		for k := range active {
			if _, ok := r.tools[k]; ok {
				r.active[k] = true
			}
		}
		r.activationOrder = nil
		for _, k := range order {
			if r.active[k] {
				r.activationOrder = append(r.activationOrder, k)
			}
		}
		r.resolveDependenciesLocked()
	}
}

// stagePanic converts a panic in one pipeline stage into a refusal.
//
// Every stage fails closed, and each for its own reason.
//
// Pre-execute is where the write gate and the approval prompt live. A listener
// that panics there has not decided anything, and the tempting reading — carry
// on as though that listener had not been registered — is the one that must
// never be taken: it is exactly a gate that did not run, wearing the face of a
// gate that ran and allowed. So the call is refused.
//
// Execute is the tool body. A panic there may have left side effects behind —
// a partial write, a spawned process — and nothing here can undo them. What it
// must not do is report success, so the outcome is an error that names the
// stage rather than a result the model would read as work completed.
//
// Post-execute is redaction and truncation. This is the least obvious and the
// worst to get wrong: the result exists and looks fine, and returning it is
// returning output that the redactor never finished passing over. A panicking
// redactor is precisely when the raw text must not be handed back.
//
// Degraded is set in every case, so Result.Qualified() is true and the session
// log records that this outcome was not reached by the rules running cleanly.
func stagePanic(stage string, panicked any) Result {
	fmt.Fprintf(os.Stderr, "manvi: tool pipeline: %s stage panicked: %v\n%s\n",
		stage, panicked, debug.Stack())
	return Result{
		IsError:       true,
		PipelinePanic: stage,
		Text: fmt.Sprintf(
			"the %s stage of the tool pipeline failed: %v; the call was refused because a stage "+
				"that could not finish is not a stage that approved", stage, panicked),
		Degraded: []string{stage + " stage panicked: " + fmt.Sprint(panicked)},
	}
}

// cancelledBeforeRun is the refusal for a call whose context was cancelled
// before its handler was invoked, at the named stage.
func cancelledBeforeRun(stage string, err error) Result {
	res := Errorf("tool cancelled before %s: %v", stage, err)
	res.CancelledBeforeRun = true
	return res
}

// Run executes one call through the full pipeline.
func (r *Registry) Run(ctx context.Context, call Call) Result {
	return r.run(ctx, call, nil)
}

// RunWith executes one call through the full pipeline (argument snapshotting,
// cancellation checks, PreExecute, Execute, PostExecute, panic recovery,
// registration and active-state checks, schema validation, third-party
// escaping, and credential scrubbing), invoking handler in place of the
// registered tool.Handler at dispatch.
//
// RunWith is a loop-owned container dispatch hook (used by the agent loop to
// run devcouncil_batch through the registry pipeline while retaining loop
// state for inner calls). Callers must not use it to substitute unrelated
// tool handlers. A nil handler is rejected with an error result.
func (r *Registry) RunWith(ctx context.Context, call Call, handler Handler) Result {
	if handler == nil {
		return Errorf("tools: RunWith requires a non-nil handler")
	}
	return r.run(ctx, call, handler)
}

func (r *Registry) run(ctx context.Context, call Call, override Handler) (result Result) {
	// Approval must examine a snapshot, not caller-owned mutable JSON bytes.
	call.Arguments = append(json.RawMessage(nil), call.Arguments...)
	defer func() {
		// A backstop for anything the per-stage recoveries below do not cover
		// — the bus itself, or a panic raised while building a refusal. It
		// fails closed for the same reason they do.
		if panicked := recover(); panicked != nil {
			result = stagePanic("tool", panicked)
		}
		// Third-party text is made inert first, so the scrubber below sees what a
		// reader will see: a credential split by a zero-width joiner is still a
		// credential once the joiner is shown.
		thirdParty := r.thirdParty(call.Name)
		if thirdParty {
			result.Text = hygiene.EscapeResult(result.Text)
			// The notes a failed stage leaves, which quote what panicked.
			for i, note := range result.Degraded {
				result.Degraded[i] = hygiene.Escape(note)
			}
			for i, d := range result.Denials {
				result.Denials[i].Reason = hygiene.EscapeResult(d.Reason)
			}
		}
		// Scrubbed last, on the named return, so every way out of this function
		// is covered: the ordinary path, a listener short-circuit, a refusal, a
		// post-execute rewrite, and the panic recovery immediately above. A
		// credential in a panic message is still a credential.
		result.Text = r.scrubText(result.Text)
		for i, d := range result.Denials {
			result.Denials[i].Reason = r.scrubText(d.Reason)
		}
		if result.ExecPlacement != nil {
			result.ExecPlacement, _ = result.ExecPlacement.Scrub(r.scrubText)
		}
		if len(result.Content) > 0 {
			if result.Text != "" {
				result = Errorf("tool result cannot contain both Text and Content")
				return
			}
			owned := make(llm.Content, 0, len(result.Content))
			for _, block := range result.Content {
				switch b := block.(type) {
				case llm.TextBlock:
					text := b.Text
					if thirdParty {
						text = hygiene.EscapeResult(text)
					}
					owned = append(owned, llm.TextBlock{Text: r.scrubText(text)})
				case llm.ImageBlock:
					if len(b.Data) == 0 || (b.MediaType != "image/png" && b.MediaType != "image/jpeg" && b.MediaType != "image/webp" && b.MediaType != "image/gif") {
						result = Errorf("tool result has an empty image or unsupported media type")
						return
					}
					b.Data = append([]byte(nil), b.Data...)
					owned = append(owned, b)
				default:
					result = Errorf("tool result content must be text or image")
					return
				}
			}
			result.Content = owned
		}
	}()
	if err := ctx.Err(); err != nil {
		return cancelledBeforeRun("admission", err)
	}

	// Route claim verification bus events to this registry's verifier (or an
	// explicit nil binding for unattached derived child registries) without
	// mutating the ctx passed to tool handlers.
	busCtx := r.claimVerifyContext(ctx)

	pre, err := r.preExecute(busCtx, call)
	if err != nil {
		return Errorf("tool pipeline: %v", err)
	}
	if pre.panicked != nil {
		return stagePanic("pre-execute", pre.panicked)
	}
	// A listener may have rewritten the call — a path normaliser, a scope
	// clamp — so the rewritten form is what runs and what post-execute sees.
	call = pre.Call
	if err := ctx.Err(); err != nil {
		return cancelledBeforeRun("execution", err)
	}

	if pre.Decided != nil {
		// Short-circuited. The body never runs, and the loop is not told which
		// listener decided; it only sees the outcome.
		result = *pre.Decided
		// A listener that short-circuits with a rule refused the call before it
		// ran, and this is the seam a policy gate mounts on — so this is where
		// that refusal becomes Result.Blocked. Keying on the rule rather than
		// on the error alone keeps the claim narrow: only policy sets a Rule,
		// and a listener that short-circuits for some other reason (malformed
		// arguments, a stage it could not reach) is not claiming to have
		// refused anything and must not be counted as a gate denial.
		if result.IsError && result.Rule != "" {
			result.Blocked = true
		}
	} else {
		execResult, panicked, err := r.execute(ctx, call, override)
		if err != nil {
			return Errorf("tool pipeline: %v", err)
		}
		if panicked != nil {
			return stagePanic("execute", panicked)
		}
		result = execResult
	}

	post, panicked, err := r.postExecute(busCtx, call, result)
	if err != nil {
		return Errorf("tool pipeline: %v", err)
	}
	if panicked != nil {
		return stagePanic("post-execute", panicked)
	}
	return post
}

// preExecute runs the approval and policy waterfall, catching a panic rather
// than letting it past the gate.
func (r *Registry) preExecute(ctx context.Context, call Call) (ev PreExecute, err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			ev = PreExecute{Ctx: ctx, Call: call, panicked: panicked}
			err = nil
		}
	}()
	return bus.Waterfall(r.bus, PreExecute{Ctx: ctx, Call: call})
}

// execute runs the around-dispatch waterfall and, if no listener wrapped it,
// the tool body.
func (r *Registry) execute(ctx context.Context, call Call, override Handler) (result Result, panicked any, err error) {
	defer func() {
		if p := recover(); p != nil {
			panicked = p
			result = Result{}
			err = nil
		}
	}()
	ran := false
	// invoked is whether the handler itself was reached, by any Dispatch of
	// this call. Atomic because a wrapping listener may dispatch from a
	// goroutine of its own.
	var invoked atomic.Bool
	dispatchFn := func(ctx context.Context, call Call) Result {
		return r.dispatch(ctx, call, override, &invoked)
	}
	exec, err := bus.Waterfall(r.bus, Execute{
		Ctx:      ctx,
		Call:     call,
		dispatch: dispatchFn,
		ran:      &ran,
	})
	if err != nil {
		return Result{}, nil, err
	}
	// A listener that wrapped dispatch already ran the body; one that only
	// observed did not, so run it here. Asking whether it ran — rather than
	// whether the result looks empty — is what keeps a tool from executing
	// twice.
	if !ran {
		exec.Result = dispatchFn(ctx, call)
	}
	// A cancel refusal from a later Dispatch does not undo an earlier one
	// that reached the handler: the call ran, whatever this result says.
	if invoked.Load() {
		exec.Result.CancelledBeforeRun = false
	}
	return exec.Result, nil, nil
}

// postExecute runs redaction and truncation, catching a panic rather than
// returning text the redactor did not finish with.
func (r *Registry) postExecute(ctx context.Context, call Call, in Result) (out Result, panicked any, err error) {
	defer func() {
		if p := recover(); p != nil {
			panicked = p
			out = Result{}
			err = nil
		}
	}()
	post, err := bus.Waterfall(r.bus, PostExecute{Ctx: ctx, Call: call, Result: in})
	if err != nil {
		return Result{}, nil, err
	}
	return post.Result, nil, nil
}

// NormalizeAndValidateCall normalizes and validates raw JSON arguments against
// the named tool's compiled InputSchema. Returns (normalizedArgs, nil) when
// valid (or when the tool is not registered or has no compiled schema). On
// failure, leaves Result.Blocked false and Result.Rule empty.
func (r *Registry) NormalizeAndValidateCall(name string, raw json.RawMessage) (json.RawMessage, *Result) {
	r.mu.RLock()
	tool, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return raw, nil
	}
	return validateToolArgs(context.Background(), tool, Call{Name: name, Arguments: raw})
}

// ValidateCall validates raw JSON arguments against the named tool's compiled
// InputSchema. Returns nil when valid (or when the tool is not registered or
// has no compiled schema). Leaves Result.Blocked false and Result.Rule empty.
func (r *Registry) ValidateCall(name string, raw json.RawMessage) *Result {
	_, invalid := r.NormalizeAndValidateCall(name, raw)
	return invalid
}

// dispatch runs the handler for call and sets invoked just before it does.
func (r *Registry) dispatch(ctx context.Context, call Call, override Handler, invoked *atomic.Bool) Result {
	if err := ctx.Err(); err != nil {
		return cancelledBeforeRun("dispatch", err)
	}
	r.mu.RLock()
	tool, ok := r.tools[call.Name]
	isActive := !r.dynamicMode || r.active[call.Name]
	r.mu.RUnlock()
	if !ok {
		// An unknown tool is an error result rather than a panic or an empty
		// success: the model must be told it asked for something that does not
		// exist, and the turn continues.
		return Errorf("unknown tool %q", call.Name)
	}
	if !isActive {
		return Errorf("%s", inactiveMessage(tool))
	}
	if tool.Extended && tool.Group != "" {
		r.mu.Lock()
		r.touchGroupLocked(tool, r.currentTurn)
		r.mu.Unlock()
	}
	// BatchTool's InputSchema advertises strict per-item rules (including
	// additionalProperties:false) to models and ValidateCall, but when the
	// agent loop executes it via RunWith, runBatch validates the outer
	// envelope and each item individually so one malformed item is refused
	// without aborting valid sibling lookups.
	if !(call.Name == BatchToolName && override != nil) {
		normArgs, invalid := validateToolArgs(ctx, tool, call)
		if invalid != nil {
			return *invalid
		}
		call.Arguments = normArgs
	}
	fn := tool.Handler
	if override != nil {
		fn = override
	}
	if fn == nil {
		return Errorf("tool %q has no handler", call.Name)
	}
	invoked.Store(true)
	return fn(withDispatcher(ctx, r), call)
}

type dispatcherKey struct{}

func withDispatcher(ctx context.Context, r *Registry) context.Context {
	return context.WithValue(ctx, dispatcherKey{}, r)
}

// Dispatcher is the registry whose Run is executing this handler, or nil when
// the context did not come through one.
//
// A tool value is copied into every Subset and clone, closure and all, so a
// handler that captured the registry it was registered on acts on that
// registry from inside a child's. A handler that reads or changes registry
// state (search, activation) asks this instead and acts on the registry that
// actually dispatched it, which for a child is the child's own.
func Dispatcher(ctx context.Context) *Registry {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(dispatcherKey{}).(*Registry)
	return r
}

// BatchToolName is the tool that runs several independent lookups in one step.
// The agent loop runs it itself (see agent/batch.go); the registered handler
// only refuses, for a caller that reaches it without a loop.
const BatchToolName = "devcouncil_batch"

// MaxBatchCalls is the most calls one batch may carry.
const MaxBatchCalls = 16

// BatchableSchemaMarker is appended to each active Batchable tool's schema
// description in dynamic mode so devcouncil_batch does not enumerate individual
// tool names and bootstrap schema prefixes stay byte-stable across activations.
const BatchableSchemaMarker = "Batchable in devcouncil_batch."

func dynamicBatchToolDescription() string {
	return "Run up to 16 independent read-only lookups in one step, concurrently, and get back " +
		"only the lines you ask for. Name each tool in full. A batch may carry any active tool " +
		"marked batchable in its description. " +
		"Use it whenever you would otherwise make several lookups one step at a time. Calls cannot " +
		"use each other's results; anything that writes, runs a command or activates tools is refused " +
		"inside a batch. Per call: match keeps only lines matching a regular expression, max_lines " +
		"caps the lines kept (default 200)."
}

func batchToolDescription(batchable ...string) string {
	names := slices.Clone(batchable)
	slices.Sort(names)
	names = slices.Compact(names)
	lookups := "the read-only lookups of this tool list"
	if len(names) > 0 {
		lookups = strings.Join(names, ", ")
	}
	return "Run up to 16 independent read-only lookups in one step, concurrently, and get back " +
		"only the lines you ask for. Name each tool in full. The tools a batch may carry: " + lookups + ". " +
		"Use it whenever you would otherwise make several lookups one step at a time. Calls cannot " +
		"use each other's results; anything that writes, runs a command or activates tools is refused " +
		"inside a batch. Per call: match keeps only lines matching a regular expression, max_lines " +
		"caps the lines kept (default 200)."
}

// BatchTool is the batch tool's registration. Its schema has one owner here,
// beside the name the loop dispatches on. batchable is the full names of the
// tools the surface marks Batchable; the description names exactly those, so it
// cannot drift from what the loop admits. With none it says only that the
// lookups are the read-only ones the tool list marks as batchable.
func BatchTool(batchable ...string) Tool {
	return Tool{
		Schema: llm.ToolSchema{
			Name:        BatchToolName,
			Description: batchToolDescription(batchable...),
			InputSchema: json.RawMessage(`{"type":"object","properties":{"calls":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"object","properties":{"tool":{"type":"string"},"args":{"description":"the tool's arguments as a JSON object; a JSON-encoded object string is unwrapped once"},"match":{"type":"string","description":"RE2 regular expression; keep only matching lines"},"max_lines":{"type":"integer","minimum":1,"maximum":2000}},"required":["tool"],"additionalProperties":false}}},"required":["calls"],"additionalProperties":false}`),
		},
		Group:    GroupCore,
		ReadOnly: true,
		Handler: func(context.Context, Call) Result {
			return Errorf("%s is run by the agent loop and was reached without one, so nothing ran; call the tools one at a time", BatchToolName)
		},
	}
}

type viewKey struct{}

// View is how much of a tool's answer may reach the model: a batch keeps only
// the lines and bytes each call asked for, and the bytes left in the batch
// when a call's turn comes depend on the calls before it, which a handler
// running concurrently cannot know. MaxLines and MaxBytes are therefore upper
// bounds, not promises. A handler whose side effects depend on the model having
// seen its whole answer — devcouncil_read_file marks a file as read — defers
// them on Result.OnShown rather than acting under a View.
type View struct {
	MaxLines int
	MaxBytes int
	// Filtered is set when only lines matching a pattern are kept, so even a
	// short answer may not arrive whole.
	Filtered bool
	// DeferCap is set by container tools (devcouncil_batch)
	// that filter and bound the handler's raw output themselves after Run
	// returns, so PostExecute leaves the result untouched for the container's
	// own fold.
	DeferCap bool
}

// WithView attaches the view a call's answer will be cut to.
func WithView(ctx context.Context, v View) context.Context {
	return context.WithValue(ctx, viewKey{}, v)
}

// ViewFrom returns the view attached to ctx, if any. No view means the answer
// reaches the model as the handler returns it.
func ViewFrom(ctx context.Context) (View, bool) {
	v, ok := ctx.Value(viewKey{}).(View)
	return v, ok
}

type deferredShownKey struct{}

// WithDeferredShown tells a tool handler that the caller (the agent loop) may
// compact the result before the model sees it, so side effects that depend on
// the model having seen the whole answer must be deferred on Result.OnShown
// rather than committed immediately.
func WithDeferredShown(ctx context.Context) context.Context {
	return context.WithValue(ctx, deferredShownKey{}, true)
}

// DeferredShown reports whether the caller will invoke Result.OnShown once the
// answer reaches the model uncompacted.
func DeferredShown(ctx context.Context) bool {
	v, _ := ctx.Value(deferredShownKey{}).(bool)
	return v
}

type offerKey struct{}

// Offer is what the agent loop's current step put in front of the model: the
// names of the tools its request carried, and which further tools a call to
// ActivateToolName in this step would put into the next request.
//
// A handler that names another tool in its answer — a routing hint after a
// refusal — asks this rather than naming a tool the model may not have been
// given. A name the model was not offered sends it to "unknown tool" at the
// moment it is already stuck, and which tools are offered depends on the
// profile (core_tools_only, dynamic loading, the full static set), which a
// handler cannot see from its registration.
//
// No Offer in the context means the call did not come through the loop (a
// test, a host-plane call), so what the model can call is unknown and the
// handler names no other tool.
type Offer struct {
	names       map[string]struct{}
	activatable func(name string) bool
}

// NewOffer records a step's offered tool names. activatable reports whether
// activating name in this step would put it in the next request (it is
// registered, inactive, and admitted by the loop's filters); it is consulted
// only when ActivateToolName is itself among names, and nil means nothing can
// be activated.
func NewOffer(names []string, activatable func(name string) bool) Offer {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	if _, activationOffered := set[ActivateToolName]; !activationOffered {
		activatable = nil
	}
	return Offer{names: set, activatable: activatable}
}

// Offers reports whether the step's request carried name.
func (o Offer) Offers(name string) bool {
	_, ok := o.names[name]
	return ok
}

// CanActivate reports whether name is not offered but ActivateToolName was,
// and activating name would put it in the next request.
func (o Offer) CanActivate(name string) bool {
	return !o.Offers(name) && o.activatable != nil && o.activatable(name)
}

// WithOffer attaches the step's offer to a tool call's context.
func WithOffer(ctx context.Context, o Offer) context.Context {
	return context.WithValue(ctx, offerKey{}, o)
}

// OfferFrom returns the offer attached to ctx, if any.
func OfferFrom(ctx context.Context) (Offer, bool) {
	if ctx == nil {
		return Offer{}, false
	}
	o, ok := ctx.Value(offerKey{}).(Offer)
	return o, ok
}

// Batchable reports whether name is registered and admitted inside a batch.
func (r *Registry) Batchable(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return ok && t.Batchable
}

// PathAccess returns the canonical workspace-relative path access for a call
// to name with args.
//
// Tools without an explicit PathAccess function default conservatively:
// Batchable tools default to a workspace-wide read (Read: ["."]), which
// overlaps with other reads and serializes against any write; all other tools
// (and unknown tools) default to Opaque=true (full serial barrier).
func (r *Registry) PathAccess(name string, args []byte) PathAccess {
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return PathAccess{Opaque: true}
	}
	if t.PathAccess != nil {
		acc := t.PathAccess(args)
		if !t.Batchable && !acc.Opaque && len(acc.Read) == 0 && len(acc.Write) == 0 {
			return PathAccess{Opaque: true}
		}
		return acc
	}
	if t.Batchable {
		return PathAccess{Read: []string{"."}}
	}
	return PathAccess{Opaque: true}
}

// SearchToolName and ActivateToolName are the discovery tools a model calls to
// search and activate extended tools in dynamic mode. The inactive-tool message
// names ActivateToolName, so the names have one owner here.
const (
	SearchToolName   = "devcouncil_search_tools"
	ActivateToolName = "devcouncil_activate_tools"
)

func inactiveMessage(tool Tool) string {
	return fmt.Sprintf("tool %q (group %q) is registered but not currently active in context; call %s with {\"tools\": [%q]} to activate it",
		tool.Schema.Name, tool.Group, ActivateToolName, tool.Schema.Name)
}

// InactiveNote is dispatch's message for a tool that is registered but not
// active in dynamic mode, and whether name is such a tool. It lets a caller that
// refuses a call before dispatch give the model the same recovery hint dispatch
// would have.
func (r *Registry) InactiveNote(name string) (string, bool) {
	return r.inactiveNote(name, false)
}

// InactiveReadOnlyNote is like InactiveNote, restricted to tools marked
// ReadOnly. Read-only dynamic turns use it so inactive read-only lookups still
// receive activation guidance while inactive writable tools receive the generic
// refusal.
func (r *Registry) InactiveReadOnlyNote(name string) (string, bool) {
	return r.inactiveNote(name, true)
}

func (r *Registry) inactiveNote(name string, readOnlyOnly bool) (string, bool) {
	r.mu.RLock()
	tool, ok := r.tools[name]
	inactive := ok && r.dynamicMode && !r.active[name] && (!readOnlyOnly || tool.ReadOnly)
	r.mu.RUnlock()
	if !inactive {
		return "", false
	}
	return inactiveMessage(tool), true
}

// Has reports whether a tool is registered.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.tools[name]
	return ok
}

// Schema returns a read-only copy of the registered schema for name, or false
// if no tool with that name is registered.
func (r *Registry) Schema(name string) (llm.ToolSchema, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	if !ok {
		return llm.ToolSchema{}, false
	}
	s := t.Schema
	if len(s.InputSchema) > 0 {
		s.InputSchema = slices.Clone(s.InputSchema)
	}
	return s, true
}
