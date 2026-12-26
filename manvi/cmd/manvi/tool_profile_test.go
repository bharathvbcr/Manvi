package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestResolveToolProfileDefaultsAndAliases(t *testing.T) {
	t.Run("defaults to minimal for frontier and local", func(t *testing.T) {
		reg := registryWith(t, nil)
		if got := resolveToolProfile(reg, "anthropic"); got != tools.ProfileMinimal {
			t.Errorf("anthropic default profile = %q, want %q", got, tools.ProfileMinimal)
		}
		// The registered and documented default of llm.local.tool_surface is dynamic.
		if got := resolveToolProfile(reg, local.Name); got != tools.ProfileMinimal {
			t.Errorf("local default profile = %q, want %q", got, tools.ProfileMinimal)
		}
	})

	t.Run("explicit harness.tool_profile takes precedence", func(t *testing.T) {
		for _, want := range []tools.Profile{tools.ProfileMinimal, tools.ProfileStandard, tools.ProfileFull} {
			reg := registryWith(t, map[string]string{
				toolProfileKey:  string(want),
				dynamicToolsKey: "true",
			})
			if got := resolveToolProfile(reg, "anthropic"); got != want {
				t.Errorf("tool_profile=%q: got %q", want, got)
			}
			if got := resolveToolProfile(reg, local.Name); got != want {
				t.Errorf("local tool_profile=%q: got %q", want, got)
			}
		}
	})

	t.Run("backward-compatible harness.dynamic_tools alias", func(t *testing.T) {
		regOff := registryWith(t, map[string]string{dynamicToolsKey: "false"})
		if got := resolveToolProfile(regOff, "anthropic"); got != tools.ProfileFull {
			t.Errorf("dynamic_tools=false: got %q, want full", got)
		}
		regOn := registryWith(t, map[string]string{dynamicToolsKey: "true"})
		if got := resolveToolProfile(regOn, "anthropic"); got != tools.ProfileMinimal {
			t.Errorf("dynamic_tools=true: got %q, want minimal", got)
		}
		if got := resolveToolProfile(regOn, local.Name); got != tools.ProfileMinimal {
			t.Errorf("local dynamic_tools=true: got %q, want minimal", got)
		}
	})

	t.Run("backward-compatible llm.local.dynamic_tools alias applies to local only", func(t *testing.T) {
		regOn := registryWith(t, map[string]string{flags.LLMLocalDynamicTools: "true"})
		if got := resolveToolProfile(regOn, local.Name); got != tools.ProfileMinimal {
			t.Errorf("local with llm.local.dynamic_tools=true: got %q, want minimal", got)
		}
		if got := resolveToolProfile(regOn, "anthropic"); got != tools.ProfileMinimal {
			t.Errorf("anthropic with llm.local.dynamic_tools=true: got %q, want minimal", got)
		}
		regOff := registryWith(t, map[string]string{flags.LLMLocalDynamicTools: "false"})
		if got := resolveToolProfile(regOff, local.Name); got != tools.ProfileFull {
			t.Errorf("local with llm.local.dynamic_tools=false: got %q, want full", got)
		}
		if got := resolveToolProfile(regOff, "anthropic"); got != tools.ProfileMinimal {
			t.Errorf("anthropic with llm.local.dynamic_tools=false: got %q, want minimal", got)
		}
	})
}

func TestToolProfileAndIdleTurnsAreRefusedFromRepoConfig(t *testing.T) {
	for _, key := range []string{toolProfileKey, toolIdleTurnsKey} {
		t.Run(key, func(t *testing.T) {
			isolatedUserConfig(t)
			if !isToolOfferingKey(key) {
				t.Fatalf("%q is not classified as an operator-only tool offering key", key)
			}
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			val := "full"
			if key == toolIdleTurnsKey {
				val = "0"
			}
			if err := os.WriteFile(cfgPath, []byte(key+": "+val+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := newRegistry(cfgPath); err == nil || !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), key) {
				t.Fatalf("newRegistry(%s) = %v, want operator-scope refusal naming %q", key, err, key)
			}
		})
	}
}

func TestSessionLogPersistsAndReplaysToolActivations(t *testing.T) {
	reg := registryWith(t, map[string]string{toolIdleTurnsKey: "3"})
	_, pipe1, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Fatalf("nativeToolsWith: %v", err)
	}
	log1 := session.NewLog()
	pipe1.SyncToolProfile(tools.ProfileMinimal)
	attachToolActivationLogger(log1, pipe1)

	// Turn 1: activate git group.
	if _, err := log1.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	pipe1.SetTurn(log1.Turn())
	if _, err := pipe1.Activate(tools.GroupGit); err != nil {
		t.Fatalf("Activate(git): %v", err)
	}
	if _, err := log1.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}

	// Persist to disk and reload in a fresh session/pipeline.
	store := sessiontest.NewStore(t, t.TempDir())
	id, err := session.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(id, log1); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	_, pipe2, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Fatalf("nativeToolsWith (resumed): %v", err)
	}
	pipe2.SyncToolProfile(tools.ProfileMinimal)
	replayToolActivations(loaded, pipe2)
	attachToolActivationLogger(loaded, pipe2)

	var activeNames []string
	for _, s := range pipe2.ActiveSchemas() {
		activeNames = append(activeNames, s.Name)
	}
	if !slices.Contains(activeNames, "devcouncil_git_status") {
		t.Fatalf("resumed session did not restore devcouncil_git_status: %v", activeNames)
	}

	// Advance 3 unused turns (turns 2, 3, 4); before turn 5 git group should be evicted.
	for range 3 {
		if _, err := loaded.Append(session.TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := loaded.Append(session.TurnEnd, nil); err != nil {
			t.Fatal(err)
		}
	}
	prepareSessionTools(reg, loaded, pipe2, "anthropic")
	activeNames = nil
	for _, s := range pipe2.ActiveSchemas() {
		activeNames = append(activeNames, s.Name)
	}
	if slices.Contains(activeNames, "devcouncil_git_status") {
		t.Fatalf("idle git group was not evicted before turn 5: %v", activeNames)
	}
}

func TestLegacySessionLogWithoutToolEventsResumesCleanly(t *testing.T) {
	reg := registryWith(t, nil)
	log := session.NewLog()
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}

	_, pipe, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe.SyncToolProfile(tools.ProfileMinimal)
	replayToolActivations(log, pipe)

	var activeNames []string
	for _, s := range pipe.ActiveSchemas() {
		activeNames = append(activeNames, s.Name)
	}
	if !slices.Contains(activeNames, tools.SearchToolName) || !slices.Contains(activeNames, tools.ActivateToolName) {
		t.Fatalf("legacy resume missing discovery tools: %v", activeNames)
	}
	if slices.Contains(activeNames, "devcouncil_git_status") {
		t.Fatalf("legacy resume unexpectedly activated extended git tool: %v", activeNames)
	}
}

func TestTUIPrepareTurnPreservesActiveToolsAcrossTurns(t *testing.T) {
	reg := registryWith(t, map[string]string{toolIdleTurnsKey: "5"})
	s, err := newSessionState(context.Background(), reg, "S1", "deadbeef", nil)
	if err != nil {
		t.Fatalf("newSessionState: %v", err)
	}
	host := &harnessHost{reg: reg, sessions: map[string]*tuiSession{"S1": s}}
	at := attached{
		provider: &stubProvider{name: "anthropic"},
		model:    "claude-sonnet-4-6",
	}

	// Turn 1 prepareTurn projects a dynamic turn registry on the minimal profile;
	// the base pipeline stays the static template (see turnRegistry).
	if _, _, _, _, err := host.prepareTurn(context.Background(), s, "S1", at); err != nil {
		t.Fatalf("turn 1 prepareTurn: %v", err)
	}
	if _, err := s.log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	turnRegistry(s).SetTurn(s.log.Turn())
	if _, err := turnRegistry(s).Activate(tools.GroupGit); err != nil {
		t.Fatalf("Activate(git): %v", err)
	}
	if _, err := s.log.Append(session.TurnEnd, nil); err != nil {
		t.Fatal(err)
	}

	// Turn 2 prepareTurn must preserve the activated git group instead of wiping it.
	if _, _, _, _, err := host.prepareTurn(context.Background(), s, "S1", at); err != nil {
		t.Fatalf("turn 2 prepareTurn: %v", err)
	}
	var names []string
	for _, sc := range turnRegistry(s).ActiveSchemas() {
		names = append(names, sc.Name)
	}
	if !slices.Contains(names, "devcouncil_git_status") {
		t.Fatalf("turn 2 prepareTurn wiped activated git tools: %v", names)
	}

	// Mid-session switch to full profile disables dynamic mode and removes discovery tools.
	if err := reg.Set(flags.Human, toolProfileKey, string(tools.ProfileFull)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := host.prepareTurn(context.Background(), s, "S1", at); err != nil {
		t.Fatalf("full profile prepareTurn: %v", err)
	}
	if turnRegistry(s).IsDynamic() {
		t.Fatal("switching to full profile mid-session left dynamic mode on")
	}
	names = nil
	for _, sc := range turnRegistry(s).ActiveSchemas() {
		names = append(names, sc.Name)
	}
	if slices.Contains(names, tools.SearchToolName) || slices.Contains(names, tools.ActivateToolName) {
		t.Fatalf("full profile still offered discovery tools: %v", names)
	}
}

// An unset llm.local.tool_surface gives way to the deprecated keys only where the
// operator set one that asks for something.
func TestDeprecatedLocalKeysStillDecideWithoutAToolSurface(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		want       tools.Profile
		coreOnly   bool
	}{
		{flags.LLMLocalDynamicTools, "false", tools.ProfileFull, false},
		{flags.LLMLocalDynamicTools, "true", tools.ProfileMinimal, false},
		{flags.LLMLocalCoreToolsOnly, "true", tools.ProfileFull, true},
		{flags.LLMLocalCoreToolsOnly, "false", tools.ProfileMinimal, false},
	} {
		reg := registryWith(t, map[string]string{tc.key: tc.value})
		if got := resolveToolProfile(reg, local.Name); got != tc.want || coreToolsOnly(reg, local.Name) != tc.coreOnly {
			t.Errorf("%s=%s: profile %q, core only %v; want %q, %v", tc.key, tc.value, got, !tc.coreOnly, tc.want, tc.coreOnly)
		}
	}
}

// llm.local.tool_surface (DevCouncil 1d82b1cf) supersedes the deprecated
// llm.local.core_tools_only / llm.local.dynamic_tools pair: an explicit value
// decides the local surface, and it never reaches a hosted provider.
func TestLocalToolSurfaceDecidesTheLocalSurface(t *testing.T) {
	cases := []struct {
		surface  string
		extra    map[string]string
		profile  tools.Profile
		coreOnly bool
	}{
		{surface: flags.ToolSurfaceFull, profile: tools.ProfileFull, coreOnly: false},
		{surface: flags.ToolSurfaceDynamic, profile: tools.ProfileMinimal, coreOnly: false},
		{surface: flags.ToolSurfaceCoreOnly, profile: tools.ProfileFull, coreOnly: true},
		// The explicit new key wins over the deprecated booleans in both directions.
		{surface: flags.ToolSurfaceFull, extra: map[string]string{flags.LLMLocalCoreToolsOnly: "true", flags.LLMLocalDynamicTools: "true"}, profile: tools.ProfileFull, coreOnly: false},
		{surface: flags.ToolSurfaceDynamic, extra: map[string]string{flags.LLMLocalCoreToolsOnly: "true", flags.LLMLocalDynamicTools: "false"}, profile: tools.ProfileMinimal, coreOnly: false},
		{surface: flags.ToolSurfaceCoreOnly, extra: map[string]string{flags.LLMLocalCoreToolsOnly: "false", flags.LLMLocalDynamicTools: "true"}, profile: tools.ProfileFull, coreOnly: true},
	}
	for _, tc := range cases {
		vals := map[string]string{flags.LLMLocalToolSurface: tc.surface}
		for k, v := range tc.extra {
			vals[k] = v
		}
		reg := registryWith(t, vals)
		if got := resolveToolProfile(reg, local.Name); got != tc.profile {
			t.Errorf("local tool_surface=%s %v: profile %q, want %q", tc.surface, tc.extra, got, tc.profile)
		}
		if got := coreToolsOnly(reg, local.Name); got != tc.coreOnly {
			t.Errorf("local tool_surface=%s %v: coreToolsOnly %v, want %v", tc.surface, tc.extra, got, tc.coreOnly)
		}
		wantDynamic := !tc.coreOnly && tc.profile.IsDynamic()
		if got := dynamicToolsEnabled(reg, local.Name); got != wantDynamic {
			t.Errorf("local tool_surface=%s %v: dynamicToolsEnabled %v, want %v", tc.surface, tc.extra, got, wantDynamic)
		}
		if coreToolsOnly(reg, "anthropic") {
			t.Errorf("tool_surface=%s reached a hosted provider's coreToolsOnly", tc.surface)
		}
		if got := resolveToolProfile(reg, "anthropic"); got != tools.ProfileMinimal {
			t.Errorf("tool_surface=%s changed a hosted provider's profile to %q", tc.surface, got)
		}
	}

	// Backward compatibility: when llm.local.tool_surface is left at its
	// shipped default, the deprecated boolean flags still govern local runs.
	t.Run("default tool_surface preserves deprecated boolean fallback", func(t *testing.T) {
		regCore := registryWith(t, map[string]string{flags.LLMLocalCoreToolsOnly: "true"})
		if !coreToolsOnly(regCore, local.Name) {
			t.Error("deprecated llm.local.core_tools_only=true did not enable coreToolsOnly when tool_surface is default")
		}
		if dynamicToolsEnabled(regCore, local.Name) {
			t.Error("deprecated llm.local.core_tools_only=true left dynamicToolsEnabled=true")
		}

		regDyn := registryWith(t, map[string]string{flags.LLMLocalDynamicTools: "true"})
		if coreToolsOnly(regDyn, local.Name) {
			t.Error("deprecated llm.local.dynamic_tools=true enabled coreToolsOnly")
		}
		if !dynamicToolsEnabled(regDyn, local.Name) {
			t.Error("deprecated llm.local.dynamic_tools=true did not enable dynamicToolsEnabled when tool_surface is default")
		}
	})
}
