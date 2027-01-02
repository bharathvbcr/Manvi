package clidocs

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

func TestPreparesRepositoryMatchesCommandSpecs(t *testing.T) {
	isTUI := func(arg string) bool {
		return arg == "--prompt" || arg == "-p"
	}
	helpReq := func(args []string) bool {
		for _, a := range args {
			if a == "--" {
				return false
			}
			if a == "-h" || a == "--help" {
				return true
			}
		}
		return false
	}

	cases := []struct {
		args []string
		want bool
	}{
		{nil, true},
		{[]string{"--prompt", "hi"}, true},
		{[]string{"--prompt", "hi", "--help"}, false},
		{[]string{"--prompt", "hi", "-h"}, false},
		{[]string{"-p", "hi", "-h"}, false},
		{[]string{"--prompt", "hi", "--", "--help"}, true},
		{[]string{"tui"}, true},
		{[]string{"run", "-p", "hi"}, true},
		{[]string{"acp"}, true},
		{[]string{"watch"}, true},
		{[]string{"reflect", "--session", "s1"}, true},
		{[]string{"tool"}, false},
		{[]string{"tool", "devcouncil_read_file"}, true},
		{[]string{"allow"}, false},
		{[]string{"allow", "foo.go", "--reason", "ok"}, true},
		{[]string{"lease"}, false},
		{[]string{"lease", "list"}, true},
		{[]string{"lease", "acquire", "T1", "alice"}, true},
		{[]string{"lease", "release", "T1", "tok"}, true},
		{[]string{"lease", "unknown"}, false},
		{[]string{"map"}, false},
		{[]string{"map", "build"}, true},
		{[]string{"map", "rebuild"}, true},
		{[]string{"map", "status"}, false},
		{[]string{"doctor"}, false},
		{[]string{"gusset-check"}, false},
		{[]string{"agents"}, false},
		{[]string{"tiers"}, false},
		{[]string{"budget"}, false},
		{[]string{"use"}, false},
		{[]string{"global"}, false},
		{[]string{"serve"}, false},
		{[]string{"run", "--help"}, false},
		{[]string{"run", "--", "--help"}, true},
		{[]string{"unknown-cmd"}, false},
	}

	for _, tc := range cases {
		if got := PreparesRepository(tc.args, isTUI, helpReq); got != tc.want {
			t.Errorf("PreparesRepository(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestIsUserConfigKeyMatchesAllowlist(t *testing.T) {
	allowed := []string{
		"llm.tier.main",
		"llm.tier.lite.effort",
		"llm.tier.heavy.fallback",
		RosterKey,
		flags.LLMXAIBaseURL,
		flags.LLMGeminiBaseURL,
		flags.LLMLocalBaseURL,
		flags.LLMDefaultProvider,
		WebSearchKey,
		WebSearchMaxUsesKey,
		flags.LLMLocalModel,
		BedrockRegionKey,
		BedrockModelKey,
	}
	for _, k := range allowed {
		if !IsUserConfigKey(k) {
			t.Errorf("IsUserConfigKey(%q) = false, want true", k)
		}
	}

	denied := []string{
		flags.HarnessPosture,
		flags.PolicyFileMode,
		flags.LLMLocalToolSurface,
		HarnessSpecKey,
		CoreToolsOnlyKey,
	}
	for _, k := range denied {
		if IsUserConfigKey(k) {
			t.Errorf("IsUserConfigKey(%q) = true, want false", k)
		}
	}
}

func TestRenderCLIAndConfigDocDeterministicAndIncludesToolSurface(t *testing.T) {
	skeleton := strings.Join([]string{
		"# Header",
		"<!-- BEGIN GENERATED: cli-command-reference -->",
		"<!-- END GENERATED: cli-command-reference -->",
		"<!-- BEGIN GENERATED: headless-exit-codes -->",
		"<!-- END GENERATED: headless-exit-codes -->",
		"<!-- BEGIN GENERATED: flag-catalog -->",
		"<!-- END GENERATED: flag-catalog -->",
		"<!-- BEGIN GENERATED: user-config-allowlist -->",
		"<!-- END GENERATED: user-config-allowlist -->",
		"<!-- BEGIN GENERATED: repo-auto-preparation -->",
		"<!-- END GENERATED: repo-auto-preparation -->",
	}, "\n") + "\n"

	first, err := RenderCLIAndConfigDoc(skeleton)
	if err != nil {
		t.Fatalf("first RenderCLIAndConfigDoc: %v", err)
	}
	second, err := RenderCLIAndConfigDoc(first)
	if err != nil {
		t.Fatalf("second RenderCLIAndConfigDoc: %v", err)
	}
	if first != second {
		t.Fatal("RenderCLIAndConfigDoc is not idempotent/deterministic")
	}

	for _, want := range []string{
		"`manvi gusset-check`",
		"`llm.local.tool_surface`",
		"`MANVI_LLM_LOCAL_TOOL_SURFACE`",
		"`llm.anthropic.web_search`",
		"`llm.bedrock.region`",
		"`agents`",
		"`tiers`",
		"`budget`",
		"`use`/`global`",
		"`doctor`",
		"| `10` |",
		"| `11` |",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("rendered output missing %q", want)
		}
	}
}

func TestRenderCLIAndConfigDocErrorsOnMissingMarker(t *testing.T) {
	if _, err := RenderCLIAndConfigDoc("# empty doc\n"); err == nil {
		t.Fatal("expected error for missing marker")
	}
}

func TestSharedCLIFlagsAppearInRenderedDocs(t *testing.T) {
	skeleton := strings.Join([]string{
		"<!-- BEGIN GENERATED: cli-command-reference -->",
		"<!-- END GENERATED: cli-command-reference -->",
		"<!-- BEGIN GENERATED: headless-exit-codes -->",
		"<!-- END GENERATED: headless-exit-codes -->",
		"<!-- BEGIN GENERATED: flag-catalog -->",
		"<!-- END GENERATED: flag-catalog -->",
		"<!-- BEGIN GENERATED: user-config-allowlist -->",
		"<!-- END GENERATED: user-config-allowlist -->",
		"<!-- BEGIN GENERATED: repo-auto-preparation -->",
		"<!-- END GENERATED: repo-auto-preparation -->",
	}, "\n") + "\n"

	rendered, err := RenderCLIAndConfigDoc(skeleton)
	if err != nil {
		t.Fatalf("RenderCLIAndConfigDoc: %v", err)
	}

	for _, cmd := range Commands() {
		for _, fl := range cmd.CLIFlags {
			if !strings.Contains(rendered, fl.Flag()) {
				t.Errorf("rendered CLI docs missing flag %s for command %s", fl.Flag(), cmd.Name)
			}
			for i := range fl.Aliases {
				if !strings.Contains(rendered, fl.AliasFlag(i)) {
					t.Errorf("rendered CLI docs missing flag alias %s for command %s", fl.AliasFlag(i), cmd.Name)
				}
			}
		}
	}

	for _, want := range []string{
		"bedrock",
		"--region",
		"--cmd",
		"--task",
		"--timeout",
		"--model",
		"--effort",
		"--attach",
		"--legacy-workbench-crud",
		"--memguard-socket",
		"--host-resource-state-file",
		"--host-resource-disk-path",
		"--host-resource-poll-interval",
		"--host-resource-state-max-age",
		"--host-resource-enter-samples",
		"--host-resource-exit-samples",
		"--host-resource-pressure-elevated",
		"--host-resource-pressure-severe",
		"--host-resource-load1-per-cpu-elevated",
		"--host-resource-mem-avail-elevated-mib",
		"--host-resource-mem-avail-severe-mib",
		"--host-resource-swap-used-elevated-mib",
		"--host-resource-disk-free-elevated-gib",
		"--host-resource-disk-free-severe-gib",
		"--permission-mode",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered CLI docs missing %q", want)
		}
	}
}

func TestFormatCommandUsageSupportsPrimaryNamesAndAliases(t *testing.T) {
	if got := FormatCommandUsage("version"); !strings.Contains(got, "manvi version, --version") {
		t.Errorf("FormatCommandUsage(version) = %q", got)
	}
	if got := FormatCommandUsage("--version"); !strings.Contains(got, "manvi version, --version") {
		t.Errorf("FormatCommandUsage(--version) = %q", got)
	}
	if got := FormatCommandUsage("global"); !strings.Contains(got, "manvi use|global") {
		t.Errorf("FormatCommandUsage(global) = %q", got)
	}
	if got := FormatCommandUsage("unknown-command"); got != "" {
		t.Errorf("FormatCommandUsage(unknown-command) = %q, want empty", got)
	}
	budgetUsage := FormatCommandUsage("budget")
	for _, want := range []string{"hosted provider spend", "MANVI_BUDGET_DAILY_USD", "MANVI_BUDGET_RUN_USD"} {
		if !strings.Contains(budgetUsage, want) {
			t.Errorf("FormatCommandUsage(budget) = %q, want substring %q", budgetUsage, want)
		}
	}
	if strings.Contains(budgetUsage, "MANVI_ANTHROPIC_BUDGET_USD") {
		t.Errorf("FormatCommandUsage(budget) = %q, should not reference legacy MANVI_ANTHROPIC_BUDGET_USD", budgetUsage)
	}
}

func TestFormatCommandArgs(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"doctor", ""},
		{"flags", "[--all] | set KEY VALUE"},
		{"budget", "[reconcile]"},
		{"local", "[--resolve] [--timeout DURATION]"},
		{"use", "[cloud|local|bedrock] [--model ID] [--base-url URL] [--region REGION] [--json]"},
		{"global", "[cloud|local|bedrock] [--model ID] [--base-url URL] [--region REGION] [--json]"},
		{"check", "(PATH | --cmd COMMAND) [--task ID]"},
		{"allow", "(PATH | --cmd COMMAND) --reason TEXT [--task ID]"},
		{"tools", "[--json]"},
		{"tool", "NAME [--json ARGS]"},
		{"probe", "PROVIDER [--model NAME] [--effort LEVEL]"},
		{"reflect", "--session ID [--library NAME] [--timeout DURATION]"},
		{"logo", "[--svg]"},
		{"unknown-command", ""},
	}
	for _, tc := range cases {
		if got := FormatCommandArgs(tc.name); got != tc.want {
			t.Errorf("FormatCommandArgs(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}
