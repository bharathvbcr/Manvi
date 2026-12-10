package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
)

// The batching rule defaults to off, an operator can opt in to note or refuse,
// and a spelling the loop does not know is refused where it enters rather than
// reaching agent.NewLoop as an unknown mode.
func TestSerialLookupsFlag(t *testing.T) {
	reg := flags.New()
	if err := reg.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if got := serialLookupMode(reg); got != agent.SerialLookupsOff {
		t.Errorf("default mode = %q, want off", got)
	}
	if err := reg.LoadConfig(map[string]string{serialLookupsKey: "note"}); err != nil {
		t.Fatal(err)
	}
	if got := serialLookupMode(reg); got != agent.SerialLookupsNote {
		t.Errorf("configured mode = %q, want note", got)
	}
	if err := reg.LoadConfig(map[string]string{serialLookupsKey: "refuse"}); err != nil {
		t.Fatal(err)
	}
	if got := serialLookupMode(reg); got != agent.SerialLookupsRefuse {
		t.Errorf("configured mode = %q, want refuse", got)
	}
	bad := flags.New()
	if err := bad.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if err := bad.LoadConfig(map[string]string{serialLookupsKey: "always"}); err == nil {
		t.Error("an unknown mode was accepted")
	}
	if got := serialLookupMode(flags.New()); got != agent.SerialLookupsOff {
		t.Errorf("a registry without the key gave %q, want off", got)
	}
	if got := serialLookupMode(nil); got != agent.SerialLookupsOff {
		t.Errorf("nil registry gave %q, want off", got)
	}
}

func TestChoreographyFlagsDefaultsAndOptIn(t *testing.T) {
	reg := flags.New()
	if err := reg.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if debateToolEnabled(reg) {
		t.Error("harness.debate_tool defaulted to true, want false")
	}
	if got := checkpointBounces(reg); got != 0 {
		t.Errorf("harness.checkpoint_bounces defaulted to %d, want 0", got)
	}
	if checkpointAutoCritic(reg) {
		t.Error("harness.checkpoint_auto_critic defaulted to true, want false")
	}

	// Nil and empty registries return non-intervening defaults.
	if debateToolEnabled(nil) || debateToolEnabled(flags.New()) {
		t.Error("debateToolEnabled on nil/empty registry = true, want false")
	}
	if checkpointBounces(nil) != 0 || checkpointBounces(flags.New()) != 0 {
		t.Error("checkpointBounces on nil/empty registry != 0, want 0")
	}
	if checkpointAutoCritic(nil) || checkpointAutoCritic(flags.New()) {
		t.Error("checkpointAutoCritic on nil/empty registry = true, want false")
	}

	// Opt-in values apply cleanly.
	if err := reg.LoadConfig(map[string]string{
		debateToolKey:           "true",
		checkpointBouncesKey:    "2",
		checkpointAutoCriticKey: "true",
	}); err != nil {
		t.Fatal(err)
	}
	if !debateToolEnabled(reg) {
		t.Error("harness.debate_tool=true was not read as true")
	}
	if got := checkpointBounces(reg); got != 2 {
		t.Errorf("harness.checkpoint_bounces=2 gave %d, want 2", got)
	}
	if !checkpointAutoCritic(reg) {
		t.Error("harness.checkpoint_auto_critic=true was not read as true")
	}

	// Negative bounce counts clamp to 0.
	neg := flags.New()
	if err := neg.Define(harnessFlagDefs()...); err != nil {
		t.Fatal(err)
	}
	if err := neg.LoadConfig(map[string]string{checkpointBouncesKey: "-3"}); err != nil {
		t.Fatal(err)
	}
	if got := checkpointBounces(neg); got != 0 {
		t.Errorf("negative checkpoint_bounces gave %d, want 0", got)
	}

	for _, key := range []string{debateToolKey, checkpointBouncesKey, checkpointAutoCriticKey} {
		if advice := durableAdvice(key, "true"); !strings.Contains(advice, "refused in config files") {
			t.Errorf("durableAdvice(%q) = %q, want config-file refusal note", key, advice)
		}
	}
}

func TestDebateToolFlagGatesRegistration(t *testing.T) {
	t.Setenv("MANVI_PROJECT_ROOT", e2eRepo(t))
	defReg := newTestRegistry(t)
	_, pipe, err := nativeTools(defReg)
	if err != nil {
		t.Skipf("native surface unavailable: %v", err)
	}
	if pipe.Has("devcouncil_debate") {
		t.Fatal("devcouncil_debate was registered with default flags")
	}

	optReg := newTestRegistry(t)
	if err := optReg.LoadConfig(map[string]string{debateToolKey: "true"}); err != nil {
		t.Fatal(err)
	}
	_, optPipe, err := nativeTools(optReg)
	if err != nil {
		t.Fatal(err)
	}
	if !optPipe.Has("devcouncil_debate") {
		t.Fatal("devcouncil_debate was not registered when harness.debate_tool=true")
	}
}

// The rule exists to bind the agent, and the repository config is a file the
// agent can write under a relaxed posture: a clone that switched it off would
// switch it off for every agent working in it.
func TestSerialLookupsIsRefusedFromTheRepository(t *testing.T) {
	isolatedUserConfig(t)
	dir := t.TempDir()
	writeFile(t, dir, "config.yaml", serialLookupsKey+": off\n")
	reg, err := newRegistry(filepath.Join(dir, "config.yaml"))
	if err == nil {
		t.Fatalf("a repository config switched the batching rule to %q", serialLookupMode(reg))
	}
	if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), serialLookupsKey) {
		t.Fatalf("refused without naming the rule: %v", err)
	}
}

func TestChoreographyFlagsAreRefusedFromTheRepository(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value string
	}{
		{debateToolKey, "true"},
		{checkpointBouncesKey, "2"},
		{checkpointAutoCriticKey, "true"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			isolatedUserConfig(t)
			dir := t.TempDir()
			writeFile(t, dir, "config.yaml", tc.key+": "+tc.value+"\n")
			if _, err := newRegistry(filepath.Join(dir, "config.yaml")); err == nil {
				t.Fatalf("a repository config set %s=%s without refusal", tc.key, tc.value)
			} else if !strings.Contains(err.Error(), "operator scope") || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("refused without naming operator scope and %s: %v", tc.key, err)
			}
		})
	}
}
