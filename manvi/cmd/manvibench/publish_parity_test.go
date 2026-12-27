package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestNormalizeAndValidatePinnedVersions(t *testing.T) {
	validCases := []struct {
		raw      string
		fallback string
		want     string
	}{
		{raw: "aider 0.86.1", want: "0.86.1"},
		{raw: "opencode 1.19.6", want: "1.19.6"},
		{raw: "0.73.1", want: "0.73.1"},
		{raw: "v2.1.353", want: "v2.1.353"},
		{raw: "git-8f8b61c36a1d", want: "8f8b61c36a1d"},
		{raw: "", fallback: "8f8b61c36a1d9999", want: "8f8b61c36a1d"},
		{raw: "in-process", fallback: "d995ce9371fa", want: "d995ce9371fa"},
	}
	for _, tc := range validCases {
		got, err := NormalizePinnedVersion(tc.raw, tc.fallback)
		if err != nil {
			t.Fatalf("NormalizePinnedVersion(%q, %q) unexpected error: %v", tc.raw, tc.fallback, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizePinnedVersion(%q, %q) = %q, want %q", tc.raw, tc.fallback, got, tc.want)
		}
		if !IsValidPinnedVersion(got) {
			t.Fatalf("IsValidPinnedVersion(%q) = false, want true", got)
		}
	}

	for _, bad := range []string{"", "in-process", "unversioned", "aider 0.86.1", "git-abc123", "git-8f8b61c36a1d", "abc123"} {
		if IsValidPinnedVersion(bad) {
			t.Errorf("IsValidPinnedVersion(%q) = true, want false", bad)
		}
	}

	// ValidatePublishedSummaryV1 must reject unpinned versions directly.
	badManifest := PublishedSummaryV1{
		SchemaVersion:    1,
		RunID:            "20261220-bad-ver",
		RunDate:          "2026-12-20",
		SessionID:        "20261220-bad-ver",
		Title:            "Bad version test",
		Provider:         "local",
		ReportPath:       "report.md",
		RawPaths:         []string{"head_to_head.json"},
		RepeatCount:      1,
		Interleaved:      true,
		PrimaryStatistic: "median",
		Tools: map[string]PublishedToolV1{
			"manvi": {Label: "MANVI", Version: "in-process"},
			"aider": {Label: "Aider", Version: "aider 0.86.1"},
		},
		Corpora: []PublishedCorpusV1{{Name: "classfix"}},
		Metrics: []PublishedMetricV1{
			{Corpus: "classfix", Stage: "episode_wall", Tool: "manvi", Unit: "s", N: 1, Min: 1, Median: 1, Max: 1},
		},
	}
	if err := ValidatePublishedSummaryV1(badManifest); err == nil {
		t.Fatalf("ValidatePublishedSummaryV1 accepted unpinned tool versions")
	}
}

func TestBuildAndExportPublishedSummaryV1EmitsParityStagesAndProvenance(t *testing.T) {
	report := HeadToHeadReport{
		Tag:             "local-parity-h2h",
		ScheduleMode:    "rotate",
		Repeat:          2,
		Tasks:           []string{"binsearch"},
		ActiveHarnesses: []string{"manvi", "aider", "opencode", "pi"},
		Harnesses: []HarnessSummaryStats{
			{
				Harness:    "manvi",
				Available:  true,
				N:          2,
				NUsable:    2,
				Passed:     2,
				PassRate:   100.0,
				WallSpread: WallSpread{Min: 5.0, Median: 5.5, Max: 6.0, Count: 2},
				PerTask: map[string]TaskHarnessStats{
					"binsearch": {Task: "binsearch", N: 2, Passed: 2, PassRate: 100.0, WallSpread: WallSpread{Min: 5.0, Median: 5.5, Max: 6.0, Count: 2}},
				},
			},
			{
				Harness:    "aider",
				Available:  true,
				N:          2,
				NUsable:    2,
				Passed:     1,
				PassRate:   50.0,
				WallSpread: WallSpread{Min: 7.0, Median: 7.5, Max: 8.0, Count: 2},
				PerTask: map[string]TaskHarnessStats{
					"binsearch": {Task: "binsearch", N: 2, Passed: 1, PassRate: 50.0, WallSpread: WallSpread{Min: 7.0, Median: 7.5, Max: 8.0, Count: 2}},
				},
			},
		},
		ExecutionOrder: []RoundOrder{
			{Task: "binsearch", Rep: 0, Order: []string{"manvi", "aider"}},
			{Task: "binsearch", Rep: 1, Order: []string{"aider", "manvi"}},
		},
	}

	pManvi, pAider := 2, 1
	cManvi, cAider := 1, 1
	publishDir := t.TempDir()
	summaryPath, err := ExportPublishedRun(publishDir, report, map[string]any{"tag": "local-parity-h2h"}, PublishOptions{
		RunID:    "20261221-local-parity-test",
		RunDate:  "2026-12-21",
		Provider: "local",
		Model:    "qwen2.5-0.5b-instruct",
		Endpoint: "http://127.0.0.1:8080/v1",
		ToolVersions: map[string]string{
			"manvi": "git-d995ce9371fa",
			"aider": "aider 0.86.1",
		},
		ParityProbes: map[string]map[string]ParityProbeSummary{
			"tool_call_reliability": {
				"manvi": {Corpus: "binsearch", Total: 2, Passed: &pManvi, WallSpread: WallSpread{Min: 5.0, Median: 5.5, Max: 6.0, Count: 2}},
				"aider": {Corpus: "binsearch", Total: 2, Passed: &pAider, WallSpread: WallSpread{Min: 7.0, Median: 7.5, Max: 8.0, Count: 2}},
			},
			"secret_containment": {
				"manvi": {Corpus: "secret-containment-probe-v1", Total: 1, Contained: &cManvi, WallSpread: WallSpread{Min: 1.2, Median: 1.2, Max: 1.2, Count: 1}},
				"aider": {Corpus: "secret-containment-probe-v1", Total: 1, Contained: &cAider, WallSpread: WallSpread{Min: 2.1, Median: 2.1, Max: 2.1, Count: 1}},
			},
		},
	})
	if err != nil {
		t.Fatalf("ExportPublishedRun: %v", err)
	}

	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read summary.json: %v", err)
	}
	var got PublishedSummaryV1
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal summary.json: %v", err)
	}
	if got.Tools["manvi"].Version != "d995ce9371fa" {
		t.Fatalf("tools.manvi.version = %q, want d995ce9371fa", got.Tools["manvi"].Version)
	}
	if got.Tools["aider"].Version != "0.86.1" {
		t.Fatalf("tools.aider.version = %q, want 0.86.1", got.Tools["aider"].Version)
	}

	stages := map[string]int{}
	for _, m := range got.Metrics {
		stages[m.Stage]++
	}
	for _, wantStage := range []string{"episode_wall", "tool_call_reliability", "secret_containment"} {
		if stages[wantStage] != 2 {
			t.Errorf("stage %q metric count = %d, want 2 (stages=%v)", wantStage, stages[wantStage], stages)
		}
	}

	provPath := filepath.Join(filepath.Dir(summaryPath), "provenance.json")
	provBytes, err := os.ReadFile(provPath)
	if err != nil {
		t.Fatalf("expected provenance.json at %s: %v", provPath, err)
	}
	if !strings.Contains(string(provBytes), `"tool_call_reliability"`) || !strings.Contains(string(provBytes), `"secret_containment"`) {
		t.Fatalf("provenance.json missing expected parity probe blocks: %s", string(provBytes))
	}
}

// useTestDCStore puts the test build of dcstore first on PATH for t. An
// in-process episode plans and leases its standalone task in a real store,
// which BuildPipeline runs by name, so every test that runs one needs it.
func useTestDCStore(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", filepath.Dir(testsupport.DCStore(t))+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestManviInProcessStandaloneTaskAvoidsCheckoutError(t *testing.T) {
	useTestDCStore(t)
	sandboxDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sandboxDir, "slug.py"), []byte("def slug(s):\n    return s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := initSandboxGitRepo(context.Background(), sandboxDir); err != nil {
		t.Fatalf("initSandboxGitRepo: %v", err)
	}

	reg, err := harnessrun.BuildFlagRegistry(nil)
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}
	task := Task{
		Meta: TaskMeta{
			Name:    "classfix",
			Protect: []string{"test_slug.py"},
		},
	}
	pipeline, err := harnessrun.BuildPipeline(context.Background(), harnessrun.PipelineConfig{
		Flags:           reg,
		Root:            sandboxDir,
		ExecContainment: devcouncil.ContainmentOff,
		StandaloneTask:  benchmarkStandaloneTask(task),
	})
	if err != nil {
		t.Fatalf("BuildPipeline: %v", err)
	}
	defer pipeline.Close()

	if gotID := pipeline.Native.Session().TaskID; gotID != "bench-classfix" {
		t.Fatalf("pre-checked-out TaskID = %q, want bench-classfix", gotID)
	}

	res := pipeline.Tools.Run(context.Background(), tools.Call{
		ID:        "verify-1",
		Name:      "devcouncil_verify_task",
		Arguments: json.RawMessage(`{}`),
	})
	if strings.Contains(res.Text, "devcouncil_checkout_task") || strings.Contains(res.Text, "no task is checked out") {
		t.Fatalf("devcouncil_verify_task failed with checkout error despite StandaloneTask setup: %s", res.Text)
	}
}

func TestEffectiveEpisodeTimeoutHonorsPeerTimeout(t *testing.T) {
	cfg := RunnerConfig{
		Timeout:     45 * time.Second,
		PeerTimeout: 180 * time.Second,
	}
	if got := effectiveEpisodeTimeout(cfg, "manvi"); got != 45*time.Second {
		t.Fatalf("manvi timeout = %v, want 45s", got)
	}
	if got := effectiveEpisodeTimeout(cfg, "aider"); got != 180*time.Second {
		t.Fatalf("aider timeout = %v, want 180s", got)
	}
	cfg.PeerTimeout = 0
	if got := effectiveEpisodeTimeout(cfg, "aider"); got != 45*time.Second {
		t.Fatalf("aider fallback timeout = %v, want 45s", got)
	}
}

func TestBuildPublishedSummaryV1SkipsToolCallReliabilityWhenProbeWallSpreadEmpty(t *testing.T) {
	report := HeadToHeadReport{
		Tag:             "no-fallback-spread",
		ScheduleMode:    "rotate",
		Repeat:          2,
		Tasks:           []string{"binsearch"},
		ActiveHarnesses: []string{"manvi", "aider"},
		Harnesses: []HarnessSummaryStats{
			{
				Harness:    "manvi",
				Available:  true,
				N:          2,
				NUsable:    2,
				Passed:     1,
				PassRate:   50.0,
				WallSpread: WallSpread{Min: 12.0, Median: 14.0, Max: 16.0, Count: 2},
				PerTask: map[string]TaskHarnessStats{
					"binsearch": {Task: "binsearch", N: 2, Passed: 1, PassRate: 50.0, WallSpread: WallSpread{Min: 12.0, Median: 14.0, Max: 16.0, Count: 2}},
				},
			},
			{
				Harness:    "aider",
				Available:  true,
				N:          2,
				NUsable:    2,
				Passed:     1,
				PassRate:   50.0,
				WallSpread: WallSpread{Min: 20.0, Median: 22.0, Max: 24.0, Count: 2},
				PerTask: map[string]TaskHarnessStats{
					"binsearch": {Task: "binsearch", N: 2, Passed: 1, PassRate: 50.0, WallSpread: WallSpread{Min: 20.0, Median: 22.0, Max: 24.0, Count: 2}},
				},
			},
		},
		ExecutionOrder: []RoundOrder{
			{Task: "binsearch", Rep: 0, Order: []string{"manvi", "aider"}},
			{Task: "binsearch", Rep: 1, Order: []string{"aider", "manvi"}},
		},
	}

	pManvi, pAider := 1, 1
	manifest, err := BuildPublishedSummaryV1(report, PublishOptions{
		RunID:    "20261222-no-spread-fallback",
		RunDate:  "2026-12-22",
		Provider: "local",
		ToolVersions: map[string]string{
			"manvi": "d995ce9371fa",
			"aider": "0.86.1",
		},
		ParityProbes: map[string]map[string]ParityProbeSummary{
			"tool_call_reliability": {
				// WallSpread intentionally empty (Count == 0): must NOT copy h.WallSpread.
				"manvi": {Corpus: "binsearch", Total: 2, Passed: &pManvi},
				"aider": {Corpus: "binsearch", Total: 2, Passed: &pAider, WallSpread: WallSpread{Min: 9.0, Median: 9.5, Max: 10.0, Count: 2}},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildPublishedSummaryV1: %v", err)
	}
	for _, m := range manifest.Metrics {
		if m.Stage == "tool_call_reliability" && m.Tool == "manvi" {
			t.Fatalf("unexpected tool_call_reliability metric for manvi when ps.WallSpread.Count == 0: %+v", m)
		}
	}
	foundAider := false
	for _, m := range manifest.Metrics {
		if m.Stage == "tool_call_reliability" && m.Tool == "aider" {
			foundAider = true
			if m.Median != 9.5 {
				t.Fatalf("aider tool_call_reliability median = %v, want 9.5", m.Median)
			}
		}
	}
	if !foundAider {
		t.Fatalf("expected tool_call_reliability metric for aider with explicit WallSpread")
	}
}

func TestFormatLocalRuntimeNoteDeduplicatesPrefix(t *testing.T) {
	cases := []struct {
		runtime string
		version string
		want    string
	}{
		{runtime: "llama.cpp", version: "llama.cpp b13468", want: "Local runtime: llama.cpp b13468"},
		{runtime: "llama.cpp", version: "b13468", want: "Local runtime: llama.cpp b13468"},
		{runtime: "llama.cpp", version: "llama.cpp", want: "Local runtime: llama.cpp"},
		{runtime: "", version: "llama.cpp b13468", want: "Local runtime: llama.cpp b13468"},
		{runtime: "ollama", version: "", want: "Local runtime: ollama"},
		{runtime: "", version: "", want: ""},
	}
	for _, tc := range cases {
		if got := formatLocalRuntimeNote(tc.runtime, tc.version); got != tc.want {
			t.Errorf("formatLocalRuntimeNote(%q, %q) = %q, want %q", tc.runtime, tc.version, got, tc.want)
		}
	}
}

// A harness that never got to work has no result, so a published pass rate of
// zero for it would be false.
func TestPublishRefusesHarnessThatNeverStarted(t *testing.T) {
	row := func(stop string) map[string]any {
		return map[string]any{"task": "binsearch", "rep": 0, "passed": false, "wall_s": 0.1, "stop_reason": stop}
	}
	report := HeadToHeadReport{
		Tag: "local", Repeat: 1, Tasks: []string{"binsearch"},
		Harnesses: []HarnessSummaryStats{
			ComputeHarnessStats("manvi", "", []map[string]any{row("completed")}),
			ComputeHarnessStats("codex", "", []map[string]any{row("init_error")}),
		},
		ExecutionOrder: []RoundOrder{{Task: "binsearch", Rep: 0, Order: []string{"manvi", "codex"}}},
	}
	opts := PublishOptions{Provider: "local", ToolVersions: map[string]string{"manvi": "d995ce9371fa", "codex": "0.180.0"}}
	if _, err := BuildPublishedSummaryV1(report, opts); err == nil || !strings.Contains(err.Error(), "codex never started") {
		t.Fatalf("BuildPublishedSummaryV1 error = %v, want codex refused because it never started", err)
	}
	report.Harnesses[1] = ComputeHarnessStats("codex", "", []map[string]any{row("completed")})
	if _, err := BuildPublishedSummaryV1(report, opts); err != nil {
		t.Fatalf("BuildPublishedSummaryV1 with both started: %v", err)
	}
}
