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
