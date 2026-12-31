package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestLoadAll19Tasks(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tasks, err := LoadTasks(filepath.Join(benchRoot, "tasks"), nil)
	if err != nil {
		t.Fatalf("LoadTasks: %v", err)
	}
	if len(tasks) != 19 {
		t.Fatalf("loaded %d tasks, want 19", len(tasks))
	}
}

func TestEndToEndManvibenchBinsearchAndComparePy(t *testing.T) {
	useTestDCStore(t)
	skipWithoutHiddenTestChecker(t, "")
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	fixedCode := `def search_range(nums, target):
    """Return (first, last) indices of target in sorted nums, or (-1, -1)."""
    lo, hi = 0, len(nums)
    while lo < hi:
        mid = (lo + hi) // 2
        if nums[mid] < target:
            lo = mid + 1
        else:
            hi = mid
    first = lo
    if first >= len(nums) or nums[first] != target:
        return (-1, -1)
    lo, hi = first, len(nums)
    while lo < hi:
        mid = (lo + hi) // 2
        if nums[mid] <= target:
            lo = mid + 1
        else:
            hi = mid
    return (first, lo - 1)
`
	readArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py"})
	writeArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py", "content": fixedCode})

	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:          "replay",
			Model:             "replay-test-model",
			ContextWindow:     65536,
			MaxOutputTokens:   8192,
			SupportsTools:     true,
			SupportsReasoning: true,
			EffortLevels:      []string{"low", "medium", "high"},
		}},
		Turns: []replay.Turn{
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-1", Name: "devcouncil_read_file", Arguments: readArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 200, OutputTokens: 30},
			},
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-2", Name: "devcouncil_write_file", Arguments: writeArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 350, OutputTokens: 120},
			},
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.TextBlock{Text: "Fixed the off-by-one bug in searchlib.py."},
					},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 400, OutputTokens: 25},
			},
		},
	})

	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-test-model",
		ConfigName:       "manvi",
		Tag:              "e2e",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		Effort:           "low",
		EffortCeiling:    "high",
		AllowUncontained: !hasLiveOSBackend(),
		Transcripts:      true,
		Out:              &outBuf,
		Notes:            &notesBuf,
		ProviderOverride: provider,
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if res.EpisodesWritten != 1 {
		t.Fatalf("EpisodesWritten = %d, want 1", res.EpisodesWritten)
	}

	// Verify {task}.rep0.json exists and contains standard + Go-internal telemetry.
	epPath := filepath.Join(res.OutDir, "binsearch.rep0.json")
	epRaw, err := os.ReadFile(epPath)
	if err != nil {
		t.Fatalf("read %s: %v", epPath, err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(epRaw, &ep); err != nil {
		t.Fatalf("parse episode JSON: %v", err)
	}
	if !ep.Row.Passed {
		t.Fatalf("expected binsearch to pass hidden-test verification, got passed=false; verify_output=%s", ep.VerifyOutput)
	}
	if ep.Row.Steps != 3 {
		t.Errorf("Row.Steps = %d, want 3", ep.Row.Steps)
	}
	if ep.Row.ToolCalls != 2 {
		t.Errorf("Row.ToolCalls = %d, want 2", ep.Row.ToolCalls)
	}
	if ep.Row.PromptTokens != 950 || ep.Row.OutputTokens != 175 {
		t.Errorf("tokens = (%d, %d), want (950, 175)", ep.Row.PromptTokens, ep.Row.OutputTokens)
	}
	if ep.Manvi.Bus.PreStepCount != 3 || ep.Manvi.Bus.ToolsDispatchingCount != 2 || ep.Manvi.Bus.TurnStoppingCount != 1 {
		t.Errorf("unexpected bus telemetry: %+v", ep.Manvi.Bus)
	}
	if ep.Manvi.Effort.From != "low" || ep.Manvi.Effort.To != "low" {
		t.Errorf("unexpected effort telemetry: %+v", ep.Manvi.Effort)
	}

	// Verify summary.json exists and no temp files were left behind.
	summaryPath := filepath.Join(res.OutDir, "summary.json")
	if _, err := os.Stat(summaryPath); err != nil {
		t.Fatalf("missing summary.json: %v", err)
	}
	// Verify raw NDJSON transcript was persisted for offline ergonomics re-scoring
	// (the run sets Transcripts: true; transcripts are opt-in).
	transcriptPath := filepath.Join(res.OutDir, "transcripts", "binsearch.rep0.ndjson")
	transcriptRaw, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("missing raw transcript %s: %v", transcriptPath, err)
	}
	transcriptText := string(transcriptRaw)
	for _, wantKind := range []string{`"kind":"session.start"`, `"kind":"tool.start"`, `"kind":"tool.result"`, `"kind":"turn.usage"`} {
		if !strings.Contains(transcriptText, wantKind) {
			t.Errorf("transcript %s missing %s:\n%s", transcriptPath, wantKind, transcriptText)
		}
	}
	entries, err := os.ReadDir(res.OutDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file in cell dir: %s", e.Name())
		}
	}

	// Verify bench/compare.py loads our manvibench cell cleanly.
	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"))
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed on manvibench cell: %v\noutput:\n%s", err, string(cmpOut))
	}
	if !strings.Contains(string(cmpOut), "replay-test-model") {
		t.Errorf("compare.py output did not list replay-test-model:\n%s", string(cmpOut))
	}
}

func TestCollectTelemetryCapturesCompactionPolicyRungsAndSubAgents(t *testing.T) {
	log := session.NewLog()
	_, _ = log.Append(session.ToolResultCompacted, session.CompactionData{ToolCallID: "c1", Text: "[short]"})
	_, _ = log.Append(session.HistoryEvicted, session.EvictionData{FromSeq: 1, ThroughSeq: 2, OmittedMessages: 2, Notice: "[evicted]"})
	_, _ = log.Append(session.ContextOverflow, session.OverflowData{EstimatedTokens: 40000, Threshold: 32000, ContextWindow: 32768})
	_, _ = log.Append(session.PolicyDenied, session.DenialData{Tool: "devcouncil_write_file", Rule: "secret-path", Severity: "hard"})
	_, _ = log.Append(session.PolicyQualified, session.QualificationData{Tool: "devcouncil_write_file", Rule: "scope-warn", Severity: "warn"})
	_, _ = log.Append(session.GrantApplied, session.GrantData{GrantID: "g1", Rule: "secret-path", Target: "devcouncil_write_file"})

	meter := &SubAgentMeter{}
	meter.Add(devcouncil.SubAgentUsage{
		Model:        "anthropic/claude-haiku",
		InputTokens:  500,
		OutputTokens: 120,
		CostNanoUSD:  4200,
	})
	outcome := agent.Outcome{
		Steps:        4,
		ToolCalls:    5,
		Denied:       1,
		Qualified:    1,
		EffortFrom:   "low",
		EffortTo:     "medium",
		EffortRaised: 1,
	}
	tel, _, _ := CollectTelemetry(outcome, log, &BusTelemetry{}, meter)
	if tel.Compactions.ToolResultsCompacted != 1 || tel.Compactions.HistoriesEvicted != 1 || tel.Compactions.ContextOverflows != 1 {
		t.Fatalf("unexpected compaction telemetry: %+v", tel.Compactions)
	}
	if tel.PolicyRungs["hard"] != 1 || tel.PolicyRungs["warn"] != 1 || tel.PolicyRungs["grant_applied"] != 1 {
		t.Fatalf("unexpected policy rungs: %+v", tel.PolicyRungs)
	}
	if tel.Effort.From != "low" || tel.Effort.To != "medium" || tel.Effort.Raised != 1 {
		t.Fatalf("unexpected effort telemetry: %+v", tel.Effort)
	}
	if tel.SubAgents.Invocations != 1 || tel.SubAgents.PromptTokens != 500 || tel.SubAgents.OutputTokens != 120 {
		t.Fatalf("unexpected sub-agent telemetry: %+v", tel.SubAgents)
	}
}

func TestLocalResidencyRefusesConflictingModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			_, _ = w.Write([]byte(`{"models":[{"name":"other-model:27b"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	if err := CheckLocalResidency(context.Background(), tmp, srv.URL, "target-model:7b", false); err == nil {
		t.Fatal("expected CheckLocalResidency to refuse when another local model is resident")
	}
	if err := CheckLocalResidency(context.Background(), tmp, srv.URL, "other-model:27b", false); err != nil {
		t.Fatalf("expected same resident model to be allowed, got: %v", err)
	}
	if err := CheckLocalResidency(context.Background(), tmp, srv.URL, "target-model:7b", true); err != nil {
		t.Fatalf("expected share-gpu=true to allow 1 peer model, got: %v", err)
	}
}

func TestCollectTelemetryCapturesDecodingMalformedAndPanicked(t *testing.T) {
	log := session.NewLog()
	_, _ = log.Append(session.DecodingCompensated, session.DecodingData{
		FallbackFormat:        "xml_tool_call",
		ArgumentsRepaired:     true,
		DuplicateIDsRefused:   true,
		ReasoningReclassified: true,
		PrefillDisproved:      true,
		UnknownKinds:          []string{"custom_block"},
		UnknownKindsMore:      2,
	})
	_, _ = log.Append(session.DecodingCompensated, session.DecodingData{
		FallbackFormat:    "xml_tool_call",
		ArgumentsRepaired: true,
	})
	_, _ = log.Append(session.MalformedToolCall, session.MalformedCallData{
		ToolCallID: "c1",
		Tool:       "read_file",
		Reason:     "truncated_json",
	})
	_, _ = log.Append(session.MalformedToolCall, session.MalformedCallData{
		ToolCallID: "c2",
		Tool:       "write_file",
		Reason:     "missing_name",
	})
	_, _ = log.Append(session.MalformedRecovery, session.MalformedRecoveryData{
		Action: "narrow_surface",
	})
	_, _ = log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID: "c3",
		Text:       "permission denied",
		IsError:    true,
	})

	outcome := agent.Outcome{
		Steps:                    3,
		ToolCalls:                4,
		Malformed:                2,
		MalformedExhausted:       true,
		MalformedExhaustedReason: "consecutive",
		ToolSurfaceNarrowed:      true,
		Panicked:                 1,
		Decoding: llm.DecodingReport{
			FallbackFormat:        "xml_tool_call",
			ArgumentsRepaired:     true,
			DuplicateIDsRefused:   true,
			ReasoningReclassified: true,
			PrefillDisproved:      true,
			UnknownKinds:          []string{"custom_block"},
			UnknownKindsMore:      2,
		},
	}

	tel, toolErrors, errSamples := CollectTelemetry(outcome, log, &BusTelemetry{}, &SubAgentMeter{})
	if toolErrors != 1 || len(errSamples) != 1 {
		t.Fatalf("toolErrors=%d errSamples=%v, want 1 error", toolErrors, errSamples)
	}
	if tel.Loop.MalformedExhaustedReason != "consecutive" || tel.Loop.Panicked != 1 || tel.Loop.Decoding.FallbackFormat != "xml_tool_call" {
		t.Fatalf("unexpected LoopTelemetry: %+v", tel.Loop)
	}
	tc := tel.ToolCalls
	if tc.MalformedCalls != 2 || !tc.MalformedExhausted || tc.MalformedExhaustedReason != "consecutive" || !tc.ToolSurfaceNarrowed {
		t.Fatalf("unexpected malformed fields: %+v", tc)
	}
	if tc.FallbackParses != 2 || tc.FallbackFormats["xml_tool_call"] != 2 {
		t.Fatalf("unexpected fallback fields: %+v", tc)
	}
	if tc.ArgumentsRepaired != 2 || tc.DuplicateIDsRefused != 1 || tc.ReasoningReclassified != 1 || tc.PrefillDisproved != 1 || tc.UnknownKinds != 3 {
		t.Fatalf("unexpected decoding compensation counts: %+v", tc)
	}
	if tc.ExecutionErrors != 1 || tc.Panicked != 1 {
		t.Fatalf("unexpected execution/panicked counts: %+v", tc)
	}
	if tc.MalformedReasons["truncated_json"] != 1 || tc.MalformedReasons["missing_name"] != 1 {
		t.Fatalf("unexpected malformed_reasons: %+v", tc.MalformedReasons)
	}

	// Verify backfill from outcome.Decoding when session.Log is nil.
	telNoLog, _, _ := CollectTelemetry(outcome, nil, &BusTelemetry{}, &SubAgentMeter{})
	if telNoLog.ToolCalls.FallbackParses != 1 || telNoLog.ToolCalls.ArgumentsRepaired != 1 || telNoLog.ToolCalls.UnknownKinds != 3 {
		t.Fatalf("expected outcome.Decoding backfill with nil log, got: %+v", telNoLog.ToolCalls)
	}
}

func TestBuildSummaryAggregatesToolCallTelemetryForNewAndLegacyRows(t *testing.T) {
	dir := t.TempDir()
	// New-format episode with tool_call_telemetry.
	epNew := map[string]any{
		"model":    "m",
		"config":   map[string]any{"name": "manvi"},
		"task":     "alpha",
		"protocol": map[string]any{"max_steps": 10},
		"run":      map[string]any{"tag": "t"},
		"row": map[string]any{
			"task":          "alpha",
			"rep":           0,
			"passed":        true,
			"tool_calls":    4,
			"tool_errors":   1,
			"wall_s":        1.0,
			"prompt_tokens": 100,
			"output_tokens": 20,
			"tool_call_telemetry": map[string]any{
				"malformed_calls":     1,
				"fallback_parses":     2,
				"arguments_repaired":  1,
				"execution_errors":    1,
				"fallback_formats":    map[string]any{"xml_tool_call": 2},
				"malformed_reasons":   map[string]any{"truncated_json": 1},
				"malformed_exhausted": false,
			},
		},
	}
	// Legacy manvibench episode with only manvi.loop (no tool_call_telemetry).
	epLegacy := map[string]any{
		"model":    "m",
		"config":   map[string]any{"name": "manvi"},
		"task":     "beta",
		"protocol": map[string]any{"max_steps": 10},
		"run":      map[string]any{"tag": "t"},
		"row": map[string]any{
			"task":          "beta",
			"rep":           0,
			"passed":        false,
			"tool_calls":    4,
			"tool_errors":   0,
			"wall_s":        2.0,
			"prompt_tokens": 200,
			"output_tokens": 30,
			"manvi": map[string]any{
				"loop": map[string]any{
					"malformed":             1,
					"malformed_exhausted":   true,
					"tool_surface_narrowed": true,
					"panicked":              1,
				},
			},
		},
	}
	if err := WriteJSONAtomic(filepath.Join(dir, "alpha.rep0.json"), epNew); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(dir, "beta.rep0.json"), epLegacy); err != nil {
		t.Fatal(err)
	}

	summary, err := BuildSummary(dir, "m", map[string]any{"name": "manvi"}, map[string]any{"max_steps": 10}, nil)
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	agg, ok := summary["tool_call_telemetry"].(ToolCallTelemetry)
	if !ok {
		t.Fatalf("expected ToolCallTelemetry in summary, got %T", summary["tool_call_telemetry"])
	}
	// Total calls = 8, malformed = 2 -> total attempts = 10.
	if agg.MalformedCalls != 2 || agg.FallbackParses != 2 || agg.ArgumentsRepaired != 1 || agg.Panicked != 1 || !agg.MalformedExhausted || !agg.ToolSurfaceNarrowed {
		t.Fatalf("unexpected aggregated telemetry: %+v", agg)
	}
	if got := asFloat(summary["malformed_rate_per_call"]); got < 0.199 || got > 0.201 {
		t.Errorf("malformed_rate_per_call = %v, want 0.2", got)
	}
	if got := asFloat(summary["fallback_rate_per_call"]); got < 0.199 || got > 0.201 {
		t.Errorf("fallback_rate_per_call = %v, want 0.2", got)
	}
	if got := asFloat(summary["repair_rate_per_call"]); got < 0.099 || got > 0.101 {
		t.Errorf("repair_rate_per_call = %v, want 0.1", got)
	}
}

var expectedProtocolKeys = []string{
	"max_steps",
	"max_wall",
	"num_ctx",
	"num_predict",
	"temperature",
	"top_p",
	"think",
	"reasoning_effort",
	"share_gpu",
	"concurrency",
	"shell_env",
	"env_node",
	"env_gpu",
	"env_platform",
	"env_ollama_version",
	"env_api_provider",
	"env_api_endpoint",
}

func newBinsearchReplayProvider(repeats int) llm.Provider {
	fixedCode := `def search_range(nums, target):
    """Return (first, last) indices of target in sorted nums, or (-1, -1)."""
    lo, hi = 0, len(nums)
    while lo < hi:
        mid = (lo + hi) // 2
        if nums[mid] < target:
            lo = mid + 1
        else:
            hi = mid
    first = lo
    if first >= len(nums) or nums[first] != target:
        return (-1, -1)
    lo, hi = first, len(nums)
    while lo < hi:
        mid = (lo + hi) // 2
        if nums[mid] <= target:
            lo = mid + 1
        else:
            hi = mid
    return (first, lo - 1)
`
	readArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py"})
	writeArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py", "content": fixedCode})
	var turns []replay.Turn
	for range repeats {
		turns = append(turns,
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-r", Name: "devcouncil_read_file", Arguments: readArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 150, OutputTokens: 20},
			},
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-w", Name: "devcouncil_write_file", Arguments: writeArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 200, OutputTokens: 80},
			},
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.TextBlock{Text: "Fixed search_range."},
					},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 250, OutputTokens: 20},
			},
		)
	}
	return replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:          "replay",
			Model:             "replay-test-model",
			ContextWindow:     65536,
			MaxOutputTokens:   8192,
			SupportsTools:     true,
			SupportsReasoning: true,
			EffortLevels:      []string{"low", "medium", "high"},
		}},
		Turns: turns,
	})
}

func TestSeedPinningAndAll17ProtocolKeys(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	seedBase := 42
	temp := 0.6
	topP := 0.95
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-test-model",
		ConfigName:       "manvi",
		Tag:              "seeded-proto",
		Tasks:            []string{"binsearch"},
		Repeat:           2,
		RepOffset:        1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		Effort:           "low",
		EffortCeiling:    "high",
		Seed:             &seedBase,
		Temperature:      &temp,
		TopP:             &topP,
		NumCtx:           32768,
		NumPredict:       4096,
		Think:            true,
		BaseURL:          "https://api.example.test/v1",
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &outBuf,
		Notes:            &notesBuf,
		ProviderOverride: newBinsearchReplayProvider(2),
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if res.EpisodesWritten != 2 {
		t.Fatalf("EpisodesWritten = %d, want 2", res.EpisodesWritten)
	}

	for _, rep := range []int{1, 2} {
		epPath := filepath.Join(res.OutDir, EpisodeFilename("binsearch", rep))
		raw, err := os.ReadFile(epPath)
		if err != nil {
			t.Fatalf("read %s: %v", epPath, err)
		}
		var ep EpisodePayload
		if err := json.Unmarshal(raw, &ep); err != nil {
			t.Fatalf("unmarshal %s: %v", epPath, err)
		}
		wantSeed := seedBase + rep
		if ep.Row.Seed == nil || *ep.Row.Seed != wantSeed {
			t.Fatalf("rep %d: Row.Seed = %v, want %d", rep, ep.Row.Seed, wantSeed)
		}
		if gotSeedBase, ok := ep.Run["seed_base"].(float64); !ok || int(gotSeedBase) != seedBase {
			t.Fatalf("rep %d: Run.seed_base = %#v, want %d", rep, ep.Run["seed_base"], seedBase)
		}
		for _, k := range expectedProtocolKeys {
			if _, exists := ep.Protocol[k]; !exists {
				t.Errorf("rep %d: protocol missing required PROTOCOL_KEY %q", rep, k)
			}
		}
		if _, exists := ep.Protocol["env_client_node"]; !exists {
			t.Errorf("rep %d: protocol missing provenance key env_client_node", rep)
		}
		if got := ep.Protocol["num_ctx"]; got != float64(32768) {
			t.Errorf("protocol.num_ctx = %#v, want 32768", got)
		}
		if got := ep.Protocol["num_predict"]; got != float64(4096) {
			t.Errorf("protocol.num_predict = %#v, want 4096", got)
		}
		if got := ep.Protocol["temperature"]; got != 0.6 {
			t.Errorf("protocol.temperature = %#v, want 0.6", got)
		}
		if got := ep.Protocol["top_p"]; got != 0.95 {
			t.Errorf("protocol.top_p = %#v, want 0.95", got)
		}
		if got := ep.Protocol["think"]; got != true {
			t.Errorf("protocol.think = %#v, want true", got)
		}
		if got := ep.Protocol["shell_env"]; got != "scrubbed" {
			t.Errorf("protocol.shell_env = %#v, want scrubbed", got)
		}
		if got := ep.Protocol["env_api_provider"]; got != "replay" {
			t.Errorf("protocol.env_api_provider = %#v, want replay", got)
		}
		if got := ep.Protocol["env_api_endpoint"]; got != "https://api.example.test/v1" {
			t.Errorf("protocol.env_api_endpoint = %#v, want https://api.example.test/v1", got)
		}
		if ep.Protocol["env_node"] != nil || ep.Protocol["env_gpu"] != nil || ep.Protocol["env_platform"] != nil || ep.Protocol["env_ollama_version"] != nil {
			t.Errorf("hosted/API protocol should leave local serving keys nil, got node=%v gpu=%v platform=%v ollama=%v",
				ep.Protocol["env_node"], ep.Protocol["env_gpu"], ep.Protocol["env_platform"], ep.Protocol["env_ollama_version"])
		}
	}
}

func TestLocalProviderReceivesPerRepeatSeedAndSampling(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	var seenSeeds []int
	var seenTemps []float64
	var seenTopPs []float64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.6.5-test"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"local-test-model","object":"model"}]}`))
		case "/v1/chat/completions":
			var reqBody struct {
				Seed        *int     `json:"seed"`
				Temperature *float64 `json:"temperature"`
				TopP        *float64 `json:"top_p"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			if reqBody.Seed != nil {
				seenSeeds = append(seenSeeds, *reqBody.Seed)
			}
			if reqBody.Temperature != nil {
				seenTemps = append(seenTemps, *reqBody.Temperature)
			}
			if reqBody.TopP != nil {
				seenTopPs = append(seenTopPs, *reqBody.TopP)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"local-test-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	seedBase := 10
	temp := 0.5
	topP := 0.9
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Provider:         "local",
		Model:            "local-test-model",
		ConfigName:       "manvi",
		Tag:              "local-seed",
		Tasks:            []string{"intervals"},
		Repeat:           2,
		MaxSteps:         3,
		Timeout:          1 * time.Minute,
		Seed:             &seedBase,
		Temperature:      &temp,
		TopP:             &topP,
		NumCtx:           16384,
		NumPredict:       2048,
		BaseURL:          srv.URL + "/v1",
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &outBuf,
		Notes:            &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if len(seenSeeds) != 2 || seenSeeds[0] != 10 || seenSeeds[1] != 11 {
		t.Fatalf("seenSeeds = %v, want [10 11]", seenSeeds)
	}
	if len(seenTemps) != 2 || seenTemps[0] != 0.5 || seenTemps[1] != 0.5 {
		t.Fatalf("seenTemps = %v, want [0.5 0.5]", seenTemps)
	}
	if len(seenTopPs) != 2 || seenTopPs[0] != 0.9 || seenTopPs[1] != 0.9 {
		t.Fatalf("seenTopPs = %v, want [0.9 0.9]", seenTopPs)
	}

	raw, err := os.ReadFile(filepath.Join(res.OutDir, "intervals.rep0.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(raw, &ep); err != nil {
		t.Fatal(err)
	}
	for _, k := range expectedProtocolKeys {
		if _, exists := ep.Protocol[k]; !exists {
			t.Errorf("local protocol missing key %q", k)
		}
	}
	if ep.Protocol["env_ollama_version"] != "0.6.5-test" {
		t.Errorf("env_ollama_version = %#v, want 0.6.5-test", ep.Protocol["env_ollama_version"])
	}
	if ep.Protocol["env_api_provider"] != nil || ep.Protocol["env_api_endpoint"] != nil {
		t.Errorf("local protocol should have nil api fields, got provider=%v endpoint=%v",
			ep.Protocol["env_api_provider"], ep.Protocol["env_api_endpoint"])
	}
}

type mockSubAgentRunner struct {
	result devcouncil.SubAgentResult
	calls  int
}

func (m *mockSubAgentRunner) RunSubAgent(_ context.Context, _ devcouncil.SubAgentRequest) (devcouncil.SubAgentResult, error) {
	m.calls++
	return m.result, nil
}

func TestSubAgentMeterRecordsMockRunnerTelemetry(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	activateArgs, _ := json.Marshal(map[string]any{
		"tools": []string{"subagent"},
	})
	spawnArgs, _ := json.Marshal(map[string]any{
		"tasks": []map[string]any{
			{
				"label":     "inspect-iniparser",
				"prompt":    "Inspect ini_parser.py for bugs.",
				"read_only": true,
			},
		},
	})
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "replay-test-model",
			ContextWindow:   65536,
			MaxOutputTokens: 8192,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-act-1", Name: "devcouncil_activate_tools", Arguments: activateArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
			},
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-sub-1", Name: "devcouncil_spawn_subagents", Arguments: spawnArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 150, OutputTokens: 40},
			},
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.TextBlock{Text: "Sub-agent finished analysis."},
					},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 200, OutputTokens: 20},
			},
		},
	})

	mockRunner := &mockSubAgentRunner{
		result: devcouncil.SubAgentResult{
			Summary: "Found off-by-one in search_range upper bound.",
			Steps:   2,
			Usage: devcouncil.SubAgentUsage{
				Model:        "replay/child-model",
				InputTokens:  640,
				OutputTokens: 180,
				CostNanoUSD:  9500,
			},
		},
	}

	seedBase := 7
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-test-model",
		ConfigName:       "manvi",
		Tag:              "subagent-meter",
		Tasks:            []string{"intervals"},
		Repeat:           1,
		MaxSteps:         5,
		Timeout:          1 * time.Minute,
		Seed:             &seedBase,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &outBuf,
		Notes:            &notesBuf,
		ProviderOverride: provider,
		SubAgentOverride: mockRunner,
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if mockRunner.calls != 1 {
		t.Fatalf("mockRunner.calls = %d, want 1", mockRunner.calls)
	}

	raw, err := os.ReadFile(filepath.Join(res.OutDir, "intervals.rep0.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(raw, &ep); err != nil {
		t.Fatal(err)
	}
	got := ep.Manvi.SubAgents
	if got.Invocations != 1 || got.Steps != 2 || got.PromptTokens != 640 || got.OutputTokens != 180 || got.CostNanoUSD != 9500 {
		t.Fatalf("EpisodePayload.Manvi.SubAgents = %+v, want {Invocations:1 Steps:2 PromptTokens:640 OutputTokens:180 CostNanoUSD:9500}", got)
	}
	if ep.Row.Manvi.SubAgents != got {
		t.Fatalf("Row.Manvi.SubAgents (%+v) != EpisodePayload.Manvi.SubAgents (%+v)", ep.Row.Manvi.SubAgents, got)
	}
}

func TestComparePyPoolsDisjointSeededManvibenchRepeatsWithoutWarnings(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	seedBase := 100
	temp := 0.6
	topP := 0.95
	runTag := func(tag string, repOffset int) {
		t.Helper()
		var outBuf, notesBuf bytes.Buffer
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       resultsDir,
			WorkDir:          workDir,
			Model:            "replay-test-model",
			ConfigName:       "manvi",
			Tag:              tag,
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			RepOffset:        repOffset,
			MaxSteps:         10,
			Timeout:          2 * time.Minute,
			Effort:           "low",
			Seed:             &seedBase,
			Temperature:      &temp,
			TopP:             &topP,
			NumCtx:           32768,
			NumPredict:       4096,
			AllowUncontained: !hasLiveOSBackend(),
			Out:              &outBuf,
			Notes:            &notesBuf,
			ProviderOverride: newBinsearchReplayProvider(1),
		})
		if err != nil {
			t.Fatalf("Run(%s) failed: %v\nnotes:\n%s", tag, err, notesBuf.String())
		}
	}

	runTag("pool-a", 0)
	runTag("pool-b", 1)

	reportPath := filepath.Join(tmp, "pooled.json")
	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"),
		"--tag", "pool-a,pool-b",
		"--no-coverage-audit",
		"--json-out", reportPath,
	)
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed on pooled manvibench cells: %v\noutput:\n%s", err, string(cmpOut))
	}
	if strings.Contains(string(cmpOut), "seed pairing is unverifiable") {
		t.Fatalf("compare.py reported unseeded warning:\n%s", string(cmpOut))
	}

	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if _, hasUnseeded := doc["unseeded"]; hasUnseeded {
		t.Fatalf("pooled report has unseeded warning: %v", doc["unseeded"])
	}
	provMap, _ := doc["provenance"].(map[string]any)
	cellProv, _ := provMap["replay-test-model|manvi"].(map[string]any)
	if pooled, _ := cellProv["pooled"].(bool); !pooled {
		t.Fatalf("expected provenance.pooled=true, got %#v", cellProv)
	}
	if drift, _ := cellProv["protocol_drift"].([]any); len(drift) != 0 {
		t.Fatalf("expected zero protocol_drift, got %#v", drift)
	}
}

// A sampling flag the selected provider never receives must be refused, not
// recorded: #486 wrote --seed into EpisodeRow.Seed and --temperature into the
// protocol block for every provider, while only the local adapter reads them.
func TestRunRefusesProtocolFlagsTheProviderWouldNotReceive(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	seed := 3
	temp := 0.4
	for _, tc := range []struct {
		name string
		cfg  RunnerConfig
		want string
	}{
		{"seed for xai", RunnerConfig{Provider: "xai", Seed: &seed}, "--seed"},
		{"temperature for gemini", RunnerConfig{Provider: "gemini", Temperature: &temp}, "--temperature"},
		{"think and num-ctx for anthropic", RunnerConfig{Provider: "anthropic", Think: true, NumCtx: 8192}, "--num-ctx, --think"},
		{"base-url for anthropic", RunnerConfig{Provider: "anthropic", BaseURL: "https://example.test"}, "--base-url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfg := tc.cfg
			cfg.BenchRoot = benchRoot
			cfg.ResultsDir = filepath.Join(tmp, "results")
			cfg.WorkDir = filepath.Join(tmp, "work")
			cfg.Model = "unused-model"
			cfg.Tasks = []string{"binsearch"}
			cfg.Repeat = 1
			cfg.AllowUncontained = !hasLiveOSBackend()
			var outBuf, notesBuf bytes.Buffer
			cfg.Out, cfg.Notes = &outBuf, &notesBuf
			_, err := Run(context.Background(), cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Run error = %v, want a refusal naming %s", err, tc.want)
			}
			if entries, _ := os.ReadDir(cfg.ResultsDir); len(entries) != 0 {
				t.Fatalf("a refused run wrote results: %v", entries)
			}
		})
	}
}
func TestReplayDirEndToEndAndValidation(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	replayDir := filepath.Join(benchRoot, "ci", "replay")
	tmp := t.TempDir()

	// Validation: --provider replay without --replay-dir fails closed.
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "r1"),
		WorkDir:          filepath.Join(tmp, "w1"),
		Provider:         "replay",
		Model:            "replay-ci-model",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		AllowUncontained: !hasLiveOSBackend(),
	})
	if err == nil || !strings.Contains(err.Error(), "--replay-dir") {
		t.Fatalf("expected --provider replay without --replay-dir to fail, got: %v", err)
	}

	// Validation: --replay-dir with conflicting provider fails closed.
	_, err = Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "r2"),
		WorkDir:          filepath.Join(tmp, "w2"),
		Provider:         "anthropic",
		ReplayDir:        replayDir,
		Model:            "replay-ci-model",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		AllowUncontained: !hasLiveOSBackend(),
	})
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("expected conflicting provider with --replay-dir to fail, got: %v", err)
	}

	// Validation: missing fixture for a selected task fails closed before running.
	emptyReplayDir := filepath.Join(tmp, "empty-replay")
	if err := os.MkdirAll(emptyReplayDir, 0o750); err != nil {
		t.Fatalf("mkdir empty replay dir: %v", err)
	}
	_, err = Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "r3"),
		WorkDir:          filepath.Join(tmp, "w3"),
		Provider:         "replay",
		ReplayDir:        emptyReplayDir,
		Model:            "replay-ci-model",
		Tasks:            []string{"perf"},
		Repeat:           1,
		AllowUncontained: !hasLiveOSBackend(),
	})
	if err == nil || !strings.Contains(err.Error(), "replay fixture not found") {
		t.Fatalf("expected missing replay fixture to fail, got: %v", err)
	}

	// End-to-end: committed replay cassettes pass hidden-test verification and stamp replay protocol.
	skipWithoutHiddenTestChecker(t, "the validation cases above ran")
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "r4"),
		WorkDir:          filepath.Join(tmp, "w4"),
		Provider:         "replay",
		ReplayDir:        replayDir,
		Model:            "replay-ci-model",
		ConfigName:       "manvi",
		Tag:              "test-replay",
		Tasks:            []string{"binsearch", "classfix"},
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		Out:              &outBuf,
		Notes:            &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run with --replay-dir failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if res.EpisodesWritten != 2 {
		t.Fatalf("EpisodesWritten = %d, want 2", res.EpisodesWritten)
	}
	if got := res.Summary["passed"]; got != 2 {
		t.Fatalf("Summary[passed] = %v, want 2", got)
	}
	proto, _ := res.Summary["protocol"].(map[string]any)
	if proto["env_platform"] != "replay" || proto["env_api_provider"] != "replay" {
		t.Fatalf("expected replay protocol stamps, got: %+v", proto)
	}
}

// skipWithoutHiddenTestChecker skips, on Windows only, a test whose remaining
// assertions need a task's hidden tests to run. The checker (bench/mh/rpc.py)
// isolates the code under test in a worker it talks to over
// socket.socketpair(AF_UNIX), handing descriptors over with pass_fds into a new
// session: CPython offers neither AF_UNIX nor pass_fds on Windows, so there the
// checker cannot run at all, and a verdict it gave would be no verdict. ran
// names what the test already checked before this point, if anything.
func skipWithoutHiddenTestChecker(t *testing.T, ran string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		return
	}
	const why = "the hidden-test checker (bench/mh/rpc.py) talks to its worker over socket.socketpair(AF_UNIX) and hands descriptors over with pass_fds, neither of which CPython offers on Windows"
	if ran != "" {
		t.Skip(ran + "; the rest needs " + why)
	}
	t.Skip(why)
}

func TestEnvNodeFlagOverridesEnvNodePreservesClientNode(t *testing.T) {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		t.Fatalf("os.Hostname() = %q, err = %v", host, err)
	}

	// Default (no --env-node): env_node and env_client_node both record os.Hostname().
	defaultProto := buildProtocol(
		context.Background(),
		RunnerConfig{Timeout: time.Minute},
		nil,
		local.Name,
		4,
		true,
		false,
		ExternalSuiteProvenance{},
		resolvedLocalEndpoint{},
		[]string{"classfix", "parser"},
	)
	if defaultProto["env_node"] != host {
		t.Fatalf("default local env_node = %#v, want %q", defaultProto["env_node"], host)
	}
	if defaultProto["env_client_node"] != host {
		t.Fatalf("default local env_client_node = %#v, want %q", defaultProto["env_client_node"], host)
	}

	// Explicit --env-node overrides env_node while preserving os.Hostname() in env_client_node.
	overrideProto := buildProtocol(
		context.Background(),
		RunnerConfig{Timeout: time.Minute, EnvNode: "  gha-ubuntu-latest-cpu  "},
		nil,
		local.Name,
		4,
		true,
		false,
		ExternalSuiteProvenance{},
		resolvedLocalEndpoint{},
		[]string{"classfix", "parser"},
	)
	if overrideProto["env_node"] != "gha-ubuntu-latest-cpu" {
		t.Fatalf("override local env_node = %#v, want %q", overrideProto["env_node"], "gha-ubuntu-latest-cpu")
	}
	if overrideProto["env_client_node"] != host {
		t.Fatalf("override local env_client_node = %#v, want %q", overrideProto["env_client_node"], host)
	}

	// End-to-end Run via CLI flag parsing (--env-node) against a mock local server.
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":8192}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"env-node-model","object":"model"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"env-node-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cliArgs := []string{
		"--bench-root", benchRoot,
		"--results-dir", resultsDir,
		"--work-dir", workDir,
		"--provider", local.Name,
		"--base-url", srv.URL + "/v1",
		"--local-server-version", "b13468",
		"--env-node", "gha-ubuntu-latest-cpu",
		"--model", "env-node-model",
		"--config", "manvi",
		"--tag", "env-node-test",
		"--tasks", "intervals",
		"--repeat", "1",
		"--max-steps", "2",
		"--timeout", "1m",
	}
	if !hasLiveOSBackend() {
		cliArgs = append(cliArgs, "--allow-uncontained")
	}
	if err := runCLI(cliArgs); err != nil {
		t.Fatalf("runCLI with --env-node failed: %v", err)
	}
	resultsRoot, err := os.OpenRoot(resultsDir)
	if err != nil {
		t.Fatalf("open results dir: %v", err)
	}
	raw, err := resultsRoot.ReadFile("env-node-model__manvi__env-node-test/summary.json")
	if closeErr := resultsRoot.Close(); closeErr != nil {
		t.Fatalf("close results root: %v", closeErr)
	}
	if err != nil {
		t.Fatalf("read summary.json: %v", err)
	}
	var summary struct {
		Protocol map[string]any `json:"protocol"`
	}
	if err := json.Unmarshal(raw, &summary); err != nil {
		t.Fatalf("unmarshal summary.json: %v", err)
	}
	if summary.Protocol["env_node"] != "gha-ubuntu-latest-cpu" {
		t.Fatalf("summary protocol env_node = %#v, want %q", summary.Protocol["env_node"], "gha-ubuntu-latest-cpu")
	}
	if summary.Protocol["env_client_node"] != host {
		t.Fatalf("summary protocol env_client_node = %#v, want %q", summary.Protocol["env_client_node"], host)
	}
	if err := ValidateProtocol(summary.Protocol); err != nil {
		t.Fatalf("ValidateProtocol failed: %v", err)
	}
}

func TestEnvNodeRefusedForNonLocalProvider(t *testing.T) {
	err := refuseUnappliedProtocolFlags(RunnerConfig{EnvNode: "gha-ubuntu-latest-cpu"}, "anthropic")
	if err == nil {
		t.Fatal("expected error when --env-node is passed for non-local provider")
	}
	if !strings.Contains(err.Error(), "--env-node") {
		t.Fatalf("error %q does not name --env-node", err.Error())
	}
	if err := refuseUnappliedProtocolFlags(RunnerConfig{EnvNode: "gha-ubuntu-latest-cpu"}, local.Name); err != nil {
		t.Fatalf("local provider should accept --env-node, got: %v", err)
	}
}
