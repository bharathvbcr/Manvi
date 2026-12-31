package computer

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

// SafetyDecision is the verdict produced by the four-stage SafetyGate.
type SafetyDecision string

const (
	SafetyAllow   SafetyDecision = "allow"
	SafetyConfirm SafetyDecision = "confirm"
	SafetyDeny    SafetyDecision = "deny"
)

// SafetyResult captures the full four-stage safety gate outcome for audit and
// evidence recording.
type SafetyResult struct {
	Decision    SafetyDecision `json:"decision"`
	Stage       string         `json:"stage"`
	Rule        string         `json:"rule,omitempty"`
	Reason      string         `json:"reason,omitempty"`
	RiskScore   int            `json:"risk_score"`
	RiskFactors []string       `json:"risk_factors,omitempty"`
}

// SafetyGateConfig configures thresholds and policy floors for the four-stage
// safety gate inspired by freefall's layered SafetyGate.
type SafetyGateConfig struct {
	// UnattendedChange mirrors PolicyDocument.UnattendedChange. When false,
	// any change-effect script hits Stage 4 confirmation floor.
	UnattendedChange bool
	// AlwaysConfirmBinaries names binaries that always require human approval
	// in Stage 2 regardless of effect label.
	AlwaysConfirmBinaries []string
	// ConfirmRiskThreshold is the Stage 3 contextual risk score at or above
	// which confirmation is required (default 50).
	ConfirmRiskThreshold int
	// DenyRiskThreshold is the Stage 3 contextual risk score at or above which
	// the script is hard-denied (default 95).
	DenyRiskThreshold int
	// AlwaysConfirmFloor forces every script step through confirmation when true.
	AlwaysConfirmFloor bool
	// ReadOnlyCommands is ScriptPolicyConfig.ReadOnlyCommands.
	ReadOnlyCommands []string
}

// SafetyGate evaluates a script step across four ordered stages:
//  1. Hard injection / credential / destructive deny rules (fail closed).
//  2. Always-confirm rules: every AppleScript and browser script, and every
//     command that neither this gate nor the host knows to be read-only. The
//     artifact's own effect label can add a confirmation and never waive one.
//  3. Contextual risk scoring across step kind, effect, chaining, and flags.
//  4. Confirmation floor enforcing unattended_change=false and policy floors.
//
// Later stages may only tighten (never downgrade) an earlier stage's verdict.
type SafetyGate struct {
	cfg SafetyGateConfig
}

// NewSafetyGate returns a four-stage SafetyGate with safe defaults.
func NewSafetyGate(cfg SafetyGateConfig) *SafetyGate {
	if cfg.ConfirmRiskThreshold <= 0 {
		cfg.ConfirmRiskThreshold = 50
	}
	if cfg.DenyRiskThreshold <= 0 {
		cfg.DenyRiskThreshold = 95
	}
	return &SafetyGate{cfg: cfg}
}

// Evaluate runs all four safety stages on step and returns the strictest result.
func (g *SafetyGate) Evaluate(step workflow.Step, binary string, commandLine string) SafetyResult {
	// Stage 1: Hard injection, credential, and destructive deny rules.
	if rule, reason, blocked := stage1HardDeny(step, binary, commandLine); blocked {
		return SafetyResult{
			Decision:  SafetyDeny,
			Stage:     "stage1_hard_deny",
			Rule:      rule,
			Reason:    reason,
			RiskScore: 100,
		}
	}

	// Stage 2: Always-confirm rules.
	confirmRule, confirmReason, alwaysConfirm := g.stage2AlwaysConfirm(step, binary, commandLine)

	// Stage 3: Contextual risk scoring.
	score, factors := stage3RiskScore(step, binary, commandLine)
	if score >= g.cfg.DenyRiskThreshold {
		return SafetyResult{
			Decision:    SafetyDeny,
			Stage:       "stage3_contextual_risk",
			Rule:        "safety.risk_threshold_exceeded",
			Reason:      fmt.Sprintf("contextual risk score %d exceeds deny threshold %d (%s)", score, g.cfg.DenyRiskThreshold, strings.Join(factors, ", ")),
			RiskScore:   score,
			RiskFactors: factors,
		}
	}

	if alwaysConfirm {
		return SafetyResult{
			Decision:    SafetyConfirm,
			Stage:       "stage2_always_confirm",
			Rule:        confirmRule,
			Reason:      confirmReason,
			RiskScore:   score,
			RiskFactors: factors,
		}
	}

	if score >= g.cfg.ConfirmRiskThreshold {
		return SafetyResult{
			Decision:    SafetyConfirm,
			Stage:       "stage3_contextual_risk",
			Rule:        "safety.risk_confirm_threshold",
			Reason:      fmt.Sprintf("contextual risk score %d requires human confirmation (%s)", score, strings.Join(factors, ", ")),
			RiskScore:   score,
			RiskFactors: factors,
		}
	}

	// Stage 4: Confirmation floor.
	if g.cfg.AlwaysConfirmFloor {
		return SafetyResult{
			Decision:    SafetyConfirm,
			Stage:       "stage4_confirmation_floor",
			Rule:        "safety.always_confirm_floor",
			Reason:      "policy confirmation floor requires human approval for script execution",
			RiskScore:   score,
			RiskFactors: factors,
		}
	}
	if step.Effect == "change" && !g.cfg.UnattendedChange {
		return SafetyResult{
			Decision:    SafetyConfirm,
			Stage:       "stage4_confirmation_floor",
			Rule:        "safety.unattended_change_disabled",
			Reason:      fmt.Sprintf("change-effect %s requires human approval when unattended_change is false", step.Kind),
			RiskScore:   score,
			RiskFactors: factors,
		}
	}

	return SafetyResult{
		Decision:    SafetyAllow,
		Stage:       "stage4_confirmation_floor",
		Reason:      "passed all four safety gate stages",
		RiskScore:   score,
		RiskFactors: factors,
	}
}

// appleScriptEscapes are the ways out of a script into a program, or into code
// that is not in the step. They are matched in the text with its white space made
// single and again with none, which is how JavaScript spells them.
//
// This is a list of names and not a sandbox: it stops a script that asks for one
// plainly. What a script may touch is bounded by osascript being on
// allowed_binaries at all and by the person who is asked before each one runs.
var appleScriptEscapes = []string{
	"do shell script", "doshellscript",
	"do script", "doscript",
	"run script", "runscript", "load script", "loadscript",
	"use framework", "objc.import", "nstask", "nsapplescript", "osascript",
}

// appleScriptWords is lower with each run of white space made one space, and a
// line continuation counted as white space.
func appleScriptWords(lower string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(lower, "\u00ac", " ")), " ")
}

func stage1HardDeny(step workflow.Step, binary, commandLine string) (string, string, bool) {
	payload := commandLine
	if step.Kind == "run_applescript" || step.Kind == "run_browser_script" {
		payload = step.ScriptText
	}
	if strings.ContainsRune(payload, 0) {
		return "safety.hard.nul_byte", "script payload contains NUL byte", true
	}

	switch step.Kind {
	case "run_command":
		// Shell command substitution, backticks, and process substitution.
		if strings.Contains(commandLine, "$(") || strings.Contains(commandLine, "`") {
			return "safety.hard.shell_substitution", "shell command substitution is forbidden", true
		}
		if strings.Contains(commandLine, "<(") || strings.Contains(commandLine, ">(") {
			return "safety.hard.process_substitution", "shell process substitution is forbidden", true
		}
		if strings.ContainsAny(commandLine, "\r\n") {
			return "safety.hard.multiline_command", "multiline command injection is forbidden", true
		}
		lower := strings.ToLower(commandLine)
		if strings.Contains(lower, "osascript") {
			return "safety.hard.osascript_command", "osascript runs through run_applescript, whose rules read the script", true
		}
		// Credential / secret path redirects and sensitive targets.
		for _, secretPat := range []string{
			".env", "/.ssh/", "id_rsa", "id_ed25519", "authorized_keys",
			"/etc/shadow", "/etc/sudoers", ".aws/credentials", ".netrc",
		} {
			if strings.Contains(lower, secretPat) {
				return "safety.hard.credential_path", fmt.Sprintf("command references protected credential path %q", secretPat), true
			}
		}
		// Pipe-to-shell or privilege escalation.
		for _, danger := range []struct {
			needle string
			rule   string
			reason string
		}{
			{"| sh", "safety.hard.pipe_to_shell", "piping output to a shell interpreter is forbidden"},
			{"| bash", "safety.hard.pipe_to_shell", "piping output to a shell interpreter is forbidden"},
			{"| zsh", "safety.hard.pipe_to_shell", "piping output to a shell interpreter is forbidden"},
			{"rm -rf /", "safety.hard.destructive_rm", "destructive root deletion is forbidden"},
			{"mkfs.", "safety.hard.destructive_fs", "filesystem formatting is forbidden"},
			{"dd if=", "safety.hard.raw_disk", "raw block device write is forbidden"},
		} {
			if strings.Contains(lower, danger.needle) {
				return danger.rule, danger.reason, true
			}
		}
		baseBin := filepath.Base(binary)
		switch baseBin {
		case "sudo", "su", "doas", "eval":
			return "safety.hard.privilege_escalation", fmt.Sprintf("binary %q is forbidden by hard deny rules", baseBin), true
		}

	case "run_applescript":
		if strings.ContainsAny(step.ScriptText, "\u00ab\u00bb") {
			// «event sysoexec» is "do shell script" by its code. Any command can be
			// spelled so, and the names below would not see it.
			return "safety.hard.applescript_raw_code", "AppleScript raw codes («...») are forbidden; use the command's name", true
		}
		lower := strings.ToLower(step.ScriptText)
		for _, form := range []string{appleScriptWords(lower), strings.Join(strings.Fields(lower), "")} {
			for _, escape := range appleScriptEscapes {
				if strings.Contains(form, escape) {
					return "safety.hard.applescript_shell_escape", fmt.Sprintf("AppleScript %q can run a program or code this gate did not read; use run_command instead", escape), true
				}
			}
		}
		if strings.Contains(lower, "find-generic-password") || strings.Contains(lower, "find-internet-password") {
			return "safety.hard.keychain_access", "keychain secret extraction via AppleScript is forbidden", true
		}

	case "run_browser_script":
		lower := strings.ToLower(step.ScriptText)
		if strings.Contains(lower, "document.cookie") && (strings.Contains(lower, "fetch(") || strings.Contains(lower, "sendbeacon") || strings.Contains(lower, "xmlhttprequest")) {
			return "safety.hard.cookie_exfiltration", "browser script attempts to exfiltrate document.cookie", true
		}
		if strings.Contains(lower, "eval(") || strings.Contains(lower, "new function(") {
			return "safety.hard.dynamic_eval", "dynamic eval/Function construction in browser script is forbidden", true
		}
	}

	return "", "", false
}

func (g *SafetyGate) stage2AlwaysConfirm(step workflow.Step, binary, commandLine string) (string, string, bool) {
	baseBin := filepath.Base(binary)
	for _, b := range g.cfg.AlwaysConfirmBinaries {
		if b == binary || b == baseBin {
			return "safety.confirm.policy_binary", fmt.Sprintf("binary %q is configured as always-confirm", baseBin), true
		}
	}
	switch step.Kind {
	case "run_command":
		switch baseBin {
		case "rm", "mv", "chmod", "chown", "kill", "pkill", "launchctl", "defaults":
			return "safety.confirm.mutating_binary", fmt.Sprintf("binary %q requires explicit human confirmation", baseBin), true
		}
		lower := strings.ToLower(commandLine)
		for _, pat := range []string{"git push", "git reset --hard", "git clean -f", " -x post", " -x put", " -x delete", " -x patch", "--request post", "--request delete"} {
			if strings.Contains(lower, pat) {
				return "safety.confirm.mutating_command", fmt.Sprintf("command pattern %q requires explicit human confirmation", strings.TrimSpace(pat)), true
			}
		}
		if !readOnlyCommand(commandLine) && !argvPatternAllowed(commandLine, g.cfg.ReadOnlyCommands) {
			return "safety.confirm.not_known_read_only", fmt.Sprintf("binary %q is not known to only read, so this command requires explicit human confirmation", baseBin), true
		}
	case "run_applescript":
		if scriptLanguage(step) != "applescript" {
			// JavaScript can spell any name at run time, so a list of names to
			// refuse says little about what one of these does.
			return "safety.confirm.jxa", "JavaScript for Automation requires explicit human confirmation", true
		}
		lower := appleScriptWords(strings.ToLower(step.ScriptText))
		for _, pat := range []string{"keystroke", "click ", "set value", "delete ", "quit"} {
			if strings.Contains(lower, pat) {
				return "safety.confirm.applescript_mutation", fmt.Sprintf("AppleScript action %q requires explicit human confirmation", strings.TrimSpace(pat)), true
			}
		}
		return "safety.confirm.applescript", "AppleScript requires explicit human confirmation: nothing here can tell that it only reads", true
	case "run_browser_script":
		lower := strings.ToLower(step.ScriptText)
		for _, pat := range []string{".submit(", "localstorage.setitem", "sessionstorage.setitem", "location.href", "method: 'post'", "method: \"post\"", "method: 'delete'", "method: \"delete\""} {
			if strings.Contains(lower, pat) {
				return "safety.confirm.browser_mutation", fmt.Sprintf("browser script mutation %q requires explicit human confirmation", pat), true
			}
		}
		return "safety.confirm.browser_script", "a browser script requires explicit human confirmation: nothing here can tell that it only reads", true
	}
	return "", "", false
}

// readOnlyPrograms write nothing and start no other program, whatever their
// arguments. Programs that do either under some option (find, sort, git, curl,
// date, env with a command) are not here; a host lists the uses it has reviewed in
// ScriptPolicyConfig.ReadOnlyCommands.
var readOnlyPrograms = []string{
	"basename", "cat", "cksum", "cmp", "cut", "dirname", "echo", "expr", "false", "grep", "head", "id",
	"ls", "printenv", "printf", "pwd", "readlink", "realpath", "sha256sum", "shasum", "sleep", "stat",
	"tail", "test", "tr", "true", "uname", "wc", "whoami",
}

// readOnlyCommand reports whether line, one shellLine spelled, is a bare name on
// readOnlyPrograms, or env or date with no arguments. A full path names one file
// and says nothing about what is in it.
func readOnlyCommand(line string) bool {
	name, _, args := strings.Cut(strings.TrimSpace(line), " ")
	if !args && (name == "env" || name == "date") {
		return true
	}
	return slices.Contains(readOnlyPrograms, name)
}

func stage3RiskScore(step workflow.Step, binary, commandLine string) (int, []string) {
	score := 0
	var factors []string
	if step.Effect == "change" {
		score += 35
		factors = append(factors, "effect=change")
	}
	switch step.Kind {
	case "run_command":
		if strings.Contains(commandLine, "&&") || strings.Contains(commandLine, "||") || strings.Contains(commandLine, ";") {
			score += 25
			factors = append(factors, "chained_operators")
		}
		if strings.Contains(commandLine, "|") {
			score += 15
			factors = append(factors, "pipeline")
		}
		if strings.Contains(commandLine, ">") {
			score += 20
			factors = append(factors, "redirection")
		}
		baseBin := filepath.Base(binary)
		if baseBin == "curl" || baseBin == "wget" || baseBin == "ssh" || baseBin == "scp" {
			score += 25
			factors = append(factors, "network_tool")
		}
	case "run_applescript":
		score += 15
		factors = append(factors, "applescript_host_bridge")
		if len(step.ScriptText) > 2048 {
			score += 15
			factors = append(factors, "large_script")
		}
	case "run_browser_script":
		score += 15
		factors = append(factors, "browser_script_injection")
		if len(step.ScriptText) > 2048 {
			score += 15
			factors = append(factors, "large_script")
		}
	}
	if len(step.EnvKeys) > 0 {
		score += 5
		factors = append(factors, "custom_env_keys")
	}
	return score, factors
}
