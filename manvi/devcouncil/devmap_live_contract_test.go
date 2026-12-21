package devcouncil

import (
	"context"
	"encoding/json"
	"fmt"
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
	// The fixture's own identity, as initCommittedGitRepo sets for the first
	// commit: a runner with no global user.name/user.email refuses the commit.
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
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

var TotalCalls int

func RecordCall() {
	TotalCalls++
}

func ComputeBase(x int) int {
	return x * 2
}

func ComputeAnswer(x int) int {
	RecordCall()
	return ComputeBase(x) + TotalCalls*0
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
		"pkg/lib.rs": `pub fn compute_base(x: i32) -> i32 {
    x * 2
}

pub fn compute_answer(x: i32) -> i32 {
    compute_base(x)
}
`,
		"pkg/secret_cfg.rs": `pub fn load_secret_token(secret_key_id: &str) -> &'static str {
    let _ = secret_key_id;
    "` + liveDevmapSecretToken + `"
}
`,
		"README.md": "# Live Fixture\n\nCalls `ComputeAnswer` and `DeprecatedRemovedHelper`.\n",
	})

	// Second commit so `blast --since HEAD~1` and `suspects --since HEAD~1`
	// exercise a real commit diff while retaining TotalCalls and RecordCall for
	// live `access` and `writers` assertions.
	writeLiveFixtureFile(t, root, "pkg/calc.go", `package pkg

const SentinelLabel = "`+liveDevmapLiteralSentinel+`"

var TotalCalls int

func RecordCall() {
	TotalCalls++
}

func ComputeBase(x int) int {
	return x * 2
}

func ComputeAnswer(x int) int {
	RecordCall()
	base := ComputeBase(x)
	return base + TotalCalls*0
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
	if status == nil || status.HostContractVersion != devmap.HostContractVersion || !status.QueryReady || !status.IsFresh {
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

	// Self-describing per-item file_path fields on skeleton/preview items landed
	// alongside the additive status key-contract fields (content_bearing_keys /
	// path_keys). Gate those per-item assertions on status publication so this
	// suite passes against both the currently pinned devmap binary and the
	// updated DevCouncil binary.
	statusCtx, statusCancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
	defer statusCancel()
	statusRaw := runLiveDevmapCLI(statusCtx, t, devmapBin, root, "--json", "status")
	var statusContract struct {
		HostContractVersion int      `json:"host_contract_version"`
		ContentBearingKeys  []string `json:"content_bearing_keys"`
		PathKeys            []string `json:"path_keys"`
	}
	if err := json.Unmarshal(statusRaw, &statusContract); err != nil {
		t.Fatalf("unmarshal devmap status: %v\n%s", err, statusRaw)
	}
	hasSelfDescribingItems := len(statusContract.ContentBearingKeys) > 0 && len(statusContract.PathKeys) > 0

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

		// All extended subcommands advertised by devcouncil_code_extended
		{"ext_blast", map[string]any{"kind": "blast", "since": "HEAD~1", "depth": 2}},
		{"ext_suspects", map[string]any{"kind": "suspects", "query": "ComputeAnswer", "since": "HEAD~1", "depth": 2}},
		{"ext_skeleton", map[string]any{"kind": "skeleton", "file": "pkg/lib.rs", "budget": 2000}},
		{"ext_literals", map[string]any{"kind": "literals", "query": liveDevmapLiteralSentinel, "exact": true, "budget": 2000}},
		{"ext_doc_drift", map[string]any{"kind": "doc_drift", "targets": []string{"README.md"}, "budget": 2000}},
		{"ext_routes", map[string]any{"kind": "routes", "filter": "/api/v1"}},
		{"ext_api_impact", map[string]any{"kind": "api_impact", "route": "/api/v1/health"}},
		{"ext_cypher", map[string]any{"kind": "cypher", "query": "MATCH (a)-[:calls]->(b) RETURN a, b", "limit": 10}},
		{"ext_preview", map[string]any{
			"kind":           "preview",
			"file":           "pkg/lib.rs",
			"content":        "pub fn compute_base(x: i64) -> i64 {\n    x * 3\n}\n\npub fn compute_answer(x: i32) -> i32 {\n    compute_base(x as i64) as i32\n}\n",
			"budget":         2000,
			"min_confidence": 0.5,
		}},
		{"ext_access", map[string]any{"kind": "access", "query": "TotalCalls", "depth": 2, "budget": 2000, "limit": 50}},
		{"ext_writers", map[string]any{"kind": "writers", "query": "TotalCalls", "depth": 2, "budget": 2000, "limit": 50}},
		{"ext_clones", map[string]any{"kind": "clones", "budget": 2000}},
		{"ext_repo_map", map[string]any{"kind": "repo_map", "budget": 2000}},
		{"ext_dead", map[string]any{"kind": "dead"}},
	}

	// Assert schema enum parity: every kind advertised by devcouncil_code_extended's
	// JSON schema must be exercised live above.
	var extSchema struct {
		Properties struct {
			Kind struct {
				Enum []string `json:"enum"`
			} `json:"kind"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(reg.codeExtendedTool().Schema.InputSchema, &extSchema); err != nil {
		t.Fatalf("unmarshal devcouncil_code_extended schema: %v", err)
	}
	if len(extSchema.Properties.Kind.Enum) == 0 {
		t.Fatal("devcouncil_code_extended schema declares no kind enum values")
	}
	testedKinds := make(map[string]bool, len(cases))
	for _, tc := range cases {
		if k, ok := tc.args["kind"].(string); ok {
			testedKinds[k] = true
		}
	}
	for _, enumKind := range extSchema.Properties.Kind.Enum {
		if !testedKinds[enumKind] {
			t.Fatalf("devcouncil_code_extended schema kind %q is not exercised by TestLiveDevmapCoreAndExtendedCodeQueries", enumKind)
		}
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
			// kind=dead is answered by codeDeadFor rather than devmap's
			// AdvancedResult envelope, returning {candidates, count, guidance}.
			if tc.name == "ext_dead" {
				if _, ok := envelope["candidates"]; !ok {
					t.Fatalf("devcouncil_code %s missing candidates field: %s", tc.name, res.Text)
				}
				if _, ok := envelope["count"]; !ok {
					t.Fatalf("devcouncil_code %s missing count field: %s", tc.name, res.Text)
				}
				if guidance, _ := envelope["guidance"].(string); strings.TrimSpace(guidance) == "" {
					t.Fatalf("devcouncil_code %s missing guidance field: %s", tc.name, res.Text)
				}
				return
			}
			answer, ok := envelope["answer"]
			if !ok {
				t.Fatalf("devcouncil_code %s missing answer field: %s", tc.name, res.Text)
			}
			switch tc.name {
			case "ext_skeleton":
				if partial, _ := envelope["answer_is_partial"].(bool); partial {
					t.Fatalf("allowed skeleton unexpectedly marked partial: %s", res.Text)
				}
				if len(res.Degraded) != 0 {
					t.Fatalf("allowed skeleton unexpectedly degraded: %v", res.Degraded)
				}
				ansMap, _ := answer.(map[string]any)
				if ansMap["file"] != "pkg/lib.rs" {
					t.Fatalf("skeleton answer.file = %v, want pkg/lib.rs", ansMap["file"])
				}
				items, _ := ansMap["items"].([]any)
				if len(items) == 0 {
					t.Fatalf("skeleton returned no items: %s", res.Text)
				}
				var foundComputeBase, foundComputeAnswer bool
				for _, rawItem := range items {
					item, _ := rawItem.(map[string]any)
					if hasSelfDescribingItems && item["file_path"] != "pkg/lib.rs" {
						t.Errorf("skeleton item missing local file_path=pkg/lib.rs: %v", item)
					}
					if _, hasWithheld := item["withheld"]; hasWithheld {
						t.Fatalf("allowed skeleton item unexpectedly withheld: %v", item)
					}
					sig, _ := item["signature"].(string)
					if strings.Contains(sig, "pub fn compute_base(x: i32) -> i32") {
						foundComputeBase = true
					}
					if strings.Contains(sig, "pub fn compute_answer(x: i32) -> i32") {
						foundComputeAnswer = true
					}
				}
				if !foundComputeBase || !foundComputeAnswer {
					t.Fatalf("allowed skeleton missing intact signatures: %s", res.Text)
				}
			case "ext_preview":
				if partial, _ := envelope["answer_is_partial"].(bool); partial {
					t.Fatalf("allowed preview unexpectedly marked partial: %s", res.Text)
				}
				if len(res.Degraded) != 0 {
					t.Fatalf("allowed preview unexpectedly degraded: %v", res.Degraded)
				}
				ansMap, _ := answer.(map[string]any)
				if ansMap["file_path"] != "pkg/lib.rs" {
					t.Fatalf("preview answer.file_path = %v, want pkg/lib.rs", ansMap["file_path"])
				}
				syms, _ := ansMap["symbols"].([]any)
				if len(syms) == 0 {
					t.Fatalf("preview returned no symbols: %s", res.Text)
				}
				var foundComputeBase bool
				for _, rawSym := range syms {
					sym, _ := rawSym.(map[string]any)
					if hasSelfDescribingItems && sym["file_path"] != "pkg/lib.rs" {
						t.Errorf("preview symbol missing local file_path=pkg/lib.rs: %v", sym)
					}
					if _, hasWithheld := sym["withheld"]; hasWithheld {
						t.Fatalf("allowed preview symbol unexpectedly withheld: %v", sym)
					}
					if sym["symbol_name"] == "compute_base" {
						was, _ := sym["was"].(string)
						if !strings.Contains(was, "pub fn compute_base(x: i32) -> i32") {
							t.Fatalf("allowed preview missing intact was declaration: %v", sym)
						}
						foundComputeBase = true
					}
				}
				if !foundComputeBase {
					t.Fatalf("allowed preview missing compute_base symbol: %s", res.Text)
				}
			case "ext_access", "ext_writers":
				ansMap, ok := answer.(map[string]any)
				if !ok {
					t.Fatalf("%s answer is not a JSON object: %s", tc.name, res.Text)
				}
				for _, field := range []string{"writers", "shown", "total", "hidden", "truncated", "walk_incomplete", "unrecorded_sites"} {
					if _, exists := ansMap[field]; !exists {
						t.Errorf("%s answer missing required field %q: %s", tc.name, field, res.Text)
					}
				}
				// Hydrated access/writers reports (DevCouncil PR #773+) honestly count
				// transitive non-access call edges as unrecorded_sites, which Manvi's
				// completeness envelope surfaces as a single "<N> unrecorded site(s) in
				// code graph" degradation. Still fail closed on any other degradation
				// (such as a binary fallback).
				unrecordedCount, _ := ansMap["unrecorded_sites"].(float64)
				if unrecordedCount > 0 {
					wantDegraded := []string{fmt.Sprintf("%d unrecorded site(s) in code graph", int(unrecordedCount))}
					if !slices.Equal(res.Degraded, wantDegraded) {
						t.Fatalf("%s degraded = %v, want %v\n%s", tc.name, res.Degraded, wantDegraded, res.Text)
					}
				} else if len(res.Degraded) != 0 {
					t.Fatalf("%s unexpectedly degraded (fallback?): %v\n%s", tc.name, res.Degraded, res.Text)
				}
				if statusContract.HostContractVersion >= 3 {
					switch ansMap["walk_incomplete"].(type) {
					case nil, string:
					default:
						t.Errorf("%s walk_incomplete has type %T, want string or null under host contract v3: %s", tc.name, ansMap["walk_incomplete"], res.Text)
					}
					for _, absent := range []string{"items", "walk_incomplete_reason"} {
						if _, exists := ansMap[absent]; exists {
							t.Errorf("%s answer must not carry removed field %q under host contract v3: %s", tc.name, absent, res.Text)
						}
					}
				}
				if tc.name == "ext_access" {
					for _, field := range []string{"reads", "writes"} {
						if _, exists := ansMap[field]; !exists {
							t.Errorf("%s answer missing required field %q: %s", tc.name, field, res.Text)
						}
					}
				}
				writers, ok := ansMap["writers"].([]any)
				if !ok || len(writers) == 0 {
					t.Fatalf("%s returned no writers for TotalCalls (fixture missing?): %s", tc.name, res.Text)
				}
				var foundRecordCall bool
				for i, rawWriter := range writers {
					w, _ := rawWriter.(map[string]any)
					fp, _ := w["file_path"].(string)
					if fp == "" {
						t.Errorf("%s writers[%d] missing file_path: %v", tc.name, i, w)
					}
					if name, _ := w["symbol"].(string); name == "RecordCall" || strings.HasSuffix(name, "::RecordCall") || strings.HasSuffix(name, ".RecordCall") {
						foundRecordCall = true
						if fp != "pkg/calc.go" {
							t.Errorf("%s RecordCall writer file_path = %q, want pkg/calc.go", tc.name, fp)
						}
					}
				}
				if !foundRecordCall {
					t.Errorf("%s writers did not include expected RecordCall writer: %s", tc.name, res.Text)
				}
			case "ext_clones":
				if len(res.Degraded) != 0 {
					t.Fatalf("ext_clones unexpectedly degraded (fallback?): %v\n%s", res.Degraded, res.Text)
				}
				ansMap, ok := answer.(map[string]any)
				if !ok {
					t.Fatalf("ext_clones answer is not a JSON object: %s", res.Text)
				}
				if unavailable, _ := ansMap["unavailable"].(bool); unavailable {
					t.Fatalf("ext_clones returned unavailable fallback: %s", res.Text)
				}
			}
		})
	}

	// Restricted file-targeted extended commands (skeleton and preview) must be
	// refused by codeQuery's read gate before invoking devmap.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"ext_skeleton_secret_refused", map[string]any{"kind": "skeleton", "file": ".env", "budget": 2000}},
		{"ext_preview_secret_refused", map[string]any{"kind": "preview", "file": ".env", "content": "KEY=val\n", "budget": 2000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), liveDevmapTestTimeout)
			defer cancel()
			rawArgs, err := json.Marshal(tc.args)
			if err != nil {
				t.Fatalf("marshal args: %v", err)
			}
			res := reg.codeQuery(ctx, tools.Call{
				Name:      "devcouncil_code_extended",
				Arguments: rawArgs,
			})
			if !res.IsError || !res.Blocked || res.Rule != "path.secret_read" {
				t.Fatalf("expected %s to be refused by read gate with path.secret_read, got %+v", tc.name, res)
			}
			if !strings.Contains(res.Text, "withheld") {
				t.Fatalf("expected refusal reason in error text, got: %s", res.Text)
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
		slash := filepath.ToSlash(path)
		if strings.HasSuffix(slash, "pkg/secret_cfg.go") || strings.HasSuffix(slash, "pkg/secret_cfg.rs") {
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

	// 3. Extended skeleton on restricted file: withholdGraphSources must inherit
	// top-level file path and strip every signature with the refusal rule.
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
	if !strings.Contains(string(skelRes.Data), "secret_key_id") {
		t.Fatalf("expected raw skeleton JSON to contain signature before redaction: %s", skelRes.Data)
	}
	redactedSkel, withheldSkel, err := withholdGraphSourcesWithKeys(skelRes.Data, refuseSecret, keys)
	if err != nil {
		t.Fatalf("withholdGraphSourcesWithKeys(skeleton): %v", err)
	}
	if withheldSkel.excerpts == 0 {
		t.Fatalf("expected withheld.excerpts > 0 for restricted skeleton response: %s", skelRes.Data)
	}
	if strings.Contains(string(redactedSkel), "secret_key_id") {
		t.Fatalf("withholdGraphSources leaked restricted signature in skeleton response: %s", redactedSkel)
	}
	if !strings.Contains(string(redactedSkel), "policy.read.deny:secret_cfg") {
		t.Fatalf("withholdGraphSources did not record refusal rule in skeleton response: %s", redactedSkel)
	}

	// 4. Extended preview on restricted file: withholdGraphSources must inherit
	// top-level file_path and strip on-disk `was` declarations with the refusal rule.
	prevQuery, err := extendedCodeQuery(codeQueryArgs{
		Kind:    "preview",
		File:    "pkg/secret_cfg.rs",
		Content: "pub fn load_secret_token(updated: i32) -> &'static str {\n    let _ = updated;\n    \"candidate\"\n}\n",
		Budget:  2000,
	})
	if err != nil {
		t.Fatalf("extendedCodeQuery(preview): %v", err)
	}
	prevRes, err := runExtendedCodeCLI(ctx, client, prevQuery)
	if err != nil {
		t.Fatalf("runExtendedCodeCLI(preview): %v", err)
	}
	if !strings.Contains(string(prevRes.Data), "secret_key_id") {
		t.Fatalf("expected raw preview JSON to contain on-disk `was` before redaction: %s", prevRes.Data)
	}
	redactedPrev, withheldPrev, err := withholdGraphSourcesWithKeys(prevRes.Data, refuseSecret, keys)
	if err != nil {
		t.Fatalf("withholdGraphSourcesWithKeys(preview): %v", err)
	}
	if withheldPrev.excerpts == 0 {
		t.Fatalf("expected withheld.excerpts > 0 for restricted preview response: %s", prevRes.Data)
	}
	if strings.Contains(string(redactedPrev), "secret_key_id") {
		t.Fatalf("withholdGraphSources leaked restricted `was` in preview response: %s", redactedPrev)
	}
	if !strings.Contains(string(redactedPrev), "policy.read.deny:secret_cfg") {
		t.Fatalf("withholdGraphSources did not record refusal rule in preview response: %s", redactedPrev)
	}

	// 5. Allowed file explore and skeleton must pass through unredacted.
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

	allowedSkelQuery, err := extendedCodeQuery(codeQueryArgs{
		Kind:   "skeleton",
		File:   "pkg/lib.rs",
		Budget: 2000,
	})
	if err != nil {
		t.Fatalf("extendedCodeQuery(allowed skeleton): %v", err)
	}
	allowedSkelRes, err := runExtendedCodeCLI(ctx, client, allowedSkelQuery)
	if err != nil {
		t.Fatalf("runExtendedCodeCLI(allowed skeleton): %v", err)
	}
	keptSkel, withheldAllowedSkel, err := withholdGraphSourcesWithKeys(allowedSkelRes.Data, refuseSecret, keys)
	if err != nil {
		t.Fatalf("withholdGraphSourcesWithKeys(allowed skeleton): %v", err)
	}
	if withheldAllowedSkel.excerpts != 0 {
		t.Fatalf("expected 0 withheld excerpts for allowed skeleton, got %d: %s", withheldAllowedSkel.excerpts, keptSkel)
	}
	if !strings.Contains(string(keptSkel), "pub fn compute_base(x: i32) -> i32") {
		t.Fatalf("allowed skeleton signature unexpectedly stripped: %s", keptSkel)
	}
	if strings.Contains(string(keptSkel), `"withheld"`) {
		t.Fatalf("allowed skeleton unexpectedly marked withheld: %s", keptSkel)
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
