package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

// TestAccountingProxyAdvancesSeedPerTurn verifies Requirement 1:
// the accounting proxy advances the injected seed by turn index rather than
// repeating one constant seed across every turn of an episode.
func TestAccountingProxyAdvancesSeedPerTurn(t *testing.T) {
	var (
		mu             sync.Mutex
		openAISeeds    []int
		anthropicSeeds []int
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		switch r.URL.Path {
		case "/v1/chat/completions":
			if s, ok := body["seed"].(float64); ok {
				openAISeeds = append(openAISeeds, int(s))
			}
		case "/v1/messages":
			if ep, ok := body["extra_params"].(map[string]any); ok {
				if s, ok := ep["seed"].(float64); ok {
					anthropicSeeds = append(anthropicSeeds, int(s))
				}
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"index":0,"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer upstream.Close()

	baseSeed := 7
	proxy, err := startAccountingProxy(context.Background(), accountingProxyConfig{
		UpstreamBaseURL: upstream.URL + "/v1",
		MaxSteps:        10,
		Seed:            &baseSeed,
	})
	if err != nil {
		t.Fatalf("startAccountingProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	for i := range 3 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, proxy.URL()+"/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"go"}]}`))
		if err != nil {
			t.Fatalf("openai req %d: %v", i, err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("openai turn %d: %v", i, err)
		}
		_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}
	for i := range 2 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, proxy.URL()+"/messages", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"go"}]}`))
		if err != nil {
			t.Fatalf("anthropic req %d: %v", i, err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("anthropic turn %d: %v", i, err)
		}
		_, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
	}

	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(openAISeeds, []int{7, 8, 9}) {
		t.Errorf("OpenAI per-turn seeds = %v, want [7 8 9]", openAISeeds)
	}
	if !slices.Equal(anthropicSeeds, []int{10, 11}) {
		t.Errorf("Anthropic per-turn seeds = %v, want [10 11]", anthropicSeeds)
	}
}

// TestDefaultBenchMaxStepsRaisedAbove30 verifies Requirement 1:
// default benchmark step budget is raised above the 30-request cap.
func TestDefaultBenchMaxStepsRaisedAbove30(t *testing.T) {
	if defaultBenchMaxSteps <= 30 {
		t.Fatalf("defaultBenchMaxSteps = %d, want > 30", defaultBenchMaxSteps)
	}
}

// TestLocalModelServerScriptConfiguresParallelSlots verifies Requirement 1:
// scripts/local-model-server.sh passes -np with a multi-slot default.
func TestLocalModelServerScriptConfiguresParallelSlots(t *testing.T) {
	scriptsDir := filepath.Join(repoBenchRoot(t), "..", "scripts")
	root, err := os.OpenRoot(scriptsDir)
	if err != nil {
		t.Fatalf("open %s: %v", scriptsDir, err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile("local-model-server.sh")
	if err != nil {
		t.Fatalf("read local-model-server.sh: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, "-np") {
		t.Fatalf("scripts/local-model-server.sh does not pass -np parallel slots to llama-server")
	}
	if !strings.Contains(content, "LOCAL_PROBE_SLOTS") {
		t.Fatalf("scripts/local-model-server.sh does not declare configurable LOCAL_PROBE_SLOTS")
	}
}

// TestNumCtxParityTrackedAcrossAllDrivers verifies Requirement 1:
// num_ctx is tracked in ParameterParity as forwarded for opencode/pi/manvi-cli
// and as unsupported for claude/codex/aider/openhands/swe-agent.
func TestNumCtxParityTrackedAcrossAllDrivers(t *testing.T) {
	req := EpisodeRequest{
		Model:         "m",
		BaseURL:       "http://127.0.0.1:8080/v1",
		PrivateTmpDir: t.TempDir(),
		NumCtx:        65536,
	}

	_, cParity := claudeDriverOptions("claude", t.TempDir(), req)
	if !slices.Contains(cParity.Unsupported, "num_ctx") {
		t.Errorf("claude parity.Unsupported = %v, want num_ctx", cParity.Unsupported)
	}

	_, xParity := codexDriverOptions("codex", t.TempDir(), req)
	if !slices.Contains(xParity.Unsupported, "num_ctx") {
		t.Errorf("codex parity.Unsupported = %v, want num_ctx", xParity.Unsupported)
	}

	for _, name := range []string{"opencode", "pi"} {
		drv, err := ResolveDriver(name, DriverFactoryConfig{})
		if err != nil {
			t.Fatalf("ResolveDriver(%s): %v", name, err)
		}
		cli, ok := drv.(*GenericCLIDriver)
		if !ok {
			t.Fatalf("ResolveDriver(%s) returned %T, want *GenericCLIDriver", name, drv)
		}
		_, parity := cli.BuildArgsWithCaps(req, "fix", ProbedCapabilities{})
		if !slices.Contains(parity.Forwarded, "num_ctx") {
			t.Errorf("%s parity.Forwarded = %v, want num_ctx", name, parity.Forwarded)
		}
	}

	for _, name := range []string{"aider", "openhands", "swe-agent"} {
		drv, err := ResolveDriver(name, DriverFactoryConfig{})
		if err != nil {
			t.Fatalf("ResolveDriver(%s): %v", name, err)
		}
		cli, ok := drv.(*GenericCLIDriver)
		if !ok {
			t.Fatalf("ResolveDriver(%s) returned %T, want *GenericCLIDriver", name, drv)
		}
		_, parity := cli.BuildArgsWithCaps(req, "fix", ProbedCapabilities{})
		if !slices.Contains(parity.Unsupported, "num_ctx") {
			t.Errorf("%s parity.Unsupported = %v, want num_ctx", name, parity.Unsupported)
		}
	}
}

// TestManviCLIExit11Preserved verifies Requirement 1:
// manvi-cli exit 11 (errVerifyNotRun) is preserved distinctly rather than
// normalized to Finished=true, StopReason=end_turn.
func TestManviCLIExit11Preserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake binary")
	}
	tmp := t.TempDir()
	longErr := "verify_not_run: " + strings.Repeat("x", 350)
	bin := writeShFake(t, filepath.Join(tmp, "fake-manvi-exit11"), "#!/bin/sh\nprintf '%s\\n' '"+longErr+"' >&2\nexit 11\n")
	out, err := (&ManviCLIDriver{Binary: bin}).RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Instruction: "Fix"},
		SandboxDir: tmp,
		Provider:   "local",
		Model:      "m",
		BaseURL:    "http://127.0.0.1:1/v1",
		NumCtx:     65536,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	if out.ExitCode != 11 {
		t.Errorf("ExitCode = %d, want 11", out.ExitCode)
	}
	if out.Finished {
		t.Errorf("Finished = true, want false for exit 11")
	}
	if out.StopReason != "verify_not_run" {
		t.Errorf("StopReason = %q, want verify_not_run", out.StopReason)
	}
	if len(out.Errors) == 0 || len(out.Errors[0]) <= 200 {
		t.Errorf("Errors = %v, want preserved error longer than 200 chars", out.Errors)
	}
	if out.ParameterParity == nil || !slices.Contains(out.ParameterParity.Forwarded, "num_ctx") {
		t.Errorf("manvi-cli ParameterParity = %+v, want num_ctx in Forwarded", out.ParameterParity)
	}
}

// TestUniformMarkCutOffInGenericCLIDriver verifies Requirement 1:
// proxy-backed non-Claude drivers mark an episode as cut_off_error when
// background proxy requests are still in flight at exit.
func TestUniformMarkCutOffInGenericCLIDriver(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake binary")
	}
	unblock := make(chan struct{})
	inFlight := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "chat/completions") {
			select {
			case inFlight <- struct{}{}:
			default:
			}
			<-unblock
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer func() {
		close(unblock)
		upstream.Close()
	}()

	tmp := t.TempDir()
	// Fake peer CLI that fires a background HTTP request to the proxy and exits 0 immediately.
	script := `#!/bin/sh
curl -s -X POST "$OPENAI_BASE_URL/chat/completions" -H "Content-Type: application/json" -d '{"model":"m","messages":[{"role":"user","content":"bg"}]}' >/dev/null 2>&1 &
sleep 0.2
exit 0
`
	bin := writeShFake(t, filepath.Join(tmp, "fake-peer"), script)
	drv := &GenericCLIDriver{
		DriverName: "fake-peer",
		Binary:     bin,
		BuildArgs:  func(_ EpisodeRequest, _ string) []string { return nil },
		BuildEnv: func(req EpisodeRequest) []string {
			return []string{"OPENAI_BASE_URL=" + effectiveLocalBaseURL(req)}
		},
	}

	out, err := drv.RunEpisode(context.Background(), EpisodeRequest{
		Task:       Task{Instruction: "Fix"},
		SandboxDir: tmp,
		Provider:   "local",
		Model:      "m",
		BaseURL:    upstream.URL + "/v1",
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunEpisode: %v", err)
	}
	if out.StopReason != stopCutOff || out.Finished {
		t.Errorf("outcome = (stop=%q, finished=%v), want (cut_off_error, false)", out.StopReason, out.Finished)
	}
}

// TestPreflightRejectsSingleSlotServerOnPublishRun verifies Requirement 2 & Acceptance Criterion 2:
// running manvibench with --publish-dir against a misconfigured single-slot
// local server fails during preflight with an actionable error instead of running episodes.
func TestPreflightRejectsSingleSlotServerOnPublishRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/slots":
			_, _ = w.Write([]byte(`[{"id":0,"n_ctx":4096,"is_processing":false}]`))
		case "/props":
			_, _ = w.Write([]byte(`{"total_slots":1,"default_generation_settings":{"n_ctx":4096}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"granite-h-tiny"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	var mu sync.Mutex
	var logA, logB []string
	a := &recordingMockDriver{name: "aider", available: true, mu: &mu, log: &logA}
	b := &recordingMockDriver{name: "pi", available: true, mu: &mu, log: &logB}
	// Wrap with pinned versions so publish version check passes and preflight is what rejects.
	va := &pinnedMockDriver{recordingMockDriver: a, version: "0.86.1"}
	vb := &pinnedMockDriver{recordingMockDriver: b, version: "0.73.1"}

	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:          repoBenchRoot(t),
		ResultsDir:         filepath.Join(tmp, "results"),
		WorkDir:            filepath.Join(tmp, "work"),
		Tasks:              []string{"classfix"},
		Harnesses:          []string{"aider", "pi"},
		Repeat:             1,
		PublishDir:         filepath.Join(tmp, "pub"),
		Provider:           "local",
		Model:              "granite-h-tiny",
		BaseURL:            srv.URL + "/v1",
		Runtime:            "auto",
		LocalServerVersion: "llama.cpp b13468",
		DriverOverrides:    map[string]HarnessDriver{"aider": va, "pi": vb},
		AllowUncontained:   true,
		Out:                io.Discard,
		Notes:              io.Discard,
	})
	if err == nil {
		t.Fatal("Run succeeded against single-slot server, want preflight error")
	}
	if !strings.Contains(err.Error(), "slot") || !strings.Contains(err.Error(), "-np") {
		t.Errorf("error = %q, want actionable single-slot message mentioning -np", err.Error())
	}
	if len(logA) != 0 || len(logB) != 0 {
		t.Errorf("episodes ran despite preflight failure: aider=%d pi=%d", len(logA), len(logB))
	}
}

type pinnedMockDriver struct {
	*recordingMockDriver
	version string
}

func (d *pinnedMockDriver) Probe(context.Context) DriverProbe {
	return DriverProbe{Available: true, Binary: "/usr/bin/" + d.name, Version: d.version}
}

// TestPreflightChecksNumCtxVersionAndTranscripts verifies Requirement 2:
// preflight rejects server n_ctx mismatch, disabled transcripts on publish runs,
// and missing server version attestation.
func TestPreflightChecksNumCtxVersionAndTranscripts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/slots":
			_, _ = w.Write([]byte(`[{"id":0},{"id":1},{"id":2},{"id":3}]`))
		case "/props":
			_, _ = w.Write([]byte(`{"total_slots":4,"default_generation_settings":{"n_ctx":8192}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Server n_ctx (8192) < requested NumCtx (65536) -> fail.
	_, err := RunPreflight(context.Background(), PreflightConfig{
		Provider:        local.Name,
		BaseURL:         srv.URL + "/v1",
		ServerVersion:   "b13468",
		RequestedNumCtx: 65536,
		ActiveHarnesses: []string{"manvi", "aider"},
		OutDir:          t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "n_ctx") {
		t.Errorf("n_ctx mismatch: err = %v, want n_ctx error", err)
	}

	// 2. PublishDir with DisableTranscripts -> fail.
	_, err = RunPreflight(context.Background(), PreflightConfig{
		Provider:           local.Name,
		BaseURL:            srv.URL + "/v1",
		ServerVersion:      "b13468",
		RequestedNumCtx:    8192,
		ActiveHarnesses:    []string{"manvi", "aider"},
		OutDir:             t.TempDir(),
		PublishDir:         t.TempDir(),
		DisableTranscripts: true,
	})
	if err == nil || !strings.Contains(err.Error(), "transcript") {
		t.Errorf("disabled transcripts on publish: err = %v, want transcript error", err)
	}

	// 3. PublishDir with unversioned server -> fail.
	_, err = RunPreflight(context.Background(), PreflightConfig{
		Provider:        local.Name,
		BaseURL:         srv.URL + "/v1",
		ServerVersion:   unversionedServerVersion,
		RequestedNumCtx: 8192,
		ActiveHarnesses: []string{"manvi", "aider"},
		OutDir:          t.TempDir(),
		PublishDir:      t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "version") {
		t.Errorf("unversioned server on publish: err = %v, want version error", err)
	}

	// 4. All healthy -> pass.
	rep, err := RunPreflight(context.Background(), PreflightConfig{
		Provider:        local.Name,
		BaseURL:         srv.URL + "/v1",
		ServerVersion:   "b13468",
		RequestedNumCtx: 8192,
		ActiveHarnesses: []string{"manvi", "aider"},
		OutDir:          t.TempDir(),
		PublishDir:      t.TempDir(),
	})
	if err != nil {
		t.Fatalf("healthy preflight failed: %v", err)
	}
	if rep.ServerSlots != 4 || rep.ServerNCtx != 8192 || !rep.TranscriptDirWritable {
		t.Errorf("unexpected healthy preflight report: %+v", rep)
	}
}

// TestPilotCalibrationAbortsOnFloorCollapseAndCapCeiling verifies Requirement 3.
func TestPilotCalibrationAbortsOnFloorCollapseAndCapCeiling(t *testing.T) {
	// Collapsed pass rate (0/4) and high max_steps cap share (2/4 = 50%).
	rows := []EpisodeRow{
		{Task: "t1", Passed: false, StopReason: "max_steps"},
		{Task: "t1", Passed: false, StopReason: "max_steps"},
		{Task: "t2", Passed: false, StopReason: "end_turn"},
		{Task: "t2", Passed: false, StopReason: "end_turn"},
	}
	res := EvaluatePilotCalibration(rows, PilotCalibrationConfig{
		MinPassRate: 0.15,
		MaxCapShare: 0.25,
	})
	if res.OK {
		t.Fatalf("EvaluatePilotCalibration returned OK=true on 0%% pass / 50%% cap share")
	}
	if len(res.Reasons) < 2 {
		t.Errorf("Reasons = %v, want both pass-rate floor and max_steps ceiling failures", res.Reasons)
	}

	// Healthy pilot (2/4 = 50% pass, 0/4 capped).
	healthy := []EpisodeRow{
		{Task: "t1", Passed: true, StopReason: "end_turn"},
		{Task: "t1", Passed: false, StopReason: "end_turn"},
		{Task: "t2", Passed: true, StopReason: "end_turn"},
		{Task: "t2", Passed: false, StopReason: "end_turn"},
	}
	hRes := EvaluatePilotCalibration(healthy, PilotCalibrationConfig{
		MinPassRate: 0.15,
		MaxCapShare: 0.25,
	})
	if !hRes.OK {
		t.Fatalf("healthy pilot failed: %+v", hRes)
	}
}

// TestPilotCalibrationInRunnerAbortsBeforeRemainingTasks verifies Requirement 3 end-to-end.
func TestPilotCalibrationInRunnerAbortsBeforeRemainingTasks(t *testing.T) {
	tmp := t.TempDir()
	var mu sync.Mutex
	var calls []string
	drv := &recordingMockDriver{name: "aider", available: true, mu: &mu, log: &calls}
	var notes bytes.Buffer
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        repoBenchRoot(t),
		ResultsDir:       filepath.Join(tmp, "results"),
		WorkDir:          filepath.Join(tmp, "work"),
		Tasks:            []string{"binsearch", "classfix", "cryptic"},
		Harnesses:        []string{"aider"},
		Repeat:           2,
		PilotTasks:       1,
		PilotMinPassRate: 0.50,
		PilotMaxCapShare: 0.25,
		PilotAbort:       true,
		DriverOverrides:  map[string]HarnessDriver{"aider": drv},
		AllowUncontained: true,
		Out:              io.Discard,
		Notes:            &notes,
	})
	if err == nil || !strings.Contains(err.Error(), "pilot calibration") {
		t.Fatalf("Run err = %v, want pilot calibration abort", err)
	}
	// Only the 1 pilot task on rep 0 should have run, NOT all 3 tasks x 2 repeats = 6.
	if len(calls) != 1 {
		t.Errorf("driver calls = %d, want 1 (pilot only)", len(calls))
	}
}

// TestLocalCalibrationManifestLoadsAndSeparatesTiers verifies Requirement 4 & Acceptance Criterion 4.
func TestLocalCalibrationManifestLoadsAndSeparatesTiers(t *testing.T) {
	manifestPath := filepath.Join(repoBenchRoot(t), "manifests", "local-calibration-v1.json")
	allTasks, prov, err := LoadManifest(manifestPath, nil)
	if err != nil {
		t.Fatalf("LoadManifest(%s): %v", manifestPath, err)
	}
	if prov.Suite != "manvi-local-tiered" || prov.SuiteVersion != "1.0.0" {
		t.Errorf("provenance = %+v, want suite=manvi-local-tiered version=1.0.0", prov)
	}
	if len(allTasks) < 9 {
		t.Fatalf("len(allTasks) = %d, want >= 9 (3 local-calibration + 6 public-fixed)", len(allTasks))
	}

	calTasks, _, err := LoadManifestTier(manifestPath, nil, "local-calibration")
	if err != nil {
		t.Fatalf("LoadManifestTier(local-calibration): %v", err)
	}
	if len(calTasks) < 3 {
		t.Fatalf("len(calTasks) = %d, want >= 3", len(calTasks))
	}
	for _, task := range calTasks {
		if task.Meta.Tier != "local-calibration" {
			t.Errorf("task %s tier = %q, want local-calibration", task.Meta.Name, task.Meta.Tier)
		}
		if task.SetupDir == "" {
			t.Errorf("task %s has empty SetupDir", task.Meta.Name)
		}
		if task.IsRepoTask() {
			t.Errorf("local-calibration task %s must not be a network repo task", task.Meta.Name)
		}
	}

	pubTasks, _, err := LoadManifestTier(manifestPath, nil, "public-fixed")
	if err != nil {
		t.Fatalf("LoadManifestTier(public-fixed): %v", err)
	}
	if len(pubTasks) < 6 {
		t.Fatalf("len(pubTasks) = %d, want >= 6", len(pubTasks))
	}
}

// TestPublishValidityStampsConfoundFlagsInSummaryAndReport verifies Requirement 5 & Acceptance Criterion 3.
func TestPublishValidityStampsConfoundFlagsInSummaryAndReport(t *testing.T) {
	report := HeadToHeadReport{
		Tag:             "confounded-local-run",
		ScheduleMode:    "rotate",
		Repeat:          3,
		Tasks:           []string{"classfix", "binsearch"},
		ActiveHarnesses: []string{"manvi", "claude"},
		Harnesses: []HarnessSummaryStats{
			{
				Harness:    "manvi",
				Available:  true,
				N:          6,
				NUsable:    6,
				NMaxSteps:  1,
				Passed:     1,
				PassRate:   16.7,
				WallSpread: WallSpread{Min: 10, Median: 20, Max: 30, Count: 6},
				PerTask: map[string]TaskHarnessStats{
					"classfix":  {Task: "classfix", N: 3, Passed: 1, PassRate: 33.3, WallSpread: WallSpread{Min: 10, Median: 15, Max: 20, Count: 3}},
					"binsearch": {Task: "binsearch", N: 3, Passed: 0, PassRate: 0.0, WallSpread: WallSpread{Min: 15, Median: 25, Max: 30, Count: 3}},
				},
			},
			{
				Harness:    "claude",
				Available:  true,
				N:          6,
				NUsable:    5,
				NCutOff:    1,
				NMaxSteps:  4,
				Passed:     0,
				PassRate:   0.0,
				WallSpread: WallSpread{Min: 30, Median: 60, Max: 90, Count: 6},
				PerTask: map[string]TaskHarnessStats{
					"classfix":  {Task: "classfix", N: 3, Passed: 0, PassRate: 0.0, WallSpread: WallSpread{Min: 30, Median: 50, Max: 70, Count: 3}},
					"binsearch": {Task: "binsearch", N: 3, Passed: 0, PassRate: 0.0, WallSpread: WallSpread{Min: 40, Median: 70, Max: 90, Count: 3}},
				},
			},
		},
		ExecutionOrder: []RoundOrder{
			{Task: "classfix", Rep: 0, Order: []string{"manvi", "claude"}},
		},
	}

	publishDir := t.TempDir()
	summaryPath, err := ExportPublishedRun(publishDir, report, map[string]any{"tag": "confounded-local-run"}, PublishOptions{
		RunID:    "20261230-confounded-test",
		RunDate:  "2026-12-30",
		Provider: "local",
		Model:    "granite-h-tiny",
		ToolVersions: map[string]string{
			"manvi":  "git-d995ce9371fa",
			"claude": "2.1.353",
		},
	})
	if err != nil {
		t.Fatalf("ExportPublishedRun: %v", err)
	}

	pubRoot, err := os.OpenRoot(filepath.Dir(summaryPath))
	if err != nil {
		t.Fatalf("open publish dir: %v", err)
	}
	defer func() { _ = pubRoot.Close() }()
	raw, err := pubRoot.ReadFile(filepath.Base(summaryPath))
	if err != nil {
		t.Fatalf("read summary.json: %v", err)
	}
	var got PublishedSummaryV1
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal summary.json: %v", err)
	}
	if got.Validity == nil {
		t.Fatal("summary.json missing validity object")
	}
	if got.Validity.Status != "invalid" {
		t.Errorf("validity.status = %q, want invalid", got.Validity.Status)
	}
	if got.Validity.CutOffCount != 1 {
		t.Errorf("validity.n_cut_off = %d, want 1", got.Validity.CutOffCount)
	}
	if got.Validity.MaxStepsCapCount != 5 {
		t.Errorf("validity.max_steps_cap_count = %d, want 5", got.Validity.MaxStepsCapCount)
	}
	flagCodes := map[string]bool{}
	for _, f := range got.Validity.Flags {
		flagCodes[f.Code] = true
	}
	for _, want := range []string{"high_max_steps_cap_share", "cut_off_episodes", "pass_rate_floor_collapse"} {
		if !flagCodes[want] {
			t.Errorf("validity.flags missing %q (got %+v)", want, got.Validity.Flags)
		}
	}

	reportMD, err := os.ReadFile(filepath.Join(filepath.Dir(summaryPath), "report.md"))
	if err != nil {
		t.Fatalf("read report.md: %v", err)
	}
	md := string(reportMD)
	for _, want := range []string{"## Validity Status", "invalid", "high_max_steps_cap_share", "cut_off_episodes", "pass_rate_floor_collapse"} {
		if !strings.Contains(md, want) {
			t.Errorf("report.md missing %q", want)
		}
	}
}
