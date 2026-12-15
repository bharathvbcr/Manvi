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
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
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

func TestReplayDirEndToEndAndValidation(t *testing.T) {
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
	_, err = Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "r3"),
		WorkDir:          filepath.Join(tmp, "w3"),
		Provider:         "replay",
		ReplayDir:        replayDir,
		Model:            "replay-ci-model",
		Tasks:            []string{"perf"},
		Repeat:           1,
		AllowUncontained: !hasLiveOSBackend(),
	})
	if err == nil || !strings.Contains(err.Error(), "replay fixture not found") {
		t.Fatalf("expected missing replay fixture to fail, got: %v", err)
	}

	// End-to-end: committed replay cassettes pass hidden-test verification and stamp replay protocol.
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
