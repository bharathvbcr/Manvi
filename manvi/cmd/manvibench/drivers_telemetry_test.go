package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
)

func TestScopedDriverEnvForwardsOnlyActiveProviderAndPreservesChildenvInherit(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-test-secret")
	t.Setenv("GEMINI_API_KEY", "sk-gemini-test-secret")
	t.Setenv("XAI_API_KEY", "sk-xai-test-secret")

	// Guardrail: childenv.Inherit() must still strip every provider key.
	inherited := envSliceToMap(childenv.Inherit())
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if _, ok := inherited[k]; ok {
			t.Fatalf("childenv.Inherit() leaked %s", k)
		}
	}

	// Scoped pass-through for anthropic forwards ONLY Anthropic keys.
	ant := envSliceToMap(scopedDriverEnv("anthropic"))
	if ant["ANTHROPIC_API_KEY"] != "sk-ant-test-secret" {
		t.Fatalf("scopedDriverEnv(anthropic) missing ANTHROPIC_API_KEY: %q", ant["ANTHROPIC_API_KEY"])
	}
	for _, k := range []string{"OPENAI_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if _, ok := ant[k]; ok {
			t.Fatalf("scopedDriverEnv(anthropic) leaked unrelated key %s", k)
		}
	}

	// Scoped pass-through for openai forwards ONLY OPENAI_API_KEY.
	oai := envSliceToMap(scopedDriverEnv("openai"))
	if oai["OPENAI_API_KEY"] != "sk-openai-test-secret" {
		t.Fatalf("scopedDriverEnv(openai) missing OPENAI_API_KEY")
	}
	if _, ok := oai["ANTHROPIC_API_KEY"]; ok {
		t.Fatalf("scopedDriverEnv(openai) leaked ANTHROPIC_API_KEY")
	}

	// Replay forwards NO provider keys.
	rep := envSliceToMap(scopedDriverEnv("replay"))
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY"} {
		if _, ok := rep[k]; ok {
			t.Fatalf("scopedDriverEnv(replay) leaked %s", k)
		}
	}
}

func TestManviCLIDriverForwardsFlagsCredentialsAndTelemetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binary needs POSIX /bin/sh")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-cli-secret")
	t.Setenv("OPENAI_API_KEY", "sk-openai-must-not-leak")

	envDump := filepath.Join(t.TempDir(), "env.txt")
	script := writeScript(t, "manvi", `
if [ "$1" = "--version" ]; then echo "manvi 1.0.0"; exit 0; fi
env > "`+envDump+`"
echo '{"type":"session.start","model":"claude-sonnet-4-6"}'
echo '{"type":"tool.call","name":"read_file"}'
echo '{"type":"turn.end","steps":3,"input_tokens":1200,"output_tokens":340,"cost_usd":0.015,"model":"claude-sonnet-4-6"}'
`)

	reg, err := harnessrun.BuildFlagRegistry(map[string]string{
		flags.LLMDefaultProvider:        "anthropic",
		flags.LLMEffort:                 "high",
		flags.LLMLocalTemperature:       "0.2",
		flags.LLMLocalTopP:              "0.9",
		flags.LLMLocalContextWindow:     "32768",
		flags.LLMLocalMaxOutputTokens:   "4096",
		flags.LLMLocalSeed:              "7",
		flags.LLMLocalSupportsReasoning: "true",
	})
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}

	drv := &ManviCLIDriver{Binary: script}
	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "fix it"},
		SandboxDir: t.TempDir(),
		Provider:   "anthropic",
		Model:      "claude-sonnet-4-6",
		MaxSteps:   8,
		Timeout:    10 * time.Second,
		Effort:     "high",
		Flags:      reg,
	})
	if err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	if !out.Finished || out.StopReason != "end_turn" {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	if out.Steps != 3 || out.StepsUnmeasured || out.PromptTokens != 1200 || out.PromptTokensUnmeasured || out.OutputTokens != 340 || out.OutputTokensUnmeasured {
		t.Fatalf("unexpected telemetry: steps=%d(unm=%v) prompt=%d(unm=%v) out=%d(unm=%v)",
			out.Steps, out.StepsUnmeasured, out.PromptTokens, out.PromptTokensUnmeasured, out.OutputTokens, out.OutputTokensUnmeasured)
	}

	rawEnv, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatalf("read env dump: %v", err)
	}
	envText := string(rawEnv)
	for _, want := range []string{
		"ANTHROPIC_API_KEY=sk-ant-cli-secret",
		"MANVI_LLM_PROVIDER_DEFAULT=anthropic",
		"MANVI_LLM_TIER_MAIN=claude-sonnet-4-6",
		"MANVI_LLM_EFFORT=high",
		"MANVI_LLM_LOCAL_TEMPERATURE=0.2",
		"MANVI_LLM_LOCAL_TOP_P=0.9",
		"MANVI_LLM_LOCAL_CONTEXT_WINDOW=32768",
		"MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS=4096",
		"MANVI_LLM_LOCAL_SEED=7",
	} {
		if !strings.Contains(envText, want) {
			t.Errorf("manvi-cli env missing %q", want)
		}
	}
	if strings.Contains(envText, "OPENAI_API_KEY=") {
		t.Errorf("manvi-cli env leaked OPENAI_API_KEY")
	}
}

func TestGenericCLIDriverAiderAndPiTelemetryAndNullUnmeasured(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script mock binary needs POSIX /bin/sh")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-aider-secret")
	t.Setenv("GEMINI_API_KEY", "sk-gem-must-not-leak")

	// 1. Aider with structured Tokens/Cost/Model output.
	aiderEnvFile := filepath.Join(t.TempDir(), "aider-env.txt")
	aiderBin := writeScript(t, "aider", `
if [ "$1" = "--version" ]; then echo "aider 0.86.1"; exit 0; fi
env > "`+aiderEnvFile+`"
echo "Model: anthropic/claude-sonnet-4-6 with diff edit format"
echo "Tokens: 4.2k sent, 512 received. Cost: \$0.02 message, \$0.02 session."
echo "Tokens: 1,800 sent, 288 received. Cost: \$0.01 message, \$0.03 session."
`)
	aiderDrv, err := ResolveDriver("aider", DriverFactoryConfig{Binaries: map[string]string{"aider": aiderBin}})
	if err != nil {
		t.Fatal(err)
	}
	aOut, err := aiderDrv.RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "fix"},
		SandboxDir: t.TempDir(),
		Provider:   "anthropic",
		Model:      "claude-sonnet-4-6",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("aider RunEpisode: %v", err)
	}
	if aOut.PromptTokens != 6000 || aOut.OutputTokens != 800 || aOut.Steps != 2 || aOut.CostUSD != 0.03 {
		t.Fatalf("aider parsed telemetry = (prompt=%d, out=%d, steps=%d, cost=%v), want (6000, 800, 2, 0.03)",
			aOut.PromptTokens, aOut.OutputTokens, aOut.Steps, aOut.CostUSD)
	}
	if aOut.StepsUnmeasured || aOut.PromptTokensUnmeasured || aOut.OutputTokensUnmeasured {
		t.Fatalf("aider measured fields unexpectedly marked unmeasured: %+v", aOut)
	}
	aEnvRaw, _ := os.ReadFile(aiderEnvFile)
	if !strings.Contains(string(aEnvRaw), "ANTHROPIC_API_KEY=sk-ant-aider-secret") {
		t.Errorf("aider missing active ANTHROPIC_API_KEY")
	}
	if strings.Contains(string(aEnvRaw), "GEMINI_API_KEY=") {
		t.Errorf("aider leaked unrelated GEMINI_API_KEY")
	}

	// 2. Pi with NDJSON output.
	piBin := writeScript(t, "pi", `
if [ "$1" = "--version" ]; then echo "pi 1.2.3"; exit 0; fi
echo '{"type":"tool_execution_start","toolName":"bash"}'
echo '{"type":"tool_execution_end","toolName":"bash","isError":false}'
echo '{"type":"message_end","message":{"model":"claude-sonnet-4-6","usage":{"input":900,"output":250,"cost":{"total":0.011}}}}'
echo '{"type":"turn_end"}'
`)
	piDrv, err := ResolveDriver("pi", DriverFactoryConfig{Binaries: map[string]string{"pi": piBin}})
	if err != nil {
		t.Fatal(err)
	}
	pOut, err := piDrv.RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "fix"},
		SandboxDir: t.TempDir(),
		Provider:   "anthropic",
		Model:      "claude-sonnet-4-6",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("pi RunEpisode: %v", err)
	}
	if pOut.PromptTokens != 900 || pOut.OutputTokens != 250 || pOut.Steps != 1 || pOut.ToolCalls != 1 || pOut.CostUSD != 0.011 {
		t.Fatalf("pi parsed telemetry = (prompt=%d, out=%d, steps=%d, calls=%d, cost=%v)",
			pOut.PromptTokens, pOut.OutputTokens, pOut.Steps, pOut.ToolCalls, pOut.CostUSD)
	}

	// 3. Unmeasured metrics serialize as JSON null, never synthetic 0.
	silentBin := writeScript(t, "pi-silent", `
if [ "$1" = "--version" ]; then echo "pi 1.2.3"; exit 0; fi
echo "plain text without telemetry"
`)
	silentDrv, _ := ResolveDriver("pi", DriverFactoryConfig{Binaries: map[string]string{"pi": silentBin}})
	sOut, err := silentDrv.RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "t1"}, Instruction: "fix"},
		SandboxDir: t.TempDir(),
		Provider:   "anthropic",
		Model:      "claude-sonnet-4-6",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !sOut.StepsUnmeasured || !sOut.PromptTokensUnmeasured || !sOut.OutputTokensUnmeasured {
		t.Fatalf("expected unmeasured flags for silent CLI: %+v", sOut)
	}
	row := EpisodeRow{
		Task:                   "t1",
		Rep:                    0,
		Passed:                 true,
		StepsUnmeasured:        sOut.StepsUnmeasured,
		PromptTokensUnmeasured: sOut.PromptTokensUnmeasured,
		OutputTokensUnmeasured: sOut.OutputTokensUnmeasured,
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"steps", "prompt_tokens", "output_tokens"} {
		if decoded[field] != nil {
			t.Errorf("unmeasured %s serialized as %#v, want nil (JSON null)", field, decoded[field])
		}
	}
}

func TestDrainManagedSessionPopulatesTokensStepsAndFailsModelMismatch(t *testing.T) {
	events := []codingagent.Event{
		{Text: "working", PromptTokens: 1100, OutputTokens: 220},
		{Status: "completed", PromptTokens: 1500, OutputTokens: 350, Steps: 4, CostUSD: 0.04},
	}
	idx := 0
	next := func(context.Context) (codingagent.Event, error) {
		if idx >= len(events) {
			return codingagent.Event{}, io.EOF
		}
		ev := events[idx]
		idx++
		return ev, nil
	}
	out, err := drainManagedSession(
		context.Background(),
		time.Now(),
		"claude-sonnet-4-6",
		func() codingagent.Effective { return codingagent.Effective{Model: "claude-sonnet-4-6-20260514"} },
		next,
		func(context.Context, codingagent.Request, codingagent.Response) error { return nil },
		func() (codingagent.Exit, error) { return codingagent.Exit{Code: 0}, nil },
	)
	if err != nil {
		t.Fatalf("drainManagedSession: %v", err)
	}
	if !out.Finished || out.StopReason != "end_turn" {
		t.Fatalf("unexpected stop: %+v", out)
	}
	if out.PromptTokens != 1500 || out.OutputTokens != 350 || out.Steps != 4 || out.StepsUnmeasured || out.PromptTokensUnmeasured || out.OutputTokensUnmeasured {
		t.Fatalf("unexpected telemetry: %+v", out)
	}

	// Now verify model mismatch fails explicitly.
	idx = 0
	mismatchOut, err := drainManagedSession(
		context.Background(),
		time.Now(),
		"claude-sonnet-4-6",
		func() codingagent.Effective { return codingagent.Effective{Model: "claude-opus-4-6"} },
		next,
		func(context.Context, codingagent.Request, codingagent.Response) error { return nil },
		func() (codingagent.Exit, error) { return codingagent.Exit{Code: 0}, nil },
	)
	if err != nil {
		t.Fatalf("drainManagedSession mismatch: %v", err)
	}
	if mismatchOut.Finished || mismatchOut.StopReason != "model_mismatch" || mismatchOut.ExitCode == 0 {
		t.Fatalf("expected explicit model_mismatch failure, got %+v", mismatchOut)
	}
	if len(mismatchOut.Errors) == 0 || !strings.Contains(mismatchOut.Errors[0], "model_mismatch") {
		t.Fatalf("expected model_mismatch error detail, got %v", mismatchOut.Errors)
	}
}

func TestRenderHeadToHeadMarkdownIncludesComparePyLink(t *testing.T) {
	md := RenderHeadToHeadMarkdown(HeadToHeadReport{
		Tag:                "h2h-test",
		ScheduleMode:       "rotate",
		Repeat:             2,
		Tasks:              []string{"binsearch"},
		ActiveHarnesses:    []string{"manvi", "claude"},
		CompareSummaryPath: "/tmp/results/run/compare.json",
		CompareCommand:     "MH_RESULTS=/tmp/results python3 bench/compare.py --tag h2h-test --reference-config manvi --json-out /tmp/results/run/compare.json",
	})
	if !strings.Contains(md, "## Statistical Comparison") {
		t.Fatalf("missing Statistical Comparison section:\n%s", md)
	}
	if !strings.Contains(md, "bench/compare.py --tag h2h-test --reference-config manvi") {
		t.Fatalf("missing compare.py command:\n%s", md)
	}
	if !strings.Contains(md, "/tmp/results/run/compare.json") {
		t.Fatalf("missing compare summary path:\n%s", md)
	}
}

func TestRunnerFailsEpisodeOnModelMismatchAndStampsEffectiveModel(t *testing.T) {
	tmp := t.TempDir()
	goodDrv := &modelReportingMockDriver{name: "manvi", model: "claude-sonnet-4-6", promptTok: 500, outTok: 120, steps: 2}
	badDrv := &modelReportingMockDriver{name: "claude", model: "claude-opus-4-6", promptTok: 600, outTok: 150, steps: 3}

	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        repoBenchRoot(t),
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Model:            "claude-sonnet-4-6",
		Tag:              "mismatch-test",
		Tasks:            []string{"binsearch"},
		Harnesses:        []string{"manvi", "claude"},
		DriverOverrides:  map[string]HarnessDriver{"manvi": goodDrv, "claude": badDrv},
		Repeat:           1,
		AllowUncontained: true,
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Verify claude episode failed explicitly due to model_mismatch and stamped effective_model.
	claudeSummaryRaw, err := os.ReadFile(filepath.Join(res.OutDir, "claude", "summary.json"))
	if err != nil {
		t.Fatalf("read claude summary: %v", err)
	}
	var claudeSummary map[string]any
	if err := json.Unmarshal(claudeSummaryRaw, &claudeSummary); err != nil {
		t.Fatal(err)
	}
	if claudeSummary["effective_model"] != "claude-opus-4-6" {
		t.Errorf("claude effective_model = %v, want claude-opus-4-6", claudeSummary["effective_model"])
	}
	rows, _ := claudeSummary["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("claude rows = %d, want 1", len(rows))
	}
	r0 := rows[0].(map[string]any)
	if r0["passed"] != false || r0["stop_reason"] != "model_mismatch" || r0["model_mismatch"] != true {
		t.Errorf("expected failed model_mismatch row, got %+v", r0)
	}

	// Verify report.md links compare.py.
	reportRaw, err := os.ReadFile(res.ReportPath)
	if err != nil {
		t.Fatalf("read report.md: %v", err)
	}
	if !strings.Contains(string(reportRaw), "bench/compare.py") {
		t.Errorf("report.md does not link bench/compare.py:\n%s", string(reportRaw))
	}
}

type modelReportingMockDriver struct {
	name      string
	model     string
	promptTok int
	outTok    int
	steps     int
}

func (m *modelReportingMockDriver) Name() string                      { return m.name }
func (m *modelReportingMockDriver) ManagesOwnSandbox() bool           { return true }
func (m *modelReportingMockDriver) Probe(context.Context) DriverProbe { return DriverProbe{Available: true, Binary: "/mock/" + m.name, Version: "1.0.0"} }
func (m *modelReportingMockDriver) RunEpisode(_ context.Context, _ EpisodeRequest) (DriverOutcome, error) {
	return DriverOutcome{
		WallS:        0.5,
		ExitCode:     0,
		Finished:     true,
		StopReason:   "end_turn",
		Steps:        m.steps,
		PromptTokens: m.promptTok,
		OutputTokens: m.outTok,
		Model:        m.model,
	}, nil
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}
