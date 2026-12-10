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

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Group constants for logical categorization of tools.
const (
	GroupCore     = "core"
	GroupTask     = "task"
	GroupNav      = "nav"
	GroupSubagent = "subagent"
	GroupMCP      = "mcp"
	GroupArtifact = "artifact"
	GroupQuestion = "question"
	// GroupWeb is documentation lookup over the network. It is its own group
	// because it is the only one whose results come from outside this machine,
	// and an operator deciding what a child may reach needs to be able to name
	// that separately from everything else.
	GroupWeb = "web"
)

// ToolSummary is a compact descriptive summary of a registered tool for discovery.
type ToolSummary struct {
	Name        string `json:"name"`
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
	// GrantID is set when an override cleared a block.
	GrantID   string
	GrantedBy string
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
	// Denials carries structured refusal records for tools that evaluate
	// multiple gated targets in one call (such as an all-servers MCP survey).
	// When non-empty, Loop.recordPolicy records one session.PolicyDenied event
	// per entry instead of falling back to the single Blocked scalar.
	Denials []Denial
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
}

// Qualified reports whether the outcome was reached by anything other than the
// rules themselves — an override, a demotion, or a check that did not run.
// A successful result that is not qualified is an ordinary pass.
func (r Result) Qualified() bool {
	return r.GrantID != "" || r.Demoted != "" || r.Widened != "" || len(r.Degraded) > 0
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
		Text:     string(data),
		IsError:  true,
		Blocked:  true,
		Rule:     rule,
		Severity: severity,
	}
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
	// DynamicOnly marks a tool that only exists to discover or activate
	// extended tools on demand (devcouncil_search_tools, devcouncil_activate_tools).
	// It is offered only in ToolSurfaceModeDynamic and omitted in Full and CoreOnly.
	DynamicOnly bool
	// OnValidationError, when non-nil, formats a schema validation failure
	// before it is returned to the caller. Used by tools that enforce a
	// structured security refusal contract (e.g. work_* forbidden_field JSON,
	// devcouncil_define_subagent write_exceptions refusal). Schema compilation
	// and validation still run before the handler is ever invoked.
	OnValidationError func(ctx context.Context, call Call, err Result) Result

	compiled *compiledSchema
}

// ToolSurfaceMode selects which tool schemas are offered to a model.
// Full offers every non-discovery tool; Dynamic starts with the core set plus
// discovery/activation tools and loads extended groups on demand; CoreOnly
// offers only non-extended, non-discovery core tools.
type ToolSurfaceMode string

const (
	ToolSurfaceModeFull     ToolSurfaceMode = "full"
	ToolSurfaceModeDynamic  ToolSurfaceMode = "dynamic"
	ToolSurfaceModeCoreOnly ToolSurfaceMode = "core_only"
)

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
	mu               sync.RWMutex
	tools            map[string]Tool
	active           map[string]bool
	dynamicMode      bool
	bus              *bus.Bus
	outputCapEnabled bool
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
		tools:  map[string]Tool{},
		active: map[string]bool{},
		bus:    b,
	}
	_ = r.EnableOutputCap()
	return r
}

// Register adds a tool. A duplicate name is an error: two tools answering to
// one name would make which body ran depend on registration order.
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
	compiled, err := compileInputSchema(t.Schema.Name, t.Schema.InputSchema)
	if err != nil {
		return err
	}
	t.compiled = compiled
	r.tools[t.Schema.Name] = t
	if r.dynamicMode && (!t.Extended || t.Group == GroupCore) {
		r.active[t.Schema.Name] = true
	}
	return nil
}

// EnableDynamic turns on dynamic tool activation mode and activates the initial set of tools.
// If initial is empty, defaults to activating all non-extended (or GroupCore) tools.
func (r *Registry) EnableDynamic(initial ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dynamicMode = true
	r.active = make(map[string]bool)

	if len(initial) == 0 {
		for name, t := range r.tools {
			if !t.Extended || t.Group == GroupCore {
				r.active[name] = true
			}
		}
	} else {
		for _, name := range initial {
			if _, ok := r.tools[name]; ok {
				r.active[name] = true
			}
		}
	}
	r.resolveDependenciesLocked()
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
			if !t.Extended || t.Group == GroupCore {
				r.active[name] = true
			}
		}
		r.resolveDependenciesLocked()
	}
}

// Activate marks named tools or entire tool groups as active in the offered set.
// It also transitively activates any prerequisite tools declared in Requires.
func (r *Registry) Activate(namesOrGroups ...string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var newlyActivated []string
	for _, target := range namesOrGroups {
		matched := false
		// Check if target is a group name
		for name, t := range r.tools {
			if strings.EqualFold(t.Group, target) {
				matched = true
				if !r.active[name] {
					r.active[name] = true
					newlyActivated = append(newlyActivated, name)
				}
			}
		}
		// Check if target is a specific tool name
		if t, ok := r.tools[target]; ok {
			matched = true
			if !r.active[t.Schema.Name] {
				r.active[t.Schema.Name] = true
				newlyActivated = append(newlyActivated, t.Schema.Name)
			}
		}
		if !matched {
			return nil, fmt.Errorf("tools: unknown tool or group %q", target)
		}
	}

	r.resolveDependenciesLocked()
	sort.Strings(newlyActivated)
	return newlyActivated, nil
}

// Deactivate deactivates the specified tools or groups from the offered set.
func (r *Registry) Deactivate(namesOrGroups ...string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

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
	return deactivated
}

// resolveDependenciesLocked transitively activates prerequisites in Requires for all active tools.
func (r *Registry) resolveDependenciesLocked() {
	changed := true
	for changed {
		changed = false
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
					changed = true
				}
			}
		}
	}
}

// Schemas returns all registered tool schemas, sorted by name so a request is
// byte-identical across runs. Callers that build the offered set for a turn
// should use SurfaceSchemas so discovery tools are omitted outside dynamic mode.
func (r *Registry) Schemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.schemasLocked(func(t Tool) bool { return true }, false)
}

// SurfaceSchemas returns the tool schemas offered to a model for the given
// ToolSurfaceMode and readOnly flag, sorted deterministically by name.
//
//   - ToolSurfaceModeFull: all registered tools except DynamicOnly discovery tools.
//   - ToolSurfaceModeDynamic: active tools (including DynamicOnly discovery tools)
//     when dynamic mode is enabled, or all non-DynamicOnly tools otherwise.
//   - ToolSurfaceModeCoreOnly: non-extended, non-DynamicOnly tools, with
//     devcouncil_batch and devcouncil_script descriptions filtered to core
//     batchable tools only.
func (r *Registry) SurfaceSchemas(mode ToolSurfaceMode, readOnly bool) []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	switch mode {
	case ToolSurfaceModeCoreOnly:
		return r.schemasLocked(func(t Tool) bool {
			return !t.Extended && !t.DynamicOnly && (!readOnly || t.ReadOnly)
		}, true)
	case ToolSurfaceModeDynamic:
		if r.dynamicMode {
			return r.schemasLocked(func(t Tool) bool {
				return r.active[t.Schema.Name] && (!readOnly || t.ReadOnly)
			}, false)
		}
		return r.schemasLocked(func(t Tool) bool {
			return !t.DynamicOnly && (!readOnly || t.ReadOnly)
		}, false)
	default:
		return r.schemasLocked(func(t Tool) bool {
			return !t.DynamicOnly && (!readOnly || t.ReadOnly)
		}, false)
	}
}

// CoreSchemas returns the tools in the core edit loop, omitting those marked
// Extended or DynamicOnly.
func (r *Registry) CoreSchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.schemasLocked(func(t Tool) bool { return !t.Extended && !t.DynamicOnly }, true)
}

// CoreReadOnlySchemas is the intersection: core tools that cannot mutate.
func (r *Registry) CoreReadOnlySchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.schemasLocked(func(t Tool) bool { return !t.Extended && !t.DynamicOnly && t.ReadOnly }, true)
}

// ActiveSchemas returns schemas of all active tools when dynamic mode is on,
// or all non-discovery schemas when dynamic mode is off, sorted deterministically by name.
func (r *Registry) ActiveSchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.dynamicMode {
		return r.schemasLocked(func(t Tool) bool { return !t.DynamicOnly }, false)
	}
	return r.schemasLocked(func(t Tool) bool { return r.active[t.Schema.Name] }, false)
}

// ActiveCoreSchemas returns core active schemas.
func (r *Registry) ActiveCoreSchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.dynamicMode {
		return r.schemasLocked(func(t Tool) bool { return !t.Extended && !t.DynamicOnly }, true)
	}
	return r.schemasLocked(func(t Tool) bool { return r.active[t.Schema.Name] && !t.Extended && !t.DynamicOnly }, true)
}

// ActiveReadOnlySchemas returns read-only active schemas.
func (r *Registry) ActiveReadOnlySchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.dynamicMode {
		return r.schemasLocked(func(t Tool) bool { return t.ReadOnly && !t.DynamicOnly }, false)
	}
	return r.schemasLocked(func(t Tool) bool { return r.active[t.Schema.Name] && t.ReadOnly }, false)
}

// ActiveCoreReadOnlySchemas returns core read-only active schemas.
func (r *Registry) ActiveCoreReadOnlySchemas() []llm.ToolSchema {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.dynamicMode {
		return r.schemasLocked(func(t Tool) bool { return !t.Extended && !t.DynamicOnly && t.ReadOnly }, true)
	}
	return r.schemasLocked(func(t Tool) bool { return r.active[t.Schema.Name] && !t.Extended && !t.DynamicOnly && t.ReadOnly }, true)
}

func (r *Registry) schemasLocked(filter func(Tool) bool, coreOnly bool) []llm.ToolSchema {
	var hasBatchable bool
	var coreBatchable []string
	if coreOnly {
		for _, t := range r.tools {
			if t.Batchable {
				hasBatchable = true
				if !t.Extended && !t.DynamicOnly {
					coreBatchable = append(coreBatchable, t.Schema.Name)
				}
			}
		}
	}
	out := make([]llm.ToolSchema, 0, len(r.tools))
	for _, t := range r.tools {
		if filter(t) {
			s := t.Schema
			if coreOnly && hasBatchable {
				switch s.Name {
				case BatchToolName:
					s.Description = batchToolDescription(coreBatchable)
				case ScriptToolName:
					s.Description = scriptToolDescription(coreBatchable)
				}
			}
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Search performs a case-insensitive search across tool names, groups, and descriptions.
func (r *Registry) Search(query string) []ToolSummary {
	r.mu.RLock()
	defer r.mu.RUnlock()

	q := strings.ToLower(strings.TrimSpace(query))
	var out []ToolSummary
	for _, t := range r.tools {
		nameMatch := strings.Contains(strings.ToLower(t.Schema.Name), q)
		groupMatch := strings.Contains(strings.ToLower(t.Group), q)
		descMatch := strings.Contains(strings.ToLower(t.Schema.Description), q)
		if q == "" || nameMatch || groupMatch || descMatch {
			out = append(out, ToolSummary{
				Name:        t.Schema.Name,
				Group:       t.Group,
				Description: t.Schema.Description,
				Active:      !r.dynamicMode || r.active[t.Schema.Name],
				ReadOnly:    t.ReadOnly,
				Extended:    t.Extended,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ListSummaries returns summaries of all registered tools.
func (r *Registry) ListSummaries() []ToolSummary {
	return r.Search("")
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
		if t.Group == "" {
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
	return r.schemasLocked(func(t Tool) bool { return t.ReadOnly }, false)
}

// Subset returns a registry holding only the tools that pass keep, sharing this
// registry's event bus and credential scrubber.
func (r *Registry) Subset(keep func(Tool) bool) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := &Registry{
		tools:            make(map[string]Tool, len(r.tools)),
		active:           make(map[string]bool, len(r.active)),
		dynamicMode:      r.dynamicMode,
		bus:              r.bus,
		outputCapEnabled: r.outputCapEnabled,
		scrub:            r.scrub,
	}
	for name, t := range r.tools {
		if keep(t) {
			out.tools[name] = t
			if r.active[name] {
				out.active[name] = true
			}
		}
	}
	return out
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
		bus:              r.bus,
		outputCapEnabled: r.outputCapEnabled,
		scrub:            r.scrub,
	}
}

// MergeMissingFrom copies any tools registered on src whose names are not yet
// registered on r.
func (r *Registry) MergeMissingFrom(src *Registry) {
	if src == nil {
		return
	}
	src.mu.RLock()
	extra := make([]Tool, 0)
	for _, t := range src.tools {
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
	active := make(map[string]bool, len(src.active))
	for k, v := range src.active {
		if v {
			active[k] = true
		}
	}
	src.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	r.dynamicMode = dyn
	if dyn {
		r.active = make(map[string]bool, len(active))
		for k := range active {
			if _, ok := r.tools[k]; ok {
				r.active[k] = true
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

// Run executes one call through the full pipeline.
func (r *Registry) Run(ctx context.Context, call Call) (result Result) {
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
		return Errorf("tool cancelled before admission: %v", err)
	}

	pre, err := r.preExecute(ctx, call)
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
		return Errorf("tool cancelled before execution: %v", err)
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
		execResult, panicked, err := r.execute(ctx, call)
		if err != nil {
			return Errorf("tool pipeline: %v", err)
		}
		if panicked != nil {
			return stagePanic("execute", panicked)
		}
		result = execResult
	}

	post, panicked, err := r.postExecute(ctx, call, result)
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
func (r *Registry) execute(ctx context.Context, call Call) (result Result, panicked any, err error) {
	defer func() {
		if p := recover(); p != nil {
			panicked = p
			result = Result{}
			err = nil
		}
	}()
	ran := false
	exec, err := bus.Waterfall(r.bus, Execute{
		Ctx:      ctx,
		Call:     call,
		dispatch: r.dispatch,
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
		exec.Result = r.dispatch(ctx, call)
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

// ValidateCall validates raw JSON arguments against the named tool's compiled
// InputSchema. Returns nil when valid (or when the tool is not registered or
// has no compiled schema). Leaves Result.Blocked false and Result.Rule empty.
func (r *Registry) ValidateCall(name string, raw json.RawMessage) *Result {
	r.mu.RLock()
	tool, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return nil
	}
	return validateToolArgs(context.Background(), tool, Call{Name: name, Arguments: raw})
}

func (r *Registry) dispatch(ctx context.Context, call Call) Result {
	if err := ctx.Err(); err != nil {
		return Errorf("tool cancelled before dispatch: %v", err)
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
	if invalid := validateToolArgs(ctx, tool, call); invalid != nil {
		return *invalid
	}
	return tool.Handler(withDispatcher(ctx, r), call)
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

// BatchTool is the batch tool's registration. Its schema has one owner here,
// beside the name the loop dispatches on. batchable is the full names of the
// tools the surface marks Batchable; the description names exactly those, so it
// cannot drift from what the loop admits. With none it says only that the
// lookups are the read-only ones the tool list marks as batchable.
func batchToolDescription(batchable []string) string {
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

func BatchTool(batchable ...string) Tool {
	return Tool{
		Schema: llm.ToolSchema{
			Name:        BatchToolName,
			Description: batchToolDescription(batchable),
			InputSchema: json.RawMessage(`{"type":"object","properties":{"calls":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"object","properties":{"tool":{"type":"string"},"args":{"type":"object"},"match":{"type":"string","description":"RE2 regular expression; keep only matching lines"},"max_lines":{"type":"integer","minimum":1,"maximum":2000}},"required":["tool"],"additionalProperties":false}}},"required":["calls"],"additionalProperties":false}`),
		},
		Group:    GroupCore,
		ReadOnly: true,
		Handler: func(context.Context, Call) Result {
			return Errorf("%s is run by the agent loop and was reached without one, so nothing ran; call the tools one at a time", BatchToolName)
		},
	}
}

// ScriptToolName is the tool that runs a short Starlark script whose calls are
// the read-only lookups, so one step can chain them: the second call's arguments
// may come from the first call's answer. The agent loop runs it itself (see
// agent/script.go); the registered handler only refuses.
const ScriptToolName = "devcouncil_script"

const (
	// DefaultScriptCalls is how many tool calls a script may make when it names
	// no max_calls.
	DefaultScriptCalls = 16
	// MaxScriptCalls is the most max_calls may ask for.
	MaxScriptCalls = 32
	// MaxScriptBytes bounds the script's source.
	MaxScriptBytes = 16 << 10
)

func scriptToolDescription(callable []string) string {
	names := slices.Clone(callable)
	slices.Sort(names)
	names = slices.Compact(names)
	lookups := "the read-only lookups of this tool list"
	if len(names) > 0 {
		lookups = strings.Join(names, ", ")
	}
	return "Chain read-only lookups in one step with a short Starlark script (Python-like; no imports, " +
		"files or network). Use it when a lookup needs the answer of the one before it; independent lookups " +
		"belong in devcouncil_batch. Callable, by full name with keyword arguments only: " + lookups + ". " +
		"Each call returns a struct with .text (the answer, cut at 32 KiB), .error (true when the call failed or " +
		"was refused) and .truncated; json.decode parses a JSON answer. Output is what print() writes. " +
		"Example: r = devcouncil_grep(pattern=\"func Run\"); print(r.text). " +
		"Bounds: max_calls (default 16, at most 32), 1e6 interpreter steps, 30 s, 128 KiB of output; a breach " +
		"ends the script and keeps its output so far. A file read inside a script is never counted as read in " +
		"full, so read it on its own before writing it."
}

// ScriptTool is the script tool's registration, with its schema owned here
// beside the name the loop dispatches on. callable is the full names of the
// lookups the surface marks Batchable; the description names exactly those.
func ScriptTool(callable ...string) Tool {
	return Tool{
		Schema: llm.ToolSchema{
			Name:        ScriptToolName,
			Description: scriptToolDescription(callable),
			InputSchema: json.RawMessage(`{"type":"object","properties":{"script":{"type":"string","maxLength":16384},"max_calls":{"type":"integer","minimum":1,"maximum":32}},"required":["script"],"additionalProperties":false}`),
		},
		Group:    GroupCore,
		ReadOnly: true,
		OnValidationError: func(_ context.Context, call Call, errRes Result) Result {
			if _, strictErr := decodeStrictArguments(call.Arguments); strictErr != nil {
				return errRes
			}
			var args struct {
				Script   string `json:"script"`
				MaxCalls *int   `json:"max_calls"`
			}
			dec := json.NewDecoder(strings.NewReader(string(call.Arguments)))
			dec.DisallowUnknownFields()
			if decErr := dec.Decode(&args); decErr == nil {
				if len(args.Script) > MaxScriptBytes {
					return Errorf("the script is %d bytes; the limit is %d", len(args.Script), MaxScriptBytes)
				}
				if args.MaxCalls != nil && (*args.MaxCalls < 1 || *args.MaxCalls > MaxScriptCalls) {
					return Errorf("max_calls must be in 1..%d, got %d", MaxScriptCalls, *args.MaxCalls)
				}
			}
			return errRes
		},
		Extended: true,
		Handler: func(context.Context, Call) Result {
			return Errorf("%s is run by the agent loop and was reached without one, so nothing ran; call the tools one at a time", ScriptToolName)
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
	// DeferCap is set by container tools (devcouncil_batch, devcouncil_script)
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

// Batchable reports whether name is registered and admitted inside a batch.
func (r *Registry) Batchable(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	return ok && t.Batchable
}

// ActivateToolName is the tool a model calls to activate others in dynamic mode.
// The inactive-tool message names it, so the name has one owner here.
const ActivateToolName = "devcouncil_activate_tools"

func inactiveMessage(tool Tool) string {
	return fmt.Sprintf("tool %q (group %q) is registered but not currently active in context; call %s with {\"tools\": [%q]} to activate it",
		tool.Schema.Name, tool.Group, ActivateToolName, tool.Schema.Name)
}

// InactiveNote is dispatch's message for a tool that is registered but not
// active in dynamic mode, and whether name is such a tool. It lets a caller that
// refuses a call before dispatch give the model the same recovery hint dispatch
// would have.
func (r *Registry) InactiveNote(name string) (string, bool) {
	r.mu.RLock()
	tool, ok := r.tools[name]
	inactive := ok && r.dynamicMode && !r.active[name]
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
