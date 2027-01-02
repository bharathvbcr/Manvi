package devcouncil

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/hosttelemetry/cmdclassify"
	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func (r *Registry) execCommand(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		Command   string   `json:"command"`
		Artifacts []string `json:"artifacts,omitempty"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.Command) == "" {
		return tools.Errorf("command is required")
	}

	task, refusal := r.authorisingTask(ctx, "running commands")
	if refusal != nil {
		return *refusal
	}

	decision, err := r.deps.Gate.EvaluateCommand(args.Command, task)
	if err != nil {
		return unavailable("command policy decision", err)
	}
	decision = r.demoteYoloUnreadableCommand(decision)

	if decision.Blocked() {
		escalated, ok := r.escalate(ctx, decision, args.Command)
		if !ok {
			return r.refusal(decision)
		}
		decision = escalated

		// Clearing the command is not clearing the write.
		//
		// The gate runs its redirect rung only on a command it is about to
		// permit, so a command denied when EvaluateCommand ran had its
		// redirect targets skipped -- and an escalation issues the grant
		// afterwards. That left the write half judged by nobody: a human
		// cleared `cat seed.txt > unplanned.txt` and the write landed on a
		// path a direct write_file would have refused as scope.unplanned. The
		// human was asked once, about the command.
		//
		// Only the redirect rung is re-run, not the whole ladder. Re-running
		// EvaluateCommand would re-litigate the command half against its
		// normalized target, which the just-issued grant deliberately does not
		// match -- the grant is keyed to the raw command the human was shown.
		taskID := ""
		if task != nil {
			taskID = task.ID
		}
		refused, err := gate.EvaluateRedirectsOpsInRoot(args.Command, r.deps.Root, taskID, task != nil,
			func(target string, op dc.Operation) (policy.Decision, error) {
				return r.deps.Gate.EvaluateWrite(target, task, op)
			},
			func(siblingRoot, target string, op dc.Operation) (policy.Decision, error) {
				hardRules, _, err := flags.EffectiveHardRules(r.deps.Gate.Flags)
				if err != nil {
					return policy.Decision{}, err
				}
				d := policy.FileGate{
					Root:       siblingRoot,
					Subsystems: r.deps.Gate.Subsystems,
					HardRules:  hardRules,
					Matcher:    r.deps.Gate.Matcher,
				}.EvaluateFileChange(target, nil, op, false)
				if d.Blocked() && d.Severity == policy.Hard {
					return d, nil
				}
				return policy.Decision{
					Action: policy.Allow,
					Reason: "Sibling worktree write passed hard rules.",
					Target: target,
				}, nil
			})
		if err != nil {
			return unavailable("redirect target policy decision", err)
		}
		if refused.Refused {
			return r.refusal(refused.Decision)
		}
	}

	// Artifacts land in the repository without the command's redirect rung
	// having seen their paths, so the write gate's hard rules (git metadata,
	// secrets) are asked about each: here about the patterns, to refuse a named
	// path before anything runs, and in admit about the files that come back,
	// because a glob or a directory matches paths it does not name.
	patterns, err := cleanArtifactPatterns(args.Artifacts)
	if err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	for _, pattern := range patterns {
		d, err := r.deps.Gate.EvaluateWrite(pattern, task, dc.OpWrite)
		if err != nil {
			return unavailable("artifact path policy decision", err)
		}
		if d.Blocked() && d.Severity == policy.Hard {
			return r.refusal(d)
		}
	}
	var artifacts *artifactRequest
	if len(patterns) > 0 {
		artifacts = &artifactRequest{patterns: patterns, admit: func(rel string) error {
			d, err := r.deps.Gate.EvaluateWrite(rel, task, dc.OpWrite)
			if err != nil {
				return fmt.Errorf("artifact path policy decision: %w", err)
			}
			if d.Blocked() && d.Severity == policy.Hard {
				return fmt.Errorf("%s: %s", d.Rule, d.Reason)
			}
			return nil
		}}
	}

	// An offload deadline that is set but invalid fails here, before the ref
	// snapshot and before anything runs; it applies only to a command that
	// would actually be offloaded.
	var offloadTimeout time.Duration
	if r.willOffload(args.Command) {
		d, terr := r.forgeOffloadTimeout()
		if terr != nil {
			return tools.Errorf("forge offload refused: %v", terr)
		}
		offloadTimeout = d
	}

	// The refs as they stand before the shell runs; see refguard.go. A command
	// string cannot be read well enough to say what it will commit, so the check
	// is on the refs it leaves behind. Where the refs cannot be recorded in a
	// repository, nothing runs: an unrecorded start is a check that cannot run.
	run, err := r.guardBegin(ctx)
	if err != nil {
		return unavailable("the ref snapshot taken before the command", err)
	}
	guardFinished := false
	defer func() {
		if !guardFinished {
			_, _ = r.guardFinish(context.WithoutCancel(ctx), run, args.Command)
		}
	}()

	const localExecTimeout = 5 * time.Minute
	var advisory execAdvisory
	ran := r.runUnifiedCommand(ctx, args.Command, unifiedExecOpts{
		leasePriority:      "adhoc",
		leaseHolder:        "manvi:exec",
		forgePriority:      forgeOffloadPriorityInteractive,
		forgeSplitPriority: forgeOffloadPriorityBackground,
		localTimeout:       localExecTimeout,
		offloadTimeout:     offloadTimeout,
		artifacts:          artifacts,
		advisory:           &advisory,
	})
	if ran.refused != nil {
		return *ran.refused
	}
	leaseNotes := ran.leaseNotes

	var res tools.Result
	if ran.leaseLossErr != nil {
		leaseNotes = append(leaseNotes, fmt.Sprintf("mac lease lost during execution: %v", ran.leaseLossErr))
		res = leaseLossResult(decision, ran.out, ran.leaseLossErr, ran.placement)
	} else {
		res = r.commandResult(args.Command, decision, ran.out, ran.exitCode, ran.timedOut, ran.runErr, ran.elapsed, ran.timeout, ran.placement)
	}
	// After the command however it ended, including a timeout or a failure.
	guardFinished = true
	violation, between := r.guardFinish(ctx, run, args.Command)
	if violation != nil {
		res = violation.withViolation(res)
	}
	if between != nil {
		switch {
		case violation != nil:
			res = between.withBetweenNotice(res)
		case r.postureIsYolo():
			if r.deps.Gate == nil {
				res = between.withViolation(res)
			} else if hardRules, _, err := flags.EffectiveHardRules(r.deps.Gate.Flags); err != nil || hardRules {
				res = between.withViolation(res)
			} else {
				res = between.withBetweenAdvisory(res)
			}
		default:
			res = between.withViolation(res)
		}
	}
	if len(ran.retrieved) > 0 {
		res.Text = joinOutput(strings.TrimRight(res.Text, "\n"), "Retrieved artifacts: "+strings.Join(ran.retrieved, ", "))
	}
	if len(ran.withheld) > 0 {
		res.Text = joinOutput(strings.TrimRight(res.Text, "\n"), "Artifacts not written to the repository:\n"+strings.Join(ran.withheld, "\n"))
		res.Degraded = append(res.Degraded, fmt.Sprintf("%d artifact(s) were not written to the repository", len(ran.withheld)))
		res.IsError = res.IsError || ran.artifactsFailed
	}
	if banner := advisory.banner(); banner != "" {
		if res.Text == "" {
			res.Text = banner
		} else {
			res.Text = strings.TrimRight(res.Text, "\n") + "\n" + banner
		}
	}
	res.Degraded = append(res.Degraded, advisory.degradedEntries()...)
	res.Degraded = append(res.Degraded, leaseNotes...)
	res.Degraded = append(res.Degraded, run.notes...)
	return res
}

// unifiedExecOpts is how one caller of runUnifiedCommand wants its command run.
type unifiedExecOpts struct {
	leasePriority      string
	leaseHolder        string
	forgePriority      string // forge-route --priority for a whole command
	forgeSplitPriority string // and for the forge phase of a split one
	localTimeout       time.Duration
	offloadTimeout     time.Duration    // 0 keeps the command on this machine
	artifacts          *artifactRequest // nil for none
	advisory           *execAdvisory    // filled in; never nil
}

// unifiedExecResult is what became of the command. The embedded timeout is the
// deadline that applied to the part whose result is reported.
type unifiedExecResult struct {
	phaseOutcome
	elapsed    time.Duration
	placement  *tools.ExecPlacement
	leaseNotes []string
}

// runUnifiedCommand runs command on Forge, as a forge phase and a local one, or
// here under a Mac build lease and containment. devcouncil_exec_command and the
// verification command both run through it. Callers check forgeOffloadTimeout
// themselves, so an invalid deadline fails before any side effect of theirs.
func (r *Registry) runUnifiedCommand(ctx context.Context, command string, opts unifiedExecOpts) unifiedExecResult {
	var res unifiedExecResult
	start := time.Now()
	plan := cmdclassify.Split(command, nil)
	if opts.offloadTimeout > 0 {
		offloadCtx, offloadCancel := context.WithTimeout(ctx, opts.offloadTimeout)
		defer offloadCancel()
		if plan.Route == cmdclassify.RouteSplit {
			res.phaseOutcome = r.execSplitCommand(ctx, offloadCtx, plan.Phases, opts, &res.leaseNotes)
			res.placement = buildSplitExecPlacement(plan.Reason, res.phases)
			res.elapsed = time.Since(start)
			return res
		}
		off := r.tryForgeOffloadDetailed(offloadCtx, command, opts.forgePriority, opts.artifacts)
		if off.offloaded {
			res.phaseOutcome = phaseOutcome{
				out:      off.outText,
				exitCode: off.exitCode,
				timedOut: off.timedOut,
				timeout:  opts.offloadTimeout,
				runErr:   off.runErr,

				artifactOutcome: off.artifactOutcome,
			}
			res.placement = &tools.ExecPlacement{
				Placement:   "forge",
				RouteReason: sanitizeAdvisoryLine(plan.Reason),
				ForgeJobID:  off.jobID,
			}
			res.elapsed = time.Since(start)
			return res
		}
		opts.advisory.addForgeFallback(0, off.fallbackReason)
	}
	start = time.Now()
	res.phaseOutcome = r.execLocalPhase(ctx, command, opts, &res.leaseNotes)
	res.placement = &tools.ExecPlacement{
		Placement:   "mac",
		RouteReason: localExecRouteReason(plan, opts.offloadTimeout, opts.advisory.ForgeFallback),
	}
	res.elapsed = time.Since(start)
	return res
}

func (r *Registry) execLocalPhase(ctx context.Context, command string, opts unifiedExecOpts, leaseNotes *[]string) phaseOutcome {
	// Acquire a PID-bound Mac host build lease outside containedShellArgv
	// (never inside the Seatbelt/bwrap sandbox) using its own capped wait
	// independent of the command execution timeout.
	lease, leaseErr := r.acquireMacLease(ctx, command, opts.leasePriority, opts.leaseHolder)
	if leaseErr != nil {
		refused := tools.Errorf("acquiring Mac build lease: %v", leaseErr)
		return phaseOutcome{refused: &refused}
	}
	if lease.degradedNote != "" {
		*leaseNotes = append(*leaseNotes, lease.degradedNote)
	}
	defer lease.release()

	cmdCtx, cancel := context.WithTimeout(lease.ctx, opts.localTimeout)
	defer cancel()

	// Containment is built after the gate and before anything runs, and an
	// argv that could not be contained is never run uncontained.
	wrapped, err := r.containedShellArgv(cmdCtx, command)
	if err != nil {
		if lossErr := lease.lossErr(); lossErr != nil {
			return phaseOutcome{timeout: opts.localTimeout, leaseLossErr: lossErr}
		}
		refused := tools.Errorf("%v", err)
		return phaseOutcome{refused: &refused}
	}
	defer func() { _ = wrapped.Close() }()

	env, clamp := r.localExecEnvDetailedFor(r.deps.Root, lease.acquired)
	opts.advisory.applyClamp(clamp)

	outText, exitCode, timedOut, runErr := runArgvWithEnv(cmdCtx, r.deps.Root, wrapped.Argv, env, wrapped.ExtraFiles...)
	leaseWarning, leaseLossErr := lease.endedCommand(exitCode, runErr)
	if leaseWarning != "" {
		*leaseNotes = append(*leaseNotes, leaseWarning)
	}
	return phaseOutcome{
		out:          outText,
		exitCode:     exitCode,
		timedOut:     timedOut,
		timeout:      opts.localTimeout,
		runErr:       runErr,
		leaseLossErr: leaseLossErr,
	}
}

// phaseOutcome is the result of one phase, or of a command run as phases: then
// exitCode, timedOut, timeout and runErr are those of the last phase that ran.
// refused is set when the phase could not start, and leaseLossErr when the phase
// was cancelled because its Mac build lease was lost.
type phaseOutcome struct {
	out             string
	exitCode        int
	timedOut        bool
	timeout         time.Duration
	runErr          error
	leaseLossErr    error
	refused         *tools.Result
	phases          []tools.ExecPhasePlacement
	artifactOutcome // from every phase
}

// execSplitCommand runs the forge phase and then the local one, as `&&` or `;`
// between them says. A phase that forge hands back runs locally.
func (r *Registry) execSplitCommand(ctx, offloadCtx context.Context, phases []cmdclassify.Phase, opts unifiedExecOpts, leaseNotes *[]string) phaseOutcome {
	var res phaseOutcome
	appendPhaseOut := func(pp tools.ExecPhasePlacement, s string) {
		if res.out != "" && !strings.HasSuffix(res.out, "\n") {
			res.out += "\n"
		}
		res.out += formatPhaseBoundary(pp)
		if s != "" {
			res.out += "\n" + s
		}
	}
	for i, phase := range phases {
		if i > 0 && phase.Operator == "&&" && res.exitCode != 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			res.runErr = err // cancelled: `;` must not start the next phase
			break
		}
		phaseIdx := i + 1
		pp := tools.ExecPhasePlacement{
			Index:        phaseIdx,
			PlannedRoute: string(phase.Route),
			Operator:     phase.Operator,
			RouteReason:  sanitizeAdvisoryLine(phase.Reason),
		}
		var (
			out       string
			offloaded bool
		)
		if phase.Route == cmdclassify.RouteForge {
			res.timeout = opts.offloadTimeout
			off := r.tryForgeOffloadDetailed(offloadCtx, phase.Command, opts.forgeSplitPriority, opts.artifacts)
			if off.offloaded {
				res.add(off.artifactOutcome)
				offloaded = true
				pp.ActualHost = "forge"
				pp.ForgeJobID = off.jobID
				pp.ExitCode = off.exitCode
				pp.TimedOut = off.timedOut
				if off.runErr != nil {
					pp.Error = sanitizeAdvisoryLine(off.runErr.Error())
				}
				out, res.exitCode, res.timedOut, res.runErr = off.outText, off.exitCode, off.timedOut, off.runErr
			} else if off.fallbackReason != "" {
				fb := sanitizeAdvisoryLine(off.fallbackReason)
				pp.FallbackReason = fb
				opts.advisory.addForgeFallback(phaseIdx, fb)
			}
		}
		if !offloaded {
			local := r.execLocalPhase(ctx, phase.Command, opts, leaseNotes)
			if refused := local.refused; refused != nil {
				if res.out != "" {
					// The earlier phase did run: say so along with the refusal.
					withOutput := tools.Errorf("%s\n\nThis part did not run: %s\nOutput of the part before it:\n%s", refused.Text, phase.Command, res.out)
					refused = &withOutput
				}
				res.refused = refused
				return res
			}
			pp.ActualHost = "mac"
			pp.ExitCode = local.exitCode
			pp.TimedOut = local.timedOut
			if err := cmp.Or(local.leaseLossErr, local.runErr); err != nil {
				pp.Error = sanitizeAdvisoryLine(err.Error())
			}
			out, res.exitCode, res.timedOut, res.timeout, res.runErr, res.leaseLossErr = local.out, local.exitCode, local.timedOut, local.timeout, local.runErr, local.leaseLossErr
		}
		res.phases = append(res.phases, pp)
		appendPhaseOut(pp, out)
		if res.timedOut || res.runErr != nil || res.leaseLossErr != nil {
			break
		}
	}
	return res
}

func localExecRouteReason(plan cmdclassify.Plan, offloadTimeout time.Duration, fallback string) string {
	if fb := sanitizeAdvisoryLine(fallback); fb != "" {
		return fb
	}
	if (plan.Route == cmdclassify.RouteForge || plan.Route == cmdclassify.RouteSplit) && offloadTimeout == 0 {
		if forgeOffloadEnabled() {
			return "forge-route binary unavailable"
		}
		return "forge offload disabled"
	}
	return sanitizeAdvisoryLine(plan.Reason)
}

func buildSplitExecPlacement(planReason string, phases []tools.ExecPhasePlacement) *tools.ExecPlacement {
	var (
		sawForge   bool
		sawMac     bool
		forgeJobID string
	)
	for _, p := range phases {
		switch p.ActualHost {
		case "forge":
			sawForge = true
			if forgeJobID == "" && p.ForgeJobID != "" {
				forgeJobID = p.ForgeJobID
			}
		case "mac":
			sawMac = true
		}
	}
	agg := "mac"
	switch {
	case sawForge && sawMac:
		agg = "split"
	case sawForge:
		agg = "forge"
	}
	return &tools.ExecPlacement{
		Placement:   agg,
		RouteReason: sanitizeAdvisoryLine(planReason),
		ForgeJobID:  sanitizeAdvisoryLine(forgeJobID),
		Phases:      slices.Clone(phases),
	}
}

func formatPhaseBoundary(pp tools.ExecPhasePlacement) string {
	meta := pp.ActualHost
	if pp.ForgeJobID != "" {
		meta += ", job_id=" + pp.ForgeJobID
	}
	if pp.FallbackReason != "" {
		meta += ", fallback from forge"
	}
	return fmt.Sprintf("--- phase %d (%s) ---", pp.Index, meta)
}

func formatExecPlacementHeader(p *tools.ExecPlacement) string {
	if p == nil || p.Placement == "" {
		return ""
	}
	parts := []string{"placement=" + p.Placement}
	if p.ForgeJobID != "" {
		parts = append(parts, "job_id="+p.ForgeJobID)
	}
	if p.RouteReason != "" {
		parts = append(parts, "reason="+p.RouteReason)
	}
	return "[exec-placement: " + strings.Join(parts, " ") + "]"
}

// failingPhase is the phase a failed split command's result is about: the last
// one that ran, since that is whose exit code, timeout and error are reported.
func failingPhase(p *tools.ExecPlacement) (tools.ExecPhasePlacement, bool) {
	if p == nil || len(p.Phases) == 0 {
		return tools.ExecPhasePlacement{}, false
	}
	last := p.Phases[len(p.Phases)-1]
	return last, last.TimedOut || last.Error != "" || last.ExitCode != 0
}

// withPlacementHeader puts the line that says where a command ran above body.
func withPlacementHeader(placement *tools.ExecPlacement, body string) string {
	if header := formatExecPlacementHeader(placement); header != "" {
		return header + "\n" + body
	}
	return body
}

// leaseLossResult is what the model is told about a command that was cancelled
// because its Mac build lease was lost.
func leaseLossResult(decision policy.Decision, outText string, lossErr error, placement *tools.ExecPlacement) tools.Result {
	where := ""
	if ph, ok := failingPhase(placement); ok {
		where = fmt.Sprintf(" (phase %d on %s)", ph.Index, ph.ActualHost)
	}
	msg := fmt.Sprintf("command cancelled%s due to Mac build lease loss (%v)", where, lossErr)
	if trimmed := strings.TrimRight(outText, "\n"); trimmed != "" {
		msg += ":\n" + trimmed
	}
	return annotate(tools.Result{
		Text:          withPlacementHeader(placement, msg),
		IsError:       true,
		ExecPlacement: placement,
	}, decision)
}

func formatExecTimeout(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

// demoteYoloUnreadableCommand demotes hard unreadable-command blocks
// (command.directory_change, command.heredoc, command.substitution,
// command.reparse, command.operand.unverifiable) when the session is in yolo
// posture with policy.hard_rules effectively disabled. DevCouncil's CommandGate
// skips git/secret/harness checks when !HardRules, but its syntax-opacity
// checks (cd, heredocs, command substitution) still return hard denials even
// under --yolo. When an operator explicitly pins policy.hard_rules=true, or in
// strict/dev postures, the hard block stands unchanged.
func (r *Registry) demoteYoloUnreadableCommand(d policy.Decision) policy.Decision {
	if !d.Blocked() || !policy.IsUnreadableRule(d.Rule) || !r.postureIsYolo() {
		return d
	}
	hardRules, _, err := flags.EffectiveHardRules(r.deps.Gate.Flags)
	if err != nil || hardRules {
		return d
	}
	d.Action = policy.Allow
	d.Demoted = mergeQualificationField(d.Demoted, "policy.hard_rules=false (harness.posture="+flags.PostureYolo+")")
	if !slices.Contains(d.Degraded, "policy.hard_rules.disabled") {
		d.Degraded = append(d.Degraded, "policy.hard_rules.disabled")
	}
	return d
}

// commandResult is what the model is told about a command that ran.
func (r *Registry) commandResult(command string, decision policy.Decision, outText string, exitCode int, timedOut bool, runErr error, elapsed, timeout time.Duration, placement *tools.ExecPlacement) tools.Result {
	if timedOut {
		var body string
		if ph, ok := failingPhase(placement); ok {
			body = fmt.Sprintf("command timed out after %s (phase %d on %s):\n%s", formatExecTimeout(timeout), ph.Index, ph.ActualHost, outText)
		} else {
			body = fmt.Sprintf("command timed out after %s:\n%s", formatExecTimeout(timeout), outText)
		}
		return annotate(tools.Result{
			Text:          withPlacementHeader(placement, body),
			IsError:       true,
			ExecPlacement: placement,
		}, decision)
	}
	if runErr != nil {
		var body string
		if ph, ok := failingPhase(placement); ok && ph.Error != "" {
			body = fmt.Sprintf("failed to execute command %q (phase %d on %s): %v", command, ph.Index, ph.ActualHost, runErr)
		} else {
			body = fmt.Sprintf("failed to execute command %q: %v", command, runErr)
		}
		if outText != "" {
			body += "\n" + outText
		}
		return annotate(tools.Result{
			Text:          strings.TrimRight(withPlacementHeader(placement, body), "\n"),
			IsError:       true,
			ExecPlacement: placement,
		}, decision)
	}

	var resultText string
	if exitCode != 0 {
		if ph, ok := failingPhase(placement); ok {
			resultText = fmt.Sprintf("exit code %d (phase %d on %s, took %s)\n%s", exitCode, ph.Index, ph.ActualHost, elapsed.Round(time.Millisecond), outText)
		} else {
			resultText = fmt.Sprintf("exit code %d (took %s)\n%s", exitCode, elapsed.Round(time.Millisecond), outText)
		}
	} else {
		resultText = fmt.Sprintf("exit code %d (took %s)\n%s", exitCode, elapsed.Round(time.Millisecond), outText)
	}
	return annotate(tools.Result{
		Text:          strings.TrimRight(withPlacementHeader(placement, resultText), "\n"),
		IsError:       exitCode != 0,
		ExecPlacement: placement,
	}, decision)
}

// runShell executes command under `sh -c` in dir, bounded by the deadline on
// ctx, and returns the captured output, the exit code, and whether the
// deadline fired.
//
// The process group, the group reap on every exit path, the output cap and
// the wait delay are runProc's, shared with every other child this package
// starts. What is particular to an agent-authored command is two things.
//
// The child gets a built environment rather than the operator's. It used to
// inherit everything, so an agent-authored command could print the operator's
// API keys straight back into the transcript, and an interpreter preload
// variable in the operator's shell would apply to whatever the agent chose to
// run. See sanitizedEnv.
//
// And stdout and stderr share one capture, in the order the command wrote
// them, because the model reads them as one transcript. A command whose
// foreground work completed reports success even when leftover descendants
// were cut off holding the pipes.
func runShell(ctx context.Context, dir, command string) (string, int, bool, error) {
	return runArgv(ctx, dir, []string{"sh", "-c", command})
}

// runArgv is runShell for an argv the caller has already built, which is how a
// contained command reaches the one child-process owner.
func runArgv(ctx context.Context, dir string, argv []string, extraFiles ...*os.File) (string, int, bool, error) {
	return runArgvWithEnv(ctx, dir, argv, sanitizedEnv(dir), extraFiles...)
}

func runArgvWithEnv(ctx context.Context, dir string, argv, env []string, extraFiles ...*os.File) (string, int, bool, error) {
	res := runProc(ctx, procSpec{
		argv: argv, dir: dir, env: env,
		extraFiles:  extraFiles,
		stdoutLimit: 1024 * 1024, combined: true,
	})
	output := string(res.stdout)
	if res.stdoutNote != "" {
		output = strings.TrimRight(output, "\n") + "\n" + res.stdoutNote + "\n"
	}
	if res.timedOut {
		return output, 0, true, nil
	}
	if res.failedToRun() {
		return output, 0, false, res.err
	}
	return output, res.exitCode, false, nil
}

// clampAdvisory records build-parallelism clamping applied to a local command.
type clampAdvisory struct {
	Tier          string
	PressureLevel int
	MaxParallel   int
	ModifiedVars  []string
	Note          string
}

type forgeFallbackEntry struct {
	Phase  int // 0 for whole-command, 1-based for split phases
	Reason string
}

// execAdvisory captures structured slowdown diagnostics for one
// devcouncil_exec_command invocation: local parallelism clamping and any
// Forge offload fallback reasons.
type execAdvisory struct {
	Tier               string
	PressureLevel      int
	ClampedMaxParallel int
	ModifiedVars       []string
	ClampNote          string
	ForgeFallback      string
	ForgeFallbacks     []forgeFallbackEntry
}

func (a *execAdvisory) addForgeFallback(phase int, reason string) {
	fb := sanitizeAdvisoryLine(reason)
	if fb == "" {
		return
	}
	if a.ForgeFallback == "" {
		a.ForgeFallback = fb
	}
	a.ForgeFallbacks = append(a.ForgeFallbacks, forgeFallbackEntry{
		Phase:  phase,
		Reason: fb,
	})
}

func (a *execAdvisory) applyClamp(c clampAdvisory) {
	if c.Note == "" && len(c.ModifiedVars) == 0 {
		return
	}
	a.Tier = c.Tier
	a.PressureLevel = c.PressureLevel
	a.ClampedMaxParallel = c.MaxParallel
	a.ModifiedVars = slices.Clone(c.ModifiedVars)
	a.ClampNote = c.Note
}

func (a execAdvisory) empty() bool {
	return a.ClampNote == "" && a.ForgeFallback == "" && len(a.ForgeFallbacks) == 0 && len(a.ModifiedVars) == 0
}

func (a execAdvisory) degradedEntries() []string {
	var out []string
	if len(a.ForgeFallbacks) > 0 {
		for _, entry := range a.ForgeFallbacks {
			if fb := sanitizeAdvisoryLine(entry.Reason); fb != "" {
				if entry.Phase > 0 {
					out = append(out, fmt.Sprintf("forge_offload_fallback (phase %d): %s", entry.Phase, fb))
				} else {
					out = append(out, "forge_offload_fallback: "+fb)
				}
			}
		}
	} else if fb := sanitizeAdvisoryLine(a.ForgeFallback); fb != "" {
		out = append(out, "forge_offload_fallback: "+fb)
	}
	if note := sanitizeAdvisoryLine(a.ClampNote); note != "" {
		out = append(out, note)
	}
	return out
}

func (a execAdvisory) banner() string {
	if a.empty() {
		return ""
	}
	var parts []string
	if len(a.ForgeFallbacks) > 0 {
		for _, entry := range a.ForgeFallbacks {
			if fb := sanitizeAdvisoryLine(entry.Reason); fb != "" {
				if entry.Phase > 0 {
					parts = append(parts, fmt.Sprintf("forge_fallback_phase_%d=%s", entry.Phase, fb))
				} else {
					parts = append(parts, "forge_fallback="+fb)
				}
			}
		}
	} else if fb := sanitizeAdvisoryLine(a.ForgeFallback); fb != "" {
		parts = append(parts, "forge_fallback="+fb)
	}
	if a.ClampedMaxParallel > 0 {
		parts = append(parts, fmt.Sprintf("clamp_max_parallel=%d", a.ClampedMaxParallel))
	}
	if a.Tier != "" {
		parts = append(parts, "pressure_tier="+sanitizeAdvisoryLine(a.Tier))
	}
	if len(a.ModifiedVars) > 0 {
		parts = append(parts, "clamp_vars="+strings.Join(a.ModifiedVars, ","))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[exec-advisory: " + strings.Join(parts, " ") + "]"
}

const maxAdvisoryLineLen = 160

// sanitizeAdvisoryLine reduces raw subprocess or error text to a single
// control-free, bounded line with obvious secret values redacted so structured
// advisories never embed multiline logs or credentials.
func sanitizeAdvisoryLine(raw string) string {
	var line string
	for _, candidate := range strings.Split(strings.ReplaceAll(raw, "\r", "\n"), "\n") {
		trimmed := strings.TrimSpace(candidate)
		if trimmed != "" {
			line = trimmed
			break
		}
	}
	if line == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(line), maxAdvisoryLineLen))
	prevSpace := false
	for _, r := range line {
		if unicode.IsControl(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	cleaned := redactAdvisorySecrets(strings.TrimSpace(b.String()))
	if len(cleaned) > maxAdvisoryLineLen {
		cleaned = strings.TrimSpace(cleaned[:maxAdvisoryLineLen-3]) + "..."
	}
	return cleaned
}

func redactAdvisorySecrets(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		lower := strings.ToLower(f)
		if k, v, ok := strings.Cut(f, "="); ok && v != "" {
			kl := strings.ToLower(k)
			if strings.Contains(kl, "token") || strings.Contains(kl, "secret") || strings.Contains(kl, "password") || strings.Contains(kl, "api_key") || strings.Contains(kl, "apikey") || strings.Contains(kl, "credential") {
				fields[i] = k + "=[redacted]"
				continue
			}
		}
		if strings.HasPrefix(lower, "sk-") || strings.HasPrefix(lower, "ghp_") || strings.HasPrefix(lower, "gho_") || strings.HasPrefix(lower, "github_pat_") || strings.HasPrefix(lower, "akia") {
			fields[i] = "[redacted]"
			continue
		}
		if lower == "bearer" && i+1 < len(fields) {
			fields[i+1] = "[redacted]"
		}
	}
	return strings.Join(fields, " ")
}

// localExecEnv is the environment a local agent command or verification
// command runs under: sanitizedEnv, with build parallelism capped while the
// host pressure snapshot says the host is elevated or severe (or memguard
// reports warning pressure or hot swap). note says what was capped, and is ""
// when nothing was. GOMAXPROCS is never set: it would change the runtime of the
// very tests being run.
func (r *Registry) localExecEnv(dir string) (env []string, note string) {
	return r.localExecEnvFor(dir, macLeaseBrokerEnvActive())
}

func (r *Registry) localExecEnvFor(dir string, hostBrokerActive bool) (env []string, note string) {
	env, clamp := r.localExecEnvDetailedFor(dir, hostBrokerActive)
	return env, clamp.Note
}

func (r *Registry) localExecEnvDetailedFor(dir string, hostBrokerActive bool) (env []string, clamp clampAdvisory) {
	env = sanitizedEnvFor(dir, hostBrokerActive)
	if r == nil || r.deps.PressureSnapshot == nil {
		return env, clampAdvisory{}
	}
	snap, ok := r.deps.PressureSnapshot()
	if !ok {
		return env, clampAdvisory{}
	}
	tier := strings.ToLower(strings.TrimSpace(snap.Tier))
	if tier != "elevated" && tier != "severe" && snap.PressureLevel < 2 && !snap.SwapHot {
		return env, clampAdvisory{}
	}
	limit := snap.RecommendedMaxParallel
	if limit <= 0 {
		limit = 1
	}
	env, changed := clampBuildParallelism(env, limit)
	if len(changed) == 0 {
		return env, clampAdvisory{}
	}
	tierLabel := cmpOr(tier, "unknown")
	note := fmt.Sprintf("host pressure (tier %s, memory pressure level %d) capped build parallelism at %d: %s",
		tierLabel, snap.PressureLevel, limit, strings.Join(changed, ", "))
	return env, clampAdvisory{
		Tier:          tierLabel,
		PressureLevel: snap.PressureLevel,
		MaxParallel:   limit,
		ModifiedVars:  changed,
		Note:          note,
	}
}

func cmpOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// clampBuildParallelism caps cargo, go and make parallelism in env at limit
// and returns what it changed. It only ever lowers: CARGO_BUILD_JOBS and a -p
// in GOFLAGS that are already at or below limit are kept, a higher (or
// unparseable) value is replaced, and MAKEFLAGS is set only when env has none,
// since its syntax is make's own and a value an operator chose is not
// rewritten.
func clampBuildParallelism(env []string, limit int) ([]string, []string) {
	n := strconv.Itoa(limit)
	var changed []string
	lookup := func(name string) (int, string, bool) {
		for i := len(env) - 1; i >= 0; i-- {
			if k, v, ok := strings.Cut(env[i], "="); ok && k == name {
				return i, v, true
			}
		}
		return -1, "", false
	}
	set := func(idx int, name, value string) {
		if idx >= 0 {
			env[idx] = name + "=" + value
		} else {
			env = append(env, name+"="+value)
		}
		changed = append(changed, name+"="+value)
	}

	if idx, v, ok := lookup("CARGO_BUILD_JOBS"); !ok {
		set(-1, "CARGO_BUILD_JOBS", n)
	} else if cur, err := strconv.Atoi(strings.TrimSpace(v)); err != nil || cur <= 0 || cur > limit {
		set(idx, "CARGO_BUILD_JOBS", n)
	}

	idx, goflags, _ := lookup("GOFLAGS")
	fields := strings.Fields(goflags)
	pAt := -1
	for i, f := range fields {
		if strings.HasPrefix(f, "-p=") || strings.HasPrefix(f, "--p=") {
			pAt = i
		}
	}
	switch {
	case pAt < 0:
		fields = append(fields, "-p="+n)
		set(idx, "GOFLAGS", strings.Join(fields, " "))
	default:
		_, v, _ := strings.Cut(fields[pAt], "=")
		if cur, err := strconv.Atoi(v); err != nil || cur <= 0 || cur > limit {
			fields[pAt] = "-p=" + n
			set(idx, "GOFLAGS", strings.Join(fields, " "))
		}
	}

	if _, _, ok := lookup("MAKEFLAGS"); !ok {
		set(-1, "MAKEFLAGS", "-j"+n)
	}
	return env, changed
}

// sanitizedEnv builds the environment an agent-authored command runs under.
//
// An allowlist, never a denylist: the operator's environment is not an
// enumerable set, and every new secret exported into a shell would otherwise
// arrive here as a default-allow. The child used to inherit all of it, so
// `env` printed the operator's provider keys straight back into the model's
// transcript, and an interpreter preload variable — LD_PRELOAD on Linux,
// DYLD_INSERT_LIBRARIES where the platform does not strip it — applied to
// whatever the agent chose to run.
//
// What survives is what a build or a test genuinely needs: the interpreter
// search path, a home to find tool config under, locale, a temp directory, and
// the toolchain caches whose absence turns every command into a cold rebuild.
// Nothing matching a credential shape or unsafe GIT_* variable is on the list,
// and a name not on the list does not reach the child at all.
//
// For any git process spawned inside the shell, GIT_CONFIG_COUNT/KEY/VALUE
// enforce core.hooksPath=<null device> and core.fsmonitor=false, matching
// gitSpec in verify.go. That provides a runtime backstop so repository-writable
// hook directories (.git/hooks, .husky, .githooks) and fsmonitor programs
// cannot execute code outside the command gate.
func sanitizedEnv(dir string) []string {
	return sanitizedEnvFor(dir, macLeaseBrokerEnvActive())
}

func sanitizedEnvFor(dir string, hostBrokerActive bool) []string {
	env := make([]string, 0, len(childEnvAllowlist)+6)
	pathIdx := -1
	for _, name := range childEnvAllowlist {
		if hostBrokerActive && (name == "WAYLODE_LEASE_BIN" || name == "GITPULSE_LEASE_BIN") {
			continue
		}
		if value, ok := os.LookupEnv(name); ok {
			if name == "PATH" {
				if hostBrokerActive {
					value = stripLeaseShimDirsFromPATH(value, os.Getenv("WAYLODE_LEASE_BIN"), os.Getenv("GITPULSE_LEASE_BIN"))
				}
				pathIdx = len(env)
			}
			env = append(env, name+"="+value)
		}
	}
	// Preserve Waylode's lease-shim directory ahead of raw toolchain binaries on
	// PATH only when the Mac host lease broker is NOT active (legacy fallback).
	// When the host broker is active, leases are coordinated on the host outside
	// containment, so child PATH never carries WAYLODE_LEASE_BIN.
	if !hostBrokerActive {
		if leaseBin := leaseShimDir(dir); leaseBin != "" {
			if pathIdx >= 0 {
				curPath := strings.TrimPrefix(env[pathIdx], "PATH=")
				found := false
				for _, p := range filepath.SplitList(curPath) {
					if p == leaseBin {
						found = true
						break
					}
				}
				if !found {
					if curPath == "" {
						env[pathIdx] = "PATH=" + leaseBin
					} else {
						env[pathIdx] = "PATH=" + leaseBin + string(os.PathListSeparator) + curPath
					}
				}
			} else {
				env = append(env, "PATH="+leaseBin)
			}
		}
	}
	// PWD is the shell's own idea of where it is; leaving the operator's would
	// contradict cmd.Dir.
	// GIT_CONFIG_* override repository config for every git subprocess spawned
	// under devcouncil_exec_command, disabling writable hooks and fsmonitor.
	env = append(env,
		"PWD="+dir,
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.hooksPath",
		"GIT_CONFIG_VALUE_0="+os.DevNull,
		"GIT_CONFIG_KEY_1=core.fsmonitor",
		"GIT_CONFIG_VALUE_1=false",
	)
	return env
}

// leaseShimDir is the Waylode lease-shim directory sanitizedEnv may put first
// on a child's PATH, or "" when there is none it should.
//
// The directory comes from WAYLODE_LEASE_BIN (GITPULSE_LEASE_BIN during the
// rename) in this process's environment, which the operator set; a child
// cannot change it. It is still checked, because putting a directory first on
// PATH decides which program every bare command name runs:
//
//   - It must be absolute. A relative entry resolves against the child's
//     working directory, which is the agent-writable repository, so "bin"
//     would let a file the agent wrote shadow git or go.
//   - It must be a single entry. A value holding the list separator would add
//     several directories under one variable's name.
//   - It must be an existing directory.
//   - It must not be inside dir, the repository the command runs in, for the
//     same reason a relative entry is refused.
//
// A value failing any check is not added; the child's PATH is then exactly the
// allowlisted PATH it had before.
func leaseShimDir(dir string) string {
	leaseBin := os.Getenv("WAYLODE_LEASE_BIN")
	if leaseBin == "" {
		leaseBin = os.Getenv("GITPULSE_LEASE_BIN")
	}
	if leaseBin == "" || !filepath.IsAbs(leaseBin) || strings.ContainsRune(leaseBin, os.PathListSeparator) {
		return ""
	}
	info, err := os.Stat(leaseBin)
	if err != nil || !info.IsDir() {
		return ""
	}
	if dir != "" && pathWithin(dir, leaseBin) {
		return ""
	}
	return leaseBin
}

// resolvePathFunc resolves symlinks and Windows NTFS junctions for pathWithin.
// It is a package variable so unit tests can exercise junction resolution and
// fail-closed ModeIrregular handling deterministically on every OS.
var resolvePathFunc = winpath.ResolvePath

// pathWithin reports whether target is root or below it, comparing both the
// paths as given and, where they resolve, their symlink- and junction-free
// forms, so a link or NTFS junction cannot carry a directory inside root past
// the check. An unresolvable reparse point fails closed (returns true).
func pathWithin(root, target string) bool {
	within := func(root, target string) bool {
		rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(target))
		if err != nil {
			return false
		}
		return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
	}
	if within(root, target) {
		return true
	}
	realRoot, rootErr := resolvePathFunc(root)
	realTarget, targetErr := resolvePathFunc(target)
	if errors.Is(rootErr, winpath.ErrUnresolvableReparsePoint) || errors.Is(targetErr, winpath.ErrUnresolvableReparsePoint) {
		return true
	}
	if rootErr != nil || targetErr != nil {
		return false
	}
	return within(realRoot, realTarget)
}

// childEnvAllowlist is the complete set of variable names passed through to a
// child process. Adding one is a deliberate decision about what an agent may
// read; nothing is matched by prefix or pattern, because a pattern is how
// ANTHROPIC_API_KEY ends up covered by a rule written for ANTHROPIC_BASE_URL.
var childEnvAllowlist = []string{
	// Where to find programs, and who is running them.
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM",
	// Scratch space.
	"TMPDIR", "TMP", "TEMP",
	// Text handling and clock, so output is not silently mangled or misdated.
	"LANG", "LC_ALL", "LC_CTYPE", "TZ",
	// Waylode build-lease shim routing (PATH directory and nested-lease markers).
	"WAYLODE_LEASE_BIN", "GITPULSE_LEASE_BIN",
	"WAYLODE_LEASE_HELD", "GITPULSE_LEASE_HELD", "CARGO_SLOT_HELD",
	// Toolchain caches and roots. Dropping these does not fail closed, it
	// fails slow: every command becomes a cold rebuild.
	"GOROOT", "GOPATH", "GOCACHE", "GOMODCACHE", "GOFLAGS", "GOTMPDIR",
	"CARGO_HOME", "RUSTUP_HOME", "CARGO_TARGET_DIR",
	"npm_config_cache", "NODE_PATH",
	"PYTHONHASHSEED", "VIRTUAL_ENV",
}
