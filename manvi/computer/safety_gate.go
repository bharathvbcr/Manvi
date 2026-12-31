package computer

import (
	"fmt"
	"path/filepath"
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
}

// SafetyGate evaluates a script step across four ordered stages:
//  1. Hard injection / credential / destructive deny rules (fail closed).
//  2. Always-confirm rules for state-mutating or sensitive operations.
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

func stage1HardDeny(step workflow.Step, binary, commandLine string) (string, string, bool) {
	payload := commandLine
	if step.Kind == "run_applescript" || step.Kind == "run_browser_script" {
		payload = step.Script
	}
	if strings.ContainsRune(payload, 0) {
		return "safety.hard.nul_byte", "script payload contains NUL byte", true
	}

	switch step.Kind {
	case "run_command":
		if strings.ContainsAny(commandLine, "\r\n") {
			return "safety.hard.multiline_command", "multiline command injection is forbidden", true
		}
		if deny, denied := denyInjection(commandLine); denied {
			return deny.rule, deny.reason, true
		}
		baseBin := filepath.Base(binary)
		switch baseBin {
		case "sudo", "su", "doas", "eval":
			return "safety.hard.privilege_escalation", fmt.Sprintf("binary %q is forbidden by hard deny rules", baseBin), true
		}

	case "run_applescript":
		lower := strings.ToLower(step.Script)
		if strings.Contains(lower, "do shell script") {
			return "safety.hard.applescript_shell_escape", "AppleScript 'do shell script' shell escape is forbidden; use run_command instead", true
		}
		if strings.Contains(lower, "find-generic-password") || strings.Contains(lower, "find-internet-password") {
			return "safety.hard.keychain_access", "keychain secret extraction via AppleScript is forbidden", true
		}

	case "run_browser_script":
		if rule, reason, denied := denyBrowserScript(step.Script); denied {
			return rule, reason, true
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
	case "run_applescript":
		lower := strings.ToLower(step.Script)
		for _, pat := range []string{"keystroke", "click ", "set value", "delete ", "quit"} {
			if strings.Contains(lower, pat) {
				return "safety.confirm.applescript_mutation", fmt.Sprintf("AppleScript action %q requires explicit human confirmation", strings.TrimSpace(pat)), true
			}
		}
	case "run_browser_script":
		lower := strings.ToLower(step.Script)
		for _, pat := range []string{".submit(", "localstorage.setitem", "sessionstorage.setitem", "location.href", "method: 'post'", "method: \"post\"", "method: 'delete'", "method: \"delete\""} {
			if strings.Contains(lower, pat) {
				return "safety.confirm.browser_mutation", fmt.Sprintf("browser script mutation %q requires explicit human confirmation", pat), true
			}
		}
	}
	return "", "", false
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
		if len(step.Script) > 2048 {
			score += 15
			factors = append(factors, "large_script")
		}
	case "run_browser_script":
		score += 15
		factors = append(factors, "browser_script_injection")
		if len(step.Script) > 2048 {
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
