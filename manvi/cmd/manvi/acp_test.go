package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func readJSONLine(t *testing.T, r *bufio.Reader) map[string]any {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read JSON line: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		t.Fatalf("unmarshal %q: %v", line, err)
	}
	return obj
}

func TestACPInitializeNewSessionPromptAndStreaming(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		sink.Emit(ui.Event{Kind: ui.KindReasoning, Text: "thinking..."})
		sink.Emit(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: json.RawMessage(`{"path":"README.md"}`)})
		sink.Emit(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "ok"})
		sink.Emit(ui.Event{Kind: ui.KindText, Text: "Hello from Manvi ACP: " + prompt})
		return acpTurnResult{
			StopReason: "end_turn",
			Usage:      map[string]any{"inputTokens": 12, "outputTokens": 7},
		}, nil
	}

	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background())
		_ = srvToClientW.Close()
	}()

	reader := bufio.NewReader(srvToClientR)
	writeReq := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = clientToSrvW.Write(append(b, '\n'))
	}

	// 1. initialize
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion":    1,
			"clientCapabilities": map[string]any{},
			"clientInfo":         map[string]any{"name": "waylode", "version": "0.1.0"},
		},
	})
	initResp := readJSONLine(t, reader)
	res := initResp["result"].(map[string]any)
	if int(res["protocolVersion"].(float64)) != 1 {
		t.Fatalf("protocolVersion = %v, want 1", res["protocolVersion"])
	}

	// 2. session/new
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/new",
		"params":  map[string]any{"cwd": "/tmp"},
	})
	newResp := readJSONLine(t, reader)
	sessionID := newResp["result"].(map[string]any)["sessionId"].(string)
	if sessionID == "" {
		t.Fatal("empty sessionId")
	}

	// 3. session/prompt
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "ping"}},
		},
	})

	var seenUpdates []string
	var finalResp map[string]any
	for i := 0; i < 10; i++ {
		frame := readJSONLine(t, reader)
		if method, _ := frame["method"].(string); method == "session/update" {
			params := frame["params"].(map[string]any)
			upd := params["update"].(map[string]any)
			seenUpdates = append(seenUpdates, upd["sessionUpdate"].(string))
			continue
		}
		if idVal, ok := frame["id"].(float64); ok && int(idVal) == 3 {
			finalResp = frame
			break
		}
	}

	if finalResp == nil {
		t.Fatal("did not receive final session/prompt response")
	}
	if finalResp["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("stopReason = %v, want end_turn", finalResp["result"])
	}
	wantUpdates := []string{"agent_thought_chunk", "tool_call", "tool_call_update", "agent_message_chunk"}
	if strings.Join(seenUpdates, ",") != strings.Join(wantUpdates, ",") {
		t.Fatalf("updates = %v, want %v", seenUpdates, wantUpdates)
	}

	_ = clientToSrvW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestACPPermissionFailClosedAndHardDeny(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	var hardDec, softAllowDec, softDenyDec ui.Decision
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		var err error
		// Hard deny must NOT send session/request_permission and must return Allow=false.
		hardDec, err = approver.Approve(ctx, ui.Request{
			ID: "hard-1", Rule: "secret_file", Path: ".env", Grantable: false,
		})
		if err != nil {
			return acpTurnResult{}, err
		}
		// Soft block #1 -> client selects allow-once
		softAllowDec, err = approver.Approve(ctx, ui.Request{
			ID: "soft-1", Rule: "outside_scope", Path: "foo.go", Grantable: true,
		})
		if err != nil {
			return acpTurnResult{}, err
		}
		// Soft block #2 -> client cancels (fail-closed)
		softDenyDec, err = approver.Approve(ctx, ui.Request{
			ID: "soft-2", Rule: "outside_scope", Path: "bar.go", Grantable: true,
		})
		if err != nil {
			return acpTurnResult{}, err
		}
		return acpTurnResult{StopReason: "end_turn"}, nil
	}

	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background())
		_ = srvToClientW.Close()
	}()

	reader := bufio.NewReader(srvToClientR)
	writeReq := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = clientToSrvW.Write(append(b, '\n'))
	}

	writeReq(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "session/new", "params": map[string]any{"cwd": "/tmp"}})
	sessionID := readJSONLine(t, reader)["result"].(map[string]any)["sessionId"].(string)

	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "test perms"}},
		},
	})

	// First permission request must be soft-1 (hard-1 was rejected locally).
	perm1 := readJSONLine(t, reader)
	if perm1["method"] != "session/request_permission" {
		t.Fatalf("expected session/request_permission, got %v", perm1)
	}
	tc1 := perm1["params"].(map[string]any)["toolCall"].(map[string]any)
	if tc1["toolCallId"] != "soft-1" {
		t.Fatalf("expected soft-1 (hard-1 must not be prompted), got %v", tc1["toolCallId"])
	}
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      perm1["id"],
		"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-once"}},
	})

	// Second permission request: soft-2 -> cancelled
	perm2 := readJSONLine(t, reader)
	if perm2["method"] != "session/request_permission" {
		t.Fatalf("expected second session/request_permission, got %v", perm2)
	}
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      perm2["id"],
		"result":  map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
	})

	// Prompt completes.
	promptResp := readJSONLine(t, reader)
	if promptResp["result"].(map[string]any)["stopReason"] != "end_turn" {
		t.Fatalf("unexpected prompt response: %v", promptResp)
	}

	if hardDec.Allow {
		t.Fatal("hard deny rule was allowed!")
	}
	if !softAllowDec.Allow {
		t.Fatal("soft-1 should have been allowed")
	}
	if softDenyDec.Allow {
		t.Fatal("soft-2 cancelled should have failed closed")
	}

	_ = clientToSrvW.Close()
	<-done
}

func TestACPSessionCancel(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	started := make(chan struct{})
	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		close(started)
		<-ctx.Done()
		return acpTurnResult{}, ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(context.Background())
		_ = srvToClientW.Close()
	}()

	reader := bufio.NewReader(srvToClientR)
	writeReq := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = clientToSrvW.Write(append(b, '\n'))
	}

	writeReq(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "session/new", "params": map[string]any{"cwd": "/tmp"}})
	sessionID := readJSONLine(t, reader)["result"].(map[string]any)["sessionId"].(string)

	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "long turn"}},
		},
	})

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn did not start")
	}

	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": sessionID},
	})

	resp := readJSONLine(t, reader)
	if resp["result"].(map[string]any)["stopReason"] != "cancelled" {
		t.Fatalf("stopReason = %v, want cancelled", resp["result"])
	}

	_ = clientToSrvW.Close()
	<-done
}

func TestACPHelpAndBadArgs(t *testing.T) {
	var out bytes.Buffer
	if err := acpCommand(strings.NewReader(""), &out, io.Discard, nil, []string{"--help"}); err != nil {
		t.Fatalf("--help error: %v", err)
	}
	if !strings.Contains(out.String(), "manvi acp") {
		t.Fatalf("expected usage text, got %q", out.String())
	}
	if err := acpCommand(strings.NewReader(""), &out, io.Discard, nil, []string{"--stdio=false"}); err == nil {
		t.Fatal("expected error for --stdio=false")
	}
}

func TestParseTUIArgsAndLeadingFlags(t *testing.T) {
	opts, err := parseTUIArgs([]string{"--prompt", "fix the bug", "--resume", "abc123", "--permission-mode", "auto"})
	if err != nil {
		t.Fatalf("parseTUIArgs: %v", err)
	}
	if opts.prompt != "fix the bug" || opts.resume != "abc123" || opts.permissionMode != "auto" {
		t.Fatalf("unexpected opts: %+v", opts)
	}
	if !isLeadingTUIFlag("--prompt") || !isLeadingTUIFlag("--resume=abc") || !isLeadingTUIFlag("--permission-mode") {
		t.Fatal("expected leading TUI flags to be recognized")
	}
	if isLeadingTUIFlag("doctor") || isLeadingTUIFlag("acp") {
		t.Fatal("subcommands must not be treated as leading TUI flags")
	}
}

func TestACPTurnUsageFields(t *testing.T) {
	outcome := agent.Outcome{
		Usage: llm.Usage{
			InputTokens:      1500,
			OutputTokens:     250,
			CacheReadTokens:  1000,
			CacheWriteTokens: 200,
		},
		CostNanoUSD:        4_500_000,
		SettledCostNanoUSD: 4_250_000,
		UnpricedSteps:      1,
	}
	got := acpTurnUsage(outcome, "bedrock", "us.anthropic.claude-3-7-sonnet-20250219-v1:0")
	want := map[string]any{
		"inputTokens":        1500,
		"outputTokens":       250,
		"cacheReadTokens":    1000,
		"cacheWriteTokens":   200,
		"costNanoUsd":        int64(4_500_000),
		"settledCostNanoUsd": int64(4_250_000),
		"unpricedSteps":      1,
		"model":              "us.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"provider":           "bedrock",
	}
	if len(got) != len(want) {
		t.Fatalf("acpTurnUsage len = %d, want %d: %+v", len(got), len(want), got)
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("acpTurnUsage[%q] = %#v (%T), want %#v (%T)", k, got[k], got[k], w, w)
		}
	}
}

func TestACPExecuteTurnReturnsExpandedUsageAndForwardsSessionID(t *testing.T) {
	spendDir := t.TempDir()
	t.Setenv("WAYLODE_TOOL_CONFIG", filepath.Join(spendDir, "tool-config.json"))
	t.Setenv("MANVI_BUDGET_DAILY_USD", "")
	t.Setenv("MANVI_BUDGET_RUN_USD", "")
	t.Setenv("MANVI_ANTHROPIC_BUDGET_USD", "")
	t.Chdir(t.TempDir())

	const sseBody = "" +
		"event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":800,\"cache_creation_input_tokens\":100}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello acp\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":50}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseBody)
	}))
	defer apiSrv.Close()

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-acp")
	t.Setenv("ANTHROPIC_BASE_URL", apiSrv.URL)
	t.Setenv("MANVI_PROVIDER", "anthropic")
	t.Setenv("MANVI_MODEL", "claude-sonnet-5")

	reg := mustRegistryWithoutUserConfig(t)
	if err := reg.Set(flags.Human, flags.LLMDefaultProvider, "anthropic"); err != nil {
		t.Fatal(err)
	}

	srv := newACPServer(strings.NewReader(""), io.Discard, io.Discard, reg, acpOptions{stdio: true, model: "claude-sonnet-5"})
	sess := &acpSession{
		id:  "acp-sess-cost-1",
		log: session.NewLog(),
	}
	res, err := srv.executeTurn(context.Background(), sess, "ping", ui.SinkFunc(func(ui.Event) {}), nil)
	if err != nil {
		t.Fatalf("executeTurn: %v", err)
	}
	if res.StopReason != "end_turn" {
		t.Fatalf("StopReason = %q, want end_turn", res.StopReason)
	}
	// Whole-prompt InputTokens = 100 + 800 + 100 = 1000.
	if res.Usage["inputTokens"] != 1000 || res.Usage["outputTokens"] != 50 ||
		res.Usage["cacheReadTokens"] != 800 || res.Usage["cacheWriteTokens"] != 100 {
		t.Fatalf("unexpected token usage: %+v", res.Usage)
	}
	if res.Usage["provider"] != "anthropic" || res.Usage["model"] != "claude-sonnet-5" {
		t.Fatalf("unexpected provider/model: %+v", res.Usage)
	}
	cost, ok := res.Usage["costNanoUsd"].(int64)
	if !ok || cost <= 0 {
		t.Fatalf("costNanoUsd = %#v, want positive int64", res.Usage["costNanoUsd"])
	}
	if _, ok := res.Usage["settledCostNanoUsd"].(int64); !ok {
		t.Fatalf("settledCostNanoUsd missing or wrong type: %#v", res.Usage["settledCostNanoUsd"])
	}
	if res.Usage["unpricedSteps"] != 0 {
		t.Fatalf("unpricedSteps = %#v, want 0", res.Usage["unpricedSteps"])
	}

	raw, err := os.ReadFile(filepath.Join(spendDir, "spend-live.jsonl"))
	if err != nil {
		t.Fatalf("expected spend-live.jsonl to be written: %v", err)
	}
	var rec struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatalf("parse spend-live.jsonl: %v", err)
	}
	if rec.SessionID != "acp-sess-cost-1" {
		t.Fatalf("ACP spend-live.jsonl session_id = %q, want %q", rec.SessionID, "acp-sess-cost-1")
	}
}
