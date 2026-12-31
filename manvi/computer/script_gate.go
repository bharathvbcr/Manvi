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
			reason:  "piping remote downloads into a shell interpreter is denied",
			pattern: regexp.MustCompile(`(?i)\b(curl|wget)\b[^|]*\|\s*(sh|bash|zsh|dash|ksh|python3?|node)\b`),
		},
		{
			rule:   "script.injection.destructive_rm",
			reason: "destructive recursive delete on root or home is denied",
			// The first two do not match a bare "/": no word boundary follows it.
			pattern: regexp.MustCompile(`(?i)\brm\b[^;&|\n]*\s(-[a-z]*r|--recursive\b)[^;&|\n]*\s["']?(/|~|\$HOME|\$\{HOME\})["']?/?\*?(\s|[;&|]|$)|\brm\s+-[a-z]*r[a-z]*f[a-z]*\s+(/|~|\$HOME)\b|\brm\s+-[a-z]*f[a-z]*r[a-z]*\s+(/|~|\$HOME)\b`),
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
			pattern: regexp.MustCompile(`(?i)(^|[/\\\s"'])(\.local|\.devcouncil|\.ssh|\.aws|\.gnupg|\.kube|\.netrc|\.git-credentials|/etc/shadow)(/|\\|\s|"|'|$)`),
		},
		{
			rule:    "script.injection.eval_exec",
			reason:  "dynamic shell eval/exec indirection is denied",
			pattern: regexp.MustCompile(`(?i)(^|[;&|\s])(eval|source)\s+`),
		},
	}
})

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

	denyRules := hardInjectionDenyRules()
	if action.WorkingDir != nil {
		for _, deny := range denyRules {
			if deny.rule == "script.injection.sensitive_state" && deny.pattern.MatchString(*action.WorkingDir) {
				return ScriptGateResult{Allowed: false, Rule: deny.rule, Reason: deny.reason}
			}
		}
	}

	for _, deny := range denyRules {
		if deny.pattern.MatchString(commandLine) {
			return ScriptGateResult{Allowed: false, Rule: deny.rule, Reason: deny.reason}
		}
	}

	// Browser scripts are JS expressions evaluated against an origin, not POSIX
	// shell command lines; hard injection rules above still apply.
	if action.Kind == "eval_browser_script" {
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
