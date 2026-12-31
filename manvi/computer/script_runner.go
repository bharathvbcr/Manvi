package computer

import (
	"bytes"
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
	UnattendedChange      bool
	MaxOutputBytes        int
	TimeoutSeconds        int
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
	scriptHash := hashBytes([]byte(step.ScriptText))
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
	secretStatus, secretReason, secretHits := scanScriptSecrets(cmdLine, step.ScriptText)
	switch step.Kind {
	case "run_command":
		if binary == "" || !binaryAllowed(binary, sr.Policy.AllowedBinaries) {
			return deny("script_policy.binary_not_allowed", "hard", "policy_allowlist", fmt.Sprintf("binary %q is not in script_policy allowed_binaries", binary))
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
			SecretGateStatus: secretStatus,
			SecretGateReason: secretReason,
			SecretGateHits:   secretHits,
		}
		if step.HostBuilt && len(argv) > 0 {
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
	scriptHash := hashBytes([]byte(step.ScriptText))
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

	// Re-verify root and env keys right before spawn so no race or caller
	// bypass can execute outside policy bounds.
	if !rootAllowed(step.Root, sr.Policy.AllowedRoots) {
		rec.Decision = string(SafetyDeny)
		rec.Reason = fmt.Sprintf("working directory %q is outside allowed_roots", step.Root)
		return rec, errors.New(rec.Reason)
	}
	if err := validateStepEnvKeys(step.EnvKeys, sr.Policy.AllowedEnvKeys); err != nil {
		rec.Decision = string(SafetyDeny)
		rec.Reason = err.Error()
		return rec, err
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
		cmd := exec.CommandContext(execCtx, argv[0], argv[1:]...)
		cmd.Dir = step.Root
		cmd.Env = env
		cmd.WaitDelay = 2 * time.Second
		outBuf := &cappedBuffer{limit: maxBytes}
		errBuf := &cappedBuffer{limit: maxBytes}
		cmd.Stdout = outBuf
		cmd.Stderr = errBuf
		runErr = cmd.Run()
		stdout, stdoutTrunc = outBuf.Bytes(), outBuf.truncated
		stderr, stderrTrunc = errBuf.Bytes(), errBuf.truncated
		exitCode = exitCodeFromErr(runErr)

	case "run_applescript":
		lang := step.Language
		if lang == "" {
			lang = "applescript"
		}
		if sr.AppleScriptExec != nil {
			stdout, stderr, exitCode, runErr = sr.AppleScriptExec(execCtx, lang, step.ScriptText, step.Root, env, maxBytes)
		} else {
			if runtime.GOOS != "darwin" {
				return rec, errors.New("osascript is only available on macOS")
			}
			args := []string{}
			if lang == "jxa" || lang == "javascript" {
				args = append(args, "-l", "JavaScript")
			}
			args = append(args, "-e", step.ScriptText)
			cmd := exec.CommandContext(execCtx, "osascript", args...)
			cmd.Dir = step.Root
			cmd.Env = env
			cmd.WaitDelay = 2 * time.Second
			outBuf := &cappedBuffer{limit: maxBytes}
			errBuf := &cappedBuffer{limit: maxBytes}
			cmd.Stdout = outBuf
			cmd.Stderr = errBuf
			runErr = cmd.Run()
			stdout, stdoutTrunc = outBuf.Bytes(), outBuf.truncated
			stderr, stderrTrunc = errBuf.Bytes(), errBuf.truncated
			exitCode = exitCodeFromErr(runErr)
		}

	case "run_browser_script":
		if sr.BrowserScriptExec == nil {
			return rec, errors.New("browser script executor is not configured")
		}
		stdout, stderr, exitCode, runErr = sr.BrowserScriptExec(execCtx, step.Origin, step.ScriptText, step.Root, maxBytes)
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
			argv = append([]string(nil), step.Argv...)
			cmdLine = step.Command
			if strings.TrimSpace(cmdLine) == "" {
				cmdLine = strings.Join(argv, " ")
			}
			binary = argv[0]
			return argv, cmdLine, binary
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
		argv = []string{"osascript", "-l", lang, "-e", step.ScriptText}
		return argv, "osascript", "osascript"
	case "run_browser_script":
		argv = []string{"browser_script", step.Origin, step.ScriptText}
		return argv, "browser_script " + step.Origin, "browser_script"
	default:
		return nil, "", ""
	}
}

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
	base := filepath.Base(binary)
	for _, a := range allowedBinaries {
		if a == "" || a == "*" || a == "**" {
			continue
		}
		if a == binary || (!strings.Contains(a, "/") && a == base) {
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
	if hits > 0 {
		return "blocked", fmt.Sprintf("script payload contains %d embedded credential marker(s)", hits), hits
	}
	return "clean", "", 0
}

type cappedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	remaining := c.limit - c.buf.Len()
	if remaining <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = c.buf.Write(p[:remaining])
		c.truncated = true
		return len(p), nil
	}
	_, _ = c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	return c.buf.Bytes()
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
