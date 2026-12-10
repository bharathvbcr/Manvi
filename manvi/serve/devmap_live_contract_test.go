//go:build devmap_contract

package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

func requireDevmapBinary(t *testing.T) string {
	t.Helper()
	var candidates []string
	if envBin := strings.TrimSpace(os.Getenv("MANVI_MAP_BINARY")); envBin != "" {
		candidates = append(candidates, envBin)
	}
	wd, err := os.Getwd()
	if err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "..", "..", "..", "DevCouncil", "rust", "target", "debug", "devmap"),
			filepath.Join(wd, "..", "..", "..", "DevCouncil", "rust", "target", "release", "devmap"),
		)
	}
	for _, c := range candidates {
		info, statErr := os.Stat(c)
		if statErr == nil && !info.IsDir() {
			return c
		}
	}
	t.Fatalf("devmap binary not found (set MANVI_MAP_BINARY or build ../DevCouncil/rust/target/debug/devmap); checked: %v", candidates)
	return ""
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // G204: test fixture invokes git with fixed arguments
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func initDevmapContractFixture(t *testing.T) string {
	t.Helper()
	raw := t.TempDir()
	root := raw
	if resolved, err := filepath.EvalSymlinks(raw); err == nil && resolved != "" {
		root = resolved
	}

	runGitFixture(t, root, "init")
	runGitFixture(t, root, "config", "user.name", "Manvi Contract Test")
	runGitFixture(t, root, "config", "user.email", "manvi-contract@example.com")

	writeFixtureFile(t, root, "go.mod", "module example.com/devmapfixture\n\ngo 1.24\n")
	writeFixtureFile(t, root, "pkg/calc.go", `package pkg

import "net/http"

const LiveNeedle = "devmap-live-needle"

func helperValue() int {
	return 41
}

func ComputeAnswer() int {
	return helperValue() + 1
}

func HandleHealth(w http.ResponseWriter, _ *http.Request) {
	if ComputeAnswer() == 42 {
		w.WriteHeader(http.StatusOK)
	}
}

func RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/health", HandleHealth)
}
`)
	writeFixtureFile(t, root, "pkg/calc_test.go", `package pkg

import "testing"

func TestComputeAnswer(t *testing.T) {
	if got := ComputeAnswer(); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
`)
	writeFixtureFile(t, root, "docs/overview.md", "# Overview\n\n`ComputeAnswer` calls `helperValue` and serves `/api/v1/health`.\n")

	runGitFixture(t, root, "add", ".")
	runGitFixture(t, root, "-c", "commit.gpgsign=false", "commit", "-m", "initial fixture")

	// Second commit so `blast --since HEAD~1` and `suspects --since HEAD~1` have a real range.
	writeFixtureFile(t, root, "pkg/calc.go", `package pkg

import "net/http"

const LiveNeedle = "devmap-live-needle"

func helperValue() int {
	return 41
}

func ComputeAnswer() int {
	return helperValue() + 1
}

func HandleHealth(w http.ResponseWriter, _ *http.Request) {
	if ComputeAnswer() == 42 && LiveNeedle != "" {
		w.WriteHeader(http.StatusOK)
	}
}

func RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/health", HandleHealth)
}
`)
	runGitFixture(t, root, "add", "pkg/calc.go")
	runGitFixture(t, root, "-c", "commit.gpgsign=false", "commit", "-m", "touch HandleHealth")

	return root
}

func runDevmapCLI(t *testing.T, bin, root string, args ...string) []byte {
	t.Helper()
	fullArgs := append([]string{"--root", root}, args...)
	cmd := exec.CommandContext(t.Context(), bin, fullArgs...) //nolint:gosec // G204: bin is the CI-built devmap binary, args are fixed by the test
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("devmap %s failed: %v\nstdout: %s\nstderr: %s", strings.Join(fullArgs, " "), err, stdout.String(), stderr.String())
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if !json.Valid(raw) {
		t.Fatalf("devmap %s emitted invalid JSON:\n%s", strings.Join(fullArgs, " "), stdout.String())
	}
	return raw
}

func findCodeGraphPath(t *testing.T, root string) string {
	t.Helper()
	for _, rel := range []string{
		".devmap/graph/code_graph.json",
		".devcouncil/graph/code_graph.json",
		".devcouncil/code_graph.json",
		".devmap/code_graph.json",
	} {
		candidate := filepath.Join(root, filepath.FromSlash(rel))
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	t.Fatalf("code_graph.json not found under .devmap/ or .devcouncil/ in %s", root)
	return ""
}

func rootParamsFor(root, extra string) json.RawMessage {
	quoted, _ := json.Marshal(root)
	if extra == "" {
		return json.RawMessage(`{"root":` + string(quoted) + `}`)
	}
	return json.RawMessage(`{"root":` + string(quoted) + `,` + extra + `}`)
}

func TestDevmapLiveContractBuildManifestAndStatus(t *testing.T) {
	bin := requireDevmapBinary(t)
	root := initDevmapContractFixture(t)

	_ = runDevmapCLI(t, bin, root, "build", "--json")
	_ = runDevmapCLI(t, bin, root, "manifest", "--json")

	statusRaw := runDevmapCLI(t, bin, root, "status", "--json")
	var cliStatus mapclient.Status
	if err := json.Unmarshal(statusRaw, &cliStatus); err != nil {
		t.Fatalf("unmarshal cli status: %v\n%s", err, statusRaw)
	}
	if cliStatus.HostContractVersion <= 0 || !cliStatus.ReaderReady || !cliStatus.QueryReady || !cliStatus.IsFresh || cliStatus.GenerationID <= 0 {
		t.Fatalf("unexpected cli status: %+v", cliStatus)
	}

	graphPath := findCodeGraphPath(t, root)
	graphBytes, err := os.ReadFile(graphPath) //nolint:gosec // G304: graphPath is inside t.TempDir()
	if err != nil {
		t.Fatalf("read code_graph.json: %v", err)
	}
	var graph struct {
		GenerationID  int    `json:"generation_id"`
		GeneratedHead string `json:"generated_head"`
		Meta          struct {
			DevmapRust struct {
				GenerationID int `json:"generation_id"`
			} `json:"devmap_rust"`
		} `json:"meta"`
		Nodes []struct {
			Kind string `json:"kind"`
			Path string `json:"path"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(graphBytes, &graph); err != nil {
		t.Fatalf("unmarshal code_graph.json: %v", err)
	}
	graphGen := graph.GenerationID
	if graphGen == 0 {
		graphGen = graph.Meta.DevmapRust.GenerationID
	}
	if graphGen != cliStatus.GenerationID {
		t.Fatalf("code_graph generation_id = %d, devmap status generation_id = %d", graphGen, cliStatus.GenerationID)
	}
	headSHA := runGitFixture(t, root, "rev-parse", "HEAD")
	if graph.GeneratedHead != headSHA {
		t.Fatalf("code_graph generated_head = %q, git HEAD = %q", graph.GeneratedHead, headSHA)
	}
	fileNodes := 0
	for _, node := range graph.Nodes {
		if node.Kind != "file" || node.Path == "" {
			continue
		}
		fileNodes++
		if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(node.Path))); statErr != nil {
			t.Fatalf("code_graph file node %q does not exist on disk: %v", node.Path, statErr)
		}
	}
	if fileNodes == 0 {
		t.Fatalf("code_graph.json contained zero file nodes")
	}

	pool := NewWarmDevmapPool(bin)
	t.Cleanup(func() {
		if closeErr := pool.Close(); closeErr != nil {
			t.Errorf("close warm devmap pool: %v", closeErr)
		}
	})
	resp := roundTrip(t, Options{Modules: []Module{DevmapModule{ForRoot: func(r string) DevmapClient { return pool.ForRoot(r) }}}},
		Request{ID: "status", Op: OpDevmapStatus, Params: rootParamsFor(root, "")})[0]
	if !resp.OK {
		t.Fatalf("OpDevmapStatus failed: %+v", resp.Error)
	}
	var modStatus mapclient.Status
	if err := json.Unmarshal(resp.Result, &modStatus); err != nil {
		t.Fatalf("unmarshal OpDevmapStatus result: %v", err)
	}
	if modStatus.GenerationID != cliStatus.GenerationID || !modStatus.IsFresh {
		t.Fatalf("OpDevmapStatus = %+v, want generation %d and fresh", modStatus, cliStatus.GenerationID)
	}
}

func TestDevmapLiveContractCoreAdvancedQueries(t *testing.T) {
	bin := requireDevmapBinary(t)
	root := initDevmapContractFixture(t)
	_ = runDevmapCLI(t, bin, root, "build", "--manifest", "--json")

	pool := NewWarmDevmapPool(bin)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close warm devmap pool: %v", err)
		}
	})

	cases := []struct {
		name   string
		kind   mapclient.QueryKind
		params string
	}{
		{"explore", mapclient.QueryExplore, `"kind":"explore","query":"ComputeAnswer","depth":2,"budget":2000`},
		{"impact", mapclient.QueryImpact, `"kind":"impact","query":"ComputeAnswer","depth":2,"budget":2000`},
		{"trace", mapclient.QueryTrace, `"kind":"trace","query":"HandleHealth","to":"helperValue","depth":4,"budget":2000`},
		{"affected", mapclient.QueryAffected, `"kind":"affected","targets":["pkg/calc.go"],"depth":2,"budget":2000`},
		{"ask_evidence", mapclient.QueryAskEvidence, `"kind":"ask_evidence","query":"ComputeAnswer health handler","budget":2000`},
	}

	opts := Options{Modules: []Module{DevmapModule{ForRoot: func(r string) DevmapClient { return pool.ForRoot(r) }}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := roundTrip(t, opts, Request{ID: tc.name, Op: OpDevmapQuery, Params: rootParamsFor(root, tc.params)})[0]
			if !resp.OK {
				t.Fatalf("%s failed: %+v", tc.name, resp.Error)
			}
			var res mapclient.AdvancedResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				t.Fatalf("%s result unmarshal failed: %v\n%s", tc.name, err, resp.Result)
			}
			if err := mapclient.ValidateAdvancedResult(tc.kind, res); err != nil {
				t.Fatalf("%s failed ValidateAdvancedResult: %v", tc.name, err)
			}
		})
	}
}

func TestDevmapLiveContractExtendedSubcommands(t *testing.T) {
	bin := requireDevmapBinary(t)
	root := initDevmapContractFixture(t)
	_ = runDevmapCLI(t, bin, root, "build", "--manifest", "--json")

	pool := NewWarmDevmapPool(bin)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("close warm devmap pool: %v", err)
		}
	})

	cases := []struct {
		name   string
		params string
	}{
		{"blast", `"kind":"blast","since":"HEAD~1","depth":2`},
		{"suspects", `"kind":"suspects","query":"ComputeAnswer","since":"HEAD~1","depth":2`},
		{"skeleton", `"kind":"skeleton","file":"pkg/calc.go","budget":2000`},
		{"literals", `"kind":"literals","query":"devmap-live-needle","exact":true,"budget":2000`},
		{"doc_drift", `"kind":"doc_drift","targets":["docs/overview.md"],"budget":2000`},
		{"routes", `"kind":"routes","filter":"/api/v1"`},
		{"api_impact", `"kind":"api_impact","route":"/api/v1/health"`},
		{"cypher", `"kind":"cypher","query":"MATCH (a)-[:calls]->(b) RETURN a, b","limit":10`},
		{"preview", `"kind":"preview","file":"pkg/calc.go","content":"package pkg\n\nfunc ComputeAnswer() int { return helperValue() + 2 }\n","budget":2000`},
	}

	opts := Options{Modules: []Module{DevmapModule{ForRoot: func(r string) DevmapClient { return pool.ForRoot(r) }}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := roundTrip(t, opts, Request{ID: tc.name, Op: OpDevmapQuery, Params: rootParamsFor(root, tc.params)})[0]
			if !resp.OK {
				t.Fatalf("%s failed: %+v", tc.name, resp.Error)
			}
			var res mapclient.AdvancedResult
			if err := json.Unmarshal(resp.Result, &res); err != nil {
				t.Fatalf("%s result unmarshal failed: %v\n%s", tc.name, err, resp.Result)
			}
			if err := validateExtendedDevmapResult(res); err != nil {
				t.Fatalf("%s failed validateExtendedDevmapResult: %v", tc.name, err)
			}
			// Also verify direct ExtendedQuery on PooledDevmap succeeds with valid context.
			if _, err := pool.ForRoot(root).Status(context.Background()); err != nil {
				t.Fatalf("%s follow-up pool status failed: %v", tc.name, err)
			}
		})
	}
}
