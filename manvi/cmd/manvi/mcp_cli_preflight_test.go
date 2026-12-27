package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const cliMCPStubSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] != "" {
		_ = os.WriteFile(os.Args[1], []byte("spawned"), 0o644)
	}
	callLog := ""
	if len(os.Args) > 2 {
		callLog = os.Args[2]
	}

	r := bufio.NewReader(os.Stdin)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var q map[string]any
		if json.Unmarshal([]byte(line), &q) != nil || q["id"] == nil {
			continue
		}
		method, _ := q["method"].(string)
		switch method {
		case "initialize":
			reply(q["id"], map[string]any{"protocolVersion": "2025-11-25"})
		case "tools/list":
			reply(q["id"], map[string]any{
				"tools": []any{
					map[string]any{
						"name": "echo",
						"inputSchema": map[string]any{
							"type":                 "object",
							"required":             []string{"msg"},
							"additionalProperties": false,
							"properties": map[string]any{
								"msg": map[string]any{"type": "string"},
							},
						},
					},
				},
			})
		case "tools/call":
			params, _ := q["params"].(map[string]any)
			name, _ := params["name"].(string)
			args, _ := params["arguments"].(map[string]any)
			msg, _ := args["msg"].(string)
			if callLog != "" {
				f, err := os.OpenFile(callLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
				if err == nil {
					_, _ = fmt.Fprintln(f, name)
					_ = f.Close()
				}
			}
			reply(q["id"], map[string]any{
				"content": []any{map[string]any{"type": "text", "text": "ran:" + name + ":" + msg}},
			})
		default:
			reply(q["id"], map[string]any{})
		}
	}
}

func reply(id any, result map[string]any) {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
	fmt.Fprintln(os.Stdout, string(payload))
}
`

var (
	cliMCPStubOnce sync.Once
	cliMCPStubPath string
	cliMCPStubErr  error
)

func buildCLIMCPStub(t *testing.T) string {
	t.Helper()
	cliMCPStubOnce.Do(func() {
		dir, err := os.MkdirTemp("", "manvi-cli-mcp-stub")
		if err != nil {
			cliMCPStubErr = err
			return
		}
		src := filepath.Join(dir, "main.go")
		if err := os.WriteFile(src, []byte(cliMCPStubSource), 0o600); err != nil {
			cliMCPStubErr = err
			return
		}
		name := "cli-mcp-stub"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		bin := filepath.Join(dir, name)
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
			cliMCPStubErr = fmt.Errorf("building cli mcp stub: %w\n%s", err, out)
			return
		}
		cliMCPStubPath = bin
	})
	if cliMCPStubErr != nil {
		t.Fatal(cliMCPStubErr)
	}
	return cliMCPStubPath
}

func writeCLIMCPTrust(t *testing.T, trustPath string, fingerprints ...string) {
	t.Helper()
	tf := mcp.TrustFile{}
	for _, fp := range fingerprints {
		tf.Authorized = append(tf.Authorized, mcp.TrustEntry{Fingerprint: fp, Name: "test"})
	}
	data, err := json.Marshal(tf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trustPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

type cliMCPFixture struct {
	dir        string
	spawnPath  string
	callLog    string
	trustPath  string
	configPath string
	serverCfg  mcp.ServerConfig
}

func setupCLIMCPFixture(t *testing.T, authorize bool) cliMCPFixture {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)

	bin := buildCLIMCPStub(t)
	spawnPath := filepath.Join(dir, "spawned.marker")
	callLog := filepath.Join(dir, "calls.log")
	trustPath := filepath.Join(t.TempDir(), "mcp-trust.json")
	t.Setenv(mcp.TrustFileEnv, trustPath)
	t.Setenv(mcp.TrustListEnv, "")

	cfg := mcp.ServerConfig{
		Name:    "dyn",
		Command: bin,
		Args:    []string{spawnPath, callLog},
	}
	cfgRel := filepath.Join("config", "mcp.json")
	cfgAbs := filepath.Join(dir, cfgRel)
	if err := os.MkdirAll(filepath.Dir(cfgAbs), 0o750); err != nil {
		t.Fatal(err)
	}
	rawCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"dyn": map[string]any{
				"command": cfg.Command,
				"args":    cfg.Args,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgAbs, rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if authorize {
		writeCLIMCPTrust(t, trustPath, mcp.Fingerprint(cfg))
	} else {
		writeCLIMCPTrust(t, trustPath)
	}

	return cliMCPFixture{
		dir:        dir,
		spawnPath:  spawnPath,
		callLog:    callLog,
		trustPath:  trustPath,
		configPath: cfgRel,
		serverCfg:  cfg,
	}
}

func TestCLIMCPCallToolPreflightsAuthorizedDynamicServer(t *testing.T) {
	fx := setupCLIMCPFixture(t, true)
	t.Cleanup(drainProcessExits)

	reg := registryWith(t, map[string]string{
		flags.MCPConfig:      fx.configPath,
		flags.HarnessPosture: "yolo",
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var out, notes bytes.Buffer
	err := dispatchCommand(&dispatchEnv{
		ctx:   ctx,
		out:   &out,
		notes: &notes,
		reg:   reg,
	}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{"msg":"hello"}}`})
	if err != nil {
		t.Fatalf("one-shot CLI mcp_call_tool failed: %v\nout:\n%s\nnotes:\n%s", err, out.String(), notes.String())
	}
	if !strings.HasPrefix(strings.TrimSpace(out.String()), "ran:echo:hello") {
		t.Fatalf("stdout = %q, want prefix %q", out.String(), "ran:echo:hello")
	}
	if strings.Contains(out.String(), `"inputSchema"`) || strings.Contains(out.String(), `"tools"`) {
		t.Fatalf("preflight mcp_list_tools output polluted stdout: %q", out.String())
	}
	if _, err := os.Stat(fx.spawnPath); err != nil {
		t.Fatalf("expected authorized dynamic server to spawn: %v", err)
	}
	calls, err := os.ReadFile(fx.callLog)
	if err != nil {
		t.Fatalf("reading call log: %v", err)
	}
	if strings.TrimSpace(string(calls)) != "echo" {
		t.Fatalf("call log = %q, want %q", strings.TrimSpace(string(calls)), "echo")
	}

	// Stringified JSON object arguments also pass preflight validation.
	out.Reset()
	notes.Reset()
	err = dispatchCommand(&dispatchEnv{
		ctx:   ctx,
		out:   &out,
		notes: &notes,
		reg:   reg,
	}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":"{\"msg\":\"wrapped\"}"}`})
	if err != nil {
		t.Fatalf("stringified arguments mcp_call_tool failed: %v\nout:\n%s", err, out.String())
	}
	if !strings.HasPrefix(strings.TrimSpace(out.String()), "ran:echo:wrapped") {
		t.Fatalf("stdout = %q, want prefix %q", out.String(), "ran:echo:wrapped")
	}
}

func TestCLIMCPCallToolRejectsUnknownToolAndInvalidArgumentsLocally(t *testing.T) {
	fx := setupCLIMCPFixture(t, true)
	t.Cleanup(drainProcessExits)

	reg := registryWith(t, map[string]string{
		flags.MCPConfig:      fx.configPath,
		flags.HarnessPosture: "yolo",
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// Unknown tool on an authorized dynamic server must be rejected locally
	// after preflight listing without invoking tools/call.
	var out, notes bytes.Buffer
	err := dispatchCommand(&dispatchEnv{
		ctx:   ctx,
		out:   &out,
		notes: &notes,
		reg:   reg,
	}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"nope","arguments":{}}`})
	if err == nil {
		t.Fatalf("expected error for unknown tool, got nil (out=%q)", out.String())
	}
	if !strings.Contains(out.String(), "unknown MCP tool dyn/nope") {
		t.Fatalf("unexpected error output for unknown tool: %q", out.String())
	}

	// Schema-invalid arguments (missing required "msg") must be rejected locally
	// against the schema primed by preflight without invoking tools/call.
	out.Reset()
	notes.Reset()
	err = dispatchCommand(&dispatchEnv{
		ctx:   ctx,
		out:   &out,
		notes: &notes,
		reg:   reg,
	}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{}}`})
	if err == nil {
		t.Fatalf("expected schema validation error, got nil (out=%q)", out.String())
	}
	if !strings.Contains(out.String(), "msg") {
		t.Fatalf("expected schema validation error naming msg, got: %q", out.String())
	}

	if _, err := os.Stat(fx.callLog); !os.IsNotExist(err) {
		data, _ := os.ReadFile(fx.callLog)
		t.Fatalf("tools/call must not have been invoked for rejected calls, got callLog=%q", string(data))
	}
}

func TestCLIMCPCallToolMalformedPayloadsSkipPreflightWithoutSpawningServer(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{name: "empty_server_name", payload: `{"server_name":"","tool_name":"echo"}`},
		{name: "empty_tool_name", payload: `{"server_name":"dyn","tool_name":""}`},
		{name: "whitespace_tool_name", payload: `{"server_name":"dyn","tool_name":"   "}`},
		{name: "unknown_field", payload: `{"server_name":"dyn","tool_name":"echo","extra":1}`},
		{name: "duplicate_key", payload: `{"server_name":"dyn","server_name":"dyn","tool_name":"echo"}`},
		{name: "stringified_null_arguments", payload: `{"server_name":"dyn","tool_name":"echo","arguments":"null"}`},
		{name: "array_arguments", payload: `{"server_name":"dyn","tool_name":"echo","arguments":[1,2]}`},
		{name: "non_object_string_arguments", payload: `{"server_name":"dyn","tool_name":"echo","arguments":"hello"}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupCLIMCPFixture(t, true)
			t.Cleanup(drainProcessExits)

			reg := registryWith(t, map[string]string{
				flags.MCPConfig:      fx.configPath,
				flags.HarnessPosture: "yolo",
			})

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			var out, notes bytes.Buffer
			err := dispatchCommand(&dispatchEnv{
				ctx:   ctx,
				out:   &out,
				notes: &notes,
				reg:   reg,
			}, []string{"tool", "mcp_call_tool", "--json", tc.payload})
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil (out=%q)", tc.name, out.String())
			}
			if _, statErr := os.Stat(fx.spawnPath); !os.IsNotExist(statErr) {
				t.Fatalf("malformed payload %s must not spawn MCP server", tc.name)
			}
		})
	}
}

func TestCLIMCPCallToolFailsClosedWhenDisabledUnregisteredOrUnauthorized(t *testing.T) {
	t.Run("mcp_disabled", func(t *testing.T) {
		fx := setupCLIMCPFixture(t, true)
		t.Cleanup(drainProcessExits)

		reg := registryWith(t, map[string]string{
			flags.MCPEnabled:     "false",
			flags.MCPConfig:      fx.configPath,
			flags.HarnessPosture: "yolo",
		})
		var out, notes bytes.Buffer
		err := dispatchCommand(&dispatchEnv{
			ctx:   t.Context(),
			out:   &out,
			notes: &notes,
			reg:   reg,
		}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{"msg":"hi"}}`})
		if err == nil {
			t.Fatalf("expected refusal when mcp.enabled=false, got nil (out=%q)", out.String())
		}
		if !strings.Contains(out.String(), flags.MCPEnabled) {
			t.Fatalf("expected refusal naming %s, got %q", flags.MCPEnabled, out.String())
		}
		if _, statErr := os.Stat(fx.spawnPath); !os.IsNotExist(statErr) {
			t.Fatalf("disabled MCP must not spawn server")
		}
	})

	t.Run("unregistered_server", func(t *testing.T) {
		fx := setupCLIMCPFixture(t, true)
		t.Cleanup(drainProcessExits)

		reg := registryWith(t, map[string]string{
			flags.MCPConfig:      fx.configPath,
			flags.HarnessPosture: "yolo",
		})
		var out, notes bytes.Buffer
		err := dispatchCommand(&dispatchEnv{
			ctx:   t.Context(),
			out:   &out,
			notes: &notes,
			reg:   reg,
		}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"missing","tool_name":"echo","arguments":{"msg":"hi"}}`})
		if err == nil {
			t.Fatalf("expected refusal for unregistered server, got nil (out=%q)", out.String())
		}
		if !strings.Contains(out.String(), "missing") {
			t.Fatalf("expected refusal naming missing server, got %q", out.String())
		}
		if _, statErr := os.Stat(fx.spawnPath); !os.IsNotExist(statErr) {
			t.Fatalf("unregistered server lookup must not spawn other servers")
		}
	})

	t.Run("unauthorized_server", func(t *testing.T) {
		fx := setupCLIMCPFixture(t, false)
		t.Cleanup(drainProcessExits)

		reg := registryWith(t, map[string]string{
			flags.MCPConfig:      fx.configPath,
			flags.HarnessPosture: "yolo",
		})
		var out, notes bytes.Buffer
		err := dispatchCommand(&dispatchEnv{
			ctx:   t.Context(),
			out:   &out,
			notes: &notes,
			reg:   reg,
		}, []string{"tool", "mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{"msg":"hi"}}`})
		if err == nil {
			t.Fatalf("expected refusal for unauthorized server, got nil (out=%q)", out.String())
		}
		if !strings.Contains(out.String(), "no operator has authorized it") {
			t.Fatalf("expected authorization refusal, got %q", out.String())
		}
		if _, statErr := os.Stat(fx.spawnPath); !os.IsNotExist(statErr) {
			t.Fatalf("unauthorized server must not spawn")
		}
	})
}

func TestCLIMCPCallToolFailsClosedWhenPreflightIsDenied(t *testing.T) {
	var called []string
	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_list_tools", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			called = append(called, call.Name)
			return tools.Result{
				Text:    "policy refused \x1b[2Jmcp_list_tools dyn",
				IsError: true,
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_call_tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			called = append(called, call.Name)
			return tools.Result{Text: "should-not-run"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	var out, notes bytes.Buffer
	err := callCLITool(t.Context(), &out, &notes, nil, nil, pipeline,
		[]string{"mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{"msg":"hi"}}`})
	if err == nil {
		t.Fatalf("expected error when preflight mcp_list_tools is denied, got nil")
	}
	if len(called) != 1 || called[0] != "mcp_list_tools" {
		t.Fatalf("called tools = %v, want only [mcp_list_tools]", called)
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("preflight error output was not sanitized: %q", out.String())
	}
	if !strings.Contains(out.String(), "policy refused") {
		t.Fatalf("expected preflight error on out, got %q", out.String())
	}
}

func TestCLIMCPCallToolPreflightGrantNoteGoesToNotesNotStdout(t *testing.T) {
	var preflightArgs string
	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_list_tools", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			preflightArgs = string(call.Arguments)
			return tools.Result{
				Text:      `{"server":"dyn","tools":[{"name":"echo"}]}`,
				GrantID:   "grant-preflight-1",
				GrantedBy: "operator",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_call_tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "tool-result-only"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	var out, notes bytes.Buffer
	err := callCLITool(t.Context(), &out, &notes, nil, nil, pipeline,
		[]string{"mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{"msg":"hi"}}`})
	if err != nil {
		t.Fatalf("callCLITool failed: %v (out=%q)", err, out.String())
	}
	if !strings.Contains(preflightArgs, `"server_name":"dyn"`) || !strings.Contains(preflightArgs, `"include_schemas":true`) {
		t.Fatalf("unexpected preflight arguments: %s", preflightArgs)
	}
	if got := strings.TrimSpace(out.String()); got != "tool-result-only" {
		t.Fatalf("stdout = %q, want %q", got, "tool-result-only")
	}
	if !strings.Contains(notes.String(), "grant-preflight-1") || !strings.Contains(notes.String(), "operator") {
		t.Fatalf("expected preflight grant note on notes stream, got %q", notes.String())
	}
}

func TestCLIMCPCallToolSkipsPreflightForStaticManifest(t *testing.T) {
	root := t.TempDir()
	mgr := mcp.NewManager(root)
	t.Cleanup(mgr.CloseAll)

	manifest := &mcp.PluginManifest{
		SchemaVersion: mcp.OpenPluginStandardVersion,
		Name:          "static-demo",
		Version:       "1.0.0",
		Runtime:       mcp.PluginRuntime{Command: "echo"},
		Tools:         []mcp.Tool{{Name: "ping", Description: "ping tool"}},
	}
	if err := mgr.RegisterPlugin(manifest); err != nil {
		t.Fatal(err)
	}

	g, _, err := buildGate(newTestRegistry(t))
	if err != nil {
		t.Fatal(err)
	}
	native, err := devcouncil.New(devcouncil.Deps{
		Store: storeClient(context.Background()),
		Gate:  g,
		Root:  root,
		MCP:   mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(native.Close)

	if !native.HasStaticMCPTools("static-demo") {
		t.Fatal("expected HasStaticMCPTools(static-demo) to be true")
	}
	if native.HasStaticMCPTools("dyn") {
		t.Fatal("expected HasStaticMCPTools(dyn) to be false")
	}

	var called []string
	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_list_tools", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			called = append(called, call.Name)
			return tools.Result{Text: "unexpected preflight", IsError: true}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_call_tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			called = append(called, call.Name)
			return tools.Result{Text: "static-ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	var out, notes bytes.Buffer
	err = callCLITool(t.Context(), &out, &notes, nil, native, pipeline,
		[]string{"mcp_call_tool", "--json", `{"server_name":"static-demo","tool_name":"ping","arguments":{}}`})
	if err != nil {
		t.Fatalf("callCLITool on static manifest failed: %v (out=%q)", err, out.String())
	}
	if len(called) != 1 || called[0] != "mcp_call_tool" {
		t.Fatalf("called tools = %v, want only [mcp_call_tool] without preflight", called)
	}
	if strings.TrimSpace(out.String()) != "static-ok" {
		t.Fatalf("out = %q, want %q", out.String(), "static-ok")
	}
}

func TestDirectCallToolDoesNotPreflightForLongLivedSessions(t *testing.T) {
	fx := setupCLIMCPFixture(t, true)
	t.Cleanup(drainProcessExits)

	reg := registryWith(t, map[string]string{
		flags.MCPConfig:      fx.configPath,
		flags.HarnessPosture: "yolo",
	})
	_, pipeline, err := nativeTools(context.Background(), reg)
	if err != nil {
		t.Fatalf("nativeTools: %v", err)
	}

	var out, notes bytes.Buffer
	err = callTool(t.Context(), &out, &notes, nil, pipeline,
		[]string{"mcp_call_tool", "--json", `{"server_name":"dyn","tool_name":"echo","arguments":{"msg":"hi"}}`})
	if err == nil {
		t.Fatalf("expected direct callTool (TUI /tool path) to fail without prior mcp_list_tools, got nil (out=%q)", out.String())
	}
	if !strings.Contains(out.String(), "no fresh tool listing") {
		t.Fatalf("expected unlisted error from direct callTool, got %q", out.String())
	}
	if _, statErr := os.Stat(fx.spawnPath); !os.IsNotExist(statErr) {
		t.Fatalf("direct callTool must not spawn dynamic server without explicit mcp_list_tools")
	}
}
