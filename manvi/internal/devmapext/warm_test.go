//go:build !windows

package devmapext

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// TestDevmapExtWarmMCPHelperProcess is invoked as a subprocess stand-in for
// the `devmap` binary by tests and benchmarks in this file.
func TestDevmapExtWarmMCPHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DEVMAPEXT_WARM_HELPER") != "1" {
		return
	}
	mode := os.Getenv("DEVMAPEXT_HELPER_MODE")
	countFile := os.Getenv("DEVMAPEXT_HELPER_COUNT_FILE")
	repoRoot := os.Getenv("DEVMAPEXT_HELPER_ROOT")

	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}

	record := func(tag string) {
		if countFile == "" {
			return
		}
		f, err := os.OpenFile(countFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304,G703 -- test helper log file
		if err == nil {
			_, _ = fmt.Fprintf(f, "%s\n", tag)
			_ = f.Close()
		}
	}

	isMCP := len(args) > 0 && args[len(args)-1] == "mcp"
	if !isMCP {
		// CLI invocation: devmap --json <subcmd> ...
		sub := ""
		if len(args) >= 2 && args[0] == "--json" {
			sub = args[1]
		} else if len(args) >= 1 {
			sub = args[0]
		}
		if sub == "status" {
			record("cli_status")
			_, _ = fmt.Fprintf(os.Stdout,
				`{"host_contract_version":%d,"schema_version":29,"expected_schema_version":29,`+
					`"schema_relation":"current","reader_ready":true,"query_ready":true,`+
					`"db_path":%q,"generation_id":3,"node_count":42,"edge_count":19,"is_fresh":true}`+"\n",
				devmap.HostContractVersion, filepath.Join(repoRoot, "index.db"))
			os.Exit(0)
		}
		if sub == "routes" && (mode == "strict-routes-cli" || mode == "no-mcp-strict-routes") {
			for _, a := range args {
				if a == "--budget" {
					_, _ = os.Stderr.WriteString("error: unexpected argument '--budget' found\n")
					os.Exit(2)
				}
			}
		}
		record("cli_query")
		_, _ = fmt.Fprintf(os.Stdout, `{"via":"cli","subcommand":%q}`+"\n", sub)
		os.Exit(0)
	}

	record("mcp")
	if mode == "no-mcp" || mode == "no-mcp-strict-routes" {
		_, _ = os.Stderr.WriteString("error: unrecognized subcommand 'mcp'\n")
		os.Exit(2)
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		b = append(b, '\n')
		writeMu.Lock()
		_, _ = os.Stdout.Write(b)
		writeMu.Unlock()
	}

	repoAttr := map[string]any{
		"root":  repoRoot,
		"store": filepath.Join(repoRoot, "index.db"),
	}

	for scanner.Scan() {
		var req map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			continue
		}
		method, _ := req["method"].(string)
		id, hasID := req["id"]
		if !hasID {
			continue
		}
		switch method {
		case "initialize":
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "devmap", "version": "0.1.0"},
				},
			})
		case "tools/call":
			params, _ := req["params"].(map[string]any)
			toolName, _ := params["name"].(string)
			toolArgs, _ := params["arguments"].(map[string]any)

			structured := map[string]any{
				"via":        "mcp",
				"tool":       toolName,
				"repository": repoAttr,
			}
			if mode == "oversized" {
				structured["blob"] = strings.Repeat("a", DefaultMaxOutputBytes+1024)
			} else if content, ok := toolArgs["content"].(string); ok && content != "" {
				structured["content_len"] = len(content)
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"structuredContent": structured,
					"content": []map[string]any{
						{"type": "text", "text": "{}"},
					},
				},
			})
		}
	}
	os.Exit(0)
}

func makeWarmHelperBinary(tb testing.TB, mode string) (binPath, rootDir, countFile string) {
	tb.Helper()
	exe, err := os.Executable()
	if err != nil {
		tb.Fatalf("os.Executable: %v", err)
	}
	rootDir = tb.TempDir()
	countFile = filepath.Join(rootDir, "spawns.log")
	binPath = filepath.Join(rootDir, "devmap")
	script := fmt.Sprintf(
		"#!/bin/sh\n"+
			"export GO_WANT_DEVMAPEXT_WARM_HELPER=1\n"+
			"export DEVMAPEXT_HELPER_MODE=%q\n"+
			"export DEVMAPEXT_HELPER_COUNT_FILE=%q\n"+
			"export DEVMAPEXT_HELPER_ROOT=%q\n"+
			"exec %q -test.run=^TestDevmapExtWarmMCPHelperProcess$ -- \"$@\"\n",
		mode, countFile, rootDir, exe,
	)
	if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		tb.Fatalf("write helper script: %v", err)
	}
	return binPath, rootDir, countFile
}

func readSpawnCounts(countFile string) map[string]int {
	counts := map[string]int{}
	raw, err := os.ReadFile(countFile) // #nosec G304 -- test log file
	if err != nil {
		return counts
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" {
			counts[line]++
		}
	}
	return counts
}

func TestRunRoutesAll9ExtendedKindsThroughWarmClient(t *testing.T) {
	bin, root, countFile := makeWarmHelperBinary(t, "")
	client := devmap.New(bin, root)
	client.EnableWarmMCP()
	t.Cleanup(func() { _ = client.Close() })

	cases := []struct {
		name     string
		query    Query
		wantTool string
	}{
		{"blast", Query{Kind: QueryBlast, Since: "HEAD~1", Depth: 2}, "devmap_blast"},
		{"suspects", Query{Kind: QuerySuspects, Query: "nil panic", Since: "HEAD~1", Depth: 2}, "devmap_suspects"},
		{"skeleton", Query{Kind: QuerySkeleton, File: "pkg/a.go", Budget: 2000}, "devmap_skeleton"},
		{"literals", Query{Kind: QueryLiterals, Query: "timeout", Exact: true, Budget: 2000}, "devmap_literals"},
		{"doc_drift", Query{Kind: QueryDocDrift, Targets: []string{"README.md"}, Budget: 2000}, "devmap_doc_drift"},
		{"routes", Query{Kind: QueryRoutes, Filter: "/v1", Budget: 2000}, "devmap_routes"},
		{"api_impact", Query{Kind: QueryAPIImpact, Route: "GET /v1/items"}, "devmap_api_impact"},
		{"cypher", Query{Kind: QueryCypher, Query: "MATCH (n) RETURN n", Limit: 10}, "devmap_cypher"},
		{"preview", Query{Kind: QueryPreview, File: "pkg/a.go", Content: "package pkg\n", Budget: 2000, MinConfidence: 0.7}, "devmap_preview"},
	}

	ctx := devmap.WithCall(context.Background())
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Run(ctx, client, tc.query)
			if err != nil {
				t.Fatalf("Run(%s): %v", tc.name, err)
			}
			if res.Index == nil || res.Index.GenerationID != 3 {
				t.Fatalf("Run(%s) index = %+v, want generation 3", tc.name, res.Index)
			}
			var got struct {
				Via        string `json:"via"`
				Tool       string `json:"tool"`
				ContentLen int    `json:"content_len"`
			}
			if err := json.Unmarshal(res.Data, &got); err != nil {
				t.Fatalf("unmarshal %s data: %v", tc.name, err)
			}
			if got.Via != "mcp" || got.Tool != tc.wantTool {
				t.Fatalf("Run(%s) got {via:%q tool:%q}, want {via:\"mcp\" tool:%q}", tc.name, got.Via, got.Tool, tc.wantTool)
			}
			if tc.query.Kind == QueryPreview && got.ContentLen != len(tc.query.Content) {
				t.Fatalf("preview content_len = %d, want %d", got.ContentLen, len(tc.query.Content))
			}
		})
	}

	counts := readSpawnCounts(countFile)
	if counts["mcp"] != 1 {
		t.Fatalf("mcp spawns = %d, want 1 persistent session", counts["mcp"])
	}
	if counts["cli_query"] != 0 {
		t.Fatalf("cli_query spawns = %d, want 0 (all 9 extended kinds should use warm MCP)", counts["cli_query"])
	}
}

func TestRunWarmClientFallsBackToCLIWhenMCPUnsupported(t *testing.T) {
	bin, root, countFile := makeWarmHelperBinary(t, "no-mcp")
	client := devmap.New(bin, root)
	client.EnableWarmMCP()
	t.Cleanup(func() { _ = client.Close() })

	res, err := Run(context.Background(), client, Query{Kind: QueryRoutes})
	if err != nil {
		t.Fatalf("Run with unsupported MCP failed: %v", err)
	}
	var got struct {
		Via        string `json:"via"`
		Subcommand string `json:"subcommand"`
	}
	if err := json.Unmarshal(res.Data, &got); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if got.Via != "cli" || got.Subcommand != "routes" {
		t.Fatalf("got %+v, want CLI fallback for routes", got)
	}
	counts := readSpawnCounts(countFile)
	if counts["cli_query"] != 1 {
		t.Fatalf("cli_query spawns = %d, want 1", counts["cli_query"])
	}
}

func TestRunWarmClientEnforcesOutputBound(t *testing.T) {
	bin, root, _ := makeWarmHelperBinary(t, "oversized")
	client := devmap.New(bin, root)
	client.EnableWarmMCP()
	t.Cleanup(func() { _ = client.Close() })

	_, err := Run(context.Background(), client, Query{Kind: QueryRoutes})
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("expected output exceeded error, got: %v", err)
	}
}

func TestRunRoutesFallsBackWhenCLIRoutesRejectsBudget(t *testing.T) {
	t.Run("cold_cli", func(t *testing.T) {
		bin, root, countFile := makeWarmHelperBinary(t, "strict-routes-cli")
		client := devmap.New(bin, root)

		res, err := Run(context.Background(), client, Query{Kind: QueryRoutes, Filter: "/v1"})
		if err != nil {
			t.Fatalf("Run(routes) failed on cold CLI: %v", err)
		}
		var got struct {
			Via        string `json:"via"`
			Subcommand string `json:"subcommand"`
		}
		if err := json.Unmarshal(res.Data, &got); err != nil {
			t.Fatalf("unmarshal data: %v", err)
		}
		if got.Via != "cli" || got.Subcommand != "routes" {
			t.Fatalf("got %+v, want CLI fallback for routes", got)
		}
		counts := readSpawnCounts(countFile)
		if counts["cli_query"] != 1 {
			t.Fatalf("cli_query spawns = %d, want 1", counts["cli_query"])
		}
	})

	t.Run("warm_mcp_unsupported", func(t *testing.T) {
		bin, root, countFile := makeWarmHelperBinary(t, "no-mcp-strict-routes")
		client := devmap.New(bin, root)
		client.EnableWarmMCP()
		t.Cleanup(func() { _ = client.Close() })

		res, err := Run(context.Background(), client, Query{Kind: QueryRoutes, Filter: "/v1"})
		if err != nil {
			t.Fatalf("Run(routes) failed on warm MCP fallback: %v", err)
		}
		var got struct {
			Via        string `json:"via"`
			Subcommand string `json:"subcommand"`
		}
		if err := json.Unmarshal(res.Data, &got); err != nil {
			t.Fatalf("unmarshal data: %v", err)
		}
		if got.Via != "cli" || got.Subcommand != "routes" {
			t.Fatalf("got %+v, want CLI fallback for routes", got)
		}
		counts := readSpawnCounts(countFile)
		if counts["cli_query"] != 1 {
			t.Fatalf("cli_query spawns = %d, want 1", counts["cli_query"])
		}
	})
}

// BenchmarkRunWarmVsCLI compares devmapext.Run over the existing warm
// devmap.Client MCP session against the cold CLI subprocess path.
func BenchmarkRunWarmVsCLI(b *testing.B) {
	q := Query{Kind: QuerySkeleton, File: "pkg/a.go", Budget: 2000}

	b.Run("CLI", func(b *testing.B) {
		bin, root, countFile := makeWarmHelperBinary(b, "")
		client := devmap.New(bin, root)
		ctx := devmap.WithCall(context.Background())

		// Warm up memoized status once outside the measured loop so the
		// comparison isolates the per-query execution path.
		if _, err := Run(ctx, client, q); err != nil {
			b.Fatalf("warmup Run failed: %v", err)
		}
		before := readSpawnCounts(countFile)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := Run(ctx, client, q); err != nil {
				b.Fatalf("Run failed: %v", err)
			}
		}
		b.StopTimer()

		after := readSpawnCounts(countFile)
		b.ReportMetric(float64(after["cli_query"]-before["cli_query"])/float64(b.N), "query-spawns/op")
		b.ReportMetric(float64(after["mcp"]), "mcp-spawns")
	})

	b.Run("Warm", func(b *testing.B) {
		bin, root, countFile := makeWarmHelperBinary(b, "")
		client := devmap.New(bin, root)
		client.EnableWarmMCP()
		b.Cleanup(func() { _ = client.Close() })
		ctx := devmap.WithCall(context.Background())

		// Warm up the persistent MCP session and memoized status once.
		if _, err := Run(ctx, client, q); err != nil {
			b.Fatalf("warmup Run failed: %v", err)
		}
		before := readSpawnCounts(countFile)

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := Run(ctx, client, q); err != nil {
				b.Fatalf("Run failed: %v", err)
			}
		}
		b.StopTimer()

		after := readSpawnCounts(countFile)
		b.ReportMetric(float64(after["cli_query"]-before["cli_query"])/float64(b.N), "query-spawns/op")
		b.ReportMetric(float64(after["mcp"]), "mcp-spawns")
	})
}
