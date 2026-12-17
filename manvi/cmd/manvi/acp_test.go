package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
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

func TestACPSessionNewValidatesCWDAndStateDir(t *testing.T) {
	base := t.TempDir()
	missingPath := filepath.Join(base, "does-not-exist")

	regularFile := filepath.Join(base, "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	symlinkRepo := filepath.Join(base, "symlink-state-repo")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(symlinkRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	hasSymlink := os.Symlink(outside, filepath.Join(symlinkRepo, ".devcouncil")) == nil

	cases := []struct {
		name string
		cwd  string
	}{
		{"missing directory", missingPath},
		{"regular file", regularFile},
	}
	if hasSymlink {
		cases = append(cases, struct {
			name string
			cwd  string
		}{"symlinked state dir", symlinkRepo})
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		noAccess := filepath.Join(base, "inaccessible")
		if err := os.MkdirAll(noAccess, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(noAccess, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(noAccess, 0o750) }) // #nosec G302 -- restoring directory permissions for TempDir cleanup
		cases = append(cases, struct {
			name string
			cwd  string
		}{"inaccessible directory", noAccess})
	}

	t.Setenv("MANVI_STATE_DIR", "")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			srv := newACPServer(strings.NewReader(""), &out, io.Discard, nil, acpOptions{stdio: true})
			rawParams, _ := json.Marshal(map[string]any{"cwd": tc.cwd})
			srv.handleSessionNew(json.RawMessage(`1`), rawParams)

			var resp map[string]any
			if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
				t.Fatalf("unmarshal response %q: %v", out.String(), err)
			}
			errObj, ok := resp["error"].(map[string]any)
			if !ok {
				t.Fatalf("expected JSON-RPC error for %s, got %+v", tc.name, resp)
			}
			code, ok := errObj["code"].(float64)
			if !ok || int(code) != -32602 {
				t.Fatalf("error code = %v, want -32602 (%+v)", errObj["code"], errObj)
			}
			if len(srv.sessions) != 0 {
				t.Fatalf("expected 0 sessions created, got %d", len(srv.sessions))
			}
		})
	}
}

func TestACPMultiSessionCWDIsolationForToolsAndGate(t *testing.T) {
	serverDir := t.TempDir()
	dirA := t.TempDir()
	dirB := t.TempDir()

	// Anchor process projectRoot() to serverDir so any regression falling back
	// to projectRoot() will read/write serverDir instead of dirA/dirB.
	defer setProjectRootForTest(serverDir)()
	t.Setenv("MANVI_STATE_DIR", "")

	for _, entry := range []struct {
		dir     string
		content string
	}{
		{serverDir, "from-server"},
		{dirA, "from-A"},
		{dirB, "from-B"},
	} {
		if err := os.WriteFile(filepath.Join(entry.dir, "target.txt"), []byte(entry.content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	reg := newTestRegistry(t)
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, reg, acpOptions{stdio: true})
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		if err := verifyStateDirFor(sess.root); err != nil {
			return acpTurnResult{}, err
		}
		native, pipeline, err := agentTools(srv.reg, approver, sess.id, sess.root) //nolint:contextcheck // agentTools does not accept a context parameter
		if err != nil {
			return acpTurnResult{}, err
		}
		defer native.Close()

		// 1. Read target.txt relative to the session root.
		readRes := pipeline.Run(ctx, tools.Call{
			ID:        "read-1",
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"target.txt"}`),
		})
		if readRes.IsError {
			return acpTurnResult{}, io.ErrUnexpectedEOF
		}

		// 2. Write a new file inside the session root (approved via ACP permission).
		writeArgs, _ := json.Marshal(map[string]any{
			"path":    "created.txt",
			"content": "written-by-" + prompt,
		})
		writeRes := pipeline.Run(ctx, tools.Call{
			ID:        "write-1",
			Name:      "devcouncil_write_file",
			Arguments: writeArgs,
		})
		if writeRes.IsError {
			return acpTurnResult{}, io.ErrShortWrite
		}

		// 3. Gate check: verify a write targeting the server process directory
		// is blocked as outside this session's root.
		g, _, err := buildGateFor(srv.reg, sess.root)
		if err != nil {
			return acpTurnResult{}, err
		}
		dec, err := g.EvaluateWrite(filepath.Join(serverDir, "target.txt"), &dc.Task{ID: "TASK-LOCAL"}, dc.OpWrite)
		if err != nil {
			return acpTurnResult{}, err
		}
		if !dec.Blocked() {
			t.Errorf("session %s gate allowed write to serverDir %s", prompt, serverDir)
		}

		sink.Emit(ui.Event{Kind: ui.KindText, Text: readRes.Text})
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

	newSession := func(id int, cwd string) string {
		writeReq(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "session/new",
			"params":  map[string]any{"cwd": cwd},
		})
		resp := readJSONLine(t, reader)
		if resp["error"] != nil {
			t.Fatalf("session/new(%s) failed: %+v", cwd, resp)
		}
		res, ok := resp["result"].(map[string]any)
		if !ok {
			t.Fatalf("session/new(%s) missing result object: %+v", cwd, resp)
		}
		sid, ok := res["sessionId"].(string)
		if !ok {
			t.Fatalf("session/new(%s) missing sessionId: %+v", cwd, res)
		}
		return sid
	}

	runPrompt := func(id int, sessionID, text string) string {
		writeReq(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "session/prompt",
			"params": map[string]any{
				"sessionId": sessionID,
				"prompt":    []map[string]any{{"type": "text", "text": text}},
			},
		})
		var collected strings.Builder
		for {
			frame := readJSONLine(t, reader)
			if method, _ := frame["method"].(string); method == "session/request_permission" {
				writeReq(map[string]any{
					"jsonrpc": "2.0",
					"id":      frame["id"],
					"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow-once"}},
				})
				continue
			}
			if method, _ := frame["method"].(string); method == "session/update" {
				params, ok := frame["params"].(map[string]any)
				if !ok {
					t.Fatalf("session/update missing params: %+v", frame)
				}
				upd, ok := params["update"].(map[string]any)
				if !ok {
					t.Fatalf("session/update missing update: %+v", params)
				}
				if upd["sessionUpdate"] == "agent_message_chunk" {
					content, ok := upd["content"].(map[string]any)
					if !ok {
						t.Fatalf("agent_message_chunk missing content: %+v", upd)
					}
					chunk, ok := content["text"].(string)
					if !ok {
						t.Fatalf("agent_message_chunk missing text: %+v", content)
					}
					collected.WriteString(chunk)
				}
				continue
			}
			if idVal, ok := frame["id"].(float64); ok && int(idVal) == id {
				if frame["error"] != nil {
					t.Fatalf("session/prompt(%s) error: %+v", text, frame["error"])
				}
				break
			}
		}
		return collected.String()
	}

	sessA := newSession(1, dirA)
	sessB := newSession(2, dirB)

	outA := runPrompt(3, sessA, "A")
	outB := runPrompt(4, sessB, "B")

	if !strings.Contains(outA, "from-A") || strings.Contains(outA, "from-server") {
		t.Fatalf("session A read = %q, want content from dirA", outA)
	}
	if !strings.Contains(outB, "from-B") || strings.Contains(outB, "from-server") {
		t.Fatalf("session B read = %q, want content from dirB", outB)
	}

	gotA, err := os.ReadFile(filepath.Join(dirA, "created.txt")) // #nosec G304 -- reading test fixture inside t.TempDir()
	if err != nil || string(gotA) != "written-by-A" {
		t.Fatalf("dirA/created.txt = %q, err=%v; want written-by-A", string(gotA), err)
	}
	gotB, err := os.ReadFile(filepath.Join(dirB, "created.txt")) // #nosec G304 -- reading test fixture inside t.TempDir()
	if err != nil || string(gotB) != "written-by-B" {
		t.Fatalf("dirB/created.txt = %q, err=%v; want written-by-B", string(gotB), err)
	}
	if _, err := os.Stat(filepath.Join(serverDir, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("serverDir/created.txt must not be created, got err=%v", err)
	}

	_ = clientToSrvW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestACPPromptEmbeddedContextAndRejections(t *testing.T) {
	clientToSrvR, clientToSrvW := io.Pipe()
	srvToClientR, srvToClientW := io.Pipe()

	var capturedPrompt string
	turnCalls := 0
	srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
	srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
		turnCalls++
		capturedPrompt = prompt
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

	dir := t.TempDir()
	writeReq(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "session/new", "params": map[string]any{"cwd": dir}})
	newResp := readJSONLine(t, reader)
	newRes, ok := newResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("session/new missing result: %+v", newResp)
	}
	sessionID, ok := newRes["sessionId"].(string)
	if !ok {
		t.Fatalf("session/new missing sessionId: %+v", newRes)
	}

	// 1. Valid text + resource (text) + resource (utf-8 blob) + resource_link
	utf8Blob := base64.StdEncoding.EncodeToString([]byte("line from blob"))
	writeReq(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "session/prompt",
		"params": map[string]any{
			"sessionId": sessionID,
			"prompt": []map[string]any{
				{"type": "text", "text": "Review these files"},
				{
					"type": "resource",
					"resource": map[string]any{
						"uri":      "file:///repo/main.go",
						"mimeType": "text/x-go",
						"text":     "package main\nfunc main() {}",
					},
				},
				{
					"type": "resource",
					"resource": map[string]any{
						"uri":      "file:///repo/notes.txt",
						"mimeType": "text/plain",
						"blob":     utf8Blob,
					},
				},
				{
					"type":        "resource_link",
					"uri":         "file:///repo/README.md",
					"name":        "README.md",
					"mimeType":    "text/markdown",
					"description": "Project overview",
				},
			},
		},
	})
	okResp := readJSONLine(t, reader)
	if okResp["error"] != nil {
		t.Fatalf("valid embedded context prompt failed: %+v", okResp)
	}
	for _, want := range []string{
		"Review these files",
		"file:///repo/main.go",
		"package main\nfunc main() {}",
		"file:///repo/notes.txt",
		"line from blob",
		"file:///repo/README.md",
		"README.md",
		"Project overview",
	} {
		if !strings.Contains(capturedPrompt, want) {
			t.Errorf("delivered prompt missing %q:\n%s", want, capturedPrompt)
		}
	}

	// 2. Unsupported block types, binary blob, and oversized payload must return -32602.
	binaryBlob := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xff})
	oversized := strings.Repeat("a", maxACPPromptBytes+16)
	badPrompts := []struct {
		name   string
		blocks []map[string]any
	}{
		{"image block", []map[string]any{{"type": "text", "text": "hi"}, {"type": "image", "data": "abc"}}},
		{"audio block", []map[string]any{{"type": "audio", "data": "abc"}}},
		{"unknown block", []map[string]any{{"type": "video"}}},
		{"binary resource blob", []map[string]any{{"type": "resource", "resource": map[string]any{"uri": "file:///a.png", "blob": binaryBlob}}}},
		{"oversized resource", []map[string]any{{"type": "resource", "resource": map[string]any{"uri": "file:///big.txt", "text": oversized}}}},
	}
	prevCalls := turnCalls
	for i, tc := range badPrompts {
		writeReq(map[string]any{
			"jsonrpc": "2.0",
			"id":      10 + i,
			"method":  "session/prompt",
			"params": map[string]any{
				"sessionId": sessionID,
				"prompt":    tc.blocks,
			},
		})
		resp := readJSONLine(t, reader)
		errObj, ok := resp["error"].(map[string]any)
		if !ok {
			t.Fatalf("%s: expected JSON-RPC error, got %+v", tc.name, resp)
		}
		code, ok := errObj["code"].(float64)
		if !ok || int(code) != -32602 {
			t.Fatalf("%s: error code = %v, want -32602", tc.name, errObj["code"])
		}
	}
	if turnCalls != prevCalls {
		t.Fatalf("runTurn was called %d extra time(s) for rejected prompts", turnCalls-prevCalls)
	}

	_ = clientToSrvW.Close()
	if err := <-done; err != nil {
		t.Fatalf("Serve error: %v", err)
	}
}

func TestACPSensorAttachesPostTurnPolicyAndHonorsBounceLimit(t *testing.T) {
	reg := newTestRegistry(t)
	loop, b, log, registry := replayLoop(t, []replay.Turn{
		replayToolCall("c1", "write", `{"path":"a.go"}`),
		replayText("first try"),
		replayToolCall("c2", "write", `{"path":"a.go"}`),
		replayText("second try"),
		replayToolCall("c3", "write", `{"path":"a.go"}`),
		replayText("third try — must not be reached when MaxBounces=1"),
	})
	registerFakeWrite(t, registry)

	verifier := &fakeVerifier{
		report: devcouncil.PathReport{
			Verdict:  devcouncil.VerdictFailed,
			Findings: []string{"a.go: check still failing"},
			Examined: []string{"a.go"},
		},
	}

	s := buildACPSensor(verifier, log, reg, &harness.PostTurnPolicy{MaxBounces: 1})
	if s.policy == nil {
		t.Fatal("buildACPSensor did not attach postTurnPolicyFromSpec")
	}
	if err := attachSensor(b, s); err != nil {
		t.Fatal(err)
	}

	outcome, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "fix a.go"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if outcome.Bounces != 1 {
		t.Fatalf("bounces = %d, want 1 (spec MaxBounces=1)", outcome.Bounces)
	}
	if outcome.Sensor != agent.SensorFailed {
		t.Fatalf("sensor = %q, want %q", outcome.Sensor, agent.SensorFailed)
	}
	if got := textOf(outcome.Final); got != "second try" {
		t.Fatalf("final text = %q, want %q (turn should stop after 1 bounce)", got, "second try")
	}

	var out bytes.Buffer
	srv := newACPServer(strings.NewReader(""), &out, io.Discard, reg, acpOptions{stdio: true})
	srv.handleInitialize(json.RawMessage(`1`), json.RawMessage(`{"protocolVersion":1,"clientCapabilities":{"session":{"notices":{}}}}`))
	out.Reset()
	sink := &acpSink{server: srv, sessionID: "sess-bounce"}

	res, finishErr := finishACPTurn(outcome, 12, sink, nil)
	if finishErr == nil {
		t.Fatalf("expected error from finishACPTurn after exhausted bounces, got result %+v", res)
	}
	if !strings.Contains(out.String(), `"sessionUpdate":"notice"`) || !strings.Contains(out.String(), `"severity":"warning"`) {
		t.Fatalf("expected degraded warning notice in stream, got: %s", out.String())
	}
}

func TestACPDegradedOutcomesEmitNoticesAndNeverReturnEndTurn(t *testing.T) {
	cases := []struct {
		name    string
		outcome agent.Outcome
	}{
		{
			name:    "FinalEmpty",
			outcome: agent.Outcome{FinalEmpty: true, StopReason: llm.StopEndTurn},
		},
		{
			name:    "MalformedExhausted",
			outcome: agent.Outcome{Malformed: 3, MalformedExhausted: true, StopReason: llm.StopEndTurn},
		},
		{
			name:    "StopOther",
			outcome: agent.Outcome{StopReason: llm.StopOther},
		},
		{
			name:    "StopPause",
			outcome: agent.Outcome{StopReason: llm.StopPause},
		},
		{
			name:    "SensorFailed",
			outcome: agent.Outcome{Sensor: agent.SensorFailed, StopReason: llm.StopEndTurn},
		},
		{
			name:    "SensorDegraded",
			outcome: agent.Outcome{Sensor: agent.SensorDegraded, StopReason: llm.StopEndTurn},
		},
		{
			name:    "SensorInterrupted",
			outcome: agent.Outcome{Sensor: agent.SensorInterrupted, StopReason: llm.StopEndTurn},
		},
	}

	for _, withNoticeCap := range []bool{true, false} {
		mode := "fallback-client"
		initParams := map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}
		if withNoticeCap {
			mode = "notice-capable-client"
			initParams = map[string]any{
				"protocolVersion":    1,
				"clientCapabilities": map[string]any{"session": map[string]any{"notices": map[string]any{}}},
			}
		}

		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				clientToSrvR, clientToSrvW := io.Pipe()
				srvToClientR, srvToClientW := io.Pipe()

				srv := newACPServer(clientToSrvR, srvToClientW, io.Discard, nil, acpOptions{stdio: true})
				srv.runTurn = func(ctx context.Context, sess *acpSession, prompt string, sink ui.Sink, approver ui.Approver) (acpTurnResult, error) {
					return finishACPTurn(tc.outcome, 50, sink, map[string]any{"inputTokens": 10})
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

				writeReq(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": initParams})
				_ = readJSONLine(t, reader)

				writeReq(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": t.TempDir()}})
				newResp := readJSONLine(t, reader)
				newRes, ok := newResp["result"].(map[string]any)
				if !ok {
					t.Fatalf("%s: session/new missing result: %+v", tc.name, newResp)
				}
				sessionID, ok := newRes["sessionId"].(string)
				if !ok {
					t.Fatalf("%s: session/new missing sessionId: %+v", tc.name, newRes)
				}

				writeReq(map[string]any{
					"jsonrpc": "2.0",
					"id":      3,
					"method":  "session/prompt",
					"params": map[string]any{
						"sessionId": sessionID,
						"prompt":    []map[string]any{{"type": "text", "text": "run"}},
					},
				})

				var noticeUpdates []map[string]any
				var finalResp map[string]any
				for i := 0; i < 10; i++ {
					frame := readJSONLine(t, reader)
					if method, _ := frame["method"].(string); method == "session/update" {
						params, ok := frame["params"].(map[string]any)
						if !ok {
							t.Fatalf("%s: session/update missing params: %+v", tc.name, frame)
						}
						upd, ok := params["update"].(map[string]any)
						if !ok {
							t.Fatalf("%s: session/update missing update: %+v", tc.name, params)
						}
						noticeUpdates = append(noticeUpdates, upd)
						continue
					}
					if idVal, ok := frame["id"].(float64); ok && int(idVal) == 3 {
						finalResp = frame
						break
					}
				}

				if len(noticeUpdates) == 0 {
					t.Fatalf("%s: expected at least one degraded notice before session/prompt response", tc.name)
				}
				if withNoticeCap {
					foundWarning := false
					for _, upd := range noticeUpdates {
						if upd["sessionUpdate"] == "notice" && upd["severity"] == "warning" {
							foundWarning = true
							break
						}
					}
					if !foundWarning {
						t.Fatalf("%s: expected warning notice update, got %+v", tc.name, noticeUpdates)
					}
				} else {
					foundFallback := false
					for _, upd := range noticeUpdates {
						if upd["sessionUpdate"] == "agent_message_chunk" {
							foundFallback = true
							break
						}
					}
					if !foundFallback {
						t.Fatalf("%s: expected fallback agent_message_chunk notice, got %+v", tc.name, noticeUpdates)
					}
				}

				if finalResp == nil {
					t.Fatalf("%s: missing final session/prompt response", tc.name)
				}
				if res, ok := finalResp["result"].(map[string]any); ok && res["stopReason"] == "end_turn" {
					t.Fatalf("%s: returned clean end_turn: %+v", tc.name, finalResp)
				}
				errObj, ok := finalResp["error"].(map[string]any)
				if !ok {
					t.Fatalf("%s: expected JSON-RPC error response, got %+v", tc.name, finalResp)
				}
				code, ok := errObj["code"].(float64)
				if !ok || int(code) != -32000 {
					t.Fatalf("%s: error code = %v, want -32000", tc.name, errObj["code"])
				}

				_ = clientToSrvW.Close()
				if err := <-done; err != nil {
					t.Fatalf("Serve error: %v", err)
				}
			})
		}
	}
}

func TestACPTurnOutcomeStandardStopReasons(t *testing.T) {
	cases := []struct {
		name     string
		outcome  agent.Outcome
		wantStop string
	}{
		{"clean end_turn", agent.Outcome{StopReason: llm.StopEndTurn, Sensor: agent.SensorPassed}, "end_turn"},
		{"max_tokens", agent.Outcome{FinalTruncated: true, StopReason: llm.StopMaxTokens}, "max_tokens"},
		{"max_turn_requests", agent.Outcome{TruncatedBySteps: true}, "max_turn_requests"},
		{"refusal", agent.Outcome{StopReason: llm.StopRefusal}, "refusal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := acpTurnOutcome(tc.outcome)
			if err != nil {
				t.Fatalf("acpTurnOutcome(%s) unexpected error: %v", tc.name, err)
			}
			if got != tc.wantStop {
				t.Fatalf("acpTurnOutcome(%s) = %q, want %q", tc.name, got, tc.wantStop)
			}
		})
	}
}
