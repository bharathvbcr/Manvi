//go:build !windows

package devcouncil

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
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// TestWriteImpactWarmHelperProcess is a subprocess stand-in for `devmap`
// verifying that writeImpactWritersCaveat executes over warm MCP with 0 cold
// CLI spawns and produces identical caveat strings to cold CLI execution.
func TestWriteImpactWarmHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_WRITEIMPACT_WARM_HELPER") != "1" {
		return
	}
	mode := os.Getenv("WRITEIMPACT_HELPER_MODE")
	root := os.Getenv("WRITEIMPACT_HELPER_ROOT")
	countFile := os.Getenv("WRITEIMPACT_HELPER_COUNT_FILE")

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
		f, err := os.OpenFile(countFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304,G703 -- test helper log
		if err == nil {
			_, _ = fmt.Fprintf(f, "%s\n", tag)
			_ = f.Close()
		}
	}

	dbPath := filepath.Join(root, "index.db")
	repoAttr := map[string]any{
		"root":  root,
		"store": dbPath,
	}
	statusPayload := map[string]any{
		"host_contract_version":   devmap.HostContractVersion,
		"schema_version":          31,
		"expected_schema_version": 31,
		"schema_relation":         "current",
		"reader_ready":            true,
		"query_ready":             true,
		"db_path":                 dbPath,
		"generation_id":           5,
		"node_count":              42,
		"edge_count":              19,
		"is_fresh":                true,
		"repository":              repoAttr,
	}
	writersPayload := map[string]any{
		"symbol":           "pkg/a.go",
		"writers":          []map[string]any{{"file_path": "pkg/w.go", "line": 14}, {"file_path": "pkg/w2.go", "line": 31}},
		"writer_count":     2,
		"total":            2,
		"shown":            2,
		"hidden":           0,
		"truncated":        false,
		"walk_incomplete":  nil,
		"unrecorded_sites": []map[string]any{{"file_path": "pkg/u.go", "line": 8}},
		"repository":       repoAttr,
	}

	isMCP := len(args) > 0 && args[len(args)-1] == "mcp"
	if !isMCP {
		sub := ""
		if len(args) >= 2 && args[0] == "--json" {
			sub = args[1]
		} else if len(args) >= 1 {
			sub = args[0]
		}
		if len(args) >= 2 && args[1] == "--help" {
			if mode == "no-writers" {
				_, _ = os.Stderr.WriteString("error: unrecognized subcommand 'writers'\n")
				os.Exit(2)
			}
			_, _ = os.Stdout.WriteString("Usage: devmap writers [--depth <N>] [--budget <N>] [--limit <N>] <TARGET>\n")
			os.Exit(0)
		}
		if sub == "status" {
			record("cli_status")
			b, _ := json.Marshal(statusPayload)
			_, _ = os.Stdout.Write(append(b, '\n'))
			os.Exit(0)
		}
		if sub == "writers" {
			if mode == "no-writers" {
				_, _ = os.Stderr.WriteString("error: unrecognized subcommand 'writers'\n")
				os.Exit(2)
			}
			record("cli_query")
			b, _ := json.Marshal(writersPayload)
			_, _ = os.Stdout.Write(append(b, '\n'))
			os.Exit(0)
		}
		os.Exit(1)
	}

	record("mcp")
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
			if toolName == "devmap_writers" && mode == "no-writers" {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error": map[string]any{
						"code":    -32602,
						"message": "unknown tool 'devmap_writers'",
					},
				})
				continue
			}
			var structured map[string]any
			switch toolName {
			case "devmap_status":
				record("mcp_status")
				structured = statusPayload
			case "devmap_writers":
				record("mcp_query")
				structured = writersPayload
			default:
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

func makeWriteImpactWarmHelper(t *testing.T, mode string) (binPath, rootDir, countFile string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	rootDir = t.TempDir()
	countFile = filepath.Join(rootDir, "spawns.log")
	binPath = filepath.Join(rootDir, "devmap")
	script := fmt.Sprintf(
		"#!/bin/sh\n"+
			"export GO_WANT_WRITEIMPACT_WARM_HELPER=1\n"+
			"export WRITEIMPACT_HELPER_MODE=%q\n"+
			"export WRITEIMPACT_HELPER_ROOT=%q\n"+
			"export WRITEIMPACT_HELPER_COUNT_FILE=%q\n"+
			"exec %q -test.run=^TestWriteImpactWarmHelperProcess$ -- \"$@\"\n",
		mode, rootDir, countFile, exe,
	)
	if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatalf("write helper: %v", err)
	}
	return binPath, rootDir, countFile
}

func readWriteImpactCounts(countFile string) map[string]int {
	counts := map[string]int{}
	raw, err := os.ReadFile(countFile) // #nosec G304 -- test log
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

func TestWriteImpactWritersCaveatWarmMCPZeroColdSpawns(t *testing.T) {
	if devmap.ValidateAdvancedQuery(devmap.AdvancedQuery{Kind: devmapext.QueryWriters, Query: "pkg/a.go"}) != nil {
		t.Skip("dc/devmap pin predates QueryWriters warm MCP routing")
	}

	warmBin, warmRoot, warmCountFile := makeWriteImpactWarmHelper(t, "")
	cliBin, cliRoot, cliCountFile := makeWriteImpactWarmHelper(t, "")

	warmClient := devmap.New(warmBin, warmRoot)
	warmClient.EnableWarmMCP()
	t.Cleanup(func() { _ = warmClient.Close() })
	cliClient := devmap.New(cliBin, cliRoot)

	status := &devmap.Status{
		HostContractVersion: devmap.HostContractVersion,
		DBPath:              filepath.Join(warmRoot, "index.db"),
		GenerationID:        5,
		ReaderReady:         true,
		QueryReady:          true,
		Capabilities:        map[string]any{"writers": true},
	}

	ctx := context.Background()
	warmCaveat := writeImpactWritersCaveat(ctx, warmClient, status, "pkg/a.go")
	cliCaveat := writeImpactWritersCaveat(ctx, cliClient, status, "pkg/a.go")

	const wantCaveat = "2 writer(s), 1 unrecorded write site(s)"
	if warmCaveat != wantCaveat {
		t.Fatalf("warm caveat = %q, want %q", warmCaveat, wantCaveat)
	}
	if cliCaveat != warmCaveat {
		t.Fatalf("warm caveat %q != cli caveat %q", warmCaveat, cliCaveat)
	}

	warmCounts := readWriteImpactCounts(warmCountFile)
	if warmCounts["mcp"] != 1 {
		t.Fatalf("warm mcp spawns = %d, want 1", warmCounts["mcp"])
	}
	if warmCounts["cli_status"] != 0 || warmCounts["cli_query"] != 0 {
		t.Fatalf("expected 0 cold CLI spawns in writeImpactWritersCaveat over warm MCP, got %v", warmCounts)
	}

	cliCounts := readWriteImpactCounts(cliCountFile)
	if cliCounts["cli_status"] == 0 || cliCounts["cli_query"] == 0 {
		t.Fatalf("expected cold CLI spawns on non-warm client, got %v", cliCounts)
	}
}

func TestWriteImpactWritersCaveatWarmFallbackUnsupported(t *testing.T) {
	bin, root, _ := makeWriteImpactWarmHelper(t, "no-writers")
	client := devmap.New(bin, root)
	client.EnableWarmMCP()
	t.Cleanup(func() { _ = client.Close() })

	got := writeImpactWritersCaveat(context.Background(), client, nil, "pkg/a.go")
	const want = "writers unverified (devmap binary does not support writers)"
	if got != want {
		t.Fatalf("unsupported writers caveat = %q, want %q", got, want)
	}
}
