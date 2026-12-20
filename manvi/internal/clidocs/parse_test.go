package clidocs

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseArgsValidation(t *testing.T) {
	mustSpec := func(t *testing.T, name string) CommandSpec {
		t.Helper()
		spec, ok := LookupCommand(name)
		if !ok {
			t.Fatalf("command %q not found", name)
		}
		return spec
	}

	t.Run("valid invocations", func(t *testing.T) {
		cases := []struct {
			cmd     string
			args    []string
			wantSub string
			wantPos []string
			wantB   map[string]bool
			wantS   map[string]string
		}{
			{cmd: "doctor", args: nil},
			{cmd: "gusset-check", args: nil},
			{cmd: "providers", args: nil},
			{cmd: "agents", args: nil},
			{cmd: "tiers", args: nil},
			{cmd: "watch", args: nil},
			{cmd: "watch", args: []string{"--json"}, wantB: map[string]bool{"json": true}},
			{cmd: "flags", args: nil},
			{cmd: "flags", args: []string{"--all"}, wantB: map[string]bool{"all": true}},
			{cmd: "flags", args: []string{"set", "policy.file.mode", "off"}, wantSub: "set", wantPos: []string{"policy.file.mode", "off"}},
			{cmd: "map", args: nil},
			{cmd: "map", args: []string{"status"}, wantSub: "status"},
			{cmd: "map", args: []string{"build"}, wantSub: "build"},
			{cmd: "map", args: []string{"rebuild"}, wantSub: "rebuild"},
			{cmd: "lease", args: []string{"list"}, wantSub: "list"},
			{cmd: "lease", args: []string{"acquire", "T-1", "alice"}, wantSub: "acquire", wantPos: []string{"T-1", "alice"}},
			{cmd: "lease", args: []string{"acquire", "--ttl", "5m", "T-1", "alice"}, wantSub: "acquire", wantPos: []string{"T-1", "alice"}, wantS: map[string]string{"ttl": "5m"}},
			{cmd: "lease", args: []string{"acquire", "T-1", "alice", "--ttl=5m"}, wantSub: "acquire", wantPos: []string{"T-1", "alice"}, wantS: map[string]string{"ttl": "5m"}},
			{cmd: "lease", args: []string{"acquire", "--ttl", "5m", "--", "-T1", "-alice"}, wantSub: "acquire", wantPos: []string{"-T1", "-alice"}, wantS: map[string]string{"ttl": "5m"}},
			{cmd: "lease", args: []string{"release", "T-1", "tok"}, wantSub: "release", wantPos: []string{"T-1", "tok"}},
			{cmd: "probe", args: []string{"anthropic"}, wantPos: []string{"anthropic"}},
			{cmd: "probe", args: []string{"--model", "foo", "anthropic"}, wantPos: []string{"anthropic"}, wantS: map[string]string{"model": "foo"}},
			{cmd: "probe", args: []string{"anthropic", "--model", "foo", "--effort", "low"}, wantPos: []string{"anthropic"}, wantS: map[string]string{"model": "foo", "effort": "low"}},
			{cmd: "probe", args: []string{"--model=foo", "--effort=high", "anthropic"}, wantPos: []string{"anthropic"}, wantS: map[string]string{"model": "foo", "effort": "high"}},
			{cmd: "probe", args: []string{"--", "-not-a-provider"}, wantPos: []string{"-not-a-provider"}},
			{cmd: "check", args: []string{"--task", "T-1", "--", "-dash.env"}, wantPos: []string{"-dash.env"}, wantS: map[string]string{"task": "T-1"}},
		}

		for _, tc := range cases {
			spec := mustSpec(t, tc.cmd)
			got, err := ParseArgs(spec, tc.args)
			if err != nil {
				t.Errorf("ParseArgs(%s, %q) unexpected error: %v", tc.cmd, tc.args, err)
				continue
			}
			if got.Subcommand != tc.wantSub {
				t.Errorf("ParseArgs(%s, %q).Subcommand = %q, want %q", tc.cmd, tc.args, got.Subcommand, tc.wantSub)
			}
			if !reflect.DeepEqual(got.Positional, tc.wantPos) {
				t.Errorf("ParseArgs(%s, %q).Positional = %q, want %q", tc.cmd, tc.args, got.Positional, tc.wantPos)
			}
			for k, v := range tc.wantB {
				if got.Bool(k) != v {
					t.Errorf("ParseArgs(%s, %q).Bool(%q) = %v, want %v", tc.cmd, tc.args, k, got.Bool(k), v)
				}
			}
			for k, v := range tc.wantS {
				if got.String(k) != v {
					t.Errorf("ParseArgs(%s, %q).String(%q) = %q, want %q", tc.cmd, tc.args, k, got.String(k), v)
				}
			}
		}
	})

	t.Run("invalid invocations", func(t *testing.T) {
		cases := []struct {
			cmd     string
			args    []string
			wantErr string
		}{
			{cmd: "doctor", args: []string{"--json"}, wantErr: `unknown flag "--json" (see: manvi doctor --help)`},
			{cmd: "doctor", args: []string{"extra"}, wantErr: `unexpected argument "extra" (see: manvi doctor --help)`},
			{cmd: "doctor", args: []string{"--", "--json"}, wantErr: `unexpected argument "--json" (see: manvi doctor --help)`},
			{cmd: "watch", args: []string{"--json=true"}, wantErr: `flag --json does not take a value (see: manvi watch --help)`},
			{cmd: "watch", args: []string{"--bogus"}, wantErr: `unknown flag "--bogus" (see: manvi watch --help)`},
			{cmd: "flags", args: []string{"--json"}, wantErr: `unknown flag "--json" (see: manvi flags --help)`},
			{cmd: "flags", args: []string{"set", "--json"}, wantErr: `unknown flag "--json" (see: manvi flags --help)`},
			{cmd: "flags", args: []string{"bogus"}, wantErr: `unknown flags subcommand "bogus"`},
			{cmd: "map", args: []string{"status", "--json"}, wantErr: `unknown flag "--json" (see: manvi map --help)`},
			{cmd: "map", args: []string{"build", "extra"}, wantErr: `unexpected argument "extra" (see: manvi map --help)`},
			{cmd: "map", args: []string{"bogus"}, wantErr: `unknown map subcommand "bogus"`},
			{cmd: "lease", args: nil, wantErr: `lease needs a subcommand: list, acquire, release (see: manvi lease --help)`},
			{cmd: "lease", args: []string{"--json"}, wantErr: `unknown flag "--json" (see: manvi lease --help)`},
			{cmd: "lease", args: []string{"list", "--json"}, wantErr: `unknown flag "--json" (see: manvi lease --help)`},
			{cmd: "lease", args: []string{"acquire", "T-1"}, wantErr: `usage: manvi lease acquire TASK OWNER [--ttl 15m] (see: manvi lease --help)`},
			{cmd: "lease", args: []string{"acquire", "T-1", "alice", "--ttl"}, wantErr: `flag --ttl requires a value (see: manvi lease --help)`},
			{cmd: "lease", args: []string{"acquire", "--ttl", "--", "T-1", "alice"}, wantErr: `flag --ttl requires a value (see: manvi lease --help)`},
			{cmd: "lease", args: []string{"acquire", "T-1", "alice", "extra"}, wantErr: "unexpected argument \"extra\"\nusage: manvi lease acquire TASK OWNER [--ttl 15m] (see: manvi lease --help)"},
			{cmd: "lease", args: []string{"release", "T-1", "tok", "extra"}, wantErr: "unexpected argument \"extra\"\nusage: manvi lease release TASK TOKEN (see: manvi lease --help)"},
			{cmd: "probe", args: nil, wantErr: `usage: manvi probe PROVIDER [--model NAME] [--effort LEVEL] (see: manvi probe --help)`},
			{cmd: "probe", args: []string{"anthropic", "--modle", "foo"}, wantErr: `unknown flag "--modle" (see: manvi probe --help)`},
			{cmd: "probe", args: []string{"anthropic", "--model"}, wantErr: `flag --model requires a value (see: manvi probe --help)`},
			{cmd: "probe", args: []string{"anthropic", "extra"}, wantErr: "unexpected argument \"extra\"\nusage: manvi probe PROVIDER [--model NAME] [--effort LEVEL] (see: manvi probe --help)"},
		}

		for _, tc := range cases {
			spec := mustSpec(t, tc.cmd)
			_, err := ParseArgs(spec, tc.args)
			if err == nil {
				t.Errorf("ParseArgs(%s, %q) succeeded, want error containing %q", tc.cmd, tc.args, tc.wantErr)
				continue
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("ParseArgs(%s, %q) error = %q, want substring %q", tc.cmd, tc.args, err.Error(), tc.wantErr)
			}
		}
	})
}
