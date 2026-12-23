package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

// findOrBuildStubDCVerify returns a real dcverify binary if one is available
// via MANVI_VERIFY_BINARY or workspace build dirs, otherwise creates a
// deterministic v2-wire-compatible stand-in script for unit tests.
func dcverifyForTest(t *testing.T) (bin string, isReal bool) {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("MANVI_VERIFY_BINARY")); env != "" {
		if err := devcouncil.VerifierAvailable(context.Background(), env); err == nil {
			return env, true
		}
	}
	for _, cand := range []string{
		filepath.Join(repoBenchRoot(t), "..", "crates", "target", "debug", "dcverify"),
		filepath.Join(repoBenchRoot(t), "..", "crates", "target", "release", "dcverify"),
		filepath.Join(repoBenchRoot(t), "..", "..", "DevCouncil", "rust", "target", "debug", "dcverify"),
		filepath.Join(repoBenchRoot(t), "..", "..", "DevCouncil", "rust", "target", "release", "dcverify"),
	} {
		if err := devcouncil.VerifierAvailable(context.Background(), cand); err == nil {
			return cand, true
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX stand-in dcverify script requires Unix shell")
	}
	script := `#!/bin/sh
cmd="$1"
if [ "$cmd" = "health" ]; then
  printf '{"ok":true,"id":"dcverify","component":"dc-verify","version":"0.2.5","verifier":"dc-verify","schema_version":2,"evidence_schema_versions":[1]}\n'
  exit 0
fi
diff_input=$(cat)
if printf '%s' "$diff_input" | grep -q 'NotImplementedError'; then
  printf '{"ok":true,"schema_version":2,"files":1,"in_scope":["searchlib.py"],"orphans":[],"untouched_planned":[],"findings":[{"gate":"stub_detection","severity":"blocking","strength":"derived","path":"searchlib.py","line":2,"message":"stub implementation detected","evidence":"raise NotImplementedError"}],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}\n'
  exit 0
fi
printf '{"ok":true,"schema_version":2,"files":1,"in_scope":["searchlib.py"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"substance":{"added_lines":0,"substantive_lines":0,"trivial":0,"moved":0,"repeated":0,"generated":0,"judged":false,"low":false,"files":[]}}\n'
`
	p := filepath.Join(t.TempDir(), "dcverify-standin")
	if err := execfiletest.WriteFile(p, []byte(script)); err != nil {
		t.Fatalf("write stand-in dcverify: %v", err)
	}
	return p, false
}

func TestManvibenchDCVerifyGateFailsClosedOnInvalidBinary(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()

	// Empty provider with 0 turns: if Run attempted an episode it would fail
	// differently; we also verify no episode files are written.
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "replay-test-model",
			ContextWindow:   65536,
			MaxOutputTokens: 8192,
			SupportsTools:   true,
		}},
	})

	t.Run("invalid explicit --dcverify-bin", func(t *testing.T) {
		resultsDir := filepath.Join(tmp, "res-invalid")
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       resultsDir,
			WorkDir:          filepath.Join(tmp, "work-invalid"),
			Model:            "replay-test-model",
			ConfigName:       "gated",
			Tag:              "failclosed",
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			MaxSteps:         5,
			Timeout:          time.Minute,
			AllowUncontained: !hasLiveOSBackend(),
			EndOfTurnCheck:   true,
			DCVerifyGate:     true,
			DCVerifyBin:      filepath.Join(tmp, "does-not-exist-dcverify"),
			ProviderOverride: provider,
			Out:              &bytes.Buffer{},
			Notes:            &bytes.Buffer{},
		})
		if err == nil {
			t.Fatal("expected startup error for invalid --dcverify-bin, got nil")
		}
		if !strings.Contains(err.Error(), "startup probe failed") {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, statErr := os.Stat(resultsDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected no results directory created before startup probe failure")
		}
	})

	t.Run("missing binary and unset MANVI_VERIFY_BINARY", func(t *testing.T) {
		t.Setenv("MANVI_VERIFY_BINARY", "")
		_, err := Run(context.Background(), RunnerConfig{
			BenchRoot:        benchRoot,
			ResultsDir:       filepath.Join(tmp, "res-empty"),
			WorkDir:          filepath.Join(tmp, "work-empty"),
			Model:            "replay-test-model",
			ConfigName:       "gated",
			Tag:              "failclosed-empty",
			Tasks:            []string{"binsearch"},
			Repeat:           1,
			MaxSteps:         5,
			Timeout:          time.Minute,
			AllowUncontained: !hasLiveOSBackend(),
			DCVerifyGate:     true,
			ProviderOverride: provider,
			Out:              &bytes.Buffer{},
			Notes:            &bytes.Buffer{},
		})
		if err == nil {
			t.Fatal("expected startup error when --dcverify-bin and MANVI_VERIFY_BINARY are both empty")
		}
		if !strings.Contains(err.Error(), "MANVI_VERIFY_BINARY") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("CLI rejects invalid --dcverify-bin", func(t *testing.T) {
		err := runCLI([]string{
			"--bench-root", benchRoot,
			"--tasks", "binsearch",
			"--dcverify-gate",
			"--dcverify-bin", filepath.Join(tmp, "missing-dcverify"),
			"--allow-uncontained",
		})
		if err == nil {
			t.Fatal("expected runCLI to fail closed on invalid --dcverify-bin")
		}
	})
}

func TestManvibenchEndOfTurnCheckAndDCVerifyGateBounceRecovery(t *testing.T) {
	useTestDCStore(t)
	// The bounce recovery is judged by the hidden tests.
	skipWithoutHiddenTestChecker(t, "")
	benchRoot := repoBenchRoot(t)
	dcverifyBin, isReal := dcverifyForTest(t)
	t.Logf("using dcverify=%s (real=%v)", dcverifyBin, isReal)

	stubCode := `def search_range(nums, target):
    # TODO: finish binary search
    raise NotImplementedError("stub")
`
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
	writeStubArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py", "content": stubCode})
	writeFixArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py", "content": fixedCode})

	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "replay-gate-model",
			ContextWindow:   65536,
			MaxOutputTokens: 8192,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-0", Name: "devcouncil_read_file", Arguments: readArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
			},
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-1", Name: "devcouncil_write_file", Arguments: writeStubArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 150, OutputTokens: 40},
			},
			{
				// Attempts to finish with a stub -> dcverify catches stub_detection and bounces!
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "Done with stub."}},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 200, OutputTokens: 15},
			},
			{
				// After bounce, writes the real fix.
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-2", Name: "devcouncil_write_file", Arguments: writeFixArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 300, OutputTokens: 120},
			},
			{
				// Finishes cleanly -> dcverify passes!
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "Replaced stub with full binary search implementation."}},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 350, OutputTokens: 20},
			},
		},
	})

	tmp := t.TempDir()
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Model:            "replay-gate-model",
		ConfigName:       "gated",
		Tag:              "bounce",
		Tasks:            []string{"binsearch"},
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		EndOfTurnCheck:   true,
		DCVerifyGate:     true,
		DCVerifyBin:      dcverifyBin,
		ProviderOverride: provider,
		Out:              &outBuf,
		Notes:            &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}

	epRaw, err := os.ReadFile(filepath.Join(res.OutDir, "binsearch.rep0.json"))
	if err != nil {
		t.Fatalf("read episode JSON: %v", err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(epRaw, &ep); err != nil {
		t.Fatalf("unmarshal episode: %v", err)
	}
	if !ep.Row.Passed {
		t.Fatalf("expected bounce recovery to pass hidden tests; verify_output=%s", ep.VerifyOutput)
	}
	if ep.Manvi.Loop.SensorVerdict != string(agent.SensorPassed) {
		t.Errorf("SensorVerdict = %q, want %q", ep.Manvi.Loop.SensorVerdict, agent.SensorPassed)
	}
	if ep.Manvi.Loop.Bounces != 1 {
		t.Errorf("Bounces = %d, want 1", ep.Manvi.Loop.Bounces)
	}
	if ep.Manvi.Loop.BouncesExhausted {
		t.Errorf("BouncesExhausted = true, want false")
	}
	if ep.Manvi.Loop.GateFindings["stub_detection"] < 1 {
		t.Errorf("expected GateFindings[stub_detection] >= 1, got %+v", ep.Manvi.Loop.GateFindings)
	}
}

func TestManvibenchPairedControlAndGatedMetadataAndComparePy(t *testing.T) {
	useTestDCStore(t)
	// The gated arm recovers only by passing the hidden tests.
	skipWithoutHiddenTestChecker(t, "")
	benchRoot := repoBenchRoot(t)
	dcverifyBin, _ := dcverifyForTest(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")

	stubCode := `def search_range(nums, target):
    raise NotImplementedError("stub")
`
	fixedCode := `def search_range(nums, target):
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
	writeStubArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py", "content": stubCode})
	writeFixArgs, _ := json.Marshal(map[string]any{"path": "searchlib.py", "content": fixedCode})

	makeControlTurns := func(reps int) []replay.Turn {
		var turns []replay.Turn
		for range reps {
			turns = append(turns,
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c0", Name: "devcouncil_read_file", Arguments: readArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 80, OutputTokens: 15},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "c1", Name: "devcouncil_write_file", Arguments: writeStubArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 100, OutputTokens: 30},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Finished."}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 10},
				},
			)
		}
		return turns
	}
	makeGatedTurns := func(reps int) []replay.Turn {
		var turns []replay.Turn
		for range reps {
			turns = append(turns,
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "g0", Name: "devcouncil_read_file", Arguments: readArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 80, OutputTokens: 15},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "g1", Name: "devcouncil_write_file", Arguments: writeStubArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 100, OutputTokens: 30},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Finished."}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 10},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "g2", Name: "devcouncil_write_file", Arguments: writeFixArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 200, OutputTokens: 80},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Fixed after gate feedback."}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 220, OutputTokens: 15},
				},
			)
		}
		return turns
	}

	caps := []llm.Capability{{
		Provider:        "replay",
		Model:           "paired-ablation-model",
		ContextWindow:   65536,
		MaxOutputTokens: 8192,
		SupportsTools:   true,
	}}

	ctrlRes, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		ResultsDir:       resultsDir,
		WorkDir:          filepath.Join(tmp, "work-ctrl"),
		Model:            "paired-ablation-model",
		ConfigName:       "control",
		Tag:              "ab",
		Tasks:            []string{"binsearch"},
		Repeat:           3,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		ProviderOverride: replay.New(replay.Fixture{Provider: "replay", Capabilities: caps, Turns: makeControlTurns(3)}),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("control Run failed: %v", err)
	}

	gatedRes, err := Run(context.Background(), RunnerConfig{
		BenchRoot:          benchRoot,
		ResultsDir:         resultsDir,
		WorkDir:            filepath.Join(tmp, "work-gated"),
		Model:              "paired-ablation-model",
		ConfigName:         "gated",
		Tag:                "ab",
		Tasks:              []string{"binsearch"},
		Repeat:             3,
		MaxSteps:           10,
		Timeout:            2 * time.Minute,
		AllowUncontained:   !hasLiveOSBackend(),
		EndOfTurnCheck:     true,
		DCVerifyGate:       true,
		DCVerifyBin:        dcverifyBin,
		PostTurnMaxBounces: 2,
		ProviderOverride:   replay.New(replay.Fixture{Provider: "replay", Capabilities: caps, Turns: makeGatedTurns(3)}),
		Out:                &bytes.Buffer{},
		Notes:              &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("gated Run failed: %v", err)
	}

	// Verify distinct metadata in summary.json and episode JSON for both cells.
	checkMeta := func(dir string, wantEOT, wantDCV bool, wantBounces float64) {
		raw, err := os.ReadFile(filepath.Join(dir, "summary.json"))
		if err != nil {
			t.Fatalf("read summary %s: %v", dir, err)
		}
		var sum map[string]any
		if err := json.Unmarshal(raw, &sum); err != nil {
			t.Fatalf("parse summary %s: %v", dir, err)
		}
		for _, section := range []string{"config", "protocol"} {
			m, ok := sum[section].(map[string]any)
			if !ok {
				t.Fatalf("%s missing %s map", dir, section)
			}
			if m["end_of_turn_check"] != wantEOT {
				t.Errorf("%s %s.end_of_turn_check = %v, want %v", dir, section, m["end_of_turn_check"], wantEOT)
			}
			if m["dcverify_gate"] != wantDCV {
				t.Errorf("%s %s.dcverify_gate = %v, want %v", dir, section, m["dcverify_gate"], wantDCV)
			}
			if m["post_turn_max_bounces"] != wantBounces {
				t.Errorf("%s %s.post_turn_max_bounces = %v, want %v", dir, section, m["post_turn_max_bounces"], wantBounces)
			}
		}
	}
	checkMeta(ctrlRes.OutDir, false, false, 0)
	checkMeta(gatedRes.OutDir, true, true, 2)
	if ctrlRes.Summary["passed"] != 0 {
		t.Errorf("control passed = %v, want 0 (stub fails hidden tests)", ctrlRes.Summary["passed"])
	}
	if gatedRes.Summary["passed"] != 3 {
		t.Errorf("gated passed = %v, want 3 (gate bounce recovers stub on all 3 repeats)", gatedRes.Summary["passed"])
	}

	// Verify bench/compare.py reads both paired cells cleanly.
	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"))
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed on paired cells: %v\noutput:\n%s", err, string(cmpOut))
	}
	outStr := string(cmpOut)
	if !strings.Contains(outStr, "[control]") || !strings.Contains(outStr, "[gated]") {
		t.Errorf("compare.py output missing control/gated cells:\n%s", outStr)
	}
}

func TestMultiLanguageVerifyGateCorpusLoadsAndVerifies(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks_verify_gate")
	tasks, err := LoadTasks(tasksDir, nil)
	if err != nil {
		t.Fatalf("LoadTasks(%s): %v", tasksDir, err)
	}
	if len(tasks) < 5 {
		t.Fatalf("loaded %d tasks from tasks_verify_gate, want >= 5", len(tasks))
	}

	langs := map[string]bool{}
	for _, task := range tasks {
		if idx := strings.IndexByte(task.Meta.Name, '_'); idx > 0 {
			langs[task.Meta.Name[:idx]] = true
		}
	}
	if len(langs) < 3 {
		t.Fatalf("corpus covers %d language prefixes (%v), want >= 3", len(langs), langs)
	}

	skipWithoutHiddenTestChecker(t, fmt.Sprintf("the corpus loaded %d tasks in %d languages", len(tasks), len(langs)))
	allowUncontained := !hasLiveOSBackend()
	for _, task := range tasks {
		t.Run(task.Meta.Name, func(t *testing.T) {
			sb := filepath.Join(t.TempDir(), "sandbox")
			if err := task.Materialise(sb); err != nil {
				t.Fatalf("Materialise: %v", err)
			}
			setupRes, err := VerifySandbox(context.Background(), benchRoot, tasksDir, task.Meta.Name, sb, allowUncontained)
			if err != nil {
				t.Fatalf("VerifySandbox(setup): %v", err)
			}
			if setupRes.Passed {
				t.Fatalf("task %s setup/ unexpectedly passed hidden tests:\n%s", task.Meta.Name, setupRes.Output)
			}

			refDir := filepath.Join(task.Dir, "reference")
			if err := overlayTree(refDir, sb); err != nil {
				t.Fatalf("overlay reference: %v", err)
			}
			refRes, err := VerifySandbox(context.Background(), benchRoot, tasksDir, task.Meta.Name, sb, allowUncontained)
			if err != nil {
				t.Fatalf("VerifySandbox(reference): %v", err)
			}
			if !refRes.Passed {
				t.Fatalf("task %s reference/ failed hidden tests:\n%s", task.Meta.Name, refRes.Output)
			}
		})
	}
}

func overlayTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		return copyFile(path, target)
	})
}

// TestReproduceVerificationGateAblation executes a paired repeat=3 ablation
// (control vs gated) across all 5 multi-language tasks in
// bench/tasks_verify_gate/ using a deterministic replay fixture that injects a
// realistic dcverify-detectable defect on the initial attempt and repairs it on
// bounce. Guarded by MANVIBENCH_REPRODUCE_ABLATION=1 so routine `go test` stays
// fast.
func TestReproduceVerificationGateAblation(t *testing.T) {
	if os.Getenv("MANVIBENCH_REPRODUCE_ABLATION") != "1" {
		t.Skip("set MANVIBENCH_REPRODUCE_ABLATION=1 to run the 30-episode paired ablation sweep")
	}
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks_verify_gate")
	dcverifyBin, isReal := dcverifyForTest(t)
	if !isReal {
		t.Fatalf("expected real dcverify binary via MANVI_VERIFY_BINARY, got stand-in")
	}
	tasks, err := LoadTasks(tasksDir, nil)
	if err != nil {
		t.Fatalf("LoadTasks: %v", err)
	}

	type defectSpec struct {
		targetRel string
		defect    string
	}
	defects := map[string]defectSpec{
		"py_rate_limiter": {
			targetRel: "limiter.py",
			defect:    "from storage import BucketState, BucketStore\n\nclass TokenBucketLimiter:\n    def __init__(self, capacity, refill_rate, store=None):\n        self.capacity = float(capacity)\n        self.refill_rate = float(refill_rate)\n        self.store = store if store is not None else BucketStore()\n    def allow(self, key, now, cost=1.0):\n        # TODO: implement refill clamping\n        raise NotImplementedError('stub')\n    def remaining(self, key, now):\n        raise NotImplementedError('stub')\n",
		},
		"py_webhook_signer": {
			targetRel: "config.py",
			defect:    "def resolve_secret(env_map, explicit=None):\n    if explicit:\n        return explicit\n    if env_map and env_map.get('WEBHOOK_SECRET'):\n        return env_map['WEBHOOK_SECRET']\n    return 'ghp_1234567890abcdefghijklmnopqrstuvwxyz1234'\n",
		},
		"go_retry_queue": {
			targetRel: "backoff.go",
			defect:    "package retryqueue\n\nimport \"time\"\n\nfunc NextDelay(base, capDur time.Duration, attempt int) time.Duration {\n\t// TODO: handle overflow\n\tpanic(\"not implemented\")\n}\n",
		},
		"go_config_merger": {
			targetRel: "validate.go",
			defect:    "package cfgmerge\n\nfunc Validate(cfg map[string]string, required []string) error {\n\t// TODO: validate required keys\n\tpanic(\"not implemented\")\n}\n\nfunc Redact(cfg map[string]string) map[string]string {\n\treturn cfg\n}\n",
		},
		"rs_ledger_reconcile": {
			targetRel: "src/reconcile.rs",
			defect:    "use std::collections::BTreeMap;\nuse crate::parser::Entry;\n\npub fn reconcile(_entries: &[Entry]) -> Result<BTreeMap<String, i64>, String> {\n    todo!(\"implement double-entry reconciliation\")\n}\n",
		},
	}

	readFile := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		return string(b)
	}

	// Build turns for 3 repeats x 5 tasks in deterministic LoadTasks order.
	const repeats = 3
	var ctrlTurns, gatedTurns []replay.Turn
	callSeq := 0
	nextID := func(prefix string) llm.CallID {
		callSeq++
		return llm.CallID(prefix + "-" + time.Now().Format("150405") + "-" + string(rune('a'+(callSeq%26))))
	}
	for range repeats {
		for _, task := range tasks {
			spec, ok := defects[task.Meta.Name]
			if !ok {
				t.Fatalf("missing defect spec for %s", task.Meta.Name)
			}
			// Collect reference files for this task.
			refDir := filepath.Join(task.Dir, "reference")
			var refFiles []string
			_ = filepath.WalkDir(refDir, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(refDir, path)
				refFiles = append(refFiles, filepath.ToSlash(rel))
				return nil
			})

			readTargetArgs, _ := json.Marshal(map[string]any{"path": spec.targetRel})
			writeDefectArgs, _ := json.Marshal(map[string]any{"path": spec.targetRel, "content": spec.defect})

			// Control: reads target, writes defect, finishes without gate feedback.
			ctrlTurns = append(ctrlTurns,
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: nextID("c"), Name: "devcouncil_read_file", Arguments: readTargetArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 25},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: nextID("c"), Name: "devcouncil_write_file", Arguments: writeDefectArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 180, OutputTokens: 60},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Completed task."}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 210, OutputTokens: 15},
				},
			)

			// Gated: reads all ref files, writes defect, attempts finish (bounced by dcverify!), then writes full reference fix and finishes cleanly.
			for _, rel := range refFiles {
				rArgs, _ := json.Marshal(map[string]any{"path": rel})
				gatedTurns = append(gatedTurns, replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: nextID("gr"), Name: "devcouncil_read_file", Arguments: rArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 25},
				})
			}
			gatedTurns = append(gatedTurns,
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: nextID("gd"), Name: "devcouncil_write_file", Arguments: writeDefectArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 180, OutputTokens: 60},
				},
				replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Completed task."}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 210, OutputTokens: 15},
				},
			)
			for _, rel := range refFiles {
				content := readFile(filepath.Join(refDir, filepath.FromSlash(rel)))
				wArgs, _ := json.Marshal(map[string]any{"path": rel, "content": content})
				gatedTurns = append(gatedTurns, replay.Turn{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: nextID("gf"), Name: "devcouncil_write_file", Arguments: wArgs}}},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 280, OutputTokens: 110},
				})
			}
			gatedTurns = append(gatedTurns, replay.Turn{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Fixed verification findings and verified solution."}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 320, OutputTokens: 20},
			})
		}
	}

	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	caps := []llm.Capability{{
		Provider:        "replay",
		Model:           "replay-ablation-v1",
		ContextWindow:   65536,
		MaxOutputTokens: 8192,
		SupportsTools:   true,
	}}

	ctrlStart := time.Now()
	ctrlRes, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		TasksDir:         tasksDir,
		ResultsDir:       resultsDir,
		WorkDir:          filepath.Join(tmp, "work-ctrl"),
		Model:            "replay-ablation-v1",
		ConfigName:       "control",
		Tag:              "verify-gate-ab",
		Repeat:           repeats,
		MaxSteps:         15,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		ProviderOverride: replay.New(replay.Fixture{Provider: "replay", Capabilities: caps, Turns: ctrlTurns}),
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("control sweep failed: %v", err)
	}
	ctrlElapsed := time.Since(ctrlStart)

	gatedStart := time.Now()
	gatedRes, err := Run(context.Background(), RunnerConfig{
		BenchRoot:          benchRoot,
		TasksDir:           tasksDir,
		ResultsDir:         resultsDir,
		WorkDir:            filepath.Join(tmp, "work-gated"),
		Model:              "replay-ablation-v1",
		ConfigName:         "gated",
		Tag:                "verify-gate-ab",
		Repeat:             repeats,
		MaxSteps:           15,
		Timeout:            2 * time.Minute,
		AllowUncontained:   !hasLiveOSBackend(),
		EndOfTurnCheck:     true,
		DCVerifyGate:       true,
		DCVerifyBin:        dcverifyBin,
		PostTurnMaxBounces: 2,
		ProviderOverride:   replay.New(replay.Fixture{Provider: "replay", Capabilities: caps, Turns: gatedTurns}),
		Out:                &bytes.Buffer{},
		Notes:              &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("gated sweep failed: %v", err)
	}
	gatedElapsed := time.Since(gatedStart)

	t.Logf("CONTROL: passed=%v/%v (%v%%) total_wall=%.2fs", ctrlRes.Summary["passed"], ctrlRes.Summary["n"], ctrlRes.Summary["pass_rate"], ctrlElapsed.Seconds())
	t.Logf("GATED:   passed=%v/%v (%v%%) total_wall=%.2fs", gatedRes.Summary["passed"], gatedRes.Summary["n"], gatedRes.Summary["pass_rate"], gatedElapsed.Seconds())

	// Print per-episode JSON summary for noise-floor computation.
	for _, cell := range []struct {
		name string
		dir  string
	}{{"control", ctrlRes.OutDir}, {"gated", gatedRes.OutDir}} {
		entries, _ := os.ReadDir(cell.dir)
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".json") || e.Name() == "summary.json" {
				continue
			}
			raw, _ := os.ReadFile(filepath.Join(cell.dir, e.Name()))
			var ep EpisodePayload
			_ = json.Unmarshal(raw, &ep)
			t.Logf("EPISODE cell=%s task=%s rep=%d passed=%v steps=%d wall_s=%.1f verdict=%q bounces=%d gates=%v",
				cell.name, ep.Task, ep.Row.Rep, ep.Row.Passed, ep.Row.Steps, ep.Row.WallS,
				ep.Manvi.Loop.SensorVerdict, ep.Manvi.Loop.Bounces, ep.Manvi.Loop.GateFindings)
		}
	}

	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"))
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("compare.py failed: %v\n%s", err, string(cmpOut))
	}
	t.Logf("COMPARE.PY:\n%s", string(cmpOut))
}

func TestReplayDecodingRegressionGate(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	replayDir := filepath.Join(benchRoot, "ci", "replay")
	baselinePath := filepath.Join(benchRoot, "ci", "replay-baseline.json")

	srcFixture, err := os.ReadFile(filepath.Join(replayDir, "binsearch.json"))
	if err != nil {
		t.Fatalf("read binsearch replay fixture: %v", err)
	}

	cases := []struct {
		name           string
		expectedMetric string
		mutate         func(*replay.Fixture)
	}{
		{
			name:           "malformed_tool_call",
			expectedMetric: "malformed",
			mutate: func(f *replay.Fixture) {
				f.Turns[0].Malformed = []llm.MalformedCall{{
					ID:     "bad-1",
					Name:   "devcouncil_read_file",
					Reason: "truncated_json",
				}}
			},
		},
		{
			name:           "fallback_parse",
			expectedMetric: "fallback",
			mutate: func(f *replay.Fixture) {
				f.Turns[0].Decoding.FallbackFormat = "xml_tool_call"
			},
		},
		{
			name:           "arguments_repaired",
			expectedMetric: "repair",
			mutate: func(f *replay.Fixture) {
				f.Turns[0].Decoding.ArgumentsRepaired = true
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			mutReplayDir := filepath.Join(tmp, "replay")
			if err := os.MkdirAll(mutReplayDir, 0o750); err != nil {
				t.Fatalf("mkdir replay: %v", err)
			}
			var fx replay.Fixture
			if err := json.Unmarshal(srcFixture, &fx); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			tc.mutate(&fx)
			mutRaw, err := json.MarshalIndent(fx, "", "  ")
			if err != nil {
				t.Fatalf("marshal mutated fixture: %v", err)
			}
			if err := os.WriteFile(filepath.Join(mutReplayDir, "binsearch.json"), mutRaw, 0o600); err != nil {
				t.Fatalf("write mutated fixture: %v", err)
			}

			resultsDir := filepath.Join(tmp, "results")
			_, err = Run(context.Background(), RunnerConfig{
				BenchRoot:        benchRoot,
				ResultsDir:       resultsDir,
				WorkDir:          filepath.Join(tmp, "work"),
				Provider:         "replay",
				ReplayDir:        mutReplayDir,
				Model:            "replay-ci-model",
				ConfigName:       "manvi",
				Tag:              "pr-replay",
				Tasks:            []string{"binsearch"},
				Repeat:           2,
				MaxSteps:         10,
				Timeout:          2 * time.Minute,
				AllowUncontained: !hasLiveOSBackend(),
				Out:              &bytes.Buffer{},
				Notes:            &bytes.Buffer{},
			})
			if err != nil {
				t.Fatalf("manvibench replay failed: %v", err)
			}

			gateJSON := filepath.Join(tmp, "gate.json")
			cmpCmd := exec.CommandContext(
				context.Background(),
				"python3",
				filepath.Join(benchRoot, "compare.py"),
				"--tag", "pr-replay",
				"--baseline", baselinePath,
				"--max-drop", "0.0",
				"--max-malformed-rate-increase", "0.0",
				"--max-fallback-rate-increase", "0.0",
				"--max-repair-rate-increase", "0.0",
				"--fail-on-regression",
				"--no-coverage-audit",
				"--json-out", gateJSON,
			)
			cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
			cmpOut, err := cmpCmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected compare.py to fail closed on %s, but it exited 0:\n%s", tc.name, string(cmpOut))
			}

			rawGate, readErr := os.ReadFile(gateJSON)
			if readErr != nil {
				t.Fatalf("read gate json: %v\ncompare.py output:\n%s", readErr, string(cmpOut))
			}
			var report struct {
				RegressionGate struct {
					Passed         bool     `json:"passed"`
					FailureReasons []string `json:"failure_reasons"`
					Cells          map[string]struct {
						ToolCallDecoding struct {
							ExceededMetrics []string `json:"exceeded_metrics"`
						} `json:"tool_call_decoding"`
					} `json:"cells"`
				} `json:"regression_gate"`
			}
			if err := json.Unmarshal(rawGate, &report); err != nil {
				t.Fatalf("unmarshal gate json: %v", err)
			}
			if report.RegressionGate.Passed {
				t.Fatalf("expected regression_gate.passed=false for %s", tc.name)
			}
			foundReason := false
			for _, r := range report.RegressionGate.FailureReasons {
				if r == "tool_call_decoding_regression" {
					foundReason = true
					break
				}
			}
			if !foundReason {
				t.Fatalf("expected tool_call_decoding_regression in failure_reasons, got %v", report.RegressionGate.FailureReasons)
			}
			exceeded := report.RegressionGate.Cells["replay-ci-model|manvi"].ToolCallDecoding.ExceededMetrics
			foundMetric := false
			for _, m := range exceeded {
				if m == tc.expectedMetric {
					foundMetric = true
					break
				}
			}
			if !foundMetric {
				t.Fatalf("expected %q in exceeded_metrics, got %v", tc.expectedMetric, exceeded)
			}
		})
	}
}
