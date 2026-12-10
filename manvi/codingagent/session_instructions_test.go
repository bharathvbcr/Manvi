package codingagent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSessionInstructionsValidationFailsBeforeStart(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	cases := map[string]string{
		"nul":      "rule\x00bad",
		"utf8":     string([]byte{0xff, 0xfe}),
		"too-long": strings.Repeat("a", MaxTurnBytes+1),
	}
	for name, bad := range cases {
		t.Run("codex/"+name, func(t *testing.T) {
			_, err := StartCodex(context.Background(), Options{Provider: "codex", Program: bin, Cwd: root, Mode: "inspect", SessionInstructions: bad})
			if err == nil || !NoProcessStarted(err) {
				t.Fatalf("StartCodex = %v (NoProcessStarted=%v), want beforeStart error", err, NoProcessStarted(err))
			}
		})
		t.Run("claude/"+name, func(t *testing.T) {
			_, err := StartClaude(context.Background(), Options{Provider: "claude", Program: bin, Cwd: root, Mode: "inspect", SessionInstructions: bad})
			if err == nil || !NoProcessStarted(err) {
				t.Fatalf("StartClaude = %v (NoProcessStarted=%v), want beforeStart error", err, NoProcessStarted(err))
			}
		})
		t.Run("agy/"+name, func(t *testing.T) {
			_, err := StartAgy(context.Background(), Options{Provider: "agy", Program: bin, Cwd: root, Mode: "inspect", SessionInstructions: bad})
			if err == nil || !NoProcessStarted(err) {
				t.Fatalf("StartAgy = %v (NoProcessStarted=%v), want beforeStart error", err, NoProcessStarted(err))
			}
		})
	}
}

func TestSessionInstructionsChild(t *testing.T) {
	mode := os.Getenv("MANVI_SI_CHILD_MODE")
	if mode == "" {
		return
	}
	outPath := os.Getenv("MANVI_SI_CAPTURE_OUT")
	emit := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	switch mode {
	case "claude-args":
		if slices.Contains(os.Args, "--version") {
			fmt.Println("2.1.328 (Claude Code)")
			os.Exit(0)
		}
		if outPath != "" {
			raw, _ := json.Marshal(os.Args)
			_ = os.WriteFile(outPath, raw, 0o600)
		}
		scan := bufio.NewScanner(os.Stdin)
		for scan.Scan() {
			var in struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
			}
			_ = json.Unmarshal(scan.Bytes(), &in)
			if in.Type == "control_request" {
				emit(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{"pid":%d,"current_permission_mode":"plan","account":{"apiProvider":"anthropic","subscriptionType":"pro"}}}}`, in.RequestID, os.Getpid())
			}
		}
		os.Exit(0)
	case "codex-accept", "codex-reject":
		scan := bufio.NewScanner(os.Stdin)
		scan.Buffer(make([]byte, 4096), MaxFrameBytes+1)
		cwd := os.Getenv("MANVI_SI_CWD")
		for scan.Scan() {
			var in struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(scan.Bytes(), &in) != nil {
				os.Exit(2)
			}
			switch in.Method {
			case "initialize":
				emit(`{"id":%s,"result":{"userAgent":"codex-cli/0.153.4"}}`, in.ID)
			case "thread/start":
				if outPath != "" {
					_ = os.WriteFile(outPath, in.Params, 0o600)
				}
				if mode == "codex-reject" {
					emit(`{"id":%s,"error":{"code":-32602,"message":"rejected developerInstructions"}}`, in.ID)
					continue
				}
				emit(`{"id":%s,"result":{"cwd":%q,"approvalPolicy":"never","approvalsReviewer":"user","sandbox":{"type":"readOnly","networkAccess":false},"model":"gpt-5","modelProvider":"openai","thread":{"id":"thr-1","cwd":%q,"ephemeral":true}}}`, in.ID, cwd, cwd)
			case "turn/start":
				emit(`{"id":%s,"result":{"turn":{"id":"turn-1"}}}`, in.ID)
			}
		}
		os.Exit(0)
	case "agy-accept", "agy-reject":
		scan := bufio.NewScanner(os.Stdin)
		scan.Buffer(make([]byte, 4096), MaxFrameBytes+1)
		for scan.Scan() {
			var in struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if json.Unmarshal(scan.Bytes(), &in) != nil {
				os.Exit(2)
			}
			switch in.Method {
			case "initialize":
				emit(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server","version":"1.5.3"}}}`, in.ID)
			case "session/new":
				if outPath != "" {
					_ = os.WriteFile(outPath, in.Params, 0o600)
				}
				if mode == "agy-reject" {
					emit(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"rejected systemInstructions"}}`, in.ID)
					continue
				}
				emit(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"agy-sess-1","models":{"currentModelId":"gemini-3"},"modes":{"currentModeId":"plan","availableModes":[{"id":"plan"}]}}}`, in.ID)
			}
		}
		os.Exit(0)
	}
}

func TestSessionInstructionsClaudePassesAppendSystemPromptAndPreservesIsolation(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(t.TempDir(), "claude-args.json")
	t.Setenv("MANVI_SI_CHILD_MODE", "claude-args")
	t.Setenv("MANVI_SI_CAPTURE_OUT", capture)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	const instructions = "## house-rules\n\nKeep diffs small.\n"
	sess, err := startClaude(ctx, Options{
		Provider:            "claude",
		Program:             bin,
		Cwd:                 root,
		Mode:                "inspect",
		SessionInstructions: instructions,
	}, func(mode, session string) []string {
		return append([]string{"-test.run=^TestSessionInstructionsChild$", "--"}, claudeArgs(mode, session)...)
	})
	if err != nil {
		t.Fatalf("startClaude: %v", err)
	}
	defer func() { _, _ = sess.Close() }()
	if err := sess.Initialize(ctx); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	var gotArgs []string
	if err := json.Unmarshal(raw, &gotArgs); err != nil {
		t.Fatalf("unmarshal args: %v", err)
	}
	idx := slices.Index(gotArgs, "--append-system-prompt")
	if idx < 0 || idx+1 >= len(gotArgs) || gotArgs[idx+1] != instructions {
		t.Fatalf("missing or wrong --append-system-prompt in %v", gotArgs)
	}
	if !slices.Contains(gotArgs, "--strict-mcp-config") {
		t.Fatalf("missing --strict-mcp-config in %v", gotArgs)
	}
	srcIdx := slices.Index(gotArgs, "--setting-sources")
	if srcIdx < 0 || srcIdx+1 >= len(gotArgs) || gotArgs[srcIdx+1] != "user" {
		t.Fatalf("missing --setting-sources user in %v", gotArgs)
	}
	// Combined 128 KiB turn budget must fail closed.
	over := strings.Repeat("x", MaxTurnBytes-len(instructions)+1)
	if err := sess.StartTurn(ctx, over); err == nil {
		t.Fatal("StartTurn allowed instructions + brief over 128 KiB budget")
	}
}

func TestSessionInstructionsCodexDeliversAndFailsClosed(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const instructions = "## house-rules\n\nKeep diffs small.\n"

	t.Run("accepts-and-bounds-turn", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "codex-params.json")
		t.Setenv("MANVI_SI_CHILD_MODE", "codex-accept")
		t.Setenv("MANVI_SI_CAPTURE_OUT", capture)
		t.Setenv("MANVI_SI_CWD", root)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sess, err := openCodex(ctx, Options{
			Provider:            "codex",
			Program:             bin,
			Cwd:                 root,
			Mode:                "inspect",
			SessionInstructions: instructions,
		}, []string{"-test.run=^TestSessionInstructionsChild$"})
		if err != nil {
			t.Fatalf("openCodex: %v", err)
		}
		defer func() { _, _ = sess.Close() }()
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read capture: %v", err)
		}
		var got struct {
			DeveloperInstructions string `json:"developerInstructions"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal params: %v", err)
		}
		if got.DeveloperInstructions != instructions {
			t.Fatalf("developerInstructions = %q, want %q", got.DeveloperInstructions, instructions)
		}
		over := strings.Repeat("x", MaxTurnBytes-len(instructions)+1)
		if err := sess.StartTurn(ctx, over); err == nil {
			t.Fatal("StartTurn allowed instructions + brief over 128 KiB budget")
		}
	})

	t.Run("fails-closed-on-rejection", func(t *testing.T) {
		t.Setenv("MANVI_SI_CHILD_MODE", "codex-reject")
		t.Setenv("MANVI_SI_CWD", root)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := openCodex(ctx, Options{
			Provider:            "codex",
			Program:             bin,
			Cwd:                 root,
			Mode:                "inspect",
			SessionInstructions: instructions,
		}, []string{"-test.run=^TestSessionInstructionsChild$"}); err == nil {
			t.Fatal("openCodex succeeded when provider rejected developerInstructions")
		}
	})
}

func TestSessionInstructionsAgyDeliversAndFailsClosed(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const instructions = "## house-rules\n\nKeep diffs small.\n"

	t.Run("accepts-and-bounds-turn", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "agy-params.json")
		t.Setenv("MANVI_SI_CHILD_MODE", "agy-accept")
		t.Setenv("MANVI_SI_CAPTURE_OUT", capture)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		sess, err := openAgy(ctx, Options{
			Provider:            "agy",
			Program:             bin,
			Cwd:                 root,
			Mode:                "inspect",
			SessionInstructions: instructions,
		}, func(mode string) []string {
			return []string{"-test.run=^TestSessionInstructionsChild$"}
		})
		if err != nil {
			t.Fatalf("openAgy: %v", err)
		}
		defer func() { _, _ = sess.Close() }()
		raw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read capture: %v", err)
		}
		var got struct {
			SystemInstructions string `json:"systemInstructions"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal params: %v", err)
		}
		if got.SystemInstructions != instructions {
			t.Fatalf("systemInstructions = %q, want %q", got.SystemInstructions, instructions)
		}
		over := strings.Repeat("x", MaxTurnBytes-len(instructions)+1)
		if err := sess.StartTurn(ctx, over); err == nil {
			t.Fatal("StartTurn allowed instructions + brief over 128 KiB budget")
		}
	})

	t.Run("fails-closed-on-rejection", func(t *testing.T) {
		t.Setenv("MANVI_SI_CHILD_MODE", "agy-reject")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := openAgy(ctx, Options{
			Provider:            "agy",
			Program:             bin,
			Cwd:                 root,
			Mode:                "inspect",
			SessionInstructions: instructions,
		}, func(mode string) []string {
			return []string{"-test.run=^TestSessionInstructionsChild$"}
		}); err == nil {
			t.Fatal("openAgy succeeded when provider rejected systemInstructions")
		}
	})
}
