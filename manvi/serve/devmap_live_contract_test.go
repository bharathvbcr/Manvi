package serve

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

const (
	serveLiveDevmapTimeout = 30 * time.Second
	serveLiveSentinel      = "manvi-serve-live-contract-sentinel"
)

func requireServeLiveDevmapBinary(t *testing.T) string {
	t.Helper()
	if envBin := strings.TrimSpace(os.Getenv("MANVI_MAP_BINARY")); envBin != "" {
		info, err := os.Stat(envBin)
		if err != nil || info.IsDir() {
			t.Fatalf("MANVI_MAP_BINARY=%q is not an executable file: %v", envBin, err)
		}
		return envBin
	}
	wd, err := os.Getwd()
	if err == nil {
		// manvi/serve -> ../.. -> Manvi root -> ../DevCouncil
		manviRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
		for _, c := range []string{
			filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "debug", "devmap"),
			filepath.Join(manviRoot, "..", "DevCouncil", "rust", "target", "release", "devmap"),
		} {
			if info, statErr := os.Stat(c); statErr == nil && !info.IsDir() {
				return c
			}
		}
	}
	if p, err := exec.LookPath("devmap"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		t.Skip("devmap binary is not built on Windows CI")
	}
	t.Skip("pinned devmap binary not available on host; set MANVI_MAP_BINARY or build ../DevCouncil/rust")
	return ""
}

func runServeLiveCmd(ctx context.Context, t *testing.T, dir, name string, args ...string) []byte {
	t.Helper()
	runCtx, cancel := context.WithTimeout(ctx, serveLiveDevmapTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, name, args...) //nolint:gosec // G204: fixed git/devmap command in isolated test fixture
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s failed: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return out
}

func initServeLiveDevmapFixture(t *testing.T, devmapBin string) string {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()

	writeFile := func(rel, body string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	runServeLiveCmd(ctx, t, root, "git", "init", "-q")
	runServeLiveCmd(ctx, t, root, "git", "config", "user.email", "test@example.com")
	runServeLiveCmd(ctx, t, root, "git", "config", "user.name", "Test")

	writeFile("go.mod", "module example.com/servelivefixture\n\ngo 1.24\n")
	writeFile("pkg/service.go", `package pkg

import "net/http"

const ServiceBanner = "`+serveLiveSentinel+`"

func LeafCalc(n int) int {
	return n + 1
}

func EntryCalc(n int) int {
	return LeafCalc(n)
}

func StatusHandler(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(ServiceBanner))
}

func MountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/status", StatusHandler)
}
`)
	writeFile("pkg/service_test.go", `package pkg

import "testing"

func TestEntryCalc(t *testing.T) {
	if got := EntryCalc(41); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
`)
	writeFile("README.md", "# Serve Fixture\n\nUses `EntryCalc` and `MissingLegacySymbol`.\n")

	runServeLiveCmd(ctx, t, root, "git", "add", ".")
	runServeLiveCmd(ctx, t, root, "git", "commit", "-q", "-m", "initial fixture")

	writeFile("pkg/service.go", `package pkg

import "net/http"

const ServiceBanner = "`+serveLiveSentinel+`"

func LeafCalc(n int) int {
	return n + 1
}

func EntryCalc(n int) int {
	res := LeafCalc(n)
	return res
}

func StatusHandler(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(ServiceBanner))
}

func MountRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/status", StatusHandler)
}
`)
	runServeLiveCmd(ctx, t, root, "git", "add", "pkg/service.go")
	runServeLiveCmd(ctx, t, root, "git", "commit", "-q", "-m", "update EntryCalc")

	buildOut := runServeLiveCmd(ctx, t, root, devmapBin, "--root", root, "build", "--manifest", "--json")
	if !json.Valid(buildOut) {
		t.Fatalf("devmap build --manifest --json returned invalid JSON: %s", buildOut)
	}
	return root
}

func TestServeLiveDevmapPoolCoreAndExtendedQueries(t *testing.T) {
	devmapBin := requireServeLiveDevmapBinary(t)
	root := initServeLiveDevmapFixture(t, devmapBin)

	pool := NewWarmDevmapPool(devmapBin)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Errorf("WarmDevmapPool.Close: %v", err)
		}
	})
	pooled := pool.ForRoot(root)

	t.Run("status", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), serveLiveDevmapTimeout)
		defer cancel()
		st, err := pooled.Status(ctx)
		if err != nil {
			t.Fatalf("pooled.Status failed: %v", err)
		}
		if st == nil || st.GenerationID <= 0 || !st.IsFresh || st.DBPath == "" {
			t.Fatalf("unexpected pooled status: %+v", st)
		}
	})

	coreCases := []struct {
		name  string
		query mapclient.AdvancedQuery
	}{
		{"core_explore", mapclient.AdvancedQuery{Kind: mapclient.QueryExplore, Query: "EntryCalc", Depth: 2, Budget: 3000}},
		{"core_impact", mapclient.AdvancedQuery{Kind: mapclient.QueryImpact, Query: "LeafCalc", Depth: 2, Budget: 3000}},
		{"core_trace", mapclient.AdvancedQuery{Kind: mapclient.QueryTrace, Query: "EntryCalc", To: "LeafCalc", Depth: 3, Budget: 3000}},
		{"core_affected", mapclient.AdvancedQuery{Kind: mapclient.QueryAffected, Targets: []string{"pkg/service.go"}, Depth: 3, Budget: 3000}},
		{"core_ask_evidence", mapclient.AdvancedQuery{Kind: mapclient.QueryAskEvidence, Query: "how does EntryCalc work", Budget: 3000}},
	}
	for _, tc := range coreCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), serveLiveDevmapTimeout)
			defer cancel()
			res, err := pooled.Advanced(ctx, tc.query)
			if err != nil {
				t.Fatalf("pooled.Advanced(%s) failed: %v", tc.name, err)
			}
			if err := validateExtendedDevmapResult(res); err != nil {
				t.Fatalf("pooled.Advanced(%s) invalid result: %v", tc.name, err)
			}
		})
	}

	extendedCases := []struct {
		name  string
		query ExtendedDevmapQuery
	}{
		{"ext_blast", ExtendedDevmapQuery{Kind: QueryBlast, Since: "HEAD~1", Depth: 2}},
		{"ext_suspects", ExtendedDevmapQuery{Kind: QuerySuspects, Query: "EntryCalc", Since: "HEAD~1", Depth: 2}},
		{"ext_skeleton", ExtendedDevmapQuery{Kind: QuerySkeleton, File: "pkg/service.go", Budget: 2000}},
		{"ext_literals", ExtendedDevmapQuery{Kind: QueryLiterals, Query: serveLiveSentinel, Exact: true, Budget: 2000}},
		{"ext_doc_drift", ExtendedDevmapQuery{Kind: QueryDocDrift, Targets: []string{"README.md"}, Budget: 2000}},
		{"ext_routes", ExtendedDevmapQuery{Kind: QueryRoutes, Filter: "/api/v1"}},
		{"ext_api_impact", ExtendedDevmapQuery{Kind: QueryAPIImpact, Route: "/api/v1/status"}},
		{"ext_cypher", ExtendedDevmapQuery{Kind: QueryCypher, Query: "MATCH (a)-[:calls]->(b) RETURN a, b", Limit: 10}},
		{"ext_preview", ExtendedDevmapQuery{
			Kind:          QueryPreview,
			File:          "pkg/service.go",
			Content:       "package pkg\n\nconst ServiceBanner = \"" + serveLiveSentinel + "\"\n\nfunc LeafCalc(n int) int { return n + 2 }\n\nfunc EntryCalc(n int) int { return LeafCalc(n) }\n",
			Budget:        2000,
			MinConfidence: 0.5,
		}},
	}
	for _, tc := range extendedCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), serveLiveDevmapTimeout)
			defer cancel()
			res, err := pooled.ExtendedQuery(ctx, tc.query)
			if err != nil {
				t.Fatalf("pooled.ExtendedQuery(%s) failed: %v", tc.name, err)
			}
			if err := validateExtendedDevmapResult(res); err != nil {
				t.Fatalf("pooled.ExtendedQuery(%s) invalid result: %v", tc.name, err)
			}
		})
	}
}
