package devcouncil

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	liveDevmapTestTimeout     = 30 * time.Second
	liveDevmapLiteralSentinel = "manvi-live-contract-sentinel"
	liveDevmapSecretToken     = "LIVE_CONTRACT_TOP_SECRET_VALUE_987654"
)

func requireLiveDevmapBinary(t *testing.T) string {
	t.Helper()
	if envBin := strings.TrimSpace(os.Getenv("MANVI_MAP_BINARY")); envBin != "" {
		info, err := os.Stat(envBin)
		if err != nil || info.IsDir() {
			t.Fatalf("MANVI_MAP_BINARY=%q is not an executable file: %v", envBin, err)
		}
		return envBin
	}
	manviRoot := repoRoot(t)
	candidates := []string{
		filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "debug", "devmap"),
		filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "release", "devmap"),
	}
	if p, err := exec.LookPath("devmap"); err == nil {
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		info, err := os.Stat(c)
		if err == nil && !info.IsDir() {
			return c
		}
	}
	if runtime.GOOS == "windows" {
		t.Skip("devmap binary is not built on Windows CI")
	}
	t.Skip("pinned devmap binary not available on host; set MANVI_MAP_BINARY or build ../DevCouncil/rust")
	return ""
}

func runLiveDevmapCLI(ctx context.Context, t *testing.T, bin, dir string, args ...string) []byte {
	t.Helper()
	runCtx, cancel := context.WithTimeout(ctx, liveDevmapTestTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, args...) //nolint:gosec // G204: bin is the pinned devmap binary under test, args are fixed by the test
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("devmap %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func runLiveGit(ctx context.Context, t *testing.T, dir string, args ...string) {
	t.Helper()
	runCtx, cancel := context.WithTimeout(ctx, liveDevmapTestTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", args...) //nolint:gosec // G204: fixed git command on isolated test fixture
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func writeLiveFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func initLiveDevmapFixture(t *testing.T, devmapBin string) string {
	t.Helper()
	ctx := t.Context()
	root := initCommittedGitRepo(t, map[string]string{
		"go.mod": "module example.com/livefixture\n\ngo 1.24\n",
		"pkg/calc.go": `package pkg

const SentinelLabel = "` + liveDevmapLiteralSentinel + `"

func ComputeBase(x int) int {
	return x * 2
}

func ComputeAnswer(x int) int {
	return ComputeBase(x)
}
`,
		"pkg/http.go": `package pkg

import "net/http"

func HealthHandler(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(SentinelLabel))
}

func RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/health", HealthHandler)
}
`,
		"pkg/calc_test.go": `package pkg

import "testing"

func TestComputeAnswer(t *testing.T) {
	if got := ComputeAnswer(21); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
`,
		"pkg/secret_cfg.go": `package pkg

func LoadSecretToken() string {
	return "` + liveDevmapSecretToken + `"
}
`,
		"README.md": "# Live Fixture\n\nCalls `ComputeAnswer` and `DeprecatedRemovedHelper`.\n",
	})

	// Second commit so `blast --since HEAD~1` and `suspects --since HEAD~1`
	// exercise a real commit diff.
	writeLiveFixtureFile(t, root, "pkg/calc.go", `package pkg

const SentinelLabel = "`+liveDevmapLiteralSentinel+`"

func ComputeBase(x int) int {
	return x * 2
}

func ComputeAnswer(x int) int {
	base := ComputeBase(x)
	return base
}
`)
	runLiveGit(ctx, t, root, "add", "pkg/calc.go")
	runLiveGit(ctx, t, root, "commit", "-q", "-m", "refactor ComputeAnswer")

	t.Cleanup(func() {
		// `devmap seed --stacked` seals `.git/devmap/bases` read-only. Restore
		// owner write bits so t.TempDir cleanup succeeds cleanly.
		basesDir := filepath.Join(root, ".git", "devmap", "bases")
		bases, err := os.OpenRoot(basesDir)
		if err != nil {
			return
		}
		defer func() { _ = bases.Close() }()
		_ = fs.WalkDir(bases.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil //nolint:nilerr // best-effort permission restoration for temp dir cleanup
			}
			if d.IsDir() {
				_ = bases.Chmod(p, 0o700)
			} else {
				_ = bases.Chmod(p, 0o600)
			}
			return nil
		})
	})

	// Build index and manifest once for the fixture.
	buildOut := runLiveDevmapCLI(ctx, t, devmapBin, root, "--root", root, "build", "--manifest", "--json")
	if !json.Valid(buildOut) {
		t.Fatalf("devmap build --manifest --json returned invalid JSON: %s", buildOut)
	}
	return root
}

func TestLiveDevmapBuildManifestStatusAndStackedSeed(t *testing.T) {
	devmapBin := requireLiveDevmapBinary(t)
	root := initLiveDevmapFixture(t, devmapBin)
	ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer cancel()

	// Verify status through DevCouncil's Go client.
	client := devmap.New(devmapBin, root)
	status, err := client.Status(devmap.WithCall(ctx))
	if err != nil {
		t.Fatalf("client.Status failed: %v", err)
	}
	if status == nil || status.HostContractVersion <= 0 || !status.QueryReady || !status.IsFresh {
		t.Fatalf("unexpected status: %+v", status)
	}

	// Verify explicit manifest command writes valid repo_map.json and code_graph.json.
	outDir := t.TempDir()
	repoMapPath := filepath.Join(outDir, "repo_map.json")
	codeGraphPath := filepath.Join(outDir, "code_graph.json")
	manifestOut := runLiveDevmapCLI(ctx, t, devmapBin, root,
		"--root", root, "manifest",
		"--output", repoMapPath,
		"--graph-output", codeGraphPath,
		"--json",
	)
	if !json.Valid(manifestOut) {
		t.Fatalf("devmap manifest --json returned invalid JSON: %s", manifestOut)
	}
	graphBytes, err := os.ReadFile(codeGraphPath) //nolint:gosec // G304: path created inside t.TempDir
	if err != nil {
		t.Fatalf("read generated code_graph.json: %v", err)
	}
	var graphDoc map[string]any
	if err := json.Unmarshal(graphBytes, &graphDoc); err != nil {
		t.Fatalf("code_graph.json is invalid JSON: %v", err)
	}
	if _, ok := graphDoc["nodes"]; !ok {
		t.Fatalf("code_graph.json missing nodes field")
	}

	// Verify seed --stacked on a linked worktree.
	wtPath := filepath.Join(t.TempDir(), "wt-stacked")
	runLiveGit(ctx, t, root, "worktree", "add", "--detach", wtPath, "HEAD")
	t.Cleanup(func() {
		cmd := exec.CommandContext(context.Background(), "git", "worktree", "remove", "--force", wtPath) //nolint:gosec,contextcheck // cleanup after test context may be canceled
		cmd.Dir = root
		_ = cmd.Run()
	})
	seedOut := runLiveDevmapCLI(ctx, t, devmapBin, wtPath,
		"--root", wtPath, "seed", "--stacked", "--from", root, "--json",
	)
	if !json.Valid(seedOut) {
		t.Fatalf("devmap seed --stacked --json returned invalid JSON: %s", seedOut)
	}
	wtClient := devmap.New(devmapBin, wtPath)
	wtStatus, err := wtClient.Status(devmap.WithCall(ctx))
	if err != nil {
		t.Fatalf("seeded worktree status failed: %v", err)
	}
	if !wtStatus.IsFresh || !wtStatus.QueryReady {
		t.Fatalf("seeded worktree status not ready/fresh: %+v", wtStatus)
	}
}

func TestLiveDevmapCoreAndExtendedCodeQueries(t *testing.T) {
	devmapBin := requireLiveDevmapBinary(t)
	root := initLiveDevmapFixture(t, devmapBin)

	client := devmap.New(devmapBin, root)
	reg := &Registry{
		session: &Session{},
		deps:    Deps{Root: root, Map: client},
	}

	cases := []struct {
		name string
		args map[string]any
	}{
		// 5 core Advanced queries
		{"core_explore", map[string]any{"kind": "explore", "query": "ComputeAnswer", "depth": 2, "budget": 3000}},
		{"core_impact", map[string]any{"kind": "impact", "query": "ComputeBase", "depth": 2, "budget": 3000}},
		{"core_trace", map[string]any{"kind": "trace", "query": "ComputeAnswer", "to": "ComputeBase", "depth": 3, "budget": 3000}},
		{"core_affected", map[string]any{"kind": "affected", "targets": []string{"pkg/calc.go"}, "depth": 3, "budget": 3000}},
		{"core_ask_evidence", map[string]any{"kind": "ask_evidence", "query": "how does ComputeAnswer compute its value", "budget": 3000}},

		// 9 extended subcommands
		{"ext_blast", map[string]any{"kind": "blast", "since": "HEAD~1", "depth": 2}},
		{"ext_suspects", map[string]any{"kind": "suspects", "query": "ComputeAnswer", "since": "HEAD~1", "depth": 2}},
		{"ext_skeleton", map[string]any{"kind": "skeleton", "file": "pkg/calc.go", "budget": 2000}},
		{"ext_literals", map[string]any{"kind": "literals", "query": liveDevmapLiteralSentinel, "exact": true, "budget": 2000}},
		{"ext_doc_drift", map[string]any{"kind": "doc_drift", "targets": []string{"README.md"}, "budget": 2000}},
		{"ext_routes", map[string]any{"kind": "routes", "filter": "/api/v1"}},
		{"ext_api_impact", map[string]any{"kind": "api_impact", "route": "/api/v1/health"}},
		{"ext_cypher", map[string]any{"kind": "cypher", "query": "MATCH (a)-[:calls]->(b) RETURN a, b", "limit": 10}},
		{"ext_preview", map[string]any{
			"kind":           "preview",
			"file":           "pkg/calc.go",
			"content":        "package pkg\n\nconst SentinelLabel = \"" + liveDevmapLiteralSentinel + "\"\n\nfunc ComputeBase(x int) int { return x * 3 }\n\nfunc ComputeAnswer(x int) int { return ComputeBase(x) }\n",
			"budget":         2000,
			"min_confidence": 0.5,
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
			defer cancel()

			rawArgs, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatalf("marshal args: %v", err)
			}
			res := reg.codeQuery(ctx, tools.Call{
				Name:      "devcouncil_code",
				Arguments: rawArgs,
			})
			if res.IsError {
				t.Fatalf("devcouncil_code %s returned error: %s", tc.name, res.Text)
			}
			var envelope map[string]any
			if err := json.Unmarshal([]byte(res.Text), &envelope); err != nil {
				t.Fatalf("devcouncil_code %s returned invalid JSON: %v\n%s", tc.name, err, res.Text)
			}
			if _, ok := envelope["answer"]; !ok {
				t.Fatalf("devcouncil_code %s missing answer field: %s", tc.name, res.Text)
			}
		})
	}
}

func TestLiveDevmapWithholdGraphSourcesRedactsRestrictedResponses(t *testing.T) {
	devmapBin := requireLiveDevmapBinary(t)
	root := initLiveDevmapFixture(t, devmapBin)
	ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer cancel()

	client := devmap.New(devmapBin, root)
	refuseSecret := func(path string) string {
		if strings.HasSuffix(filepath.ToSlash(path), "pkg/secret_cfg.go") {
			return "policy.read.deny:secret_cfg"
		}
		return ""
	}

	// 1. Core explore on restricted symbol: raw devmap response contains the
	// secret source body, and withholdGraphSources must strip it.
	exploreRes, err := client.Advanced(devmap.WithCall(ctx), devmap.AdvancedQuery{
		Kind:   devmap.QueryExplore,
		Query:  "LoadSecretToken",
		Depth:  1,
		Budget: 3000,
	})
	if err != nil {
		t.Fatalf("explore LoadSecretToken failed: %v", err)
	}
	if !strings.Contains(string(exploreRes.Data), liveDevmapSecretToken) {
		t.Fatalf("expected raw explore JSON to contain secret source before redaction: %s", exploreRes.Data)
	}
	redacted, withheld, err := withholdGraphSources(exploreRes.Data, refuseSecret)
	if err != nil {
		t.Fatalf("withholdGraphSources(explore): %v", err)
	}
	if withheld.excerpts == 0 {
		t.Fatalf("expected withheld.excerpts > 0 for restricted explore response")
	}
	if strings.Contains(string(redacted), liveDevmapSecretToken) {
		t.Fatalf("withholdGraphSources leaked restricted token in explore response: %s", redacted)
	}
	if !strings.Contains(string(redacted), "policy.read.deny:secret_cfg") {
		t.Fatalf("withholdGraphSources did not record refusal rule in explore response: %s", redacted)
	}

	// 2. Extended literals on restricted token (queried by prefix so the full
	// secret only appears in the matched item's value field): withholdGraphSources
	// must strip the literal value from the restricted file.
	litArgs, _, err := extendedCodeArgs(root, codeQueryArgs{
		Kind:   "literals",
		Query:  "LIVE_CONTRACT_TOP_SECRET",
		Exact:  false,
		Budget: 2000,
	})
	if err != nil {
		t.Fatalf("extendedCodeArgs(literals): %v", err)
	}
	litRes, err := runExtendedCodeCLI(ctx, client, "literals", litArgs, "")
	if err != nil {
		t.Fatalf("runExtendedCodeCLI(literals): %v", err)
	}
	if !strings.Contains(string(litRes.Data), liveDevmapSecretToken) {
		t.Fatalf("expected raw literals JSON to contain secret value before redaction: %s", litRes.Data)
	}
	redactedLit, withheldLit, err := withholdGraphSources(litRes.Data, refuseSecret)
	if err != nil {
		t.Fatalf("withholdGraphSources(literals): %v", err)
	}
	if withheldLit.excerpts == 0 {
		t.Fatalf("expected withheld.excerpts > 0 for restricted literals response: %s", litRes.Data)
	}
	if strings.Contains(string(redactedLit), liveDevmapSecretToken) {
		t.Fatalf("withholdGraphSources leaked restricted token in literals response: %s", redactedLit)
	}
	if !strings.Contains(string(redactedLit), "policy.read.deny:secret_cfg") {
		t.Fatalf("withholdGraphSources did not record refusal rule in literals response: %s", redactedLit)
	}

	// 3. Allowed file source must pass through unredacted.
	allowedRes, err := client.Advanced(devmap.WithCall(ctx), devmap.AdvancedQuery{
		Kind:   devmap.QueryExplore,
		Query:  "ComputeAnswer",
		Depth:  1,
		Budget: 3000,
	})
	if err != nil {
		t.Fatalf("explore ComputeAnswer failed: %v", err)
	}
	kept, withheldAllowed, err := withholdGraphSources(allowedRes.Data, refuseSecret)
	if err != nil {
		t.Fatalf("withholdGraphSources(allowed): %v", err)
	}
	if withheldAllowed.excerpts != 0 {
		t.Fatalf("expected 0 withheld excerpts for allowed file, got %d", withheldAllowed.excerpts)
	}
	if !strings.Contains(string(kept), "ComputeBase") {
		t.Fatalf("allowed source unexpectedly stripped: %s", kept)
	}
}
