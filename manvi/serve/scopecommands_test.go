package serve

import (
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// gitpulseScope is the scope GitPulse sends, field for field: its Rust
// HostScope (src-tauri/src/harness/policy.rs) serialises all five, always.
func gitpulseScope(root string, allowed ...string) map[string]any {
	if allowed == nil {
		allowed = []string{}
	}
	return map[string]any{
		"task_id": "task-1", "planned_files": []string{"src/lib.rs"}, "forbidden_changes": []string{},
		"worktree": root, "allowed_commands": allowed,
	}
}

func rawRequest(t *testing.T, op string, params map[string]any) Request {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return Request{ID: "1", Op: op, Params: raw}
}

// A bound task's allowed_commands arrive inside the scope, because that is
// where the host keeps them. They used to be decoded into a struct with no
// field for them and dropped, so a command the task authorised came back
// command.not_allowed — refused with the allowlist enforced, demoted without.
func TestTheScopesAllowedCommandsAuthoriseACommand(t *testing.T) {
	root := t.TempDir()
	for _, enforce := range []bool{true, false} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
			"command": "cargo test --workspace", "root": root,
			"scope": gitpulseScope(root, "cargo test*"), "enforce_allowlist": enforce,
		}))[0])
		if d.Action != policy.Allow || d.Demoted != "" {
			t.Errorf("enforce=%v: a command the task authorised got action=%q rule=%q demoted=%q",
				enforce, d.Action, d.Rule, d.Demoted)
		}
		if d.TaskID != "task-1" {
			t.Errorf("enforce=%v: decision names task %q, want the scope's task-1", enforce, d.TaskID)
		}
	}
}

// The scope's allowlist is a statement of intent and widens nothing a hard
// rule refuses: those rungs run before any allowlist is consulted.
func TestTheScopesAllowedCommandsCannotLiftAHardRule(t *testing.T) {
	root := t.TempDir()
	d := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "git push --force origin main", "root": root,
		"scope": gitpulseScope(root, "git push*", "*"), "enforce_allowlist": true,
	}))[0])
	if d.Action != policy.Deny || d.Severity != policy.Hard {
		t.Fatalf("a force push was let through by a scope allowlist: action=%q severity=%q rule=%q", d.Action, d.Severity, d.Rule)
	}
}

// Both allowlists count: the top-level one a host declares for itself and the
// one its task declares.
func TestTopLevelAndScopeAllowlistsCombine(t *testing.T) {
	root := t.TempDir()
	for _, command := range []string{"go vet ./...", "cargo test"} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
			"command": command, "root": root, "allowed_commands": []string{"go vet *"},
			"scope": gitpulseScope(root, "cargo test*"), "enforce_allowlist": true,
		}))[0])
		if d.Action != policy.Allow {
			t.Errorf("%q: action=%q rule=%q, want allowed by one of the two lists", command, d.Action, d.Rule)
		}
	}
}

// The exact requests GitPulse sends decode and are answered.
func TestGitPulsesPolicyRequestsDecode(t *testing.T) {
	root := t.TempDir()
	for _, req := range []Request{
		rawRequest(t, OpPolicyCheckFile, map[string]any{"root": root, "path": "src/lib.rs", "op": "modify", "scope": gitpulseScope(root)}),
		rawRequest(t, OpPolicyCheckCommand, map[string]any{"command": "cargo build", "root": root, "scope": gitpulseScope(root), "enforce_allowlist": false}),
		rawRequest(t, OpPolicyCheckCommand, map[string]any{"command": "cargo build", "root": root, "allowed_commands": []string{"cargo *"}}),
	} {
		if resp := roundTrip(t, hostOpts(), req)[0]; !resp.OK {
			t.Errorf("%s: GitPulse's request was refused: %+v", req.Op, resp.Error)
		}
	}
}

func TestDevCouncilPostureDeniesUnscopedCommandWithNoLease(t *testing.T) {
	root := t.TempDir()
	opts := Options{HardRules: true, Posture: PostureDevCouncil}

	// Non-bootstrap command with nil scope denies with command.no_lease,
	// even if top-level allowed_commands is provided.
	for _, params := range []map[string]any{
		{"command": "ls -la", "root": root},
		{"command": "cargo test", "root": root, "allowed_commands": []string{"cargo *"}},
	} {
		d := decodeDecision(t, roundTrip(t, opts, rawRequest(t, OpPolicyCheckCommand, params))[0])
		if d.Action != policy.Deny || d.Rule != policy.RuleCommandNoLease {
			t.Errorf("params=%v: got action=%q rule=%q, want deny/%q", params, d.Action, d.Rule, policy.RuleCommandNoLease)
		}
		if d.Demoted != "" {
			t.Errorf("params=%v: DevCouncil posture must never demote: %q", params, d.Demoted)
		}
	}

	// Bootstrap commands still pass without a task lease.
	boot := decodeDecision(t, roundTrip(t, opts, rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "git status", "root": root,
	}))[0])
	if boot.Action != policy.Allow {
		t.Errorf("bootstrap git status: got action=%q rule=%q, want allow", boot.Action, boot.Rule)
	}
}

func TestHostPostureEnforcesScopedCommandAllowlistByDefault(t *testing.T) {
	root := t.TempDir()
	// Scoped request with omitted enforce_allowlist denies unlisted commands.
	denied := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "cargo build",
		"root":    root,
		"scope":   gitpulseScope(root, "cargo test*"),
	}))[0])
	if denied.Action != policy.Deny || denied.Rule != policy.RuleCommandNotAllowed {
		t.Fatalf("scoped unlisted command: got action=%q rule=%q demoted=%q, want deny/%q",
			denied.Action, denied.Rule, denied.Demoted, policy.RuleCommandNotAllowed)
	}
	if denied.Demoted != "" {
		t.Fatalf("scoped unlisted command should not be demoted: %q", denied.Demoted)
	}

	// Scoped request with explicit enforce_allowlist=false demotes command.not_allowed
	// with an explicit caller-requested demotion reason.
	demoted := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command":           "cargo build",
		"root":              root,
		"scope":             gitpulseScope(root, "cargo test*"),
		"enforce_allowlist": false,
	}))[0])
	if demoted.Action != policy.Allow || demoted.Rule != policy.RuleCommandNotAllowed {
		t.Fatalf("scoped enforce_allowlist=false: got action=%q rule=%q, want allow/%q",
			demoted.Action, demoted.Rule, policy.RuleCommandNotAllowed)
	}
	if demoted.Demoted == "" {
		t.Fatalf("scoped enforce_allowlist=false must record a non-empty demoted reason")
	}

	// Hard rules and unsafe redirects are still blocked even with enforce_allowlist=false.
	hard := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command":           "git push --force origin main",
		"root":              root,
		"scope":             gitpulseScope(root, "cargo test*"),
		"enforce_allowlist": false,
	}))[0])
	if hard.Action != policy.Deny || hard.Severity != policy.Hard || hard.Demoted != "" {
		t.Fatalf("hard rule under scoped enforce_allowlist=false: got action=%q severity=%q demoted=%q",
			hard.Action, hard.Severity, hard.Demoted)
	}

	redir := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command":           "cargo build > .env",
		"root":              root,
		"scope":             gitpulseScope(root, "cargo test*"),
		"enforce_allowlist": false,
	}))[0])
	if redir.Action != policy.Deny || redir.Rule != policy.RuleSecretPath {
		t.Fatalf("unsafe redirect under scoped enforce_allowlist=false: got action=%q rule=%q, want deny/%q",
			redir.Action, redir.Rule, policy.RuleSecretPath)
	}
}

func TestHostPostureUnscopedCommandDemotesHonestly(t *testing.T) {
	root := t.TempDir()
	// Unscoped without allowed_commands -> demotes command.no_lease.
	noLease := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "ls -la", "root": root,
	}))[0])
	if noLease.Action != policy.Allow || noLease.Rule != policy.RuleCommandNoLease || noLease.Demoted == "" {
		t.Fatalf("unscoped without allowlist: got action=%q rule=%q demoted=%q, want allow/%q with demoted reason",
			noLease.Action, noLease.Rule, noLease.Demoted, policy.RuleCommandNoLease)
	}

	// Unscoped with top-level allowed_commands -> demotes command.not_allowed for unlisted commands.
	notAllowed := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "ls -la", "root": root, "allowed_commands": []string{"cargo *"},
	}))[0])
	if notAllowed.Action != policy.Allow || notAllowed.Rule != policy.RuleCommandNotAllowed || notAllowed.Demoted == "" {
		t.Fatalf("unscoped with allowlist: got action=%q rule=%q demoted=%q, want allow/%q with demoted reason",
			notAllowed.Action, notAllowed.Rule, notAllowed.Demoted, policy.RuleCommandNotAllowed)
	}

	// Unscoped with matching top-level allowed_commands -> clean allow.
	clean := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "cargo test", "root": root, "allowed_commands": []string{"cargo *"},
	}))[0])
	if clean.Action != policy.Allow || clean.Demoted != "" {
		t.Fatalf("unscoped matching allowlist: got action=%q demoted=%q, want clean allow", clean.Action, clean.Demoted)
	}
}
