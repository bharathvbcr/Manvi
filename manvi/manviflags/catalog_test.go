package manviflags

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

func testRegistry(t *testing.T) *flags.Registry {
	t.Helper()
	r := flags.New(
		flags.WithEnvPrefix(EnvPrefix),
		flags.WithLegacyEnvPrefix(LegacyEnvPrefix),
	)
	if err := DefineAll(r); err != nil {
		t.Fatalf("DefineAll: %v", err)
	}
	return r
}

func TestCatalogDefinesAll48Flags(t *testing.T) {
	r := testRegistry(t)
	if got := len(r.Keys()); got != 48 {
		t.Fatalf("defined %d flags, want 48 (12 DevCouncil + 36 Manvi)", got)
	}
}

func TestEnvKeyAndStaleEnvUseManviAndDevharnessPrefixes(t *testing.T) {
	if got := EnvKey(flags.PolicyFileMode); got != "MANVI_POLICY_FILE_MODE" {
		t.Fatalf("EnvKey = %q, want MANVI_POLICY_FILE_MODE", got)
	}
	stale := StaleEnv([]string{
		"PATH=/usr/bin",
		"DEVHARNESS_POLICY_FILE_MODE=report",
		"MANVI_POLICY_FILE_MODE=enforce",
		"DEVHARNESS_COVERAGE=/tmp/cover.out",
		"MALFORMED",
	})
	if len(stale) != 2 {
		t.Fatalf("found %d stale variables, want 2: %+v", len(stale), stale)
	}
	if stale[0].Old != "DEVHARNESS_COVERAGE" || stale[0].New != "MANVI_COVERAGE" {
		t.Fatalf("first rename is %+v", stale[0])
	}
	if stale[1].Old != "DEVHARNESS_POLICY_FILE_MODE" || stale[1].New != EnvKey(flags.PolicyFileMode) {
		t.Fatalf("second rename is %+v", stale[1])
	}
	if len(StaleEnv([]string{"MANVI_COVERAGE=x", "HOME=/home/x"})) != 0 {
		t.Fatal("a clean environment reported stale variables")
	}
}

func TestLocalSamplingDefaultsMatchWhatTheCatalogueClaims(t *testing.T) {
	reg := testRegistry(t)

	for key, want := range map[string]string{
		LLMLocalTopK:              "20",
		LLMLocalTopP:              "0.95",
		LLMLocalRepetitionPenalty: "",
		LLMLocalSeed:              "",
		LLMLocalMinP:              "",
		LLMLocalStop:              "",
	} {
		d, ok := reg.Def(key)
		if !ok {
			t.Fatalf("%s is not defined", key)
		}
		if d.Default != want {
			t.Errorf("%s default = %q, want %q", key, d.Default, want)
		}
	}

	d, ok := reg.Def(LLMLocalTemperature)
	if !ok {
		t.Fatal("llm.local.temperature is not defined")
	}
	if d.Default != "0.7" {
		t.Errorf("temperature default = %q, want 0.7", d.Default)
	}
	for _, want := range []string{"0.7", "1.0"} {
		if !strings.Contains(d.Description, want) {
			t.Errorf("the temperature Description does not mention %q", want)
		}
	}
}

func TestTheDelegationBoundsHaveCeilings(t *testing.T) {
	for _, tc := range []struct {
		name, key, value string
	}{
		{"fanout past the ceiling", AgentsMaxFanout, "100000"},
		{"fanout below one", AgentsMaxFanout, "0"},
		{"fanout negative", AgentsMaxFanout, "-1"},
		{"depth past the ceiling", AgentsMaxSpawnDepth, "99"},
		{"depth negative", AgentsMaxSpawnDepth, "-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := testRegistry(t)
			err := reg.LoadConfig(map[string]string{tc.key: tc.value})
			if err == nil {
				v, _ := reg.Lookup(tc.key)
				t.Fatalf("%s = %q was accepted (now %q)", tc.key, tc.value, v.Raw)
			}
			for _, want := range []string{tc.key, tc.value} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to mention %q", err, want)
				}
			}
			if v, _ := reg.Lookup(tc.key); v.Origin != flags.OriginDefault {
				t.Errorf("%s = %q (%s) after a refused load", tc.key, v.Raw, v.Origin)
			}
		})
	}

	reg := testRegistry(t)
	if err := reg.LoadConfig(map[string]string{
		AgentsMaxFanout:     "32",
		AgentsMaxSpawnDepth: "0",
	}); err != nil {
		t.Fatalf("the legal ends of the ranges were refused: %v", err)
	}
}

func TestProviderBaseURLsMatchVerifiedDocs(t *testing.T) {
	r := testRegistry(t)
	for key, want := range map[string]string{
		LLMXAIBaseURL:    "https://api.x.ai/v1",
		LLMGeminiBaseURL: "https://generativelanguage.googleapis.com/v1beta",
	} {
		got, _, err := r.String(key)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestEffortIsUnsetByDefaultAndReadsFromEnv(t *testing.T) {
	t.Setenv("MANVI_LLM_EFFORT", "high")
	r, err := NewRegistry("")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	got, origin, err := r.String(LLMEffort)
	if err != nil || got != "high" || origin != flags.OriginEnv {
		t.Fatalf("String(llm.effort) = %q, %q, %v", got, origin, err)
	}
	if err := r.Set(flags.Human, LLMEffort, "xhigh"); err != nil {
		t.Fatalf("Set(llm.effort, xhigh) = %v", err)
	}
}

func TestRetiredEnvAndConfigRefusal(t *testing.T) {
	got := RetiredEnv([]string{
		"MANVI_LLM_PROVIDER_LOCAL_ENABLED=false",
		"MANVI_LLM_PROVIDER_GEMINI_ENABLED=true",
		"MANVI_VERIFY_RIGOR_ENABLED=true",
		"MANVI_LLM_LOCAL_MODEL=qwen3.8:27b-mlx",
		"HOME=/home/x",
	})
	if len(got) != 3 {
		t.Fatalf("reported %d retired variables, want 3: %+v", len(got), got)
	}
	if len(RetiredEnv([]string{"MANVI_LLM_LOCAL_MODEL=x", "HOME=/home/x"})) != 0 {
		t.Error("a live setting was reported as retired")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(
		"llm.provider.local.enabled: false\nllm.local.model: qwen3.8:27b-mlx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := NewRegistry(path)
	if err == nil {
		t.Fatal("a config file setting a removed key was accepted")
	}
	for _, want := range []string{"llm.provider.local.enabled", "no longer has", "llm.provider.default"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q: %v", want, err)
		}
	}
}

func TestRepositoryConfigCannotWeakenLogModelVisibleAssert(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("log.model_visible_assert: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := NewRegistry(path)
	if err == nil || !strings.Contains(err.Error(), "only tighten") || !strings.Contains(err.Error(), EnvKey(LogModelVisibleAssert)) {
		t.Fatalf("expected safety tightening refusal naming %s, got %v", EnvKey(LogModelVisibleAssert), err)
	}
}

func TestReachRulesCoverManviNamespaces(t *testing.T) {
	r := testRegistry(t)
	for key, want := range map[string]flags.Reach{
		flags.GrantsAgentEnabled: flags.ReachReload,
		LLMDefaultProvider:       flags.ReachReload,
		MCPEnabled:               flags.ReachNewSession,
		MCPConfig:                flags.ReachBoot,
		LogModelVisibleAssert:    flags.ReachBoot,
		AgentsMaxFanout:          flags.ReachLive,
	} {
		def, ok := r.Def(key)
		if !ok {
			t.Fatalf("%s not defined", key)
		}
		if got := r.ReachOf(def); got != want {
			t.Errorf("ReachOf(%s) = %q, want %q", key, got, want)
		}
	}
}
