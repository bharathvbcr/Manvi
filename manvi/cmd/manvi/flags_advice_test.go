package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestDurableAdviceNeverPointsAtARefusedFile: the advice printed after
// 'manvi flags set' must not send an operator-scope key to the repository
// config, which manvi refuses at start.
func TestDurableAdviceNeverPointsAtARefusedFile(t *testing.T) {
	user := filepath.Join(t.TempDir(), "user.yaml")
	t.Setenv(envUserConfig, user)
	repo := configPath()
	for _, key := range []string{
		"llm.tier.fast.model",
		"llm.provider.default",
		webSearchKey,
		webSearchMaxUsesKey,
		harnessSpecKey,
	} {
		advice := durableAdvice(key, "x")
		if strings.Contains(advice, "into "+repo) {
			t.Errorf("%s: advice %q names the repository config %s", key, advice, repo)
		}
		if key != harnessSpecKey && !strings.Contains(advice, user) {
			t.Errorf("%s: advice %q does not name the user config %s", key, advice, user)
		}
	}
	if advice := durableAdvice("harness.posture", "x"); !strings.Contains(advice, "into "+repo) {
		t.Errorf("an ordinary key belongs in the repository config; advice %q", advice)
	}
}

func TestUserConfigAcceptsWebSearchKeys(t *testing.T) {
	h := newUseHarness(t)
	if err := os.MkdirAll(filepath.Dir(h.config), 0o700); err != nil {
		t.Fatal(err)
	}
	body := webSearchKey + ": on\n" + webSearchMaxUsesKey + ": 2\n"
	if err := os.WriteFile(h.config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := newRegistry("")
	if err != nil {
		t.Fatalf("web search keys in user config were refused: %v", err)
	}
	if got, _, err := reg.String(webSearchKey); err != nil || got != webSearchOn {
		t.Fatalf("%s = %q (%v), want %q", webSearchKey, got, err, webSearchOn)
	}
	if got, _, err := reg.Int(webSearchMaxUsesKey); err != nil || got != 2 {
		t.Fatalf("%s = %d (%v), want 2", webSearchMaxUsesKey, got, err)
	}
}

func TestSplitConfiguredKeysPartitionsRepoAndUserConfig(t *testing.T) {
	h := newUseHarness(t)
	repoCfg := filepath.Join(h.root, ".devcouncil", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(repoCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoCfg, []byte("llm.effort: high\nllm.local.model: repo-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(h.config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.config, []byte("llm.provider.default: anthropic\nllm.tier.main: claude-sonnet-5-5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := newRegistry(repoCfg)
	if err != nil {
		t.Fatal(err)
	}
	repoKeys, userKeys := splitConfiguredKeys(reg)
	if !slices.Equal(repoKeys, []string{"llm.effort", "llm.local.model"}) {
		t.Errorf("repoKeys = %v, want [llm.effort llm.local.model]", repoKeys)
	}
	if !slices.Equal(userKeys, []string{"llm.provider.default", "llm.tier.main"}) {
		t.Errorf("userKeys = %v, want [llm.provider.default llm.tier.main]", userKeys)
	}

	// When user config also sets llm.local.model, user config wins and owns the key.
	if err := os.WriteFile(h.config, []byte("llm.provider.default: local\nllm.local.model: user-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err = newRegistry(repoCfg)
	if err != nil {
		t.Fatal(err)
	}
	repoKeys, userKeys = splitConfiguredKeys(reg)
	if !slices.Equal(repoKeys, []string{"llm.effort"}) {
		t.Errorf("repoKeys after user override = %v, want [llm.effort]", repoKeys)
	}
	if !slices.Equal(userKeys, []string{"llm.local.model", "llm.provider.default"}) {
		t.Errorf("userKeys after user override = %v, want [llm.local.model llm.provider.default]", userKeys)
	}
}
