package serve

import (
	"io"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestServerCheckCommandEnforcesHardRulesUnderPostureHost(t *testing.T) {
	root := t.TempDir()
	srv := New(io.Discard, Options{
		Posture:   PostureHost,
		HardRules: true,
	})

	cases := []struct {
		name     string
		params   CommandCheckParams
		wantDeny bool
		wantHard bool
	}{
		{
			name: "allowlisted_command_passes",
			params: CommandCheckParams{
				Command:          "git status --short",
				AllowedCommands:  []string{"git status *"},
				EnforceAllowlist: true,
				Root:             root,
				SecretGate:       &SecretGateReport{Status: "clean", Gate: "script", Engine: "jarvis"},
			},
			wantDeny: false,
		},
		{
			name: "unlisted_binary_denied_when_enforce_allowlist",
			params: CommandCheckParams{
				Command:          "python3 -c 'print(1)'",
				AllowedCommands:  []string{"git status *"},
				EnforceAllowlist: true,
				Root:             root,
				SecretGate:       &SecretGateReport{Status: "clean"},
			},
			wantDeny: true,
		},
		{
			name: "unreadable_shell_syntax_is_hard_deny_never_demoted",
			params: CommandCheckParams{
				Command:          "echo $(unclosed",
				AllowedCommands:  []string{"echo *"},
				EnforceAllowlist: false,
				Root:             root,
			},
			wantDeny: true,
			wantHard: true,
		},
		{
			name: "shell_substitution_denied_with_enforce_allowlist",
			params: CommandCheckParams{
				Command:          "echo $(whoami)",
				AllowedCommands:  []string{"echo *"},
				EnforceAllowlist: true,
				Root:             root,
			},
			wantDeny: true,
		},
		{
			name: "credential_redirect_env_is_hard_deny_never_demoted",
			params: CommandCheckParams{
				Command:          "echo foo > .env",
				AllowedCommands:  []string{"echo *"},
				EnforceAllowlist: true,
				Root:             root,
			},
			wantDeny: true,
			wantHard: true,
		},
		{
			name: "remote_pr_mutation_is_hard_deny_never_demoted",
			params: CommandCheckParams{
				Command:          "gh pr merge 42 --squash",
				AllowedCommands:  []string{"git status *"},
				EnforceAllowlist: false,
				Root:             root,
			},
			wantDeny: true,
			wantHard: true,
		},
		{
			name: "secret_gate_blocked_is_hard_deny",
			params: CommandCheckParams{
				Command:          "git status",
				AllowedCommands:  []string{"git status *"},
				EnforceAllowlist: true,
				Root:             root,
				SecretGate:       &SecretGateReport{Status: "blocked", Gate: "script", Engine: "jarvis", HitsTotal: 1},
			},
			wantDeny: true,
			wantHard: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := srv.CheckCommand(tc.params)
			if err != nil {
				t.Fatalf("CheckCommand returned error: %+v", err)
			}
			if tc.wantDeny && !d.Blocked() {
				t.Fatalf("expected deny, got %+v", d)
			}
			if !tc.wantDeny && d.Blocked() {
				t.Fatalf("expected allow, got %+v", d)
			}
			if tc.wantHard && d.Severity != policy.Hard {
				t.Fatalf("expected Hard severity (never demoted under PostureHost), got %+v", d)
			}
			if tc.wantHard && d.Demoted != "" {
				t.Fatalf("hard denial was demoted under PostureHost: %+v", d)
			}
		})
	}
}
