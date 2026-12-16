package devmapext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/rpcworker"
)

type devmapWorkerKey struct {
	id   rpcworker.BinaryIdentity
	root string
}

const (
	maxDevmapWorkers     = 32
	devmapMCPProbeWindow = 2 * time.Second
)

var (
	devmapWorkersMu sync.Mutex
	devmapWorkers   = make(map[devmapWorkerKey]*rpcworker.Supervisor)
	devmapMCPCap    = make(map[rpcworker.BinaryIdentity]bool)
	devmapOnSpawn   func()
	enabledClients  sync.Map // *devmap.Client -> struct{}
)

// EnableWorker opts a devmap.Client into using the persistent multiplexed
// devmap worker for navigation tools (status, search, dead, deps) in addition
// to devcouncil_code / devcouncil_code_extended / writeImpactWorker.
func EnableWorker(client *devmap.Client) {
	if client != nil {
		enabledClients.Store(client, struct{}{})
	}
}

// WorkerEnabled reports whether EnableWorker was called for client.
func WorkerEnabled(client *devmap.Client) bool {
	if client == nil {
		return false
	}
	_, ok := enabledClients.Load(client)
	return ok
}

// SetOnSpawn registers an optional callback invoked whenever a persistent
// devmap worker process is spawned (used by devcouncil for spawn accounting).
func SetOnSpawn(fn func()) {
	devmapWorkersMu.Lock()
	devmapOnSpawn = fn
	devmapWorkersMu.Unlock()
}

// CloseWorker shuts down any persistent devmap worker for (binary, root).
func CloseWorker(binary, root string) {
	id, ok := rpcworker.ResolveBinaryIdentity(binary, root)
	if !ok {
		return
	}
	key := devmapWorkerKey{id: id, root: canonicalRoot(root)}
	devmapWorkersMu.Lock()
	sup, exists := devmapWorkers[key]
	if exists {
		delete(devmapWorkers, key)
	}
	devmapWorkersMu.Unlock()
	if exists {
		sup.Close()
	}
}

func canonicalRoot(root string) string {
	if root == "" {
		return ""
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if realPath, err := filepath.EvalSymlinks(root); err == nil {
		root = realPath
	}
	return filepath.Clean(root)
}

// probeDevmapMCP checks once per BinaryIdentity whether binary supports
// `devmap mcp` by running `binary mcp --help` with nil stdin so CLI-only
// binaries or test stand-ins never see a spurious `--root ... mcp` launch.
func probeDevmapMCP(ctx context.Context, binary, root string, id rpcworker.BinaryIdentity) bool {
	devmapWorkersMu.Lock()
	if supported, cached := devmapMCPCap[id]; cached {
		devmapWorkersMu.Unlock()
		return supported
	}
	devmapWorkersMu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, devmapMCPProbeWindow)
	defer cancel()

	// #nosec G204 -- binary is the operator-configured devmap executable.
	cmd := exec.CommandContext(probeCtx, binary, "mcp", "--help")
	cmd.Dir = root
	proc.ConfigureGroup(cmd)
	cmd.Env = childenv.Inherit()
	cmd.Stdin = nil
	outBuf := &proc.CappedBuffer{Limit: 16 << 10}
	cmd.Stdout = outBuf
	cmd.Stderr = &proc.CappedBuffer{Limit: 4 << 10}
	cmd.WaitDelay = 500 * time.Millisecond

	err := cmd.Run()
	if probeCtx.Err() != nil {
		return false
	}
	supported := err == nil && bytes.Contains(bytes.ToLower(outBuf.Bytes()), []byte("mcp"))

	devmapWorkersMu.Lock()
	devmapMCPCap[id] = supported
	devmapWorkersMu.Unlock()
	return supported
}

func getDevmapSupervisor(ctx context.Context, client *devmap.Client) (*rpcworker.Supervisor, bool) {
	if !WorkerEnabled(client) || strings.TrimSpace(client.Binary) == "" || strings.TrimSpace(client.Root) == "" {
		return nil, false
	}
	id, ok := rpcworker.ResolveBinaryIdentity(client.Binary, client.Root)
	if !ok {
		return nil, false
	}
	root := canonicalRoot(client.Root)
	if !probeDevmapMCP(ctx, client.Binary, root, id) {
		return nil, false
	}
	key := devmapWorkerKey{id: id, root: root}

	devmapWorkersMu.Lock()
	defer devmapWorkersMu.Unlock()
	if sup, exists := devmapWorkers[key]; exists {
		return sup, true
	}
	if len(devmapWorkers) >= maxDevmapWorkers {
		for k, old := range devmapWorkers {
			delete(devmapWorkers, k)
			go old.Close()
			break
		}
	}
	onSpawn := devmapOnSpawn
	sup := rpcworker.New(rpcworker.Config{
		Binary:        client.Binary,
		Args:          []string{"--root", root, "mcp"},
		Dir:           root,
		MaxFrameBytes: DefaultMaxOutputBytes,
		IdleTimeout:   2 * time.Minute,
		OnSpawn:       onSpawn,
		Handshake: func(ctx context.Context, call rpcworker.CallFunc, notify rpcworker.NotifyFunc) error {
			res, err := call(ctx, "initialize", map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo": map[string]any{
					"name":    "manvi",
					"version": "1",
				},
			})
			if err != nil {
				return err
			}
			var initResp struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			if err := json.Unmarshal(res, &initResp); err != nil || initResp.ProtocolVersion == "" {
				return errors.New("unexpected initialize response")
			}
			_ = notify("notifications/initialized", map[string]any{})
			return nil
		},
	})
	devmapWorkers[key] = sup
	return sup, true
}

type mcpCallMeta struct {
	IndexGeneration *int   `json:"index_generation"`
	DBPath          string `json:"db_path"`
}

func callDevmapMCPTool(ctx context.Context, sup *rpcworker.Supervisor, toolName string, arguments map[string]any) (json.RawMessage, *mcpCallMeta, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	raw, err := sup.Call(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": arguments,
	})
	if err != nil {
		return nil, nil, err
	}
	var env struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
		Meta              *mcpCallMeta    `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, nil, fmt.Errorf("decoding devmap %s response: %w", toolName, err)
	}
	if env.IsError {
		msg := ""
		if len(env.Content) > 0 {
			msg = strings.TrimSpace(env.Content[0].Text)
		}
		if msg == "" {
			msg = "tool returned error"
		}
		return nil, env.Meta, fmt.Errorf("devmap %s: %s", toolName, msg)
	}
	payload := bytes.TrimSpace(env.StructuredContent)
	if len(payload) == 0 || bytes.Equal(payload, []byte("null")) {
		if len(env.Content) > 0 {
			payload = bytes.TrimSpace([]byte(env.Content[0].Text))
		}
	}
	if len(payload) == 0 || !json.Valid(payload) {
		return nil, env.Meta, fmt.Errorf("devmap %s returned non-JSON output", toolName)
	}
	return append(json.RawMessage(nil), payload...), env.Meta, nil
}

// RawStatusViaWorker returns the raw JSON payload of devmap_status over the
// persistent devmap worker, or (nil, false, nil) when persistent mode is unsupported.
func RawStatusViaWorker(ctx context.Context, client *devmap.Client) ([]byte, bool, error) {
	sup, ok := getDevmapSupervisor(ctx, client)
	if !ok {
		return nil, false, nil
	}
	raw, _, err := callDevmapMCPTool(ctx, sup, "devmap_status", map[string]any{})
	if err != nil {
		if errors.Is(err, rpcworker.ErrUnsupported) {
			return nil, false, nil
		}
		return nil, true, err
	}
	return raw, true, nil
}

// StatusViaWorker fetches devmap_status over the persistent devmap worker.
// Returns (status, true, err) when the persistent worker is supported, or
// (nil, false, nil) when the binary does not speak MCP and the caller should
// fall back to CLI.
func StatusViaWorker(ctx context.Context, client *devmap.Client) (*devmap.Status, bool, error) {
	sup, ok := getDevmapSupervisor(ctx, client)
	if !ok {
		return nil, false, nil
	}
	raw, meta, err := callDevmapMCPTool(ctx, sup, "devmap_status", map[string]any{})
	if err != nil {
		if errors.Is(err, rpcworker.ErrUnsupported) {
			return nil, false, nil
		}
		return nil, true, err
	}
	var st devmap.Status
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, true, fmt.Errorf("decoding devmap_status: %w", err)
	}
	// Populate fields that MCP devmap_status expresses via repository/meta.
	var extra struct {
		ReaderReady    *bool `json:"reader_ready"`
		SchemaOutdated bool  `json:"schema_outdated"`
		Repository     *struct {
			Store string `json:"store"`
		} `json:"repository"`
	}
	_ = json.Unmarshal(raw, &extra)
	if extra.ReaderReady == nil && st.QueryReady {
		st.ReaderReady = true
	}
	if strings.TrimSpace(st.SchemaRelation) == "" && !extra.SchemaOutdated {
		st.SchemaRelation = "current"
	}
	if strings.TrimSpace(st.DBPath) == "" {
		if meta != nil && strings.TrimSpace(meta.DBPath) != "" {
			st.DBPath = meta.DBPath
		} else if extra.Repository != nil && strings.TrimSpace(extra.Repository.Store) != "" {
			st.DBPath = extra.Repository.Store
		}
	}
	return &st, true, nil
}

func extendedMCPCall(q Query) (string, map[string]any, bool) {
	args := map[string]any{}
	switch q.Kind {
	case QueryBlast:
		if q.Since != "" {
			args["since"] = q.Since
		}
		if q.At != "" {
			args["at"] = q.At
		}
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_blast", args, true
	case QuerySuspects:
		args["query"] = q.Query
		if q.Since != "" {
			args["since"] = q.Since
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_suspects", args, true
	case QuerySkeleton:
		args["file"] = q.File
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_skeleton", args, true
	case QueryLiterals:
		args["query"] = q.Query
		if q.Exact {
			args["exact"] = true
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_literals", args, true
	case QueryDocDrift:
		if len(q.Targets) > 0 {
			args["paths"] = q.Targets
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_doc_drift", args, true
	case QueryRoutes:
		if q.Filter != "" {
			args["filter"] = q.Filter
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_routes", args, true
	case QueryAPIImpact:
		args["route"] = q.Route
		return "devmap_api_impact", args, true
	case QueryCypher:
		args["query"] = q.Query
		if q.Limit > 0 {
			args["limit"] = q.Limit
		}
		return "devmap_cypher", args, true
	case QueryPreview:
		args["file"] = q.File
		args["content"] = q.Content
		if q.MinConfidence > 0 {
			args["min_confidence"] = q.MinConfidence
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_preview", args, true
	case QueryClones:
		if q.File != "" {
			args["path"] = q.File
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		if q.Limit > 0 {
			args["limit"] = q.Limit
		}
		return "devmap_clones", args, true
	case QueryAccess:
		args["query"] = q.Query
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		if q.Limit > 0 {
			args["limit"] = q.Limit
		}
		return "devmap_access", args, true
	case QueryWriters:
		args["query"] = q.Query
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		if q.Limit > 0 {
			args["limit"] = q.Limit
		}
		return "devmap_writers", args, true
	default:
		return "", nil, false
	}
}

func coreMCPCall(q devmap.AdvancedQuery) (string, map[string]any, bool) {
	args := map[string]any{}
	switch q.Kind {
	case devmap.QueryExplore:
		args["query"] = q.Query
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_explore", args, true
	case devmap.QueryImpact:
		args["target"] = q.Query
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_impact", args, true
	case devmap.QueryTrace:
		args["from"] = q.Query
		args["to"] = q.To
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_trace", args, true
	case devmap.QueryAffected:
		args["targets"] = q.Targets
		if q.Depth > 0 {
			args["depth"] = q.Depth
		}
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_affected_tests", args, true
	case devmap.QueryAskEvidence:
		args["query"] = q.Query
		if q.Budget > 0 {
			args["budget"] = q.Budget
		}
		return "devmap_ask_evidence", args, true
	default:
		return "", nil, false
	}
}

func runQualifiedMCP(ctx context.Context, client *devmap.Client, kind, toolName string, toolArgs map[string]any) (devmap.AdvancedResult, bool, error) {
	sup, ok := getDevmapSupervisor(ctx, client)
	if !ok {
		return devmap.AdvancedResult{}, false, nil
	}
	timeout := client.Timeout
	if timeout <= 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			timeout = DefaultTimeout
		}
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	status, used, err := StatusViaWorker(runCtx, client)
	if !used {
		return devmap.AdvancedResult{}, false, nil
	}
	if err != nil {
		return devmap.AdvancedResult{}, true, err
	}
	if err := ValidateStatus(status, kind); err != nil {
		return devmap.AdvancedResult{}, true, err
	}

	raw, meta, err := callDevmapMCPTool(runCtx, sup, toolName, toolArgs)
	if err != nil {
		var rpcErr *rpcworker.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == -32601 {
			// Tool not registered on this MCP server; fall back to CLI or unsupported.
			return devmap.AdvancedResult{}, false, nil
		}
		return devmap.AdvancedResult{}, true, err
	}

	// Verify atomic index-generation consistency using _meta when available,
	// or a fast in-memory devmap_status RPC otherwise (0 spawns either way).
	if meta != nil && meta.IndexGeneration != nil {
		if *meta.IndexGeneration != status.GenerationID || (meta.DBPath != "" && meta.DBPath != status.DBPath) {
			return devmap.AdvancedResult{}, true, fmt.Errorf(
				"devmap index changed during %s (before db=%q generation=%d; reply db=%q generation=%d); the answer cannot be qualified atomically",
				kind, status.DBPath, status.GenerationID, meta.DBPath, *meta.IndexGeneration)
		}
	} else {
		after, _, afterErr := StatusViaWorker(runCtx, client)
		if afterErr != nil {
			return devmap.AdvancedResult{}, true, fmt.Errorf("qualify %s result with index status: %w", kind, afterErr)
		}
		if after.DBPath != status.DBPath || after.GenerationID != status.GenerationID {
			return devmap.AdvancedResult{}, true, fmt.Errorf(
				"devmap index changed during %s (before db=%q generation=%d; after db=%q generation=%d); the answer cannot be qualified atomically",
				kind, status.DBPath, status.GenerationID, after.DBPath, after.GenerationID)
		}
	}

	return devmap.AdvancedResult{
		Data:  raw,
		Index: status,
	}, true, nil
}

// RunCoreViaWorker executes a core devmap.AdvancedQuery over the persistent
// multiplexed devmap worker. Returns (res, false, nil) if the binary does not
// support persistent MCP mode and the caller should fall back to client.Advanced.
func RunCoreViaWorker(ctx context.Context, client *devmap.Client, q devmap.AdvancedQuery) (devmap.AdvancedResult, bool, error) {
	toolName, toolArgs, ok := coreMCPCall(q)
	if !ok {
		return devmap.AdvancedResult{}, false, nil
	}
	return runQualifiedMCP(ctx, client, string(q.Kind), toolName, toolArgs)
}

// SearchViaWorker executes devmap_search over the persistent multiplexed worker.
func SearchViaWorker(ctx context.Context, client *devmap.Client, query string) (devmap.Result[devmap.Symbol], bool, error) {
	sup, ok := getDevmapSupervisor(ctx, client)
	if !ok {
		return devmap.Result[devmap.Symbol]{}, false, nil
	}
	raw, _, err := callDevmapMCPTool(ctx, sup, "devmap_search", map[string]any{"query": query})
	if err != nil {
		if errors.Is(err, rpcworker.ErrUnsupported) {
			return devmap.Result[devmap.Symbol]{}, false, nil
		}
		return devmap.Result[devmap.Symbol]{}, true, err
	}
	var out devmap.Result[devmap.Symbol]
	if err := json.Unmarshal(raw, &out); err != nil {
		return devmap.Result[devmap.Symbol]{}, true, err
	}
	return out, true, nil
}

// DeadViaWorker executes devmap_dead_symbols over the persistent multiplexed worker.
func DeadViaWorker(ctx context.Context, client *devmap.Client) (devmap.DeadResult, bool, error) {
	sup, ok := getDevmapSupervisor(ctx, client)
	if !ok {
		return devmap.DeadResult{}, false, nil
	}
	raw, _, err := callDevmapMCPTool(ctx, sup, "devmap_dead_symbols", map[string]any{})
	if err != nil {
		if errors.Is(err, rpcworker.ErrUnsupported) {
			return devmap.DeadResult{}, false, nil
		}
		return devmap.DeadResult{}, true, err
	}
	var out devmap.DeadResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return devmap.DeadResult{}, true, err
	}
	return out, true, nil
}

// DepsViaWorker executes devmap_dependencies over the persistent multiplexed worker.
func DepsViaWorker(ctx context.Context, client *devmap.Client, file string) (devmap.Result[devmap.Edge], bool, error) {
	sup, ok := getDevmapSupervisor(ctx, client)
	if !ok {
		return devmap.Result[devmap.Edge]{}, false, nil
	}
	raw, _, err := callDevmapMCPTool(ctx, sup, "devmap_dependencies", map[string]any{"target": file})
	if err != nil {
		if errors.Is(err, rpcworker.ErrUnsupported) {
			return devmap.Result[devmap.Edge]{}, false, nil
		}
		return devmap.Result[devmap.Edge]{}, true, err
	}
	var out devmap.Result[devmap.Edge]
	if err := json.Unmarshal(raw, &out); err != nil {
		return devmap.Result[devmap.Edge]{}, true, err
	}
	return out, true, nil
}
