package devcouncil

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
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
		"pkg/calc.rs": `pub fn compute_base(x: i32) -> i32 {
    x * 2
}
`,
		"pkg/secret_cfg.rs": `pub fn load_secret_token(secret_key: &str) -> &str {
    secret_key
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
		{"ext_skeleton", map[string]any{"kind": "skeleton", "file": "pkg/calc.rs", "budget": 2000}},
		{"ext_literals", map[string]any{"kind": "literals", "query": liveDevmapLiteralSentinel, "exact": true, "budget": 2000}},
		{"ext_doc_drift", map[string]any{"kind": "doc_drift", "targets": []string{"README.md"}, "budget": 2000}},
		{"ext_routes", map[string]any{"kind": "routes", "filter": "/api/v1"}},
		{"ext_api_impact", map[string]any{"kind": "api_impact", "route": "/api/v1/health"}},
		{"ext_cypher", map[string]any{"kind": "cypher", "query": "MATCH (a)-[:calls]->(b) RETURN a, b", "limit": 10}},
		{"ext_preview", map[string]any{
			"kind":           "preview",
			"file":           "pkg/calc.rs",
			"content":        "pub fn compute_base(x: i32, y: i32) -> i32 {\n    x * 3 + y\n}\n",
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
			switch tc.name {
			case "ext_skeleton":
				if partial, _ := envelope["answer_is_partial"].(bool); partial {
					t.Fatalf("allowed skeleton unexpectedly marked answer_is_partial=true: %s", res.Text)
				}
				ans, _ := envelope["answer"].(map[string]any)
				items, _ := ans["items"].([]any)
				if len(items) == 0 {
					t.Fatalf("expected non-empty skeleton items: %s", res.Text)
				}
				foundSig := false
				for _, rawItem := range items {
					item, _ := rawItem.(map[string]any)
					if item["file_path"] != "pkg/calc.rs" {
						t.Errorf("skeleton item missing local file_path=pkg/calc.rs: %v", item)
					}
					if _, hasWithheld := item["withheld"]; hasWithheld {
						t.Errorf("allowed skeleton item unexpectedly withheld: %v", item)
					}
					if sig, _ := item["signature"].(string); strings.Contains(sig, "pub fn compute_base(x: i32) -> i32") {
						foundSig = true
					}
				}
				if !foundSig {
					t.Fatalf("allowed skeleton missing intact compute_base signature: %s", res.Text)
				}
			case "ext_preview":
				if partial, _ := envelope["answer_is_partial"].(bool); partial {
					t.Fatalf("allowed preview unexpectedly marked answer_is_partial=true: %s", res.Text)
				}
				ans, _ := envelope["answer"].(map[string]any)
				symbols, _ := ans["symbols"].([]any)
				if len(symbols) == 0 {
					t.Fatalf("expected non-empty preview symbols: %s", res.Text)
				}
				foundWas := false
				for _, rawSym := range symbols {
					sym, _ := rawSym.(map[string]any)
					if sym["file_path"] != "pkg/calc.rs" {
						t.Errorf("preview symbol missing local file_path=pkg/calc.rs: %v", sym)
					}
					if _, hasWithheld := sym["withheld"]; hasWithheld {
						t.Errorf("allowed preview symbol unexpectedly withheld: %v", sym)
					}
					if was, _ := sym["was"].(string); strings.Contains(was, "pub fn compute_base(x: i32) -> i32") {
						foundWas = true
					}
				}
				if !foundWas {
					t.Fatalf("allowed preview missing intact `was` declaration: %s", res.Text)
				}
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
	reg := &Registry{
		session: &Session{},
		deps:    Deps{Root: root, Map: client},
	}
	keys := reg.graphKeyContract(ctx, client)
	if !slices.Contains(keys.sourceKeys, "was") {
		t.Fatalf("status-derived sourceKeys %v missing \"was\"", keys.sourceKeys)
	}
	if !slices.Contains(keys.pathKeys, "file_path") {
		t.Fatalf("status-derived pathKeys %v missing \"file_path\"", keys.pathKeys)
	}
	refuseSecret := func(path string) string {
		slashed := filepath.ToSlash(path)
		if strings.HasSuffix(slashed, "pkg/secret_cfg.go") || strings.HasSuffix(slashed, "pkg/secret_cfg.rs") {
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
	litQuery, err := extendedCodeQuery(codeQueryArgs{
		Kind:   "literals",
		Query:  "LIVE_CONTRACT_TOP_SECRET",
		Exact:  false,
		Budget: 2000,
	})
	if err != nil {
		t.Fatalf("extendedCodeQuery(literals): %v", err)
	}
	litRes, err := runExtendedCodeCLI(ctx, client, litQuery)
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

	// 4. Restricted skeleton: raw devmap response carries local file_path and
	// signature, and status-derived key gating strips signature.
	skelQuery, err := extendedCodeQuery(codeQueryArgs{
		Kind:   "skeleton",
		File:   "pkg/secret_cfg.rs",
		Budget: 2000,
	})
	if err != nil {
		t.Fatalf("extendedCodeQuery(skeleton): %v", err)
	}
	skelRes, err := runExtendedCodeCLI(ctx, client, skelQuery)
	if err != nil {
		t.Fatalf("runExtendedCodeCLI(skeleton): %v", err)
	}
	if !strings.Contains(string(skelRes.Data), "pub fn load_secret_token(secret_key: &str) -> &str") {
		t.Fatalf("expected raw skeleton JSON to contain signature before redaction: %s", skelRes.Data)
	}
	redactedSkel, withheldSkel, err := withholdGraphSourcesWithKeys(skelRes.Data, refuseSecret, keys)
	if err != nil {
		t.Fatalf("withholdGraphSourcesWithKeys(skeleton): %v", err)
	}
	if withheldSkel.excerpts == 0 {
		t.Fatalf("expected withheldSkel.excerpts > 0 for restricted skeleton: %s", skelRes.Data)
	}
	if strings.Contains(string(redactedSkel), "pub fn load_secret_token(secret_key: &str) -> &str") {
		t.Fatalf("restricted skeleton signature leaked: %s", redactedSkel)
	}
	if !strings.Contains(string(redactedSkel), "policy.read.deny:secret_cfg") {
		t.Fatalf("restricted skeleton missing refusal rule: %s", redactedSkel)
	}

	// 5. Restricted preview: raw devmap response carries local file_path and
	// on-disk `was`, and status-derived key gating strips `was`.
	prevQuery, err := extendedCodeQuery(codeQueryArgs{
		Kind:    "preview",
		File:    "pkg/secret_cfg.rs",
		Content: "pub fn load_secret_token(renamed: &str, extra: usize) -> &str {\n    renamed\n}\n",
		Budget:  2000,
	})
	if err != nil {
		t.Fatalf("extendedCodeQuery(preview): %v", err)
	}
	prevRes, err := runExtendedCodeCLI(ctx, client, prevQuery)
	if err != nil {
		t.Fatalf("runExtendedCodeCLI(preview): %v", err)
	}
	if !strings.Contains(string(prevRes.Data), "pub fn load_secret_token(secret_key: &str) -> &str") {
		t.Fatalf("expected raw preview JSON to contain on-disk `was` before redaction: %s", prevRes.Data)
	}
	redactedPrev, withheldPrev, err := withholdGraphSourcesWithKeys(prevRes.Data, refuseSecret, keys)
	if err != nil {
		t.Fatalf("withholdGraphSourcesWithKeys(preview): %v", err)
	}
	if withheldPrev.excerpts == 0 {
		t.Fatalf("expected withheldPrev.excerpts > 0 for restricted preview: %s", prevRes.Data)
	}
	if strings.Contains(string(redactedPrev), "pub fn load_secret_token(secret_key: &str) -> &str") {
		t.Fatalf("restricted preview `was` leaked: %s", redactedPrev)
	}
	if !strings.Contains(string(redactedPrev), "policy.read.deny:secret_cfg") {
		t.Fatalf("restricted preview missing refusal rule: %s", redactedPrev)
	}

	// 6. Secret-path pre-check in codeQuery refuses skeleton and preview before
	// invoking devmap.
	for _, args := range []map[string]any{
		{"kind": "skeleton", "file": ".env"},
		{"kind": "preview", "file": ".env", "content": "SECRET=1\n"},
	} {
		rawArgs, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		res := reg.codeQuery(ctx, tools.Call{Name: "devcouncil_code_extended", Arguments: rawArgs})
		if !res.IsError || !res.Blocked || res.Rule != "path.secret_read" {
			t.Fatalf("expected blocked secret refusal for %v, got %+v", args, res)
		}
	}
}
