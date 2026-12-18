package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

type stubStarvationProvider struct {
	name string
	err  error
}

func (p *stubStarvationProvider) Name() string { return p.name }

func (p *stubStarvationProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:        p.name,
		Model:           model,
		ContextWindow:   32768,
		MaxOutputTokens: 4096,
		SupportsTools:   true,
	}, true
}

func (p *stubStarvationProvider) Stream(_ context.Context, _ llm.Request) (llm.Stream, error) {
	return nil, p.err
}

func TestEpisodeRowStarvedServingJSONRoundTrip(t *testing.T) {
	t.Run("unrecorded telemetry with starved_serving false", func(t *testing.T) {
		row := EpisodeRow{
			Task:                "binsearch",
			Rep:                 0,
			Harness:             "aider",
			Passed:              false,
			StopReason:          "timeout",
			StepsMissing:        true,
			PromptTokensMissing: true,
			OutputTokensMissing: true,
			StarvedServing:      false,
			Errors:              []string{"episode timed out after 30s"},
		}
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal map: %v", err)
		}
		v, ok := m["starved_serving"].(bool)
		if !ok || v {
			t.Fatalf("starved_serving = %#v, want false", m["starved_serving"])
		}
		for _, field := range []string{"steps", "prompt_tokens", "output_tokens"} {
			if val, exists := m[field]; !exists || val != nil {
				t.Fatalf("field %q = %#v (exists=%v), want JSON null", field, val, exists)
			}
		}
		if isStarvedEpisode(m) {
			t.Fatalf("timed-out external row with starved_serving=false must not be classified as starved")
		}

		var rt EpisodeRow
		if err := json.Unmarshal(raw, &rt); err != nil {
			t.Fatalf("unmarshal EpisodeRow: %v", err)
		}
		if rt.StarvedServing || !rt.StepsMissing || !rt.PromptTokensMissing || !rt.OutputTokensMissing {
			t.Fatalf("unexpected round-trip EpisodeRow: %+v", rt)
		}
	})

	t.Run("local serving starvation true", func(t *testing.T) {
		row := EpisodeRow{
			Task:           "binsearch",
			Rep:            1,
			Harness:        "manvi",
			Passed:         false,
			StopReason:     "loop_error",
			Steps:          1,
			OutputTokens:   0,
			StarvedServing: true,
		}
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal row: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal map: %v", err)
		}
		v, ok := m["starved_serving"].(bool)
		if !ok || !v {
			t.Fatalf("starved_serving = %#v, want true", m["starved_serving"])
		}
		if !isStarvedEpisode(m) {
			t.Fatalf("row with starved_serving=true must be classified as starved")
		}
		var rt EpisodeRow
		if err := json.Unmarshal(raw, &rt); err != nil {
			t.Fatalf("unmarshal EpisodeRow: %v", err)
		}
		if !rt.StarvedServing {
			t.Fatalf("round-trip lost StarvedServing=true: %+v", rt)
		}
	})
}

func TestExternalDriversTimeoutNeverEmitServingStarvation(t *testing.T) {
	tmp := t.TempDir()
	sandbox := filepath.Join(tmp, "sandbox")
	if err := os.MkdirAll(sandbox, 0o755); err != nil {
		t.Fatalf("mkdir sandbox: %v", err)
	}
	hangBin := filepath.Join(tmp, "hang-cli")
	if err := os.WriteFile(hangBin, []byte("#!/bin/sh\nsleep 10\n"), 0o755); err != nil {
		t.Fatalf("write hang script: %v", err)
	}

	req := EpisodeRequest{
		Task:       Task{Meta: TaskMeta{Name: "smoke"}, Instruction: "Fix the bug."},
		SandboxDir: sandbox,
		Model:      "test-model",
		Timeout:    150 * time.Millisecond,
	}

	checkOutcome := func(t *testing.T, name string, out DriverOutcome) {
		t.Helper()
		if out.StarvedServing {
			t.Fatalf("%s: StarvedServing = true on external timeout, want false", name)
		}
		if !out.StepsMissing || !out.OutputTokensMissing {
			t.Fatalf("%s: expected missing telemetry flags on hang timeout, got %+v", name, out)
		}
		row := EpisodeRow{
			Task:                "smoke",
			Rep:                 0,
			Harness:             name,
			Passed:              false,
			StopReason:          out.StopReason,
			Steps:               out.Steps,
			StepsMissing:        out.StepsMissing,
			PromptTokens:        out.PromptTokens,
			PromptTokensMissing: out.PromptTokensMissing,
			OutputTokens:        out.OutputTokens,
			OutputTokensMissing: out.OutputTokensMissing,
			StarvedServing:      out.StarvedServing,
			Errors:              out.Errors,
		}
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("%s: marshal row: %v", name, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("%s: decode row: %v", name, err)
		}
		if isStarvedEpisode(decoded) {
			t.Fatalf("%s: external timeout row classified as starved: %s", name, string(raw))
		}
		if got := len(usableRows([]map[string]any{decoded})); got != 1 {
			t.Fatalf("%s: usableRows = %d, want 1 (scored as failure)", name, got)
		}
	}

	t.Run("ManviCLIDriver", func(t *testing.T) {
		drv := &ManviCLIDriver{Binary: hangBin}
		out, err := drv.RunEpisode(context.Background(), req)
		if err != nil {
			t.Fatalf("ManviCLIDriver.RunEpisode: %v", err)
		}
		checkOutcome(t, "manvi-cli", out)
	})

	t.Run("GenericCLIDriver", func(t *testing.T) {
		drv := &GenericCLIDriver{DriverName: "aider", Binary: hangBin}
		out, err := drv.RunEpisode(context.Background(), req)
		if err != nil {
			t.Fatalf("GenericCLIDriver.RunEpisode: %v", err)
		}
		checkOutcome(t, "aider", out)
	})

	t.Run("drainManagedSession", func(t *testing.T) {
		epCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		<-epCtx.Done()
		out, err := drainManagedSession(
			epCtx,
			time.Now(),
			"claude-sonnet-4-6",
			func() codingagent.Effective { return codingagent.Effective{Model: "claude-sonnet-4-6"} },
			func(_ context.Context) (codingagent.Event, error) {
				return codingagent.Event{}, context.DeadlineExceeded
			},
			func(_ context.Context, _ codingagent.Request, _ codingagent.Response) error { return nil },
			func() (codingagent.Exit, error) { return codingagent.Exit{Code: 124}, nil },
		)
		if err != nil {
			t.Fatalf("drainManagedSession: %v", err)
		}
		checkOutcome(t, "claude", out)
	})
}

func TestInProcessDriverStarvedServingClassification(t *testing.T) {
	cases := []struct {
		name         string
		providerName string
		streamErr    error
		wantStarved  bool
	}{
		{
			name:         "local provider first-turn deadline exceeded is starved",
			providerName: "local",
			streamErr:    context.DeadlineExceeded,
			wantStarved:  true,
		},
		{
			name:         "anthropic provider first-turn deadline exceeded is not starved",
			providerName: "anthropic",
			streamErr:    context.DeadlineExceeded,
			wantStarved:  false,
		},
		{
			name:         "local provider non-timeout error is not starved",
			providerName: "local",
			streamErr:    errors.New("HTTP 500: internal server error"),
			wantStarved:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			sandbox := filepath.Join(tmp, "sandbox")
			privTmp := filepath.Join(tmp, "tmp")
			if err := os.MkdirAll(sandbox, 0o755); err != nil {
				t.Fatalf("mkdir sandbox: %v", err)
			}
			if err := os.MkdirAll(privTmp, 0o700); err != nil {
				t.Fatalf("mkdir privTmp: %v", err)
			}
			reg, err := harnessrun.BuildFlagRegistry(nil)
			if err != nil {
				t.Fatalf("BuildFlagRegistry: %v", err)
			}
			drv := &ManviInProcessDriver{}
			out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
				Task: Task{
					Meta:        TaskMeta{Name: "smoke"},
					Instruction: "Fix the bug.",
				},
				SandboxDir:       sandbox,
				PrivateTmpDir:    privTmp,
				BenchRoot:        repoBenchRoot(t),
				Provider:         tc.providerName,
				Model:            "test-model",
				MaxSteps:         5,
				Timeout:          5 * time.Second,
				AllowUncontained: true,
				Notes:            io.Discard,
				Flags:            reg,
				ProviderOverride: &stubStarvationProvider{
					name: tc.providerName,
					err:  tc.streamErr,
				},
			})
			if err != nil {
				t.Fatalf("RunEpisode failed: %v", err)
			}
			if out.StarvedServing != tc.wantStarved {
				t.Fatalf("StarvedServing = %v, want %v (stop=%q errs=%v steps=%d outTok=%d)",
					out.StarvedServing, tc.wantStarved, out.StopReason, out.Errors, out.Steps, out.OutputTokens)
			}
		})
	}
}

func TestIsStarvedEpisodeExplicitAndLegacyParityWithPython(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available in PATH")
	}

	cases := []struct {
		name string
		row  map[string]any
		want bool
	}{
		{
			name: "explicit true overrides non-timeout stop_reason",
			row: map[string]any{
				"starved_serving": true,
				"steps":           1,
				"output_tokens":   0,
				"stop_reason":     "loop_error",
			},
			want: true,
		},
		{
			name: "explicit false overrides timeout text and measured zeros",
			row: map[string]any{
				"starved_serving": false,
				"steps":           1,
				"output_tokens":   0,
				"stop_reason":     "wall_timeout",
				"errors":          []any{"episode timed out after 30s"},
			},
			want: false,
		},
		{
			name: "explicit false with null telemetry timeout",
			row: map[string]any{
				"starved_serving": false,
				"steps":           nil,
				"output_tokens":   nil,
				"stop_reason":     "timeout",
				"errors":          []any{"episode timed out after 30s"},
			},
			want: false,
		},
		{
			name: "legacy measured zero wall_timeout is starved",
			row: map[string]any{
				"steps":         1,
				"output_tokens": 0,
				"stop_reason":   "wall_timeout",
			},
			want: true,
		},
		{
			name: "legacy measured zero ModelError timeout is starved",
			row: map[string]any{
				"steps":         1,
				"output_tokens": 0,
				"stop_reason":   "error:ModelError",
				"errors":        []any{"ModelError: TimeoutError: timed out"},
			},
			want: true,
		},
		{
			name: "legacy null steps and null output_tokens timeout is NOT starved",
			row: map[string]any{
				"steps":         nil,
				"output_tokens": nil,
				"stop_reason":   "timeout",
				"errors":        []any{"episode timed out after 30s"},
			},
			want: false,
		},
		{
			name: "legacy null steps with zero output_tokens wall_timeout is NOT starved",
			row: map[string]any{
				"steps":         nil,
				"output_tokens": 0,
				"stop_reason":   "wall_timeout",
			},
			want: false,
		},
		{
			name: "legacy one step with null output_tokens wall_timeout is NOT starved",
			row: map[string]any{
				"steps":         1,
				"output_tokens": nil,
				"stop_reason":   "wall_timeout",
			},
			want: false,
		},
		{
			name: "legacy missing telemetry fields timeout is NOT starved",
			row: map[string]any{
				"stop_reason": "wall_timeout",
				"errors":      []any{"timed out"},
			},
			want: false,
		},
		{
			name: "legacy measured zero non-timeout HTTP 500 is NOT starved",
			row: map[string]any{
				"steps":         1,
				"output_tokens": 0,
				"stop_reason":   "error:ModelError",
				"errors":        []any{"ModelError: HTTP 500"},
			},
			want: false,
		},
		{
			name: "legacy step 2 timeout is NOT starved",
			row: map[string]any{
				"steps":         2,
				"output_tokens": 0,
				"stop_reason":   "wall_timeout",
			},
			want: false,
		},
	}

	type pyInput struct {
		Name string         `json:"name"`
		Row  map[string]any `json:"row"`
	}
	inputs := make([]pyInput, len(cases))
	for i, c := range cases {
		inputs[i] = pyInput{Name: c.name, Row: c.row}
	}
	payload, err := json.Marshal(inputs)
	if err != nil {
		t.Fatalf("marshal inputs: %v", err)
	}

	script := `
import json, sys
from mh.runtime import is_starved_episode
cases = json.load(sys.stdin)
print(json.dumps({c["name"]: bool(is_starved_episode(c["row"])) for c in cases}))
`
	cmd := exec.Command(py, "-c", script)
	cmd.Dir = repoBenchRoot(t)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	cmd.Stdin = strings.NewReader(string(payload))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python oracle failed: %v", err)
	}
	var pyRes map[string]bool
	if err := json.Unmarshal(out, &pyRes); err != nil {
		t.Fatalf("unmarshal python result: %v\n%s", err, string(out))
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotGo := isStarvedEpisode(tc.row)
			gotPy := pyRes[tc.name]
			if gotGo != tc.want {
				t.Errorf("Go isStarvedEpisode = %v, want %v", gotGo, tc.want)
			}
			if gotPy != tc.want {
				t.Errorf("Python is_starved_episode = %v, want %v", gotPy, tc.want)
			}
			if gotGo != gotPy {
				t.Errorf("Go/Python parity mismatch: Go=%v Py=%v", gotGo, gotPy)
			}
		})
	}
}

func TestComputeHarnessStatsAndMarkdownAlignsUsableDenominatorAndStarved(t *testing.T) {
	// 4/10 passes + 6/10 external-harness null-telemetry timeouts (starved_serving=false):
	// none are starved, so PassRate == 40.0% and PassRateCI.Mean == 0.40.
	var aiderRows []map[string]any
	for rep := range 2 {
		for task := range 5 {
			passed := task < 2
			row := map[string]any{
				"task":            "t" + string(rune('0'+task)),
				"rep":             rep,
				"passed":          passed,
				"steps":           nil,
				"prompt_tokens":   nil,
				"output_tokens":   nil,
				"wall_s":          10.0,
				"stop_reason":     "end_turn",
				"starved_serving": false,
			}
			if !passed {
				row["stop_reason"] = "timeout"
				row["errors"] = []any{"episode timed out after 30s"}
			}
			aiderRows = append(aiderRows, row)
		}
	}

	aiderStats := ComputeHarnessStats("aider", "/usr/bin/aider", aiderRows)
	if aiderStats.N != 10 || aiderStats.NUsable != 10 || aiderStats.NStarved != 0 {
		t.Fatalf("aider counts = (N=%d, NUsable=%d, NStarved=%d), want (10, 10, 0)",
			aiderStats.N, aiderStats.NUsable, aiderStats.NStarved)
	}
	if aiderStats.Passed != 4 || aiderStats.PassRate != 40.0 {
		t.Fatalf("aider Passed=%d PassRate=%.1f, want 4 and 40.0", aiderStats.Passed, aiderStats.PassRate)
	}
	if aiderStats.PassRateCI == nil || aiderStats.PassRateCI.Mean == nil || *aiderStats.PassRateCI.Mean != 0.4 {
		t.Fatalf("aider PassRateCI = %+v, want mean 0.4", aiderStats.PassRateCI)
	}

	// 4/10 passes + 6/10 local-serving starved episodes (starved_serving=true):
	// PassRate and PassRateCI both use usableRows (4/4 = 100.0%), and NStarved == 6.
	var manviRows []map[string]any
	for rep := range 2 {
		for task := range 5 {
			if task < 2 {
				manviRows = append(manviRows, map[string]any{
					"task":            "t" + string(rune('0'+task)),
					"rep":             rep,
					"passed":          true,
					"steps":           3,
					"prompt_tokens":   500,
					"output_tokens":   100,
					"wall_s":          5.0,
					"stop_reason":     "end_turn",
					"starved_serving": false,
				})
			} else {
				manviRows = append(manviRows, map[string]any{
					"task":            "t" + string(rune('0'+task)),
					"rep":             rep,
					"passed":          false,
					"steps":           1,
					"prompt_tokens":   0,
					"output_tokens":   0,
					"wall_s":          600.0,
					"stop_reason":     "loop_error",
					"starved_serving": true,
				})
			}
		}
	}
	manviStats := ComputeHarnessStats("manvi", "in-process", manviRows)
	if manviStats.N != 10 || manviStats.NUsable != 4 || manviStats.NStarved != 6 {
		t.Fatalf("manvi counts = (N=%d, NUsable=%d, NStarved=%d), want (10, 4, 6)",
			manviStats.N, manviStats.NUsable, manviStats.NStarved)
	}
	if manviStats.Passed != 4 || manviStats.PassRate != 100.0 {
		t.Fatalf("manvi Passed=%d PassRate=%.1f, want 4 and 100.0", manviStats.Passed, manviStats.PassRate)
	}
	if manviStats.PassRateCI == nil || manviStats.PassRateCI.Mean == nil || *manviStats.PassRateCI.Mean != 1.0 {
		t.Fatalf("manvi PassRateCI = %+v, want mean 1.0", manviStats.PassRateCI)
	}

	md := RenderHeadToHeadMarkdown(HeadToHeadReport{
		Tag:             "test-starved",
		ScheduleMode:    "rotate",
		Repeat:          2,
		Tasks:           []string{"t0", "t1", "t2", "t3", "t4"},
		ActiveHarnesses: []string{"manvi", "aider"},
		Harnesses:       []HarnessSummaryStats{manviStats, aiderStats},
	})
	if !strings.Contains(md, "| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI |") {
		t.Fatalf("markdown missing Starved column header:\n%s", md)
	}
	if !strings.Contains(md, "| manvi | ok | 4/4 | 6 | 100.0% | 100.0% [100.0, 100.0] * |") {
		t.Fatalf("markdown missing aligned manvi row with n_starved:\n%s", md)
	}
	if !strings.Contains(md, "| aider | ok | 4/10 | 0 | 40.0% | 40.0% [40.0, 40.0] * |") {
		t.Fatalf("markdown missing aligned aider row with n_starved:\n%s", md)
	}
}
