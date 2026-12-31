package computer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/secretredact"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

const (
	defaultMaxScriptOutputBytes = 64 << 10 // 64 KiB
	maxAllowedScriptOutputBytes = 1 << 20  // 1 MiB
	defaultScriptTimeoutSeconds = 15
	// scriptStopGrace is what a script that reached its limit gets to be
	// stopped and recorded.
	scriptStopGrace = 5 * time.Second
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
	UnattendedChange      bool
	// TrustHostBuilt lets a step marked host_built be judged by the policy's
	// table of host commands. Only a host that writes its own capabilities may
	// set it: the mark itself is words the artifact supplies.
	TrustHostBuilt bool
	MaxOutputBytes int
	TimeoutSeconds int
}

// CommandPolicyRequest mirrors serve.CommandCheckParams so manvi/computer can
// evaluate commands through policy.check.command without importing manvi/serve.
type CommandPolicyRequest struct {
	Command          string
	HostArgv         []string
	AllowedCommands  []string
	EnforceAllowlist bool
	Root             string
	SecretGateStatus string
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
	})
}

// Check evaluates step against script_policy allowlists, policy.check.command,
// secret scanning, and the four-stage SafetyGate. It never spawns a subprocess.
func (sr *ScriptRunner) Check(ctx context.Context, step workflow.Step, privacy PrivacyPolicy) (SafetyDecision, ScriptRecord) {
	argv, cmdLine, binary := scriptInvocation(step)
	argvHash := hashStrings(argv)
	scriptHash := hashBytes([]byte(step.Script))
	if step.Kind == "run_command" {
		scriptHash = hashBytes([]byte(cmdLine))
	}
	decisionID := "script-decision:" + hashStrings([]string{step.ID, step.Kind, step.Effect, step.Root, step.Origin, argvHash, scriptHash})[:16]

	rec := ScriptRecord{
		DecisionID:   decisionID,
		Kind:         step.Kind,
		Effect:       step.Effect,
		Root:         step.Root,
		Origin:       step.Origin,
		Language:     step.Language,
		Binary:       binary,
		ArgvSHA256:   argvHash,
		ScriptSHA256: scriptHash,
		EnvKeys:      append([]string(nil), step.EnvKeys...),
	}

	deny := func(rule, severity, stage, reason string) (SafetyDecision, ScriptRecord) {
		rec.Decision = string(SafetyDeny)
		rec.PolicyRule = rule
		rec.PolicySeverity = severity
		rec.SafetyStage = stage
		rec.Reason = privacy.Scrub(reason)
		return SafetyDeny, rec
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
	// A script with a credential written into it is refused here, for every kind:
	// the artifact, its review and its records would all carry it.
	if secretredact.Contains(cmdLine) || secretredact.Contains(step.Script) {
		return deny("secret_gate.blocked", "hard", "secret_gate", "script contains an embedded credential")
	}
	switch step.Kind {
	case "run_command":
		if binary == "" || !binaryAllowed(binary, sr.Policy.AllowedBinaries) {
			return deny("script_policy.binary_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("binary %q is not in script_policy allowed_binaries", binary))
		}
		if len(step.Argv) == 0 && strings.ContainsAny(step.Command, shellSyntax) {
			return deny("script_policy.shell_syntax", "hard", "policy_allowlist", "a command step runs without a shell; give its words as argv")
		}
		if len(sr.Policy.AllowedArgvPatterns) > 0 && !argvPatternAllowed(cmdLine, sr.Policy.AllowedArgvPatterns) {
			return deny("script_policy.argv_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("command %q does not match script_policy allowed_argv_patterns", binary))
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
			SecretGateStatus: "clean",
		}
		if sr.Policy.TrustHostBuilt && step.HostBuilt && len(argv) > 0 {
			req.HostArgv = append([]string(nil), argv...)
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
		if !binaryAllowed("osascript", sr.Policy.AllowedBinaries) {
			return deny("script_policy.binary_not_allowed", "hard", "policy_allowlist", "osascript is not in script_policy allowed_binaries")
		}

	case "run_browser_script":
		if !slices.Contains(sr.Policy.AllowedBrowserOrigins, step.Origin) {
			return deny("script_policy.origin_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("browser origin %q is not in script_policy allowed_browser_origins", step.Origin))
		}

	default:
		return deny("script_policy.unsupported_kind", "hard", "policy_allowlist", fmt.Sprintf("unsupported script step kind %q", step.Kind))
	}

	// 4. Four-stage SafetyGate evaluation.
	safety := sr.safetyGate().Evaluate(step, binary, cmdLine)
	rec.SafetyStage = safety.Stage
	rec.SafetyRule = safety.Rule
	rec.RiskScore = safety.RiskScore
	rec.RiskFactors = append([]string(nil), safety.RiskFactors...)
	rec.Decision = string(safety.Decision)
	rec.Reason = privacy.Scrub(safety.Reason)
	return safety.Decision, rec
}

// Execute runs an already-approved script step on the host plane with scrubbed
// environment, bound working directory, timeout, and bounded stdout/stderr.
func (sr *ScriptRunner) Execute(ctx context.Context, step workflow.Step, privacy PrivacyPolicy) (ScriptRecord, error) {
	argv, cmdLine, binary := scriptInvocation(step)
	argvHash := hashStrings(argv)
	scriptHash := hashBytes([]byte(step.Script))
	if step.Kind == "run_command" {
		scriptHash = hashBytes([]byte(cmdLine))
	}
	rec := ScriptRecord{
		Kind:         step.Kind,
		Effect:       step.Effect,
		Root:         step.Root,
		Origin:       step.Origin,
		Language:     step.Language,
		Binary:       binary,
		ArgvSHA256:   argvHash,
		ScriptSHA256: scriptHash,
		EnvKeys:      append([]string(nil), step.EnvKeys...),
		Decision:     string(SafetyAllow),
	}

	// Checked again right before the start, so that no caller runs what the
	// policy refuses. Whether a person agreed is the workflow's to know.
	if decision, checked := sr.Check(ctx, step, privacy); decision == SafetyDeny {
		return checked, errors.New(checked.Reason)
	}

	env := sr.scrubbedEnv(step.EnvKeys)
	maxBytes := sr.maxOutputBytes()
	execCtx, cancel := context.WithTimeout(ctx, sr.timeout())
	defer cancel()

	start := time.Now()
	var stdout, stderr []byte
	var stdoutTrunc, stderrTrunc bool
	var exitCode int
	var runErr error

	switch step.Kind {
	case "run_command":
		if len(argv) == 0 {
			return rec, errors.New("run_command has empty argv")
		}
		out := runHostProcess(execCtx, step.Root, env, maxBytes, argv)
		stdout, stdoutTrunc, stderr, stderrTrunc, runErr = out.stdout, out.stdoutCut, out.stderr, out.stderrCut, out.err
		exitCode = exitCodeFromErr(runErr)

	case "run_applescript":
		lang := step.Language
		if lang == "" {
			lang = "applescript"
		}
		if sr.AppleScriptExec != nil {
			stdout, stderr, exitCode, runErr = sr.AppleScriptExec(execCtx, lang, step.Script, step.Root, env, maxBytes)
		} else {
			if runtime.GOOS != "darwin" {
				return rec, errors.New("osascript is only available on macOS")
			}
			args := []string{}
			if lang == "jxa" || lang == "javascript" {
				args = append(args, "-l", "JavaScript")
			}
			args = append(args, "-e", step.Script)
			out := runHostProcess(execCtx, step.Root, env, maxBytes, append([]string{"/usr/bin/osascript"}, args...))
			stdout, stdoutTrunc, stderr, stderrTrunc, runErr = out.stdout, out.stdoutCut, out.stderr, out.stderrCut, out.err
			exitCode = exitCodeFromErr(runErr)
		}

	case "run_browser_script":
		if sr.BrowserScriptExec == nil {
			return rec, errors.New("browser script executor is not configured")
		}
		stdout, stderr, exitCode, runErr = sr.BrowserScriptExec(execCtx, step.Origin, step.Script, step.Root, maxBytes)
	default:
		return rec, fmt.Errorf("unsupported script step kind %q", step.Kind)
	}

	if len(stdout) > maxBytes {
		stdout = stdout[:maxBytes]
		stdoutTrunc = true
	}
	if len(stderr) > maxBytes {
		stderr = stderr[:maxBytes]
		stderrTrunc = true
	}
	scrubbedOut := privacy.Scrub(string(stdout))
	scrubbedErr := privacy.Scrub(string(stderr))

	rec.Executed = true
	rec.ExitCode = exitCode
	rec.Stdout = scrubbedOut
	rec.Stderr = scrubbedErr
	rec.StdoutSHA256 = hashBytes([]byte(scrubbedOut))
	rec.StderrSHA256 = hashBytes([]byte(scrubbedErr))
	rec.StdoutTruncated = stdoutTrunc
	rec.StderrTruncated = stderrTrunc
	rec.DurationMillis = time.Since(start).Milliseconds()

	if runErr != nil {
		rec.Reason = privacy.Scrub(runErr.Error())
		return rec, runErr
	}
	if exitCode != 0 {
		rec.Reason = fmt.Sprintf("script exited with status %d", exitCode)
		return rec, errors.New(rec.Reason)
	}
	if step.Output != "" && stdoutTrunc {
		rec.Reason = "script output is longer than the policy allows"
		return rec, errors.New(rec.Reason)
	}
	return rec, nil
}

// scrubbedEnv builds an explicit allowlisted environment slice (never nil)
// containing ONLY keys permitted by script_policy (and requested by the step if
// stepEnvKeys is non-empty), excluding every childenv.Withheld() secret.
func (sr *ScriptRunner) scrubbedEnv(stepEnvKeys []string) []string {
	withheld := map[string]bool{}
	for _, k := range childenv.Withheld() {
		withheld[childenv.Key(k)] = true
	}
	keys := sr.Policy.AllowedEnvKeys
	if len(stepEnvKeys) > 0 {
		allowed := map[string]bool{}
		for _, k := range sr.Policy.AllowedEnvKeys {
			allowed[childenv.Key(k)] = true
		}
		filtered := make([]string, 0, len(stepEnvKeys))
		for _, k := range stepEnvKeys {
			if allowed[childenv.Key(k)] {
				filtered = append(filtered, k)
			}
		}
		keys = filtered
	}
	env := make([]string, 0, len(keys))
	seen := map[string]bool{}
	for _, k := range keys {
		ck := childenv.Key(k)
		if withheld[ck] || seen[ck] {
			continue
		}
		seen[ck] = true
		if val, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+val)
		}
	}
	return env
}

func scriptInvocation(step workflow.Step) (argv []string, cmdLine, binary string) {
	switch step.Kind {
	case "run_command":
		if len(step.Argv) > 0 {
			// The policy reads the words that run, never step.Command beside them.
			argv = append([]string(nil), step.Argv...)
			return argv, shellWords(argv), argv[0]
		}
		cmdLine = strings.TrimSpace(step.Command)
		argv = strings.Fields(cmdLine)
		if len(argv) > 0 {
			binary = argv[0]
		}
		return argv, cmdLine, binary
	case "run_applescript":
		lang := step.Language
		if lang == "" {
			lang = "applescript"
		}
		argv = []string{"osascript", "-l", lang, "-e", step.Script}
		return argv, "osascript", "osascript"
	case "run_browser_script":
		argv = []string{"browser_script", step.Origin, step.Script}
		return argv, "browser_script " + step.Origin, "browser_script"
	default:
		return nil, "", ""
	}
}

// shellWords is argv as a shell would have to be given it, so that a policy that
// parses a command line reads the same words that are run.
func shellWords(argv []string) string {
	words := make([]string, len(argv))
	for i, arg := range argv {
		if arg == "" || strings.ContainsAny(arg, shellSyntax+" \t") {
			arg = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
		words[i] = arg
	}
	return strings.Join(words, " ")
}

// shellSyntax is what a shell reads as more than itself. A step runs without a
// shell, so a command that has any of it would not run as it reads.
const shellSyntax = "\"'\\`|&;<>*?$(){}[]#~!\r\n"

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
	for _, allowed := range allowedRoots {
		cleanAllowed := filepath.Clean(allowed)
		if !filepath.IsAbs(cleanAllowed) || cleanAllowed == string(filepath.Separator) {
			continue
		}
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

func binaryAllowed(binary string, allowedBinaries []string) bool {
	if binary == "" || strings.Contains(binary, "..") {
		return false
	}
	// Exact: a listed "git" is the one on PATH, and not a file named git in some
	// directory the step names.
	return !strings.Contains(binary, "*") && slices.Contains(allowedBinaries, binary)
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

type hostProcessOutput struct {
	stdout, stderr       []byte
	stdoutCut, stderrCut bool
	err                  error
}

// runHostProcess runs argv to its end, or kills it and everything it started
// when ctx ends.
func runHostProcess(ctx context.Context, dir string, env []string, maxBytes int, argv []string) hostProcessOutput {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	proc.ConfigureGroup(cmd)
	stdout, stderr := &proc.CappedBuffer{Limit: maxBytes}, &proc.CappedBuffer{Limit: maxBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("script stopped: %w", ctx.Err())
	}
	return hostProcessOutput{stdout.Bytes(), stderr.Bytes(), stdout.Overflowed(), stderr.Overflowed(), err}
}

func exitCodeFromErr(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 1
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
