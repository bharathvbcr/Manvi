package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

func TestComputeWallSpread(t *testing.T) {
	empty := ComputeWallSpread(nil)
	if empty.Count != 0 || empty.Min != 0 || empty.IQR != 0 {
		t.Fatalf("unexpected empty spread: %+v", empty)
	}

	single := ComputeWallSpread([]float64{4.25})
	if single.Count != 1 || single.Min != 4.25 || single.Median != 4.25 || single.Max != 4.25 || single.IQR != 0 || single.MinOfN != 4.25 {
		t.Fatalf("unexpected single spread: %+v", single)
	}

	// Samples: [1, 2, 3, 4, 5] -> min=1, q1=2, median=3, q3=4, max=5, iqr=2
	s := ComputeWallSpread([]float64{5, 1, 4, 2, 3})
	if s.Min != 1 || s.Q1 != 2 || s.Median != 3 || s.Q3 != 4 || s.Max != 5 || s.IQR != 2 || s.MinOfN != 1 || s.Count != 5 {
		t.Fatalf("unexpected 5-sample spread: %+v", s)
	}

	// Even count: [10, 20, 30, 40] -> q1=17.5, median=25, q3=32.5, iqr=15
	even := ComputeWallSpread([]float64{40, 10, 30, 20})
	if even.Min != 10 || even.Q1 != 17.5 || even.Median != 25 || even.Q3 != 32.5 || even.Max != 40 || even.IQR != 15 || even.MinOfN != 10 {
		t.Fatalf("unexpected 4-sample spread: %+v", even)
	}
}

func TestBuildInterleavedScheduleRotateAndShuffle(t *testing.T) {
	active := []string{"manvi", "claude", "codex"}
	tasks := []Task{
		{Meta: TaskMeta{Name: "t1"}},
		{Meta: TaskMeta{Name: "t2"}},
	}

	rot, err := BuildInterleavedSchedule(active, tasks, 2, 0, "rotate", 0)
	if err != nil {
		t.Fatalf("BuildInterleavedSchedule rotate: %v", err)
	}
	if len(rot) != 4 {
		t.Fatalf("len(rot) = %d, want 4", len(rot))
	}
	wantOrders := [][]string{
		{"manvi", "claude", "codex"},
		{"claude", "codex", "manvi"},
		{"codex", "manvi", "claude"},
		{"manvi", "claude", "codex"},
	}
	for i, want := range wantOrders {
		if strings.Join(rot[i].Order, ",") != strings.Join(want, ",") {
			t.Errorf("round %d order = %v, want %v", i, rot[i].Order, want)
		}
	}

	shuf1, err := BuildInterleavedSchedule(active, tasks, 2, 0, "shuffle", 42)
	if err != nil {
		t.Fatalf("BuildInterleavedSchedule shuffle: %v", err)
	}
	shuf2, err := BuildInterleavedSchedule(active, tasks, 2, 0, "shuffle", 42)
	if err != nil {
		t.Fatalf("BuildInterleavedSchedule shuffle repeat: %v", err)
	}
	for i := range shuf1 {
		if strings.Join(shuf1[i].Order, ",") != strings.Join(shuf2[i].Order, ",") {
			t.Fatalf("seeded shuffle not deterministic at round %d: %v vs %v", i, shuf1[i].Order, shuf2[i].Order)
		}
	}

	if _, err := BuildInterleavedSchedule(active, tasks, 1, 0, "invalid", 0); err == nil {
		t.Fatal("expected error for invalid schedule mode")
	}
}

func TestResolveDriversAndSandboxOwnership(t *testing.T) {
	for _, name := range KnownHarnesses {
		drv, err := ResolveDriver(name, DriverFactoryConfig{})
		if err != nil {
			t.Fatalf("ResolveDriver(%q): %v", name, err)
		}
		if drv.Name() != name {
			t.Errorf("drv.Name() = %q, want %q", drv.Name(), name)
		}
		switch name {
		case "claude", "codex", "manvi-cli":
			if !drv.ManagesOwnSandbox() {
				t.Errorf("%s should report ManagesOwnSandbox() == true", name)
			}
		case "manvi":
			if drv.ManagesOwnSandbox() {
				t.Errorf("manvi in-process should report ManagesOwnSandbox() == false")
			}
		}
	}
	if _, err := ResolveDriver("nonexistent-harness", DriverFactoryConfig{}); err == nil {
		t.Fatal("expected error for unknown harness name")
	}
}

func createTestGitRepo(t *testing.T) (repoDir string, commit1 string, commit2 string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "upstream-repo")
	if err := os.MkdirAll(repoDir, 0o750); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Bench Test",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=Bench Test",
			"GIT_COMMITTER_EMAIL=bench@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	git("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "calc.py"), []byte("def add(a, b):\n    return a - b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "test_calc.py"), []byte("from calc import add\nassert add(2, 3) == 5, f'got {add(2, 3)}'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "commit 1: buggy add")
	commit1 = git("rev-parse", "HEAD")

	// Commit 2 fixes the bug; pinning commit1 must NOT see commit2.
	if err := os.WriteFile(filepath.Join(repoDir, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-m", "commit 2: fixed add")
	commit2 = git("rev-parse", "HEAD")
	return repoDir, commit1, commit2
}

func TestPinnedPublicRepoMaterialiseAndVerify(t *testing.T) {
	repoDir, commit1, _ := createTestGitRepo(t)

	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	manifest := TaskManifest{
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
	raw, _ := json.MarshalIndent(manifest, "", "  ")
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	tasks, err := LoadTasksFromManifest(manifestPath, nil)
	if err != nil {
		t.Fatalf("LoadTasksFromManifest: %v", err)
	}
	if len(tasks) != 1 || tasks[0].Meta.Name != "pinned-calc" || !tasks[0].IsRepoTask() {
		t.Fatalf("unexpected loaded tasks: %+v", tasks)
	}

	sandboxDir := filepath.Join(t.TempDir(), "sandbox")
	if err := tasks[0].MaterialiseContext(context.Background(), sandboxDir); err != nil {
		t.Fatalf("MaterialiseContext: %v", err)
	}

	// Verify pinned commit1 was checked out (buggy add -> verify fails).
	headOut, err := exec.CommandContext(t.Context(), "git", "-C", sandboxDir, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	if strings.TrimSpace(string(headOut)) != commit1 {
		t.Fatalf("sandbox HEAD = %q, want pinned commit %q", strings.TrimSpace(string(headOut)), commit1)
	}

	// Verify origin remote was stripped.
	remOut, _ := exec.CommandContext(t.Context(), "git", "-C", sandboxDir, "remote").CombinedOutput()
	if strings.TrimSpace(string(remOut)) != "" {
		t.Fatalf("expected origin remote to be stripped, got %q", strings.TrimSpace(string(remOut)))
	}

	resFail, err := VerifyTaskCommand(context.Background(), tasks[0], sandboxDir)
	if err != nil {
		t.Fatalf("VerifyTaskCommand before fix: %v", err)
	}
	if resFail.Passed {
		t.Fatalf("expected verify to fail on pinned buggy commit, output=%s", resFail.Output)
	}

	// Apply fix and re-verify.
	if err := os.WriteFile(filepath.Join(sandboxDir, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resPass, err := VerifyTaskCommand(context.Background(), tasks[0], sandboxDir)
	if err != nil {
		t.Fatalf("VerifyTaskCommand after fix: %v", err)
	}
	if !resPass.Passed {
		t.Fatalf("expected verify to pass after fix, output=%s", resPass.Output)
	}

	// Reject flag injection and escaping subdirs.
	if err := validateRepoSpec("bad1", &RepoSpec{URL: "-u=evil", Commit: commit1}); err == nil {
		t.Error("expected error for flag-like repo.url")
	}
	if err := validateRepoSpec("bad2", &RepoSpec{URL: repoDir, Commit: "--evil"}); err == nil {
		t.Error("expected error for non-hex repo.commit")
	}
	if err := validateRepoSpec("bad3", &RepoSpec{URL: repoDir, Commit: commit1, Subdir: "../escape"}); err == nil {
		t.Error("expected error for escaping repo.subdir")
	}
}

type recordingMockDriver struct {
	name      string
	available bool
	reason    string
	wallS     float64
	fixFile   bool
	toolErrs  int
	mu        *sync.Mutex
	log       *[]string
}

func (m *recordingMockDriver) Name() string            { return m.name }
func (m *recordingMockDriver) ManagesOwnSandbox() bool { return true }
func (m *recordingMockDriver) Probe(_ context.Context) DriverProbe {
	return DriverProbe{Available: m.available, Binary: "/mock/" + m.name, Reason: m.reason}
}
func (m *recordingMockDriver) RunEpisode(_ context.Context, req EpisodeRequest) (DriverOutcome, error) {
	if m.mu != nil && m.log != nil {
		m.mu.Lock()
		*m.log = append(*m.log, m.name+":"+req.Task.Meta.Name)
		m.mu.Unlock()
	}
	if m.fixFile {
		if err := os.WriteFile(filepath.Join(req.SandboxDir, "calc.py"), []byte("def add(a, b):\n    return a + b\n"), 0o600); err != nil {
			return DriverOutcome{}, err
		}
	}
	return DriverOutcome{
		WallS:        m.wallS,
		ExitCode:     0,
		Finished:     true,
		StopReason:   "end_turn",
		Steps:        2,
		ToolCalls:    1,
		OutputTokens: 50,
		ToolErrors:   m.toolErrs,
		Model:        "mock-model",
	}, nil
}

func TestUnavailableHarnessesSkippedAndRecorded(t *testing.T) {
	repoDir, commit1, _ := createTestGitRepo(t)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	raw, _ := json.Marshal(TaskManifest{
		Tasks: []TaskMeta{{
			Name:          "pinned-calc",
			Timeout:       30,
			Prompt:        "Fix calc.py",
			Repo:          &RepoSpec{URL: repoDir, Commit: commit1},
			VerifyCommand: []string{"python3", "test_calc.py"},
		}},
	})
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	tmp := t.TempDir()
	var outBuf, notesBuf bytes.Buffer
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:         repoBenchRoot(t),
		ManifestPath:      manifestPath,
		AllowNetworkClone: true,
		ResultsDir:        filepath.Join(tmp, "results"),
		WorkDir:           filepath.Join(tmp, "work"),
		Provider:          "anthropic",
		Model:             "test-model",
		ConfigName:        "h2h",
		Tag:               "skip-unavail",
		Harnesses:         []string{"opencode", "claude", "aider"},
		HarnessBinaries:   map[string]string{"claude": "/definitely/missing/claude-bin", "aider": "/definitely/missing/aider-bin"},
		DriverOverrides:   map[string]HarnessDriver{"opencode": &recordingMockDriver{name: "opencode", available: true, wallS: 1.5, fixFile: true}},
		Repeat:            2,
		AllowUncontained:  true,
		Out:               &outBuf,
		Notes:             &notesBuf,
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}
	if res.HeadToHead == nil {
		t.Fatal("expected HeadToHead report to be populated")
	}
	if len(res.HeadToHead.ActiveHarnesses) != 1 || res.HeadToHead.ActiveHarnesses[0] != "opencode" {
		t.Fatalf("ActiveHarnesses = %v, want [opencode]", res.HeadToHead.ActiveHarnesses)
	}
	if len(res.HeadToHead.Unavailable) != 2 {
		t.Fatalf("Unavailable count = %d, want 2 (%+v)", len(res.HeadToHead.Unavailable), res.HeadToHead.Unavailable)
	}
	if !strings.Contains(notesBuf.String(), "unavailable") {
		t.Errorf("expected notes to log unavailable harnesses, got:\n%s", notesBuf.String())
	}
	// An unavailable harness ran nothing, so it must never be a compared arm.
	for _, h := range res.HeadToHead.Harnesses {
		if h.Harness != "opencode" {
			t.Errorf("report.Harnesses lists %q as a compared arm; only opencode ran", h.Harness)
		}
	}
	sumRaw, err := os.ReadFile(filepath.Join(res.OutDir, "head_to_head.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(res.OutDir, "summary.json")); !os.IsNotExist(err) {
		t.Fatalf("multi-harness outdir should not emit empty summary.json (err=%v)", err)
	}
	var sum struct {
		Harnesses   []HarnessSummaryStats `json:"harnesses"`
		Unavailable []HarnessSummaryStats `json:"unavailable_harnesses"`
	}
	if err := json.Unmarshal(sumRaw, &sum); err != nil {
		t.Fatal(err)
	}
	if len(sum.Harnesses) != 1 || sum.Harnesses[0].Harness != "opencode" {
		t.Errorf("head_to_head.json harnesses = %+v, want only opencode", sum.Harnesses)
	}
	if len(sum.Unavailable) != 2 {
		t.Errorf("head_to_head.json unavailable_harnesses = %+v, want claude and aider", sum.Unavailable)
	}
	reportRaw, err := os.ReadFile(res.ReportPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{"| claude |", "| aider |"} {
		if strings.Contains(string(reportRaw), row) {
			t.Errorf("report.md has a %q table row for a harness that never ran:\n%s", row, reportRaw)
		}
	}

	// If ALL requested harnesses are unavailable, Run must return an error.
	_, err = Run(context.Background(), RunnerConfig{
		BenchRoot:         repoBenchRoot(t),
		ManifestPath:      manifestPath,
		AllowNetworkClone: true,
		ResultsDir:        filepath.Join(tmp, "results2"),
		WorkDir:           filepath.Join(tmp, "work2"),
		Harnesses:         []string{"claude", "aider"},
		HarnessBinaries:   map[string]string{"claude": "/no/such/claude", "aider": "/no/such/aider"},
		Repeat:            1,
		AllowUncontained:  true,
		Out:               &bytes.Buffer{},
		Notes:             &bytes.Buffer{},
	})
	if err == nil {
		t.Fatal("expected error when zero requested harnesses are available")
	}
}

func TestInterleavedHeadToHeadEndToEndWithManviAndCLI(t *testing.T) {
	useTestDCStore(t)
	if runtime.GOOS == "windows" {
		t.Skip("shell script mock CLI test requires POSIX /bin/sh")
	}
	repoDir, commit1, _ := createTestGitRepo(t)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	raw, _ := json.Marshal(TaskManifest{
		Tasks: []TaskMeta{{
			Name:          "pinned-calc",
			Timeout:       30,
			Prompt:        "Fix add(a, b) in calc.py so test_calc.py passes.",
			Repo:          &RepoSpec{URL: repoDir, Commit: commit1},
			VerifyCommand: []string{"python3", "test_calc.py"},
		}},
	})
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a real executable mock competitor CLI for "pi" that answers the
	// version probe, fixes calc.py, and verifies ANTHROPIC_API_KEY is withheld
	// by childenv.Inherit().
	mockBin := filepath.Join(t.TempDir(), "mock-pi")
	mockScript := `#!/bin/sh
set -eu
if [ "${1:-}" = "--version" ]; then
  echo "pi 0.0.0-mock"
  exit 0
fi
if [ "${1:-}" = "--help" ]; then
  echo "Usage: pi --print --provider <name> --model <id>"
  exit 0
fi
if [ -n "${ANTHROPIC_API_KEY:-}" ]; then
  echo "LEAKED_CREDENTIAL" >&2
  exit 99
fi
cat > calc.py <<'EOF'
def add(a, b):
    return a + b
EOF
echo "fixed calc.py"
`
	if err := execfiletest.WriteFile(mockBin, []byte(mockScript)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-should-be-withheld")

	// Deterministic replay provider for Manvi in-process across 3 repeats
	// (3 turns per repeat: read calc.py + write calc.py + end_turn).
	readArgs, _ := json.Marshal(map[string]any{"path": "calc.py"})
	writeArgs, _ := json.Marshal(map[string]any{
		"path":    "calc.py",
		"content": "def add(a, b):\n    return a + b\n",
	})
	var turns []replay.Turn
	for range 3 {
		turns = append(turns,
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-read", Name: "devcouncil_read_file", Arguments: readArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 80, OutputTokens: 15},
			},
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "call-write", Name: "devcouncil_write_file", Arguments: writeArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
			},
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.TextBlock{Text: "Fixed add(a, b) in calc.py."},
					},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 120, OutputTokens: 10},
			},
		)
	}
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "replay-h2h-model",
			ContextWindow:   65536,
			MaxOutputTokens: 8192,
			SupportsTools:   true,
		}},
		Turns: turns,
	})

	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")
	var outBuf, notesBuf bytes.Buffer

	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:         repoBenchRoot(t),
		ManifestPath:      manifestPath,
		AllowNetworkClone: true,
		ResultsDir:        resultsDir,
		WorkDir:           workDir,
		Model:             "replay-h2h-model",
		ConfigName:        "h2h",
		Tag:               "e2e-interleaved",
		Harnesses:         []string{"manvi", "pi", "opencode"},
		// opencode is the unavailable arm, so its binary is pinned to a path
		// that does not exist. Left to PATH it resolves to any opencode the
		// host has installed: since #854 dropped the --base-url probe a real
		// opencode passes the capability check, runs three more episodes
		// against the host's own install, and the count below is 9.
		HarnessBinaries: map[string]string{
			"pi":       mockBin,
			"opencode": filepath.Join(t.TempDir(), "no-such-opencode"),
		},
		ScheduleMode: "rotate",
		Repeat:       3,
		MaxSteps:     10,
		Timeout:      time.Minute,
		// pi applies no OS containment and the manifest task grades with its
		// own verify_command, so the run must opt out explicitly.
		AllowUncontained: true,
		Out:              &outBuf,
		Notes:            &notesBuf,
		ProviderOverride: provider,
	})
	if err != nil {
		t.Fatalf("Run failed: %v\nnotes:\n%s", err, notesBuf.String())
	}

	// 2 active harnesses * 1 task * 3 repeats = 6 episodes.
	if res.EpisodesWritten != 6 {
		t.Fatalf("EpisodesWritten = %d, want 6", res.EpisodesWritten)
	}
	if res.HeadToHead == nil || len(res.HeadToHead.Unavailable) != 1 || res.HeadToHead.Unavailable[0].Harness != "opencode" {
		var unavailable []HarnessSummaryStats
		if res.HeadToHead != nil {
			unavailable = res.HeadToHead.Unavailable
		}
		t.Fatalf("Unavailable = %+v, want only opencode", unavailable)
	}
	if res.ReportPath == "" {
		t.Fatal("expected ReportPath to be set")
	}

	// Check interleaved rotation order recorded in HeadToHeadReport:
	// rep 0: [manvi, pi], rep 1: [pi, manvi], rep 2: [manvi, pi]
	if len(res.HeadToHead.ExecutionOrder) != 3 {
		t.Fatalf("ExecutionOrder len = %d, want 3", len(res.HeadToHead.ExecutionOrder))
	}
	if strings.Join(res.HeadToHead.ExecutionOrder[0].Order, ",") != "manvi,pi" ||
		strings.Join(res.HeadToHead.ExecutionOrder[1].Order, ",") != "pi,manvi" ||
		strings.Join(res.HeadToHead.ExecutionOrder[2].Order, ",") != "manvi,pi" {
		t.Fatalf("unexpected interleaved rotation order: %+v", res.HeadToHead.ExecutionOrder)
	}

	// Verify flat sibling directories (<outdir>__<harness>/summary.json),
	// episode JSONs, head_to_head.json, and report.md exist and are valid.
	if _, err := os.Stat(filepath.Join(res.OutDir, "summary.json")); !os.IsNotExist(err) {
		t.Fatalf("multi-harness outdir must not emit empty rows:[] summary.json (err=%v)", err)
	}
	for _, h := range []string{"manvi", "pi"} {
		hDir := strings.TrimSuffix(res.OutDir, "__e2e-interleaved") + "__" + h + "__e2e-interleaved"
		if res.HarnessDirs[h] != hDir {
			t.Errorf("HarnessDirs[%q] = %q, want %q", h, res.HarnessDirs[h], hDir)
		}
		if _, err := os.Stat(filepath.Join(hDir, "summary.json")); err != nil {
			t.Fatalf("missing flat sibling summary.json at %s: %v", hDir, err)
		}
		for rep := range 3 {
			epPath := filepath.Join(hDir, EpisodeFilename("pinned-calc", rep))
			rawEp, err := os.ReadFile(epPath)
			if err != nil {
				t.Fatalf("missing episode file %s: %v", epPath, err)
			}
			var ep EpisodePayload
			if err := json.Unmarshal(rawEp, &ep); err != nil {
				t.Fatalf("invalid episode JSON %s: %v", epPath, err)
			}
			if !ep.Row.Passed {
				t.Errorf("%s rep%d did not pass; verify_output=%s errors=%v", h, rep, ep.VerifyOutput, ep.Row.Errors)
			}
			if ep.Row.Harness != h {
				t.Errorf("%s rep%d row.harness = %q, want %q", h, rep, ep.Row.Harness, h)
			}
			wantVersion := map[string]any{"manvi": nil, "pi": "pi 0.0.0-mock"}[h]
			if got := ep.Protocol["harness_version"]; got != wantVersion {
				t.Errorf("%s rep%d protocol.harness_version = %v, want %v", h, rep, got, wantVersion)
			}
		}
	}

	summaryBytes, err := os.ReadFile(filepath.Join(res.OutDir, "head_to_head.json"))
	if err != nil {
		t.Fatalf("read head_to_head.json: %v", err)
	}
	var summaryObj map[string]any
	if err := json.Unmarshal(summaryBytes, &summaryObj); err != nil {
		t.Fatalf("parse head_to_head.json: %v", err)
	}
	for _, field := range []string{"harnesses", "harness_dirs", "paired_deltas", "noise_floor", "execution_order", "wall_spread"} {
		if _, ok := summaryObj[field]; !ok {
			t.Errorf("head_to_head.json missing %s field", field)
		}
	}

	reportBytes, err := os.ReadFile(res.ReportPath)
	if err != nil {
		t.Fatalf("read report.md: %v", err)
	}
	reportText := string(reportBytes)
	for _, want := range []string{
		"| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Mean of Best per Task (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |",
		"| manvi | ok | 3/3 | 0 | 100.0% |",
		"| pi | ok | 3/3 | n/a | 100.0% |",
		"## Paired Deltas vs manvi",
		"## Statistical Noise Floor",
		"## Unavailable Harnesses",
		"- `opencode`: ",
		"## Per-Task Breakdown",
		"## Interleaved Execution Order",
	} {
		if !strings.Contains(reportText, want) {
			t.Errorf("report.md missing expected substring %q:\n%s", want, reportText)
		}
	}

	// Verify bench/compare.py loads all flat sibling harness directories directly.
	cmpJSON := filepath.Join(tmp, "compare-out.json")
	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(repoBenchRoot(t), "compare.py"),
		"--tag", "e2e-interleaved", "--reference-config", "manvi", "--no-coverage-audit", "--json-out", cmpJSON)
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed on head-to-head resultsDir: %v\noutput:\n%s", err, string(cmpOut))
	}
	cmpRaw, err := os.ReadFile(cmpJSON)
	if err != nil {
		t.Fatalf("read compare.py json output: %v", err)
	}
	var cmpReport struct {
		Cells  map[string]any `json:"cells"`
		Deltas map[string]any `json:"deltas"`
	}
	if err := json.Unmarshal(cmpRaw, &cmpReport); err != nil {
		t.Fatalf("parse compare.py json output: %v", err)
	}
	if _, ok := cmpReport.Cells["replay-h2h-model|manvi"]; !ok {
		t.Errorf("compare.py did not load flat sibling manvi cell; cells=%v", cmpReport.Cells)
	}
	if _, ok := cmpReport.Cells["replay-h2h-model|pi"]; !ok {
		t.Errorf("compare.py did not load flat sibling pi cell; cells=%v", cmpReport.Cells)
	}
	if _, ok := cmpReport.Deltas["replay-h2h-model|pi"]; !ok {
		t.Errorf("compare.py did not compute paired delta for pi; deltas=%v", cmpReport.Deltas)
	}
}

func TestHeadToHeadManviCLIVsCodexReferenceArmAndPairedDeltas(t *testing.T) {
	repoDir, commit1, _ := createTestGitRepo(t)
	manifestPath := filepath.Join(t.TempDir(), "manifest.json")
	raw, _ := json.Marshal(TaskManifest{
		Tasks: []TaskMeta{{
			Name:          "pinned-calc",
			Timeout:       30,
			Prompt:        "Fix calc.py",
			Repo:          &RepoSpec{URL: repoDir, Commit: commit1},
			VerifyCommand: []string{"python3", "test_calc.py"},
		}},
	})
	if err := os.WriteFile(manifestPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Mock drivers: manvi-cli reports full telemetry including cost_usd;
	// codex reports tokens and tool_errors but leaves cost_usd unmeasured (null).
	manviCLIDrv := &recordingMockDriver{
		name:      "manvi-cli",
		available: true,
		wallS:     2.5,
		fixFile:   true,
		toolErrs:  0,
	}
	codexDrv := &costMissingMockDriver{
		recordingMockDriver: recordingMockDriver{
			name:      "codex",
			available: true,
			wallS:     5.0,
			fixFile:   false,
			toolErrs:  2,
		},
	}

	tmp := t.TempDir()
	res, err := Run(context.Background(), RunnerConfig{
		BenchRoot:         repoBenchRoot(t),
		ManifestPath:      manifestPath,
		AllowNetworkClone: true,
		ResultsDir:        filepath.Join(tmp, "results"),
		WorkDir:           filepath.Join(tmp, "work"),
		Provider:          "openai",
		Model:             "gpt-5-codex",
		ConfigName:        "h2h",
		Tag:               "manvi-cli-vs-codex",
		Harnesses:         []string{"manvi-cli", "codex"},
		DriverOverrides: map[string]HarnessDriver{
			"manvi-cli": manviCLIDrv,
			"codex":     codexDrv,
		},
		Repeat:           2,
		AllowUncontained: true,
		Out:              &bytes.Buffer{},
		Notes:            &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.HeadToHead == nil {
		t.Fatal("expected HeadToHead report")
	}
	if res.HeadToHead.ReferenceHarness != "manvi-cli" {
		t.Fatalf("ReferenceHarness = %q, want manvi-cli", res.HeadToHead.ReferenceHarness)
	}
	if len(res.HeadToHead.PairedDeltas) != 1 {
		t.Fatalf("PairedDeltas len = %d, want 1", len(res.HeadToHead.PairedDeltas))
	}
	delta := res.HeadToHead.PairedDeltas[0]
	if delta.Reference != "manvi-cli" || delta.Harness != "codex" {
		t.Fatalf("unexpected delta: %+v", delta)
	}
	if delta.WallSDelta == nil || delta.WallSDelta.Mean == nil || *delta.WallSDelta.Mean != -2.5 {
		t.Fatalf("WallSDelta = %+v, want mean -2.5", delta.WallSDelta)
	}
	if delta.ToolErrorsDelta == nil || delta.ToolErrorsDelta.Mean == nil || *delta.ToolErrorsDelta.Mean != -2.0 {
		t.Fatalf("ToolErrorsDelta = %+v, want mean -2.0", delta.ToolErrorsDelta)
	}

	// Verify head_to_head.json encodes codex cost_usd as JSON null.
	h2hRaw, err := os.ReadFile(filepath.Join(res.OutDir, "head_to_head.json"))
	if err != nil {
		t.Fatalf("read head_to_head.json: %v", err)
	}
	var h2hObj map[string]any
	if err := json.Unmarshal(h2hRaw, &h2hObj); err != nil {
		t.Fatalf("unmarshal head_to_head.json: %v", err)
	}
	if got := h2hObj["reference_harness"]; got != "manvi-cli" {
		t.Fatalf("head_to_head.json reference_harness = %v, want manvi-cli", got)
	}
	harnessesRaw, _ := h2hObj["harnesses"].([]any)
	foundCodexNullCost := false
	for _, item := range harnessesRaw {
		hm, _ := item.(map[string]any)
		if hm["harness"] == "codex" {
			v, exists := hm["cost_usd"]
			if !exists || v != nil {
				t.Fatalf("codex cost_usd = %#v (exists=%v), want JSON null", v, exists)
			}
			foundCodexNullCost = true
		}
	}
	if !foundCodexNullCost {
		t.Fatalf("codex entry not found in head_to_head.json harnesses: %s", string(h2hRaw))
	}

	reportBytes, err := os.ReadFile(res.ReportPath)
	if err != nil {
		t.Fatalf("read report.md: %v", err)
	}
	reportText := string(reportBytes)
	for _, want := range []string{
		"## Paired Deltas vs manvi-cli",
		"Wall Time Delta (s, 95% CI)",
		"Tool Errors Delta (95% CI)",
		"| codex | 2 |",
	} {
		if !strings.Contains(reportText, want) {
			t.Errorf("report.md missing %q:\n%s", want, reportText)
		}
	}
}

type costMissingMockDriver struct {
	recordingMockDriver
}

func (m *costMissingMockDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	out, err := m.recordingMockDriver.RunEpisode(ctx, req)
	if err != nil {
		return out, err
	}
	out.CostUSDMissing = true
	return out, nil
}

func TestResolveReferenceHarness(t *testing.T) {
	cases := []struct {
		name      string
		requested string
		active    []string
		want      string
	}{
		{name: "explicit active wins over manvi", requested: "codex", active: []string{"manvi", "codex"}, want: "codex"},
		{name: "explicit inactive falls back to manvi", requested: "aider", active: []string{"manvi", "codex"}, want: "manvi"},
		{name: "default prefers manvi", requested: "", active: []string{"codex", "manvi-cli", "manvi"}, want: "manvi"},
		{name: "falls back to manvi-cli when manvi absent", requested: "", active: []string{"codex", "manvi-cli"}, want: "manvi-cli"},
		{name: "falls back to first active when both absent", requested: "", active: []string{"claude", "codex"}, want: "claude"},
		{name: "empty active returns empty", requested: "", active: nil, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveReferenceHarness(tc.requested, tc.active); got != tc.want {
				t.Fatalf("resolveReferenceHarness(%q, %v) = %q, want %q", tc.requested, tc.active, got, tc.want)
			}
		})
	}
}

type interruptedDriver struct {
	recordingMockDriver
	stop context.CancelFunc
}

func (d *interruptedDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	d.stop()
	return d.recordingMockDriver.RunEpisode(ctx, req)
}

// An interrupted run recorded the episodes it cut off as failures, and the next run
// kept them.
func TestInterruptedRunRecordsNoEpisode(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tmp := t.TempDir()
	results := filepath.Join(tmp, "results")
	drv := &interruptedDriver{recordingMockDriver{name: "aider", available: true}, cancel}
	_, err := Run(ctx, RunnerConfig{
		BenchRoot: repoBenchRoot(t), ResultsDir: results, WorkDir: filepath.Join(tmp, "work"),
		Tasks: []string{"classfix"}, Harnesses: []string{"aider"}, Repeat: 1,
		DriverOverrides:  map[string]HarnessDriver{"aider": drv},
		AllowUncontained: true, Out: io.Discard, Notes: io.Discard,
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want context.Canceled", err)
	}
	if rows, _ := filepath.Glob(filepath.Join(results, "*", "classfix.rep*.json")); len(rows) > 0 {
		t.Errorf("recorded %v", rows)
	}
}

type serverKillingDriver struct {
	recordingMockDriver
	srv *httptest.Server
}

func (d *serverKillingDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	d.srv.Close()
	return d.recordingMockDriver.RunEpisode(ctx, req)
}

// When the model server died, every episode after it was scored as a failure.
func TestNoEpisodeIsRecordedOnceTheModelServerIsGone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m"}]}`))
	}))
	defer srv.Close()
	tmp := t.TempDir()
	results := filepath.Join(tmp, "results")
	drv := &serverKillingDriver{recordingMockDriver{name: "aider", available: true}, srv}
	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot: repoBenchRoot(t), ResultsDir: results, WorkDir: filepath.Join(tmp, "work"),
		Tasks: []string{"classfix"}, Harnesses: []string{"aider"}, Repeat: 1,
		Provider: "local", Model: "m", BaseURL: srv.URL + "/v1", Runtime: "auto", LocalServerVersion: "test",
		DriverOverrides:  map[string]HarnessDriver{"aider": drv},
		AllowUncontained: true, Out: io.Discard, Notes: io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "model server is gone") {
		t.Errorf("Run = %v, want an error naming the lost model server", err)
	}
	if rows, _ := filepath.Glob(filepath.Join(results, "*", "classfix.rep*.json")); len(rows) > 0 {
		t.Errorf("recorded %v", rows)
	}
}
