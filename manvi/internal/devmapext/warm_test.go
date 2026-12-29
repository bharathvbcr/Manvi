//go:build !windows

package devmapext

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	statusFixtureFile := os.Getenv("DEVMAPEXT_HELPER_STATUS_FILE")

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

	dbPath := filepath.Join(repoRoot, "index.db")
	repoAttr := map[string]any{
		"root":  repoRoot,
		"store": dbPath,
	}
	parityPayload := func(kind string) map[string]any {
		switch kind {
		case "access":
			return map[string]any{
				"symbol":           "pkg/a.go::Counter",
				"reads":            []map[string]any{{"file_path": "pkg/r.go", "line": 12}},
				"writes":           []map[string]any{{"file_path": "pkg/w.go", "line": 24}},
				"truncated":        false,
				"walk_incomplete":  nil,
				"unrecorded_sites": 0,
				"repository":       repoAttr,
			}
		case "writers":
			return map[string]any{
				"symbol":           "pkg/a.go::Counter",
				"writers":          []map[string]any{{"file_path": "pkg/w.go", "line": 24}},
				"writer_count":     1,
				"total":            1,
				"shown":            1,
				"hidden":           0,
				"truncated":        false,
				"walk_incomplete":  nil,
				"unrecorded_sites": 0,
				"repository":       repoAttr,
			}
		case "clones":
			return map[string]any{
				"groups": map[string]any{
					"items":       []map[string]any{{"hash": "abc123", "members": []string{"pkg/a.go::Foo", "pkg/b.go::Bar"}}},
					"shown":       1,
					"total":       1,
					"hidden":      0,
					"truncated":   false,
					"tokens_used": 42,
					"resolution":  "Available",
				},
				"repository": repoAttr,
			}
		case "repo-map", "repo_map":
			return map[string]any{
				"entries":          []map[string]any{{"path": "pkg/a.go", "symbol": "Counter", "rank": 0.91}},
				"estimated_tokens": 64,
				"truncated":        false,
				"walk_incomplete":  nil,
				"repository":       repoAttr,
			}
		default:
			return nil
		}
	}
	statusPayload := map[string]any{
		"host_contract_version":   devmap.HostContractVersion,
		"schema_version":          31,
		"expected_schema_version": 31,
		"schema_relation":         "current",
		"reader_ready":            true,
		"query_ready":             true,
		"db_path":                 dbPath,
		"generation_id":           3,
		"node_count":              42,
		"edge_count":              19,
		"is_fresh":                true,
		"repository":              repoAttr,
	}
	if statusFixtureFile != "" {
		raw, err := os.ReadFile(statusFixtureFile) // #nosec G304 -- test helper fixture file
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "read status fixture: %v\n", err)
			os.Exit(2)
		}
		var loaded map[string]any
		if err := json.Unmarshal(raw, &loaded); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "unmarshal status fixture: %v\n", err)
			os.Exit(2)
		}
		loaded["repository"] = repoAttr
		statusPayload = loaded
	}

	isMCP := len(args) > 0 && args[len(args)-1] == "mcp"
	if !isMCP {
		// CLI invocation: devmap --json <subcmd> ... or devmap <subcmd> --root ... --json ...
		sub := ""
		if len(args) >= 2 && args[0] == "--json" {
			sub = args[1]
		} else if len(args) >= 1 {
			sub = args[0]
		}
		if len(args) >= 2 && args[1] == "--help" {
			if mode == "unsupported-ext-cli" {
				_, _ = fmt.Fprintf(os.Stderr, "error: unrecognized subcommand '%s'\n", sub)
				os.Exit(2)
			}
			_, _ = fmt.Fprintf(os.Stdout, "Usage: devmap %s [--depth <N>] [--budget <N>] [--limit <N>]\n", sub)
			os.Exit(0)
		}
		if sub == "status" {
			record("cli_status")
			b, _ := json.Marshal(statusPayload)
			_, _ = os.Stdout.Write(append(b, '\n'))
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
		if mode == "unsupported-ext-cli" && (sub == "access" || sub == "writers" || sub == "clones") {
			_, _ = fmt.Fprintf(os.Stderr, "error: unrecognized subcommand '%s'\n", sub)
			os.Exit(2)
		}
		record("cli_query")
		if mode == "parity" || mode == "unsupported-ext-mcp" {
			if p := parityPayload(sub); p != nil {
				b, _ := json.Marshal(p)
				_, _ = os.Stdout.Write(append(b, '\n'))
				os.Exit(0)
			}
		}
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

			if (mode == "unsupported-ext-mcp" || mode == "unsupported-ext-cli") &&
				(toolName == "devmap_access" || toolName == "devmap_writers" || toolName == "devmap_clones" || toolName == "devmap_repo_map") {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error": map[string]any{
						"code":    -32602,
						"message": fmt.Sprintf("unknown tool '%s'", toolName),
					},
				})
				continue
			}

			var structured map[string]any
			switch toolName {
			case "devmap_status":
				record("mcp_status")
				structured = statusPayload
			default:
				record("mcp_query")
				if mode == "over-byte-budget" {
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"result": map[string]any{
							"isError": true,
							"content": []map[string]any{{"type": "text", "text": toolName + " result is 80673 bytes, over its 65536 byte budget, and it is a page whose cursor cannot be moved without skipping rows, so it is not cut."}},
						},
					})
					continue
				}
				if mode == "parity" {
					switch toolName {
					case "devmap_access":
						structured = parityPayload("access")
					case "devmap_writers":
						structured = parityPayload("writers")
					case "devmap_clones":
						structured = parityPayload("clones")
					case "devmap_repo_map":
						structured = parityPayload("repo_map")
					}
				}
				if structured == nil {
					structured = map[string]any{
						"via":        "mcp",
						"tool":       toolName,
						"repository": repoAttr,
					}
					if mode == "oversized" {
						structured["blob"] = strings.Repeat("a", DefaultMaxOutputBytes+1024)
					} else if content, ok := toolArgs["content"].(string); ok && content != "" {
						structured["content_len"] = len(content)
					}
				}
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

// The warm server's own words for an answer it will not send. A blast is asked
// again of the CLI, which has no such bound; anything else reports it.
func TestBlastTooBigForTheWarmServerIsAskedOfTheCLI(t *testing.T) {
	bin, root, countFile := makeWarmHelperBinary(t, "over-byte-budget")
	client := devmap.New(bin, root)
	client.EnableWarmMCP()
	t.Cleanup(func() { _ = client.Close() })

	res, err := Run(context.Background(), client, Query{Kind: QueryBlast, Since: "HEAD~1", Depth: 2})
	if err != nil || !strings.Contains(string(res.Data), `"cli"`) {
		t.Fatalf("blast = %s, %v; want the CLI's answer", res.Data, err)
	}
	if n := readSpawnCounts(countFile)["cli_query"]; n != 1 {
		t.Fatalf("cli_query spawns = %d, want 1", n)
	}
	if _, err := Run(context.Background(), client, Query{Kind: QuerySkeleton, File: "a.go", Budget: 100}); err == nil || !strings.Contains(err.Error(), "byte budget") {
		t.Fatalf("skeleton over the bound: err = %v, want the refusal", err)
	}
}

// neighbors and diff_check are Manvi's own questions. They name every option
// before the symbols, and no agent is offered them.
func TestReviewOnlyQueriesArgsAndReach(t *testing.T) {
	n, err := Validate(Query{Kind: QueryNeighbors, Targets: []string{"a.go::--limit", "b.go::B"}, Depth: 1, Budget: 50}, Bounds{})
	if err != nil {
		t.Fatal(err)
	}
	args := Args("/r", n)
	if len(args) == 0 {
		t.Fatal("neighbors has no arguments")
	}
	if i := slices.Index(args, "--"); i < 0 || !slices.Equal(args[i+1:], n.Targets) || slices.Contains(args[:i], "a.go::--limit") {
		t.Errorf("neighbors args = %q", args)
	}
	d, err := Validate(Query{Kind: QueryDiffCheck, Since: "abc123"}, Bounds{})
	if err != nil {
		t.Fatal(err)
	}
	if args := Args("/r", d); len(args) == 0 || args[0] != "diff-check" || !slices.Contains(args, "--since=abc123") {
		t.Errorf("diff_check args = %q", args)
	}
	for _, bad := range []Query{
		{Kind: QueryNeighbors, Depth: 1, Budget: 50},
		{Kind: QueryNeighbors, Targets: make([]string, MaxNeighborTargets+1), Depth: 1, Budget: 50},
		{Kind: QueryDiffCheck},
	} {
		if _, err := Validate(bad, Bounds{}); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	for _, k := range []devmap.QueryKind{QueryNeighbors, QueryDiffCheck} {
		if IsExtendedKind(k) {
			t.Errorf("%s is offered to agents", k)
		}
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

func TestToAdvancedQueryMapsAll13ExtendedKinds(t *testing.T) {
	for _, kind := range ExtendedKinds() {
		advQ, ok := toAdvancedQuery(Query{Kind: kind, Query: "pkg/a.go::Counter"})
		if !ok || advQ.Kind != kind {
			t.Fatalf("toAdvancedQuery(%s) = (%+v, %t), want ok=true", kind, advQ, ok)
		}
	}
}

func TestDevmapExtWarmParityForAccessWritersClonesRepoMap(t *testing.T) {
	if devmap.ValidateAdvancedQuery(devmap.AdvancedQuery{Kind: QueryAccess, Query: "pkg/a.go::Counter"}) != nil {
		t.Skip("dc/devmap pin predates QueryAccess/QueryWriters/QueryClones/QueryRepoMap warm routing")
	}

	warmBin, warmRoot, warmCountFile := makeWarmHelperBinary(t, "parity")
	// Point both clients at the same repo root so repository.root and db_path
	// are byte-for-byte identical between warm MCP and cold CLI.
	cliCountFile := filepath.Join(t.TempDir(), "cli-spawns.log")
	cliBin := filepath.Join(t.TempDir(), "devmap-cli")
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	script := fmt.Sprintf(
		"#!/bin/sh\n"+
			"export GO_WANT_DEVMAPEXT_WARM_HELPER=1\n"+
			"export DEVMAPEXT_HELPER_MODE=%q\n"+
			"export DEVMAPEXT_HELPER_COUNT_FILE=%q\n"+
			"export DEVMAPEXT_HELPER_ROOT=%q\n"+
			"exec %q -test.run=^TestDevmapExtWarmMCPHelperProcess$ -- \"$@\"\n",
		"parity", cliCountFile, warmRoot, exe,
	)
	if err := os.WriteFile(cliBin, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatalf("write cli helper: %v", err)
	}

	warmClient := devmap.New(warmBin, warmRoot)
	warmClient.EnableWarmMCP()
	t.Cleanup(func() { _ = warmClient.Close() })
	cliClient := devmap.New(cliBin, warmRoot)

	queries := []Query{
		{Kind: QueryAccess, Query: "pkg/a.go::Counter", Depth: 2, Budget: 2000, Limit: 25},
		{Kind: QueryWriters, Query: "pkg/a.go::Counter", Depth: 1, Budget: 2000, Limit: 25},
		{Kind: QueryClones, File: "pkg/a.go", Budget: 1500},
		{Kind: QueryRepoMap, Targets: []string{"pkg/a.go"}, Budget: 2000, MinConfidence: 0.7},
	}

	ctx := context.Background()
	for _, q := range queries {
		t.Run(string(q.Kind), func(t *testing.T) {
			warmRes, err := Run(ctx, warmClient, q)
			if err != nil {
				t.Fatalf("warm Run(%s) failed: %v", q.Kind, err)
			}
			cliRes, err := Run(ctx, cliClient, q)
			if err != nil {
				t.Fatalf("cli Run(%s) failed: %v", q.Kind, err)
			}
			if !bytes.Equal(warmRes.Data, cliRes.Data) {
				t.Fatalf("%s warm vs CLI data mismatch:\nwarm: %s\ncli:  %s", q.Kind, warmRes.Data, cliRes.Data)
			}
			if !reflect.DeepEqual(warmRes.Index, cliRes.Index) {
				t.Fatalf("%s warm vs CLI Index mismatch:\nwarm: %+v\ncli:  %+v", q.Kind, warmRes.Index, cliRes.Index)
			}
		})
	}

	warmCounts := readSpawnCounts(warmCountFile)
	if warmCounts["mcp"] != 1 {
		t.Fatalf("warm mcp spawns = %d, want 1", warmCounts["mcp"])
	}
	if warmCounts["cli_status"] != 0 || warmCounts["cli_query"] != 0 {
		t.Fatalf("expected 0 cold devmap CLI spawns on warm session, got %v", warmCounts)
	}
	if warmCounts["mcp_status"] != len(queries)*2 {
		t.Fatalf("expected %d warm mcp_status calls (before+after), got %v", len(queries)*2, warmCounts)
	}
	if warmCounts["mcp_query"] != len(queries) {
		t.Fatalf("expected %d warm mcp_query calls, got %v", len(queries), warmCounts)
	}

	cliCounts := readSpawnCounts(cliCountFile)
	if cliCounts["cli_status"] != len(queries)*2 || cliCounts["cli_query"] != len(queries) {
		t.Fatalf("expected %d cli_status + %d cli_query spawns on cold CLI, got %v", len(queries)*2, len(queries), cliCounts)
	}
}

func TestDevmapExtWarmFallbackWhenToolUnsupported(t *testing.T) {
	t.Run("falls_back_to_cli_when_mcp_omits_tools", func(t *testing.T) {
		bin, root, countFile := makeWarmHelperBinary(t, "unsupported-ext-mcp")
		client := devmap.New(bin, root)
		client.EnableWarmMCP()
		t.Cleanup(func() { _ = client.Close() })

		for _, q := range []Query{
			{Kind: QueryAccess, Query: "pkg/a.go::Counter", Budget: 2000},
			{Kind: QueryWriters, Query: "pkg/a.go::Counter", Budget: 2000},
			{Kind: QueryClones, File: "pkg/a.go", Budget: 1500},
			{Kind: QueryRepoMap, Targets: []string{"pkg/a.go"}, Budget: 2000},
		} {
			res, err := Run(context.Background(), client, q)
			if err != nil {
				t.Fatalf("Run(%s) fallback failed: %v", q.Kind, err)
			}
			if len(res.Data) == 0 || res.Index == nil || res.Index.GenerationID != 3 {
				t.Fatalf("unexpected fallback result for %s: %+v", q.Kind, res)
			}
		}
		counts := readSpawnCounts(countFile)
		if counts["cli_query"] != 4 {
			t.Fatalf("expected 4 CLI query fallbacks, got %v", counts)
		}
	})

	t.Run("returns_ErrSubcommandUnsupported_when_both_mcp_and_cli_omit_subcommand", func(t *testing.T) {
		bin, root, _ := makeWarmHelperBinary(t, "unsupported-ext-cli")
		client := devmap.New(bin, root)
		client.EnableWarmMCP()
		t.Cleanup(func() { _ = client.Close() })

		for _, q := range []Query{
			{Kind: QueryAccess, Query: "pkg/a.go::Counter"},
			{Kind: QueryWriters, Query: "pkg/a.go::Counter"},
			{Kind: QueryClones, File: "pkg/a.go"},
		} {
			_, err := Run(context.Background(), client, q)
			if !errors.Is(err, ErrSubcommandUnsupported) {
				t.Fatalf("Run(%s) err = %v, want ErrSubcommandUnsupported", q.Kind, err)
			}
		}
	})
}

func makeWarmHelperBinaryWithStatusFile(tb testing.TB, mode, statusFile string) (binPath, rootDir, countFile string) {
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
			"export DEVMAPEXT_HELPER_STATUS_FILE=%q\n"+
			"exec %q -test.run=^TestDevmapExtWarmMCPHelperProcess$ -- \"$@\"\n",
		mode, countFile, rootDir, statusFile, exe,
	)
	if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		tb.Fatalf("write helper script: %v", err)
	}
	return binPath, rootDir, countFile
}

func TestWarmHostContractGoldenStatusFixtures(t *testing.T) {
	cases := []struct {
		name          string
		fixture       string
		wantVersion   int
		wantSupported bool
	}{
		{name: "v2_unsupported_too_old", fixture: "testdata/status_v2.json", wantVersion: 2, wantSupported: false},
		{name: "v3_supported_min", fixture: "testdata/status_v3.json", wantVersion: 3, wantSupported: true},
		{name: "v4_supported_current", fixture: "testdata/status_v4.json", wantVersion: 4, wantSupported: true},
		{name: "v5_unsupported_too_new", fixture: "testdata/status_v5.json", wantVersion: 5, wantSupported: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			absFixture, err := filepath.Abs(tc.fixture)
			if err != nil {
				t.Fatalf("abs fixture: %v", err)
			}
			bin, root, _ := makeWarmHelperBinaryWithStatusFile(t, "ok", absFixture)
			client := devmap.New(bin, root)
			client.EnableWarmMCP()
			t.Cleanup(func() { _ = client.Close() })

			ctx := context.Background()
			res, err := Run(ctx, client, Query{Kind: QueryRoutes})
			if tc.wantSupported {
				if err != nil {
					t.Fatalf("warm Run(%s) unexpected error: %v", tc.fixture, err)
				}
				if res.Index == nil || res.Index.HostContractVersion != tc.wantVersion {
					t.Fatalf("warm Run(%s) index = %+v, want host_contract_version=%d", tc.fixture, res, tc.wantVersion)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), "unsupported") {
					t.Fatalf("warm Run(%s) = %v, want unsupported host contract error", tc.fixture, err)
				}
			}
		})
	}
}

// BenchmarkDevmapExtWarmRouting measures interleaved warm-vs-cold execution
// for access, writers, clones, and repo_map, reporting cold devmap subprocesses
// per op alongside warm and cold min latency and memory allocations (-benchmem).
func BenchmarkDevmapExtWarmRouting(b *testing.B) {
	if devmap.ValidateAdvancedQuery(devmap.AdvancedQuery{Kind: QueryAccess, Query: "pkg/a.go::Counter"}) != nil {
		b.Skip("dc/devmap pin predates QueryAccess/QueryWriters/QueryClones/QueryRepoMap warm routing")
	}

	queries := []Query{
		{Kind: QueryAccess, Query: "pkg/a.go::Counter", Depth: 2, Budget: 2000, Limit: 25},
		{Kind: QueryWriters, Query: "pkg/a.go::Counter", Depth: 1, Budget: 2000, Limit: 25},
		{Kind: QueryClones, File: "pkg/a.go", Budget: 1500},
		{Kind: QueryRepoMap, Targets: []string{"pkg/a.go"}, Budget: 2000, MinConfidence: 0.7},
	}

	for _, q := range queries {
		b.Run(string(q.Kind), func(b *testing.B) {
			warmBin, warmRoot, warmCountFile := makeWarmHelperBinary(b, "parity")
			cliBin, cliRoot, cliCountFile := makeWarmHelperBinary(b, "parity")

			warmClient := devmap.New(warmBin, warmRoot)
			warmClient.EnableWarmMCP()
			b.Cleanup(func() { _ = warmClient.Close() })
			cliClient := devmap.New(cliBin, cliRoot)

			ctx := context.Background()
			// Warm up the persistent MCP session once outside the measured loop.
			if _, err := Run(ctx, warmClient, q); err != nil {
				b.Fatalf("warm warmup Run(%s): %v", q.Kind, err)
			}
			if _, err := Run(ctx, cliClient, q); err != nil {
				b.Fatalf("cli warmup Run(%s): %v", q.Kind, err)
			}

			warmBefore := readSpawnCounts(warmCountFile)
			cliBefore := readSpawnCounts(cliCountFile)

			var warmMin, coldMin time.Duration
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				t0 := time.Now()
				if _, err := Run(ctx, warmClient, q); err != nil {
					b.Fatalf("warm Run(%s): %v", q.Kind, err)
				}
				dWarm := time.Since(t0)

				t1 := time.Now()
				if _, err := Run(ctx, cliClient, q); err != nil {
					b.Fatalf("cli Run(%s): %v", q.Kind, err)
				}
				dCold := time.Since(t1)

				if warmMin == 0 || dWarm < warmMin {
					warmMin = dWarm
				}
				if coldMin == 0 || dCold < coldMin {
					coldMin = dCold
				}
			}
			b.StopTimer()

			warmAfter := readSpawnCounts(warmCountFile)
			cliAfter := readSpawnCounts(cliCountFile)
			warmColdSpawns := (warmAfter["cli_status"] - warmBefore["cli_status"]) + (warmAfter["cli_query"] - warmBefore["cli_query"])
			cliColdSpawns := (cliAfter["cli_status"] - cliBefore["cli_status"]) + (cliAfter["cli_query"] - cliBefore["cli_query"])

			b.ReportMetric(float64(warmColdSpawns)/float64(b.N), "warm-cold-spawns/op")
			b.ReportMetric(float64(cliColdSpawns)/float64(b.N), "cli-cold-spawns/op")
			b.ReportMetric(float64(warmMin.Nanoseconds())/1e6, "warm-min-ms")
			b.ReportMetric(float64(coldMin.Nanoseconds())/1e6, "cold-min-ms")
		})
	}
}
