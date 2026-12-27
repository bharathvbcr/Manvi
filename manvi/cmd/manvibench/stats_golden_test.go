package main

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type pyBootstrapResult struct {
	Mean       *float64 `json:"mean"`
	Lo         *float64 `json:"lo"`
	Hi         *float64 `json:"hi"`
	Degenerate string   `json:"degenerate"`
}

func runPythonStatsFixture(t *testing.T, script string) []byte {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available in PATH")
	}
	benchDir, err := filepath.Abs(filepath.Join("..", "..", "..", "bench"))
	if err != nil {
		t.Fatalf("resolve bench dir: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), py, "-c", script)
	cmd.Dir = benchDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python3 stats fixture failed: %v\n%s", err, string(out))
	}
	return out
}

func TestBootstrapCIParityWithPythonStats(t *testing.T) {
	cases := []struct {
		name    string
		xs      []float64
		weights []float64
		tol     float64
	}{
		{
			name:    "balanced 5 repeats",
			xs:      []float64{0.25, 0.50, 0.75, 0.50, 1.00},
			weights: []float64{4, 4, 4, 4, 4},
			tol:     0.051, // discrete bootstrap atom is 0.25/5 = 0.05
		},
		{
			name:    "balanced 10 repeats",
			xs:      []float64{0.20, 0.35, 0.45, 0.50, 0.55, 0.60, 0.65, 0.70, 0.80, 0.90},
			weights: []float64{10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
			tol:     0.02,
		},
		{
			name:    "ragged repeats weighted",
			xs:      []float64{1.0, 0.5, 0.75, 0.25},
			weights: []float64{4, 2, 4, 3},
			tol:     0.025,
		},
		{
			name:    "all equal repeats degenerate",
			xs:      []float64{0.75, 0.75, 0.75},
			weights: []float64{4, 4, 4},
			tol:     1e-12,
		},
		{
			name:    "single repeat degenerate",
			xs:      []float64{0.5},
			weights: []float64{4},
			tol:     1e-12,
		},
		{
			name:    "empty repeats degenerate",
			xs:      []float64{},
			weights: []float64{},
			tol:     1e-12,
		},
	}

	type pyInput struct {
		Name    string    `json:"name"`
		Xs      []float64 `json:"xs"`
		Weights []float64 `json:"weights"`
	}
	inputs := make([]pyInput, len(cases))
	for i, c := range cases {
		inputs[i] = pyInput{Name: c.name, Xs: c.xs, Weights: c.weights}
	}
	payload, err := json.Marshal(inputs)
	if err != nil {
		t.Fatalf("marshal inputs: %v", err)
	}

	pyScript := `
import json, math, random
from mh import stats

cases = json.loads(` + strconvQuote(string(payload)) + `)
out = {}
for c in cases:
    xs = c["xs"]
    ws = c["weights"] if c["weights"] else None
    m, lo, hi = stats.bootstrap_ci(xs, weights=ws, n_boot=10000, alpha=0.05, rng_seed=0)
    def clean(v):
        return None if (v is None or math.isnan(v)) else v
    out[c["name"]] = {
        "mean": clean(m),
        "lo": clean(lo),
        "hi": clean(hi),
        "degenerate": stats.ci_degeneracy(xs) or "",
    }
print(json.dumps(out))
`
	raw := runPythonStatsFixture(t, pyScript)
	var pyResults map[string]pyBootstrapResult
	if err := json.Unmarshal(raw, &pyResults); err != nil {
		t.Fatalf("unmarshal python output: %v\nraw: %s", err, string(raw))
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			goCI := ComputeBootstrapCI(c.xs, c.weights, len(c.xs), 10000, 0.05, 0)
			pyCI := pyResults[c.name]

			if goCI.Degenerate != pyCI.Degenerate {
				t.Fatalf("Degenerate mismatch:\n  Go: %q\n  Py: %q", goCI.Degenerate, pyCI.Degenerate)
			}
			if (goCI.Mean == nil) != (pyCI.Mean == nil) {
				t.Fatalf("Mean nil mismatch: Go=%v Py=%v", goCI.Mean, pyCI.Mean)
			}
			if goCI.Mean != nil {
				if diff := math.Abs(*goCI.Mean - *pyCI.Mean); diff > 1e-12 {
					t.Errorf("Mean mismatch: Go=%v Py=%v (diff=%g)", *goCI.Mean, *pyCI.Mean, diff)
				}
				if diff := math.Abs(*goCI.Lo - *pyCI.Lo); diff > c.tol {
					t.Errorf("Lo mismatch beyond tolerance %g: Go=%v Py=%v (diff=%g)", c.tol, *goCI.Lo, *pyCI.Lo, diff)
				}
				if diff := math.Abs(*goCI.Hi - *pyCI.Hi); diff > c.tol {
					t.Errorf("Hi mismatch beyond tolerance %g: Go=%v Py=%v (diff=%g)", c.tol, *goCI.Hi, *pyCI.Hi, diff)
				}
			}
		})
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestMetricMeansStarvedAndMissingParity(t *testing.T) {
	rows := []map[string]any{
		{"rep": 0, "passed": true, "prompt_tokens": 1000, "output_tokens": 200, "steps": 3, "stop_reason": "end_turn"},
		{"rep": 0, "passed": false, "prompt_tokens": 0, "output_tokens": 0, "steps": 1, "stop_reason": "wall_timeout"}, // starved -> excluded
		{"rep": 1, "passed": true, "prompt_tokens": 1200, "output_tokens": 240, "steps": 4, "stop_reason": "end_turn"},
	}
	passCI := computePassRateCI(rows)
	if passCI.NUsable != 2 || passCI.NRepeats != 2 {
		t.Fatalf("expected 2 usable across 2 repeats after starved exclusion, got %+v", passCI)
	}
	if passCI.Mean == nil || *passCI.Mean != 1.0 {
		t.Fatalf("expected pass rate 1.0 after starved exclusion, got %+v", passCI)
	}

	// Missing (nil) prompt_tokens returns nil CI.
	missingRows := []map[string]any{
		{"rep": 0, "passed": true, "prompt_tokens": nil, "output_tokens": 0, "steps": 1, "stop_reason": "end_turn"},
		{"rep": 1, "passed": true, "prompt_tokens": 500, "output_tokens": 0, "steps": 1, "stop_reason": "end_turn"},
	}
	if got := computeMetricCI(missingRows, "prompt_tokens"); got != nil {
		t.Fatalf("expected nil CI when any usable row has nil prompt_tokens, got %+v", got)
	}
	// Measured zeros produce a valid 0.0 CI (degenerate all-equal).
	zeroCI := computeMetricCI(missingRows, "output_tokens")
	if zeroCI == nil || zeroCI.Mean == nil || *zeroCI.Mean != 0 {
		t.Fatalf("expected valid 0.0 CI for measured zero output_tokens, got %+v", zeroCI)
	}
	if zeroCI.Degenerate == "" {
		t.Fatalf("expected degenerate note for all-zero repeats")
	}
}

func TestComputePairedDeltasAndNoiseFloor(t *testing.T) {
	// 5 repeats x 4 tasks: manvi passes 4/4 on reps 0..3 and 3/4 on rep 4 (mean 0.95);
	// pi passes 2/4 on reps 0,2,4 and 1/4 on reps 1,3 (mean 0.40).
	var manviRows, piRows []map[string]any
	manviPasses := []int{4, 4, 4, 4, 3}
	piPasses := []int{2, 1, 2, 1, 2}
	for rep := range 5 {
		for taskIdx := range 4 {
			manviRows = append(manviRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < manviPasses[rep],
				"prompt_tokens": 1000 + rep*10,
				"output_tokens": 200 + rep*5,
				"wall_s":        10.0 + float64(rep),
				"tool_errors":   rep % 2,
				"steps":         3,
				"stop_reason":   "end_turn",
			})
			piRows = append(piRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < piPasses[rep],
				"prompt_tokens": 1500 + rep*10,
				"output_tokens": 350 + rep*5,
				"wall_s":        15.0 + float64(rep)*1.5,
				"tool_errors":   2 + (rep % 2),
				"steps":         4,
				"stop_reason":   "end_turn",
			})
		}
	}

	manviCI := computePassRateCI(manviRows)
	piCI := computePassRateCI(piRows)
	harnesses := []HarnessSummaryStats{
		{Harness: "manvi", Available: true, PassRateCI: &manviCI},
		{Harness: "pi", Available: true, PassRateCI: &piCI},
	}
	deltas := ComputePairedDeltas("manvi", harnesses, map[string][]map[string]any{
		"manvi": manviRows,
		"pi":    piRows,
	})
	if len(deltas) != 1 {
		t.Fatalf("expected 1 paired delta, got %d", len(deltas))
	}
	d := deltas[0]
	if d.Harness != "pi" || d.Reference != "manvi" || d.NRepeats != 5 {
		t.Fatalf("unexpected delta header: %+v", d)
	}
	if d.Verdict != "manvi_better" {
		t.Fatalf("Verdict = %q, want manvi_better (ci=%+v)", d.Verdict, d.PassRateDelta)
	}
	if d.PassRateDelta.Mean == nil || math.Abs(*d.PassRateDelta.Mean-0.55) > 1e-9 {
		t.Fatalf("PassRateDelta.Mean = %v, want 0.55", d.PassRateDelta.Mean)
	}
	if d.PromptTokensDelta == nil || d.PromptTokensDelta.Mean == nil || math.Abs(*d.PromptTokensDelta.Mean-(-500)) > 1e-9 {
		t.Fatalf("PromptTokensDelta = %+v, want -500", d.PromptTokensDelta)
	}
	if d.OutputTokensDelta == nil || d.OutputTokensDelta.Mean == nil || math.Abs(*d.OutputTokensDelta.Mean-(-150)) > 1e-9 {
		t.Fatalf("OutputTokensDelta = %+v, want -150", d.OutputTokensDelta)
	}
	// wall_s delta per rep: (10+rep) - (15+1.5*rep) = -5 - 0.5*rep -> mean over rep 0..4 is -6.0
	if d.WallSDelta == nil || d.WallSDelta.Mean == nil || math.Abs(*d.WallSDelta.Mean-(-6.0)) > 1e-9 {
		t.Fatalf("WallSDelta = %+v, want mean -6.0", d.WallSDelta)
	}
	if d.WallSDelta.Lo == nil || d.WallSDelta.Hi == nil || *d.WallSDelta.Hi >= 0 {
		t.Fatalf("WallSDelta 95%% CI should be strictly negative: %+v", d.WallSDelta)
	}
	// tool_errors delta per rep: (rep%2) - (2 + rep%2) = -2.0
	if d.ToolErrorsDelta == nil || d.ToolErrorsDelta.Mean == nil || math.Abs(*d.ToolErrorsDelta.Mean-(-2.0)) > 1e-9 {
		t.Fatalf("ToolErrorsDelta = %+v, want mean -2.0", d.ToolErrorsDelta)
	}

	nf := ComputeNoiseFloor(5, 4, harnesses)
	if nf == nil {
		t.Fatal("expected non-nil NoiseFloor")
	}
	if nf.TotalEpisodes != 20 || math.Abs(nf.SingleEpisodeStep-0.05) > 1e-9 {
		t.Fatalf("unexpected NoiseFloor: %+v", nf)
	}
	if nf.MinDetectableDelta95 <= 0 || !strings.Contains(nf.Note, "noise floor") {
		t.Fatalf("unexpected NoiseFloor MDE/note: %+v", nf)
	}
}

func TestComputePairedDeltasWallSAndMissingToolErrorsAndReferenceVerdict(t *testing.T) {
	var refRows, compRows []map[string]any
	refPasses := []int{4, 4, 3, 4, 4}
	compPasses := []int{1, 2, 1, 2, 1}
	for rep := range 5 {
		for taskIdx := range 4 {
			refRows = append(refRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < refPasses[rep],
				"prompt_tokens": 800,
				"output_tokens": 120,
				"wall_s":        4.0 + float64(rep)*0.5,
				"tool_errors":   0,
				"steps":         2,
				"stop_reason":   "end_turn",
			})
			compRows = append(compRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < compPasses[rep],
				"prompt_tokens": 1100,
				"output_tokens": 200,
				"wall_s":        9.0 + float64(rep)*1.0,
				"tool_errors":   nil, // unmeasured on comparator arm
				"steps":         3,
				"stop_reason":   "end_turn",
			})
		}
	}

	refCI := computePassRateCI(refRows)
	compCI := computePassRateCI(compRows)
	harnesses := []HarnessSummaryStats{
		{Harness: "manvi-cli", Available: true, PassRateCI: &refCI},
		{Harness: "aider", Available: true, PassRateCI: &compCI},
	}
	deltas := ComputePairedDeltas("manvi-cli", harnesses, map[string][]map[string]any{
		"manvi-cli": refRows,
		"aider":     compRows,
	})
	if len(deltas) != 1 {
		t.Fatalf("expected 1 paired delta, got %d", len(deltas))
	}
	d := deltas[0]
	if d.Reference != "manvi-cli" || d.Harness != "aider" {
		t.Fatalf("unexpected reference/harness: %+v", d)
	}
	if d.Verdict != "reference_better" {
		t.Fatalf("Verdict = %q, want reference_better for non-manvi baseline", d.Verdict)
	}
	if d.WallSDelta == nil || d.WallSDelta.Mean == nil || math.Abs(*d.WallSDelta.Mean-(-6.0)) > 1e-9 {
		t.Fatalf("WallSDelta = %+v, want mean -6.0", d.WallSDelta)
	}
	if d.ToolErrorsDelta != nil {
		t.Fatalf("expected nil ToolErrorsDelta when comparator has null tool_errors, got %+v", d.ToolErrorsDelta)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal PairedHarnessDelta: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal PairedHarnessDelta: %v", err)
	}
	if val, ok := m["tool_errors_delta"]; !ok || val != nil {
		t.Fatalf("tool_errors_delta = %#v (exists=%v), want JSON null in %s", val, ok, string(raw))
	}
	if val, ok := m["wall_s_delta"]; !ok || val == nil {
		t.Fatalf("wall_s_delta = %#v (exists=%v), want populated CI in %s", val, ok, string(raw))
	}
}

// TestHarnessStatsCIOracleCompareCellEstimate checks the Go head-to-head
// statistics against bench/compare.py on the same episode rows: the pass-rate
// interval against compare._cell_estimate (which compare.py publishes for
// every cell) and the token interval against compare._cell_metric_estimates.
// Means must agree exactly; the bootstrap bounds come from different RNGs, so
// they must agree within the Monte Carlo spread at 10,000 resamples.
func TestHarnessStatsCIOracleCompareCellEstimate(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available in PATH")
	}
	var rows []map[string]any
	passes := []int{4, 2, 3, 1, 4}
	for rep := range 5 {
		for task := range 4 {
			rows = append(rows, map[string]any{
				"task":          fmt.Sprintf("t%d", task),
				"rep":           rep,
				"passed":        task < passes[rep],
				"steps":         3 + task,
				"prompt_tokens": 900 + 37*rep + 11*task,
				"output_tokens": 150 + 5*rep,
				"stop_reason":   "finished",
			})
		}
	}
	// A first-turn starved episode: both sides must drop it from every
	// denominator.
	rows = append(rows, map[string]any{
		"task": "t9", "rep": 2, "passed": false, "steps": 1,
		"prompt_tokens": 0, "output_tokens": 0, "stop_reason": "wall_timeout",
	})
	payload, err := json.Marshal(rows)
	if err != nil {
		t.Fatalf("marshal rows: %v", err)
	}

	script := `
import json, math, sys
import compare
rows = json.load(sys.stdin)
_, _, (m, lo, hi) = compare._cell_estimate(rows)
pt = compare._cell_metric_estimates(rows)["prompt_tokens"]
def clean(v):
    return None if v is None or (isinstance(v, float) and math.isnan(v)) else v
print(json.dumps({"pass": [clean(m), clean(lo), clean(hi)],
                  "prompt": [clean(pt["mean"]), clean(pt["lo"]), clean(pt["hi"])],
                  "n_usable": pt["n_usable"]}))
`
	cmd := exec.CommandContext(t.Context(), py, "-c", script)
	cmd.Dir = repoBenchRoot(t)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	cmd.Stdin = strings.NewReader(string(payload))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("compare.py oracle failed: %v", err)
	}
	var oracle struct {
		Pass    []*float64 `json:"pass"`
		Prompt  []*float64 `json:"prompt"`
		NUsable int        `json:"n_usable"`
	}
	if err := json.Unmarshal(out, &oracle); err != nil {
		t.Fatalf("decode oracle output %q: %v", out, err)
	}

	compare3 := func(name string, got BootstrapCI, want []*float64, meanTol, boundTol float64) {
		t.Helper()
		if len(want) != 3 || want[0] == nil || want[1] == nil || want[2] == nil {
			t.Fatalf("%s: oracle returned %v", name, want)
		}
		if got.Mean == nil || got.Lo == nil || got.Hi == nil {
			t.Fatalf("%s: Go returned nil bounds %+v", name, got)
		}
		if d := math.Abs(*got.Mean - *want[0]); d > meanTol {
			t.Errorf("%s mean: Go %v, compare.py %v", name, *got.Mean, *want[0])
		}
		if d := math.Abs(*got.Lo - *want[1]); d > boundTol {
			t.Errorf("%s lo: Go %v, compare.py %v (|d|=%g > %g)", name, *got.Lo, *want[1], d, boundTol)
		}
		if d := math.Abs(*got.Hi - *want[2]); d > boundTol {
			t.Errorf("%s hi: Go %v, compare.py %v (|d|=%g > %g)", name, *got.Hi, *want[2], d, boundTol)
		}
	}
	passCI := computePassRateCI(rows)
	if passCI.NUsable != 20 {
		t.Fatalf("Go pass CI n_usable = %d, want 20 (the starved row excluded)", passCI.NUsable)
	}
	compare3("pass rate", passCI, oracle.Pass, 1e-12, 0.051)

	promptCI := computeMetricCI(rows, "prompt_tokens")
	if promptCI == nil {
		t.Fatal("Go prompt_tokens CI is nil")
	}
	if oracle.NUsable != promptCI.NUsable {
		t.Errorf("prompt_tokens n_usable: Go %d, compare.py %d", promptCI.NUsable, oracle.NUsable)
	}
	compare3("prompt_tokens", *promptCI, oracle.Prompt, 1e-9, 8)
}

func TestBuildSummaryAndHarnessStatsSerializeMissingAsNull(t *testing.T) {
	dir := t.TempDir()
	ep := map[string]any{
		"model":    "m",
		"config":   map[string]any{"name": "aider"},
		"task":     "alpha",
		"protocol": map[string]any{"max_steps": 10},
		"run":      map[string]any{"tag": "t"},
		"row": map[string]any{
			"task":          "alpha",
			"rep":           0,
			"passed":        true,
			"wall_s":        2.5,
			"steps":         nil,
			"prompt_tokens": nil,
			"output_tokens": nil,
			"tool_calls":    nil,
			"tool_errors":   nil,
			"cost_usd":      nil,
		},
	}
	if err := WriteJSONAtomic(filepath.Join(dir, "alpha.rep0.json"), ep); err != nil {
		t.Fatal(err)
	}
	summary, err := BuildSummary(dir, "m", map[string]any{"name": "aider"}, map[string]any{"max_steps": 10}, nil)
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	rawSummary, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	var decodedSummary map[string]any
	if err := json.Unmarshal(rawSummary, &decodedSummary); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	for _, field := range []string{"prompt_tokens", "output_tokens", "tool_calls", "tool_errors", "tool_error_rate_per_episode", "tool_error_rate_per_call"} {
		val, exists := decodedSummary[field]
		if !exists {
			t.Errorf("summary.json missing key %q: %s", field, string(rawSummary))
		} else if val != nil {
			t.Errorf("summary.json %q = %#v, want JSON null", field, val)
		}
	}

	rows := []map[string]any{ep["row"].(map[string]any)}
	stats := ComputeHarnessStats("aider", "/bin/aider", rows)
	rawStats, err := json.Marshal(stats)
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	var decodedStats map[string]any
	if err := json.Unmarshal(rawStats, &decodedStats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	for _, field := range []string{"prompt_tokens", "output_tokens", "tool_errors", "cost_usd"} {
		val, exists := decodedStats[field]
		if !exists {
			t.Errorf("HarnessSummaryStats missing key %q: %s", field, string(rawStats))
		} else if val != nil {
			t.Errorf("HarnessSummaryStats %q = %#v, want JSON null", field, val)
		}
	}
	perTask, _ := decodedStats["per_task"].(map[string]any)
	alphaTask, _ := perTask["alpha"].(map[string]any)
	for _, field := range []string{"prompt_tokens", "output_tokens", "tool_errors", "cost_usd"} {
		val, exists := alphaTask[field]
		if !exists {
			t.Errorf("TaskHarnessStats missing key %q: %s", field, string(rawStats))
		} else if val != nil {
			t.Errorf("TaskHarnessStats %q = %#v, want JSON null", field, val)
		}
	}
}

func TestComputePairedDeltasWallSToolErrorsAndManviCLIFallback(t *testing.T) {
	var cliRows, aiderRows []map[string]any
	for rep := range 4 {
		cliRows = append(cliRows, map[string]any{
			"task":          "t1",
			"rep":           rep,
			"passed":        true,
			"prompt_tokens": 1000,
			"output_tokens": 200,
			"wall_s":        10.0 + float64(rep),
			"tool_errors":   1,
			"steps":         3,
			"stop_reason":   "end_turn",
		})
		aiderRows = append(aiderRows, map[string]any{
			"task":          "t1",
			"rep":           rep,
			"passed":        rep%2 == 0,
			"prompt_tokens": 1400,
			"output_tokens": 300,
			"wall_s":        16.0 + float64(rep),
			"tool_errors":   3,
			"steps":         4,
			"stop_reason":   "end_turn",
		})
	}
	cliCI := computePassRateCI(cliRows)
	aiderCI := computePassRateCI(aiderRows)
	harnesses := []HarnessSummaryStats{
		{Harness: "manvi-cli", Available: true, PassRateCI: &cliCI},
		{Harness: "aider", Available: true, PassRateCI: &aiderCI},
	}
	rowsByHarness := map[string][]map[string]any{
		"manvi-cli": cliRows,
		"aider":     aiderRows,
	}

	ref := selectReferenceHarness(harnesses, rowsByHarness)
	if ref != "manvi-cli" {
		t.Fatalf("selectReferenceHarness = %q, want manvi-cli", ref)
	}
	deltas := ComputePairedDeltas("manvi", harnesses, rowsByHarness)
	if len(deltas) != 1 {
		t.Fatalf("expected 1 paired delta when manvi-cli is the only Manvi arm, got %d", len(deltas))
	}
	d := deltas[0]
	if d.Reference != "manvi-cli" || d.Harness != "aider" {
		t.Fatalf("unexpected delta arms: %+v", d)
	}
	if d.WallSDelta == nil || d.WallSDelta.Mean == nil || math.Abs(*d.WallSDelta.Mean-(-6.0)) > 1e-9 {
		t.Fatalf("WallSDelta = %+v, want -6.0", d.WallSDelta)
	}
	if d.ToolErrorsDelta == nil || d.ToolErrorsDelta.Mean == nil || math.Abs(*d.ToolErrorsDelta.Mean-(-2.0)) > 1e-9 {
		t.Fatalf("ToolErrorsDelta = %+v, want -2.0", d.ToolErrorsDelta)
	}

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal PairedHarnessDelta: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal PairedHarnessDelta: %v", err)
	}
	if _, ok := m["wall_s_delta"]; !ok {
		t.Errorf("expected wall_s_delta in JSON: %s", string(raw))
	}
	if _, ok := m["tool_errors_delta"]; !ok {
		t.Errorf("expected tool_errors_delta in JSON: %s", string(raw))
	}

	md := RenderHeadToHeadMarkdown(HeadToHeadReport{
		Tag:             "cli-parity",
		ScheduleMode:    "interleaved",
		Seed:            1,
		Repeat:          4,
		Tasks:           []string{"t1"},
		ActiveHarnesses: []string{"manvi-cli", "aider"},
		Harnesses:       harnesses,
		PairedDeltas:    deltas,
	})
	if !strings.Contains(md, "## Paired Deltas vs manvi-cli") {
		t.Errorf("expected active reference arm heading in markdown:\n%s", md)
	}
	if !strings.Contains(md, "Wall Time Delta (s, 95% CI)") || !strings.Contains(md, "Tool Errors Delta (95% CI)") {
		t.Errorf("expected Wall Time and Tool Errors delta columns in markdown:\n%s", md)
	}
}

func TestComputePairedDeltasAllPairsFourMetricsWithoutManvi(t *testing.T) {
	// Three active harnesses without "manvi": manvi-cli, claude, codex,
	// plus one unavailable harness ("opencode") that must never be paired.
	var cliRows, claudeRows, codexRows []map[string]any
	cliPasses := []int{4, 4, 4, 3, 4}
	claudePasses := []int{3, 3, 2, 3, 2}
	codexPasses := []int{1, 2, 1, 1, 2}
	for rep := range 5 {
		for taskIdx := range 4 {
			cliRows = append(cliRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < cliPasses[rep],
				"prompt_tokens": 1000 + rep*10,
				"output_tokens": 200 + rep*5,
				"wall_s":        10.0 + float64(rep),
				"tool_errors":   0,
				"steps":         3,
				"stop_reason":   "end_turn",
			})
			claudeRows = append(claudeRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < claudePasses[rep],
				"prompt_tokens": 1400 + rep*10,
				"output_tokens": 300 + rep*5,
				"wall_s":        15.0 + float64(rep),
				"tool_errors":   1,
				"steps":         4,
				"stop_reason":   "end_turn",
			})
			codexRows = append(codexRows, map[string]any{
				"rep":           rep,
				"passed":        taskIdx < codexPasses[rep],
				"prompt_tokens": 1800 + rep*10,
				"output_tokens": 450 + rep*5,
				"wall_s":        22.0 + float64(rep),
				"tool_errors":   3,
				"steps":         5,
				"stop_reason":   "end_turn",
			})
		}
	}

	harnesses := []HarnessSummaryStats{
		{Harness: "manvi-cli", Available: true},
		{Harness: "claude", Available: true},
		{Harness: "codex", Available: true},
		{Harness: "opencode", Available: false, UnavailableReason: "unverified"},
	}
	rowsByHarness := map[string][]map[string]any{
		"manvi-cli": cliRows,
		"claude":    claudeRows,
		"codex":     codexRows,
	}

	deltas := ComputePairedDeltas("", harnesses, rowsByHarness)
	if len(deltas) != 3 {
		t.Fatalf("expected 3 ordered active pairs, got %d: %+v", len(deltas), deltas)
	}

	type wantPair struct {
		ref        string
		comp       string
		passDelta  float64
		promptDiff float64
		outDiff    float64
		wallDiff   float64
		errDiff    float64
		verdict    string
	}
	wants := []wantPair{
		{ref: "manvi-cli", comp: "claude", passDelta: 0.30, promptDiff: -400, outDiff: -100, wallDiff: -5.0, errDiff: -1.0, verdict: "reference_better"},
		{ref: "manvi-cli", comp: "codex", passDelta: 0.60, promptDiff: -800, outDiff: -250, wallDiff: -12.0, errDiff: -3.0, verdict: "reference_better"},
		{ref: "claude", comp: "codex", passDelta: 0.30, promptDiff: -400, outDiff: -150, wallDiff: -7.0, errDiff: -2.0, verdict: "reference_better"},
	}
	for i, w := range wants {
		d := deltas[i]
		if d.Reference != w.ref || d.Harness != w.comp || d.NRepeats != 5 {
			t.Fatalf("pair[%d] = (%s vs %s, n=%d), want (%s vs %s, n=5)", i, d.Reference, d.Harness, d.NRepeats, w.ref, w.comp)
		}
		if d.Verdict != w.verdict {
			t.Errorf("pair[%d] verdict = %q, want %q", i, d.Verdict, w.verdict)
		}
		if d.PassRateDelta.Mean == nil || math.Abs(*d.PassRateDelta.Mean-w.passDelta) > 1e-9 {
			t.Errorf("pair[%d] PassRateDelta.Mean = %v, want %v", i, d.PassRateDelta.Mean, w.passDelta)
		}
		if d.PromptTokensDelta == nil || d.PromptTokensDelta.Mean == nil || math.Abs(*d.PromptTokensDelta.Mean-w.promptDiff) > 1e-9 {
			t.Errorf("pair[%d] PromptTokensDelta = %+v, want %v", i, d.PromptTokensDelta, w.promptDiff)
		}
		if d.OutputTokensDelta == nil || d.OutputTokensDelta.Mean == nil || math.Abs(*d.OutputTokensDelta.Mean-w.outDiff) > 1e-9 {
			t.Errorf("pair[%d] OutputTokensDelta = %+v, want %v", i, d.OutputTokensDelta, w.outDiff)
		}
		if d.WallSDelta == nil || d.WallSDelta.Mean == nil || math.Abs(*d.WallSDelta.Mean-w.wallDiff) > 1e-9 {
			t.Errorf("pair[%d] WallSDelta = %+v, want %v", i, d.WallSDelta, w.wallDiff)
		}
		if d.ToolErrorsDelta == nil || d.ToolErrorsDelta.Mean == nil || math.Abs(*d.ToolErrorsDelta.Mean-w.errDiff) > 1e-9 {
			t.Errorf("pair[%d] ToolErrorsDelta = %+v, want %v", i, d.ToolErrorsDelta, w.errDiff)
		}
	}

	// Verify Markdown rendering displays Reference, Comparator, Wall Delta, and
	// Tool Errors Delta columns without hardcoded "manvi" headings.
	md := RenderHeadToHeadMarkdown(HeadToHeadReport{
		Tag:             "three-arm-no-manvi",
		ScheduleMode:    "interleaved",
		Seed:            42,
		Repeat:          5,
		Tasks:           []string{"t0", "t1", "t2", "t3"},
		ActiveHarnesses: []string{"manvi-cli", "claude", "codex"},
		Harnesses:       harnesses[:3],
		Unavailable:     harnesses[3:],
		PairedDeltas:    deltas,
	})
	if strings.Contains(md, "## Paired Deltas vs manvi") {
		t.Fatalf("markdown must not hardcode '## Paired Deltas vs manvi':\n%s", md)
	}
	for _, want := range []string{
		"## Paired Deltas\n",
		"| Reference | Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Wall Delta (s, 95% CI) | Tool Errors Delta (95% CI) | Pass-Rate Verdict |",
		"| manvi-cli | claude | 5 |",
		"| manvi-cli | codex | 5 |",
		"| claude | codex | 5 |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
}
