package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestScopedDriverEnvDeliversOnlyActiveProviderKey(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-test-secret")
	t.Setenv("GEMINI_API_KEY", "gm-test-secret")
	t.Setenv("XAI_API_KEY", "xai-test-secret")

	// Explicit provider "anthropic": only ANTHROPIC_API_KEY is delivered.
	antSlice, antNames := scopedDriverEnv("anthropic", "claude-sonnet-4-6", nil)
	antEnv := envSliceToMap(antSlice)
	if !slices.Equal(antNames, []string{"ANTHROPIC_API_KEY"}) {
		t.Fatalf("forwarded names = %v, want [ANTHROPIC_API_KEY]", antNames)
	}
	if antEnv["ANTHROPIC_API_KEY"] != "sk-ant-test-secret" {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want sk-ant-test-secret", antEnv["ANTHROPIC_API_KEY"])
	}
	for _, withheld := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if got, ok := antEnv[withheld]; ok {
			t.Fatalf("unrelated key %s leaked into anthropic env: %q", withheld, got)
		}
	}

	// Model-inferred provider (empty provider, OpenAI model): only OPENAI_API_KEY is delivered.
	oaiSlice, _ := scopedDriverEnv("", "gpt-4o", nil)
	oaiEnv := envSliceToMap(oaiSlice)
	if oaiEnv["OPENAI_API_KEY"] != "sk-openai-test-secret" {
		t.Fatalf("OPENAI_API_KEY = %q, want sk-openai-test-secret", oaiEnv["OPENAI_API_KEY"])
	}
	for _, withheld := range []string{"ANTHROPIC_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if got, ok := oaiEnv[withheld]; ok {
			t.Fatalf("unrelated key %s leaked into openai env: %q", withheld, got)
		}
	}

	// Replay provider withholds every provider API key.
	replaySlice, replayNames := scopedDriverEnv("replay", "claude-sonnet-4-6", nil)
	replayEnv := envSliceToMap(replaySlice)
	if len(replayNames) != 0 {
		t.Fatalf("replay forwarded names = %v, want none", replayNames)
	}
	for _, withheld := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if got, ok := replayEnv[withheld]; ok {
			t.Fatalf("key %s leaked into replay env: %q", withheld, got)
		}
	}
}

func TestVersionProbeStillStripsAllProviderKeys(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-probe-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-probe-secret")

	tmp := t.TempDir()
	envLog := filepath.Join(tmp, "probe_env.txt")
	fakeBin := filepath.Join(tmp, "fake-cli")
	script := "#!/bin/sh\nenv > \"" + envLog + "\"\necho 'fake-cli 1.2.3'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	probe := probeBinary(context.Background(), fakeBin, "fake-cli")
	if !probe.Available || probe.Version != "fake-cli 1.2.3" {
		t.Fatalf("unexpected probe result: %+v", probe)
	}
	raw, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatalf("read probe env: %v", err)
	}
	body := string(raw)
	if strings.Contains(body, "ANTHROPIC_API_KEY=") || strings.Contains(body, "OPENAI_API_KEY=") {
		t.Fatalf("version probe leaked provider API key:\n%s", body)
	}
}

func TestManviCLIDriverForwardsFlagsAndScopedCredentials(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-cli-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-cli-secret")

	tmp := t.TempDir()
	sandbox := filepath.Join(tmp, "sandbox")
	if err := os.MkdirAll(sandbox, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	envCapture := filepath.Join(tmp, "captured_env.txt")
	argsCapture := filepath.Join(tmp, "captured_args.txt")
	fakeManvi := filepath.Join(tmp, "fake-manvi")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "manvi 0.9.0-test"
  exit 0
fi
printf '%s\n' "$@" > "` + argsCapture + `"
env | sort > "` + envCapture + `"
echo '{"type":"tool.call","name":"read_file"}'
echo '{"type":"turn.end","steps":3,"tool_calls":1,"input_tokens":420,"output_tokens":95,"cost_usd":0.012,"model":"claude-sonnet-4-6"}'
`
	if err := os.WriteFile(fakeManvi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake manvi: %v", err)
	}

	seed := 7
	temp := 0.25
	topP := 0.9
	drv := &ManviCLIDriver{Binary: fakeManvi}
	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task: Task{
			Meta:        TaskMeta{Name: "smoke"},
			Instruction: "Fix the bug.",
		},
		SandboxDir:    sandbox,
		Provider:      "anthropic",
		Model:         "claude-sonnet-4-6",
		MaxSteps:      12,
		Timeout:       15 * time.Second,
		Effort:        "high",
		EffortCeiling: "max",
		Seed:          &seed,
		Temperature:   &temp,
		TopP:          &topP,
		NumCtx:        32768,
		NumPredict:    4096,
		Think:         true,
		CoreToolsOnly: true,

		ForwardProviderCredentials: true,
	})
	if err != nil {
		t.Fatalf("RunEpisode failed: %v", err)
	}
	if !out.Finished || out.ExitCode != 0 {
		t.Fatalf("expected clean finish, got %+v", out)
	}
	if out.Steps != 3 || out.StepsMissing {
		t.Fatalf("Steps=%d (missing=%v), want 3 (missing=false)", out.Steps, out.StepsMissing)
	}
	if out.PromptTokens != 420 || out.PromptTokensMissing {
		t.Fatalf("PromptTokens=%d (missing=%v), want 420", out.PromptTokens, out.PromptTokensMissing)
	}
	if out.OutputTokens != 95 || out.OutputTokensMissing {
		t.Fatalf("OutputTokens=%d (missing=%v), want 95", out.OutputTokens, out.OutputTokensMissing)
	}
	if out.ToolCalls != 1 {
		t.Fatalf("ToolCalls=%d, want 1", out.ToolCalls)
	}

	envBytes, err := os.ReadFile(envCapture)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	gotEnv := envSliceToMap(strings.Split(strings.TrimSpace(string(envBytes)), "\n"))

	wantEnv := map[string]string{
		"ANTHROPIC_API_KEY":                  "sk-ant-cli-secret",
		"MANVI_MODEL":                        "claude-sonnet-4-6",
		"MANVI_LLM_PROVIDER_DEFAULT":         "anthropic",
		"MANVI_LLM_EFFORT":                   "high",
		"MANVI_LLM_EFFORT_MAX":               "max",
		"MANVI_LLM_LOCAL_SEED":               "7",
		"MANVI_LLM_LOCAL_TEMPERATURE":        "0.25",
		"MANVI_LLM_LOCAL_TOP_P":              "0.9",
		"MANVI_LLM_LOCAL_CONTEXT_WINDOW":     "32768",
		"MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS":  "4096",
		"MANVI_LLM_LOCAL_SUPPORTS_REASONING": "true",
		"MANVI_HARNESS_POSTURE":              "dev",
	}
	for k, want := range wantEnv {
		if got := gotEnv[k]; got != want {
			t.Errorf("env %s = %q, want %q", k, got, want)
		}
	}
	if _, leaked := gotEnv["OPENAI_API_KEY"]; leaked {
		t.Errorf("OPENAI_API_KEY leaked into anthropic manvi-cli subprocess")
	}
}

// TestGenericCLIDriverWithholdsProviderCredentials: aider and pi run with the
// same withheld environment as every other child. The owner has not approved
// handing them provider API keys, so even an episode whose provider is
// anthropic must not deliver ANTHROPIC_API_KEY to them.
func TestGenericCLIDriverWithholdsProviderCredentials(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-generic-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-generic-secret")

	tmp := t.TempDir()
	sandbox := filepath.Join(tmp, "sandbox")
	if err := os.MkdirAll(sandbox, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	envCapture := filepath.Join(tmp, "captured_env.txt")
	fake := filepath.Join(tmp, "fake-aider")
	script := "#!/bin/sh\nenv > \"" + envCapture + "\"\necho done\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake aider: %v", err)
	}
	for _, provider := range []string{"anthropic", "openai", ""} {
		drv := &GenericCLIDriver{DriverName: "aider", Binary: fake}
		if _, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "smoke"}, Instruction: "Fix the bug."},
			SandboxDir: sandbox,
			Provider:   provider,
			Model:      "claude-sonnet-4-6",
			Timeout:    15 * time.Second,
		}); err != nil {
			t.Fatalf("RunEpisode(provider=%q): %v", provider, err)
		}
		raw, err := os.ReadFile(envCapture)
		if err != nil {
			t.Fatalf("read captured env: %v", err)
		}
		for _, key := range []string{"ANTHROPIC_API_KEY=", "OPENAI_API_KEY="} {
			if strings.Contains(string(raw), key) {
				t.Fatalf("provider=%q: aider received %s", provider, strings.TrimSuffix(key, "="))
			}
		}
	}
}

func TestGenericCLIDriverParsesAiderAndJSONAndPreservesMissing(t *testing.T) {
	t.Run("aider stdout tokens and cost", func(t *testing.T) {
		out := DriverOutcome{
			StepsMissing:        true,
			PromptTokensMissing: true,
			OutputTokensMissing: true,
		}
		stdout := "Applied edit to main.py\nTokens: 1.5k sent, 320 received. Cost: $0.01 message, $0.04 session.\n"
		parseGenericCLIMetrics(stdout, "", &out)
		if out.PromptTokens != 1500 || out.PromptTokensMissing {
			t.Fatalf("PromptTokens=%d (missing=%v), want 1500", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokens != 320 || out.OutputTokensMissing {
			t.Fatalf("OutputTokens=%d (missing=%v), want 320", out.OutputTokens, out.OutputTokensMissing)
		}
		if out.CostUSD != 0.04 {
			t.Fatalf("CostUSD=%v, want 0.04", out.CostUSD)
		}
		if !out.StepsMissing {
			t.Fatalf("StepsMissing should remain true when aider did not print steps")
		}
	})

	t.Run("json zero values are measured not missing", func(t *testing.T) {
		out := DriverOutcome{
			StepsMissing:        true,
			PromptTokensMissing: true,
			OutputTokensMissing: true,
		}
		stdout := "{\"usage\":{\"input_tokens\":0,\"output_tokens\":0},\"steps\":0}\n"
		parseGenericCLIMetrics(stdout, "", &out)
		if out.PromptTokensMissing || out.PromptTokens != 0 {
			t.Fatalf("PromptTokens=%d (missing=%v), want 0 (missing=false)", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokensMissing || out.OutputTokens != 0 {
			t.Fatalf("OutputTokens=%d (missing=%v), want 0 (missing=false)", out.OutputTokens, out.OutputTokensMissing)
		}
		if out.StepsMissing || out.Steps != 0 {
			t.Fatalf("Steps=%d (missing=%v), want 0 (missing=false)", out.Steps, out.StepsMissing)
		}
	})

	t.Run("plain text without telemetry keeps missing flags", func(t *testing.T) {
		out := DriverOutcome{
			StepsMissing:        true,
			PromptTokensMissing: true,
			OutputTokensMissing: true,
		}
		parseGenericCLIMetrics("Done editing files.\n", "warning: minor lint\n", &out)
		if !out.StepsMissing || !out.PromptTokensMissing || !out.OutputTokensMissing {
			t.Fatalf("expected all missing flags to stay true, got %+v", out)
		}
	})
}

func TestEpisodeRowJSONDistinguishesMissingNullFromZero(t *testing.T) {
	missingRow := EpisodeRow{
		Task:                "binsearch",
		Rep:                 0,
		Passed:              true,
		StepsMissing:        true,
		PromptTokensMissing: true,
		OutputTokensMissing: true,
	}
	rawMissing, err := json.Marshal(missingRow)
	if err != nil {
		t.Fatalf("marshal missingRow: %v", err)
	}
	var mMissing map[string]any
	if err := json.Unmarshal(rawMissing, &mMissing); err != nil {
		t.Fatalf("unmarshal missingRow map: %v", err)
	}
	for _, field := range []string{"steps", "prompt_tokens", "output_tokens"} {
		val, exists := mMissing[field]
		if !exists {
			t.Fatalf("expected key %q to exist in JSON: %s", field, string(rawMissing))
		}
		if val != nil {
			t.Fatalf("expected %q to be JSON null when missing, got %#v", field, val)
		}
	}
	var roundTripMissing EpisodeRow
	if err := json.Unmarshal(rawMissing, &roundTripMissing); err != nil {
		t.Fatalf("round-trip unmarshal missingRow: %v", err)
	}
	if !roundTripMissing.StepsMissing || !roundTripMissing.PromptTokensMissing || !roundTripMissing.OutputTokensMissing {
		t.Fatalf("round-trip missing flags lost: %+v", roundTripMissing)
	}

	zeroRow := EpisodeRow{
		Task:                "binsearch",
		Rep:                 0,
		Passed:              false,
		Steps:               0,
		PromptTokens:        0,
		OutputTokens:        0,
		StepsMissing:        false,
		PromptTokensMissing: false,
		OutputTokensMissing: false,
	}
	rawZero, err := json.Marshal(zeroRow)
	if err != nil {
		t.Fatalf("marshal zeroRow: %v", err)
	}
	var mZero map[string]any
	if err := json.Unmarshal(rawZero, &mZero); err != nil {
		t.Fatalf("unmarshal zeroRow map: %v", err)
	}
	for _, field := range []string{"steps", "prompt_tokens", "output_tokens"} {
		val, exists := mZero[field]
		if !exists || val == nil {
			t.Fatalf("expected %q to be 0 (not null) when measured: %s", field, string(rawZero))
		}
		if asInt(val) != 0 {
			t.Fatalf("expected %q == 0, got %#v", field, val)
		}
	}
	var roundTripZero EpisodeRow
	if err := json.Unmarshal(rawZero, &roundTripZero); err != nil {
		t.Fatalf("round-trip unmarshal zeroRow: %v", err)
	}
	if roundTripZero.StepsMissing || roundTripZero.PromptTokensMissing || roundTripZero.OutputTokensMissing {
		t.Fatalf("measured zeros should not be marked missing: %+v", roundTripZero)
	}
}

func TestDrainManagedSessionCapturesTokensAndSteps(t *testing.T) {
	t.Run("with telemetry events", func(t *testing.T) {
		events := []codingagent.Event{
			{Text: "working...", Tools: []codingagent.Tool{{ID: "t1", Name: "edit", Status: "completed"}}},
			{Status: "completed", PromptTokens: 1200, OutputTokens: 340, Steps: 4, CostUSD: 0.025},
		}
		idx := 0
		out, err := drainManagedSession(
			context.Background(),
			time.Now(),
			"claude-sonnet-4-6",
			func() codingagent.Effective { return codingagent.Effective{Model: "claude-sonnet-4-6"} },
			func(_ context.Context) (codingagent.Event, error) {
				if idx >= len(events) {
					return codingagent.Event{}, io.EOF
				}
				ev := events[idx]
				idx++
				return ev, nil
			},
			func(_ context.Context, _ codingagent.Request, _ codingagent.Response) error { return nil },
			func() (codingagent.Exit, error) { return codingagent.Exit{Code: 0}, nil },
		)
		if err != nil {
			t.Fatalf("drainManagedSession failed: %v", err)
		}
		if out.PromptTokens != 1200 || out.PromptTokensMissing {
			t.Fatalf("PromptTokens=%d (missing=%v), want 1200", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokens != 340 || out.OutputTokensMissing {
			t.Fatalf("OutputTokens=%d (missing=%v), want 340", out.OutputTokens, out.OutputTokensMissing)
		}
		if out.Steps != 4 || out.StepsMissing {
			t.Fatalf("Steps=%d (missing=%v), want 4", out.Steps, out.StepsMissing)
		}
		if out.CostUSD != 0.025 {
			t.Fatalf("CostUSD=%v, want 0.025", out.CostUSD)
		}
	})

	t.Run("without telemetry events marks missing", func(t *testing.T) {
		events := []codingagent.Event{
			{Text: "done", Status: "completed"},
		}
		idx := 0
		out, err := drainManagedSession(
			context.Background(),
			time.Now(),
			"codex-mini",
			func() codingagent.Effective { return codingagent.Effective{Model: "codex-mini"} },
			func(_ context.Context) (codingagent.Event, error) {
				if idx >= len(events) {
					return codingagent.Event{}, io.EOF
				}
				ev := events[idx]
				idx++
				return ev, nil
			},
			func(_ context.Context, _ codingagent.Request, _ codingagent.Response) error { return nil },
			func() (codingagent.Exit, error) { return codingagent.Exit{Code: 0}, nil },
		)
		if err != nil {
			t.Fatalf("drainManagedSession failed: %v", err)
		}
		if !out.PromptTokensMissing || !out.OutputTokensMissing || !out.StepsMissing {
			t.Fatalf("expected missing flags when stream omits telemetry, got %+v", out)
		}
	})
}

// TestManviCLIDriverWithholdsCredentialsByDefault: without
// --forward-provider-credentials the manvi-cli child gets childenv.Inherit(),
// as every other child does, so neither the provider key nor the run's MANVI_*
// settings reach it. It fails if forwarding were on by default.
func TestManviCLIDriverWithholdsCredentialsByDefault(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-default-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-default-secret")

	tmp := t.TempDir()
	sandbox := filepath.Join(tmp, "sandbox")
	if err := os.MkdirAll(sandbox, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	envCapture := filepath.Join(tmp, "captured_env.txt")
	fakeManvi := filepath.Join(tmp, "fake-manvi")
	script := "#!/bin/sh\nenv > \"" + envCapture + "\"\necho done\n"
	if err := os.WriteFile(fakeManvi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake manvi: %v", err)
	}
	drv := &ManviCLIDriver{Binary: fakeManvi}
	if _, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "smoke"}, Instruction: "Fix the bug."},
		SandboxDir: sandbox,
		Provider:   "anthropic",
		Model:      "claude-sonnet-4-6",
		Timeout:    15 * time.Second,
		Effort:     "high",
	}); err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	raw, err := os.ReadFile(envCapture)
	if err != nil {
		t.Fatalf("read captured env: %v", err)
	}
	got := envSliceToMap(strings.Split(strings.TrimSpace(string(raw)), "\n"))
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "MANVI_MODEL", "MANVI_LLM_PROVIDER_DEFAULT", "MANVI_LLM_EFFORT"} {
		if v, ok := got[k]; ok {
			t.Errorf("default run delivered %s=%q to manvi-cli; forwarding must be opt-in", k, v)
		}
	}
}

// TestManviCLIForwardedEnvNamesOnlyTheSelectedProvider: under the flag the
// names recorded for the stamp are the selected provider's key plus MANVI_*
// settings, never another provider's key.
func TestManviCLIForwardedEnvNamesOnlyTheSelectedProvider(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-names-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-names-secret")
	t.Setenv("GEMINI_API_KEY", "gm-names-secret")
	env, names := manviCLIForwardedEnv(EpisodeRequest{Provider: "openai", Model: "gpt-4o"})
	if !slices.Contains(names, "OPENAI_API_KEY") {
		t.Fatalf("names = %v, want OPENAI_API_KEY", names)
	}
	for _, n := range names {
		if n != "OPENAI_API_KEY" && !strings.HasPrefix(n, "MANVI_") {
			t.Fatalf("names = %v: %s is neither the selected provider's key nor a MANVI_* setting", names, n)
		}
	}
	if !slices.IsSorted(names) {
		t.Fatalf("names = %v, want sorted", names)
	}
	m := envSliceToMap(env)
	for _, k := range []string{"ANTHROPIC_API_KEY", "GEMINI_API_KEY"} {
		if _, ok := m[k]; ok {
			t.Fatalf("%s forwarded on an openai run", k)
		}
	}
	for _, n := range names {
		if strings.Contains(n, "secret") {
			t.Fatalf("a value leaked into the names: %v", names)
		}
	}
}
