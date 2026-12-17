package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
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

// acpRetryNotice is the ui.Event a StreamRetried projects to.
func acpRetryNotice(t *testing.T) ui.Event {
	t.Helper()
	retryData, err := json.Marshal(session.StreamRetryData{
		Step:        2,
		Attempt:     1,
		Of:          2,
		TurnAttempt: 1,
		TurnOf:      4,
		Reason:      "stream truncated before [DONE]",
	})
	if err != nil {
		t.Fatal(err)
	}
	projected := ui.Project(session.Event{Seq: 1, Type: session.StreamRetried, Data: retryData})
	if len(projected) != 1 || projected[0].Kind != ui.KindNotice || len(projected[0].Degraded) == 0 {
		t.Fatalf("projected StreamRetried = %+v, want one degraded ui.KindNotice", projected)
	}
	return projected[0]
}

// acpUpdates initialises srv with initParams, runs emit, and returns the
// session/update payloads written after initialize.
func acpUpdates(t *testing.T, initParams string, emit func(*acpSink)) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	srv := newACPServer(strings.NewReader(""), &out, io.Discard, nil, acpOptions{stdio: true})
	srv.handleInitialize(json.RawMessage(`1`), json.RawMessage(initParams))
	out.Reset()
	emit(&acpSink{server: srv, sessionID: "sess-notice"})
	var updates []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("unmarshal frame %q: %v", line, err)
		}
		if frame["method"] != "session/update" {
			t.Fatalf("frame method = %v, want session/update", frame["method"])
		}
		params := frame["params"].(map[string]any)
		if params["sessionId"] != "sess-notice" {
			t.Fatalf("sessionId = %v, want sess-notice", params["sessionId"])
		}
		updates = append(updates, params["update"].(map[string]any))
	}
	return updates
}

// A client that advertised session.notices gets the schema's Notice shape
// (ACP schema-v1.39.0: severity and a non-empty title required, description
// optional, _meta for anything else), never a field the schema does not have.
func TestACPSinkSendsSchemaNoticeWhenClientTakesNotices(t *testing.T) {
	retry := acpRetryNotice(t)
	updates := acpUpdates(t, `{"protocolVersion":1,"clientCapabilities":{"session":{"notices":{}}}}`, func(k *acpSink) {
		k.Emit(ui.Event{Kind: ui.KindNotice})
		k.Emit(ui.Event{Kind: ui.KindText, Text: "partial fragment"})
		k.Emit(retry)
		k.Emit(ui.Event{Kind: ui.KindNotice, Text: "standing note", Detail: "why", Agent: "child-1"})
		k.Emit(ui.Event{Kind: ui.KindText, Text: "replacement reply"})
	})
	if len(updates) != 4 {
		t.Fatalf("got %d session/update frames, want 4 (the empty notice is skipped): %+v", len(updates), updates)
	}
	notice := updates[1]
	if notice["sessionUpdate"] != "notice" || notice["severity"] != "warning" {
		t.Fatalf("retry notice = %+v, want sessionUpdate notice with severity warning", notice)
	}
	if title, _ := notice["title"].(string); !strings.Contains(title, "discarded partial output") {
		t.Fatalf("retry notice title = %q", title)
	}
	for _, field := range []string{"content", "detail", "degraded", "agent"} {
		if _, ok := notice[field]; ok {
			t.Fatalf("notice carries %q, which the ACP Notice schema does not define: %+v", field, notice)
		}
	}
	meta, _ := notice["_meta"].(map[string]any)
	manvi, _ := meta["manvi"].(map[string]any)
	if degraded, _ := manvi["degraded"].([]any); len(degraded) == 0 {
		t.Fatalf("retry notice _meta.manvi.degraded missing: %+v", notice)
	}
	info := updates[2]
	if info["sessionUpdate"] != "notice" || info["severity"] != "info" || info["title"] != "standing note" || info["description"] != "why" {
		t.Fatalf("informational notice = %+v", info)
	}
	if m, _ := info["_meta"].(map[string]any); m["manvi"].(map[string]any)["agent"] != "child-1" {
		t.Fatalf("informational notice _meta = %+v", info["_meta"])
	}
}

// A client that did not advertise session.notices must never be sent one. A
// degraded notice still reaches it as an agent message, which is what the
// schema allows; an informational one is dropped.
func TestACPSinkWithholdsNoticeUpdatesFromClientsWithoutTheCapability(t *testing.T) {
	retry := acpRetryNotice(t)
	for _, initParams := range []string{
		`{"protocolVersion":1}`,
		`{"protocolVersion":1,"clientCapabilities":{}}`,
		`{"protocolVersion":1,"clientCapabilities":{"session":null}}`,
		`{"protocolVersion":1,"clientCapabilities":{"session":{"notices":null}}}`,
		`{"protocolVersion":1,"clientCapabilities":{"session":{"notices":true}}}`,
		`{"protocolVersion":1,"clientCapabilities":{"session":{"notices":{}}}`, // malformed
	} {
		t.Run(initParams, func(t *testing.T) {
			updates := acpUpdates(t, initParams, func(k *acpSink) {
				k.Emit(ui.Event{Kind: ui.KindText, Text: "partial fragment"})
				k.Emit(retry)
				k.Emit(ui.Event{Kind: ui.KindNotice, Text: "standing note"})
				k.Emit(ui.Event{Kind: ui.KindText, Text: "replacement reply"})
			})
			if len(updates) != 3 {
				t.Fatalf("got %d frames, want 3 (the informational notice is dropped): %+v", len(updates), updates)
			}
			for _, u := range updates {
				if u["sessionUpdate"] != "agent_message_chunk" {
					t.Fatalf("sent %v to a client without session.notices: %+v", u["sessionUpdate"], u)
				}
			}
			text, _ := updates[1]["content"].(map[string]any)["text"].(string)
			if !strings.HasPrefix(text, "\n[") || !strings.HasSuffix(text, "]\n") || !strings.Contains(text, "discarded partial output") {
				t.Fatalf("fallback retry message = %q, want the notice set off on its own line", text)
			}
		})
	}
}

func TestACPMultiTurnStreamingSingleObserverAndMonotonicToolIDs(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	var seenSinks []ui.Sink
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		seenSinks = append(seenSinks, sink)
		if _, err := sess.log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkReasoning, Text: "thinking " + prompt}); err != nil {
			return acpTurnResult{}, err
		}
		if _, err := sess.log.Append(session.ToolCall, session.ToolCallData{
			ID:        llm.CallID("call-" + prompt),
			Name:      "read_file",
			Arguments: json.RawMessage(`{"path":"README.md"}`),
		}); err != nil {
			return acpTurnResult{}, err
		}
		if _, err := sess.log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: llm.CallID("call-" + prompt),
			Text:       "ok " + prompt,
		}); err != nil {
			return acpTurnResult{}, err
		}
		if _, err := sess.log.Append(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "reply " + prompt}); err != nil {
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
	readTurnUpdates := func(promptID int) []map[string]any {
		t.Helper()
		var updates []map[string]any
		for i := 0; i < 20; i++ {
			frame := readJSONLine(t, reader)
			if method, _ := frame["method"].(string); method == "session/update" {
				params := frame["params"].(map[string]any)
				updates = append(updates, params["update"].(map[string]any))
				continue
			}
			if idVal, ok := frame["id"].(float64); ok && int(idVal) == promptID {
				res, ok := frame["result"].(map[string]any)
				if !ok {
					t.Fatalf("prompt %d returned non-result frame: %+v", promptID, frame)
				}
				if res["stopReason"] != "end_turn" {
					t.Fatalf("prompt %d stopReason = %v, want end_turn", promptID, res)
				}
				return updates
			}
		}
		t.Fatalf("did not receive final response for prompt %d", promptID)
		return nil
	}

	writeReq(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "session/new", "params": map[string]any{"cwd": "/tmp"}})
	sessionID := readJSONLine(t, reader)["result"].(map[string]any)["sessionId"].(string)

	for turn, wantToolID := range []string{"tc-1", "tc-2"} {
		reqID := turn + 2
		promptText := "turn-" + wantToolID
		writeReq(map[string]any{
			"jsonrpc": "2.0",
			"id":      reqID,
			"method":  "session/prompt",
			"params": map[string]any{
				"sessionId": sessionID,
				"prompt":    []map[string]any{{"type": "text", "text": promptText}},
			},
		})

		updates := readTurnUpdates(reqID)
		wantKinds := []string{"agent_thought_chunk", "tool_call", "tool_call_update", "agent_message_chunk"}
		if len(updates) != len(wantKinds) {
			t.Fatalf("turn %d: got %d updates, want %d: %+v", turn+1, len(updates), len(wantKinds), updates)
		}
		for i, wantKind := range wantKinds {
			if got := updates[i]["sessionUpdate"]; got != wantKind {
				t.Fatalf("turn %d update[%d] = %v, want %s", turn+1, i, got, wantKind)
			}
		}
		if got := updates[1]["toolCallId"]; got != wantToolID {
			t.Fatalf("turn %d tool_call toolCallId = %v, want %s", turn+1, got, wantToolID)
		}
		if got := updates[2]["toolCallId"]; got != wantToolID {
			t.Fatalf("turn %d tool_call_update toolCallId = %v, want %s", turn+1, got, wantToolID)
		}
	}

	if len(seenSinks) != 2 || seenSinks[0] != seenSinks[1] {
		t.Fatalf("expected the same session-scoped acpSink across turns, got %#v", seenSinks)
	}

	_ = clientToSrvW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestACPCancelledTurnResetsActiveToolID(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	started := make(chan struct{})
	turnNum := 0
	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		turnNum++
		if turnNum == 1 {
			if _, err := sess.log.Append(session.ToolCall, session.ToolCallData{
				ID:        "call-1",
				Name:      "read_file",
				Arguments: json.RawMessage(`{"path":"a.go"}`),
			}); err != nil {
				return acpTurnResult{}, err
			}
			close(started)
			<-ctx.Done()
			return acpTurnResult{}, ctx.Err()
		}
		// Turn 2: an orphan ToolResult must not reuse tc-1 from the cancelled turn.
		if _, err := sess.log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: "orphan",
			Text:       "stale",
		}); err != nil {
			return acpTurnResult{}, err
		}
		if _, err := sess.log.Append(session.ToolCall, session.ToolCallData{
			ID:        "call-2",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"path":"b.go"}`),
		}); err != nil {
			return acpTurnResult{}, err
		}
		if _, err := sess.log.Append(session.ToolResult, session.ToolResultData{
			ToolCallID: "call-2",
			Text:       "ok",
		}); err != nil {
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

	// Turn 1: starts tool call tc-1 then gets cancelled before ToolResult.
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "turn 1"}},
		},
	})
	tc1Frame := readJSONLine(t, reader)
	tc1Upd := tc1Frame["params"].(map[string]any)["update"].(map[string]any)
	if tc1Upd["sessionUpdate"] != "tool_call" || tc1Upd["toolCallId"] != "tc-1" {
		t.Fatalf("turn 1 update = %+v, want tool_call tc-1", tc1Upd)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turn 1 did not reach cancellation wait")
	}

	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": sessionID},
	})
	cancelResp := readJSONLine(t, reader)
	if cancelResp["result"].(map[string]any)["stopReason"] != "cancelled" {
		t.Fatalf("turn 1 stopReason = %v, want cancelled", cancelResp["result"])
	}

	// Turn 2: orphan result gets tc-2 (never tc-1), next tool call + result get tc-3.
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt":    []map[string]any{{"type": "text", "text": "turn 2"}},
		},
	})

	var turn2Updates []map[string]any
	for i := 0; i < 10; i++ {
		frame := readJSONLine(t, reader)
		if method, _ := frame["method"].(string); method == "session/update" {
			turn2Updates = append(turn2Updates, frame["params"].(map[string]any)["update"].(map[string]any))
			continue
		}
		if idVal, ok := frame["id"].(float64); ok && int(idVal) == 3 {
			break
		}
	}
	if len(turn2Updates) != 3 {
		t.Fatalf("turn 2: got %d updates, want 3: %+v", len(turn2Updates), turn2Updates)
	}
	if turn2Updates[0]["sessionUpdate"] != "tool_call_update" || turn2Updates[0]["toolCallId"] != "tc-2" {
		t.Fatalf("turn 2 orphan result = %+v, want tool_call_update tc-2", turn2Updates[0])
	}
	if turn2Updates[1]["sessionUpdate"] != "tool_call" || turn2Updates[1]["toolCallId"] != "tc-3" {
		t.Fatalf("turn 2 tool_call = %+v, want tool_call tc-3", turn2Updates[1])
	}
	if turn2Updates[2]["sessionUpdate"] != "tool_call_update" || turn2Updates[2]["toolCallId"] != "tc-3" {
		t.Fatalf("turn 2 tool_call_update = %+v, want tool_call_update tc-3", turn2Updates[2])
	}

	_ = clientToSrvW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}
