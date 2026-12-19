package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

func writeFakeDevMapBin(t *testing.T, dir string) (string, string) {
	t.Helper()
	scriptPath := filepath.Join(dir, "devmap")
	script := `#!/bin/sh
set -eu
cmd="${1:-}"
case "$cmd" in
  build)
    mkdir -p .devmap
    printf '{"indexed":true}\n' > .devmap/index.json
    printf '# DevMap Guide\n' > AGENTS.md
    printf '{"ok":true,"command":"build"}\n'
    ;;
  status)
    printf '{"is_fresh":true,"query_ready":true,"pending_count":0}\n'
    ;;
  search)
    printf '{"items":[{"symbol_name":"Compare","file_path":"compare.go"}]}\n'
    ;;
  *)
    printf '{"ok":true,"command":"%s"}\n' "$cmd"
    ;;
esac
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake devmap binary: %v", err)
	}
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read fake devmap binary: %v", err)
	}
	sum := sha256.Sum256(raw)
	return scriptPath, hex.EncodeToString(sum[:])
}

func TestResolveDevMapConfig(t *testing.T) {
	tmp := t.TempDir()
	binPath, wantSHA := writeFakeDevMapBin(t, tmp)

	// Default / off mode succeeds with empty bin.
	cfgOff, err := ResolveDevMapConfig("", "", "")
	if err != nil || cfgOff.Mode != DevMapModeOff {
		t.Fatalf("ResolveDevMapConfig(off) = %+v, %v; want mode=off", cfgOff, err)
	}

	// On mode verifies binary and SHA-256.
	cfgOn, err := ResolveDevMapConfig("on", binPath, wantSHA)
	if err != nil {
		t.Fatalf("ResolveDevMapConfig(on) failed: %v", err)
	}
	if cfgOn.Mode != DevMapModeOn || cfgOn.SHA256 != wantSHA {
		t.Fatalf("unexpected cfgOn: %+v", cfgOn)
	}

	// Mismatched SHA-256 must fail closed.
	wrongSHA := strings.Repeat("0", 64)
	if _, err := ResolveDevMapConfig("on", binPath, wrongSHA); err == nil {
		t.Fatal("expected SHA-256 mismatch error, got nil")
	}

	// Invalid mode must fail closed.
	if _, err := ResolveDevMapConfig("maybe", binPath, wantSHA); err == nil {
		t.Fatal("expected invalid mode error, got nil")
	}
}

func TestControlArmIsolationStripsDevMapArtifacts(t *testing.T) {
	tmp := t.TempDir()
	for _, rel := range []string{".devmap/index.json", ".devcouncil/config.yaml", "AGENTS.md", "CLAUDE.md", ".mcp.json"} {
		p := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := EnsureControlArmIsolation(tmp); err != nil {
		t.Fatalf("EnsureControlArmIsolation: %v", err)
	}
	for _, rel := range controlArmArtifacts {
		if _, err := os.Lstat(filepath.Join(tmp, rel)); !os.IsNotExist(err) {
			t.Errorf("artifact %s was not stripped", rel)
		}
	}
}

func TestLoadExternalMultiLanguageFixturesAndRejectUnpinned(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks-devmap")
	tasks, err := LoadTasks(tasksDir, nil)
	if err != nil {
		t.Fatalf("LoadTasks(tasks-devmap): %v", err)
	}
	if len(tasks) < 2 {
		t.Fatalf("loaded %d external fixtures, want >= 2", len(tasks))
	}
	langs := map[string]bool{}
	for _, task := range tasks {
		// These fixtures are in-tree code written for the benchmark, not
		// copies of an upstream commit, so they must not claim a repo.
		if task.Meta.Repo != nil {
			t.Errorf("task %s claims an upstream repo %+v; tasks-devmap fixtures are in-tree", task.Meta.Name, task.Meta.Repo)
		}
		if len(task.Meta.RegressionCommands) == 0 {
			t.Errorf("task %s missing regression_commands", task.Meta.Name)
		}
		langs[task.Meta.Language] = true
	}
	if !langs["go"] || !langs["python"] {
		t.Errorf("expected both go and python fixtures, got languages=%v", langs)
	}

	// A tasks-directory task that declares a repo (pinned or not) is refused:
	// repository tasks load only from --manifest.
	badDir := t.TempDir()
	badTask := filepath.Join(badDir, "bad-unpinned")
	if err := os.MkdirAll(filepath.Join(badTask, "setup"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(badTask, "TASK.md"), []byte("task"), 0o644)
	_ = os.WriteFile(filepath.Join(badTask, "task.json"), []byte(`{"name":"bad-unpinned","kind":"python","hidden":"h.py","repo":{"url":"https://example.com/r","commit":"main"}}`), 0o644)
	if _, err := LoadTasks(badDir, nil); err == nil {
		t.Fatal("expected a tasks-directory task declaring repo.commit='main' to be rejected")
	}
}

func TestEndToEndPairedDevMapOnAndOffExternalFixtures(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks-devmap")
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeDevMap, fakeSHA := writeFakeDevMapBin(t, binDir)

	fixedCompareGo := `package semver

import (
	"strconv"
	"strings"
)

func Compare(a, b Version) int {
	if a.Major != b.Major {
		return cmpUint64(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpUint64(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpUint64(a.Patch, b.Patch)
	}
	if a.Prerelease == b.Prerelease {
		return 0
	}
	if a.Prerelease == "" {
		return 1
	}
	if b.Prerelease == "" {
		return -1
	}
	return comparePrerelease(a.Prerelease, b.Prerelease)
}

func comparePrerelease(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	limit := len(pa)
	if len(pb) < limit {
		limit = len(pb)
	}
	for i := 0; i < limit; i++ {
		if pa[i] == pb[i] {
			continue
		}
		na, errA := strconv.ParseUint(pa[i], 10, 64)
		nb, errB := strconv.ParseUint(pb[i], 10, 64)
		switch {
		case errA == nil && errB == nil:
			return cmpUint64(na, nb)
		case errA == nil && errB != nil:
			return -1
		case errA != nil && errB == nil:
			return 1
		default:
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	if len(pa) < len(pb) {
		return -1
	}
	if len(pa) > len(pb) {
		return 1
	}
	return 0
}

func cmpUint64(a, b uint64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
`

	fixedNormalizePy := `from .parse import parse_url

DEFAULT_PORTS = {
    "http": 80,
    "https": 443,
}


def _remove_dot_segments(path: str) -> str:
    if not path:
        return "/"
    trailing = path.endswith("/") or path.endswith("/.") or path.endswith("/..")
    out = []
    for seg in path.split("/"):
        if seg == "" or seg == ".":
            continue
        if seg == "..":
            if out:
                out.pop()
            continue
        out.append(seg)
    res = "/" + "/".join(out)
    if trailing and not res.endswith("/"):
        res += "/"
    return res


def normalize_url(raw: str) -> str:
    """Normalize scheme, host, default port, and dot-segments."""
    parsed = parse_url(raw)
    authority = parsed.host
    if parsed.port is not None and DEFAULT_PORTS.get(parsed.scheme) != parsed.port:
        authority = f"{authority}:{parsed.port}"
    path = _remove_dot_segments(parsed.path or "/")
    out = f"{parsed.scheme}://{authority}{path}"
    if parsed.query:
        out += f"?{parsed.query}"
    if parsed.fragment:
        out += f"#{parsed.fragment}"
    return out
`

	goReadArgs, _ := json.Marshal(map[string]any{"path": "compare.go"})
	goWriteArgs, _ := json.Marshal(map[string]any{"path": "compare.go", "content": fixedCompareGo})
	pyReadArgs, _ := json.Marshal(map[string]any{"path": "urlnorm/normalize.py"})
	pyWriteArgs, _ := json.Marshal(map[string]any{"path": "urlnorm/normalize.py", "content": fixedNormalizePy})
	devmapExecArgs, _ := json.Marshal(map[string]any{"command": fakeDevMap + " search Compare --json"})

	makeProvider := func(withDevMap bool) llm.Provider {
		var turns []replay.Turn
		// Task 1: ext-go-semver
		if withDevMap {
			turns = append(turns, replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "dm-1", Name: "devcouncil_exec_command", Arguments: devmapExecArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 180, OutputTokens: 30},
			})
		}
		turns = append(turns,
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "r-1", Name: "devcouncil_read_file", Arguments: goReadArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 200, OutputTokens: 25},
			},
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "w-1", Name: "devcouncil_write_file", Arguments: goWriteArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 300, OutputTokens: 110},
			},
			replay.Turn{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Fixed compare.go"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 320, OutputTokens: 20},
			},
		)
		// Task 2: ext-py-urlnorm
		if withDevMap {
			turns = append(turns, replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "dm-2", Name: "devcouncil_exec_command", Arguments: devmapExecArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 190, OutputTokens: 25},
			})
		}
		turns = append(turns,
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "r-2", Name: "devcouncil_read_file", Arguments: pyReadArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 190, OutputTokens: 25},
			},
			replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "w-2", Name: "devcouncil_write_file", Arguments: pyWriteArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 280, OutputTokens: 95},
			},
			replay.Turn{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "Fixed normalize.py"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 310, OutputTokens: 20},
			},
		)
		return replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Provider:        "replay",
				Model:           "replay-devmap-model",
				ContextWindow:   65536,
				MaxOutputTokens: 8192,
				SupportsTools:   true,
			}},
			Turns: turns,
		})
	}

	var outOff, notesOff bytes.Buffer
	resOff, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		TasksDir:         tasksDir,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-devmap-model",
		ConfigName:       "devmap-off",
		Tag:              "lift-e2e",
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		DevMapMode:       DevMapModeOff,
		Out:              &outOff,
		Notes:            &notesOff,
		ProviderOverride: makeProvider(false),
	})
	if err != nil {
		t.Fatalf("Run(devmap-off) failed: %v\nnotes:\n%s", err, notesOff.String())
	}
	if resOff.Summary["passed"] != 2 || resOff.Summary["devmap_invocations"] != 0 {
		t.Fatalf("unexpected devmap-off summary: passed=%v devmap_invocations=%v\nout:\n%s",
			resOff.Summary["passed"], resOff.Summary["devmap_invocations"], outOff.String())
	}

	var outOn, notesOn bytes.Buffer
	resOn, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		TasksDir:         tasksDir,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-devmap-model",
		ConfigName:       "devmap-on",
		Tag:              "lift-e2e",
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		DevMapMode:       DevMapModeOn,
		DevMapBin:        fakeDevMap,
		DevMapSHA256:     fakeSHA,
		Out:              &outOn,
		Notes:            &notesOn,
		ProviderOverride: makeProvider(true),
	})
	if err != nil {
		t.Fatalf("Run(devmap-on) failed: %v\nnotes:\n%s", err, notesOn.String())
	}
	if resOn.Summary["passed"] != 2 || resOn.Summary["devmap_invocations"] != 2 || resOn.Summary["devmap_exercised"] != 2 {
		t.Fatalf("unexpected devmap-on summary: passed=%v inv=%v exercised=%v",
			resOn.Summary["passed"], resOn.Summary["devmap_invocations"], resOn.Summary["devmap_exercised"])
	}

	// Verify compare.py produces the DevMap lift section and JSON report.
	jsonOut := filepath.Join(tmp, "compare.json")
	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"),
		"--no-coverage-audit", "--json-out", jsonOut)
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed: %v\n%s", err, string(cmpOut))
	}
	if !strings.Contains(string(cmpOut), "## DevMap lift comparison") {
		t.Errorf("compare.py output missing DevMap lift comparison section:\n%s", string(cmpOut))
	}
	rawReport, err := os.ReadFile(jsonOut)
	if err != nil {
		t.Fatalf("read compare.json: %v", err)
	}
	var report map[string]any
	if err := json.Unmarshal(rawReport, &report); err != nil {
		t.Fatalf("parse compare.json: %v", err)
	}
	lift, ok := report["devmap_lift"].(map[string]any)
	if !ok || lift["replay-devmap-model"] == nil {
		t.Fatalf("missing devmap_lift entry in compare.json: %s", string(rawReport))
	}
}

func TestLoadDevMapDiscoveryMultiLangManifest(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	manifestPath := filepath.Join(benchRoot, "manifests", "devmap-discovery-multilang.json")

	tasks, prov, err := LoadManifest(manifestPath, nil)
	if err != nil {
		t.Fatalf("LoadManifest(%s): %v", manifestPath, err)
	}
	if len(tasks) != 9 {
		t.Fatalf("loaded %d tasks, want 9", len(tasks))
	}
	if prov.Suite != "devmap-discovery-multilang" || prov.SplitID != "goreleaser-hono-pdm-9" {
		t.Errorf("unexpected provenance: %+v", prov)
	}

	langs := map[string]int{}
	repos := map[string]int{}
	for _, task := range tasks {
		if !task.IsRepoTask() {
			t.Errorf("task %s is not a repo task", task.Meta.Name)
		}
		if len(task.Meta.VerifyCommand) == 0 {
			t.Errorf("task %s missing verify_command", task.Meta.Name)
		}
		if len(task.Meta.RegressionCommands) == 0 {
			t.Errorf("task %s missing regression_commands", task.Meta.Name)
		}
		if len(task.Meta.Protect) == 0 {
			t.Errorf("task %s missing protect entries", task.Meta.Name)
		}
		langs[task.Meta.Language]++
		repos[task.Meta.Repo.URL]++
	}
	for _, lang := range []string{"go", "typescript", "python"} {
		if langs[lang] != 3 {
			t.Errorf("language %q task count = %d, want 3 (all: %v)", lang, langs[lang], langs)
		}
	}
	if len(repos) != 3 {
		t.Errorf("expected 3 upstream repositories (goreleaser, hono, pdm), got %v", repos)
	}
}

