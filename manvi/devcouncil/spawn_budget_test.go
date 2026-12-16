package devcouncil

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

func logStandinSpawn(path string, args []string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // #nosec G304 -- test spawn log
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "%s\n", strings.Join(args, " "))
	_ = f.Close()
}

func countStandinSpawns(path string) int {
	raw, err := os.ReadFile(path) // #nosec G304 -- test spawn log
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// dcverifyRPCStandin speaks both CLI (`health`, `check`) and persistent JSON-RPC
// (`serve`), logging every process launch to cfg.SpawnLog.
func dcverifyRPCStandin(args []string, cfg *standinRPC) int {
	if cfg == nil {
		cfg = &standinRPC{}
	}
	if len(args) >= 2 && args[0] == "serve" && args[1] == "--help" {
		fmt.Println("Run a persistent JSON-RPC 2.0 stdio worker for dcverify.")
		return 0
	}
	logStandinSpawn(cfg.SpawnLog, args)
	if cfg.DelayMS > 0 {
		time.Sleep(time.Duration(cfg.DelayMS) * time.Millisecond)
	}

	healthJSON := `{"ok":true,"id":"dcverify","component":"dc-verify","version":"0.2.5","verifier":"dc-verify","schema_version":2,"evidence_schema_versions":[1]}`
	checkJSON := `{"ok":true,"schema_version":2,"files":1,"stub_ast_parsed_files":1,"runner_hijack_checked":true,"lean_tcb_checked":false,"in_scope":["a.go"],"orphans":[],"untouched_planned":[],"findings":[],"coverage_unmeasured":[],"coverage_gaps":[],"coverage_skipped_by_type":[],"substance":{"files":[]},"stub_ast_degraded":[],"binary_scan_degraded":[]}`

	if len(args) > 0 && args[0] == "serve" {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 64<<10), 40<<20)
		var outMu sync.Mutex
		writeLine := func(v any) {
			raw, err := json.Marshal(v)
			if err != nil {
				return
			}
			outMu.Lock()
			_, _ = os.Stdout.Write(append(raw, '\n'))
			outMu.Unlock()
		}
		handled := 0
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var req struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      nil,
					"error":   map[string]any{"code": -32700, "message": "parse error"},
				})
				continue
			}
			if req.Method == "notifications/cancelled" || req.Method == "notifications/initialized" {
				continue
			}
			switch req.Method {
			case "initialize":
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"ok":             true,
						"id":             "dcverify",
						"component":      "dc-verify",
						"version":        "0.2.5",
						"verifier":       "dc-verify",
						"schema_version": 2,
						"capabilities":   map[string]any{"serve": true, "cancel": true, "concurrent": true},
					},
				})
			case "health":
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  json.RawMessage(healthJSON),
				})
			case "check":
				handled++
				var params struct {
					Diff string `json:"diff"`
				}
				_ = json.Unmarshal(req.Params, &params)
				if cfg.HangOnDiff != "" && strings.Contains(params.Diff, cfg.HangOnDiff) {
					time.Sleep(30 * time.Second)
				}
				if cfg.CrashAfter > 0 && handled >= cfg.CrashAfter {
					return 1
				}
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  json.RawMessage(checkJSON),
				})
			default:
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32601, "message": "method not found"},
				})
			}
		}
		return 0
	}

	if slices.Contains(args, "health") {
		fmt.Println(healthJSON)
		return 0
	}
	diffBytes, _ := io.ReadAll(os.Stdin)
	if cfg.HangOnDiff != "" && strings.Contains(string(diffBytes), cfg.HangOnDiff) {
		time.Sleep(30 * time.Second)
	}
	fmt.Println(checkJSON)
	return 0
}

// devmapRPCStandin speaks both CLI subcommands and persistent MCP JSON-RPC
// (`--root <root> mcp`), logging every process launch to cfg.SpawnLog.
func devmapRPCStandin(args []string, cfg *standinRPC) int {
	if cfg == nil {
		cfg = &standinRPC{}
	}
	if slices.Contains(args, "--help") {
		if slices.Contains(args, "mcp") {
			fmt.Println("Usage: devmap mcp [OPTIONS]\nRun a persistent JSON-RPC 2.0 MCP stdio server.")
			return 0
		}
		fmt.Println("      --graph-output <PATH>\n      --depth <N>\n      --budget <N>\n      --limit <N>")
		return 0
	}
	logStandinSpawn(cfg.SpawnLog, args)
	if cfg.DelayMS > 0 {
		time.Sleep(time.Duration(cfg.DelayMS) * time.Millisecond)
	}

	gen := cfg.Generation
	if gen <= 0 {
		gen = 7
	}
	cwd, _ := os.Getwd()
	if realCwd, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = realCwd
	}
	dbPath := cfg.DBPath
	if dbPath == "" {
		dbPath = filepath.Join(cwd, ".devcouncil", "codeintel", "devmap.sqlite")
	}
	statusObj := map[string]any{
		"host_contract_version":   devmap.HostContractVersion,
		"schema_version":          29,
		"expected_schema_version": 29,
		"schema_relation":         "current",
		"reader_ready":            true,
		"query_ready":             true,
		"db_path":                 dbPath,
		"generation_id":           gen,
		"node_count":              50,
		"edge_count":              90,
		"is_fresh":                true,
		"degraded_reason":         nil,
		"capabilities": map[string]any{
			"explore": true, "impact": true, "trace": true, "affected": true,
			"ask_evidence": true, "blast": true, "suspects": true, "skeleton": true,
			"literals": true, "doc_drift": true, "routes": true, "api_impact": true,
			"cypher": true, "preview": true, "access": true, "writers": true, "clones": true,
		},
	}
	statusBytes, _ := json.Marshal(statusObj)

	answerFor := func(toolName string, toolArgs map[string]any) any {
		callRoot, _ := toolArgs["repo_path"].(string)
		if callRoot == "" {
			callRoot = cwd
		}
		storePath := dbPath
		if cfg.DBPath == "" && callRoot != cwd {
			storePath = filepath.Join(callRoot, ".devcouncil", "codeintel", "devmap.sqlite")
		}
		repoAttr := map[string]any{
			"root":          callRoot,
			"store":         storePath,
			"resolved_from": "repo_path",
		}
		switch toolName {
		case "devmap_status", "status":
			cp := make(map[string]any, len(statusObj)+1)
			for k, v := range statusObj {
				cp[k] = v
			}
			cp["db_path"] = storePath
			cp["repository"] = repoAttr
			return cp
		case "devmap_dependencies", "deps":
			target, _ := toolArgs["file_path"].(string)
			if target == "" {
				target, _ = toolArgs["target"].(string)
			}
			return map[string]any{
				"items":      []map[string]any{{"source_file": target, "target_file": "dep-of-" + target}},
				"hidden":     0,
				"repository": repoAttr,
			}
		case "devmap_search", "search":
			return map[string]any{
				"items":      []map[string]any{{"file_path": "a.go", "symbol_name": "A", "kind": "func"}},
				"hidden":     0,
				"repository": repoAttr,
			}
		case "devmap_dead_symbols", "dead":
			return map[string]any{"items": []any{}, "hidden": 0, "repository": repoAttr}
		case "devmap_impact", "impact":
			return json.RawMessage(impactTwoCallers)
		case "devmap_writers", "writers":
			return map[string]any{
				"items":            []any{},
				"total":            0,
				"shown":            0,
				"hidden":           0,
				"truncated":        false,
				"source_freshness": map[string]any{"fresh": true},
			}
		case "devmap_skeleton", "skeleton":
			return map[string]any{
				"file":             toolArgs["file"],
				"items":            []any{},
				"truncated":        false,
				"source_freshness": map[string]any{"fresh": true},
			}
		default:
			return map[string]any{
				"items":            []any{},
				"hidden":           0,
				"truncated":        false,
				"source_freshness": map[string]any{"fresh": true},
			}
		}
	}

	if slices.Contains(args, "mcp") {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 64<<10), 40<<20)
		var outMu sync.Mutex
		writeLine := func(v any) {
			raw, err := json.Marshal(v)
			if err != nil {
				return
			}
			outMu.Lock()
			_, _ = os.Stdout.Write(append(raw, '\n'))
			outMu.Unlock()
		}
		handled := 0
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var req struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params"`
			}
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				continue
			}
			if req.Method == "notifications/initialized" || req.Method == "notifications/cancelled" {
				continue
			}
			switch req.Method {
			case "initialize":
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-03-26",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": "devmap", "version": "0.2.5"},
					},
				})
			case "tools/call":
				handled++
				if cfg.CrashAfter > 0 && handled >= cfg.CrashAfter {
					return 1
				}
				var p struct {
					Name      string         `json:"name"`
					Arguments map[string]any `json:"arguments"`
				}
				_ = json.Unmarshal(req.Params, &p)
				ans := answerFor(p.Name, p.Arguments)
				ansBytes, _ := json.Marshal(ans)
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content":           []map[string]any{{"type": "text", "text": string(ansBytes)}},
						"structuredContent": json.RawMessage(ansBytes),
						"isError":           false,
						"_meta": map[string]any{
							"index_generation": gen,
							"db_path":          dbPath,
						},
					},
				})
			default:
				writeLine(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32601, "message": "method not found"},
				})
			}
		}
		return 0
	}

	// CLI mode fallback.
	sub := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			sub = a
			break
		}
	}
	if sub == "status" {
		fmt.Println(string(statusBytes))
		return 0
	}
	toolArgs := map[string]any{}
	if len(args) > 0 {
		toolArgs["file_path"] = args[len(args)-1]
		toolArgs["file"] = args[len(args)-1]
	}
	out, _ := json.Marshal(answerFor(sub, toolArgs))
	fmt.Println(string(out))
	return 0
}

// TestTurnPhasesZeroGitSpawns asserts 0 git subprocess spawns during steady-state
// CaptureBaseline + scopedDiff turns.
func TestTurnPhasesZeroGitSpawns(t *testing.T) {
	root := benchRepo(t, 200, 10, 20)
	r := benchRegistry(root)
	defer r.Close()
	ctx := context.Background()

	before := r.CaptureBaseline(ctx)
	if !before.Captured() {
		t.Fatalf("no baseline: %s", before.Note)
	}
	paths := turnEdits(t, root)

	s0 := procSpawns.Load()
	got := r.CaptureBaseline(ctx)
	if !got.Captured() {
		t.Fatalf("steady-state baseline failed: %s", got.Note)
	}
	s1 := procSpawns.Load()
	diff, notes, err := r.scopedDiff(ctx, paths, before)
	if err != nil || len(notes) != 0 || !strings.Contains(diff, "turn_a.go") || !strings.Contains(diff, "file4.go") {
		t.Fatalf("scoped diff: err=%v notes=%v\n%s", err, notes, diff)
	}
	s2 := procSpawns.Load()

	if captureSpawns := s1 - s0; captureSpawns != 0 {
		t.Errorf("CaptureBaseline spawned %d git processes, want 0", captureSpawns)
	}
	if diffSpawns := s2 - s1; diffSpawns != 0 {
		t.Errorf("scopedDiff spawned %d git processes, want 0", diffSpawns)
	}
}

// TestRigorClientRepeatedChecksZeroPerCheckSpawns asserts 0 per-check dcverify
// spawns after persistent worker startup across repeated rigorClient.run calls.
func TestRigorClientRepeatedChecksZeroPerCheckSpawns(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "dcverify-spawns.log")
	bin := installStandin(t, "dcverify", standinSpec{
		Mode: "dcverify-rpc",
		RPC:  &standinRPC{SpawnLog: logPath},
	})
	root := t.TempDir()
	client := rigorClient{Binary: bin, Root: root, Timeout: 5 * time.Second}
	ctx := context.Background()
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"

	// First call starts the persistent worker.
	if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err != nil {
		t.Fatalf("first rigorClient.run failed: %v", err)
	}
	spawnsAfterWarmup := countStandinSpawns(logPath)
	procBefore := procSpawns.Load()

	// Subsequent calls must reuse the persistent worker with 0 new spawns.
	for i := 0; i < 5; i++ {
		if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err != nil {
			t.Fatalf("steady-state rigorClient.run #%d failed: %v", i+1, err)
		}
	}
	if got := countStandinSpawns(logPath) - spawnsAfterWarmup; got != 0 {
		t.Errorf("5 steady-state rigorClient.run calls spawned %d dcverify processes, want 0", got)
	}
	if got := procSpawns.Load() - procBefore; got != 0 {
		t.Errorf("5 steady-state rigorClient.run calls incremented procSpawns by %d, want 0", got)
	}
}

// TestDevmapExtendedAndWriteImpactZeroPerCallSpawns asserts 0 per-call devmap
// spawns after daemon startup across devcouncil_code_extended and writeImpactWorker.
func TestDevmapExtendedAndWriteImpactZeroPerCallSpawns(t *testing.T) {
	root := t.TempDir()
	write(t, root, "src/calc.go", "package calc\n")
	logPath := filepath.Join(t.TempDir(), "devmap-spawns.log")
	bin := installStandin(t, "devmap", standinSpec{
		Mode: "devmap-rpc",
		RPC:  &standinRPC{SpawnLog: logPath, Generation: 7, DBPath: "db"},
	})
	reg := benchRegistry(root)
	reg.deps.Map = devmap.New(bin, root)
	devmapext.EnableWorker(reg.deps.Map)
	defer reg.Close()
	ctx := context.Background()

	// Warm up the persistent devmap worker with one extended query.
	q := devmapext.Query{Kind: devmapext.QuerySkeleton, File: "src/calc.go"}
	if _, err := devmapext.Run(ctx, reg.deps.Map, q); err != nil {
		t.Fatalf("warmup devmapext.Run failed: %v", err)
	}
	spawnsAfterWarmup := countStandinSpawns(logPath)

	// 3 steady-state devcouncil_code_extended calls must spawn 0 processes.
	for i := 0; i < 3; i++ {
		res := reg.codeExtendedQuery(ctx, callOf(t, map[string]any{"kind": "skeleton", "file": "src/calc.go"}))
		if res.IsError {
			t.Fatalf("devcouncil_code_extended #%d failed: %s", i+1, res.Text)
		}
	}
	if got := countStandinSpawns(logPath) - spawnsAfterWarmup; got != 0 {
		t.Errorf("3 steady-state devcouncil_code_extended calls spawned %d devmap processes, want 0", got)
	}

	// writeImpactWorker on a file write must also spawn 0 devmap processes.
	spawnsBeforeWrite := countStandinSpawns(logPath)
	reg.impact.schedule(ctx, reg.deps.Map, "src/calc.go", nil)
	reg.impact.wait()
	if got := countStandinSpawns(logPath) - spawnsBeforeWrite; got != 0 {
		t.Errorf("writeImpactWorker spawned %d devmap processes, want 0", got)
	}
}

// BenchmarkRigorClientRepeated measures steady-state repeated rigorClient.run
// calls over the persistent dcverify serve worker (with 20ms process startup
// cost on spawn) and reports per-op spawn count.
func BenchmarkRigorClientRepeated(b *testing.B) {
	dir := b.TempDir()
	logPath := filepath.Join(dir, "dcverify-bench.log")
	bin := installStandin(b, "dcverify", standinSpec{
		Mode: "dcverify-rpc",
		RPC:  &standinRPC{SpawnLog: logPath, DelayMS: 20},
	})
	b.Cleanup(func() { closeRigorWorker(bin, "") })
	client := rigorClient{Binary: bin, Timeout: 5 * time.Second}
	ctx := context.Background()
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-old\n+new\n"

	// Warm the persistent dcverify serve worker once.
	if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err != nil {
		b.Fatalf("warmup rigorClient.run: %v", err)
	}
	spawnsBefore := countStandinSpawns(logPath)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := client.run(ctx, diff, []string{"a.go"}, ""); err != nil {
			b.Fatalf("rigorClient.run: %v", err)
		}
	}
	b.StopTimer()
	spawns := countStandinSpawns(logPath) - spawnsBefore
	b.ReportMetric(float64(spawns)/float64(b.N), "spawns/op")
}

// BenchmarkCodeExtendedBatch measures a concurrent batch of 8
// devcouncil_code_extended calls multiplexed over a single persistent devmap
// worker (with 20ms process startup cost on spawn).
func BenchmarkCodeExtendedBatch(b *testing.B) {
	root := b.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "calc.go"), []byte("package calc\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	logPath := filepath.Join(b.TempDir(), "devmap-ext-bench.log")
	bin := installStandin(b, "devmap", standinSpec{
		Mode: "devmap-rpc",
		RPC:  &standinRPC{SpawnLog: logPath, DelayMS: 20, Generation: 7, DBPath: "db"},
	})
	reg := benchRegistry(root)
	reg.deps.Map = devmap.New(bin, root)
	devmapext.EnableWorker(reg.deps.Map)
	b.Cleanup(func() { reg.Close() })
	ctx := context.Background()
	call := callOf(b, map[string]any{"kind": "skeleton", "file": "src/calc.go"})

	// Warm the persistent devmap worker once.
	if res := reg.codeExtendedQuery(ctx, call); res.IsError {
		b.Fatalf("warmup codeExtendedQuery: %s", res.Text)
	}
	spawnsBefore := countStandinSpawns(logPath)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		errCh := make(chan string, 8)
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if res := reg.codeExtendedQuery(ctx, call); res.IsError {
					errCh <- res.Text
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for msg := range errCh {
			b.Fatalf("codeExtendedQuery batch failed: %s", msg)
		}
	}
	b.StopTimer()
	spawns := countStandinSpawns(logPath) - spawnsBefore
	b.ReportMetric(float64(spawns)/float64(b.N), "spawns/op")
}
