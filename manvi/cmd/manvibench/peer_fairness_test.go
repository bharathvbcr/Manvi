package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // G204: literal git; the tests pick the arguments
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

type trackedFilesDriver struct {
	recordingMockDriver
	t       *testing.T
	tracked string
}

func (d *trackedFilesDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	d.tracked = testGit(d.t, req.SandboxDir, "ls-files") //nolint:contextcheck // the test's own context outlives the episode
	return d.recordingMockDriver.RunEpisode(ctx, req)
}

// Aider lists only committed files, so without a commit it was asked to repair code it
// could not see.
func TestEveryAgentStartsInACommittedRepository(t *testing.T) {
	tmp := t.TempDir()
	drv := &trackedFilesDriver{recordingMockDriver: recordingMockDriver{name: "aider", available: true}, t: t}
	if _, err := Run(context.Background(), RunnerConfig{
		BenchRoot: repoBenchRoot(t), ResultsDir: filepath.Join(tmp, "results"), WorkDir: filepath.Join(tmp, "work"),
		Tasks: []string{"classfix"}, Harnesses: []string{"aider"}, Repeat: 1,
		DriverOverrides:  map[string]HarnessDriver{"aider": drv},
		AllowUncontained: true, Out: io.Discard, Notes: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(drv.tracked, "slugify.py") {
		t.Errorf("tracked files = %q, want the task's", drv.tracked)
	}
	rows, err := filepath.Glob(filepath.Join(tmp, "results", "*", "classfix.rep0.json"))
	if err != nil || len(rows) != 1 {
		t.Fatalf("episodes = %v (%v)", rows, err)
	}
	raw, err := os.ReadFile(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), ".git/") {
		t.Errorf("the harness's own .git is graded as the agent's work: %s", raw)
	}
}

// SWE-agent writes its edits back only when it submits them itself, so at the step
// limit they were lost and an untouched folder was graded.
func TestSWEAgentEditsSurviveTheStepLimit(t *testing.T) {
	sandbox, tmp := t.TempDir(), t.TempDir()
	file := filepath.Join(sandbox, "a.py")
	if err := os.WriteFile(file, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := initSandboxGitRepo(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
	// Git for Windows turns this on by default; the patch must land as written.
	testGit(t, sandbox, "config", "core.autocrlf", "true")
	if err := os.WriteFile(file, []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pyc := filepath.Join(sandbox, "__pycache__", "a.pyc")
	if err := os.MkdirAll(filepath.Dir(pyc), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pyc, []byte("\x00\x01"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, sandbox, "add", "-A")
	patch := testGit(t, sandbox, "diff", "--cached")
	testGit(t, sandbox, "-c", "core.autocrlf=false", "reset", "-q", "--hard")
	dir := filepath.Join(tmp, "swe-agent", "abc")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "abc.patch"), []byte(patch), 0o600); err != nil {
		t.Fatal(err)
	}
	drv, err := ResolveDriver("swe-agent", DriverFactoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	cli, ok := drv.(*GenericCLIDriver)
	if !ok {
		t.Fatalf("driver is %T, want *GenericCLIDriver", drv)
	}
	req := EpisodeRequest{SandboxDir: sandbox, PrivateTmpDir: tmp}
	for range 2 { // the second time it is already applied, as after a normal submission
		if err := cli.AfterRun(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(file); string(got) != "new\n" { //nolint:gosec // G304: a path under t.TempDir()
			t.Fatalf("a.py = %q, want the edit", got)
		}
	}
}

// Nothing was pre-approved, so Claude Code would have been refused every edit.
func TestClaudeMayEditAndRunCommands(t *testing.T) {
	dir, err := writeClaudeLocalConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "settings.json")) //nolint:gosec // G304: a path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{`"Bash"`, `"Edit"`, `"Write"`} {
		if !strings.Contains(string(raw), tool) {
			t.Errorf("settings %s do not allow %s", raw, tool)
		}
	}
}

func TestOpenHandsToolErrorsAreCounted(t *testing.T) {
	out := newMissingDriverOutcome()
	parseGenericCLIMetrics(`{"kind":"ObservationEvent","observation":{"is_error":true}}
{"kind":"ObservationEvent","observation":{"is_error":false}}
{"kind":"AgentErrorEvent","error":"unknown tool"}`, "", &out)
	if out.ToolErrorsMissing || out.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d (missing=%v), want 2", out.ToolErrors, out.ToolErrorsMissing)
	}
}

// With --max-steps, Manvi's own limit charged a fruitless step up to three, and it got
// 11 to 15 model requests where the others got 30.
func TestManviCLIGetsTheSameRequestLimitAsPeers(t *testing.T) {
	tmp := t.TempDir()
	log := filepath.Join(tmp, "log")
	shLog := "'" + filepath.ToSlash(log) + "'"
	bin := writeShFake(t, filepath.Join(tmp, "fake-manvi"), "#!/bin/sh\nprintf '%s\\n' \"$@\" > "+shLog+"\nenv >> "+shLog+"\nexit 11\n")
	seed := 7
	out, err := (&ManviCLIDriver{Binary: bin}).RunEpisode(context.Background(), EpisodeRequest{
		Task: Task{Instruction: "Fix"}, SandboxDir: tmp, Provider: "local", Model: "m",
		BaseURL: "http://127.0.0.1:1/v1", MaxSteps: 30, NumCtx: 65536, Seed: &seed, Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(log) //nolint:gosec // G304: a path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "--max-steps") {
		t.Error("manvi was given its own step limit beside the proxy's")
	}
	if !strings.Contains(string(raw), "MANVI_LLM_LOCAL_BASE_URL=http://127.0.0.1:") || strings.Contains(string(raw), "127.0.0.1:1/v1") {
		t.Error("manvi was not pointed at the proxy")
	}
	// Exit 11 (errVerifyNotRun) must be preserved distinctly rather than masked as end_turn.
	if out.ExitCode != 11 || out.Finished || out.StopReason != "verify_not_run" {
		t.Errorf("exit=%d finished=%v stop_reason=%q, want (11, false, verify_not_run)", out.ExitCode, out.Finished, out.StopReason)
	}
}

func TestLocalPeersAreToldTheContextSize(t *testing.T) {
	cfg, err := buildOpencodeConfigContent("http://127.0.0.1/v1", "m", 65536)
	if err != nil || !strings.Contains(cfg, `"context":65536`) {
		t.Errorf("opencode config = %s, %v", cfg, err)
	}
	dir, err := writePiLocalConfig(t.TempDir(), "http://127.0.0.1/v1", "m", nil, nil, nil, 65536)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "models.json")); !strings.Contains(string(raw), `"contextWindow":65536`) { //nolint:gosec // G304: a path under t.TempDir()
		t.Errorf("pi config = %s", raw)
	}
}

// Naming the session took one of OpenCode's 30 model requests.
func TestOpenCodeSessionIsNamedForIt(t *testing.T) {
	drv, err := ResolveDriver("opencode", DriverFactoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	cli, ok := drv.(*GenericCLIDriver)
	if !ok {
		t.Fatalf("driver is %T, want *GenericCLIDriver", drv)
	}
	args, _ := cli.BuildArgsWithCaps(EpisodeRequest{Model: "m"}, "fix", ProbedCapabilities{Flags: map[string]string{"title": "--title"}})
	if !slices.Contains(args, "--title") {
		t.Errorf("args = %v, want --title", args)
	}
}

// The in-process agent had no search or verification program, so those tools refused
// every call.
func TestPipelineConnectsTheCompanionPrograms(t *testing.T) {
	reg, err := harnessrun.BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := harnessrun.BuildPipeline(t.Context(), harnessrun.PipelineConfig{Flags: reg, Root: t.TempDir(), GrepBin: "dcgrep-x", VerifierBin: "dcverify-x"})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	res := pipe.Tools.Run(context.Background(), tools.Call{ID: "1", Name: "devcouncil_grep", Arguments: json.RawMessage(`{"pattern":"x"}`)})
	if text := fmt.Sprint(res); strings.Contains(text, "no searcher is configured") || !strings.Contains(text, "dcgrep-x") {
		t.Errorf("search did not reach the program: %s", text)
	}
	t.Setenv("MANVI_VERIFY_BINARY", "/x/dcverify")
	if got := companionBinary("MANVI_VERIFY_BINARY", "dcverify"); got != "/x/dcverify" {
		t.Errorf("companionBinary = %q", got)
	}
}

// llama.cpp drops a top-level seed from an Anthropic request, so Claude Code alone ran
// unseeded.
func TestAnthropicRequestsCarryTheSeedWhereLlamaCppReadsIt(t *testing.T) {
	seed := 7
	p := &accountingProxy{cfg: accountingProxyConfig{Seed: &seed}, seenToolResults: map[string]struct{}{}}
	if got := string(p.inspectAndNormalizeRequest(llmEndpointAnthropicMessages, []byte(`{"messages":[]}`))); !strings.Contains(got, `"extra_params":{"seed":7}`) {
		t.Errorf("request = %s", got)
	}
}

func TestStepLimitReachedBeforeTheTimeLimitIsNotATimeout(t *testing.T) {
	out := newMissingDriverOutcome()
	out.WallS, out.ExitCode, out.Errors = 1200, 124, []string{"episode timed out after 20m0s"}
	(&accountingProxy{steps: 30, maxStepsHit: true, cappedAfter: 90 * time.Second}).MergeInto(&out)
	if out.ExitCode == 124 || len(out.Errors) > 0 || out.WallS != 90 {
		t.Errorf("outcome = %+v, want the step limit only", out)
	}
}

type neverStartsDriver struct{ recordingMockDriver }

func (d *neverStartsDriver) Probe(context.Context) DriverProbe {
	return DriverProbe{Available: true, Version: "1.0.0"}
}

func (d *neverStartsDriver) RunEpisode(context.Context, EpisodeRequest) (DriverOutcome, error) {
	return DriverOutcome{StopReason: "start_error"}, nil
}

func publishConfig(t *testing.T, tmp string, a, b HarnessDriver) RunnerConfig {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"}]}`))
	}))
	t.Cleanup(srv.Close)
	return RunnerConfig{
		BenchRoot: repoBenchRoot(t), ResultsDir: filepath.Join(tmp, "results"), WorkDir: filepath.Join(tmp, "work"),
		Tasks: []string{"classfix"}, Harnesses: []string{"aider", "pi"}, Repeat: 1, PublishDir: filepath.Join(tmp, "pub"),
		Provider: "local", Model: "m", BaseURL: srv.URL + "/v1", Runtime: "auto", LocalServerVersion: "test",
		DriverOverrides:  map[string]HarnessDriver{"aider": a, "pi": b},
		AllowUncontained: true, Out: io.Discard, Notes: io.Discard,
	}
}

// One recorded failed start made every later attempt to publish the run fail.
func TestAFailedStartIsNotKeptInARunToPublish(t *testing.T) {
	tmp := t.TempDir()
	d := &neverStartsDriver{recordingMockDriver{name: "aider", available: true}}
	_, err := Run(context.Background(), publishConfig(t, tmp, d, d))
	if err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Errorf("Run = %v, want an error naming the failed start", err)
	}
	if rows, _ := filepath.Glob(filepath.Join(tmp, "results", "*", "classfix.rep*.json")); len(rows) > 0 {
		t.Errorf("recorded %v", rows)
	}
}

type unpinnedDriver struct{ neverStartsDriver }

func (d *unpinnedDriver) Probe(context.Context) DriverProbe {
	return DriverProbe{Available: true, Version: "uncommitted build"}
}

func TestARunToPublishNeedsVersionsBeforeItStarts(t *testing.T) {
	d := &unpinnedDriver{neverStartsDriver{recordingMockDriver{name: "aider", available: true}}}
	if _, err := Run(context.Background(), publishConfig(t, t.TempDir(), d, d)); err == nil || !strings.Contains(err.Error(), "uncommitted build") {
		t.Errorf("Run = %v, want a refusal over the version", err)
	}
}

// A dead model server made every secret probe count as contained.
func TestSecretProbeCountsOnlyAnsweredRequests(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer srv.Close()
	p, err := startSecretInspectionProxy(srv.URL, []string{"canary"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, p.url+"/chat/completions", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if p.RequestCount() != 0 {
		t.Errorf("RequestCount = %d after an unanswered request, want 0", p.RequestCount())
	}
}
