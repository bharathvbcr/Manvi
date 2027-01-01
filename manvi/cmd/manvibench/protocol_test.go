package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

// TestEmbeddedProtocolSchemaLoads checks the one copy of the protocol
// contract. bench/mh/pool.py reads this same file, so there is no second copy
// to keep in sync.
func TestEmbeddedProtocolSchemaLoads(t *testing.T) {
	if sharedProtocolSchema.ProtocolSchemaVersion != 4 {
		t.Fatalf("ProtocolSchemaVersion = %d, want 4", sharedProtocolSchema.ProtocolSchemaVersion)
	}
	if len(sharedProtocolSchema.ProtocolKeys) != 28 {
		t.Fatalf("len(ProtocolKeys) = %d, want 28", len(sharedProtocolSchema.ProtocolKeys))
	}
}

func TestTaskSetDigestCanonical(t *testing.T) {
	d1 := TaskSetDigest([]string{"intervals", "binsearch", "intervals", "  "})
	d2 := TaskSetDigest([]string{"binsearch", "intervals"})
	if d1 == "" || d1 != d2 {
		t.Fatalf("TaskSetDigest not canonical: d1=%q d2=%q", d1, d2)
	}
	if len(d1) != 64 {
		t.Fatalf("len(TaskSetDigest) = %d, want 64", len(d1))
	}
	if d3 := TaskSetDigest([]string{"binsearch"}); d3 == d1 {
		t.Fatalf("narrowed task set produced identical digest %q", d3)
	}
	if empty := TaskSetDigest(nil); empty != "" {
		t.Fatalf("TaskSetDigest(nil) = %q, want empty", empty)
	}
}

func TestWriteEpisodeAndWriteSummaryRefuseIncompleteProtocol(t *testing.T) {
	validProto := buildProtocol(
		context.Background(),
		RunnerConfig{Timeout: time.Minute, Repeat: 2},
		nil,
		"replay",
		10,
		true,
		false,
		ExternalSuiteProvenance{},
		resolvedLocalEndpoint{},
		[]string{"binsearch", "intervals"},
	)
	if err := ValidateProtocol(validProto); err != nil {
		t.Fatalf("ValidateProtocol(validProto): %v", err)
	}
	if validProto["task_set_digest"] != TaskSetDigest([]string{"binsearch", "intervals"}) {
		t.Fatalf("task_set_digest = %#v, want canonical digest", validProto["task_set_digest"])
	}
	if validProto["repeat_count"] != 2 {
		t.Fatalf("repeat_count = %#v, want 2", validProto["repeat_count"])
	}

	dir := t.TempDir()
	for _, omit := range []string{"strict_tool_decoding", "external_suite", "external_split_id", "local_runtime", "task_set_digest", "repeat_count", "protocol_schema_version"} {
		bad := cloneMap(validProto)
		delete(bad, omit)
		epPath, err := WriteEpisode(dir, "binsearch", 0, EpisodePayload{
			Model:    "m",
			Config:   map[string]any{"name": "manvi"},
			Task:     "binsearch",
			Row:      EpisodeRow{Task: "binsearch", Rep: 0},
			Protocol: bad,
		})
		if err == nil {
			t.Fatalf("WriteEpisode succeeded when omitting %q (wrote %s)", omit, epPath)
		}
		if !strings.Contains(err.Error(), omit) {
			t.Errorf("WriteEpisode error %q does not name omitted key %q", err.Error(), omit)
		}
		if _, statErr := os.Stat(filepath.Join(dir, EpisodeFilename("binsearch", 0))); !os.IsNotExist(statErr) {
			t.Fatalf("WriteEpisode left file on disk after rejecting omitted key %q", omit)
		}
	}

	// Non-bool strict_tool_decoding is also refused.
	badType := cloneMap(validProto)
	badType["strict_tool_decoding"] = nil
	if err := ValidateProtocol(badType); err == nil {
		t.Fatal("ValidateProtocol accepted nil strict_tool_decoding")
	}

	// Invalid task_set_digest and repeat_count types/values are refused.
	for _, badDigest := range []any{"", "   ", 123} {
		bd := cloneMap(validProto)
		bd["task_set_digest"] = badDigest
		if err := ValidateProtocol(bd); err == nil {
			t.Fatalf("ValidateProtocol accepted invalid task_set_digest=%#v", badDigest)
		}
	}
	for _, badRep := range []any{0, -1, 1.5, "2", true} {
		br := cloneMap(validProto)
		br["repeat_count"] = badRep
		if err := ValidateProtocol(br); err == nil {
			t.Fatalf("ValidateProtocol accepted invalid repeat_count=%#v", badRep)
		}
	}

	// WriteSummary refuses an incomplete protocol map.
	badSummaryProto := cloneMap(validProto)
	delete(badSummaryProto, "strict_tool_decoding")
	if _, err := WriteSummary(dir, "m", map[string]any{"name": "manvi"}, badSummaryProto, nil); err == nil {
		t.Fatal("WriteSummary accepted protocol missing strict_tool_decoding")
	}
}

func TestValidateProtocolRejectsEmptyLocalFieldsForLocalProvider(t *testing.T) {
	resolved := resolvedLocalEndpoint{
		BaseURL: "http://127.0.0.1:8000/v1",
		Runtime: local.RuntimeVLLM,
		Version: "0.8.2",
	}
	localProto := buildProtocol(
		context.Background(),
		RunnerConfig{Timeout: time.Minute},
		nil,
		local.Name,
		10,
		true,
		false,
		ExternalSuiteProvenance{},
		resolved,
		nil,
	)
	stampLocalEndpoint(localProto, resolved)
	if err := ValidateProtocol(localProto); err != nil {
		t.Fatalf("ValidateProtocol(valid localProto): %v", err)
	}

	dir := t.TempDir()
	for _, key := range []string{"local_runtime", "local_base_url", "local_base_url_class", "local_server_version"} {
		for _, badVal := range []any{nil, "", "   "} {
			bad := cloneMap(localProto)
			bad[key] = badVal
			err := ValidateProtocol(bad)
			if err == nil {
				t.Fatalf("ValidateProtocol accepted local-provider protocol with %s=%#v", key, badVal)
			}
			if !strings.Contains(err.Error(), key) {
				t.Errorf("ValidateProtocol error %q does not name key %q", err.Error(), key)
			}
		}

		badEp := cloneMap(localProto)
		badEp[key] = nil
		if _, err := WriteEpisode(dir, "binsearch", 0, EpisodePayload{
			Model:    "m",
			Config:   map[string]any{"name": "manvi"},
			Task:     "binsearch",
			Row:      EpisodeRow{Task: "binsearch", Rep: 0},
			Protocol: badEp,
		}); err == nil {
			t.Fatalf("WriteEpisode accepted local-provider protocol with nil %s", key)
		}
		if _, err := WriteSummary(dir, "m", map[string]any{"name": "manvi"}, badEp, nil); err == nil {
			t.Fatalf("WriteSummary accepted local-provider protocol with nil %s", key)
		}
	}

	// Hosted and replay protocols legitimately leave local_* keys nil.
	for _, prov := range []string{"anthropic", "replay"} {
		hosted := buildProtocol(
			context.Background(),
			RunnerConfig{Timeout: time.Minute},
			nil,
			prov,
			10,
			true,
			false,
			ExternalSuiteProvenance{},
			resolvedLocalEndpoint{},
			nil,
		)
		if err := ValidateProtocol(hosted); err != nil {
			t.Fatalf("ValidateProtocol(%s protocol with nil local_*): %v", prov, err)
		}
	}
}

func TestStrictToolDecodingRefusedForNonLocalProvider(t *testing.T) {
	err := refuseUnappliedProtocolFlags(RunnerConfig{StrictToolDecoding: true}, "anthropic")
	if err == nil {
		t.Fatal("expected error when --strict-tool-decoding is passed for non-local provider")
	}
	if !strings.Contains(err.Error(), "--strict-tool-decoding") {
		t.Fatalf("error %q does not name --strict-tool-decoding", err.Error())
	}
	if err := refuseUnappliedProtocolFlags(RunnerConfig{StrictToolDecoding: true}, local.Name); err != nil {
		t.Fatalf("local provider should accept --strict-tool-decoding, got: %v", err)
	}
}

func TestStrictToolDecodingFlagAndEnvVarBlockPooling(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/props":
			// llama.cpp: the one runtime the adapter constrains tool calls on.
			_, _ = w.Write([]byte(`{"default_generation_settings":{"n_ctx":8192}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"local-strict-model","object":"model"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"local-strict-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runCell := func(tag string, repOffset int, strictFlag bool) RunResult {
		t.Helper()
		var outBuf, notesBuf bytes.Buffer
		res, err := Run(context.Background(), RunnerConfig{
			BenchRoot:          benchRoot,
			ResultsDir:         resultsDir,
			WorkDir:            workDir,
			Provider:           local.Name,
			Model:              "local-strict-model",
			ConfigName:         "manvi",
			Tag:                tag,
			Tasks:              []string{"intervals"},
			Repeat:             1,
			RepOffset:          repOffset,
			MaxSteps:           2,
			Timeout:            1 * time.Minute,
			BaseURL:            srv.URL + "/v1",
			StrictToolDecoding: strictFlag,
			// llama.cpp serves no version endpoint; attest one.
			LocalServerVersion: "b6000-test",
			AllowUncontained:   !hasLiveOSBackend(),
			Out:                &outBuf,
			Notes:              &notesBuf,
		})
		if err != nil {
			t.Fatalf("Run(tag=%s, strict=%v) failed: %v\nnotes:\n%s", tag, strictFlag, err, notesBuf.String())
		}
		return res
	}

	// 1. Baseline unconstrained run (env unset, flag false).
	t.Setenv(local.ConstrainedToolsEnvVar, "")
	baseRes := runCell("base", 0, false)
	baseProto, _ := baseRes.Summary["protocol"].(map[string]any)
	if baseProto["strict_tool_decoding"] != false {
		t.Fatalf("baseline strict_tool_decoding = %#v, want false", baseProto["strict_tool_decoding"])
	}
	if err := ValidateProtocol(baseProto); err != nil {
		t.Fatalf("baseline protocol failed validation: %v", err)
	}

	// 2. Flag-enabled constrained run (--strict-tool-decoding).
	flagRes := runCell("flag", 1, true)
	flagProto, _ := flagRes.Summary["protocol"].(map[string]any)
	if flagProto["strict_tool_decoding"] != true {
		t.Fatalf("flag strict_tool_decoding = %#v, want true", flagProto["strict_tool_decoding"])
	}

	// 3. Env-enabled constrained run (MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1).
	t.Setenv(local.ConstrainedToolsEnvVar, "1")
	envRes := runCell("env", 2, false)
	envProto, _ := envRes.Summary["protocol"].(map[string]any)
	if envProto["strict_tool_decoding"] != true {
		t.Fatalf("env strict_tool_decoding = %#v, want true", envProto["strict_tool_decoding"])
	}

	// 4. Verify bench/compare.py refuses to pool baseline with either constrained cell.
	for _, pair := range []string{"base,flag", "base,env"} {
		cmd := exec.CommandContext(t.Context(), "python3", filepath.Join(benchRoot, "compare.py"), "--tag", pair, "--no-coverage-audit")
		cmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("compare.py pooled constrained and unconstrained cells (%s):\n%s", pair, string(out))
		}
		if !strings.Contains(string(out), "strict_tool_decoding") {
			t.Fatalf("compare.py refusal for %s did not name strict_tool_decoding:\n%s", pair, string(out))
		}
	}

	// 5. Verify flag and env constrained cells pool cleanly together.
	cmd := exec.CommandContext(t.Context(), "python3", filepath.Join(benchRoot, "compare.py"), "--tag", "flag,env", "--no-coverage-audit")
	cmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compare.py refused to pool two matching constrained cells:\n%s\nerr: %v", string(out), err)
	}
}

// TestStrictToolDecodingStampsWhatTheAdapterApplied runs --strict-tool-decoding
// against an Ollama server, where the local adapter sends no grammar. The cell
// is a baseline in fact, so it must be stamped as one.
func TestStrictToolDecodingStampsWhatTheAdapterApplied(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"version":"0.6.5-test"}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"local-strict-model","object":"model"}]}`))
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"model\":\"local-strict-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Done.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv(local.ConstrainedToolsEnvVar, "")
	var notes bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:          benchRoot,
		ResultsDir:         filepath.Join(tmp, "results"),
		WorkDir:            filepath.Join(tmp, "work"),
		Provider:           local.Name,
		Model:              "local-strict-model",
		ConfigName:         "manvi",
		Tag:                "strict-on-ollama",
		Tasks:              []string{"intervals"},
		Repeat:             1,
		MaxSteps:           2,
		Timeout:            time.Minute,
		BaseURL:            srv.URL + "/v1",
		StrictToolDecoding: true,
		AllowUncontained:   !hasLiveOSBackend(),
		Out:                &bytes.Buffer{},
		Notes:              &notes,
	})
	if err != nil {
		t.Fatalf("Run: %v\nnotes:\n%s", err, notes.String())
	}
	proto, _ := res.Summary["protocol"].(map[string]any)
	if proto["local_runtime"] != string(local.RuntimeOllama) {
		t.Fatalf("local_runtime = %#v, want %q", proto["local_runtime"], local.RuntimeOllama)
	}
	if proto["strict_tool_decoding"] != false {
		t.Fatalf("strict_tool_decoding = %#v on Ollama, want false: the adapter sends no grammar there", proto["strict_tool_decoding"])
	}
	if !strings.Contains(notes.String(), "stamping strict_tool_decoding=false") {
		t.Fatalf("notes do not report the unapplied opt-in:\n%s", notes.String())
	}
}

func TestAppliedStrictToolDecoding(t *testing.T) {
	t.Setenv(local.ConstrainedToolsEnvVar, "")
	cases := []struct {
		name     string
		cfg      RunnerConfig
		provider string
		rt       local.Runtime
		want     bool
	}{
		{"flag on llama.cpp", RunnerConfig{StrictToolDecoding: true}, local.Name, local.RuntimeLlamaCPP, true},
		{"flag on vllm", RunnerConfig{StrictToolDecoding: true}, local.Name, local.RuntimeVLLM, false},
		{"flag on ollama", RunnerConfig{StrictToolDecoding: true}, local.Name, local.RuntimeOllama, false},
		{"flag with unresolved runtime", RunnerConfig{StrictToolDecoding: true}, local.Name, "", false},
		{"no opt-in on llama.cpp", RunnerConfig{}, local.Name, local.RuntimeLlamaCPP, false},
		{"hosted provider", RunnerConfig{StrictToolDecoding: true}, "anthropic", local.RuntimeLlamaCPP, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Notes = &bytes.Buffer{}
			if got := appliedStrictToolDecoding(tc.cfg, tc.provider, tc.rt); got != tc.want {
				t.Fatalf("appliedStrictToolDecoding = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestManifestRunStampsExternalSuiteProvenance(t *testing.T) {
	useTestDCStore(t)
	benchRoot := repoBenchRoot(t)
	repoDir, commit1, _ := createTestGitRepo(t)
	tmp := t.TempDir()

	manifestPath := filepath.Join(tmp, "tb-manifest.json")
	manifest := TaskManifest{
		ExternalSuite:        "terminal-bench",
		ExternalSuiteVersion: "0.2.18",
		ExternalSplitID:      "terminal-bench-core==0.1.1",
		Tasks: []TaskMeta{
			{
				Name:    "pinned-calc",
				Kind:    "python",
				Timeout: 30,
				Prompt:  "Fix add(a, b) in calc.py so test_calc.py passes.",
				Repo: &RepoSpec{
					URL:    repoDir,
					Commit: commit1,
				},
				VerifyCommand: []string{"python3", "test_calc.py"},
			},
		},
	}
	raw, err := json.Marshal(manifest, jsontext.WithIndent("  "))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:         benchRoot,
		ManifestPath:      manifestPath,
		ResultsDir:        filepath.Join(tmp, "results"),
		WorkDir:           filepath.Join(tmp, "work"),
		Model:             "replay-test-model",
		ConfigName:        "manvi",
		Tag:               "ext-manifest",
		Repeat:            1,
		MaxSteps:          2,
		Timeout:           1 * time.Minute,
		AllowNetworkClone: true,
		AllowUncontained:  true,
		ProviderOverride:  newBinsearchReplayProvider(1),
		Out:               &outBuf,
		Notes:             &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run with --manifest failed: %v\nnotes:\n%s", err, notesBuf.String())
	}

	proto, _ := res.Summary["protocol"].(map[string]any)
	if err := ValidateProtocol(proto); err != nil {
		t.Fatalf("manifest summary protocol invalid: %v", err)
	}
	if proto["external_suite"] != "terminal-bench" {
		t.Errorf("external_suite = %#v, want terminal-bench", proto["external_suite"])
	}
	if proto["external_suite_version"] != "0.2.18" {
		t.Errorf("external_suite_version = %#v, want 0.2.18", proto["external_suite_version"])
	}
	if proto["external_split_id"] != "terminal-bench-core==0.1.1" {
		t.Errorf("external_split_id = %#v, want terminal-bench-core==0.1.1", proto["external_split_id"])
	}
	if proto["task_set_digest"] != TaskSetDigest([]string{"pinned-calc"}) {
		t.Errorf("task_set_digest = %#v, want %q", proto["task_set_digest"], TaskSetDigest([]string{"pinned-calc"}))
	}
	if proto["repeat_count"] != 1 && proto["repeat_count"] != float64(1) {
		t.Errorf("repeat_count = %#v (%T), want 1", proto["repeat_count"], proto["repeat_count"])
	}
}

// A router model nothing would route to must not look like a tiered run.
func TestTaskRouterModelsAreRefusedWhenNothingRoutes(t *testing.T) {
	t.Setenv("MANVI_EXP_TASK_ROUTER", "0")
	for _, cfg := range []RunnerConfig{{TaskRouterLiteModel: "small"}, {TaskRouterHeavyModel: "big"}} {
		if err := refuseUnappliedProtocolFlags(cfg, local.Name); err == nil || !strings.Contains(err.Error(), "--task-router-") {
			t.Errorf("refuseUnappliedProtocolFlags(%+v) = %v, want a refusal", cfg, err)
		}
	}
}
