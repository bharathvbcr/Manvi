package codingagent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCodexLaunchArgsWithModel(t *testing.T) {
	args, err := codexLaunchArgsWithModel(nil, "o3-mini")
	if err != nil {
		t.Fatalf("codexLaunchArgsWithModel: %v", err)
	}
	want := []string{"-c", `model="o3-mini"`, "app-server"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %v, want %v", args, want)
	}

	if _, err := codexLaunchArgsWithModel(nil, "bad\x00model"); err == nil {
		t.Fatal("expected error for non-opaque model")
	}
}

func TestStartClaudeForwardsModelAndDecodesTokensAndSteps(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude-fixture-model-telemetry")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, bin); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	// Verify startClaude passes --model to the spawned process and decodes
	// usage + num_turns onto the completion Event.
	var capturedArgs []string
	argv := func(mode, session string) []string {
		return append([]string{"-test.run=^TestClaudeModelTelemetryChild$", "--", "claude-model-telemetry"}, claudeArgs(mode, session)...)
	}
	argsFile := filepath.Join(dir, "argv.json")
	sess, err := startClaude(context.Background(), Options{
		Provider: "claude",
		Program:  exe,
		Cwd:      dir,
		Mode:     "preapproved",
		Model:    "claude-sonnet-4-6",
		ExtraEnv: []string{"MANVI_TEST_ARGV_FILE=" + argsFile},
	}, argv)
	if err != nil {
		t.Fatalf("startClaude: %v", err)
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if err := sess.StartTurn(context.Background(), "hello"); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var final Event
	for {
		ev, err := sess.Next(context.Background())
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ev.Status != "" {
			final = ev
			break
		}
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured argv: %v", err)
	}
	if err := json.Unmarshal(rawArgs, &capturedArgs); err != nil {
		t.Fatalf("unmarshal argv: %v", err)
	}
	idx := slices.Index(capturedArgs, "--model")
	if idx < 0 || idx+1 >= len(capturedArgs) || capturedArgs[idx+1] != "claude-sonnet-4-6" {
		t.Fatalf("captured argv missing --model claude-sonnet-4-6: %v", capturedArgs)
	}
	if sess.Effective().Model != "claude-sonnet-4-6" {
		t.Fatalf("Effective().Model = %q, want claude-sonnet-4-6", sess.Effective().Model)
	}
	// 1000 input + 200 cache_creation + 300 cache_read = 1500 prompt tokens.
	if final.PromptTokens != 1500 || final.OutputTokens != 420 || final.Steps != 4 {
		t.Fatalf("completion event telemetry = (prompt=%d, output=%d, steps=%d), want (1500, 420, 4)",
			final.PromptTokens, final.OutputTokens, final.Steps)
	}
	if final.CostUSD != 0.0321 {
		t.Fatalf("CostUSD = %v, want 0.0321", final.CostUSD)
	}
}

func TestClaudeModelTelemetryChild(t *testing.T) {
	if !slices.Contains(os.Args, "claude-model-telemetry") {
		return
	}
	if p := os.Getenv("MANVI_TEST_ARGV_FILE"); p != "" {
		raw, _ := json.Marshal(os.Args)
		_ = os.WriteFile(p, raw, 0o600)
	}
	session := sessionArg()
	model := "default-model"
	for i := 0; i < len(os.Args)-1; i++ {
		if os.Args[i] == "--model" {
			model = os.Args[i+1]
		}
	}
	cwd, _ := os.Getwd()
	// Wait for initialize control_request on stdin.
	var line string
	buf := make([]byte, 4096)
	n, _ := os.Stdin.Read(buf)
	line = string(buf[:n])
	if !strings.Contains(line, "manvi_initialize") {
		os.Exit(2)
	}
	initReply, _ := json.Marshal(map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": "manvi_initialize",
			"response": map[string]any{
				"pid":                     os.Getpid(),
				"current_permission_mode": "dontAsk",
				"account":                 map[string]any{"apiProvider": "firstParty"},
			},
		},
	})
	_, _ = os.Stdout.Write(append(initReply, '\n'))

	// Wait for user turn frame.
	_, _ = os.Stdin.Read(buf)
	emit := func(v any) {
		raw, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(raw, '\n'))
	}
	emit(map[string]any{
		"type":                "system",
		"subtype":             "init",
		"session_id":          session,
		"cwd":                 cwd,
		"model":               model,
		"permissionMode":      "dontAsk",
		"claude_code_version": fixtureBuild,
	})
	emit(map[string]any{
		"type":       "assistant",
		"session_id": session,
		"message": map[string]any{
			"id":      "msg-1",
			"content": []map[string]any{{"type": "text", "text": "done"}},
		},
	})
	emit(map[string]any{
		"type":           "result",
		"subtype":        "success",
		"session_id":     session,
		"is_error":       false,
		"result":         "done",
		"total_cost_usd": 0.0321,
		"num_turns":      4,
		"usage": map[string]any{
			"input_tokens":                1000,
			"cache_creation_input_tokens": 200,
			"cache_read_input_tokens":     300,
			"output_tokens":               420,
		},
	})
	os.Exit(0)
}

func TestStartCodexForwardsModelAndDecodesTokensAndSteps(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(dir, "codex-argv.json")
	launchArgs, err := codexLaunchArgsWithModel(nil, "o3-mini")
	if err != nil {
		t.Fatal(err)
	}
	childArgs := append([]string{"-test.run=^TestCodexModelTelemetryChild$", "--", "codex-model-telemetry"}, launchArgs...)
	sess, err := startCodex(context.Background(), Options{
		Provider: "codex",
		Program:  exe,
		Cwd:      dir,
		Mode:     "preapproved",
		Model:    "o3-mini",
		ExtraEnv: []string{"MANVI_TEST_ARGV_FILE=" + argsFile},
	}, childArgs)
	if err != nil {
		t.Fatalf("startCodex: %v", err)
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(context.Background()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if sess.Effective().Model != "o3-mini" {
		t.Fatalf("Effective().Model = %q, want o3-mini", sess.Effective().Model)
	}
	if err := sess.StartTurn(context.Background(), "fix bug"); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	var final Event
	var sawUsageEvent bool
	for {
		ev, err := sess.Next(context.Background())
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ev.PromptTokens > 0 && ev.Status == "" {
			sawUsageEvent = true
		}
		if ev.Status != "" {
			final = ev
			break
		}
	}
	if !sawUsageEvent {
		t.Error("expected intermediate tokenUsage event from thread/tokenUsage/updated")
	}
	if final.PromptTokens != 2400 || final.OutputTokens != 610 || final.Steps != 2 {
		t.Fatalf("completion event telemetry = (prompt=%d, output=%d, steps=%d), want (2400, 610, 2)",
			final.PromptTokens, final.OutputTokens, final.Steps)
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read captured argv: %v", err)
	}
	if !strings.Contains(string(rawArgs), `model=\"o3-mini\"`) {
		t.Fatalf("captured argv missing -c model=\"o3-mini\": %s", string(rawArgs))
	}
}

func TestCodexModelTelemetryChild(t *testing.T) {
	if !slices.Contains(os.Args, "codex-model-telemetry") {
		return
	}
	if p := os.Getenv("MANVI_TEST_ARGV_FILE"); p != "" {
		raw, _ := json.Marshal(os.Args)
		_ = os.WriteFile(p, raw, 0o600)
	}
	dec := json.NewDecoder(os.Stdin)
	emit := func(v any) {
		raw, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(raw, '\n'))
	}
	for {
		var in struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := dec.Decode(&in); err != nil {
			os.Exit(0)
		}
		switch in.Method {
		case "initialize":
			emit(map[string]any{
				"id": in.ID,
				"result": map[string]any{
					"userAgent":  "codex-fixture/1",
					"platformOs": "linux",
				},
			})
		case "thread/start":
			var p struct {
				Cwd      string `json:"cwd"`
				Approval string `json:"approvalPolicy"`
				Reviewer string `json:"approvalsReviewer"`
				Model    string `json:"model"`
			}
			_ = json.Unmarshal(in.Params, &p)
			model := p.Model
			if model == "" {
				model = "fallback-codex-model"
			}
			emit(map[string]any{
				"id": in.ID,
				"result": map[string]any{
					"cwd":               p.Cwd,
					"approvalPolicy":    p.Approval,
					"approvalsReviewer": p.Reviewer,
					"sandbox":           map[string]any{"type": "workspaceWrite", "networkAccess": false},
					"model":             model,
					"modelProvider":     "openai",
					"thread":            map[string]any{"id": "thread-1", "cwd": p.Cwd, "ephemeral": true},
				},
			})
		case "turn/start":
			emit(map[string]any{
				"id":     in.ID,
				"result": map[string]any{"turn": map[string]any{"id": "turn-1", "status": "inProgress"}},
			})
			emit(map[string]any{
				"method": "turn/started",
				"params": map[string]any{"threadId": "thread-1", "turn": map[string]any{"id": "turn-1", "status": "inProgress"}},
			})
			emit(map[string]any{
				"method": "item/completed",
				"params": map[string]any{"threadId": "thread-1", "turnId": "turn-1", "item": map[string]any{"id": "cmd-1", "type": "commandExecution", "status": "completed"}},
			})
			emit(map[string]any{
				"method": "item/completed",
				"params": map[string]any{"threadId": "thread-1", "turnId": "turn-1", "item": map[string]any{"id": "msg-1", "type": "agentMessage", "text": "fixed"}},
			})
			emit(map[string]any{
				"method": "thread/tokenUsage/updated",
				"params": map[string]any{
					"threadId": "thread-1",
					"turnId":   "turn-1",
					"tokenUsage": map[string]any{
						"total": map[string]any{
							"inputTokens":  2400,
							"outputTokens": 610,
						},
					},
				},
			})
			emit(map[string]any{
				"method": "turn/completed",
				"params": map[string]any{
					"threadId": "thread-1",
					"turn":     map[string]any{"id": "turn-1", "status": "completed"},
				},
			})
		}
	}
}
