package computer

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// ScriptGateResult captures the verdict of pre-dispatch hard injection rules
// and DevCouncil policy.CommandGate evaluation before dispatching to Rust.
type ScriptGateResult struct {
	Allowed bool
	Rule    string
	Reason  string
}

type hardDenyPattern struct {
	rule    string
	reason  string
	pattern *regexp.Regexp
}

// hardInjectionDenyRules mirrors the layered hard-deny shell-injection rules
// from freefall/src/freefall/safety/gate.py. Compiled lazily on first script
// pre-dispatch check so importing manvi/computer stays within the CLI startup
// init allocation budget.
var hardInjectionDenyRules = sync.OnceValue(func() []hardDenyPattern {
	return []hardDenyPattern{
		{
			rule:    "script.injection.command_substitution",
			reason:  "command substitution ($(...) or backticks) is denied",
			pattern: regexp.MustCompile("(?s)(\\$\\(|`|<\\(|>\\()"),
		},
		{
			rule:    "script.injection.pipe_to_shell",
			reason:  "piping output into an interpreter is denied",
			pattern: regexp.MustCompile(`(?i)\|\s*(sh|bash|zsh|dash|ksh)\b|\b(curl|wget)\b[^|]*\|\s*(python3?|node)\b`),
		},
		{
			rule:   "script.injection.destructive_rm",
			reason: "destructive recursive delete on root or home is denied",
			// The first form takes the options in any order and names only the root or
			// home itself. The second is rm -rf on any absolute path.
			pattern: regexp.MustCompile(`(?i)\brm\b[^;&|\n]*\s(-[a-z]*r|--recursive\b)[^;&|\n]*\s["']?(/|~|\$HOME|\$\{HOME\})["']?/?\*?(\s|[;&|]|$)|\brm\s+-[a-z]*(r[a-z]*f|f[a-z]*r)[a-z]*\s+["']?(/|(~|\$HOME)\b)`),
		},
		{
			rule:    "script.injection.privilege_escalation",
			reason:  "privilege escalation commands (sudo/su/doas) are denied",
			pattern: regexp.MustCompile(`(?i)(^|[;&|\s])(sudo|su|doas|pkexec)\b`),
		},
		{
			rule:    "script.injection.reverse_shell",
			reason:  "raw socket/reverse-shell redirection is denied",
			pattern: regexp.MustCompile(`(?i)(/dev/tcp/|/dev/udp/|\bnc\s+.*-e\b|\bmkfifo\b)`),
		},
		{
			rule:    "script.injection.sensitive_state",
			reason:  "access to .local, .devcouncil, or credential files is denied",
			pattern: regexp.MustCompile(`(?i)(^|[/\\\s"'])(\.local|\.devcouncil|\.ssh|\.aws|\.gnupg|\.kube|\.netrc|\.git-credentials|\.env|id_rsa|id_ed25519|authorized_keys|/etc/shadow|/etc/sudoers)(/|\\|\s|"|'|$)`),
		},
		{
			rule:   "script.injection.destructive_disk",
			reason: "formatting or writing a raw disk is denied",
			// Anything but a word may come before the name: the command can be a quoted
			// argument of a shell, as in sh -c 'dd if=...'.
			pattern: regexp.MustCompile(`(?i)(^|[^\w.-])(mkfs(\.\w+)?|dd\s+(\S+\s+)*(if|of)=)`),
		},
		{
			rule:    "script.injection.eval_exec",
			reason:  "dynamic shell eval/exec indirection is denied",
			pattern: regexp.MustCompile(`(?i)(^|[;&|\s])(eval|source)\s+`),
		},
	}
})

// denyInjection is the one list of shell text that no script may contain,
// whether the native sandbox or the host runs it.
func denyInjection(text string) (hardDenyPattern, bool) {
	for _, deny := range hardInjectionDenyRules() {
		if deny.pattern.MatchString(text) {
			return deny, true
		}
	}
	return hardDenyPattern{}, false
}

// denyBrowserScript is the same for a script that runs in a page.
func denyBrowserScript(script string) (rule, reason string, denied bool) {
	lower := strings.ToLower(script)
	if strings.Contains(lower, "document.cookie") && (strings.Contains(lower, "fetch(") || strings.Contains(lower, "sendbeacon") || strings.Contains(lower, "xmlhttprequest")) {
		return "safety.hard.cookie_exfiltration", "browser script attempts to exfiltrate document.cookie", true
	}
	if strings.Contains(lower, "eval(") || strings.Contains(lower, "new function(") {
		return "safety.hard.dynamic_eval", "dynamic eval/Function construction in browser script is forbidden", true
	}
	return "", "", false
}

// CheckScriptPreDispatch is a first check, not the boundary: the native sandbox
// is. Client.Approve, Act and HumanAct apply it without an allowlist; a caller
// with one applies it as well.
//
// It runs hard shell-injection deny rules (modeled on
// freefall's SafetyGate) and DevCouncil's policy.CommandGate before any script
// action is dispatched to the native Rust broker.
func CheckScriptPreDispatch(action Action, root string, allowedCommands []string, enforceAllowlist bool) ScriptGateResult {
	var commandLine string
	switch action.Kind {
	case "run_command":
		if len(action.Argv) == 0 {
			return ScriptGateResult{Allowed: false, Rule: "script.invalid", Reason: "run_command requires argv"}
		}
		commandLine = strings.Join(action.Argv, " ")
		// Direct argv commands must not carry shell chaining operators in args.
		for _, arg := range action.Argv {
			if strings.ContainsAny(arg, "\x00\n\r") {
				return ScriptGateResult{Allowed: false, Rule: "script.injection.control_char", Reason: "control characters in argv are denied"}
			}
		}
	case "run_script", "eval_browser_script":
		if action.Script == nil || strings.TrimSpace(*action.Script) == "" {
			return ScriptGateResult{Allowed: false, Rule: "script.invalid", Reason: action.Kind + " requires script"}
		}
		commandLine = *action.Script
	default:
		if len(action.Argv) > 0 || action.Script != nil {
			return ScriptGateResult{Allowed: false, Rule: "script.invalid", Reason: "script fields on an action that is no script"}
		}
		return ScriptGateResult{Allowed: true}
	}

	if action.WorkingDir != nil {
		for _, deny := range hardInjectionDenyRules() {
			if deny.rule == "script.injection.sensitive_state" && deny.pattern.MatchString(*action.WorkingDir) {
				return ScriptGateResult{Allowed: false, Rule: deny.rule, Reason: deny.reason}
			}
		}
	}

	if deny, denied := denyInjection(commandLine); denied {
		return ScriptGateResult{Allowed: false, Rule: deny.rule, Reason: deny.reason}
	}

	// Browser scripts are JS expressions evaluated against an origin, not POSIX
	// shell command lines; hard injection rules above still apply.
	if action.Kind == "eval_browser_script" {
		if rule, reason, denied := denyBrowserScript(commandLine); denied {
			return ScriptGateResult{Allowed: false, Rule: rule, Reason: reason}
		}
		return ScriptGateResult{Allowed: true}
	}

	gate := policy.CommandGate{Root: root}
	var task *dc.Task
	if len(allowedCommands) > 0 || enforceAllowlist {
		task = &dc.Task{
			ID:              "desktop-script-gate",
			Title:           "desktop-core sandboxed script pre-check",
			AllowedCommands: allowedCommands,
		}
	}
	decision := gate.EvaluateCommand(commandLine, task)
	if decision.Blocked() {
		// If no allowlist is enforced and the only block is missing task/allowlist,
		// allow; hard rules are always enforced.
		if !enforceAllowlist && (decision.Rule == policy.RuleCommandNoLease || decision.Rule == policy.RuleCommandNotAllowed) {
			return ScriptGateResult{Allowed: true}
		}
		return ScriptGateResult{
			Allowed: false,
			Rule:    string(decision.Rule),
			Reason:  fmt.Sprintf("policy.check.command denied: %s", decision.Reason),
		}
	}
	return ScriptGateResult{Allowed: true}
}
