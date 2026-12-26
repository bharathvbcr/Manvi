package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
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
	fakeBin = writeShFake(t, fakeBin, script)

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
	if err := os.MkdirAll(sandbox, 0o750); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	envCapture := filepath.Join(tmp, "captured_env.txt")
	argsCapture := filepath.Join(tmp, "captured_args.txt")
	ndjsonFile := filepath.Join(tmp, "events.ndjson")

	var stream bytes.Buffer
	sink := ui.NewJSONSink(&stream, nil)
	sink.Emit(ui.Event{
		Kind:      ui.KindSessionStart,
		Posture:   "dev",
		Model:     "anthropic/claude-sonnet-4-6",
		SessionID: "sess-contract-1",
	})
	sink.Emit(ui.Event{
		Kind:   ui.KindToolStart,
		CallID: "call-1",
		Tool:   "read_file",
	})
	sink.Emit(ui.Event{
		Kind:    ui.KindToolResult,
		CallID:  "call-1",
		Text:    "ok",
		IsError: false,
	})
	sink.Emit(ui.Event{
		Kind:         ui.KindStepUsage,
		InputTokens:  420,
		OutputTokens: 95,
		CostNanoUSD:  12_000_000,
	})
	sink.Emit(ui.Event{
		Kind:         ui.KindUsage,
		InputTokens:  420,
		OutputTokens: 95,
		CostNanoUSD:  12_000_000,
	})
	sink.Emit(ui.Event{
		Kind:          ui.KindRunSummary,
		SchemaVersion: ui.RunSummarySchemaVersion,
		Steps:         3,
		ToolCalls:     1,
		ToolErrors:    0,
		InputTokens:   420,
		OutputTokens:  95,
		CostNanoUSD:   12_000_000,
		UnpricedSteps: 0,
		Model:         "anthropic/claude-sonnet-4-6",
	})
	if err := os.WriteFile(ndjsonFile, stream.Bytes(), 0o600); err != nil {
		t.Fatalf("write ndjson fixture: %v", err)
	}

	fakeManvi := filepath.Join(tmp, "fake-manvi")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "manvi 0.9.0-test"
  exit 0
fi
printf '%s\n' "$@" > "` + argsCapture + `"
env | sort > "` + envCapture + `"
cat "` + ndjsonFile + `"
`
	fakeManvi = writeShFake(t, fakeManvi, script)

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
	if out.ToolCalls != 1 || out.ToolCallsMissing {
		t.Fatalf("ToolCalls=%d (missing=%v), want 1 (missing=false)", out.ToolCalls, out.ToolCallsMissing)
	}
	if out.ToolErrors != 0 || out.ToolErrorsMissing {
		t.Fatalf("ToolErrors=%d (missing=%v), want 0 (missing=false)", out.ToolErrors, out.ToolErrorsMissing)
	}
	if math.Abs(out.CostUSD-0.012) > 1e-9 || out.CostUSDMissing {
		t.Fatalf("CostUSD=%v (missing=%v), want 0.012 (missing=false)", out.CostUSD, out.CostUSDMissing)
	}
	if out.Model != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("Model=%q, want anthropic/claude-sonnet-4-6", out.Model)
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
	if err := os.MkdirAll(sandbox, 0o750); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	envCapture := filepath.Join(tmp, "captured_env.txt")
	fake := filepath.Join(tmp, "fake-aider")
	script := "#!/bin/sh\nenv > \"" + envCapture + "\"\necho done\n"
	fake = writeShFake(t, fake, script)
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
		out := newMissingDriverOutcome()
		stdout := "Applied edit to main.py\nTokens: 1.5k sent, 320 received. Cost: $0.01 message, $0.04 session.\n"
		parseGenericCLIMetrics(stdout, "", &out)
		if out.PromptTokens != 1500 || out.PromptTokensMissing {
			t.Fatalf("PromptTokens=%d (missing=%v), want 1500", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokens != 320 || out.OutputTokensMissing {
			t.Fatalf("OutputTokens=%d (missing=%v), want 320", out.OutputTokens, out.OutputTokensMissing)
		}
		if out.CostUSD != 0.04 || out.CostUSDMissing {
			t.Fatalf("CostUSD=%v (missing=%v), want 0.04 (missing=false)", out.CostUSD, out.CostUSDMissing)
		}
		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing {
			t.Fatalf("StepsMissing/ToolCallsMissing/ToolErrorsMissing should remain true when aider did not print them: %+v", out)
		}
	})

	t.Run("json zero values and tool counts are measured not missing", func(t *testing.T) {
		out := newMissingDriverOutcome()
		stdout := "{\"usage\":{\"input_tokens\":0,\"output_tokens\":0},\"steps\":0,\"tool_calls\":3,\"tool_errors\":0,\"cost_usd\":0}\n"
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
		if out.ToolCallsMissing || out.ToolCalls != 3 {
			t.Fatalf("ToolCalls=%d (missing=%v), want 3 (missing=false)", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrorsMissing || out.ToolErrors != 0 {
			t.Fatalf("ToolErrors=%d (missing=%v), want 0 (missing=false)", out.ToolErrors, out.ToolErrorsMissing)
		}
		if out.CostUSDMissing || out.CostUSD != 0 {
			t.Fatalf("CostUSD=%v (missing=%v), want 0 (missing=false)", out.CostUSD, out.CostUSDMissing)
		}
	})

	t.Run("plain text without telemetry keeps all six missing flags", func(t *testing.T) {
		out := newMissingDriverOutcome()
		parseGenericCLIMetrics("Done editing files.\n", "warning: minor lint\n", &out)
		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing ||
			!out.PromptTokensMissing || !out.OutputTokensMissing || !out.CostUSDMissing {
			t.Fatalf("expected all six missing flags to stay true, got %+v", out)
		}
	})

	t.Run("RunEpisode initializes tool and cost missing flags and clears cost only when extracted", func(t *testing.T) {
		tmp := t.TempDir()
		sandbox := filepath.Join(tmp, "sandbox")
		if err := os.MkdirAll(sandbox, 0o750); err != nil {
			t.Fatal(err)
		}
		noMetricsBin := writeShFake(t, filepath.Join(tmp, "fake-no-metrics"), "#!/bin/sh\necho 'Edited file.'\n")
		drv := &GenericCLIDriver{DriverName: "aider", Binary: noMetricsBin}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "t"}, Instruction: "fix"},
			SandboxDir: sandbox,
			Model:      "m",
			Timeout:    10 * time.Second,
		})
		if err != nil {
			t.Fatalf("RunEpisode: %v", err)
		}
		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing ||
			!out.PromptTokensMissing || !out.OutputTokensMissing || !out.CostUSDMissing {
			t.Fatalf("expected all missing flags true when external CLI emits no telemetry, got %+v", out)
		}

		withCostBin := writeShFake(t, filepath.Join(tmp, "fake-with-cost"), "#!/bin/sh\necho 'Tokens: 200 sent, 50 received. Cost: $0.00 message, $0.00 session.'\n")
		drvCost := &GenericCLIDriver{DriverName: "aider", Binary: withCostBin}
		outCost, err := drvCost.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "t"}, Instruction: "fix"},
			SandboxDir: sandbox,
			Model:      "m",
			Timeout:    10 * time.Second,
		})
		if err != nil {
			t.Fatalf("RunEpisode(cost): %v", err)
		}
		if outCost.CostUSDMissing || outCost.CostUSD != 0 {
			t.Fatalf("CostUSD=%v (missing=%v), want 0 (missing=false)", outCost.CostUSD, outCost.CostUSDMissing)
		}
		if !outCost.ToolCallsMissing || !outCost.ToolErrorsMissing || !outCost.StepsMissing {
			t.Fatalf("expected unrecorded tool/step flags to remain true, got %+v", outCost)
		}
	})
}

func TestEpisodeRowJSONDistinguishesMissingNullFromZero(t *testing.T) {
	missingRow := EpisodeRow{
		Task:                     "binsearch",
		Rep:                      0,
		Passed:                   true,
		StepsMissing:             true,
		ToolCallsMissing:         true,
		ToolErrorsMissing:        true,
		ToolCallTelemetryMissing: true,
		PromptTokensMissing:      true,
		OutputTokensMissing:      true,
		CostUSDMissing:           true,
	}
	rawMissing, err := json.Marshal(missingRow)
	if err != nil {
		t.Fatalf("marshal missingRow: %v", err)
	}
	var mMissing map[string]any
	if err := json.Unmarshal(rawMissing, &mMissing); err != nil {
		t.Fatalf("unmarshal missingRow map: %v", err)
	}
	for _, field := range []string{"steps", "tool_calls", "tool_errors", "tool_call_telemetry", "prompt_tokens", "output_tokens", "cost_usd"} {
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
	if !roundTripMissing.StepsMissing || !roundTripMissing.ToolCallsMissing || !roundTripMissing.ToolErrorsMissing ||
		!roundTripMissing.ToolCallTelemetryMissing ||
		!roundTripMissing.PromptTokensMissing || !roundTripMissing.OutputTokensMissing || !roundTripMissing.CostUSDMissing {
		t.Fatalf("round-trip missing flags lost: %+v", roundTripMissing)
	}

	zeroRow := EpisodeRow{
		Task:                "binsearch",
		Rep:                 0,
		Passed:              false,
		Steps:               0,
		ToolCalls:           0,
		ToolErrors:          0,
		PromptTokens:        0,
		OutputTokens:        0,
		CostUSD:             0,
		StepsMissing:        false,
		ToolCallsMissing:    false,
		ToolErrorsMissing:   false,
		PromptTokensMissing: false,
		OutputTokensMissing: false,
		CostUSDMissing:      false,
	}
	rawZero, err := json.Marshal(zeroRow)
	if err != nil {
		t.Fatalf("marshal zeroRow: %v", err)
	}
	var mZero map[string]any
	if err := json.Unmarshal(rawZero, &mZero); err != nil {
		t.Fatalf("unmarshal zeroRow map: %v", err)
	}
	for _, field := range []string{"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
		val, exists := mZero[field]
		if !exists || val == nil {
			t.Fatalf("expected %q to be 0 (not null) when measured: %s", field, string(rawZero))
		}
		if asFloat(val) != 0 {
			t.Fatalf("expected %q == 0, got %#v", field, val)
		}
	}
	var roundTripZero EpisodeRow
	if err := json.Unmarshal(rawZero, &roundTripZero); err != nil {
		t.Fatalf("round-trip unmarshal zeroRow: %v", err)
	}
	if roundTripZero.StepsMissing || roundTripZero.ToolCallsMissing || roundTripZero.ToolErrorsMissing ||
		roundTripZero.PromptTokensMissing || roundTripZero.OutputTokensMissing || roundTripZero.CostUSDMissing {
		t.Fatalf("measured zeros should not be marked missing: %+v", roundTripZero)
	}
}

func TestParseManviJSONEventsContract(t *testing.T) {
	newEmptyOutcome := func() DriverOutcome {
		return DriverOutcome{
			StepsMissing:             true,
			ToolCallsMissing:         true,
			ToolErrorsMissing:        true,
			ToolCallTelemetryMissing: true,
			PromptTokensMissing:      true,
			OutputTokensMissing:      true,
			CostUSDMissing:           true,
		}
	}

	t.Run("completed run prefers run.summary including decoding telemetry", func(t *testing.T) {
		var buf bytes.Buffer
		sink := ui.NewJSONSink(&buf, nil)
		sink.Emit(ui.Event{Kind: ui.KindSessionStart, Model: "anthropic/claude-sonnet-4-6"})
		sink.Emit(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file"})
		sink.Emit(ui.Event{Kind: ui.KindToolResult, CallID: "c1", IsError: false})
		sink.Emit(ui.Event{Kind: ui.KindToolStart, Agent: "child-1", CallID: "c2", Tool: "read_file"})
		sink.Emit(ui.Event{Kind: ui.KindStepUsage, InputTokens: 100, OutputTokens: 20, CostNanoUSD: 1_000_000})
		sink.Emit(ui.Event{Kind: ui.KindUsage, InputTokens: 150, OutputTokens: 30, CostNanoUSD: 2_500_000})
		sink.Emit(ui.Event{
			Kind:                     ui.KindRunSummary,
			SchemaVersion:            ui.RunSummarySchemaVersion,
			Steps:                    4,
			ToolCalls:                3,
			ToolErrors:               1,
			InputTokens:              500,
			OutputTokens:             120,
			CostNanoUSD:              15_000_000,
			UnpricedSteps:            0,
			Model:                    "anthropic/claude-sonnet-4-6",
			MalformedCalls:           2,
			MalformedExhausted:       true,
			MalformedExhaustedReason: "total",
			ToolSurfaceNarrowed:      true,
			MalformedReasons:         map[string]int{"bad_json": 2},
			FallbackParses:           1,
			FallbackFormats:          map[string]int{"xml_tag": 1},
			ArgumentsRepaired:        3,
			DuplicateIDsRefused:      1,
			ReasoningReclassified:    2,
			PrefillDisproved:         1,
			UnknownKinds:             4,
			Panicked:                 1,
		})

		out := newEmptyOutcome()
		parseManviJSONEvents(buf.String(), &out)

		if out.Steps != 4 || out.StepsMissing {
			t.Errorf("Steps=%d (missing=%v), want 4", out.Steps, out.StepsMissing)
		}
		if out.ToolCalls != 3 || out.ToolCallsMissing {
			t.Errorf("ToolCalls=%d (missing=%v), want 3", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrors != 1 || out.ToolErrorsMissing {
			t.Errorf("ToolErrors=%d (missing=%v), want 1", out.ToolErrors, out.ToolErrorsMissing)
		}
		if out.PromptTokens != 500 || out.PromptTokensMissing {
			t.Errorf("PromptTokens=%d (missing=%v), want 500", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokens != 120 || out.OutputTokensMissing {
			t.Errorf("OutputTokens=%d (missing=%v), want 120", out.OutputTokens, out.OutputTokensMissing)
		}
		if math.Abs(out.CostUSD-0.015) > 1e-9 || out.CostUSDMissing {
			t.Errorf("CostUSD=%v (missing=%v), want 0.015", out.CostUSD, out.CostUSDMissing)
		}
		if out.Model != "anthropic/claude-sonnet-4-6" {
			t.Errorf("Model=%q, want anthropic/claude-sonnet-4-6", out.Model)
		}
		if out.ToolCallTelemetryMissing {
			t.Fatalf("expected ToolCallTelemetryMissing=false when run.summary is present")
		}
		tc := out.Manvi.ToolCalls
		if tc.MalformedCalls != 2 || !tc.MalformedExhausted || tc.MalformedExhaustedReason != "total" ||
			!tc.ToolSurfaceNarrowed || tc.MalformedReasons["bad_json"] != 2 ||
			tc.FallbackParses != 1 || tc.FallbackFormats["xml_tag"] != 1 ||
			tc.ArgumentsRepaired != 3 || tc.DuplicateIDsRefused != 1 ||
			tc.ReasoningReclassified != 2 || tc.PrefillDisproved != 1 ||
			tc.UnknownKinds != 4 || tc.Panicked != 1 || tc.ExecutionErrors != 1 {
			t.Errorf("unexpected ToolCalls telemetry from run.summary: %+v", tc)
		}
		if out.Manvi.Loop.Malformed != 2 || !out.Manvi.Loop.MalformedExhausted ||
			out.Manvi.Loop.MalformedExhaustedReason != "total" ||
			!out.Manvi.Loop.ToolSurfaceNarrowed || out.Manvi.Loop.Panicked != 1 {
			t.Errorf("unexpected Loop telemetry from run.summary: %+v", out.Manvi.Loop)
		}
	})

	t.Run("truncated run without diagnostics keeps ToolCallTelemetryMissing true", func(t *testing.T) {
		var buf bytes.Buffer
		sink := ui.NewJSONSink(&buf, nil)
		sink.Emit(ui.Event{Kind: ui.KindSessionStart, Model: "openai/gpt-5"})
		sink.Emit(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file"})
		sink.Emit(ui.Event{Kind: ui.KindToolResult, CallID: "c1", IsError: true})
		sink.Emit(ui.Event{Kind: ui.KindStepUsage, InputTokens: 200, OutputTokens: 40, CostNanoUSD: 4_000_000})
		sink.Emit(ui.Event{Kind: ui.KindToolStart, Agent: "sub-1", CallID: "sub-c1", Tool: "grep"})
		sink.Emit(ui.Event{Kind: ui.KindToolResult, Agent: "sub-1", CallID: "sub-c1", IsError: true})
		sink.Emit(ui.Event{Kind: ui.KindStepUsage, Agent: "sub-1", InputTokens: 50, OutputTokens: 10, CostNanoUSD: 500_000})
		sink.Emit(ui.Event{Kind: ui.KindToolStart, CallID: "c2", Tool: "edit_file"})
		sink.Emit(ui.Event{Kind: ui.KindToolResult, CallID: "c2", IsError: false})
		sink.Emit(ui.Event{Kind: ui.KindStepUsage, InputTokens: 300, OutputTokens: 60, CostNanoUSD: 6_000_000})

		out := newEmptyOutcome()
		parseManviJSONEvents(buf.String(), &out)

		if out.Steps != 2 || out.StepsMissing {
			t.Errorf("Steps=%d (missing=%v), want 2", out.Steps, out.StepsMissing)
		}
		if out.ToolCalls != 2 || out.ToolCallsMissing {
			t.Errorf("ToolCalls=%d (missing=%v), want 2", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrors != 1 || out.ToolErrorsMissing {
			t.Errorf("ToolErrors=%d (missing=%v), want 1", out.ToolErrors, out.ToolErrorsMissing)
		}
		if out.PromptTokens != 550 || out.PromptTokensMissing {
			t.Errorf("PromptTokens=%d (missing=%v), want 550", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokens != 110 || out.OutputTokensMissing {
			t.Errorf("OutputTokens=%d (missing=%v), want 110", out.OutputTokens, out.OutputTokensMissing)
		}
		if math.Abs(out.CostUSD-0.0105) > 1e-9 || out.CostUSDMissing {
			t.Errorf("CostUSD=%v (missing=%v), want 0.0105", out.CostUSD, out.CostUSDMissing)
		}
		if out.Model != "openai/gpt-5" {
			t.Errorf("Model=%q, want openai/gpt-5", out.Model)
		}
		if !out.ToolCallTelemetryMissing {
			t.Errorf("expected ToolCallTelemetryMissing=true when neither run.summary nor decoding diagnostics were emitted")
		}
	})

	t.Run("fallback aggregates streamed decoding diagnostic events when run.summary is absent", func(t *testing.T) {
		var buf bytes.Buffer
		sink := ui.NewJSONSink(&buf, nil)
		sink.Emit(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "read_file"})
		sink.Emit(ui.Event{Kind: ui.KindToolResult, CallID: "c1", IsError: true})
		sink.Emit(ui.Event{
			Kind: ui.KindDiagnostic,
			Type: string(session.MalformedToolCall),
			Data: []byte(`{"tool":"read_file","reason":"invalid_json"}`),
		})
		// Sub-agent diagnostic must not be attributed to parent turn telemetry.
		sink.Emit(ui.Event{
			Kind:  ui.KindDiagnostic,
			Agent: "sub-1",
			Type:  string(session.MalformedToolCall),
			Data:  []byte(`{"tool":"grep","reason":"sub_err"}`),
		})
		sink.Emit(ui.Event{
			Kind: ui.KindDiagnostic,
			Type: string(session.MalformedRecovery),
			Data: []byte(`{"action":"narrow_surface"}`),
		})
		sink.Emit(ui.Event{
			Kind: ui.KindDiagnostic,
			Type: string(session.MalformedRecovery),
			Data: []byte(`{"action":"exhausted","reason":"consecutive"}`),
		})
		sink.Emit(ui.Event{
			Kind: ui.KindDiagnostic,
			Type: string(session.DecodingCompensated),
			Data: []byte(`{"fallback_format":"xml_tag","arguments_repaired":true,"duplicate_ids_refused":true,"reasoning_reclassified":true,"prefill_disproved":true,"unknown_kinds":["k1","k2"],"unknown_kinds_more":1}`),
		})

		out := newEmptyOutcome()
		parseManviJSONEvents(buf.String(), &out)

		if out.ToolCallTelemetryMissing {
			t.Fatalf("expected ToolCallTelemetryMissing=false when decoding diagnostics were observed")
		}
		tc := out.Manvi.ToolCalls
		if tc.MalformedCalls != 1 || tc.MalformedReasons["invalid_json"] != 1 ||
			!tc.ToolSurfaceNarrowed || !tc.MalformedExhausted || tc.MalformedExhaustedReason != "consecutive" ||
			tc.FallbackParses != 1 || tc.FallbackFormats["xml_tag"] != 1 ||
			tc.ArgumentsRepaired != 1 || tc.DuplicateIDsRefused != 1 ||
			tc.ReasoningReclassified != 1 || tc.PrefillDisproved != 1 ||
			tc.UnknownKinds != 3 || tc.ExecutionErrors != 1 {
			t.Fatalf("unexpected fallback ToolCalls telemetry: %+v", tc)
		}
	})

	t.Run("fallback prefers turn.usage over summed step.usage without double counting", func(t *testing.T) {
		var buf bytes.Buffer
		sink := ui.NewJSONSink(&buf, nil)
		sink.Emit(ui.Event{Kind: ui.KindStepUsage, InputTokens: 100, OutputTokens: 20, CostNanoUSD: 1_000_000})
		sink.Emit(ui.Event{Kind: ui.KindStepUsage, InputTokens: 150, OutputTokens: 25, CostNanoUSD: 2_000_000})
		sink.Emit(ui.Event{Kind: ui.KindUsage, InputTokens: 260, OutputTokens: 50, CostNanoUSD: 3_500_000})

		out := newEmptyOutcome()
		parseManviJSONEvents(buf.String(), &out)

		if out.Steps != 2 || out.StepsMissing {
			t.Errorf("Steps=%d (missing=%v), want 2", out.Steps, out.StepsMissing)
		}
		if out.PromptTokens != 260 || out.PromptTokensMissing {
			t.Errorf("PromptTokens=%d (missing=%v), want 260", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokens != 50 || out.OutputTokensMissing {
			t.Errorf("OutputTokens=%d (missing=%v), want 50", out.OutputTokens, out.OutputTokensMissing)
		}
		if math.Abs(out.CostUSD-0.0035) > 1e-9 || out.CostUSDMissing {
			t.Errorf("CostUSD=%v (missing=%v), want 0.0035", out.CostUSD, out.CostUSDMissing)
		}
		if !out.ToolCallsMissing || !out.ToolErrorsMissing {
			t.Errorf("expected ToolCallsMissing and ToolErrorsMissing to remain true when no tool events arrived, got %+v", out)
		}
	})

	t.Run("zero valid ui.Event lines serializes all seven metrics as JSON null", func(t *testing.T) {
		out := newEmptyOutcome()
		parseManviJSONEvents("not json\n{\"type\":\"turn.end\",\"steps\":9}\n", &out)

		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing ||
			!out.ToolCallTelemetryMissing ||
			!out.PromptTokensMissing || !out.OutputTokensMissing || !out.CostUSDMissing {
			t.Fatalf("expected all missing flags to remain true, got %+v", out)
		}

		row := EpisodeRow{
			Task:                     "t1",
			Rep:                      0,
			Steps:                    out.Steps,
			StepsMissing:             out.StepsMissing,
			ToolCalls:                out.ToolCalls,
			ToolCallsMissing:         out.ToolCallsMissing,
			ToolErrors:               out.ToolErrors,
			ToolErrorsMissing:        out.ToolErrorsMissing,
			ToolCallTelemetry:        out.Manvi.ToolCalls,
			ToolCallTelemetryMissing: out.ToolCallTelemetryMissing,
			PromptTokens:             out.PromptTokens,
			PromptTokensMissing:      out.PromptTokensMissing,
			OutputTokens:             out.OutputTokens,
			OutputTokensMissing:      out.OutputTokensMissing,
			CostUSD:                  out.CostUSD,
			CostUSDMissing:           out.CostUSDMissing,
		}
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal row: %v", err)
		}
		for _, field := range []string{"steps", "prompt_tokens", "output_tokens", "tool_calls", "tool_errors", "tool_call_telemetry", "cost_usd"} {
			val, ok := m[field]
			if !ok || val != nil {
				t.Errorf("field %q = %#v (exists=%v), want JSON null in %s", field, val, ok, string(raw))
			}
		}
	})
}

func TestHeadToHeadMarkdownRendersMissingToolErrorsAndCostAsNA(t *testing.T) {
	missingRows := []map[string]any{{
		"task":          "t1",
		"rep":           0,
		"passed":        true,
		"wall_s":        1.25,
		"steps":         nil,
		"prompt_tokens": nil,
		"output_tokens": nil,
		"tool_calls":    nil,
		"tool_errors":   nil,
		"cost_usd":      nil,
	}}
	measuredRows := []map[string]any{{
		"task":          "t1",
		"rep":           0,
		"passed":        true,
		"wall_s":        1.00,
		"steps":         2,
		"prompt_tokens": 100,
		"output_tokens": 50,
		"tool_calls":    1,
		"tool_errors":   0,
		"cost_usd":      0.0125,
	}}

	missingStats := ComputeHarnessStats("manvi-cli", "/bin/manvi", missingRows)
	if missingStats.ToolErrors != nil || missingStats.CostUSD != nil ||
		missingStats.PromptTokens != nil || missingStats.OutputTokens != nil {
		t.Fatalf("expected nil pointers on missingStats, got %+v", missingStats)
	}
	ptMissing := missingStats.PerTask["t1"]
	if ptMissing.ToolErrors != nil || ptMissing.CostUSD != nil ||
		ptMissing.PromptTokens != nil || ptMissing.OutputTokens != nil {
		t.Fatalf("expected PerTask nil pointers, got %+v", ptMissing)
	}
	rawMissingStats, err := json.Marshal(missingStats)
	if err != nil {
		t.Fatalf("marshal missingStats: %v", err)
	}
	var statsJSON map[string]any
	if err := json.Unmarshal(rawMissingStats, &statsJSON); err != nil {
		t.Fatalf("unmarshal missingStats: %v", err)
	}
	for _, field := range []string{"tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
		v, ok := statsJSON[field]
		if !ok || v != nil {
			t.Fatalf("head_to_head HarnessSummaryStats.%s = %#v (exists=%v), want JSON null in %s", field, v, ok, string(rawMissingStats))
		}
	}
	perTaskMap, _ := statsJSON["per_task"].(map[string]any)
	t1Map, _ := perTaskMap["t1"].(map[string]any)
	for _, field := range []string{"tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
		v, ok := t1Map[field]
		if !ok || v != nil {
			t.Fatalf("head_to_head TaskHarnessStats.%s = %#v (exists=%v), want JSON null in %s", field, v, ok, string(rawMissingStats))
		}
	}

	measuredStats := ComputeHarnessStats("manvi", "", measuredRows)
	if measuredStats.ToolErrors == nil || *measuredStats.ToolErrors != 0 ||
		measuredStats.CostUSD == nil || math.Abs(*measuredStats.CostUSD-0.0125) > 1e-9 ||
		measuredStats.PromptTokens == nil || *measuredStats.PromptTokens != 100 ||
		measuredStats.OutputTokens == nil || *measuredStats.OutputTokens != 50 {
		t.Fatalf("unexpected measured pointers on measuredStats: %+v", measuredStats)
	}

	md := RenderHeadToHeadMarkdown(HeadToHeadReport{
		Tag:             "test",
		ScheduleMode:    "interleaved",
		Seed:            1,
		Repeat:          1,
		Tasks:           []string{"t1"},
		ActiveHarnesses: []string{"manvi", "manvi-cli"},
		Harnesses:       []HarnessSummaryStats{measuredStats, missingStats},
	})
	if !strings.Contains(md, "| manvi-cli | ok | 1/1 | n/a | 100.0% |") || !strings.Contains(md, "| n/a | n/a |") {
		t.Fatalf("expected n/a for missing tool errors and cost in summary table:\n%s", md)
	}
	if !strings.Contains(md, "| t1 | manvi-cli |") || !strings.Contains(md, "| n/a |\n") {
		t.Fatalf("expected n/a for missing tool errors in per-task table:\n%s", md)
	}
	if !strings.Contains(md, "| 0 | 0.0125 |") {
		t.Fatalf("expected measured 0 tool errors and 0.0125 cost for manvi:\n%s", md)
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
		if out.CostUSD != 0.025 || out.CostUSDMissing {
			t.Fatalf("CostUSD=%v (missing=%v), want 0.025 (missing=false)", out.CostUSD, out.CostUSDMissing)
		}
		if out.ToolCalls != 1 || out.ToolCallsMissing || out.ToolErrors != 0 || out.ToolErrorsMissing {
			t.Fatalf("ToolCalls=%d(missing=%v) ToolErrors=%d(missing=%v), want 1/0 observed",
				out.ToolCalls, out.ToolCallsMissing, out.ToolErrors, out.ToolErrorsMissing)
		}
	})

	t.Run("without telemetry events marks missing including cost_usd", func(t *testing.T) {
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
		if !out.PromptTokensMissing || !out.OutputTokensMissing || !out.StepsMissing ||
			!out.ToolCallsMissing || !out.ToolErrorsMissing || !out.CostUSDMissing {
			t.Fatalf("expected all missing flags when stream omits telemetry, got %+v", out)
		}
		row := outcomeToEpisodeRow("t1", 0, out)
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal row: %v", err)
		}
		for _, field := range []string{"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
			if val, ok := m[field]; !ok || val != nil {
				t.Errorf("field %q = %#v (exists=%v), want JSON null in %s", field, val, ok, string(raw))
			}
		}
	})
}

func outcomeToEpisodeRow(task string, rep int, out DriverOutcome) EpisodeRow {
	return EpisodeRow{
		Task:                task,
		Rep:                 rep,
		Steps:               out.Steps,
		StepsMissing:        out.StepsMissing,
		ToolCalls:           out.ToolCalls,
		ToolCallsMissing:    out.ToolCallsMissing,
		ToolErrors:          out.ToolErrors,
		ToolErrorsMissing:   out.ToolErrorsMissing,
		PromptTokens:        out.PromptTokens,
		PromptTokensMissing: out.PromptTokensMissing,
		OutputTokens:        out.OutputTokens,
		OutputTokensMissing: out.OutputTokensMissing,
		CostUSD:             out.CostUSD,
		CostUSDMissing:      out.CostUSDMissing,
	}
}

func TestExternalDriversEmitNullForUnmeasuredTelemetry(t *testing.T) {
	tmp := t.TempDir()
	sandbox := filepath.Join(tmp, "sandbox")
	if err := os.MkdirAll(sandbox, 0o750); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	req := EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "smoke"}, Instruction: "Fix the bug."},
		SandboxDir: sandbox,
		Model:      "test-model",
		MaxSteps:   5,
		Timeout:    10 * time.Second,
	}

	t.Run("GenericCLIDriver unmeasured tool_calls tool_errors cost_usd emit null", func(t *testing.T) {
		fakeAider := writeShFake(t, filepath.Join(tmp, "fake-aider-plain"), "#!/bin/sh\necho 'Edited file.'\n")
		drv := &GenericCLIDriver{DriverName: "aider", Binary: fakeAider}
		out, err := drv.RunEpisode(context.Background(), req)
		if err != nil {
			t.Fatalf("GenericCLIDriver.RunEpisode: %v", err)
		}
		raw, err := json.Marshal(outcomeToEpisodeRow("smoke", 0, out))
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal row: %v", err)
		}
		for _, field := range []string{"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
			if val, ok := m[field]; !ok || val != nil {
				t.Errorf("GenericCLIDriver field %q = %#v (exists=%v), want JSON null in %s", field, val, ok, string(raw))
			}
		}
	})

	// Failing binary triggers early init_error / start_error in ClaudeDriver and CodexDriver.
	failingBin := writeShFake(t, filepath.Join(tmp, "fail-fast"), "#!/bin/sh\nexit 1\n")

	t.Run("ClaudeDriver early error emits null for all six telemetry fields", func(t *testing.T) {
		drv := &ClaudeDriver{Binary: failingBin}
		out, err := drv.RunEpisode(context.Background(), req)
		if err != nil {
			t.Fatalf("ClaudeDriver.RunEpisode: %v", err)
		}
		if out.StopReason != "start_error" && out.StopReason != "init_error" && out.StopReason != "turn_start_error" {
			t.Fatalf("expected early error stop_reason, got %q", out.StopReason)
		}
		raw, err := json.Marshal(outcomeToEpisodeRow("smoke", 0, out))
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal row: %v", err)
		}
		for _, field := range []string{"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
			if val, ok := m[field]; !ok || val != nil {
				t.Errorf("ClaudeDriver early error field %q = %#v (exists=%v), want JSON null in %s", field, val, ok, string(raw))
			}
		}
	})

	t.Run("CodexDriver early error emits null for all six telemetry fields", func(t *testing.T) {
		drv := &CodexDriver{Binary: failingBin}
		out, err := drv.RunEpisode(context.Background(), req)
		if err != nil {
			t.Fatalf("CodexDriver.RunEpisode: %v", err)
		}
		if out.StopReason != "start_error" && out.StopReason != "init_error" && out.StopReason != "turn_start_error" {
			t.Fatalf("expected early error stop_reason, got %q", out.StopReason)
		}
		raw, err := json.Marshal(outcomeToEpisodeRow("smoke", 0, out))
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal row: %v", err)
		}
		for _, field := range []string{"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd"} {
			if val, ok := m[field]; !ok || val != nil {
				t.Errorf("CodexDriver early error field %q = %#v (exists=%v), want JSON null in %s", field, val, ok, string(raw))
			}
		}
	})
}

func TestBuildSummaryPropagatesNullTelemetry(t *testing.T) {
	dir := t.TempDir()
	// One measured episode and one unmeasured (null) episode: summary totals and
	// error rates must propagate JSON null rather than coercing to 0.
	ep0 := map[string]any{
		"model":    "test-model",
		"config":   map[string]any{"name": "aider"},
		"protocol": map[string]any{"max_steps": 10},
		"run":      map[string]any{"repeat": 2},
		"row": map[string]any{
			"task":          "t1",
			"rep":           0,
			"passed":        true,
			"wall_s":        2.0,
			"prompt_tokens": 500,
			"output_tokens": 100,
			"tool_calls":    2,
			"tool_errors":   1,
			"cost_usd":      0.01,
		},
	}
	ep1 := map[string]any{
		"model":    "test-model",
		"config":   map[string]any{"name": "aider"},
		"protocol": map[string]any{"max_steps": 10},
		"run":      map[string]any{"repeat": 2},
		"row": map[string]any{
			"task":          "t1",
			"rep":           1,
			"passed":        false,
			"wall_s":        1.5,
			"prompt_tokens": nil,
			"output_tokens": nil,
			"tool_calls":    nil,
			"tool_errors":   nil,
			"cost_usd":      nil,
		},
	}
	for i, ep := range []map[string]any{ep0, ep1} {
		raw, err := json.Marshal(ep)
		if err != nil {
			t.Fatalf("marshal ep%d: %v", i, err)
		}
		if err := os.WriteFile(filepath.Join(dir, EpisodeFilename("t1", i)), raw, 0o600); err != nil {
			t.Fatalf("write ep%d: %v", i, err)
		}
	}

	summary, err := BuildSummary(dir, "test-model", map[string]any{"name": "aider"}, map[string]any{"max_steps": 10}, nil)
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	rawSummary, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawSummary, &decoded); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	for _, field := range []string{
		"prompt_tokens",
		"output_tokens",
		"tool_calls",
		"tool_errors",
		"tool_error_rate_per_episode",
		"tool_error_rate_per_call",
	} {
		val, ok := decoded[field]
		if !ok || val != nil {
			t.Errorf("summary.json field %q = %#v (exists=%v), want JSON null", field, val, ok)
		}
	}
	perTask, _ := decoded["per_task"].(map[string]any)
	t1, _ := perTask["t1"].(map[string]any)
	for _, field := range []string{"prompt_tokens", "output_tokens", "tool_errors", "cost_usd"} {
		val, ok := t1[field]
		if !ok || val != nil {
			t.Errorf("summary.json per_task.t1.%s = %#v (exists=%v), want JSON null", field, val, ok)
		}
	}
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
	if err := os.MkdirAll(sandbox, 0o750); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	envCapture := filepath.Join(tmp, "captured_env.txt")
	fakeManvi := filepath.Join(tmp, "fake-manvi")
	script := "#!/bin/sh\nenv > \"" + envCapture + "\"\necho done\n"
	fakeManvi = writeShFake(t, fakeManvi, script)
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

func assertEpisodeFieldsNull(t *testing.T, row EpisodeRow, fields ...string) {
	t.Helper()
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatalf("marshal EpisodeRow: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal EpisodeRow: %v", err)
	}
	for _, field := range fields {
		val, exists := m[field]
		if !exists || val != nil {
			t.Errorf("field %q = %#v (exists=%v), want JSON null in %s", field, val, exists, string(raw))
		}
	}
}

func TestExternalDriversSerializeMissingTelemetryAsNull(t *testing.T) {
	t.Run("GenericCLIDriver plain text leaves all six metrics null", func(t *testing.T) {
		tmp := t.TempDir()
		sandbox := filepath.Join(tmp, "sandbox")
		if err := os.MkdirAll(sandbox, 0o750); err != nil {
			t.Fatal(err)
		}
		fake := writeShFake(t, filepath.Join(tmp, "fake-pi"), "#!/bin/sh\necho 'Done editing.'\n")
		drv := &GenericCLIDriver{DriverName: "pi", Binary: fake}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "Fix it."},
			SandboxDir: sandbox,
			Model:      "test-model",
			Timeout:    15 * time.Second,
		})
		if err != nil {
			t.Fatalf("GenericCLIDriver.RunEpisode: %v", err)
		}
		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing ||
			!out.PromptTokensMissing || !out.OutputTokensMissing || !out.CostUSDMissing {
			t.Fatalf("expected all six *Missing flags true, got %+v", out)
		}
		assertEpisodeFieldsNull(t, outcomeToEpisodeRow("t1", 0, out),
			"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd")
	})

	t.Run("GenericCLIDriver JSON extracts tool_calls, tool_errors, and cost_usd including zero", func(t *testing.T) {
		tmp := t.TempDir()
		sandbox := filepath.Join(tmp, "sandbox")
		if err := os.MkdirAll(sandbox, 0o750); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\necho '{\"prompt_tokens\":100,\"output_tokens\":25,\"steps\":2,\"tool_calls\":3,\"tool_errors\":0,\"cost_usd\":0}'\n"
		fake := writeShFake(t, filepath.Join(tmp, "fake-pi-json"), script)
		drv := &GenericCLIDriver{DriverName: "pi", Binary: fake}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "Fix it."},
			SandboxDir: sandbox,
			Model:      "test-model",
			Timeout:    15 * time.Second,
		})
		if err != nil {
			t.Fatalf("GenericCLIDriver.RunEpisode: %v", err)
		}
		if out.ToolCallsMissing || out.ToolCalls != 3 {
			t.Errorf("ToolCalls=%d (missing=%v), want 3 (missing=false)", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrorsMissing || out.ToolErrors != 0 {
			t.Errorf("ToolErrors=%d (missing=%v), want 0 (missing=false)", out.ToolErrors, out.ToolErrorsMissing)
		}
		if out.CostUSDMissing || out.CostUSD != 0 {
			t.Errorf("CostUSD=%v (missing=%v), want 0 (missing=false)", out.CostUSD, out.CostUSDMissing)
		}
	})

	t.Run("parseGenericCLIMetrics clears CostUSDMissing on aider cost", func(t *testing.T) {
		out := DriverOutcome{
			StepsMissing:        true,
			ToolCallsMissing:    true,
			ToolErrorsMissing:   true,
			PromptTokensMissing: true,
			OutputTokensMissing: true,
			CostUSDMissing:      true,
		}
		parseGenericCLIMetrics("Tokens: 100 sent, 50 received. Cost: $0.00 message, $0.00 session.\n", "", &out)
		if out.CostUSDMissing || out.CostUSD != 0 {
			t.Fatalf("CostUSD=%v (missing=%v), want 0 (missing=false)", out.CostUSD, out.CostUSDMissing)
		}
		if !out.ToolCallsMissing || !out.ToolErrorsMissing {
			t.Fatalf("expected ToolCallsMissing and ToolErrorsMissing to remain true, got %+v", out)
		}
	})

	t.Run("ClaudeDriver early error return marks all six metrics missing", func(t *testing.T) {
		tmp := t.TempDir()
		sandbox := filepath.Join(tmp, "sandbox")
		if err := os.MkdirAll(sandbox, 0o750); err != nil {
			t.Fatal(err)
		}
		failingBin := writeShFake(t, filepath.Join(tmp, "fake-claude-fail"), "#!/bin/sh\nexit 1\n")
		drv := &ClaudeDriver{Binary: failingBin}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "Fix it."},
			SandboxDir: sandbox,
			Model:      "claude-sonnet-4-6",
			MaxSteps:   5,
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("ClaudeDriver.RunEpisode returned unexpected error: %v", err)
		}
		if out.StopReason != "start_error" && out.StopReason != "init_error" && out.StopReason != "turn_start_error" {
			t.Fatalf("StopReason = %q, want early error stop reason", out.StopReason)
		}
		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing ||
			!out.PromptTokensMissing || !out.OutputTokensMissing || !out.CostUSDMissing {
			t.Fatalf("expected all six *Missing flags true on Claude early error, got %+v", out)
		}
		assertEpisodeFieldsNull(t, outcomeToEpisodeRow("t1", 0, out),
			"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd")
	})

	t.Run("CodexDriver early error return marks all six metrics missing", func(t *testing.T) {
		tmp := t.TempDir()
		sandbox := filepath.Join(tmp, "sandbox")
		if err := os.MkdirAll(sandbox, 0o750); err != nil {
			t.Fatal(err)
		}
		failingBin := writeShFake(t, filepath.Join(tmp, "fake-codex-fail"), "#!/bin/sh\nexit 1\n")
		drv := &CodexDriver{Binary: failingBin}
		out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
			Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "Fix it."},
			SandboxDir: sandbox,
			Model:      "gpt-5-codex",
			MaxSteps:   5,
			Timeout:    5 * time.Second,
		})
		if err != nil {
			t.Fatalf("CodexDriver.RunEpisode returned unexpected error: %v", err)
		}
		if out.StopReason != "start_error" && out.StopReason != "init_error" && out.StopReason != "turn_start_error" {
			t.Fatalf("StopReason = %q, want early error stop reason", out.StopReason)
		}
		if !out.StepsMissing || !out.ToolCallsMissing || !out.ToolErrorsMissing ||
			!out.PromptTokensMissing || !out.OutputTokensMissing || !out.CostUSDMissing {
			t.Fatalf("expected all six *Missing flags true on Codex early error, got %+v", out)
		}
		assertEpisodeFieldsNull(t, outcomeToEpisodeRow("t1", 0, out),
			"steps", "tool_calls", "tool_errors", "prompt_tokens", "output_tokens", "cost_usd")
	})

	t.Run("drainManagedSession marks CostUSDMissing when no cost event arrives", func(t *testing.T) {
		events := []codingagent.Event{
			{Text: "done", Status: "completed", PromptTokens: 500, OutputTokens: 120, Steps: 2},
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
			t.Fatalf("drainManagedSession: %v", err)
		}
		if !out.CostUSDMissing {
			t.Fatalf("expected CostUSDMissing=true when no cost event arrived, got %+v", out)
		}
		assertEpisodeFieldsNull(t, outcomeToEpisodeRow("t1", 0, out), "cost_usd")
	})
}

func TestStatsAndBuildSummaryNullTelemetryJSONRoundTrip(t *testing.T) {
	t.Run("TaskHarnessStats and HarnessSummaryStats JSON round-trip null vs zero", func(t *testing.T) {
		missingRows := []map[string]any{{
			"task":          "t1",
			"rep":           0,
			"passed":        true,
			"wall_s":        1.5,
			"prompt_tokens": nil,
			"output_tokens": nil,
			"tool_errors":   nil,
			"cost_usd":      nil,
		}}
		stats := ComputeHarnessStats("codex", "/usr/bin/codex", missingRows)
		if stats.PromptTokens != nil || stats.OutputTokens != nil || stats.ToolErrors != nil || stats.CostUSD != nil {
			t.Fatalf("expected all four nullable fields nil on HarnessSummaryStats, got %+v", stats)
		}
		ts := stats.PerTask["t1"]
		if ts.PromptTokens != nil || ts.OutputTokens != nil || ts.ToolErrors != nil || ts.CostUSD != nil {
			t.Fatalf("expected all four nullable fields nil on TaskHarnessStats, got %+v", ts)
		}

		raw, err := json.Marshal(stats)
		if err != nil {
			t.Fatalf("marshal HarnessSummaryStats: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal HarnessSummaryStats map: %v", err)
		}
		for _, field := range []string{"prompt_tokens", "output_tokens", "tool_errors", "cost_usd"} {
			val, exists := m[field]
			if !exists || val != nil {
				t.Errorf("HarnessSummaryStats.%s = %#v (exists=%v), want JSON null in %s", field, val, exists, string(raw))
			}
		}
		perTaskMap, ok := m["per_task"].(map[string]any)
		if !ok {
			t.Fatalf("per_task missing from marshaled HarnessSummaryStats: %s", string(raw))
		}
		t1Map, ok := perTaskMap["t1"].(map[string]any)
		if !ok {
			t.Fatalf("per_task.t1 missing: %s", string(raw))
		}
		for _, field := range []string{"prompt_tokens", "output_tokens", "tool_errors", "cost_usd"} {
			val, exists := t1Map[field]
			if !exists || val != nil {
				t.Errorf("TaskHarnessStats.%s = %#v (exists=%v), want JSON null in %s", field, val, exists, string(raw))
			}
		}

		var rt HarnessSummaryStats
		if err := json.Unmarshal(raw, &rt); err != nil {
			t.Fatalf("round-trip unmarshal HarnessSummaryStats: %v", err)
		}
		if rt.Harness != "codex" || !rt.Available || rt.Binary != "/usr/bin/codex" || rt.N != 1 || rt.Passed != 1 {
			t.Fatalf("round-trip lost scalar fields: %+v", rt)
		}
		if rt.PromptTokens != nil || rt.OutputTokens != nil || rt.ToolErrors != nil || rt.CostUSD != nil {
			t.Fatalf("round-trip lost HarnessSummaryStats nil fields: %+v", rt)
		}
		rtTask := rt.PerTask["t1"]
		if rtTask.PromptTokens != nil || rtTask.OutputTokens != nil || rtTask.ToolErrors != nil || rtTask.CostUSD != nil {
			t.Fatalf("round-trip lost TaskHarnessStats nil fields: %+v", rtTask)
		}

		// Measured zeros stay 0 (not null) through Marshal/Unmarshal.
		zeroRows := []map[string]any{{
			"task":          "t1",
			"rep":           0,
			"passed":        true,
			"wall_s":        1.0,
			"prompt_tokens": 0,
			"output_tokens": 0,
			"tool_errors":   0,
			"cost_usd":      0.0,
		}}
		zeroStats := ComputeHarnessStats("manvi", "", zeroRows)
		zeroRaw, err := json.Marshal(zeroStats)
		if err != nil {
			t.Fatalf("marshal zeroStats: %v", err)
		}
		var zm map[string]any
		if err := json.Unmarshal(zeroRaw, &zm); err != nil {
			t.Fatalf("unmarshal zeroStats map: %v", err)
		}
		for _, field := range []string{"prompt_tokens", "output_tokens", "tool_errors", "cost_usd"} {
			val, exists := zm[field]
			if !exists || val == nil || asFloat(val) != 0 {
				t.Errorf("zeroStats.%s = %#v (exists=%v), want 0 in %s", field, val, exists, string(zeroRaw))
			}
		}
		var zeroRT HarnessSummaryStats
		if err := json.Unmarshal(zeroRaw, &zeroRT); err != nil {
			t.Fatalf("round-trip zeroStats: %v", err)
		}
		if zeroRT.PromptTokens == nil || *zeroRT.PromptTokens != 0 ||
			zeroRT.OutputTokens == nil || *zeroRT.OutputTokens != 0 ||
			zeroRT.ToolErrors == nil || *zeroRT.ToolErrors != 0 ||
			zeroRT.CostUSD == nil || *zeroRT.CostUSD != 0 {
			t.Fatalf("measured zeros should round-trip as non-nil 0: %+v", zeroRT)
		}
	})

	t.Run("BuildSummary propagates JSON null for unmeasured telemetry and error rates", func(t *testing.T) {
		dir := t.TempDir()
		epMeasured := map[string]any{
			"model":    "m",
			"config":   map[string]any{"name": "pi"},
			"task":     "alpha",
			"protocol": map[string]any{"max_steps": 10},
			"run":      map[string]any{"tag": "t"},
			"row": map[string]any{
				"task":          "alpha",
				"rep":           0,
				"passed":        true,
				"wall_s":        1.0,
				"prompt_tokens": 100,
				"output_tokens": 20,
				"tool_calls":    2,
				"tool_errors":   0,
			},
		}
		epMissing := map[string]any{
			"model":    "m",
			"config":   map[string]any{"name": "pi"},
			"task":     "beta",
			"protocol": map[string]any{"max_steps": 10},
			"run":      map[string]any{"tag": "t"},
			"row": map[string]any{
				"task":          "beta",
				"rep":           0,
				"passed":        false,
				"wall_s":        2.0,
				"prompt_tokens": nil,
				"output_tokens": nil,
				"tool_calls":    nil,
				"tool_errors":   nil,
			},
		}
		if err := WriteJSONAtomic(filepath.Join(dir, "alpha.rep0.json"), epMeasured); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSONAtomic(filepath.Join(dir, "beta.rep0.json"), epMissing); err != nil {
			t.Fatal(err)
		}

		summary, err := BuildSummary(dir, "m", map[string]any{"name": "pi"}, map[string]any{"max_steps": 10}, nil)
		if err != nil {
			t.Fatalf("BuildSummary: %v", err)
		}
		raw, err := json.Marshal(summary)
		if err != nil {
			t.Fatalf("marshal summary: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal summary: %v", err)
		}
		for _, field := range []string{
			"prompt_tokens",
			"output_tokens",
			"tool_calls",
			"tool_errors",
			"tool_error_rate_per_episode",
			"tool_error_rate_per_call",
		} {
			val, exists := m[field]
			if !exists || val != nil {
				t.Errorf("summary.%s = %#v (exists=%v), want JSON null", field, val, exists)
			}
		}
	})
}

func TestParseGenericCLIMetricsNestedNDJSONAndPlainTextToolFallbacks(t *testing.T) {
	t.Run("plain text tool_calls and tool_errors fallbacks", func(t *testing.T) {
		out := newMissingDriverOutcome()
		stdout := "Completed run.\nprompt_tokens: 450\noutput_tokens: 90\nsteps: 3\ntool_calls: 5\ntool_errors: 2\n"
		parseGenericCLIMetrics(stdout, "", &out)
		if out.PromptTokensMissing || out.PromptTokens != 450 {
			t.Errorf("PromptTokens=%d (missing=%v), want 450", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokensMissing || out.OutputTokens != 90 {
			t.Errorf("OutputTokens=%d (missing=%v), want 90", out.OutputTokens, out.OutputTokensMissing)
		}
		if out.StepsMissing || out.Steps != 3 {
			t.Errorf("Steps=%d (missing=%v), want 3", out.Steps, out.StepsMissing)
		}
		if out.ToolCallsMissing || out.ToolCalls != 5 {
			t.Errorf("ToolCalls=%d (missing=%v), want 5", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrorsMissing || out.ToolErrors != 2 {
			t.Errorf("ToolErrors=%d (missing=%v), want 2", out.ToolErrors, out.ToolErrorsMissing)
		}
	})

	t.Run("plain text zero tool_calls and tool_errors are measured not missing", func(t *testing.T) {
		out := newMissingDriverOutcome()
		parseGenericCLIMetrics("tool calls = 0\ntool errors = 0\n", "", &out)
		if out.ToolCallsMissing || out.ToolCalls != 0 {
			t.Errorf("ToolCalls=%d (missing=%v), want 0", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrorsMissing || out.ToolErrors != 0 {
			t.Errorf("ToolErrors=%d (missing=%v), want 0", out.ToolErrors, out.ToolErrorsMissing)
		}
	})

	t.Run("nested assistant tool_calls array counts calls without fabricating zero", func(t *testing.T) {
		out := newMissingDriverOutcome()
		ndjson := `{"role":"assistant","tool_calls":[{"id":"c1","type":"function"},{"id":"c2","type":"function"}]}` + "\n" +
			`{"type":"tool_result","tool_call_id":"c1","is_error":false}` + "\n" +
			`{"type":"tool_result","tool_call_id":"c2","is_error":true}` + "\n"
		parseGenericCLIMetrics(ndjson, "", &out)
		if out.ToolCallsMissing || out.ToolCalls != 2 {
			t.Errorf("ToolCalls=%d (missing=%v), want 2", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrorsMissing || out.ToolErrors != 1 {
			t.Errorf("ToolErrors=%d (missing=%v), want 1", out.ToolErrors, out.ToolErrorsMissing)
		}
	})

	t.Run("opencode nested step_finish and tool_use NDJSON events", func(t *testing.T) {
		out := newMissingDriverOutcome()
		ndjson := strings.Join([]string{
			`{"type":"tool_use","part":{"type":"tool","tool":"read","state":{"status":"completed"}}}`,
			`{"type":"tool_use","part":{"type":"tool","tool":"bash","state":{"status":"error"}}}`,
			`{"type":"step_finish","part":{"tokens":{"input":200,"output":40},"cost":0.001}}`,
			`{"type":"step_finish","part":{"tokens":{"input":150,"output":35},"cost":0.002}}`,
		}, "\n")
		parseGenericCLIMetrics(ndjson, "", &out)
		if out.PromptTokensMissing || out.PromptTokens != 350 {
			t.Errorf("PromptTokens=%d (missing=%v), want 350", out.PromptTokens, out.PromptTokensMissing)
		}
		if out.OutputTokensMissing || out.OutputTokens != 75 {
			t.Errorf("OutputTokens=%d (missing=%v), want 75", out.OutputTokens, out.OutputTokensMissing)
		}
		if out.StepsMissing || out.Steps != 2 {
			t.Errorf("Steps=%d (missing=%v), want 2", out.Steps, out.StepsMissing)
		}
		if out.ToolCallsMissing || out.ToolCalls != 2 {
			t.Errorf("ToolCalls=%d (missing=%v), want 2", out.ToolCalls, out.ToolCallsMissing)
		}
		if out.ToolErrorsMissing || out.ToolErrors != 1 {
			t.Errorf("ToolErrors=%d (missing=%v), want 1", out.ToolErrors, out.ToolErrorsMissing)
		}
		if out.CostUSDMissing || math.Abs(out.CostUSD-0.003) > 1e-9 {
			t.Errorf("CostUSD=%v (missing=%v), want 0.003", out.CostUSD, out.CostUSDMissing)
		}
	})
}

func TestClaudeAndCodexDriverOptionsPropagationAndParity(t *testing.T) {
	temp := 0.3
	topP := 0.9
	seed := 17
	req := EpisodeRequest{
		Model:       "test-model",
		MaxSteps:    15,
		BaseURL:     "http://127.0.0.1:8080/v1",
		Temperature: &temp,
		TopP:        &topP,
		Seed:        &seed,
	}

	cOpts, cParity := claudeDriverOptions("/usr/bin/claude", "/tmp/sandbox", req)
	if cOpts.MaxTurns != 15 {
		t.Errorf("Claude MaxTurns = %d, want 15", cOpts.MaxTurns)
	}
	if cOpts.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Errorf("Claude BaseURL = %q, want http://127.0.0.1:8080/v1", cOpts.BaseURL)
	}
	if cOpts.Temperature == nil || *cOpts.Temperature != 0.3 || cOpts.TopP == nil || *cOpts.TopP != 0.9 || cOpts.Seed == nil || *cOpts.Seed != 17 {
		t.Errorf("Claude sampling options not propagated: temp=%v topP=%v seed=%v", cOpts.Temperature, cOpts.TopP, cOpts.Seed)
	}
	if !slices.Equal(cParity.Forwarded, []string{"base_url", "json_output", "max_steps"}) {
		t.Errorf("Claude parity.Forwarded = %v, want [base_url json_output max_steps]", cParity.Forwarded)
	}
	if !slices.Equal(cParity.Unsupported, []string{"seed", "temperature", "top_p"}) {
		t.Errorf("Claude parity.Unsupported = %v, want [seed temperature top_p]", cParity.Unsupported)
	}

	xOpts, xParity := codexDriverOptions("/usr/bin/codex", "/tmp/sandbox", req)
	if xOpts.MaxTurns != 15 {
		t.Errorf("Codex MaxTurns = %d, want 15", xOpts.MaxTurns)
	}
	if xOpts.BaseURL != "http://127.0.0.1:8080/v1" {
		t.Errorf("Codex BaseURL = %q, want http://127.0.0.1:8080/v1", xOpts.BaseURL)
	}
	if xOpts.Temperature == nil || *xOpts.Temperature != 0.3 || xOpts.TopP == nil || *xOpts.TopP != 0.9 || xOpts.Seed == nil || *xOpts.Seed != 17 {
		t.Errorf("Codex sampling options not propagated: temp=%v topP=%v seed=%v", xOpts.Temperature, xOpts.TopP, xOpts.Seed)
	}
	if !slices.Equal(xParity.Forwarded, []string{"base_url", "json_output"}) {
		t.Errorf("Codex parity.Forwarded = %v, want [base_url json_output]", xParity.Forwarded)
	}
	if !slices.Equal(xParity.Unsupported, []string{"max_steps", "seed", "temperature", "top_p"}) {
		t.Errorf("Codex parity.Unsupported = %v, want [max_steps seed temperature top_p]", xParity.Unsupported)
	}
}

// Codex has no step limit; without a local endpoint there is no proxy to apply one.
func TestCodexStepLimitIsNotClaimedWithoutTheProxy(t *testing.T) {
	_, parity := codexDriverOptions("/usr/bin/codex", "/tmp/sandbox", EpisodeRequest{MaxSteps: 15})
	if slices.Contains(parity.Forwarded, "max_steps") || !slices.Contains(parity.Unsupported, "max_steps") {
		t.Fatalf("parity = %+v, want max_steps unsupported", parity)
	}
}

func TestPeerThatQuitsBeforeItsFirstModelCallNeverStarted(t *testing.T) {
	bin := writeShFake(t, filepath.Join(t.TempDir(), "fake-opencode"),
		"#!/bin/sh\n"+
			"if [ \"$1\" = \"--version\" ]; then echo 'opencode 0.9.0'; exit 0; fi\n"+
			"if [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then echo 'Usage: opencode run --model <id>'; exit 0; fi\n"+
			"echo 'unknown config key' >&2; exit 1\n")
	drv, err := ResolveDriver("opencode", DriverFactoryConfig{Binaries: map[string]string{"opencode": bin}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task: Task{Instruction: "Fix bug"}, SandboxDir: t.TempDir(), Provider: "local", Model: "m",
		BaseURL: "http://127.0.0.1:8080/v1", MaxSteps: 10, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	if out.StopReason != "start_error" {
		t.Fatalf("StopReason = %q, want start_error", out.StopReason)
	}
}

// OpenHands without settings prints a hint and exits 0. Scoring that as a finished
// turn would count a harness fault as a failure to solve the task.
func TestPeerThatExitsCleanlyWithoutAModelCallNeverStarted(t *testing.T) {
	bin := writeShFake(t, filepath.Join(t.TempDir(), "fake-openhands"),
		"#!/bin/sh\n"+
			"if [ \"$1\" = \"--version\" ]; then echo 'openhands 1.21.0'; exit 0; fi\n"+
			"if [ \"$1\" = \"--help\" ]; then echo 'usage: openhands --headless --task TASK --override-with-envs'; exit 0; fi\n"+
			"echo 'Headless mode requires existing settings.'; exit 0\n")
	drv, err := ResolveDriver("openhands", DriverFactoryConfig{Binaries: map[string]string{"openhands": bin}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task: Task{Instruction: "Fix bug"}, SandboxDir: t.TempDir(), Provider: "local", Model: "m",
		BaseURL: "http://127.0.0.1:8080/v1", MaxSteps: 10, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	if out.StopReason != "start_error" || out.Finished {
		t.Fatalf("StopReason = %q, Finished = %v, want start_error and false", out.StopReason, out.Finished)
	}
}

// Options were probed again before every episode, so one slow answer on a busy
// machine ended the whole run.
func TestPeerOptionsAreProbedOncePerRun(t *testing.T) {
	seen := filepath.Join(t.TempDir(), "probed")
	bin := writeShFake(t, filepath.Join(t.TempDir(), "fake-opencode"),
		"#!/bin/sh\n"+
			"if [ \"$1\" = \"--version\" ]; then echo 'opencode 1.0'; exit 0; fi\n"+
			"if [ \"$2\" = \"--help\" ]; then [ -e "+seen+" ] && exit 1; : > "+seen+"; echo '--model'; exit 0; fi\n"+
			"echo done\n")
	drv, err := ResolveDriver("opencode", DriverFactoryConfig{Binaries: map[string]string{"opencode": bin}})
	if err != nil {
		t.Fatal(err)
	}
	if probe := drv.Probe(context.Background()); !probe.Available {
		t.Fatalf("probe: %+v", probe)
	}
	if _, err := drv.RunEpisode(context.Background(), EpisodeRequest{SandboxDir: t.TempDir(), Model: "m", Timeout: 5 * time.Second}); err != nil {
		t.Fatalf("RunEpisode probed again: %v", err)
	}
}

// OpenCode sends a failed edit back to the model as plain text, so the proxy counts
// no error; its own event stream says status "error".
func TestToolErrorsThePeerReportsAreNotHiddenByTheProxy(t *testing.T) {
	event := `{"type":"tool_use","part":{"tool":"edit","state":{"status":"error","error":"Could not find oldString"}}}`
	parsed := newMissingDriverOutcome()
	parseGenericCLIMetrics(event+"\n"+event, "", &parsed)

	proxy := &accountingProxy{steps: 3, toolCalls: 2}
	out := newMissingDriverOutcome()
	proxy.MergeInto(&out)
	mergeFallbackOutcome(&out, parsed)
	if out.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d after the peer's events, want 2", out.ToolErrors)
	}

	// Drivers that parse first and merge the proxy second.
	proxy.MergeInto(&parsed)
	if parsed.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d after the proxy, want 2", parsed.ToolErrors)
	}
}

func TestPeerDriverDisclosesUnsupportedParametersWhenOptionalFlagsAbsent(t *testing.T) {
	temp := 0.1
	topP := 0.8
	seed := 9
	tmp := t.TempDir()
	argsLog := filepath.Join(tmp, "args.txt")
	bin := writeShFake(t, filepath.Join(tmp, "fake-opencode"),
		"#!/bin/sh\n"+
			"if [ \"$1\" = \"--version\" ]; then echo 'opencode 0.9.0'; exit 0; fi\n"+
			"if [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then echo 'Usage: opencode run --model <id>'; exit 0; fi\n"+
			"printf '%s\\n' \"$@\" > \""+argsLog+"\"\n"+
			"echo 'done'\n")
	drv, err := ResolveDriver("opencode", DriverFactoryConfig{Binaries: map[string]string{"opencode": bin}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task:        Task{Instruction: "Fix bug"},
		SandboxDir:  t.TempDir(),
		Provider:    "local",
		Model:       "m",
		BaseURL:     "http://127.0.0.1:8080/v1",
		MaxSteps:    10,
		Temperature: &temp,
		TopP:        &topP,
		Seed:        &seed,
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	if out.ParameterParity == nil {
		t.Fatal("expected ParameterParity to be populated")
	}
	if !slices.Equal(out.ParameterParity.Forwarded, []string{"base_url"}) {
		t.Errorf("Forwarded = %v, want [base_url]", out.ParameterParity.Forwarded)
	}
	if !slices.Equal(out.ParameterParity.Unsupported, []string{"json_output"}) {
		t.Errorf("Unsupported = %v, want [json_output]", out.ParameterParity.Unsupported)
	}
	if !slices.Equal(out.ParameterParity.EnforcedByProxy, []string{"max_steps", "seed", "temperature", "top_p"}) {
		t.Errorf("EnforcedByProxy = %v, want [max_steps seed temperature top_p]", out.ParameterParity.EnforcedByProxy)
	}
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"--format", "--max-steps", "--temperature", "--top-p", "--seed"} {
		if strings.Contains(string(rawArgs), forbidden) {
			t.Errorf("unprobed flag %s was passed to opencode:\n%s", forbidden, string(rawArgs))
		}
	}
}
