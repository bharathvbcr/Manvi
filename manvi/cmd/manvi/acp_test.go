package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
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

func TestACPUsageUpdateNotificationsAndPromptResultMetadata(t *testing.T) {
	cfgDir := t.TempDir()
	breakersJSON := `{"enabled":true,"daily_cap_usd":10.0,"session_cap_usd":2.0}`
	if err := os.WriteFile(filepath.Join(cfgDir, "spend-breakers.json"), []byte(breakersJSON), 0o600); err != nil {
		t.Fatalf("write spend-breakers.json: %v", err)
	}
	envelopeID := "waylode-acp-test-session"
	if err := agent.RecordSpendStep(
		cfgDir,
		envelopeID,
		"/tmp",
		"us.anthropic.claude-sonnet-4-6-v1:0",
		llm.Usage{InputTokens: 1200, OutputTokens: 300, CacheReadTokens: 800, CacheWriteTokens: 200},
		500_000_000, // $0.50 spent
		1,
		1,
	); err != nil {
		t.Fatalf("RecordSpendStep: %v", err)
	}

	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		if acpS, ok := sink.(*acpSink); ok {
			acpS.setTelemetryContext("bedrock", "us.anthropic.claude-sonnet-4-6-v1:0", envelopeID, cfgDir)
		}
		sink.Emit(ui.Event{
			Kind:               ui.KindStepUsage,
			Model:              "us.anthropic.claude-sonnet-4-6-v1:0",
			InputTokens:        1200,
			OutputTokens:       300,
			CacheReadTokens:    800,
			CacheWriteTokens:   200,
			CostNanoUSD:        250_000_000,
			SettledCostNanoUSD: 250_000_000,
			PricingSource:      "catalog",
		})
		sink.Emit(ui.Event{
			Kind:               ui.KindUsage,
			Model:              "us.anthropic.claude-sonnet-4-6-v1:0",
			InputTokens:        1200,
			OutputTokens:       300,
			CacheReadTokens:    800,
			CacheWriteTokens:   200,
			CostNanoUSD:        500_000_000,
			SettledCostNanoUSD: 500_000_000,
		})
		totalCost := 0.5
		return acpTurnResult{
			StopReason:   "end_turn",
			TotalCostUSD: &totalCost,
			Usage: map[string]any{
				"schemaVersion":      acpUsageSchemaVersion,
				"provider":           "bedrock",
				"model":              "us.anthropic.claude-sonnet-4-6-v1:0",
				"sessionId":          envelopeID,
				"inputTokens":        1200,
				"outputTokens":       300,
				"cacheReadTokens":    800,
				"cacheWriteTokens":   200,
				"costNanoUsd":        500_000_000,
				"settledCostNanoUsd": 500_000_000,
				"sessionBudget":      acpSessionBudgetPayload(cfgDir, envelopeID),
			},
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

	writeReq(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "session/new", "params": map[string]any{"cwd": "/tmp"}})
	sessionID := readJSONLine(t, reader)["result"].(map[string]any)["sessionId"].(string)

	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "meter me"}},
		},
	})

	var usageUpdates []map[string]any
	var finalResp map[string]any
	for i := 0; i < 10; i++ {
		frame := readJSONLine(t, reader)
		if method, _ := frame["method"].(string); method == "session/update" {
			upd := frame["params"].(map[string]any)["update"].(map[string]any)
			if upd["sessionUpdate"] == "usage_update" {
				usageUpdates = append(usageUpdates, upd)
			}
			continue
		}
		if idVal, ok := frame["id"].(float64); ok && int(idVal) == 2 {
			finalResp = frame
			break
		}
	}

	if len(usageUpdates) != 2 {
		t.Fatalf("got %d usage_update notifications, want 2: %v", len(usageUpdates), usageUpdates)
	}
	stepUpd := usageUpdates[0]
	if int(stepUpd["schemaVersion"].(float64)) != acpUsageSchemaVersion {
		t.Fatalf("step schemaVersion = %v, want %d", stepUpd["schemaVersion"], acpUsageSchemaVersion)
	}
	if stepUpd["scope"] != "step" || stepUpd["provider"] != "bedrock" || stepUpd["sessionId"] != envelopeID {
		t.Fatalf("unexpected step usage_update identity: %v", stepUpd)
	}
	if int(stepUpd["cacheReadTokens"].(float64)) != 800 || int(stepUpd["cacheWriteTokens"].(float64)) != 200 {
		t.Fatalf("unexpected cache tokens in step usage_update: %v", stepUpd)
	}
	if int(stepUpd["costNanoUsd"].(float64)) != 250_000_000 || int(stepUpd["settledCostNanoUsd"].(float64)) != 250_000_000 {
		t.Fatalf("unexpected cost in step usage_update: %v", stepUpd)
	}
	budget, ok := stepUpd["sessionBudget"].(map[string]any)
	if !ok {
		t.Fatalf("missing sessionBudget in usage_update: %v", stepUpd)
	}
	if budget["sessionCapUsd"].(float64) != 2.0 || budget["sessionRemainingUsd"].(float64) != 1.5 {
		t.Fatalf("unexpected sessionBudget headroom: %v", budget)
	}
	if budget["dailyCapUsd"].(float64) != 10.0 || budget["dailyRemainingUsd"].(float64) != 9.5 {
		t.Fatalf("unexpected dailyBudget headroom: %v", budget)
	}
	if usageUpdates[1]["scope"] != "turn" {
		t.Fatalf("second usage_update scope = %v, want turn", usageUpdates[1]["scope"])
	}

	if finalResp == nil {
		t.Fatal("did not receive final session/prompt response")
	}
	result := finalResp["result"].(map[string]any)
	if result["totalCostUsd"].(float64) != 0.5 {
		t.Fatalf("totalCostUsd = %v, want 0.5", result["totalCostUsd"])
	}
	usage := result["usage"].(map[string]any)
	if int(usage["schemaVersion"].(float64)) != acpUsageSchemaVersion {
		t.Fatalf("result.usage.schemaVersion = %v, want %d", usage["schemaVersion"], acpUsageSchemaVersion)
	}
	if usage["provider"] != "bedrock" || usage["sessionId"] != envelopeID {
		t.Fatalf("unexpected result.usage metadata: %v", usage)
	}

	_ = clientToSrvW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestACPSinkEmitsUsageNotifications(t *testing.T) {
	var out bytes.Buffer
	srv := newACPServer(strings.NewReader(""), &out, io.Discard, nil, acpOptions{stdio: true})
	sink := &acpSink{server: srv, sessionID: "sess-usage-1"}

	// NoResponse step usage must be skipped.
	sink.Emit(ui.Event{Kind: ui.KindStepUsage, NoResponse: true})

	// Live step usage notification.
	sink.Emit(ui.Event{
		Kind:               ui.KindStepUsage,
		InputTokens:        1000,
		OutputTokens:       200,
		CacheReadTokens:    600,
		CacheWriteTokens:   100,
		ReasoningTokens:    50,
		CostNanoUSD:        4_500_000,
		SettledCostNanoUSD: 4_500_000,
		PricingSource:      "manvi_budget",
		UnpricedSteps:      0,
		Model:              "bedrock/us.anthropic.claude-3-7-sonnet-20250219-v1:0",
	})

	// Turn usage summary (with cache tokens carried in ByModel as usageEvent builds it).
	sink.Emit(ui.Event{
		Kind:               ui.KindUsage,
		InputTokens:        2000,
		OutputTokens:       400,
		CostNanoUSD:        9_000_000,
		SettledCostNanoUSD: 9_000_000,
		UnpricedSteps:      0,
		ByModel: []ui.ModelUsage{
			{
				Model:            "bedrock/us.anthropic.claude-3-7-sonnet-20250219-v1:0",
				InputTokens:      2000,
				OutputTokens:     400,
				CacheReadTokens:  1200,
				CacheWriteTokens: 200,
				CostNanoUSD:      9_000_000,
			},
		},
	})

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 session/update notifications, got %d: %s", len(lines), out.String())
	}

	var stepFrame, turnFrame map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &stepFrame); err != nil {
		t.Fatalf("unmarshal step frame: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &turnFrame); err != nil {
		t.Fatalf("unmarshal turn frame: %v", err)
	}

	if stepFrame["method"] != "session/update" {
		t.Fatalf("step method = %v, want session/update", stepFrame["method"])
	}
	stepUpd := stepFrame["params"].(map[string]any)["update"].(map[string]any)
	if stepUpd["sessionUpdate"] != "usage_update" || stepUpd["scope"] != "step" {
		t.Fatalf("unexpected step update: %+v", stepUpd)
	}
	if int(stepUpd["cacheReadTokens"].(float64)) != 600 || int(stepUpd["cacheWriteTokens"].(float64)) != 100 {
		t.Fatalf("unexpected step cache tokens: %+v", stepUpd)
	}
	if int64(stepUpd["costNanoUsd"].(float64)) != 4_500_000 || int64(stepUpd["settledCostNanoUsd"].(float64)) != 4_500_000 {
		t.Fatalf("unexpected step cost fields: %+v", stepUpd)
	}

	turnUpd := turnFrame["params"].(map[string]any)["update"].(map[string]any)
	if turnUpd["sessionUpdate"] != "usage_update" || turnUpd["scope"] != "turn" {
		t.Fatalf("unexpected turn update: %+v", turnUpd)
	}
	if int(turnUpd["cacheReadTokens"].(float64)) != 1200 || int(turnUpd["cacheWriteTokens"].(float64)) != 200 {
		t.Fatalf("unexpected turn cache tokens: %+v", turnUpd)
	}
	if int64(turnUpd["costNanoUsd"].(float64)) != 9_000_000 {
		t.Fatalf("unexpected turn costNanoUsd: %+v", turnUpd)
	}
}

func TestACPBuildTurnUsageIncludesCostAndCacheFields(t *testing.T) {
	u := buildACPTurnUsage("bedrock", "us.anthropic.claude-3-7-sonnet-20250219-v1:0", devcouncil.SubAgentUsage{
		InputTokens:        1500,
		OutputTokens:       300,
		CacheReadTokens:    800,
		CacheWriteTokens:   200,
		CostNanoUSD:        6_990_000,
		SettledCostNanoUSD: 6_990_000,
		UnpricedSteps:      0,
	})
	if u["inputTokens"] != 1500 || u["outputTokens"] != 300 {
		t.Fatalf("unexpected token counts: %+v", u)
	}
	if u["cacheReadTokens"] != 800 || u["cacheWriteTokens"] != 200 {
		t.Fatalf("unexpected cache counts: %+v", u)
	}
	if u["costNanoUsd"] != int64(6_990_000) || u["settledCostNanoUsd"] != int64(6_990_000) {
		t.Fatalf("unexpected cost fields: %+v", u)
	}
	if u["unpricedSteps"] != 0 {
		t.Fatalf("unpricedSteps = %v, want 0", u["unpricedSteps"])
	}
	if u["model"] != "us.anthropic.claude-3-7-sonnet-20250219-v1:0" || u["provider"] != "bedrock" {
		t.Fatalf("unexpected model/provider: %+v", u)
	}
}
