package computer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/secretredact"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	defaultMaxScriptOutputBytes = 64 << 10 // 64 KiB
	maxAllowedScriptOutputBytes = 1 << 20  // 1 MiB
	defaultScriptTimeoutSeconds = 15
)

// ScriptPolicyConfig carries the effective (possibly tenant-narrowed) script
// policy rules into the host-plane runner.
type ScriptPolicyConfig struct {
	AllowedBinaries       []string
	AllowedArgvPatterns   []string
	AllowedRoots          []string
	AllowedEnvKeys        []string
	AllowedBrowserOrigins []string
	AlwaysConfirmBinaries []string
	// ReadOnlyCommands are the command lines, written as AllowedArgvPatterns are,
	// that the host vouches only read. A run_command with a read effect runs
	// unasked if it matches one or is a program that cannot write; every other one
	// waits for a person, because the effect is the artifact's own claim.
	ReadOnlyCommands []string
	// UnattendedChange stops the safety gate from asking for a change only
	// because it is one. The run still does: workflow.Reduce sends every change
	// effect to a person.
	UnattendedChange bool
	MaxOutputBytes   int
	TimeoutSeconds   int
}

// CommandPolicyRequest mirrors serve.CommandCheckParams so manvi/computer can
// evaluate commands through policy.check.command without importing manvi/serve.
type CommandPolicyRequest struct {
	Command string
	// HostArgv is for a host that asks the gate about a command it built itself.
	// ScriptRunner never sets it: a step comes from an artifact, which cannot
	// speak for the host.
	HostArgv         []string
	AllowedCommands  []string
	EnforceAllowlist bool
	Root             string
	SecretGateStatus string
	SecretGateReason string
	SecretGateHits   int
}

// CommandPolicyDecision mirrors policy.Decision from policy.check.command.
type CommandPolicyDecision struct {
	Action   string
	Rule     string
	Severity string
	Reason   string
	Demoted  string
}

// Blocked reports whether the policy decision denies execution.
func (d CommandPolicyDecision) Blocked() bool {
	return strings.EqualFold(d.Action, "deny")
}

// CommandPolicyGate evaluates a command through Manvi's policy.check.command.
type CommandPolicyGate interface {
	CheckCommand(ctx context.Context, req CommandPolicyRequest) (CommandPolicyDecision, error)
}

// ScriptRecord is the structured audit and evidence payload emitted on
// computer.Record for script policy decisions and executions. Every field is
// exported and holds only value types or slices of value types so ownedCopy
// can deep-copy it with no hidden references.
type ScriptRecord struct {
	DecisionID      string   `json:"decision_id,omitempty"`
	Kind            string   `json:"kind,omitempty"`
	Effect          string   `json:"effect,omitempty"`
	Root            string   `json:"root,omitempty"`
	Origin          string   `json:"origin,omitempty"`
	Language        string   `json:"language,omitempty"`
	Binary          string   `json:"binary,omitempty"`
	ArgvSHA256      string   `json:"argv_sha256,omitempty"`
	ScriptSHA256    string   `json:"script_sha256,omitempty"`
	EnvKeys         []string `json:"env_keys,omitempty"`
	Decision        string   `json:"decision,omitempty"`
	PolicyRule      string   `json:"policy_rule,omitempty"`
	PolicySeverity  string   `json:"policy_severity,omitempty"`
	SafetyStage     string   `json:"safety_stage,omitempty"`
	SafetyRule      string   `json:"safety_rule,omitempty"`
	RiskScore       int      `json:"risk_score,omitempty"`
	RiskFactors     []string `json:"risk_factors,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	ExitCode        int      `json:"exit_code,omitempty"`
	Executed        bool     `json:"executed,omitempty"`
	Stdout          string   `json:"stdout,omitempty"`
	Stderr          string   `json:"stderr,omitempty"`
	StdoutSHA256    string   `json:"stdout_sha256,omitempty"`
	StderrSHA256    string   `json:"stderr_sha256,omitempty"`
	StdoutTruncated bool     `json:"stdout_truncated,omitempty"`
	StderrTruncated bool     `json:"stderr_truncated,omitempty"`
	DurationMillis  int64    `json:"duration_millis,omitempty"`
}

// AppleScriptExecutor runs an approved AppleScript or JXA payload on the host.
type AppleScriptExecutor func(ctx context.Context, language, script, root string, env []string, maxBytes int) (stdout, stderr []byte, exitCode int, err error)

// BrowserScriptExecutor runs an approved browser script against an allowed origin.
type BrowserScriptExecutor func(ctx context.Context, origin, script, root string, maxBytes int) (stdout, stderr []byte, exitCode int, err error)

// ScriptRunner executes approved run_command, run_applescript, and
// run_browser_script steps on the Go host plane with policy.check.command,
// four-stage SafetyGate, scrubbed environment, and bounded output capture.
type ScriptRunner struct {
	Policy            ScriptPolicyConfig
	CommandGate       CommandPolicyGate
	SafetyGate        *SafetyGate
	AppleScriptExec   AppleScriptExecutor
	BrowserScriptExec BrowserScriptExecutor
}

// NewScriptRunner constructs a host-plane ScriptRunner for the given policy and
// command gate.
func NewScriptRunner(policy ScriptPolicyConfig, gate CommandPolicyGate) *ScriptRunner {
	return &ScriptRunner{
		Policy:      policy,
		CommandGate: gate,
		SafetyGate: NewSafetyGate(SafetyGateConfig{
			UnattendedChange:      policy.UnattendedChange,
			AlwaysConfirmBinaries: policy.AlwaysConfirmBinaries,
			ReadOnlyCommands:      policy.ReadOnlyCommands,
		}),
	}
}

func (sr *ScriptRunner) maxOutputBytes() int {
	if sr.Policy.MaxOutputBytes > 0 && sr.Policy.MaxOutputBytes <= maxAllowedScriptOutputBytes {
		return sr.Policy.MaxOutputBytes
	}
	return defaultMaxScriptOutputBytes
}

func (sr *ScriptRunner) timeout() time.Duration {
	if sr.Policy.TimeoutSeconds > 0 && sr.Policy.TimeoutSeconds <= 300 {
		return time.Duration(sr.Policy.TimeoutSeconds) * time.Second
	}
	return defaultScriptTimeoutSeconds * time.Second
}

func (sr *ScriptRunner) safetyGate() *SafetyGate {
	if sr.SafetyGate != nil {
		return sr.SafetyGate
	}
	return NewSafetyGate(SafetyGateConfig{
		UnattendedChange:      sr.Policy.UnattendedChange,
		AlwaysConfirmBinaries: sr.Policy.AlwaysConfirmBinaries,
		ReadOnlyCommands:      sr.Policy.ReadOnlyCommands,
	})
}

// invocation is what a script step runs, and how it is described to a policy.
type invocation struct {
	argv []string
	// line is argv as a shell would have to be told it. The command policy reads
	// this and never the artifact's own command text, so what is judged is what
	// runs.
	line   string
	binary string
	// err is why the step does not say one thing.
	err error
}

func (sr *ScriptRunner) newRecord(step workflow.Step, inv invocation) ScriptRecord {
	scriptHash := hashBytes([]byte(step.ScriptText))
	if step.Kind == "run_command" {
		scriptHash = hashBytes([]byte(inv.line))
	}
	argvHash := hashStrings(inv.argv)
	return ScriptRecord{
		DecisionID:   scriptDecisionID(step.ID, step.Kind, step.Effect, step.Root, step.Origin, argvHash, scriptHash),
		Kind:         step.Kind,
		Effect:       step.Effect,
		Root:         step.Root,
		Origin:       step.Origin,
		Language:     step.Language,
		Binary:       inv.binary,
		ArgvSHA256:   argvHash,
		ScriptSHA256: scriptHash,
		EnvKeys:      append([]string(nil), step.EnvKeys...),
	}
}

// Check evaluates step against script_policy allowlists, policy.check.command,
// secret scanning, and the four-stage SafetyGate. It never spawns a subprocess.
func (sr *ScriptRunner) Check(ctx context.Context, step workflow.Step, privacy PrivacyPolicy) (SafetyDecision, ScriptRecord) {
	decision, rec, _ := sr.check(ctx, step, privacy)
	return decision, rec
}

// judgedProgram is the file that a run_command step was judged to start.
type judgedProgram struct {
	path string // Empty if the name leads to no program.
	// inRoot says that a step could have written it.
	inRoot bool
}

func (sr *ScriptRunner) check(ctx context.Context, step workflow.Step, privacy PrivacyPolicy) (SafetyDecision, ScriptRecord, judgedProgram) {
	var program judgedProgram
	inv := scriptInvocation(step)
	cmdLine, binary := inv.line, inv.binary
	rec := sr.newRecord(step, inv)

	deny := func(rule, severity, stage, reason string) (SafetyDecision, ScriptRecord, judgedProgram) {
		rec.Decision = string(SafetyDeny)
		rec.PolicyRule = rule
		rec.PolicySeverity = severity
		rec.SafetyStage = stage
		rec.Reason = privacy.Scrub(reason)
		return SafetyDeny, rec, program
	}

	// 1. Validate explicit working directory root against allowed_roots.
	if !rootAllowed(step.Root, sr.Policy.AllowedRoots) {
		return deny("script_policy.root_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("working directory %q is outside allowed_roots", step.Root))
	}

	// 2. Validate requested environment keys against allowed_env_keys and withheld secrets.
	if err := validateStepEnvKeys(step.EnvKeys, sr.Policy.AllowedEnvKeys); err != nil {
		return deny("script_policy.env_key_not_allowed", "hard", "policy_allowlist", err.Error())
	}

	// 3. Step-kind-specific allowlist checks & policy.check.command evaluation.
	secretStatus, secretReason, secretHits := scanScriptSecrets(cmdLine, step.ScriptText)
	switch step.Kind {
	case "run_command":
		if inv.err != nil {
			return deny("script_policy.command_ambiguous", "hard", "policy_allowlist", inv.err.Error())
		}
		if binary == "" || !binaryListed(binary, sr.Policy.AllowedBinaries) {
			return deny("script_policy.binary_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("binary %q is not in script_policy allowed_binaries", binary))
		}
		// A program in a folder that steps work in can have been written by an
		// earlier step, whichever of those folders this step is in. A listed name
		// that leads there, however the artifact spells it, is not the program the
		// host had in mind when it listed the name; the full path says it is.
		if path, err := lookBinary(binary); err == nil {
			program = judgedProgram{path: path, inRoot: sr.insideAnyRoot(path, step.Root)}
			if program.inRoot && !pathListed(path, sr.Policy.AllowedBinaries) {
				return deny("script_policy.binary_inside_root", "hard", "policy_allowlist", fmt.Sprintf("binary %q resolves inside a folder that steps may work in; list its full path to allow it", binary))
			}
		}
		if len(sr.Policy.AllowedArgvPatterns) > 0 && !argvPatternAllowed(cmdLine, sr.Policy.AllowedArgvPatterns) {
			return deny("script_policy.argv_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("command %q does not match script_policy allowed_argv_patterns", binary))
		}
		if secretStatus != "clean" {
			return deny("secret_gate.blocked", "hard", "secret_gate", secretReason)
		}
		if sr.CommandGate == nil {
			return deny("policy.command_gate_missing", "hard", "policy_check_command", "policy.check.command gate is not configured")
		}
		allowedCmds := effectiveAllowedCommands(sr.Policy)
		req := CommandPolicyRequest{
			Command:          cmdLine,
			AllowedCommands:  allowedCmds,
			EnforceAllowlist: true,
			Root:             step.Root,
			SecretGateStatus: secretStatus,
			SecretGateReason: secretReason,
			SecretGateHits:   secretHits,
		}
		dec, err := sr.CommandGate.CheckCommand(ctx, req)
		if err != nil {
			return deny("policy.command_gate_error", "hard", "policy_check_command", fmt.Sprintf("policy.check.command error: %v", err))
		}
		rec.PolicyRule = dec.Rule
		rec.PolicySeverity = dec.Severity
		if dec.Blocked() {
			reason := dec.Reason
			if reason == "" {
				reason = fmt.Sprintf("denied by policy.check.command (%s)", dec.Rule)
			}
			return deny(dec.Rule, dec.Severity, "policy_check_command", reason)
		}

	case "run_applescript":
		if !binaryListed("osascript", sr.Policy.AllowedBinaries) {
			return deny("script_policy.binary_not_allowed", "hard", "policy_allowlist", "osascript is not in script_policy allowed_binaries")
		}
		if secretStatus != "clean" {
			return deny("secret_gate.blocked", "hard", "secret_gate", secretReason)
		}

	case "run_browser_script":
		if !slices.Contains(sr.Policy.AllowedBrowserOrigins, step.Origin) {
			return deny("script_policy.origin_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("browser origin %q is not in script_policy allowed_browser_origins", step.Origin))
		}
		if secretStatus != "clean" {
			return deny("secret_gate.blocked", "hard", "secret_gate", secretReason)
		}

	default:
		return deny("script_policy.unsupported_kind", "hard", "policy_allowlist", fmt.Sprintf("unsupported script step kind %q", step.Kind))
	}

	// 4. Four-stage SafetyGate evaluation.
	safety := sr.safetyGate().Evaluate(step, binary, cmdLine)
	if safety.Decision == SafetyAllow && program.inRoot && !argvPatternAllowed(cmdLine, sr.Policy.ReadOnlyCommands) {
		// The host listed this file, and a step may have changed it since. That it
		// has the name of a program which only reads says nothing about it.
		safety.Decision, safety.Stage, safety.Rule = SafetyConfirm, "stage2_always_confirm", "safety.confirm.program_inside_root"
		safety.Reason = fmt.Sprintf("binary %q lies in a folder that steps may work in, so this command requires explicit human confirmation", binary)
	}
	rec.SafetyStage = safety.Stage
	rec.SafetyRule = safety.Rule
	rec.RiskScore = safety.RiskScore
	rec.RiskFactors = append([]string(nil), safety.RiskFactors...)
	rec.Decision = string(safety.Decision)
	rec.Reason = privacy.Scrub(safety.Reason)
	// The decision's name covers what was decided about which file, so that a
	// caller can tell whether a later check decided the same.
	rec.DecisionID = scriptDecisionID(rec.DecisionID, rec.Decision, fileStamp(program.path))
	return safety.Decision, rec, program
}

func scriptDecisionID(parts ...string) string {
	return "script-decision:" + hashStrings(parts)[:16]
}

// fileStamp tells one program file, links followed, from another and from itself
// after a change.
func fileStamp(path string) string {
	if path == "" {
		return ""
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return path
	}
	info, err := os.Stat(realPath)
	if err != nil {
		return path + "\x00" + realPath
	}
	return fmt.Sprintf("%s\x00%s\x00%d\x00%d", path, realPath, info.Size(), info.ModTime().UnixNano())
}

// insideAnyRoot reports whether path is in a folder that some step may work in.
func (sr *ScriptRunner) insideAnyRoot(path, stepRoot string) bool {
	return slices.ContainsFunc(append(usableRoots(sr.Policy.AllowedRoots), stepRoot), func(root string) bool { return insideDir(path, root) })
}

// withoutPlantedPath is env with a PATH that leads to no program a step could
// have written: no relative entry, and none in an allowed root.
func (sr *ScriptRunner) withoutPlantedPath(env []string, stepRoot string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(name, "PATH") {
			out = append(out, entry)
			continue
		}
		dirs := slices.DeleteFunc(filepath.SplitList(value), func(dir string) bool {
			return !filepath.IsAbs(dir) || sr.insideAnyRoot(dir, stepRoot)
		})
		// An empty PATH would mean the working directory to some programs.
		if len(dirs) > 0 {
			out = append(out, name+"="+strings.Join(dirs, string(os.PathListSeparator)))
		}
	}
	return out
}

// Execute runs a script step the run has admitted, with a scrubbed environment,
// a bound working directory, a timeout, and bounded stdout and stderr. It asks
// Check again first and refuses what Check denies, so neither a caller nor a
// change in between can run a step outside the policy. It cannot know whether a
// person was asked, so a step that Check would confirm runs.
//
// ScriptRecord.Executed says whether anything ran. On an error it is the
// difference between a step that did nothing and one that may have done its work.
func (sr *ScriptRunner) Execute(ctx context.Context, step workflow.Step, privacy PrivacyPolicy) (ScriptRecord, error) {
	return sr.execute(ctx, step, privacy, func(string) bool { return true })
}

// execute is Execute for a step that runs only under a decision the caller
// admits, by its DecisionID.
func (sr *ScriptRunner) execute(ctx context.Context, step workflow.Step, privacy PrivacyPolicy, admitted func(decisionID string) bool) (ScriptRecord, error) {
	decision, rec, program := sr.check(ctx, step, privacy)
	if decision != SafetyAllow && decision != SafetyConfirm {
		return rec, errors.New(rec.Reason)
	}
	if !admitted(rec.DecisionID) {
		rec.Decision, rec.PolicyRule, rec.PolicySeverity = string(SafetyDeny), "script_policy.changed_since_check", "hard"
		rec.Reason = "the program or the decision about it changed after the step was checked"
		return rec, errors.New(rec.Reason)
	}
	rec.Decision, rec.Reason = string(SafetyAllow), ""
	refuse := func(err error) (ScriptRecord, error) {
		rec.Reason = privacy.Scrub(err.Error())
		return rec, &scrubbedError{text: rec.Reason, cause: err}
	}

	inv := scriptInvocation(step)
	env := sr.scrubbedEnv(step.EnvKeys)
	if decision == SafetyAllow && !program.inRoot {
		env = sr.withoutPlantedPath(env, step.Root)
	}
	maxBytes := sr.maxOutputBytes()
	execCtx, cancel := context.WithTimeout(ctx, sr.timeout())
	defer cancel()

	start := time.Now()
	var out hostChildResult
	var runErr error
	switch step.Kind {
	case "run_command":
		if program.path == "" {
			return refuse(fmt.Errorf("%q leads to no program under a full path", inv.binary))
		}
		out, runErr = hostChild{path: program.path, name: inv.argv[0], args: inv.argv[1:], dir: step.Root, env: env, stdoutLimit: maxBytes, stderrLimit: maxBytes}.run(execCtx)

	case "run_applescript":
		lang := scriptLanguage(step)
		if sr.AppleScriptExec != nil {
			out.started = true
			out.stdout, out.stderr, out.exitCode, runErr = sr.AppleScriptExec(execCtx, lang, step.ScriptText, step.Root, env, maxBytes)
			break
		}
		if runtime.GOOS != "darwin" {
			return refuse(errors.New("osascript is only available on macOS"))
		}
		args := []string{}
		if lang != "applescript" {
			args = append(args, "-l", "JavaScript")
		}
		args = append(args, "-e", step.ScriptText)
		out, runErr = hostChild{path: "/usr/bin/osascript", name: "osascript", args: args, dir: step.Root, env: env, stdoutLimit: maxBytes, stderrLimit: maxBytes}.run(execCtx)

	case "run_browser_script":
		if sr.BrowserScriptExec == nil {
			return refuse(errors.New("browser script executor is not configured"))
		}
		out.started = true
		out.stdout, out.stderr, out.exitCode, runErr = sr.BrowserScriptExec(execCtx, step.Origin, step.ScriptText, step.Root, maxBytes)
	default:
		return refuse(fmt.Errorf("unsupported script step kind %q", step.Kind))
	}

	rec.Executed = out.started
	rec.ExitCode = out.exitCode
	rec.Stdout, rec.StdoutTruncated = boundedOutput(out.stdout, out.stdoutCut, maxBytes, privacy)
	rec.Stderr, rec.StderrTruncated = boundedOutput(out.stderr, out.stderrCut, maxBytes, privacy)
	rec.StdoutSHA256 = hashBytes([]byte(rec.Stdout))
	rec.StderrSHA256 = hashBytes([]byte(rec.Stderr))
	rec.DurationMillis = time.Since(start).Milliseconds()

	if runErr != nil {
		return refuse(runErr)
	}
	if out.exitCode != 0 {
		return refuse(fmt.Errorf("script exited with status %d", out.exitCode))
	}
	return rec, nil
}

// scrubbedError says no more than its text and still answers errors.Is for its
// cause.
type scrubbedError struct {
	text  string
	cause error
}

func (e *scrubbedError) Error() string        { return e.text }
func (e *scrubbedError) Is(target error) bool { return errors.Is(e.cause, target) }

// boundedOutput is what may be recorded of a stream: at most limit bytes of it,
// with every watched secret gone, one that the limit cut through included.
func boundedOutput(raw []byte, cut bool, limit int, privacy PrivacyPolicy) (string, bool) {
	if len(raw) > limit {
		raw, cut = raw[:limit], true
	}
	if cut {
		return privacy.scrubCut(string(raw)), true
	}
	return privacy.Scrub(string(raw)), false
}

// scrubbedEnv is the environment a script gets: the names script_policy allows,
// or those of them the step asked for, and never a withheld credential.
func (sr *ScriptRunner) scrubbedEnv(stepEnvKeys []string) []string {
	if len(stepEnvKeys) == 0 {
		return childenv.Allowlisted(sr.Policy.AllowedEnvKeys)
	}
	allowed := map[string]bool{}
	for _, k := range sr.Policy.AllowedEnvKeys {
		allowed[childenv.Key(k)] = true
	}
	asked := make([]string, 0, len(stepEnvKeys))
	for _, k := range stepEnvKeys {
		if allowed[childenv.Key(k)] {
			asked = append(asked, k)
		}
	}
	return childenv.Allowlisted(asked)
}

func scriptLanguage(step workflow.Step) string {
	if step.Language == "" {
		return "applescript"
	}
	return step.Language
}

func scriptInvocation(step workflow.Step) invocation {
	switch step.Kind {
	case "run_command":
		return commandInvocation(step)
	case "run_applescript":
		return invocation{argv: []string{"osascript", "-l", scriptLanguage(step), "-e", step.ScriptText}, line: "osascript", binary: "osascript"}
	case "run_browser_script":
		return invocation{argv: []string{"browser_script", step.Origin, step.ScriptText}, line: "browser_script " + step.Origin, binary: "browser_script"}
	}
	return invocation{}
}

// commandInvocation reads a run_command step. Nothing here starts a shell, so a
// command line on its own has to be plain words: with a quote, an expansion or an
// operator in it, it would mean one thing to the person and the policy that read
// it as shell and another to the program that got its pieces.
func commandInvocation(step workflow.Step) invocation {
	text := strings.TrimSpace(step.Command)
	if len(step.Argv) == 0 {
		// The line is the words as they were cut: at any Unicode space, of which
		// the rules that read the line know only some.
		words := strings.Fields(text)
		inv := invocation{argv: words, line: strings.Join(words, " ")}
		if len(inv.argv) == 0 {
			inv.err = errors.New("run_command has nothing to run")
			return inv
		}
		inv.binary = inv.argv[0]
		if strings.ContainsAny(text, "'\"\\$`*?[]{}()<>|&;~#!\r\n\x00") {
			inv.err = errors.New("command uses shell syntax, which no shell will read; give argv instead")
		}
		return inv
	}
	inv := invocation{argv: append([]string(nil), step.Argv...), line: workflow.ShellLine(step.Argv), binary: step.Argv[0]}
	if !step.CommandSpellsArgv() {
		inv.err = errors.New("command does not say what argv runs")
	}
	return inv
}

// usableRoots is the allowed folders a step can work in: full paths, cleaned. A
// whole file system or drive is no root.
func usableRoots(allowedRoots []string) []string {
	out := make([]string, 0, len(allowedRoots)+1)
	for _, allowed := range allowedRoots {
		if clean := filepath.Clean(allowed); filepath.IsAbs(clean) && clean != filepath.Dir(clean) {
			out = append(out, clean)
		}
	}
	return out
}

// rootAllowed reports whether root is one of the allowed folders or inside one,
// links followed. A file system root (/ or C:\) on the list admits nothing.
func rootAllowed(root string, allowedRoots []string) bool {
	if strings.TrimSpace(root) == "" || len(allowedRoots) == 0 {
		return false
	}
	cleanRoot := filepath.Clean(root)
	if !filepath.IsAbs(cleanRoot) {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(cleanRoot); err == nil {
		cleanRoot = filepath.Clean(resolved)
	}
	for _, cleanAllowed := range usableRoots(allowedRoots) {
		if resolved, err := filepath.EvalSymlinks(cleanAllowed); err == nil {
			cleanAllowed = filepath.Clean(resolved)
		}
		if cleanRoot == cleanAllowed {
			return true
		}
		rel, err := filepath.Rel(cleanAllowed, cleanRoot)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

func argvPatternAllowed(cmdLine string, patterns []string) bool {
	trimmed := strings.TrimSpace(cmdLine)
	for _, pat := range patterns {
		p := strings.TrimSpace(pat)
		if p == "" || p == "*" || p == "**" {
			continue
		}
		if matchSimplePattern(p, trimmed) {
			return true
		}
	}
	return false
}

// matchSimplePattern matches exact strings or prefix-wildcard patterns such as
// "git status *" or "git diff*".
func matchSimplePattern(pattern, value string) bool {
	if !strings.Contains(pattern, "*") {
		return value == pattern
	}
	if strings.HasSuffix(pattern, " *") {
		prefix := strings.TrimSuffix(pattern, " *")
		return value == prefix || strings.HasPrefix(value, prefix+" ")
	}
	if strings.HasSuffix(pattern, "*") {
		prefix := strings.TrimSuffix(pattern, "*")
		return strings.HasPrefix(value, prefix)
	}
	matched, err := filepath.Match(pattern, value)
	return err == nil && matched
}

func effectiveAllowedCommands(policy ScriptPolicyConfig) []string {
	if len(policy.AllowedArgvPatterns) > 0 {
		return append([]string(nil), policy.AllowedArgvPatterns...)
	}
	out := make([]string, 0, len(policy.AllowedBinaries)*2)
	for _, b := range policy.AllowedBinaries {
		out = append(out, b, b+" *")
	}
	return out
}

func validateStepEnvKeys(stepKeys, allowedKeys []string) error {
	withheld := map[string]bool{}
	for _, k := range childenv.Withheld() {
		withheld[childenv.Key(k)] = true
	}
	allowed := map[string]bool{}
	for _, k := range allowedKeys {
		allowed[childenv.Key(k)] = true
	}
	for _, k := range stepKeys {
		ck := childenv.Key(k)
		if withheld[ck] {
			return fmt.Errorf("environment key %q is withheld as a credential", k)
		}
		if !allowed[ck] {
			return fmt.Errorf("environment key %q is not in script_policy allowed_env_keys", k)
		}
	}
	return nil
}

// scanScriptSecrets performs a fail-closed secret check on command/script text
// before policy.check.command is called, attaching a SecretGateReport status.
func scanScriptSecrets(cmdLine, script string) (status, reason string, hits int) {
	combined := cmdLine + "\n" + script
	for _, marker := range []string{
		"-----BEGIN PRIVATE KEY-----",
		"-----BEGIN RSA PRIVATE KEY-----",
		"-----BEGIN OPENSSH PRIVATE KEY-----",
		"ghp_",
		"sk-ant-",
		"AKIA",
	} {
		if strings.Contains(combined, marker) {
			hits++
		}
	}
	if hits == 0 && (secretredact.Contains(cmdLine) || secretredact.Contains(script)) {
		hits++
	}
	if hits > 0 {
		return "blocked", fmt.Sprintf("script payload contains %d embedded credential(s)", hits), hits
	}
	return "clean", "", 0
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashStrings(parts []string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
