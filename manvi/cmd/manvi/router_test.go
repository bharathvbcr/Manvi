package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/prompt"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func routerRegistry(t *testing.T, settings map[string]string) *flags.Registry {
	t.Helper()
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range settings {
		if err := reg.Set(flags.Human, k, v); err != nil {
			t.Fatalf("set %s=%s: %v", k, v, err)
		}
	}
	return reg
}

func sectionNames(t *testing.T, sources []prompt.Source) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, src := range sources {
		secs, err := src.Sections()
		if err != nil {
			t.Fatalf("source %q: %v", src.Name(), err)
		}
		for _, s := range secs {
			out[s.Name] = s.Text
		}
	}
	return out
}

// The compact prompt must carry the same sections as the full one, only
// shorter.
func TestCompactPromptKeepsEverySectionTheFullOneHas(t *testing.T) {
	full := sectionNames(t, promptSources(
		routerRegistry(t, map[string]string{flags.LLMLocalGuidanceRouter: "false"}),
		PromptOptions{Provider: local.Name, TaskToolsOffered: true}))
	compact := sectionNames(t, promptSources(
		routerRegistry(t, map[string]string{flags.LLMLocalGuidanceRouter: "true"}),
		PromptOptions{Provider: local.Name, TaskToolsOffered: true}))

	for name := range full {
		if _, ok := compact[name]; !ok {
			t.Errorf("section %q is in the full prompt but missing from the compact one", name)
		}
	}
}

// Compact must actually be smaller, or the density is decorative.
func TestCompactPromptIsSmallerThanFull(t *testing.T) {
	opts := PromptOptions{Provider: local.Name, TaskToolsOffered: true}
	full, _, _ := assemblePromptReported(
		routerRegistry(t, map[string]string{flags.LLMLocalGuidanceRouter: "false"}), opts)
	compact, _, _ := assemblePromptReported(
		routerRegistry(t, map[string]string{flags.LLMLocalGuidanceRouter: "true"}), opts)

	fullTokens := prompt.EstimateTokens(full)
	compactTokens := prompt.EstimateTokens(compact)
	if compactTokens >= fullTokens {
		t.Fatalf("compact prompt is %d tokens, full is %d; compact must be smaller",
			compactTokens, fullTokens)
	}
	t.Logf("full=%d compact=%d tokens (%.0f%% saved)",
		fullTokens, compactTokens, 100*float64(fullTokens-compactTokens)/float64(fullTokens))
}

// Both densities must state the posture consistently.
func TestPostureSectionFollowsThePosture(t *testing.T) {
	for _, density := range []string{"false", "true"} {
		yolo := sectionNames(t, promptSources(
			routerRegistry(t, map[string]string{
				flags.HarnessPosture:         flags.PostureYolo,
				flags.LLMLocalGuidanceRouter: density,
			}),
			PromptOptions{Provider: local.Name, TaskToolsOffered: true}))
		if !strings.Contains(yolo["posture"], "Posture: yolo.") {
			t.Errorf("router=%s: yolo posture missing from posture section: %q", density, yolo["posture"])
		}

		strict := sectionNames(t, promptSources(
			routerRegistry(t, map[string]string{
				flags.HarnessPosture:         flags.PostureStrict,
				flags.LLMLocalGuidanceRouter: density,
			}),
			PromptOptions{Provider: local.Name, TaskToolsOffered: true}))
		if !strings.Contains(strict["posture"], "Posture: strict.") {
			t.Errorf("router=%s: strict posture missing from posture section: %q", density, strict["posture"])
		}
	}
}

// The local-only scaffolding must stay local-only. It is the largest block in
// the prompt and a frontier model does not need it.
func TestLocalOnlySectionsAreLocalOnly(t *testing.T) {
	reg := routerRegistry(t, nil)
	localSecs := sectionNames(t, promptSources(reg,
		PromptOptions{Provider: local.Name, TaskToolsOffered: true}))
	frontier := sectionNames(t, promptSources(reg,
		PromptOptions{Provider: "anthropic", TaskToolsOffered: true}))

	for _, name := range []string{"environment", "tool-contract", "working-method"} {
		if _, ok := localSecs[name]; !ok {
			t.Errorf("section %q is missing for a local provider", name)
		}
		if _, ok := frontier[name]; ok {
			t.Errorf("section %q was sent to a frontier provider that does not need it", name)
		}
	}
}

// A budget must never drop a rule. This is the property Essential exists for,
// and until the budget was wired it could not be exercised at all: the
// assembler was built with MaxTokens 0, so no section was ever a candidate.
func TestABudgetDropsGuidanceBeforeRules(t *testing.T) {
	reg := routerRegistry(t, nil)
	sources := promptSources(reg, PromptOptions{Provider: local.Name, TaskToolsOffered: true})

	// A budget far below any real prompt, so every non-essential section is a
	// candidate and only the essential ones can survive.
	text, _, _ := assembleSections(sources, 50)

	for _, must := range []string{
		"devcouncil_*",         // identity
		"Posture:",             // posture
		"blocked write",        // policy
		"devcouncil_next_task", // tasks
	} {
		if !strings.Contains(text, must) {
			t.Errorf("a starved budget dropped an essential section: %q is missing", must)
		}
	}
	// And the droppable guidance must be gone, or Essential is meaningless.
	if strings.Contains(text, "stop and say what you changed") {
		t.Error("a starved budget kept non-essential guidance; Essential is not being honoured")
	}
}

// The budget is a share of the declared window, and unbounded off local.
func TestPromptTokenBudgetTracksTheContextWindow(t *testing.T) {
	reg := routerRegistry(t, map[string]string{flags.LLMLocalContextWindow: "8192"})
	if got := promptTokenBudget(reg, local.Name); got != 8192/promptBudgetShare {
		t.Errorf("budget = %d, want %d", got, 8192/promptBudgetShare)
	}
	if got := promptTokenBudget(reg, "anthropic"); got != 0 {
		t.Errorf("budget for a frontier provider = %d, want 0 (unbounded)", got)
	}
}

// The shipped local configuration must fit its own budget with room to spare.
// A default that starts out over budget would drop guidance on every turn and
// report a fault every time.
func TestTheShippedLocalPromptFitsItsBudget(t *testing.T) {
	reg := routerRegistry(t, nil)
	opts := PromptOptions{Provider: local.Name, TaskToolsOffered: true}
	text, _, faults := assemblePromptReported(reg, opts)
	if len(faults) != 0 {
		t.Fatalf("the shipped local prompt reports faults: %v", faults)
	}
	budget := promptTokenBudget(reg, local.Name)
	if got := prompt.EstimateTokens(text); got > budget {
		t.Fatalf("the shipped local prompt is %d tokens against a %d budget", got, budget)
	}
}

// Compressing a section must not lose what it was there to say across the
// capability-gated grounding sections and essential contract sections.
func TestBothDensitiesCarryCapabilityGrounding(t *testing.T) {
	wantPhrases := []string{
		"Audit first",
		"Verify before you claim",
		"dev map",
		"current documentation",
	}
	for _, router := range []string{"false", "true"} {
		reg := routerRegistry(t, map[string]string{flags.LLMLocalGuidanceRouter: router})
		text, _, faults := assemblePromptReported(reg,
			PromptOptions{
				Provider: local.Name, TaskToolsOffered: true,
				CodeMapAvailable: true, DocLookupAvailable: true,
			})
		if len(faults) != 0 {
			t.Fatalf("router=%s: %v", router, faults)
		}
		for _, want := range wantPhrases {
			if !strings.Contains(text, want) {
				t.Errorf("router=%s: compacting dropped %q", router, want)
			}
		}
	}
}

// Dynamic loading and the prompt must agree about what an unlisted tool is.
// Telling a model that an unlisted tool does not exist, while the offered set
// is a fetchable subset, is what makes it substitute the nearest listed tool
// instead of loading the right one.
func TestDynamicToolsPromptTellsTheModelHowToLoadMore(t *testing.T) {
	reg := routerRegistry(t, nil)
	opts := PromptOptions{Provider: local.Name, TaskToolsOffered: true, DynamicTools: true}
	text, _, faults := assemblePromptReported(reg, opts)
	if len(faults) != 0 {
		t.Fatalf("%v", faults)
	}
	for _, want := range []string{"devcouncil_search_tools", "devcouncil_activate_tools", "working set"} {
		if !strings.Contains(text, want) {
			t.Errorf("dynamic prompt does not mention %q", want)
		}
	}
	if strings.Contains(text, "A tool that is not listed does not exist") {
		t.Error("the dynamic prompt still claims unlisted tools do not exist, which is false when the set can grow")
	}
}

// And with dynamic loading off, the flat rule is correct and must stay.
func TestStaticToolsPromptKeepsTheFlatRule(t *testing.T) {
	reg := routerRegistry(t, nil)
	opts := PromptOptions{Provider: local.Name, TaskToolsOffered: true, DynamicTools: false}
	text, _, _ := assemblePromptReported(reg, opts)
	if !strings.Contains(text, "A tool that is not listed does not exist") {
		t.Error("without dynamic loading the prompt must still say an unlisted tool does not exist")
	}
	if strings.Contains(text, "devcouncil_activate_tools") {
		t.Error("the prompt offers a tool-loading call that this configuration does not provide")
	}
}

// The shipped local defaults must be the optimized pair. This is the whole of
// the token claim: a default that has to be turned on is not a default.
func TestLocalDefaultsAreTheOptimizedPair(t *testing.T) {
	reg := routerRegistry(t, nil)
	if !dynamicToolsEnabled(reg, local.Name) {
		t.Error("dynamic tools are off by default for local")
	}
	if !guidanceRouterEnabled(reg, local.Name) {
		t.Error("the guidance router is off by default for local")
	}
	// And neither may leak to a frontier provider, where the prompt has never
	// been the scarce resource and the tool set is chosen for accuracy.
	if dynamicToolsEnabled(reg, "anthropic") || guidanceRouterEnabled(reg, "anthropic") {
		t.Error("a local-only optimization is enabled for a frontier provider")
	}
}

// Guidance must follow capability: a section about a tool group appears only
// when the model actually holds that group. Until ActiveGroups was populated,
// prompt.WhenGroupActive could never fire — the condition existed and no
// config ever satisfied it.
func TestGroupGuidanceFollowsTheActiveGroups(t *testing.T) {
	reg := routerRegistry(t, nil)
	// The code map is present here, because this test is about the group
	// condition and not about the capability one. Both have to hold, and
	// TestCapabilityGuidanceFollowsTheCapability is where the other half is
	// asserted: activating the nav group on a harness with no index would give
	// the model guidance for tools whose backing service is not there.
	base := PromptOptions{
		Provider: local.Name, TaskToolsOffered: true, DynamicTools: true,
		CodeMapAvailable: true, Areas: someAreas,
	}

	without := base
	without.ActiveGroups = []string{tools.GroupCore}
	text, _, faults := assemblePromptReported(reg, without)
	if len(faults) != 0 {
		t.Fatalf("%v", faults)
	}
	if strings.Contains(text, "Dev map navigation") {
		t.Error("nav guidance was sent to a model holding no nav tools")
	}
	if strings.Contains(text, "Delegating to sub-agents") {
		t.Error("sub-agent guidance was sent to a model holding no sub-agent tools")
	}

	with := base
	with.ActiveGroups = []string{tools.GroupCore, tools.GroupNav}
	text, _, faults = assemblePromptReported(reg, with)
	if len(faults) != 0 {
		t.Fatalf("%v", faults)
	}
	if !strings.Contains(text, "Dev map navigation") {
		t.Error("nav is active but its guidance is missing")
	}
	if strings.Contains(text, "Delegating to sub-agents") {
		t.Error("activating nav also pulled in sub-agent guidance")
	}
}

// The existence hint must NOT be group-gated. A model that can only learn a
// group exists after activating it would never activate it.
func TestToolDiscoveryNamesGroupsThatAreNotYetActive(t *testing.T) {
	reg := routerRegistry(t, nil)
	text, _, _ := assemblePromptReported(reg, PromptOptions{
		Provider: local.Name, TaskToolsOffered: true, DynamicTools: true,
		ActiveGroups: []string{tools.GroupCore},
	})
	for _, group := range []string{"nav", "subagent", "mcp"} {
		if !strings.Contains(text, group) {
			t.Errorf("tool discovery does not name the %q group, so the model cannot ask for it", group)
		}
	}
}
