package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// subAgentRunner runs one delegated turn against a real model.
//
// devcouncil owns the tool that dispatches sub-agents but deliberately cannot
// run one: a turn needs a provider, a model, a tool registry and a session log,
// none of which that package has or should acquire. This is the other side of
// that seam, and it lives here because this is where those four things are
// already built.
//
// Before this existed the tool reported `"status":"completed"` for work it had
// never done — it decoded the prompt and never read it. Refusing was the first
// correction; this is the second. The order matters: an unattached runner still
// refuses, so the capability being absent can never again look like success.
type subAgentRunner struct {
	mu sync.RWMutex
	// cfg is nil until attach is called. A nil cfg is a refusal, not a
	// fallback: fabricating a result is the defect this type replaced.
	cfg *subAgentConfig
}

type subAgentConfig struct {
	provider llm.Provider
	models   *llm.Registry
	model    string
	effort   string
	// effortCeiling is how far a stuck child may raise its own effort. A child
	// runs the same loop against the same model and gets stuck the same way, so
	// leaving it empty here opted every fan-out out of a mechanism its parent
	// was deliberately configured for.
	effortCeiling string
	// tiers is where each tier runs on this session's provider. Nil, or a tier
	// missing from it, means a child on that tier inherits the parent's model:
	// tiers are only resolved where a profile has been set for the provider.
	tiers agents.TierProfile
	// roster is the operator's team: the members a dispatching model may name
	// for a child. A request that names one carries it in Member; see place.
	roster agents.Roster
	// fallbacks is where a child on each tier re-runs, once, when its
	// provider is unavailable; see failover.
	fallbacks       map[agents.Tier]agents.TierSpec
	registry        *tools.Registry
	coreToolsOnly   bool
	assertInvariant bool
	autoCompact     bool
	systemPrompt    string
	// sessionID is the parent face's session identifier so child turns
	// accumulate spend under the same per-session spend breaker cap.
	sessionID string
	// native is the devcouncil surface this run's tools are bound to. It is
	// held so a child can be given its own lease session derived from the
	// dispatching agent's, rather than writing through the one every agent in
	// the process shared.
	native *devcouncil.Registry
	// meter accumulates what every child of this run spent, so the run's own
	// usage line is the whole bill and not just the dispatching agent's share.
	meter *subAgentMeter
	// sink receives the child's evidence events, attributed to it.
	//
	// The child keeps its own log — sharing the parent's would interleave two
	// conversations into one projection, and the projection is what the next
	// request is built from. But nothing observed that log, so the evidence in
	// it went nowhere. Forwarding to the sink is not sharing the log: it
	// reaches the faces and the NDJSON stream without touching what the parent
	// replays to the model.
	sink ui.Sink
	// verdictNonce mints the per-dispatch part of a verdict marker. Nil is a
	// fresh random value; a test sets it to a known one.
	verdictNonce func() string
	// guard, when set, stands between a placed child and its provider, and a
	// refusal stops the child before anything is sent. `manvi run` sets none.
	guard childGuard
}

// childGuard answers what a child placed on provider sends through, and the
// prompt it sends.
type childGuard func(ctx context.Context, provider llm.Provider, prompt string) (llm.Provider, string, error)

// guarded is this runner with guard over every provider a child is placed on.
func (r *subAgentRunner) guarded(guard childGuard) *subAgentRunner {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return r
	}
	cfg := *r.cfg
	cfg.guard = guard
	return &subAgentRunner{cfg: &cfg}
}

// newVerdictNonce is the default verdictNonce: unguessable, and unknown to
// anything written before the dispatch it is minted for.
func newVerdictNonce() string { return rand.Text() }

// maxSubAgentSteps bounds a child's turn independently of its parent's ceiling.
//
// A child is given a single scoped instruction, not an open-ended session, and
// a fan-out multiplies whatever this number is by the number of children. The
// parent's own ceiling is the wrong bound here: it was chosen for one agent
// working through a whole task, and inheriting it lets a four-way fan-out spend
// four full turns' worth of budget on what the dispatching agent framed as a
// side question.
const maxSubAgentSteps = 12

// attach gives the runner what it needs to actually run a turn.
//
// It is late-bound because devcouncil.Deps is built before the tool registry it
// would need, and long before a provider has been resolved. Constructing the
// runner empty and filling it in once those exist keeps one object identity for
// the Deps to hold, without inventing a second construction order.
func (r *subAgentRunner) attach(cfg subAgentConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg = &cfg
}

// TeamRoster is the roster the runner was last attached with; see
// devcouncil.TeamView. An unattached runner has no team.
func (r *subAgentRunner) TeamRoster() agents.Roster {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return agents.Roster{}
	}
	return r.cfg.roster
}

// TierPlacement is where a tier runs under the attached profile, or "" when
// the profile does not hold it and a child on it inherits the parent.
func (r *subAgentRunner) TierPlacement(t agents.Tier) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return ""
	}
	return r.cfg.tiers[t].Placement()
}

// TierModel is the provider and model a child on t runs on; the parent's when
// the profile does not hold t.
func (r *subAgentRunner) TierModel(t agents.Tier) (string, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cfg == nil {
		return "", ""
	}
	parent := ""
	if r.cfg.provider != nil {
		parent = r.cfg.provider.Name()
	}
	spec, held := r.cfg.tiers[t]
	if !held || strings.TrimSpace(spec.Model) == "" {
		return parent, r.cfg.model
	}
	if spec.Provider != "" {
		return spec.Provider, spec.Model
	}
	return parent, spec.Model
}

// childPlacement is where one child runs and the reasoning effort it runs at.
type childPlacement struct {
	provider      llm.Provider
	model         string
	effort        string
	effortCeiling string
	effortPlan    agent.EffortPlan
	// notes are what the placement changed about the parent's configuration
	// that the dispatching model should hear about.
	notes []string
}

// place resolves where one child is to run: the provider that will serve it,
// the model that provider is asked for, and the effort it runs at.
//
// The spec arrives unparsed because only this side holds the provider registry
// — devcouncil describes the role, this resolves it. Three sources, in order of
// authority:
//
//   - A ModelSpec that names a placement. Only an operator can write one: a
//     role registered in-process. It wins over the tier.
//   - The request's tier, resolved against the session's tier profile.
//   - The parent's own provider and model, when neither applies — no tier, or
//     a profile that does not hold it.
//
// It fails rather than falling back. A role that asks for a provider this
// invocation never enabled, or a model that provider does not serve, is a
// misconfiguration the operator has to see: quietly running the child on the
// parent's frontier model instead would answer the prompt, bill the wrong
// budget, and report nothing — and the whole point of naming a local worker is
// that the work does *not* go to the expensive model.
//
// The config is passed in rather than re-read. RunSubAgent already takes a
// snapshot under RLock and nil-checks it; re-reading r.cfg here was both an
// unsynchronised read racing attach — which the TUI calls on every submission,
// because provider, model and effort are switchable mid-session — and a second
// answer to "which config is this child running under", so a child could be
// placed against a different one than the registry and floor were built from.
func (r *subAgentRunner) place(cfg *subAgentConfig, req devcouncil.SubAgentRequest) (childPlacement, error) {
	known := func(name string) bool {
		if cfg.models == nil {
			return false
		}
		_, ok := cfg.models.Get(name)
		return ok
	}

	spec := agents.ParsePlacement(req.ModelSpec, known)
	if spec.Inherits() {
		if strings.TrimSpace(req.Member) != "" {
			return r.placeOnMember(cfg, req)
		}
		return r.placeOnTier(cfg, req)
	}

	provider, model := cfg.provider, cfg.model
	if spec.Provider != "" {
		if cfg.models == nil {
			return childPlacement{}, fmt.Errorf(
				"sub-agent %q asks to run on provider %q, but this invocation resolved no provider registry",
				req.Label, spec.Provider)
		}
		p, ok := cfg.models.Get(spec.Provider)
		if !ok {
			return childPlacement{}, fmt.Errorf(
				"sub-agent %q asks to run on provider %q, which is not enabled here (have %v)",
				req.Label, spec.Provider, cfg.models.Names())
		}
		provider = p
	}
	if spec.Model != "" {
		model = spec.Model
	}

	// Checked here as well as in the loop so the message names the child and
	// the fix. A bare provider carries the parent's model across to an adapter
	// that has no reason to serve it — "local" alone hands a frontier model
	// name to a local server — and the loop's own resolve would report that as
	// an unserved model without saying which role asked or what to write
	// instead.
	capability, ok := provider.Capability(model)
	if !ok {
		return childPlacement{}, fmt.Errorf(
			"sub-agent %q cannot run: provider %q does not serve model %q; name the placement as \"provider/model\"",
			req.Label, provider.Name(), model)
	}
	placed := childPlacement{provider: provider, model: model, effort: cfg.effort, effortCeiling: cfg.effortCeiling}
	if provider.Name() != cfg.provider.Name() || model != cfg.model {
		placed.carryEffort(capability)
	}
	return placed, nil
}

// placeOnTier resolves a child with no operator placement: onto its tier's
// model when the session's profile holds one, onto the parent's otherwise.
//
// A child on its tier starts at the tier's own effort when the profile sets
// one, and otherwise at the parent's where the tier's model accepts it. It
// inherits the parent's ceiling only when it runs on the parent's model at the
// parent's effort, which is the one configuration that ceiling was checked
// against. Carrying the ceiling anywhere else put a child on a model that does
// not reason with a ceiling it can never climb, which the loop refuses before
// the child takes a step.
func (r *subAgentRunner) placeOnTier(cfg *subAgentConfig, req devcouncil.SubAgentRequest) (childPlacement, error) {
	inherit := childPlacement{
		provider: cfg.provider, model: cfg.model,
		effort: cfg.effort, effortCeiling: cfg.effortCeiling,
	}
	if req.Tier == "" {
		return inherit, nil
	}
	spec, ok := cfg.tiers[req.Tier]
	if !ok || strings.TrimSpace(spec.Model) == "" {
		return inherit, nil
	}
	return r.placeOnSpec(cfg, req, spec, "tier "+req.Tier.String())
}

// placeOnMember resolves a child the dispatching model put on a named team
// member. The dispatch side already held the member's tier to the role's
// ceiling; this side finds where the member runs, from the roster it was
// attached with, so a member the operator removed since the dispatch was
// checked is refused rather than run on whatever the name used to mean.
func (r *subAgentRunner) placeOnMember(cfg *subAgentConfig, req devcouncil.SubAgentRequest) (childPlacement, error) {
	m, ok := cfg.roster.Member(req.Member)
	if !ok {
		return childPlacement{}, fmt.Errorf("sub-agent %q cannot run: team member %q is not on this session's roster (%s)",
			req.Label, req.Member, rosterKey)
	}
	return r.placeOnSpec(cfg, req, m.Spec, fmt.Sprintf("team member %q", m.Name))
}

// placeOnSpec places a child on a tier spec or a member's spec: on the provider
// the spec names, or the session's when it names none, at the spec's effort or
// the parent's where the model accepts it. what names the spec's source for a
// refusal.
func (r *subAgentRunner) placeOnSpec(cfg *subAgentConfig, req devcouncil.SubAgentRequest, spec agents.TierSpec,
	what string) (childPlacement, error) {
	inherit := childPlacement{
		provider: cfg.provider, model: cfg.model,
		effort: cfg.effort, effortCeiling: cfg.effortCeiling,
	}
	provider := cfg.provider
	if name := strings.TrimSpace(spec.Provider); name != "" && name != cfg.provider.Name() {
		var held bool
		if cfg.models != nil {
			provider, held = cfg.models.Get(name)
		}
		if !held {
			names := []string{}
			if cfg.models != nil {
				names = cfg.models.Names()
			}
			return childPlacement{}, fmt.Errorf(
				"sub-agent %q cannot run: %s is %q on provider %q, which this session did not build (have %v)",
				req.Label, what, spec.Model, name, names)
		}
	}
	capability, served := provider.Capability(spec.Model)
	if !served {
		return childPlacement{}, fmt.Errorf(
			"sub-agent %q cannot run: %s is %q, which provider %q does not serve",
			req.Label, what, spec.Model, provider.Name())
	}
	effort := spec.Effort
	if effort == "" && cfg.effort != "" && capability.Validate(llm.Request{Effort: cfg.effort}) == nil {
		effort = cfg.effort
	}
	if !useMechanicalEffortPlan(req) && provider.Name() == cfg.provider.Name() && spec.Model == cfg.model && effort == cfg.effort {
		return inherit, nil
	}
	// The one answer to what ceiling this tier inherits: startup checked the
	// same plan for every tier, so a refusal here means the session changed
	// under the profile, not that the profile was never checked.
	plan, baseEffort, effortCeiling, err := planChildTierEffort(capability, effort, cfg.effortCeiling, req.Mechanical)
	if err != nil {
		return childPlacement{}, fmt.Errorf("sub-agent %q cannot run: %s on %q: %w",
			req.Label, what, spec.Model, err)
	}
	placed := childPlacement{provider: provider, model: spec.Model, effort: baseEffort, effortPlan: plan}
	if plan.Escalates() {
		placed.effortCeiling = effortCeiling
	}
	return placed, nil
}

// carryEffort keeps the parent's effort and ceiling on a child an operator
// placed on another model only as far as that model can honour them.
//
// The parent's values were checked against the parent's model. On a model
// that does not reason, an effort is refused by the request check and a
// ceiling by the loop before the first step, so carrying them unchanged turned
// an operator's placement into a child that could not start. What is dropped
// is said, on the child's result, rather than dropped quietly.
func (p *childPlacement) carryEffort(capability llm.Capability) {
	// The request check is the authority on what effort a model accepts; an
	// effort-only request asks it exactly that and nothing else.
	if p.effort != "" {
		if err := capability.Validate(llm.Request{Effort: p.effort}); err != nil {
			p.notes = append(p.notes, fmt.Sprintf("ran without the parent's effort %q: %v", p.effort, err))
			p.effort, p.effortCeiling = "", ""
			return
		}
	}
	if p.effortCeiling == "" {
		return
	}
	if _, err := agent.PlanEffort(capability, p.effort, p.effortCeiling); err != nil {
		p.notes = append(p.notes, fmt.Sprintf(
			"ran without the parent's effort ceiling %q: %v", p.effortCeiling, err))
		p.effortCeiling = ""
	}
}

// childTurn is one child placed and built, not yet run.
type childTurn struct {
	loop *agent.Loop
	// prompt is what the child is asked, as its provider may be sent it.
	prompt     string
	provider   llm.Provider
	model      string
	effort     string
	effortPlan agent.EffortPlan
	// notes are what placement changed about the parent's configuration that
	// the dispatching model should hear about.
	notes   []string
	cleanup func()
	// verdictMarker is the marker this dispatch told the child to write, empty
	// when no judgement was asked for. It is what the child's answer is read
	// against: the child was given this one value, and the caller's request
	// carries only the kind of marker, which every file in a repository can
	// spell.
	verdictMarker string
	// claimVerifier is the isolated per-child claim verifier bound to the
	// child's registry and context when parent claim verification is active.
	claimVerifier *tools.ClaimVerifier
}

func (c childTurn) close() {
	if c.cleanup != nil {
		c.cleanup()
	}
}

// RunSubAgent carries out one delegated instruction and reports what came back.
//
// A child that shows evidence of being out of its depth — see
// escalationEvidence — is re-run once on the next tier up, from a fresh
// conversation, within the fan-out's escalation cap. Effort has already been
// raised by then: the loop climbs its own ladder before it gives a turn back.
func (r *subAgentRunner) RunSubAgent(ctx context.Context, req devcouncil.SubAgentRequest) (devcouncil.SubAgentResult, error) {
	cfg, err := r.config(req)
	if err != nil {
		return devcouncil.SubAgentResult{}, err
	}
	first, err := r.attempt(ctx, cfg, req)
	if spec, ok := r.failoverFor(ctx, cfg, req, err); ok {
		return r.failover(ctx, cfg, req, first, err, spec)
	}
	if first.evidence == "" {
		return first.result, err
	}
	return r.escalate(ctx, cfg, req, first, err)
}

// attemptResult is one run of a child and what, if anything, it showed about
// whether it was out of its depth.
type attemptResult struct {
	result devcouncil.SubAgentResult
	// evidence is empty unless the run showed a fact escalation acts on.
	evidence     string
	outcome      agent.Outcome
	placedEffort string
	effortPlan   agent.EffortPlan
}

// attempt places, builds and runs one child on the tier its request names.
func (r *subAgentRunner) attempt(ctx context.Context, cfg *subAgentConfig, req devcouncil.SubAgentRequest) (attemptResult, error) {
	return r.attemptWithEffort(ctx, cfg, req, "")
}

func (r *subAgentRunner) attemptWithEffort(ctx context.Context, cfg *subAgentConfig, req devcouncil.SubAgentRequest, effortOverride string) (attemptResult, error) {
	child, err := r.prepareWithEffort(ctx, cfg, req, effortOverride)
	if err != nil {
		return attemptResult{}, err
	}
	defer child.close()
	loop, provider, model := child.loop, child.provider, child.model

	// The child acts under its own lease session, copied from the dispatching
	// agent's so its writes are judged against whatever task that agent holds,
	// and its own from then on. Attached to the context because the context is
	// what already reaches every tool handler; the tools this child calls read
	// their session from there and fall back to the top-level agent's only
	// when nothing attached one.
	//
	// Without this, every concurrently-running child wrote through one shared
	// TaskID and Token. Under the race detector an eight-way fan-out of
	// children checking out eight different tasks reported four data races,
	// and a child holding TASK-C verified itself against TASK-E.
	childCtx := ctx
	if cfg.native != nil {
		childCtx = devcouncil.WithSession(ctx, cfg.native.RootSession().NewChildSession(req.Leases))
	}
	if child.claimVerifier != nil {
		childCtx = tools.WithClaimVerifier(childCtx, child.claimVerifier)
	}

	outcome, err := loop.Run(childCtx, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: child.prompt}},
	})
	// Recorded before the error is examined. A child that failed part-way
	// still spent what it spent, and a run that only counts successful
	// children under-reports exactly the turns an operator is investigating.
	spent := turnUsage(provider, model, outcome)
	cfg.meter.add(spent)
	// Every exit returns this, so the paths travel even on the failure paths.
	// A child that wrote three files and then died left three changed files
	// behind, and a parent told nothing about them cannot verify what is now
	// in its tree.
	result := devcouncil.SubAgentResult{
		Steps: outcome.Steps, Usage: spent,
		Wrote: outcome.Wrote, WroteTruncated: outcome.WroteTruncated,
	}
	if err != nil {
		return attemptResult{result: result, outcome: outcome, placedEffort: child.effort, effortPlan: child.effortPlan}, fmt.Errorf("sub-agent %q failed: %w", req.Label, err)
	}

	summary := strings.TrimSpace(outcome.Final.Text())
	evidence := escalationEvidence(outcome, summary, maxSubAgentSteps)
	if summary == "" {
		// The dispatch treats an empty summary as a failure, and it is right
		// to: a child that finished with nothing to say did not do the work its
		// prompt described. Saying so here means the report names the child
		// rather than leaving the caller to infer it from a blank field.
		return attemptResult{result: result, evidence: evidence, outcome: outcome, placedEffort: child.effort, effortPlan: child.effortPlan}, fmt.Errorf(
			"sub-agent %q ran %d step(s) and produced no answer", req.Label, outcome.Steps)
	}
	// Everything worth saying about the turn, from the one function that
	// answers that question, rather than a third hand-rolled copy.
	//
	// outcomeNotices was extracted because two faces had drifted apart. There
	// were three: this one covered a truncated answer and the step ceiling and
	// nothing else, so a child whose every write the gate refused, or which ran
	// against a server that could not parse tool calls, or whose pipeline
	// panicked, returned fluent prose with no hint of any of it. The parent
	// consumes that prose as fact — silently returning a partial or unbacked
	// answer as a complete one is the class of lie this type exists to remove.
	//
	// Appended to the summary rather than logged, because the dispatching model
	// is this turn's only reader: the child's own session log is not persisted.
	for _, n := range outcomeNotices(outcome, maxSubAgentSteps) {
		summary = devcouncil.AppendSubAgentNote(summary, n.Text)
	}
	for _, n := range child.notes {
		summary = devcouncil.AppendSubAgentNote(summary, n)
	}

	result.Summary = summary
	// Read out of the child's own answer against a stated contract, and
	// reconciled to fail closed. A judging role is asked for one line in a
	// fixed shape; anything else — a missing line, a pass that still lists
	// objections — comes back as no judgement rather than as a pass, which
	// is the only direction it is safe to be wrong in.
	result.Verdict = devcouncil.ParseVerdict(child.verdictMarker, summary)
	if evidence == "" && req.Verdict != "" && !result.Verdict.Judged {
		evidence = "no verdict reached when one was asked for"
	}
	return attemptResult{result: result, evidence: evidence, outcome: outcome, placedEffort: child.effort, effortPlan: child.effortPlan}, nil
}

// config takes the runner's configuration for one child, refusing a child no
// model is attached to run or that was given nothing to do.
func (r *subAgentRunner) config(req devcouncil.SubAgentRequest) (*subAgentConfig, error) {
	r.mu.RLock()
	cfg := r.cfg
	r.mu.RUnlock()

	if cfg == nil {
		return nil, fmt.Errorf(
			"sub-agents are not available in this invocation: no model is attached to run one")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return nil, fmt.Errorf("sub-agent %q was given no prompt", req.Label)
	}
	return cfg, nil
}

// forwardChildEvents is the log observer that carries a child's evidence to the
// parent's sink, attributed to the child.
func forwardChildEvents(sink ui.Sink, label string) func(session.Event) {
	return func(e session.Event) {
		// Assistant chunks are the child's prose stream, and the child's
		// answer already returns through the tool result. Forwarding them
		// would interleave two transcripts in the terminal for no gain.
		// Everything else is evidence about what the child's tools and the
		// gate actually did, which is exactly what was being lost.
		if e.Type == session.AssistantChunk {
			return
		}
		for _, out := range ui.Project(e) {
			// Filtered on the *projected* kind, not the session type,
			// because the projection is where the damage is: a child's
			// UserMessage becomes KindTurnStart and its TurnEnd becomes
			// KindTurnEnd. Forwarding those put four turn.start and four
			// turn.end lines inside one turn on the NDJSON stream — whose
			// documented contract is that a CI job can delimit turns by
			// kind — and rendered each child's prompt in the terminal with
			// the same ▌ banner a user submission gets.
			//
			// A child's turn is not a turn of this session. Its evidence
			// belongs here; its frame does not.
			//
			// Nor its step.usage. The children's tokens already reach the
			// parent's turn.usage through the usage meter, and consumers sum
			// that event, so forwarding each child step would count them a
			// second time. verify.report and diagnostic are evidence, not
			// totals, and are forwarded with the agent's label.
			if out.Kind == ui.KindTurnStart || out.Kind == ui.KindTurnEnd ||
				out.Kind == ui.KindStepUsage || out.Kind == ui.KindStatus {
				continue
			}
			out.Agent = label
			sink.Emit(out)
		}
	}
}

// prepare builds one child's turn under cfg — its tool surface, its log, where
// it runs and the loop it runs in — and sends nothing.
func (r *subAgentRunner) prepare(ctx context.Context, cfg *subAgentConfig, req devcouncil.SubAgentRequest) (childTurn, error) {
	return r.prepareWithEffort(ctx, cfg, req, "")
}

func (r *subAgentRunner) prepareWithEffort(ctx context.Context, cfg *subAgentConfig, req devcouncil.SubAgentRequest, effortOverride string) (childTurn, error) {
	// The two rules no role may touch. Composed as a function so the narrowed
	// surface below is literally this one plus more removals — a role can only
	// ever intersect with it, never union.
	floor := func(t tools.Tool) bool {
		// No child may spawn children. The depth bound is structural rather
		// than a counter: the dispatching tools are absent from the child's
		// registry, so there is no path to a grandchild to count. A counter
		// would have to be threaded through every layer and would still be one
		// missed increment away from a fan-out that multiplies without limit.
		//
		// The whole group goes, not one name. Removing only
		// devcouncil_spawn_subagents left the bound one tool wide:
		// devcouncil_invoke_subagent calls the very same runner, so a child
		// holding it produced a grandchild, and devcouncil_manage_subagents let
		// that child kill its own siblings out of a shared instance manager.
		// The named check stays beside the group check on purpose — if that
		// tool is ever regrouped, the structural rule must not quietly move
		// with it.
		if t.Group == tools.GroupSubagent || t.Schema.Name == spawnSubagentsTool {
			return false
		}
		// No child holds the board, reads included. The work_* write tools
		// refuse an inherited session on their own, but a refusal is a second
		// line: the child's lease is its parent's, so a child that could call
		// them would be acting on a board identity it does not own. Absence is
		// the first line, and it covers a role that names a work_ tool in
		// allowed_tools, which can only narrow this floor. A child that needs
		// board content is handed it in its prompt by the parent, which read it.
		if devcouncil.IsWorkTool(t.Schema.Name) {
			return false
		}
		// ReadOnly is enforced by absence, not by hiding the schema. The
		// contract on SubAgentRequest says a runner that cannot honour it must
		// fail rather than hand back a child that can write, and a registry
		// that still holds the write tools honours nothing: Registry.Run
		// dispatches by name whether or not the schema was offered.
		//
		// It is a floor and not a ceiling for the caller: a dispatch that asked
		// for a non-mutating child never receives a writing one because the
		// role permits writes. The named exceptions below are not an escape
		// from that. They are stripped at the dispatch site whenever the caller
		// asked for read-only — see spawnSubagents and invokeSubagents — so
		// what reaches here is only ever a role lifting its *own* floor for
		// tools it named one at a time.
		if req.ReadOnly && !t.ReadOnly && !req.Surface.PermitsWrite(t.Schema.Name) {
			return false
		}
		return true
	}

	baseRegistry := cfg.registry
	var cleanup func()
	if wtRoot := strings.TrimSpace(req.WorktreePath); wtRoot != "" {
		if cfg.native == nil {
			return childTurn{}, fmt.Errorf(
				"sub-agent %q cannot run in isolated worktree %s: no native tool surface is attached to re-root",
				req.Label, wtRoot)
		}
		parentGate := cfg.native.Gate()
		wtGate := &gate.Gate{
			Flags:                 parentGate.Flags,
			Ledger:                parentGate.Ledger,
			Root:                  wtRoot,
			Subsystems:            parentGate.Subsystems,
			GlobalAllowedCommands: append([]string(nil), parentGate.GlobalAllowedCommands...),
			Matcher:               parentGate.Matcher,
			OnIssue:               parentGate.OnIssue,
			OnChange:              parentGate.OnChange,
		}
		// The artifact store and the MCP manager are rooted at the worktree too:
		// inheriting the parent's would let a child write artifacts into, and
		// start servers from, the parent checkout it was isolated from. A store
		// the worktree's state directory refuses is carried as the refusal, so
		// the child's artifact tools fail closed rather than falling back.
		wtArtifacts, wtArtifactsErr := newArtifactStoreFor(wtRoot)
		if wtArtifactsErr != nil {
			wtArtifacts = nil
		}
		var wtMCP *mcp.Manager
		if parentGate != nil && parentGate.Flags != nil {
			var err error
			wtMCP, err = buildMCP(ctx, parentGate.Flags, wtRoot)
			if err != nil {
				return childTurn{}, fmt.Errorf("sub-agent %q could not configure isolated worktree MCP: %w", req.Label, err)
			}
		} else {
			wtMCP = mcp.NewDisabledManager(wtRoot, "no flag registry attached to worktree sub-agent")
		}
		wtCtx, slowLookup := hostprogram.WatchLookups(ctx)
		wtMap := warmMapClientIfAvailable(wtCtx, wtRoot)
		wtGrep := grepClient(wtCtx, wtRoot)
		closeWT := func() {
			wtMCP.CloseAll()
			if wtMap != nil {
				_ = wtMap.Close()
			}
		}
		if err := slowLookup(); err != nil {
			closeWT()
			return childTurn{}, fmt.Errorf("sub-agent %q could not build isolated worktree surface: %w", req.Label, err)
		}
		wtNative, err := cfg.native.ForWorktree(devcouncil.WorktreeDeps{
			Root:         wtRoot,
			Gate:         wtGate,
			Map:          wtMap,
			Grep:         wtGrep,
			Artifacts:    wtArtifacts,
			ArtifactsErr: wtArtifactsErr,
			MCP:          wtMCP,
		})
		if err != nil {
			closeWT()
			return childTurn{}, fmt.Errorf("sub-agent %q could not build isolated worktree surface: %w", req.Label, err)
		}
		reRooted := cfg.registry.CloneEmpty()
		if err := wtNative.Register(reRooted); err != nil {
			closeWT()
			return childTurn{}, fmt.Errorf("sub-agent %q could not register isolated worktree tools: %w", req.Label, err)
		}
		reRooted.MergeMissingFromExcluding(cfg.registry, nativeToolNames(cfg.native))
		reRooted = reRooted.Subset(func(t tools.Tool) bool {
			return cfg.registry.Has(t.Schema.Name)
		})
		reRooted.CopyModeFrom(cfg.registry)
		baseRegistry = reRooted
		cleanup = closeWT
	}

	registry := baseRegistry.Subset(floor)
	if req.Surface.Constrains() {
		// A role's declared surface removes further, and only further: Permits
		// is consulted after the floor has already said yes, so naming a tool
		// in allowed_tools cannot hand back something the floor took away.
		//
		// Enforced by absence for the same reason the floor is. Offering the
		// child a narrowed schema list while its registry still held the MCP
		// tools would leave `enable_mcp_tools: false` meaning "the model was
		// not reminded of these", which is not what an operator writing it
		// believes they wrote.
		narrowed := baseRegistry.Subset(func(t tools.Tool) bool {
			return floor(t) && req.Surface.Permits(t.Schema.Name, t.Group)
		})
		if stranded := surfaceDeadEnds(baseRegistry, registry, narrowed); len(stranded) > 0 {
			if cleanup != nil {
				cleanup()
			}
			return childTurn{}, fmt.Errorf(
				"sub-agent %q cannot run: its role's tool surface strands a tool that can never succeed — %s; "+
					"name the prerequisite in allowed_tools, or drop the tool that needs it",
				req.Label, strings.Join(stranded, "; "))
		}
		registry = narrowed
	}

	var childCV *tools.ClaimVerifier
	if parentCV := cfg.registry.ClaimVerifier(); parentCV != nil {
		childRoot := strings.TrimSpace(req.WorktreePath)
		if childRoot == "" {
			childRoot = parentCV.WorkspaceRoot()
		}
		var err error
		childCV, err = tools.NewClaimVerifier(childRoot)
		if err != nil {
			if cleanup != nil {
				cleanup()
			}
			return childTurn{}, fmt.Errorf("sub-agent %q could not initialize claim verifier: %w", req.Label, err)
		}
		registry.SetClaimVerifier(childCV)
	}

	// A child gets its own log. Sharing the parent's would interleave two
	// conversations into one projection, and the projection is what the next
	// request is built from — the parent would find the child's tool results
	// answering calls it never made.
	log := newSessionLog()
	if cfg.guard != nil {
		log = newGuardedSessionLog()
	}
	if cfg.sink != nil {
		log.Observe(forwardChildEvents(cfg.sink, req.Label))
	}

	placed, err := r.place(cfg, req)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return childTurn{}, err
	}
	if effortOverride != "" {
		placed.effort = effortOverride
		placed.effortCeiling = ""
	}
	prompt := req.Prompt
	if cfg.guard != nil {
		var guarded llm.Provider
		guarded, prompt, err = cfg.guard(ctx, placed.provider, prompt)
		if err != nil {
			if cleanup != nil {
				cleanup()
			}
			return childTurn{}, fmt.Errorf("sub-agent %q cannot run: %w", req.Label, err)
		}
		placed.provider = guarded
	}

	// A child asked for a judgement is told, in its own prompt, the exact shape
	// the judgement has to arrive in. The instruction and the reader are
	// written together in verdict.go for the reason every parse-the-prose
	// scheme fails: a contract only one side knows about is not a contract.
	//
	// The marker is minted for this dispatch. A constant marker is spelled in
	// this file and in every document the child may quote back, and a line of
	// quoted file text that starts with it was a verdict.
	verdictMarker := ""
	verdictInstruction := ""
	if strings.TrimSpace(req.Verdict) != "" {
		nonce := cfg.verdictNonce
		if nonce == nil {
			nonce = newVerdictNonce
		}
		verdictMarker = devcouncil.DispatchVerdictMarker(req.Verdict, nonce())
		verdictInstruction = devcouncil.VerdictInstruction(verdictMarker)
	}

	systemPrompt, promptReport := assembleSubAgentPrompt(cfg.systemPrompt, req.SystemPrompt, verdictInstruction)
	if err := recordPromptAssembly(log, promptReport, systemPrompt, 0, specIdentity{}); err != nil {
		if cleanup != nil {
			cleanup()
		}
		return childTurn{}, fmt.Errorf("sub-agent %q could not record prompt assembly: %w", req.Label, err)
	}

	var inbox <-chan string
	if req.ConsumeInbox != nil {
		var detach func()
		inbox, detach = req.ConsumeInbox()
		if detach != nil {
			prevCleanup := cleanup
			cleanup = func() {
				detach()
				if prevCleanup != nil {
					prevCleanup()
				}
			}
		}
	}

	loop, err := newTurnLoop(ctx, turnFace{
		maxSteps:  maxSubAgentSteps,
		maxTokens: req.MaxTokens,
		// ReadOnly narrows the schemas the child is offered to match the
		// registry it actually has. Both are needed and they answer different
		// questions: this one stops the model wasting steps asking for tools
		// that would come back "unknown", the registry subset above is what
		// makes the answer "unknown" rather than "done".
		readOnly:    req.ReadOnly,
		autoCompact: cfg.autoCompact,
		// No end-of-turn check: the child's written paths come back through
		// SubAgentResult.Wrote and the parent's check covers them.
	}, turnDeps{
		provider: placed.provider,
		// The same model registry the parent uses, so a child's request gets the
		// same assembly-time capability check. Without it an impossible request
		// surfaces as a 400 mid-turn instead of a refusal before the wire.
		models:          cfg.models,
		model:           placed.model,
		effort:          placed.effort,
		effortCeiling:   placed.effortCeiling,
		systemPrompt:    systemPrompt,
		coreToolsOnly:   cfg.coreToolsOnly,
		assertInvariant: cfg.assertInvariant,
		sessionID:       cfg.sessionID,
		log:             log,
		tools:           registry,
		inbox:           inbox,
		// The guard is the egress rule for this child: it sends a model on
		// this machine the text as it is and redacts for every other.
		egressGuarded: cfg.guard != nil,
	})
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return childTurn{}, fmt.Errorf("sub-agent %q could not be started: %w", req.Label, err)
	}
	return childTurn{
		loop: loop, prompt: prompt, provider: placed.provider, model: placed.model,
		effort: placed.effort, effortPlan: placed.effortPlan,
		notes: placed.notes, cleanup: cleanup, verdictMarker: verdictMarker,
		claimVerifier: childCV,
	}, nil
}

// AdmitSubAgents sizes what each child's first request will reserve against
// the spend cap its provider is metered by, so the fan-out can be refused
// before any child starts rather than one request at a time after they have.
//
// A child that cannot be prepared, or whose metered request cannot be sized,
// reserves nothing here. That is not treating it as free: the same refusal —
// the same placement error, the same unpriced model — ends that child on its
// first request, before anything is sent, and it reports the reason itself.
func (r *subAgentRunner) AdmitSubAgents(ctx context.Context, reqs []devcouncil.SubAgentRequest) (agents.Budget, []int64, error) {
	reserves := make([]int64, len(reqs))
	var ledger *budget.Ledger
	for i, req := range reqs {
		cfg, err := r.config(req)
		if err != nil {
			continue
		}
		// Placed first, because placing is cheap and preparing is not: a
		// child on a provider the cap does not meter needs no estimate, and
		// an unmetered session should pay nothing for admission.
		placed, err := r.place(cfg, req)
		if err != nil {
			continue
		}
		metered, ok := placed.provider.(*budget.Provider)
		if !ok || metered.Ledger == nil {
			continue
		}
		child, err := r.prepare(ctx, cfg, req)
		if err != nil {
			continue
		}
		draft := child.loop.Draft(ctx, llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: req.Prompt}},
		})
		child.close()
		amount, err := metered.Estimate(draft)
		if err != nil {
			continue
		}
		// One ledger file is one cap, however many handles on it the
		// providers were built with. Two files are two caps, and a fan-out
		// admitted against one of them could overspend the other.
		if ledger != nil && ledger.Path() != metered.Ledger.Path() {
			return nil, nil, fmt.Errorf("the children draw on two spend caps (%s and %s), and a fan-out is admitted against one",
				ledger.Path(), metered.Ledger.Path())
		}
		ledger = metered.Ledger
		reserves[i] = amount
	}
	if ledger == nil {
		return nil, reserves, nil
	}
	return ledgerBudget{ledger}, reserves, nil
}

// The admitter is found by a type assertion in the dispatch, so a signature
// that drifted would not fail to compile there — it would quietly turn
// admission off. Asserted here so it fails to compile instead.
var _ devcouncil.SubAgentAdmitter = (*subAgentRunner)(nil)

// ledgerBudget is a spend-cap ledger as the fan-out pool sees it.
type ledgerBudget struct{ *budget.Ledger }

func (ledgerBudget) Exhausted(err error) bool   { return errors.Is(err, budget.ErrExhausted) }
func (ledgerBudget) Render(amount int64) string { return budget.USD(amount) }

// turnUsage is what one turn spent, in the shape a usage line totals: its
// token counts, where it ran, and what its priced steps cost.
func turnUsage(provider llm.Provider, model string, outcome agent.Outcome) devcouncil.SubAgentUsage {
	return devcouncil.SubAgentUsage{
		Model:              provider.Name() + "/" + model,
		InputTokens:        outcome.Usage.InputTokens,
		OutputTokens:       outcome.Usage.OutputTokens,
		ReasoningTokens:    outcome.Usage.ReasoningTokens,
		CacheReadTokens:    outcome.Usage.CacheReadTokens,
		CacheWriteTokens:   outcome.Usage.CacheWriteTokens,
		WebSearchRequests:  outcome.Usage.WebSearchRequests,
		CostNanoUSD:        outcome.CostNanoUSD,
		SettledCostNanoUSD: outcome.SettledCostNanoUSD,
		PricingSource:      outcome.PricingSource,
		TaskID:             outcome.TaskID,
		UnpricedSteps:      outcome.UnpricedSteps,
	}
}

// spawnSubagentsTool is the dispatching tool a child must never be given.
const spawnSubagentsTool = "devcouncil_spawn_subagents"

// surfaceDeadEnds names the tools a role's own narrowing stranded: offered to
// the child while the prerequisite they cannot succeed without was removed.
//
// tools.Tool.Requires exists because narrowing an offered set was once able to
// build exactly this. `llm.local.core_tools_only` shipped offering
// devcouncil_verify_task, which cannot report anything without a lease, while
// dropping devcouncil_checkout_task, the only tool that takes one — and the
// refusal the model got back named the tool that had just been taken away. An
// allowlist is a second way to build that dead end, from a role definition
// instead of a flag.
//
// The comparison against the floor's own set is the load-bearing part. A
// read-only child already loses devcouncil_checkout_task while keeping the
// read-only devcouncil_verify_task that needs it, so a bare UnsatisfiedIn on
// the narrowed set reports a gap for every read-only child ever dispatched.
// That gap is the caller's read_only, not the role's list, and blaming the role
// for it would turn a true report into noise nobody reads. Only what the role
// added is the role's to answer for.
func surfaceDeadEnds(parent *tools.Registry, floor, narrowed *tools.Registry) []string {
	inherited := map[string]bool{}
	for _, gap := range parent.UnsatisfiedIn(floor.Schemas()) {
		inherited[gap] = true
	}
	var added []string
	for _, gap := range parent.UnsatisfiedIn(narrowed.Schemas()) {
		if !inherited[gap] {
			added = append(added, gap)
		}
	}
	return added
}

// subAgentMeter totals what every sub-agent of one run spent.
//
// It exists because the number a run prints is the number a benchmark records,
// and that number counted the dispatching agent alone. Children do the bulk of
// a fan-out's work and therefore the bulk of its spend: measured on an
// eight-way fan-out, the run reported 2,200 of 38,200 input tokens actually
// consumed. A cost figure that is wrong by seventeen times in the cheap
// direction is worse than none, because it is acted on.
//
// It keeps one total per model rather than one overall, because a total that
// has forgotten which model spent what cannot be turned into money once the
// children run on different models. Per-child figures already travel back in
// each fan-out's own tool result, where the dispatching model can read them.
type subAgentMeter struct {
	mu      sync.Mutex
	byModel map[string]devcouncil.SubAgentUsage
	onAdd   func()
}

// SetObserver installs a callback invoked whenever a sub-agent records spend.
func (m *subAgentMeter) SetObserver(fn func()) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onAdd = fn
	m.mu.Unlock()
}

func (m *subAgentMeter) add(u devcouncil.SubAgentUsage) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.byModel == nil {
		m.byModel = map[string]devcouncil.SubAgentUsage{}
	}
	total := m.byModel[u.Model]
	total.Model = u.Model
	total.Add(u)
	m.byModel[u.Model] = total
	cb := m.onAdd
	m.mu.Unlock()
	if cb != nil && u.Any() {
		cb()
	}
}

// Total returns what the children of this run have spent so far, across every
// model.
func (m *subAgentMeter) Total() devcouncil.SubAgentUsage {
	var total devcouncil.SubAgentUsage
	for _, u := range m.ByModel() {
		total.Add(u)
	}
	return total
}

// ByModel returns what the children of this run have spent so far, one total
// per model, ordered by model.
func (m *subAgentMeter) ByModel() []devcouncil.SubAgentUsage {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]devcouncil.SubAgentUsage, 0, len(m.byModel))
	for _, u := range m.byModel {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// Since returns what the children spent after before was taken from ByModel,
// one total per model, dropping models that spent nothing in between.
func (m *subAgentMeter) Since(before []devcouncil.SubAgentUsage) []devcouncil.SubAgentUsage {
	prior := make(map[string]devcouncil.SubAgentUsage, len(before))
	for _, u := range before {
		prior[u.Model] = u
	}
	var out []devcouncil.SubAgentUsage
	for _, now := range m.ByModel() {
		was := prior[now.Model]
		delta := devcouncil.SubAgentUsage{
			Model:            now.Model,
			InputTokens:      now.InputTokens - was.InputTokens,
			OutputTokens:     now.OutputTokens - was.OutputTokens,
			ReasoningTokens:  now.ReasoningTokens - was.ReasoningTokens,
			CacheReadTokens:  now.CacheReadTokens - was.CacheReadTokens,
			CacheWriteTokens: now.CacheWriteTokens - was.CacheWriteTokens,
			CostNanoUSD:      now.CostNanoUSD - was.CostNanoUSD,
			UnpricedSteps:    now.UnpricedSteps - was.UnpricedSteps,
		}
		if delta.Any() {
			out = append(out, delta)
		}
	}
	return out
}

// assembleSubAgentPrompt builds a child agent's system prompt through
// prompt.Assembler so the base role/parent prompt and optional verdict
// contract are tracked as named, ordered sections rather than concatenated.
func assembleSubAgentPrompt(parentPrompt, rolePrompt, verdictInstruction string) (string, prompt.Report) {
	var sources []prompt.Source
	if strings.TrimSpace(rolePrompt) != "" {
		sources = append(sources, prompt.Static("role-prompt", 10, true, rolePrompt))
	} else if strings.TrimSpace(parentPrompt) != "" {
		sources = append(sources, prompt.Static("parent-prompt", 10, true, parentPrompt))
	}
	if strings.TrimSpace(verdictInstruction) != "" {
		sources = append(sources, prompt.Static("verdict-contract", 20, true, verdictInstruction))
	}
	text, report, _ := assembleSections(sources, 0)
	return text, report
}

// nativeToolNames returns the full set of tool names in native's catalogue,
// including conditionally registered tools like devcouncil_load_skill, so a
// worktree child's filtered merge never pulls a parent-rooted native tool back
// into the child registry.
func nativeToolNames(native *devcouncil.Registry) map[string]bool {
	if native == nil {
		return nil
	}
	catalogue := native.Tools()
	names := make(map[string]bool, len(catalogue))
	for _, t := range catalogue {
		names[t.Schema.Name] = true
	}
	return names
}
