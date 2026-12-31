package devcouncil

import (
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
		Command string `json:"command"`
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
	execRes := r.runUnifiedCommand(ctx, args.Command, unifiedExecOpts{
		leasePriority:  "adhoc",
		leaseHolder:    "manvi:exec",
		localTimeout:   localExecTimeout,
		offloadTimeout: offloadTimeout,
		advisory:       &advisory,
	})
	if execRes.refused != nil {
		return *execRes.refused
	}

	res := r.commandResult(args.Command, decision, execRes.out, execRes.exitCode, execRes.timedOut, execRes.runErr, execRes.elapsed, execRes.timeout)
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
			res = between.withBetweenAdvisory(res)
		default:
			res = between.withViolation(res)
		}
	}
	if banner := advisory.banner(); banner != "" {
		if res.Text == "" {
			res.Text = banner
		} else {
			res.Text = strings.TrimRight(res.Text, "\n") + "\n" + banner
		}
	}
	res.Degraded = append(res.Degraded, advisory.degradedEntries()...)
	res.Degraded = append(res.Degraded, execRes.leaseNotes...)
	res.Degraded = append(res.Degraded, run.notes...)
	return res
}

// unifiedExecOpts parameterizes the shared offload-then-local command runner
// used by both execCommand and runVerifyCommand.
type unifiedExecOpts struct {
	leasePriority  string
	leaseHolder    string
	localTimeout   time.Duration
	offloadTimeout time.Duration
	advisory       *execAdvisory
}

// unifiedExecResult is the outcome of runUnifiedCommand.
type unifiedExecResult struct {
	out        string
	exitCode   int
	timedOut   bool
	timeout    time.Duration
	runErr     error
	elapsed    time.Duration
	refused    *tools.Result
	leaseNotes []string
	clampNote  string
}

// runUnifiedCommand runs command through the shared offload, RouteSplit, and
// local MacBroker-leased containment pipeline. Callers validate
// forgeOffloadTimeout beforehand when they need to fail before side effects
// (such as execCommand's guardBegin).
func (r *Registry) runUnifiedCommand(ctx context.Context, command string, opts unifiedExecOpts) unifiedExecResult {
	activeTimeout := opts.localTimeout
	start := time.Now()
	var (
		outText    string
		exitCode   int
		timedOut   bool
		runErr     error
		offloaded  bool
		refused    *tools.Result
		leaseNotes []string
		clampNote  string
	)
	if opts.offloadTimeout > 0 {
		offloadCtx, offloadCancel := context.WithTimeout(ctx, opts.offloadTimeout)
		defer offloadCancel()
		activeTimeout = opts.offloadTimeout
		if plan := cmdclassify.Split(command, nil); plan.Route == cmdclassify.RouteSplit {
			split := r.execSplitCommandWithOpts(ctx, offloadCtx, plan.Phases, opts, &leaseNotes, &clampNote)
			if split.refused != nil {
				return unifiedExecResult{
					refused:    split.refused,
					leaseNotes: leaseNotes,
					clampNote:  clampNote,
				}
			}
			outText, exitCode, timedOut, runErr = split.out, split.exitCode, split.timedOut, split.runErr
			activeTimeout = split.timeout
			offloaded = true
		} else {
			var fallback string
			outText, exitCode, timedOut, runErr, offloaded, fallback = r.tryForgeOffloadDetailed(offloadCtx, command)
			if opts.advisory != nil && fallback != "" {
				opts.advisory.ForgeFallback = fallback
			}
		}
	}
	if !offloaded {
		activeTimeout = opts.localTimeout
		start = time.Now()
		local := r.execLocalPhaseWithOpts(ctx, command, opts, &leaseNotes, &clampNote)
		if local.refused != nil {
			refused = local.refused
		} else {
			outText, exitCode, timedOut, runErr = local.out, local.exitCode, local.timedOut, local.runErr
		}
	}
	return unifiedExecResult{
		out:        outText,
		exitCode:   exitCode,
		timedOut:   timedOut,
		timeout:    activeTimeout,
		runErr:     runErr,
		elapsed:    time.Since(start),
		refused:    refused,
		leaseNotes: leaseNotes,
		clampNote:  clampNote,
	}
}

func (r *Registry) execLocalPhaseWithOpts(ctx context.Context, command string, opts unifiedExecOpts, leaseNotes *[]string, clampNote *string) phaseOutcome {
	// Acquire a PID-bound Mac host build lease outside containedShellArgv
	// (never inside the Seatbelt/bwrap sandbox) using its own capped wait
	// independent of the command execution timeout.
	releaseLease, leaseAcquired, leaseNote, leaseErr := r.acquireMacLease(ctx, command, opts.leasePriority, opts.leaseHolder)
	if leaseErr != nil {
		refused := tools.Errorf("acquiring Mac build lease: %v", leaseErr)
		return phaseOutcome{refused: &refused}
	}
	if leaseNote != "" && leaseNotes != nil {
		*leaseNotes = append(*leaseNotes, leaseNote)
	}
	defer releaseLease()

	cmdCtx, cancel := context.WithTimeout(ctx, opts.localTimeout)
	defer cancel()

	// Containment is built after the gate and before anything runs, and an
	// argv that could not be contained is never run uncontained.
	wrapped, err := r.containedShellArgv(cmdCtx, command)
	if err != nil {
		refused := tools.Errorf("%v", err)
		return phaseOutcome{refused: &refused}
	}
	defer func() { _ = wrapped.Close() }()

	env, clamp := r.localExecEnvDetailedFor(r.deps.Root, leaseAcquired)
	if opts.advisory != nil {
		opts.advisory.applyClamp(clamp)
	}
	if clamp.Note != "" && clampNote != nil {
		*clampNote = clamp.Note
	}

	outText, exitCode, timedOut, runErr := runArgvWithEnv(cmdCtx, r.deps.Root, wrapped.Argv, env, wrapped.ExtraFiles...)
	return phaseOutcome{out: outText, exitCode: exitCode, timedOut: timedOut, timeout: opts.localTimeout, runErr: runErr}
}

// phaseOutcome is the result of one phase, or of a command run as phases: then
// exitCode, timedOut, timeout and runErr are those of the last phase that ran.
// refused is set when the phase could not start.
type phaseOutcome struct {
	out      string
	exitCode int
	timedOut bool
	timeout  time.Duration
	runErr   error
	refused  *tools.Result
}

// execSplitCommand runs the forge phase and then the local one, as `&&` or `;`
// between them says. A phase that forge hands back runs locally.
func (r *Registry) execSplitCommand(ctx, offloadCtx context.Context, offloadTimeout, localTimeout time.Duration, phases []cmdclassify.Phase, advisory *execAdvisory, leaseNotes *[]string) phaseOutcome {
	return r.execSplitCommandWithOpts(ctx, offloadCtx, phases, unifiedExecOpts{
		leasePriority:  "adhoc",
		leaseHolder:    "manvi:exec",
		localTimeout:   localTimeout,
		offloadTimeout: offloadTimeout,
		advisory:       advisory,
	}, leaseNotes, nil)
}

func (r *Registry) execSplitCommandWithOpts(ctx, offloadCtx context.Context, phases []cmdclassify.Phase, opts unifiedExecOpts, leaseNotes *[]string, clampNote *string) phaseOutcome {
	var res phaseOutcome
	appendOut := func(s string) {
		if res.out != "" && s != "" && !strings.HasSuffix(res.out, "\n") {
			res.out += "\n"
		}
		res.out += s
	}
	for i, phase := range phases {
		if i > 0 && phase.Operator == "&&" && res.exitCode != 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			res.runErr = err // cancelled: `;` must not start the next phase
			break
		}
		var (
			out       string
			offloaded bool
			fallback  string
		)
		if phase.Route == cmdclassify.RouteForge {
			res.timeout = opts.offloadTimeout
			out, res.exitCode, res.timedOut, res.runErr, offloaded, fallback = r.tryForgeOffloadDetailed(offloadCtx, phase.Command)
			if opts.advisory != nil && opts.advisory.ForgeFallback == "" {
				opts.advisory.ForgeFallback = fallback
			}
		}
		if !offloaded {
			local := r.execLocalPhaseWithOpts(ctx, phase.Command, opts, leaseNotes, clampNote)
			if refused := local.refused; refused != nil {
				if res.out != "" {
					// The earlier phase did run: say so along with the refusal.
					withOutput := tools.Errorf("%s\n\nThis part did not run: %s\nOutput of the part before it:\n%s", refused.Text, phase.Command, res.out)
					refused = &withOutput
				}
				res.refused = refused
				return res
			}
			out, res.exitCode, res.timedOut, res.timeout, res.runErr = local.out, local.exitCode, local.timedOut, local.timeout, local.runErr
		}
		appendOut(out)
		if res.timedOut || res.runErr != nil {
			break
		}
	}
	return res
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
func (r *Registry) commandResult(command string, decision policy.Decision, outText string, exitCode int, timedOut bool, runErr error, elapsed, timeout time.Duration) tools.Result {
	if timedOut {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("command timed out after %s:\n%s", formatExecTimeout(timeout), outText),
			IsError: true,
		}, decision)
	}
	if runErr != nil {
		return annotate(tools.Result{
			Text:    fmt.Sprintf("failed to execute command %q: %v", command, runErr),
			IsError: true,
		}, decision)
	}

	resultText := fmt.Sprintf("exit code %d (took %s)\n%s", exitCode, elapsed.Round(time.Millisecond), outText)
	return annotate(tools.Result{
		Text:    strings.TrimRight(resultText, "\n"),
		IsError: exitCode != 0,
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

// execAdvisory captures structured slowdown diagnostics for one
// devcouncil_exec_command invocation: local parallelism clamping and any
// Forge offload fallback reason.
type execAdvisory struct {
	Tier               string
	PressureLevel      int
	ClampedMaxParallel int
	ModifiedVars       []string
	ClampNote          string
	ForgeFallback      string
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
	return a.ClampNote == "" && a.ForgeFallback == "" && len(a.ModifiedVars) == 0
}

func (a execAdvisory) degradedEntries() []string {
	var out []string
	if fb := sanitizeAdvisoryLine(a.ForgeFallback); fb != "" {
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
	if fb := sanitizeAdvisoryLine(a.ForgeFallback); fb != "" {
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
