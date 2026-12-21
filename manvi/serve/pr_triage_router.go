package serve

import (
	"context"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/lappi"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

// PRTriageMode selects how Lappi-PR first-pass triage participates in work.review.pr.
const (
	PRTriageModeOff       = "off"
	PRTriageModeShadow    = "shadow"
	PRTriageModeEnforce   = "enforce"
	PRTriageModeLocalOnly = "local-only"
)

// PRTriageRoute is the routing decision produced by PRTriageRouter.
const (
	PRTriageRouteFastPass         = "fast_pass"
	PRTriageRouteEscalateLLM      = "escalate_llm"
	PRTriageRouteLocalNeedsReview = "local_needs_review"
)

// PRTriagePolicyProfileStrict is the default fail-closed triage policy profile.
const PRTriagePolicyProfileStrict = "strict"

// PRTriagePolicy declaratively configures Lappi-PR routing behavior and every
// deterministic escalation precondition. All named profiles remain fail-closed
// on redaction errors, secret-path withholding, and transport failures.
type PRTriagePolicy struct {
	Profile                    string
	Mode                       string
	AllowFastPass              bool
	AllowLLMEscalation         bool
	RunInShadow                bool
	EscalateOnGateBlockers     bool
	EscalateOnGateError        bool
	EscalateOnGateDegraded     bool
	EscalateOnSensitivePaths   bool
	EscalateOnDependencyPaths  bool
	EscalateOnFailedChecks     bool
	EscalateOnIncompleteImpact bool
	EscalateOnOmittedFiles     bool
	EscalateOnWithheldSecrets  bool
}

// PRTriagePolicyForMode returns the declarative strict policy for one named mode.
func PRTriagePolicyForMode(mode string) (PRTriagePolicy, *Error) {
	p := PRTriagePolicy{
		Profile:                    PRTriagePolicyProfileStrict,
		EscalateOnGateBlockers:     true,
		EscalateOnGateError:        true,
		EscalateOnGateDegraded:     true,
		EscalateOnSensitivePaths:   true,
		EscalateOnDependencyPaths:  true,
		EscalateOnFailedChecks:     true,
		EscalateOnIncompleteImpact: true,
		EscalateOnOmittedFiles:     true,
		EscalateOnWithheldSecrets:  true,
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case PRTriageModeOff:
		p.Mode = PRTriageModeOff
		p.AllowFastPass = false
		p.AllowLLMEscalation = true
		p.RunInShadow = false
		return p, nil
	case PRTriageModeShadow:
		p.Mode = PRTriageModeShadow
		p.AllowFastPass = false
		p.AllowLLMEscalation = true
		p.RunInShadow = true
		return p, nil
	case "", PRTriageModeEnforce:
		p.Mode = PRTriageModeEnforce
		p.AllowFastPass = true
		p.AllowLLMEscalation = true
		p.RunInShadow = false
		return p, nil
	case PRTriageModeLocalOnly:
		p.Mode = PRTriageModeLocalOnly
		p.AllowFastPass = true
		p.AllowLLMEscalation = false
		p.RunInShadow = false
		return p, nil
	default:
		return PRTriagePolicy{}, badRequest("lappi_mode %q must be one of %s, %s, %s, or %s",
			mode, PRTriageModeOff, PRTriageModeShadow, PRTriageModeEnforce, PRTriageModeLocalOnly)
	}
}

// ResolvePRTriagePolicy resolves the effective PRTriagePolicy from PRReviewParams,
// preserving backwards compatibility with DisableLappi and LappiShadow.
func ResolvePRTriagePolicy(params PRReviewParams) (PRTriagePolicy, *Error) {
	mode := strings.ToLower(strings.TrimSpace(params.LappiMode))
	if mode != "" {
		if params.DisableLappi && mode != PRTriageModeOff {
			return PRTriagePolicy{}, badRequest("lappi_mode %q conflicts with disable_lappi=true", mode)
		}
		if params.LappiShadow && mode != PRTriageModeShadow {
			return PRTriagePolicy{}, badRequest("lappi_mode %q conflicts with lappi_shadow=true", mode)
		}
		return PRTriagePolicyForMode(mode)
	}
	switch {
	case params.DisableLappi:
		return PRTriagePolicyForMode(PRTriageModeOff)
	case params.LappiShadow:
		return PRTriagePolicyForMode(PRTriageModeShadow)
	default:
		return PRTriagePolicyForMode(PRTriageModeEnforce)
	}
}

// PRTriageInput bundles the deterministic gate, verification, diff scope, and
// egress scrubber inputs consumed by PRTriageRouter.
type PRTriageInput struct {
	Params       PRReviewParams
	DiffScope    prDiffScope
	Gate         prgate.Report
	Verification PRReviewVerification
	Egress       *redact.Provider
}

// PRTriageCallbacks holds lazy LLM-path setup callbacks invoked ONLY when the
// router selects PRTriageRouteEscalateLLM. Fast-pass and local-only routes
// never invoke these callbacks.
type PRTriageCallbacks struct {
	ValidateEgressConsent  func() *Error
	SetupPersonasAndBudget func() *Error
	BuildPRContext         func()
	LoadLearnings          func()
	ResolveRubric          func() *Error
}

// PRTriageDecision is the structured routing outcome of PRTriageRouter.Route.
type PRTriageDecision struct {
	Route             string
	FirstPass         PRLappiFirstPass
	EscalationReasons []string
}

// PRTriageRouter owns deterministic precondition evaluation, redacted Lappi-PR
// invocation, and routing between fast_pass, escalate_llm, and local_needs_review.
type PRTriageRouter struct {
	Policy  PRTriagePolicy
	Triager PRLappiTriager
}

// NewPRTriageRouter constructs a PRTriageRouter for the given policy and triager.
func NewPRTriageRouter(p PRTriagePolicy, triager PRLappiTriager) *PRTriageRouter {
	return &PRTriageRouter{
		Policy:  p,
		Triager: triager,
	}
}

func prVerificationHasFailure(v PRReviewVerification) bool {
	for _, chk := range v.Checks {
		if chk.Status == PRCheckFailed {
			return true
		}
	}
	return false
}

// prDevMapImpactIncompleteOrFailed reports whether the DevMap blast is too
// weak to justify skipping full review: it failed, or it was used but did not
// place every changed line. "Placed" means more than Complete: a completeness
// envelope that reports incomplete, any unattributed or unavailable changed
// lines, and any coverage gap (low-confidence callers and the like) each mean
// the impact list is a lower bound, so each one escalates.
func prDevMapImpactIncompleteOrFailed(impact PRDevMapImpact) bool {
	switch impact.Status {
	case PRDevMapImpactFailed:
		return true
	case PRDevMapImpactUsed:
		if impact.CompletenessEnvelope != nil && !impact.CompletenessEnvelope.Complete {
			return true
		}
		if !impact.Complete || impact.Unattributed > 0 || impact.Unavailable > 0 {
			return true
		}
		return len(impact.CoverageGaps) > 0
	}
	return false
}

func (r *PRTriageRouter) evaluatePreconditions(
	gate prgate.Report,
	verification PRReviewVerification,
	diffScope prDiffScope,
	withheldPaths []string,
) []string {
	var reasons []string
	if r.Policy.EscalateOnGateBlockers && prGateHasBlockers(gate) {
		reasons = append(reasons, "pr_gate_blocking_failure")
	}
	if r.Policy.EscalateOnGateError && gate.Outcome == prgate.OutcomeError {
		reasons = append(reasons, "pr_gate_error")
	}
	if r.Policy.EscalateOnGateDegraded && len(gate.Degraded) > 0 {
		reasons = append(reasons, "pr_gate_degraded")
	}
	if r.Policy.EscalateOnSensitivePaths && len(gate.SensitivePaths) > 0 {
		reasons = append(reasons, "sensitive_paths_changed")
	}
	if r.Policy.EscalateOnDependencyPaths && len(gate.DependencyPaths) > 0 {
		reasons = append(reasons, "dependency_paths_changed")
	}
	if r.Policy.EscalateOnFailedChecks && prVerificationHasFailure(verification) {
		reasons = append(reasons, "verification_check_failed")
	}
	if r.Policy.EscalateOnIncompleteImpact && prDevMapImpactIncompleteOrFailed(diffScope.Impact.report) {
		reasons = append(reasons, "devmap_impact_incomplete")
	}
	if r.Policy.EscalateOnOmittedFiles && len(diffScope.FilesOmitted) > 0 {
		reasons = append(reasons, "files_omitted")
	}
	if r.Policy.EscalateOnWithheldSecrets && len(withheldPaths) > 0 {
		reasons = append(reasons, "secret_paths_withheld")
	}
	return reasons
}

func (r *PRTriageRouter) escalationRoute() string {
	if r.Policy.AllowLLMEscalation {
		return PRTriageRouteEscalateLLM
	}
	return PRTriageRouteLocalNeedsReview
}

func invokePRTriageCallbacks(cb PRTriageCallbacks) *Error {
	if cb.ValidateEgressConsent != nil {
		if err := cb.ValidateEgressConsent(); err != nil {
			return err
		}
	}
	if cb.SetupPersonasAndBudget != nil {
		if err := cb.SetupPersonasAndBudget(); err != nil {
			return err
		}
	}
	if cb.BuildPRContext != nil {
		cb.BuildPRContext()
	}
	if cb.LoadLearnings != nil {
		cb.LoadLearnings()
	}
	if cb.ResolveRubric != nil {
		if err := cb.ResolveRubric(); err != nil {
			return err
		}
	}
	return nil
}

func (r *PRTriageRouter) finish(decision PRTriageDecision, cb PRTriageCallbacks) (PRTriageDecision, *Error) {
	if decision.Route == PRTriageRouteEscalateLLM {
		if err := invokePRTriageCallbacks(cb); err != nil {
			return PRTriageDecision{}, err
		}
	}
	return decision, nil
}

// Route evaluates deterministic preconditions, optionally invokes Lappi-PR over
// redacted inputs, selects fast_pass / escalate_llm / local_needs_review, and
// invokes the lazy LLM-path callbacks only when routing to escalate_llm.
func (r *PRTriageRouter) Route(ctx context.Context, in PRTriageInput, cb PRTriageCallbacks) (PRTriageDecision, *Error) {
	if r.Policy.Mode == PRTriageModeOff {
		reason := "disabled by caller (--no-lappi)"
		return r.finish(PRTriageDecision{
			Route: r.escalationRoute(),
			FirstPass: PRLappiFirstPass{
				Status:           PRLappiStatusSkipped,
				Reading:          lappi.NotAsked.String(),
				Decision:         lappi.PRTriageDecisionEscalate,
				Escalated:        true,
				EscalationReason: reason,
				Shadow:           false,
			},
			EscalationReasons: []string{reason},
		}, cb)
	}

	// Withhold any secret-path sections (defense in depth on top of buildPRDiffScope).
	safeDiff, withheldPaths := policy.WithholdSecretDiff(in.DiffScope.DiffText)
	preconditions := r.evaluatePreconditions(in.Gate, in.Verification, in.DiffScope, withheldPaths)

	if r.Triager == nil {
		reason := "lappi client not configured"
		reasons := append([]string{reason}, preconditions...)
		return r.finish(PRTriageDecision{
			Route: r.escalationRoute(),
			FirstPass: PRLappiFirstPass{
				Status:           PRLappiStatusNotRun,
				Reading:          lappi.NotAsked.String(),
				Decision:         lappi.PRTriageDecisionEscalate,
				Escalated:        true,
				EscalationReason: reason,
				Shadow:           r.Policy.RunInShadow,
			},
			EscalationReasons: reasons,
		}, cb)
	}

	// Enforce deterministic fail-closed preconditions before asking Lappi-PR
	// when not running in shadow mode.
	if len(preconditions) > 0 && !r.Policy.RunInShadow {
		joined := strings.Join(preconditions, ",")
		return r.finish(PRTriageDecision{
			Route: r.escalationRoute(),
			FirstPass: PRLappiFirstPass{
				Status:           PRLappiStatusEscalated,
				Reading:          lappi.NotAsked.String(),
				Decision:         lappi.PRTriageDecisionEscalate,
				Escalated:        true,
				EscalationReason: joined,
				Shadow:           false,
			},
			EscalationReasons: preconditions,
		}, cb)
	}

	lappiTimeout := lappiExchangeTimeout(in.Params.LappiTimeoutMS)
	lappiCtx, lappiCancel := context.WithTimeout(ctx, lappiTimeout)
	defer lappiCancel()

	// Apply full egress redaction (dcredact + CredentialsScrubber) to diff,
	// title, description, and repository metadata before any bytes leave for
	// Lappi-PR. Fail closed on any redaction error without calling Lappi-PR.
	if in.Egress == nil {
		reason := "redaction_error: egress scrubber unavailable"
		return r.finish(PRTriageDecision{
			Route: r.escalationRoute(),
			FirstPass: PRLappiFirstPass{
				Status:           PRLappiStatusEscalated,
				Reading:          lappi.NotAsked.String(),
				Decision:         lappi.PRTriageDecisionEscalate,
				Escalated:        true,
				EscalationReason: reason,
				Shadow:           r.Policy.RunInShadow,
			},
			EscalationReasons: append([]string{reason}, preconditions...),
		}, cb)
	}
	if in.Egress.RearmCredentials != nil {
		in.Egress.RearmCredentials()
	}
	scrubField := func(name, val string) (string, string) {
		scrubbed, err := in.Egress.ScrubText(lappiCtx, val)
		if err != nil {
			return "", "redaction_error: " + name + " scrub failed"
		}
		return scrubbed, ""
	}
	scrubbedDiff, errReason := scrubField("diff", safeDiff)
	if errReason == "" {
		var scrubbedTitle, scrubbedDesc, scrubbedRepo string
		if scrubbedTitle, errReason = scrubField("title", in.Params.Title); errReason == "" {
			if scrubbedDesc, errReason = scrubField("description", in.Params.Description); errReason == "" {
				scrubbedRepo, errReason = scrubField("repository", in.Params.Repository)
			}
		}
		if errReason == "" {
			recordID, idErr := lappi.NewRecordID()
			if idErr != nil {
				recordID = strings.Repeat("0", 32)
			}
			ctxBytes := lappi.BuildPRTriageContext(lappi.PRTriageInput{
				Repository:  scrubbedRepo,
				PullNumber:  in.Params.PullNumber,
				Title:       scrubbedTitle,
				Description: scrubbedDesc,
				Diff:        []byte(scrubbedDiff),
			})
			req := lappi.NewPRTriageRequest(ctxBytes, recordID)

			started := time.Now()
			outcome := r.Triager.AskPRTriage(lappiCtx, req)
			latencyMS := outcome.Latency.Milliseconds()
			if latencyMS == 0 {
				latencyMS = time.Since(started).Milliseconds()
			}

			decision := outcome.Decision
			if decision != lappi.PRTriageDecisionPass {
				decision = lappi.PRTriageDecisionEscalate
			}
			fp := PRLappiFirstPass{
				Reading:   outcome.Reading.String(),
				Decision:  decision,
				LatencyMS: latencyMS,
				Backend:   outcome.Backend,
				Score:     outcome.Score,
				Shadow:    r.Policy.RunInShadow,
			}

			if outcome.Pass {
				switch {
				case r.Policy.RunInShadow:
					fp.Status = PRLappiStatusPassed
					fp.Escalated = true
					fp.EscalationReason = "shadow_mode"
					return r.finish(PRTriageDecision{
						Route:             PRTriageRouteEscalateLLM,
						FirstPass:         fp,
						EscalationReasons: append([]string{"shadow_mode"}, preconditions...),
					}, cb)
				case len(preconditions) > 0 || len(withheldPaths) > 0 || !r.Policy.AllowFastPass:
					reasons := preconditions
					if len(reasons) == 0 && len(withheldPaths) > 0 {
						reasons = []string{"secret_paths_withheld"}
					}
					if len(reasons) == 0 {
						reasons = []string{"policy_disallows_fast_pass"}
					}
					fp.Status = PRLappiStatusEscalated
					fp.Escalated = true
					fp.EscalationReason = strings.Join(reasons, ",")
					return r.finish(PRTriageDecision{
						Route:             r.escalationRoute(),
						FirstPass:         fp,
						EscalationReasons: reasons,
					}, cb)
				default:
					fp.Status = PRLappiStatusPassed
					fp.Escalated = false
					return PRTriageDecision{
						Route:     PRTriageRouteFastPass,
						FirstPass: fp,
					}, nil
				}
			}

			reason := outcome.Reason
			if reason == "" {
				reason = "lappi_escalated"
			}
			fp.Status = PRLappiStatusEscalated
			fp.Decision = lappi.PRTriageDecisionEscalate
			fp.Escalated = true
			fp.EscalationReason = reason
			return r.finish(PRTriageDecision{
				Route:             r.escalationRoute(),
				FirstPass:         fp,
				EscalationReasons: append([]string{reason}, preconditions...),
			}, cb)
		}
	}

	return r.finish(PRTriageDecision{
		Route: r.escalationRoute(),
		FirstPass: PRLappiFirstPass{
			Status:           PRLappiStatusEscalated,
			Reading:          lappi.NotAsked.String(),
			Decision:         lappi.PRTriageDecisionEscalate,
			Escalated:        true,
			EscalationReason: errReason,
			Shadow:           r.Policy.RunInShadow,
		},
		EscalationReasons: append([]string{errReason}, preconditions...),
	}, cb)
}
