package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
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
	scriptPath = writeShFake(t, scriptPath, script)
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
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("stale"), 0o600); err != nil {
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
	if err := os.MkdirAll(filepath.Join(badTask, "setup"), 0o750); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(badTask, "TASK.md"), []byte("task"), 0o600)
	_ = os.WriteFile(filepath.Join(badTask, "task.json"), []byte(`{"name":"bad-unpinned","kind":"python","hidden":"h.py","repo":{"url":"https://example.com/r","commit":"main"}}`), 0o600)
	if _, err := LoadTasks(badDir, nil); err == nil {
		t.Fatal("expected a tasks-directory task declaring repo.commit='main' to be rejected")
	}
}

func TestEndToEndPairedDevMapOnAndOffExternalFixtures(t *testing.T) {
	useTestDCStore(t)
	skipWithoutHiddenTestChecker(t, "")
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks-devmap")
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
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

func writeNativeCodeGraphFakeDevMapBin(t *testing.T, dir string) (string, string) {
	t.Helper()
	statusJSON := fmt.Sprintf(
		`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
			`"schema_relation":"current","reader_ready":true,"query_ready":true,"db_path":"db",`+
			`"generation_id":7,"node_count":10,"edge_count":20,"is_fresh":true,`+
			`"capabilities":{"explore":true,"impact":true,"trace":true,"affected":true,"ask_evidence":true}}`,
		devmap.HostContractVersion,
	)
	exploreJSON := `{"query":"Compare","limit":20,"definitions":{"items":[{"file_path":"compare.go","symbol_name":"Compare"}],"shown":1,"total":1,"hidden":0,"truncated":false,"tokens_used":10,"resolution":"Available"},"blast_radius":{"layers":{"items":[],"shown":0,"total":0,"hidden":0,"truncated":false,"tokens_used":0,"resolution":"Available"}}}`
	statusPath := filepath.Join(dir, "status.json")
	explorePath := filepath.Join(dir, "explore.json")
	if err := os.WriteFile(statusPath, []byte(statusJSON), 0o600); err != nil {
		t.Fatalf("write status.json: %v", err)
	}
	if err := os.WriteFile(explorePath, []byte(exploreJSON), 0o600); err != nil {
		t.Fatalf("write explore.json: %v", err)
	}
	scriptPath := filepath.Join(dir, "devmap")
	script := `#!/bin/sh
set -eu
cmd="${1:-}"
if [ "$cmd" = "--json" ]; then
  cmd="${2:-}"
fi
case "$cmd" in
  build)
    mkdir -p .devmap
    printf '{"indexed":true}\n' > .devmap/index.json
    printf '# DevMap Guide\n' > AGENTS.md
    printf '{"ok":true,"command":"build"}\n'
    ;;
  status)
    cat "` + statusPath + `"
    ;;
  explore)
    cat "` + explorePath + `"
    ;;
  *)
    printf '{"ok":true,"command":"%s"}\n' "$cmd"
    ;;
esac
`
	scriptPath = writeShFake(t, scriptPath, script)
	raw, err := os.ReadFile(scriptPath) //nolint:gosec // G304: a path under t.TempDir()
	if err != nil {
		t.Fatalf("read fake native devmap binary: %v", err)
	}
	sum := sha256.Sum256(raw)
	return scriptPath, hex.EncodeToString(sum[:])
}

type toolSpyProvider struct {
	inner llm.Provider

	mu          sync.Mutex
	offered     [][]string
	toolResults map[string]llm.ToolResultBlock
}

func newToolSpyProvider(inner llm.Provider) *toolSpyProvider {
	return &toolSpyProvider{
		inner:       inner,
		toolResults: map[string]llm.ToolResultBlock{},
	}
}

func (p *toolSpyProvider) Name() string { return p.inner.Name() }

func (p *toolSpyProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}

func (p *toolSpyProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	names := make([]string, 0, len(req.Tools))
	for _, td := range req.Tools {
		names = append(names, td.Name)
	}
	p.mu.Lock()
	p.offered = append(p.offered, names)
	for _, msg := range req.Messages {
		for _, blk := range msg.Content {
			if tr, ok := blk.(llm.ToolResultBlock); ok {
				p.toolResults[string(tr.ToolCallID)] = tr
			}
		}
	}
	p.mu.Unlock()
	return p.inner.Stream(ctx, req)
}

func (p *toolSpyProvider) snapshot() ([][]string, map[string]llm.ToolResultBlock) {
	p.mu.Lock()
	defer p.mu.Unlock()
	offered := make([][]string, len(p.offered))
	for i, s := range p.offered {
		offered[i] = append([]string(nil), s...)
	}
	results := make(map[string]llm.ToolResultBlock, len(p.toolResults))
	for k, v := range p.toolResults {
		results[k] = v
	}
	return offered, results
}

func toolResultText(tr llm.ToolResultBlock) string {
	var b strings.Builder
	for _, blk := range tr.Content {
		if tb, ok := blk.(llm.TextBlock); ok {
			b.WriteString(tb.Text)
		}
	}
	return b.String()
}

func TestCountDevMapInvocations(t *testing.T) {
	if got := CountDevMapInvocations(nil); got != 0 {
		t.Fatalf("CountDevMapInvocations(nil) = %d, want 0", got)
	}

	log := session.NewLog()
	appendCall := func(name string, args any) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		if _, err := log.Append(session.ToolCall, session.ToolCallData{
			ID:        llm.CallID("c-" + name),
			Name:      name,
			Arguments: raw,
		}); err != nil {
			t.Fatalf("append tool call %s: %v", name, err)
		}
	}

	// Non-DevMap calls should not be counted.
	appendCall("devcouncil_read_file", map[string]any{"path": "compare.go"})
	appendCall("devcouncil_exec_command", map[string]any{"command": "go test ./..."})
	if got := CountDevMapInvocations(log); got != 0 {
		t.Fatalf("non-devmap calls counted = %d, want 0", got)
	}

	// All 6 native code-graph tools matching _DEVMAP_TOOLS in bench/mh/ergonomics.py.
	nativeTools := []string{
		"devcouncil_code",
		"devcouncil_code_extended",
		"devcouncil_graph_query",
		"devcouncil_graph_context",
		"devcouncil_code_dead",
		"devcouncil_impact",
	}
	for _, name := range nativeTools {
		appendCall(name, map[string]any{"kind": "explore", "query": "Compare"})
	}
	if got := CountDevMapInvocations(log); got != len(nativeTools) {
		t.Fatalf("native code-graph tools counted = %d, want %d", got, len(nativeTools))
	}

	// Legacy devmap-named tool and shell devmap invocation remain counted.
	appendCall("mcp_devmap_search", map[string]any{"query": "Compare"})
	appendCall("devcouncil_exec_command", map[string]any{"command": "/usr/local/bin/devmap search Compare --json"})
	wantTotal := len(nativeTools) + 2
	if got := CountDevMapInvocations(log); got != wantTotal {
		t.Fatalf("total devmap invocations = %d, want %d", got, wantTotal)
	}

	// Batched calls inside devcouncil_batch must be unpacked and attributed.
	appendCall("devcouncil_batch", map[string]any{
		"calls": []map[string]any{
			{"tool": "devcouncil_code", "args": map[string]any{"kind": "explore", "query": "Foo"}},
			{"tool": "devcouncil_code_extended", "args": map[string]any{"kind": "callers", "symbol": "Bar"}},
			{"tool": "devcouncil_graph_query", "args": map[string]any{"query": "Baz"}},
			{"tool": "devcouncil_graph_context", "args": map[string]any{"symbol": "Qux"}},
			{"tool": "devcouncil_code_dead", "args": map[string]any{}},
			{"tool": "devcouncil_impact", "args": map[string]any{"symbol": "Main"}},
			{"tool": "mcp_devmap_refs", "args": map[string]any{"symbol": "Init"}},
			{"tool": "devcouncil_exec_command", "args": map[string]any{"command": "devmap context Foo"}},
			// Non-DevMap batched calls must not be counted.
			{"tool": "devcouncil_read_file", "args": map[string]any{"path": "main.go"}},
			{"tool": "devcouncil_grep", "args": map[string]any{"pattern": "TODO"}},
			{"tool": "devcouncil_exec_command", "args": map[string]any{"command": "go test ./..."}},
		},
	})
	wantTotal += 8
	if got := CountDevMapInvocations(log); got != wantTotal {
		t.Fatalf("after devcouncil_batch devmap invocations = %d, want %d", got, wantTotal)
	}

	// Malformed devcouncil_batch payloads must be skipped safely without panicking.
	for idx, raw := range [][]byte{
		[]byte(`"not-an-object"`),
		[]byte(`null`),
		[]byte(`{"calls":"not-a-list"}`),
		[]byte(`{"calls":[123]}`),
		[]byte(`{"calls":[{"tool":"devcouncil_exec_command","args":"not-an-object"}]}`),
	} {
		if _, err := log.Append(session.ToolCall, session.ToolCallData{
			ID:        llm.CallID(fmt.Sprintf("c-bad-batch-%d", idx)),
			Name:      "devcouncil_batch",
			Arguments: raw,
		}); err != nil {
			t.Fatalf("append malformed batch %d: %v", idx, err)
		}
	}
	if got := CountDevMapInvocations(log); got != wantTotal {
		t.Fatalf("malformed devcouncil_batch changed count = %d, want %d", got, wantTotal)
	}
}

func TestRunEpisodeDevMapFailClosed(t *testing.T) {
	useTestDCStore(t)
	tmp := t.TempDir()
	flagsReg, err := harnessrun.BuildFlagRegistry(nil)
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}
	task := Task{
		Dir: tmp,
		Meta: TaskMeta{
			Name: "fail-closed-check",
		},
		Instruction: "check devmap wiring",
	}
	driver := &ManviInProcessDriver{}

	t.Run("on_mode_with_empty_bin_fails_closed", func(t *testing.T) {
		_, err := driver.RunEpisode(context.Background(), EpisodeRequest{
			Task:             task,
			SandboxDir:       tmp,
			BenchRoot:        tmp,
			PrivateTmpDir:    t.TempDir(),
			Model:            "replay-model",
			MaxSteps:         2,
			Timeout:          30 * time.Second,
			AllowUncontained: true,
			Flags:            flagsReg,
			Notes:            &bytes.Buffer{},
			DevMapEnabled:    true,
			DevMapBin:        "",
		})
		if err == nil || !strings.Contains(err.Error(), "code map is not configured") {
			t.Fatalf("RunEpisode(DevMapEnabled=true, DevMapBin='') err = %v, want code map is not configured", err)
		}
	})

	t.Run("on_mode_with_missing_bin_fails_closed", func(t *testing.T) {
		_, err := driver.RunEpisode(context.Background(), EpisodeRequest{
			Task:             task,
			SandboxDir:       tmp,
			BenchRoot:        tmp,
			PrivateTmpDir:    t.TempDir(),
			Model:            "replay-model",
			MaxSteps:         2,
			Timeout:          30 * time.Second,
			AllowUncontained: true,
			Flags:            flagsReg,
			Notes:            &bytes.Buffer{},
			DevMapEnabled:    true,
			DevMapBin:        filepath.Join(tmp, "nonexistent-devmap"),
		})
		if err == nil || !strings.Contains(err.Error(), "code map is not configured") {
			t.Fatalf("RunEpisode(DevMapEnabled=true, missing bin) err = %v, want code map is not configured", err)
		}
	})

	t.Run("off_mode_ignores_devmap_bin_and_env", func(t *testing.T) {
		fakeDevMap, _ := writeNativeCodeGraphFakeDevMapBin(t, t.TempDir())
		t.Setenv("MANVI_MAP_BINARY", fakeDevMap)
		spy := newToolSpyProvider(replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Provider:        "replay",
				Model:           "replay-model",
				ContextWindow:   65536,
				MaxOutputTokens: 8192,
				SupportsTools:   true,
			}},
			Turns: []replay.Turn{{
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 50, OutputTokens: 10},
			}},
		}))
		outcome, err := driver.RunEpisode(context.Background(), EpisodeRequest{
			Task:             task,
			SandboxDir:       tmp,
			BenchRoot:        tmp,
			PrivateTmpDir:    t.TempDir(),
			Model:            "replay-model",
			MaxSteps:         2,
			Timeout:          30 * time.Second,
			AllowUncontained: true,
			Flags:            flagsReg,
			Notes:            &bytes.Buffer{},
			ProviderOverride: spy,
			DevMapEnabled:    false,
			DevMapBin:        fakeDevMap,
		})
		if err != nil {
			t.Fatalf("RunEpisode(DevMapEnabled=false) failed: %v", err)
		}
		if outcome.DevMapInvocations != 0 {
			t.Fatalf("DevMapInvocations = %d, want 0", outcome.DevMapInvocations)
		}
		offered, _ := spy.snapshot()
		for i, names := range offered {
			if slices.Contains(names, "devcouncil_code") {
				t.Fatalf("turn %d offered devcouncil_code under DevMapEnabled=false: %v", i, names)
			}
		}
	})
}

func TestEndToEndPairedNativeDevCouncilCodeTool(t *testing.T) {
	useTestDCStore(t)
	skipWithoutHiddenTestChecker(t, "")
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks-devmap")
	tmp := t.TempDir()
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		t.Fatal(err)
	}
	fakeDevMap, fakeSHA := writeNativeCodeGraphFakeDevMapBin(t, binDir)
	// Export MANVI_MAP_BINARY to prove control-arm runs stay uncontaminated.
	t.Setenv("MANVI_MAP_BINARY", fakeDevMap)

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
	codeGoArgs, _ := json.Marshal(map[string]any{"kind": "explore", "query": "Compare"})
	codePyArgs, _ := json.Marshal(map[string]any{"kind": "explore", "query": "normalize_url"})

	makeSpyProvider := func(withNativeCode bool) *toolSpyProvider {
		var turns []replay.Turn
		if withNativeCode {
			turns = append(turns, replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "code-1", Name: "devcouncil_code", Arguments: codeGoArgs},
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
		if withNativeCode {
			turns = append(turns, replay.Turn{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "code-2", Name: "devcouncil_code", Arguments: codePyArgs},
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
		return newToolSpyProvider(replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Provider:        "replay",
				Model:           "replay-native-devmap-model",
				ContextWindow:   65536,
				MaxOutputTokens: 8192,
				SupportsTools:   true,
			}},
			Turns: turns,
		}))
	}

	spyOff := makeSpyProvider(false)
	var outOff, notesOff bytes.Buffer
	resOff, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		TasksDir:         tasksDir,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-native-devmap-model",
		ConfigName:       "devmap-off",
		Tag:              "native-lift-e2e",
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		DevMapMode:       DevMapModeOff,
		Out:              &outOff,
		Notes:            &notesOff,
		ProviderOverride: spyOff,
	})
	if err != nil {
		t.Fatalf("Run(devmap-off) failed: %v\nnotes:\n%s", err, notesOff.String())
	}
	if resOff.Summary["passed"] != 2 || resOff.Summary["devmap_invocations"] != 0 {
		t.Fatalf("unexpected devmap-off summary: passed=%v devmap_invocations=%v\nout:\n%s",
			resOff.Summary["passed"], resOff.Summary["devmap_invocations"], outOff.String())
	}
	offOffered, _ := spyOff.snapshot()
	if len(offOffered) == 0 {
		t.Fatal("devmap-off recorded zero LLM requests")
	}
	for i, names := range offOffered {
		if slices.Contains(names, "devcouncil_code") {
			t.Fatalf("devmap-off turn %d unexpectedly exposed devcouncil_code in core tools: %v", i, names)
		}
	}

	spyOn := makeSpyProvider(true)
	var outOn, notesOn bytes.Buffer
	resOn, err := Run(context.Background(), RunnerConfig{
		BenchRoot:        benchRoot,
		TasksDir:         tasksDir,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Model:            "replay-native-devmap-model",
		ConfigName:       "devmap-on",
		Tag:              "native-lift-e2e",
		Repeat:           1,
		MaxSteps:         10,
		Timeout:          2 * time.Minute,
		AllowUncontained: !hasLiveOSBackend(),
		DevMapMode:       DevMapModeOn,
		DevMapBin:        fakeDevMap,
		DevMapSHA256:     fakeSHA,
		Out:              &outOn,
		Notes:            &notesOn,
		ProviderOverride: spyOn,
	})
	if err != nil {
		t.Fatalf("Run(devmap-on) failed: %v\nnotes:\n%s", err, notesOn.String())
	}
	if resOn.Summary["passed"] != 2 || resOn.Summary["devmap_invocations"] != 2 || resOn.Summary["devmap_exercised"] != 2 {
		t.Fatalf("unexpected devmap-on summary: passed=%v inv=%v exercised=%v",
			resOn.Summary["passed"], resOn.Summary["devmap_invocations"], resOn.Summary["devmap_exercised"])
	}
	onOffered, onResults := spyOn.snapshot()
	if len(onOffered) == 0 {
		t.Fatal("devmap-on recorded zero LLM requests")
	}
	for i, names := range onOffered {
		if !slices.Contains(names, "devcouncil_code") {
			t.Fatalf("devmap-on turn %d missing devcouncil_code in core tools: %v", i, names)
		}
	}
	for _, id := range []string{"code-1", "code-2"} {
		tr, ok := onResults[id]
		if !ok {
			t.Fatalf("missing tool result for %s", id)
		}
		if tr.IsError {
			t.Fatalf("devcouncil_code call %s returned error: %s", id, toolResultText(tr))
		}
		if !strings.Contains(toolResultText(tr), `"Compare"`) {
			t.Fatalf("devcouncil_code call %s unexpected body: %s", id, toolResultText(tr))
		}
	}

	// Verify compare.py reports accurate native devmap_invocations_on and adoption_rate_on.
	jsonOut := filepath.Join(tmp, "compare-native.json")
	cmpCmd := exec.CommandContext(t.Context(), "python3", filepath.Join(benchRoot, "compare.py"), //nolint:gosec // G204: invokes repo bench/compare.py with paths under t.TempDir()
		"--no-coverage-audit", "--json-out", jsonOut)
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed: %v\n%s", err, string(cmpOut))
	}
	rawReport, err := os.ReadFile(jsonOut) //nolint:gosec // G304: a path under t.TempDir()
	if err != nil {
		t.Fatalf("read compare-native.json: %v", err)
	}
	var report struct {
		DevMapLift map[string]struct {
			Adoption struct {
				InvocationsOn  int     `json:"devmap_invocations_on"`
				ExercisedOn    int     `json:"devmap_exercised_on"`
				NOn            int     `json:"n_on"`
				AdoptionRateOn float64 `json:"adoption_rate_on"`
				InvocationsOff int     `json:"devmap_invocations_off"`
			} `json:"adoption"`
			NoiseFloorGate struct {
				Reasons []string `json:"reasons"`
			} `json:"noise_floor_gate"`
		} `json:"devmap_lift"`
	}
	if err := json.Unmarshal(rawReport, &report); err != nil {
		t.Fatalf("parse compare-native.json: %v", err)
	}
	entry, ok := report.DevMapLift["replay-native-devmap-model"]
	if !ok {
		t.Fatalf("missing devmap_lift entry in compare-native.json: %s", string(rawReport))
	}
	if entry.Adoption.InvocationsOn != 2 || entry.Adoption.ExercisedOn != 2 || entry.Adoption.NOn != 2 || entry.Adoption.AdoptionRateOn != 1.0 {
		t.Fatalf("unexpected adoption metrics: %+v", entry.Adoption)
	}
	if entry.Adoption.InvocationsOff != 0 {
		t.Fatalf("devmap_invocations_off = %d, want 0", entry.Adoption.InvocationsOff)
	}
	if slices.Contains(entry.NoiseFloorGate.Reasons, "control_arm_contaminated") {
		t.Fatalf("unexpected control_arm_contaminated gate reason: %v", entry.NoiseFloorGate.Reasons)
	}

	// Also confirm direct devcouncil_code invocation fails under --devmap-mode=off.
	t.Run("off_arm_rejects_devcouncil_code_call", func(t *testing.T) {
		flagsReg, err := harnessrun.BuildFlagRegistry(nil)
		if err != nil {
			t.Fatalf("BuildFlagRegistry: %v", err)
		}
		spyReject := newToolSpyProvider(replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Provider:        "replay",
				Model:           "replay-native-devmap-model",
				ContextWindow:   65536,
				MaxOutputTokens: 8192,
				SupportsTools:   true,
			}},
			Turns: []replay.Turn{
				{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "code-off", Name: "devcouncil_code", Arguments: codeGoArgs},
						},
					},
					StopReason: llm.StopToolUse,
					Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
				},
				{
					Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}}},
					StopReason: llm.StopEndTurn,
					Usage:      llm.Usage{InputTokens: 120, OutputTokens: 10},
				},
			},
		}))
		sandbox := t.TempDir()
		_, err = (&ManviInProcessDriver{}).RunEpisode(context.Background(), EpisodeRequest{
			Task:             Task{Dir: sandbox, Meta: TaskMeta{Name: "off-reject"}, Instruction: "test"},
			SandboxDir:       sandbox,
			BenchRoot:        benchRoot,
			PrivateTmpDir:    t.TempDir(),
			Model:            "replay-native-devmap-model",
			MaxSteps:         4,
			Timeout:          30 * time.Second,
			AllowUncontained: true,
			Flags:            flagsReg,
			Notes:            &bytes.Buffer{},
			ProviderOverride: spyReject,
			DevMapEnabled:    false,
		})
		if err != nil {
			t.Fatalf("RunEpisode(off-reject) failed: %v", err)
		}
		_, rejectResults := spyReject.snapshot()
		tr, ok := rejectResults["code-off"]
		if !ok {
			t.Fatal("missing tool result for code-off")
		}
		if !tr.IsError {
			t.Fatalf("expected devcouncil_code under --devmap-mode=off to fail, got success: %s", toolResultText(tr))
		}
	})
}
