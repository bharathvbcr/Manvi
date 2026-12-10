package flags

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheProviderEnableSwitchesAreGone(t *testing.T) {
	reg := testRegistry(t)
	for _, key := range []string{
		"llm.provider.anthropic.enabled",
		"llm.provider.gemini.enabled",
		"llm.provider.xai.enabled",
		"llm.provider.local.enabled",
	} {
		if _, ok := reg.Def(key); ok {
			t.Errorf("%s is still defined", key)
		}
	}
}

func TestRetiredEnvNamesEverySettingThatIsGone(t *testing.T) {
	got := RetiredEnv([]string{
		"MANVI_LLM_PROVIDER_LOCAL_ENABLED=false",
		"MANVI_LLM_PROVIDER_GEMINI_ENABLED=true",
		"MANVI_LLM_LOCAL_MODEL=qwen3.8:27b-mlx",
		"HOME=/home/x",
	})
	if len(got) != 2 {
		t.Fatalf("reported %d retired variables, want 2: %+v", len(got), got)
	}
	for _, r := range got {
		if r.Why == "" {
			t.Errorf("%s is reported with no explanation", r.Env)
		}
	}
	if got[0].Env != "MANVI_LLM_PROVIDER_GEMINI_ENABLED" || got[1].Env != "MANVI_LLM_PROVIDER_LOCAL_ENABLED" {
		t.Errorf("unexpected variables reported: %+v", got)
	}
	if len(RetiredEnv([]string{"MANVI_LLM_LOCAL_MODEL=x", "HOME=/home/x"})) != 0 {
		t.Error("a live setting was reported as retired")
	}
}

func TestARetiredKeyInTheConfigFileSaysItWasRemoved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(
		"llm.provider.local.enabled: false\nllm.local.model: qwen3.8:27b-mlx\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := NewHarnessRegistry(path)
	if err == nil {
		t.Fatal("a config file setting a removed key was accepted")
	}
	for _, want := range []string{"llm.provider.local.enabled", "no longer has", "llm.provider.default"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q: %v", want, err)
		}
	}
}

func TestTheVerificationSwitchesAreGone(t *testing.T) {
	reg := testRegistry(t)
	for _, key := range []string{
		"verify.diff_coverage.enforce",
		"verify.rigor.enabled",
	} {
		if _, ok := reg.Def(key); ok {
			t.Errorf("%s is still defined", key)
		}
	}
}

func TestTheVerificationSwitchesAreNamedAsRetired(t *testing.T) {
	got := RetiredEnv([]string{
		"MANVI_VERIFY_RIGOR_ENABLED=true",
		"MANVI_VERIFY_DIFF_COVERAGE_ENFORCE=true",
		"HOME=/home/x",
	})
	if len(got) != 2 {
		t.Fatalf("reported %d retired variables, want 2: %+v", len(got), got)
	}
	for _, r := range got {
		if !strings.Contains(r.Why, "dcverify") {
			t.Errorf("%s is retired without naming where the gate actually runs: %q", r.Env, r.Why)
		}
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("verify.diff_coverage.enforce: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := NewHarnessRegistry(path)
	if err == nil {
		t.Fatal("a config file setting the removed enforce switch was accepted")
	}
	if !strings.Contains(err.Error(), "verify.diff_coverage.enforce") ||
		!strings.Contains(err.Error(), "no longer has") {
		t.Errorf("the refusal does not name the removed setting: %v", err)
	}
}

func TestTheDevCouncilVerificationSpellingsArePassedOverNotRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(
		"verification.rigor.enabled: true\n"+
			"verification.diff_coverage.enforce: true\n"+
			"verification.rigor.stub_detection: hard\n"+
			"llm.local.model: qwen3.8:27b-mlx\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r, err := NewHarnessRegistry(path)
	if err != nil {
		t.Fatalf("the shared DevCouncil spellings were refused rather than passed over: %v", err)
	}
	for _, key := range []string{"verify.rigor.enabled", "verify.diff_coverage.enforce"} {
		if _, ok := r.Def(key); ok {
			t.Errorf("%s came back as a defined flag", key)
		}
	}
	if model, _, err := r.String(LLMLocalModel); err != nil || model != "qwen3.8:27b-mlx" {
		t.Errorf("a live setting in the same file stopped loading: %q (%v)", model, err)
	}
}
