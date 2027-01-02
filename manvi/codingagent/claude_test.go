package codingagent

// The fixture child below speaks Claude Code's stream-json protocol back at the
// adapter. Its frames are copies of traffic recorded from the installed CLI
// (2.1.278) — the initialize reply, `system/init`, an assistant message with a
// tool_use, a `can_use_tool` control_request and a `result` — so a scenario
// that passes here is a scenario the real transport produces, not one invented
// to match the parser.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// The build the fixture claims to be. The adapter reads this from the
// executable before spawning a session and then holds the live session to it,
// so the fixture has to answer the probe and report the same string on init.
const fixtureBuild = "9.9.9-fixture"

// TestMain intercepts the adapter's `--version` probe.
//
// Without it the probe reaches Go's flag parser, which exits 2 on an unknown
// flag — so every fixture session would fail before starting, for a reason
// that looks nothing like its cause.
func TestMain(m *testing.M) {
	// A provider started by advW23Start: play it and exit, before the test
	// flags are parsed and before any test runs.
	if mode, ok := advW23ChildMode(os.Args[1:]); ok {
		os.Exit(runAdvW23Child(mode))
	}
	if isGitHooksEnvChild(os.Args[1:]) {
		os.Exit(runGitHooksEnvChild())
	}
	// A host-level test needs a native `claude` it can name in
	// MANVI_CLAUDE_BINARY — a shell wrapper is refused before launch — so it
	// links this test binary under "claude-fixture-<scenario>" (see
	// cmd/manvi managedProviderFixture). Invoked by that name, the binary
	// becomes the protocol child the adapter's own launch line (--print,
	// --session-id, ...) is meant for.
	if scenario, ok := strings.CutPrefix(filepath.Base(os.Args[0]), "claude-fixture-"); ok {
		os.Args = append([]string{os.Args[0], "-test.run=^TestClaudeProtocolChild$", "--", "claude-fixture:" + scenario}, os.Args[1:]...)
	}
	if scenario, ok := strings.CutPrefix(filepath.Base(os.Args[0]), "agy-fixture-"); ok {
		os.Args = append([]string{os.Args[0], "-test.run=^TestAgyProtocolChild$", "--", "agy-fixture:" + scenario}, os.Args[1:]...)
	}
	for _, arg := range os.Args[1:] {
		if arg == "--version" {
			dumpFixtureEnv("version")
			fmt.Println(fixtureBuild + " (Claude Code)")
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

// sessionArg reads the session identity the adapter chose out of the child's
// own argv, which is how the fixture can echo the id it is required to use.
func sessionArg() string {
	session, resume := "", ""
	for i, a := range os.Args {
		if i+1 >= len(os.Args) {
			continue
		}
		switch a {
		case "--session-id":
			session = os.Args[i+1]
		case "--resume":
			resume = os.Args[i+1]
		}
	}
	// A launch that carries both flags is a new session and a resume at once.
	if session != "" && resume != "" {
		os.Exit(9)
	}
	if resume != "" {
		return resume
	}
	return session
}

func TestClaudeProtocolChild(t *testing.T) {
	args := os.Args
	marker := ""
	for _, a := range args {
		if strings.HasPrefix(a, "claude-fixture:") {
			marker = strings.TrimPrefix(a, "claude-fixture:")
		}
	}
	if marker == "" {
		return
	}
	dumpFixtureEnv("session")
	scenario := marker
	session := sessionArg()
	if scenario == "resume" {
		sawResume := false
		for _, a := range os.Args {
			if a == "--session-id" {
				os.Exit(9)
			}
			if a == "--resume" {
				sawResume = true
			}
		}
		if !sawResume || session == "" {
			os.Exit(9)
		}
	}
	cwd, _ := os.Getwd()
	emit := func(format string, a ...any) { fmt.Printf(format+"\n", a...) }
	build := fixtureBuild
	if scenario == "drifted-build" {
		build = "0.0.1-other"
	}
	initFrame := func(mode string) {
		emit(`{"type":"system","subtype":"init","session_id":%q,"cwd":%q,"model":"claude-sonnet-5","permissionMode":%q,"claude_code_version":%q,"tools":["Bash"],"uuid":"u-init"}`, session, cwd, mode, build)
	}
	scan := bufio.NewScanner(os.Stdin)
	scan.Buffer(make([]byte, 4096), MaxFrameBytes+1)
	// userFrames counts the user frames this process was written, which is how a
	// follow-up scenario tells the turns apart and how a test learns that a
	// refused follow-up wrote nothing.
	userFrames := 0
	for scan.Scan() {
		var in struct {
			Type      string          `json:"type"`
			RequestID string          `json:"request_id"`
			Request   json.RawMessage `json:"request"`
			Response  json.RawMessage `json:"response"`
		}
		if json.Unmarshal(scan.Bytes(), &in) != nil {
			os.Exit(3)
		}
		switch in.Type {
		case "control_request":
			if scenario == "many-hooks" || scenario == "runaway-handshake" {
				hookPairs := 60 // 120 frames total (>64 old cap, within new handshake queue bound)
				if scenario == "runaway-handshake" {
					hookPairs = 300 // 600 frames total (exceeds handshake queue bound)
				}
				for i := 0; i < hookPairs; i++ {
					emit(`{"type":"system","subtype":"hook_started","session_id":%q,"hook_id":"hk-%d","hook_name":"SessionStart:startup","hook_event":"SessionStart","uuid":"u-hs-%d"}`, session, i, i)
					emit(`{"type":"system","subtype":"hook_response","session_id":%q,"hook_id":"hk-%d","hook_name":"SessionStart:startup","hook_event":"SessionStart","outcome":"success","exit_code":0,"uuid":"u-hr-%d"}`, session, i, i)
				}
			}
			pid := os.Getpid()
			if scenario == "foreign-pid" {
				pid = 1
			}
			mode := "default"
			if scenario == "widened-mode" {
				mode = "bypassPermissions"
			}
			emit(`{"type":"control_response","response":{"subtype":"success","request_id":%q,"response":{"pid":%d,"current_permission_mode":%q,"account":{"apiProvider":"firstParty","subscriptionType":"Claude Max"},"session_state":"idle"}}}`, in.RequestID, pid, mode)
		case "control_response":
			// The adapter answered a permission request. Close the turn so the
			// test can observe the decision reaching the wire.
			var decision struct {
				Response struct {
					Response struct {
						Behavior string `json:"behavior"`
					} `json:"response"`
				} `json:"response"`
			}
			_ = json.Unmarshal(scan.Bytes(), &decision)
			// Reported as an assistant message, not in the result text: a
			// completed turn's result repeats the last assistant message, and
			// the adapter deliberately does not carry that twice.
			emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_3","role":"assistant","content":[{"type":"text","text":"decision:%s"}]},"uuid":"u3"}`, session, decision.Response.Response.Behavior)
			emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"decision:%s","terminal_reason":"completed","uuid":"u-result"}`, session, decision.Response.Response.Behavior)
		case "user":
			userFrames++
			switch scenario {
			case "multiturn", "model-drift", "one-shot":
				// The recorded shape of a second turn on one process (2.1.316): every
				// user frame is answered by its own system/init, an assistant message
				// with a new id, and a result.
				model := "claude-sonnet-5"
				if scenario == "model-drift" && userFrames == 2 {
					model = "claude-other"
				}
				emit(`{"type":"system","subtype":"init","session_id":%q,"cwd":%q,"model":%q,"permissionMode":"default","claude_code_version":%q,"tools":["Bash"],"uuid":"u-init-%d"}`, session, cwd, model, build, userFrames)
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_t%d","role":"assistant","content":[{"type":"text","text":"TURN_%d"}]},"uuid":"u%d"}`, session, userFrames, userFrames, userFrames)
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"TURN_%d","terminal_reason":"completed","uuid":"u-result-%d"}`, session, userFrames, userFrames)
				if scenario == "one-shot" {
					os.Exit(0)
				}
				continue
			case "multiturn-permission":
				// Turn one completes; turn two asks for a permission and waits.
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_t%d","role":"assistant","content":[{"type":"text","text":"TURN_%d"}]},"uuid":"u%d"}`, session, userFrames, userFrames, userFrames)
				if userFrames == 1 {
					emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"TURN_1","terminal_reason":"completed","uuid":"u-result"}`, session)
				} else {
					emit(`{"type":"control_request","request_id":"req-2","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"echo hi"},"tool_use_id":"toolu_2","decision_reason_type":"rule"}}`)
				}
				continue
			case "perm-then-result":
				// A permission request that is never answered, then a successful
				// result: the turn ends with the callback still pending.
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"about to run"}]},"uuid":"u1"}`, session)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"echo hi"},"tool_use_id":"toolu_1","decision_reason_type":"rule"}}`)
				emit(`{"type":"control_request","request_id":"req-2","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"echo ho"},"tool_use_id":"toolu_2","decision_reason_type":"rule"}}`)
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"about to run","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			case "ansi-text":
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"ok \u001b]0;pwned\u0007\u001b[2J\u202eevil\u2066"}]},"uuid":"u1"}`, session)
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"ok","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			case "silent":
				// Reads user frames and never answers: a turn that stays in flight.
				continue
			case "flood":
				emit("%s", strings.Repeat("x", MaxFrameBytes+1))
				continue
			case "foreign-session":
				initFrame("default")
				emit(`{"type":"assistant","session_id":"someone-else","message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"hello"}]},"uuid":"u1"}`)
				continue
			case "foreign-cwd":
				emit(`{"type":"system","subtype":"init","session_id":%q,"cwd":"/somewhere/else","model":"claude-sonnet-5","permissionMode":"default","claude_code_version":"2.1.278","uuid":"u-init"}`, session)
				continue
			case "drifted-mode":
				initFrame("bypassPermissions")
				continue
			case "drifted-build":
				// The session answering is not the build that was recorded.
				initFrame("default")
				continue
			case "reinit":
				initFrame("default")
				initFrame("default")
				continue
			case "burst":
				initFrame("default")
				for i := 0; i < 160; i++ {
					emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_%d","role":"assistant","content":[{"type":"text","text":"bounded output\n"}]},"uuid":"u%d"}`, session, i, i)
				}
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"done","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			case "denied":
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"trying"}]},"uuid":"u1"}`, session)
				// Copied from a real 2.1.278 frame: tool_name and message are
				// siblings of subtype, and message is a plain string.
				emit(`{"type":"system","subtype":"permission_denied","tool_name":"Bash","tool_use_id":"toolu_9","decision_reason_type":"rule","message":"Claude requested permissions to use Bash, but you haven't granted it yet.","uuid":"u2","session_id":%q}`, session)
				emit(`{"type":"result","subtype":"error_during_execution","is_error":true,"session_id":%q,"result":"blocked","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			case "interrupted":
				initFrame("default")
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"stopped","terminal_reason":"aborted_tools","uuid":"u-result"}`, session)
				continue
			case "dialog":
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"asking"}]},"uuid":"u1"}`, session)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"request_user_dialog","dialog_kind":"refusal_fallback_prompt","payload":{}}}`)
				continue
			case "elicitation":
				// An MCP server asking the person for structured input. The
				// adapter reads only `subtype` before refusing, so the body
				// beyond it is illustrative, not a recorded frame.
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"asking"}]},"uuid":"u1"}`, session)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"elicitation","mcp_server_name":"fixture-mcp","message":"Which environment?"}}`)
				continue
			case "duplicate":
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},"uuid":"u1"}`, session)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"ls"},"tool_use_id":"toolu_1","decision_reason_type":"rule"}}`)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"ls"},"tool_use_id":"toolu_1","decision_reason_type":"rule"}}`)
				continue
			case "orphan-callback":
				// A permission request with no assistant message before it:
				// there is no turn identity yet, and none may be invented.
				initFrame("default")
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"ls"},"tool_use_id":"toolu_1"}}`)
				continue
			case "withdrawn":
				// The CLI offers a permission request and then withdraws it,
				// the shape it uses when the tool call stopped needing a
				// decision (for instance a rule or hook answered first).
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"about to run"}]},"uuid":"u1"}`, session)
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_2","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo hi"}}]},"uuid":"u2"}`, session)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"echo hi"},"tool_use_id":"toolu_1","decision_reason_type":"rule"}}`)
				emit(`{"type":"control_cancel_request","request_id":"req-1"}`)
				continue
			case "permission":
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"about to run"}]},"uuid":"u1"}`, session)
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_2","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo hi"}}]},"uuid":"u2"}`, session)
				emit(`{"type":"control_request","request_id":"req-1","request":{"subtype":"can_use_tool","tool_name":"Bash","display_name":"Bash","input":{"command":"echo hi"},"tool_use_id":"toolu_1","decision_reason_type":"rule"}}`)
				continue
			case "tools":
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"},"parent_tool_use_id":"toolu_parent"}]},"uuid":"u1"}`, session)
				emit(`{"type":"user","session_id":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"listed","is_error":false}]},"uuid":"u2"}`, session)
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"listed","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			case "user-bad-result", "user-string", "user-no-message":
				// Only the user frame differs, then a success result: the first
				// carries a real tool_result that cannot be decoded, the other
				// two carry no results at all.
				initFrame("default")
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]},"uuid":"u1"}`, session)
				switch scenario {
				case "user-bad-result":
					emit(`{"type":"user","session_id":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":7}]},"uuid":"u2"}`, session)
				case "user-string":
					emit(`{"type":"user","session_id":%q,"message":{"role":"user","content":"hello"},"uuid":"u2"}`, session)
				default:
					emit(`{"type":"user","session_id":%q,"uuid":"u2"}`, session)
				}
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"done","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			default:
				initFrame("default")
				emit(`{"type":"rate_limit_event","session_id":%q,"rate_limit_info":{"status":"allowed"},"uuid":"u0"}`, session)
				emit(`{"type":"assistant","session_id":%q,"message":{"id":"msg_1","role":"assistant","content":[{"type":"text","text":"MANAGED_OK"}]},"uuid":"u1"}`, session)
				emit(`{"type":"user","session_id":%q,"message":{"role":"user","content":[{"type":"tool_result","content":"ignored"}]},"uuid":"u2"}`, session)
				emit(`{"type":"unknown_future_frame","session_id":%q,"uuid":"u3"}`, session)
				emit(`{"type":"result","subtype":"success","is_error":false,"session_id":%q,"result":"MANAGED_OK","terminal_reason":"completed","uuid":"u-result"}`, session)
				continue
			}
		}
	}
	os.Exit(0)
}

func fixtureArgs(scenario string) func(mode, session string) []string {
	return func(mode, session string) []string {
		return append([]string{"-test.run=^TestClaudeProtocolChild$", "--", "claude-fixture:" + scenario}, claudeArgs(mode, session)...)
	}
}

func openFixture(t *testing.T, scenario, mode string) *Claude {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := startClaude(t.Context(), Options{Program: bin, Cwd: root, Mode: mode}, fixtureArgs(scenario))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := s.Close(); unexpectedCloseErr(err) {
			t.Error(err)
		}
	})
	if err := s.Initialize(t.Context()); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return s
}

// collect drains the turn, returning the concatenated text, the final status
// and any permission request seen.
func collect(t *testing.T, s *Claude) (string, string, *Request) {
	t.Helper()
	text := strings.Builder{}
	var request *Request
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		e, err := s.Next(ctx)
		stop()
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		text.WriteString(e.Text)
		if strings.Contains(e.Text, "permission denied") && len(e.Tools) > 0 {
			t.Fatal("a permission denial was recorded as a tool row")
		}
		if e.Request != nil {
			request = e.Request
		}
		if e.Status != "" {
			return text.String(), e.Status, request
		}
		if request != nil {
			return text.String(), "", request
		}
	}
	t.Fatal("turn did not settle")
	return "", "", nil
}

func TestClaudeStartedSessionWaitsForInitializationAndVerifiesTheNegotiatedMode(t *testing.T) {
	for _, scenario := range []string{"normal", "widened-mode", "foreign-pid"} {
		t.Run(scenario, func(t *testing.T) {
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			s, err := startClaude(t.Context(), Options{Program: bin, Cwd: root, Mode: "ask"}, fixtureArgs(scenario))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := s.Close(); unexpectedCloseErr(err) {
					t.Error(err)
				}
			})
			if s.PID() <= 0 || s.Effective().Thread.ID != "" {
				t.Fatal("process start fabricated negotiated configuration")
			}
			if err := s.StartTurn(t.Context(), "Must not be sent"); err == nil {
				t.Fatal("uninitialized turn was accepted")
			}
			err = s.Initialize(t.Context())
			if (err != nil) != (scenario != "normal") {
				t.Fatalf("unexpected initialization outcome: %v", err)
			}
			if NoProcessStarted(err) {
				t.Fatal("spawned process classified as unstarted")
			}
			if scenario != "normal" {
				if s.Effective().Thread.ID != "" {
					t.Fatal("unverified configuration exposed")
				}
				if err := s.StartTurn(t.Context(), "Must not be sent"); err == nil {
					t.Fatal("failed initialization permitted work")
				}
				return
			}
			e := s.Effective()
			if e.Thread.ID == "" || e.Thread.Cwd != root || e.Cwd != root {
				t.Fatalf("verified configuration missing: %+v", e)
			}
			if e.ApprovalPolicy != "default" || e.ApprovalsReviewer != "user" {
				t.Fatalf("approval settings not reported: %+v", e)
			}
			// The build identity has to be in the record *before* the turn,
			// because the host writes this once and the store then holds it
			// immutable.
			if e.ProviderUserAgent != "claude-code/"+fixtureBuild {
				t.Fatalf("build identity not recorded before the turn: %q", e.ProviderUserAgent)
			}
			if e.Sandbox.Type != "none" || !e.Sandbox.NetworkAccess {
				t.Fatalf("a sandbox Claude Code does not have was described: %+v", e.Sandbox)
			}
			if err := s.Initialize(t.Context()); err == nil {
				t.Fatal("initialization replayed")
			}
		})
	}
}

func TestClaudeTurnReportsTextTurnIdentityAndCompletion(t *testing.T) {
	s := openFixture(t, "normal", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTurn(t.Context(), "Second turn"); err == nil {
		t.Fatal("a managed connection accepted a second turn")
	}
	text, status, request := collect(t, s)
	if status != "completed" || request != nil {
		t.Fatalf("status %q request %+v", status, request)
	}
	if !strings.Contains(text, "MANAGED_OK") {
		t.Fatalf("assistant text missing: %q", text)
	}
	if strings.Count(text, "MANAGED_OK") != 1 {
		t.Fatalf("the result frame duplicated the assistant text: %q", text)
	}
	if s.turnID != "msg_1" {
		t.Fatalf("turn identity not taken from the provider: %q", s.turnID)
	}
	// system/init arrived mid-turn and named the model, which is the one field
	// the CLI does not offer before a turn exists.
	if e := s.Effective(); e.Model != "claude-sonnet-5" || e.ProviderUserAgent != "claude-code/"+fixtureBuild {
		t.Fatalf("init frame did not complete the configuration: %+v", e)
	}
}

func TestClaudeToolUseAndResultAreOneSnapshot(t *testing.T) {
	s := openFixture(t, "tools", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTurn(t.Context(), "Second turn"); err == nil {
		t.Fatal("a managed connection accepted a second turn")
	}
	var sawUse, sawResult bool
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && (!sawUse || !sawResult) {
		e, err := s.Next(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range e.Tools {
			if tool.ID == "toolu_1" && tool.Name == "Bash" && tool.Status == "started" && tool.ParentID == "toolu_parent" && strings.Contains(tool.Input, "ls") {
				sawUse = true
			}
			if tool.ID == "toolu_1" && tool.Status == "completed" && tool.Output == "listed" {
				sawResult = true
			}
		}
		if e.Status != "" && (!sawUse || !sawResult) {
			break
		}
	}
	if !sawUse || !sawResult {
		t.Fatalf("tool snapshot incomplete: use %v result %v", sawUse, sawResult)
	}
}

func TestClaudeApprovalRoundTripsAndIsSingleUse(t *testing.T) {
	for _, decision := range []string{"allow_once", "deny"} {
		t.Run(decision, func(t *testing.T) {
			s := openFixture(t, "permission", "ask")
			if err := s.StartTurn(t.Context(), "Run something"); err != nil {
				t.Fatal(err)
			}
			_, _, request := collect(t, s)
			if request == nil {
				t.Fatal("no approval was captured")
			}
			if request.Kind != "permission" || request.TurnID != "msg_1" || request.ThreadID != s.sessionID {
				t.Fatalf("approval not bound to its turn: %+v", request)
			}
			if !strings.Contains(request.Payload, "echo hi") || request.Digest != payloadDigest(request.Payload) {
				t.Fatalf("approval payload is not reviewable: %+v", request)
			}
			// A changed payload must not be answerable.
			tampered := *request
			tampered.Payload = strings.Replace(tampered.Payload, "echo hi", "rm -rf /", 1)
			if err := s.ValidateResponse(tampered, Response{Decision: decision}); err == nil {
				t.Fatal("a rewritten approval payload was accepted")
			}
			if err := s.ValidateResponse(*request, Response{Decision: "answer"}); err == nil {
				t.Fatal("a question answer was accepted for a permission request")
			}
			if err := s.ValidateResponse(*request, Response{Decision: decision}); err != nil {
				t.Fatalf("validate: %v", err)
			}
			if err := s.Respond(t.Context(), *request, Response{Decision: decision}); err != nil {
				t.Fatalf("respond: %v", err)
			}
			if err := s.Respond(t.Context(), *request, Response{Decision: decision}); err == nil {
				t.Fatal("an approval was answered twice")
			}
			expected := "allow"
			if decision == "deny" {
				expected = "deny"
			}
			text, status, _ := collect(t, s)
			if status != "completed" {
				t.Fatalf("turn did not complete: %q", status)
			}
			if !strings.Contains(text, "decision:"+expected) {
				t.Fatalf("the decision that reached the provider was %q", text)
			}
		})
	}
}

func TestClaudeRefusesFramesThatDoNotBelongToThisRun(t *testing.T) {
	for _, scenario := range []string{"foreign-session", "foreign-cwd", "drifted-mode", "drifted-build", "reinit", "flood", "dialog", "duplicate", "orphan-callback", "user-bad-result"} {
		t.Run(scenario, func(t *testing.T) {
			s := openFixture(t, scenario, "ask")
			if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			var err error
			for time.Now().Before(deadline) {
				ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
				var e Event
				e, err = s.Next(ctx)
				stop()
				if err != nil {
					break
				}
				if e.Status != "" {
					t.Fatalf("%s completed instead of failing", scenario)
				}
			}
			if err == nil {
				t.Fatalf("%s produced no error", scenario)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s hung rather than refusing: %v", scenario, err)
			}
		})
	}
}

// A callback the adapter cannot answer must be refused in words that name it:
// this error is what the managed host records as the run's reason, so a
// generic failure would leave the person unable to tell what the agent asked.
func TestClaudeRefusalNamesTheCallbackItCouldNotAnswer(t *testing.T) {
	for scenario, subtype := range map[string]string{"dialog": "request_user_dialog", "elicitation": "elicitation"} {
		t.Run(scenario, func(t *testing.T) {
			s := openFixture(t, scenario, "ask")
			if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
				t.Fatal(err)
			}
			var err error
			for i := 0; err == nil && i < 8; i++ {
				ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
				var e Event
				e, err = s.Next(ctx)
				stop()
				if err == nil && (e.Status != "" || e.Request != nil) {
					t.Fatalf("%s was answered or completed instead of refused: %+v", subtype, e)
				}
			}
			want := fmt.Sprintf("unsupported Claude callback %q; no response was granted", subtype)
			if err == nil || err.Error() != want {
				t.Fatalf("refusal = %v, want %q", err, want)
			}
		})
	}
}

func TestClaudeSurfacesASilentDenialRatherThanSwallowingIt(t *testing.T) {
	s := openFixture(t, "denied", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	text, status, _ := collect(t, s)
	if status != "failed" {
		t.Fatalf("an errored result reported %q", status)
	}
	if !strings.Contains(text, "permission denied: Bash") {
		t.Fatalf("a denial the operator never saw: %q", text)
	}
	// The reason, not a placeholder: reading it needs the real frame shape.
	if !strings.Contains(text, "you haven't granted it yet") {
		t.Fatalf("the denial reason was lost: %q", text)
	}
	if !strings.Contains(text, "blocked") {
		t.Fatalf("the failure explanation was dropped: %q", text)
	}
}

func TestClaudeReportsAnAbortedTurnAsInterrupted(t *testing.T) {
	s := openFixture(t, "interrupted", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	if _, status, _ := collect(t, s); status != "interrupted" {
		t.Fatalf("aborted_tools reported as %q", status)
	}
}

// A user frame carries tool results only as an array. A string content or a
// missing message is a frame with nothing to deliver and is skipped, but an
// array that does not decode is a real result lost, so it must fail the run
// the way an undecodable assistant message does instead of completing.
func TestClaudeSkipsUserFramesWithoutResults(t *testing.T) {
	for _, scenario := range []string{"user-string", "user-no-message"} {
		t.Run(scenario, func(t *testing.T) {
			s := openFixture(t, scenario, "ask")
			if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
				t.Fatal(err)
			}
			if _, status, _ := collect(t, s); status != "completed" {
				t.Fatalf("%s ended %q", scenario, status)
			}
		})
	}
}

func TestClaudeUndecodableToolResultFailsTheRunByName(t *testing.T) {
	s := openFixture(t, "user-bad-result", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 0; err == nil && i < 8; i++ {
		ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
		var e Event
		e, err = s.Next(ctx)
		stop()
		if err == nil && e.Status != "" {
			t.Fatalf("a lost tool_result ended the run as %q", e.Status)
		}
	}
	if err == nil || err.Error() != "invalid Claude user message" {
		t.Fatalf("error = %v, want invalid Claude user message", err)
	}
}

func TestClaudeBurstStaysBoundedAndOrdered(t *testing.T) {
	s := openFixture(t, "burst", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	text, status, _ := collect(t, s)
	if status != "completed" {
		t.Fatalf("burst ended %q", status)
	}
	if strings.Count(text, "bounded output") != 160 {
		t.Fatalf("burst lost or duplicated frames: %d", strings.Count(text, "bounded output"))
	}
}

func TestClaudeModeMappingCoversEveryManagedModeAndRefusesUnacknowledgedBypass(t *testing.T) {
	// Every mode the workbench can store must map to a real CLI mode, and to
	// the word the CLI reports back — which for `ask` is not the word passed.
	expected := map[string][2]string{
		"inspect":     {"plan", "plan"},
		"ask":         {"manual", "default"},
		"edit":        {"acceptEdits", "acceptEdits"},
		"preapproved": {"dontAsk", "dontAsk"},
		"auto_review": {"auto", "auto"},
	}
	for mode, want := range expected {
		flag, reported, err := claudePolicy(Options{Mode: mode})
		if err != nil || flag != want[0] || reported != want[1] {
			t.Fatalf("%s mapped to %q/%q (%v)", mode, flag, reported, err)
		}
	}
	if _, _, err := claudePolicy(Options{Mode: "bypass"}); err == nil {
		t.Fatal("bypass without acknowledgment was accepted")
	}
	flag, reported, err := claudePolicy(Options{Mode: "bypass", AcknowledgeBypass: true})
	if err != nil || flag != "bypassPermissions" || reported != "bypassPermissions" {
		t.Fatalf("acknowledged bypass mapped to %q/%q (%v)", flag, reported, err)
	}
	if _, _, err := claudePolicy(Options{Mode: "ask", AcknowledgeBypass: true}); err == nil {
		t.Fatal("an acknowledgment without bypass was accepted")
	}
	if _, _, err := claudePolicy(Options{Mode: "nonsense"}); err == nil {
		t.Fatal("an unknown mode was accepted")
	}
}

func TestClaudeLaunchLineKeepsItsApprovalSurfaceAndScopesRepositorySettings(t *testing.T) {
	args := claudeArgs("manual", "session-1")
	joined := strings.Join(args, " ")
	// Each of these is load-bearing; the comments on claudeArgs say why.
	for _, required := range []string{
		"--permission-prompt-tool stdio",
		"--permission-mode manual",
		"--input-format stream-json",
		"--output-format stream-json",
		"--setting-sources user",
		"--session-id session-1",
		"--print",
		"--verbose",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("launch line lost %q: %s", required, joined)
		}
	}
	if strings.Contains(joined, "project") || strings.Contains(joined, "local") {
		t.Fatalf("repository-controlled settings were re-enabled: %s", joined)
	}
}

func TestClaudeResumeArgsSwapsOnlyTheSessionFlag(t *testing.T) {
	original := claudeArgs("manual", "session-1")
	resumed, err := claudeResumeArgs(original)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(original, "\x00") != strings.Join(claudeArgs("manual", "session-1"), "\x00") {
		t.Fatal("claudeArgs was rewritten")
	}
	joined := strings.Join(resumed, " ")
	if strings.Contains(joined, "--session-id") || !strings.Contains(joined, "--resume session-1") {
		t.Fatalf("resume line: %s", joined)
	}
	if !strings.Contains(joined, "--permission-prompt-tool stdio") || !strings.Contains(joined, "--setting-sources user") {
		t.Fatalf("resume dropped a load-bearing flag: %s", joined)
	}
	if _, err := claudeResumeArgs([]string{"--print"}); err == nil {
		t.Fatal("resume without a session flag was accepted")
	}
}

func TestClaudeResumeUsesTheSavedSessionAndNotANewOne(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const saved = "11111111-1111-4111-8111-111111111111"
	s, err := startClaude(t.Context(), Options{Program: bin, Cwd: root, Mode: "ask", Resume: saved}, fixtureArgs("resume"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := s.Close(); unexpectedCloseErr(err) {
			t.Error(err)
		}
	})
	if err := s.Initialize(t.Context()); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if s.Effective().Thread.ID != saved || s.Effective().Thread.Ephemeral {
		t.Fatalf("resume identity: %+v", s.Effective().Thread)
	}
	if err := s.StartTurn(t.Context(), "follow-up please"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartTurn(t.Context(), "again"); err == nil {
		t.Fatal("a resumed connection accepted a second turn")
	}
}

func TestClaudeFrameValidationRejectsAnotherProtocolsEnvelope(t *testing.T) {
	for _, bad := range []string{
		`{"method":"turn/started","params":{}}`,
		`{"id":1,"result":{}}`,
		`{"session_id":"x"}`,
		`{"type":"system","type":"system"}`,
		`{"type":"system"} {"type":"system"}`,
		`[]`,
	} {
		if err := validateClaudeFrame([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if err := validateClaudeFrame([]byte(`{"type":"system","subtype":"init"}`)); err != nil {
		t.Fatalf("rejected a real frame: %v", err)
	}
	// The Codex validator must still reject Claude's frames, so a misrouted
	// provider fails loudly instead of being read as silence.
	if err := validateCodexFrame([]byte(`{"type":"system","subtype":"init"}`)); err == nil {
		t.Fatal("the Codex validator accepted a Claude frame")
	}
}

func TestOnlyKnownPreSpawnClaudeErrorsCertifyNoProcessStarted(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, options := range []Options{
		{Program: filepath.Join(root, "missing"), Cwd: root, Mode: "ask"},
		{Program: bin, Cwd: filepath.Join(root, "missing"), Mode: "ask"},
		{Program: bin, Cwd: root, Mode: "bypass"},
		{Program: bin, Cwd: root, Mode: "nonsense"},
	} {
		s, err := StartClaude(t.Context(), options)
		if s != nil || err == nil || !NoProcessStarted(fmt.Errorf("wrapped: %w", err)) {
			t.Fatalf("unproven pre-spawn error: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s, err := StartClaude(ctx, Options{Program: bin, Cwd: root, Mode: "ask"}); s != nil || !NoProcessStarted(err) {
		t.Fatalf("cancelled pre-spawn was uncertain: %v", err)
	}
}

func TestManagedProviderListMatchesTheAdaptersThatExist(t *testing.T) {
	if !IsManagedProvider("codex") || !IsManagedProvider("claude") || !IsManagedProvider("agy") {
		t.Fatal("a provider with an adapter is not listed as managed")
	}
	for _, absent := range []string{"grok", "shell", "", "CLAUDE", "AGY"} {
		if IsManagedProvider(absent) {
			t.Fatalf("%q has no managed adapter but is listed as managed", absent)
		}
	}
}

func TestClaudeSessionIdentityIsAUniqueUUID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		id, err := claudeSessionID()
		if err != nil {
			t.Fatal(err)
		}
		// --session-id requires a UUID; a malformed one makes the CLI exit
		// before any frame, which presents as an unexplained startup failure.
		if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[14] != '4' || id[18] != '-' || id[23] != '-' {
			t.Fatalf("not a v4 UUID: %q", id)
		}
		if !strings.ContainsAny(string(id[19]), "89ab") {
			t.Fatalf("variant bits not set: %q", id)
		}
		if seen[id] {
			t.Fatalf("session identity repeated: %q", id)
		}
		seen[id] = true
	}
}

// A control_cancel_request withdraws the permission request it names. The
// adapter reported nothing for it, so the callback stayed pending and live in
// the host's queue, and a later human answer was written to a request the CLI
// had already cancelled.
func TestClaudeWithdrawnApprovalIsReportedAndRefusesAnswers(t *testing.T) {
	s := openFixture(t, "withdrawn", "ask")
	if err := s.StartTurn(t.Context(), "Run something"); err != nil {
		t.Fatal(err)
	}
	_, _, request := collect(t, s)
	if request == nil {
		t.Fatal("no approval was captured")
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	e, err := s.Next(ctx)
	if err != nil || e.CancelledID != request.ID {
		t.Fatalf("the withdrawal was not reported: event %+v, error %v", e, err)
	}
	if err := s.Respond(t.Context(), *request, Response{Decision: "allow_once"}); !errors.Is(err, ErrCallbackWithdrawn) {
		t.Fatalf("an answer to a withdrawn request was not refused as withdrawn: %v", err)
	}
}

// The withdrawal can arrive while the host is validating the human's answer;
// preflight reads it, and must say withdrawn rather than stale, and still
// surface the event to the next read.
func TestClaudeWithdrawalSeenDuringPreflightIsNamedAndNotLost(t *testing.T) {
	s := openFixture(t, "withdrawn", "ask")
	if err := s.StartTurn(t.Context(), "Run something"); err != nil {
		t.Fatal(err)
	}
	_, _, request := collect(t, s)
	if request == nil {
		t.Fatal("no approval was captured")
	}
	deadline := time.Now().Add(5 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if err = s.ValidateResponse(*request, Response{Decision: "allow_once"}); errors.Is(err, ErrCallbackWithdrawn) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !errors.Is(err, ErrCallbackWithdrawn) {
		t.Fatalf("validation of a withdrawn request: %v", err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if e, err := s.Next(ctx); err != nil || e.CancelledID != request.ID {
		t.Fatalf("the withdrawal read during preflight was lost: %+v %v", e, err)
	}
}

func TestClaudeHandshakeSurvivesManyStartupHookEvents(t *testing.T) {
	// 120 startup hook frames (>64 old queue cap) before control_response must succeed
	// and cleanly drain during Turn 1.
	s := openFixture(t, "many-hooks", "ask")
	if err := s.StartTurn(t.Context(), "Do the thing"); err != nil {
		t.Fatal(err)
	}
	text, status, _ := collect(t, s)
	if status != "completed" || !strings.Contains(text, "MANAGED_OK") {
		t.Fatalf("many-hooks turn did not complete cleanly: text=%q status=%q", text, status)
	}

	// Runaway non-response frames exceeding the bounded handshake cap still fail closed.
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runaway, err := startClaude(t.Context(), Options{Program: bin, Cwd: root, Mode: "ask"}, fixtureArgs("runaway-handshake"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = runaway.Close() })
	initErr := runaway.Initialize(t.Context())
	if initErr == nil || !strings.Contains(initErr.Error(), "exceeded the handshake event queue") {
		t.Fatalf("runaway handshake did not fail with bounded queue error: %v", initErr)
	}
}

func findInstalledNativeClaude() string {
	if candidate := strings.TrimSpace(os.Getenv(ClaudeBinaryVariable)); candidate != "" {
		if CheckLaunchableClaude(candidate) == nil {
			return candidate
		}
	}
	realHome, err := os.UserHomeDir()
	if err != nil || realHome == "" {
		return ""
	}
	versionsDir := filepath.Join(realHome, ".local", "share", "claude", "versions")
	entries, err := os.ReadDir(versionsDir)
	if err != nil {
		return ""
	}
	bestName := ""
	var bestParts [3]int
	parseSemver := func(name string) ([3]int, bool) {
		var parts [3]int
		segs := strings.Split(name, ".")
		if len(segs) != 3 {
			return parts, false
		}
		for i, seg := range segs {
			if seg == "" {
				return parts, false
			}
			val := 0
			for j := 0; j < len(seg); j++ {
				if seg[j] < '0' || seg[j] > '9' {
					return parts, false
				}
				val = val*10 + int(seg[j]-'0')
			}
			parts[i] = val
		}
		return parts, true
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		full := filepath.Join(versionsDir, entry.Name())
		if CheckLaunchableClaude(full) != nil {
			continue
		}
		parts, ok := parseSemver(entry.Name())
		if !ok {
			continue
		}
		if bestName == "" ||
			parts[0] > bestParts[0] ||
			(parts[0] == bestParts[0] && parts[1] > bestParts[1]) ||
			(parts[0] == bestParts[0] && parts[1] == bestParts[1] && parts[2] > bestParts[2]) {
			bestName = full
			bestParts = parts
		}
	}
	return bestName
}

func TestRealClaudeBinaryStreamJSONHandshake(t *testing.T) {
	realClaude := findInstalledNativeClaude()
	if realClaude == "" {
		t.Skip("no native Claude Code binary installed under ~/.local/share/claude/versions")
	}

	// Build a completely isolated HOME + pinned seat fixture so we never touch ~/
	// and never rely on ambient logins. Also set CLAUDECODE=1 and CLAUDE_CODE_ENTRYPOINT=cli
	// in the parent env to prove StartClaude + Initialize scrub nested-Claude markers
	// before spawning the real Claude Code binary.
	tempHome := t.TempDir()
	t.Setenv("HOME", tempHome)
	t.Setenv("USERPROFILE", tempHome)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_ENTRYPOINT", "cli")

	defaultDir := filepath.Join(tempHome, ".claude")
	seatDir := filepath.Join(tempHome, ".claude-isolated")
	repoDir := filepath.Join(tempHome, "repo")
	for _, dir := range []string{defaultDir, seatDir, repoDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tempHome, ".claude-accounts"), []byte("isolated "+seatDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".claude-account"), []byte("isolated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(seatDir, ".claude.json"),
		[]byte(`{"hasCompletedOnboarding":true,"oauthAccount":{"emailAddress":"isolated@example.com"}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(tempHome, ".claude.json"),
		[]byte(`{"hasCompletedOnboarding":true,"oauthAccount":{"emailAddress":"ISOLATED@example.com"}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	unpinnedDir := filepath.Join(tempHome, "unpinned-repo")
	if err := os.MkdirAll(unpinnedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if refused, refuseErr := StartClaude(t.Context(), Options{
		Program: realClaude,
		Cwd:     unpinnedDir,
		Mode:    "inspect",
	}); refused != nil || refuseErr == nil || !NoProcessStarted(refuseErr) {
		if refused != nil {
			_, _ = refused.Close()
		}
		t.Fatalf("expected unpinned real-binary launch with colliding ~/.claude.json to fail closed, got s=%v err=%v", refused, refuseErr)
	}
	// Configure a harmless SessionStart hook inside the isolated seat so real Claude Code
	// exercises hook_started + hook_response stream-json frames ahead of control_response.
	seatSettings := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"true"}]}]}}`
	if err := os.WriteFile(filepath.Join(seatDir, "settings.json"), []byte(seatSettings), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	s, err := StartClaude(ctx, Options{
		Program: realClaude,
		Cwd:     repoDir,
		Mode:    "inspect",
	})
	if err != nil {
		t.Fatalf("StartClaude against real binary %s failed: %v", realClaude, err)
	}
	defer func() {
		if _, closeErr := s.Close(); unexpectedCloseErr(closeErr) {
			t.Errorf("Close real Claude session: %v", closeErr)
		}
	}()

	if err := s.Initialize(ctx); err != nil {
		t.Fatalf("Initialize against real binary %s failed: %v", realClaude, err)
	}
	eff := s.Effective()
	if !strings.HasPrefix(eff.ProviderUserAgent, "claude-code/") {
		t.Fatalf("unexpected ProviderUserAgent from real binary: %+v", eff)
	}
	if eff.ApprovalPolicy != "plan" {
		t.Fatalf("expected negotiated ApprovalPolicy=plan, got %q", eff.ApprovalPolicy)
	}
	if eff.Thread.ID == "" || eff.Thread.Ephemeral {
		t.Fatalf("expected persisted session thread ID, got %+v", eff.Thread)
	}
}

func TestClaudeSandboxEffectiveAndSingleOwnerCoordination(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("contained posture injects lane settings without nesting seatbelt", func(t *testing.T) {
		root, rErr := filepath.EvalSymlinks(t.TempDir())
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err := os.MkdirAll(filepath.Join(root, ".git", "hooks"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("WAYLODE_ISOLATION_POSTURE", "contained")
		t.Setenv("WAYLODE_ALLOWED_DOMAINS", "api.anthropic.com")

		s, err := startClaude(t.Context(), Options{Program: bin, Cwd: root, Mode: "ask"}, fixtureArgs("normal"))
		if err != nil {
			t.Fatalf("startClaude contained: %v", err)
		}
		defer func() { _, _ = s.Close() }()

		if err := s.Initialize(t.Context()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if s.SandboxOwner() != sandbox.OwnerProviderClaude {
			t.Fatalf("SandboxOwner = %q, want %q", s.SandboxOwner(), sandbox.OwnerProviderClaude)
		}
		eff := s.Effective()
		if eff.Sandbox.Type != "workspaceWrite" || !eff.Sandbox.NetworkAccess {
			t.Fatalf("unexpected Effective.Sandbox: %+v", eff.Sandbox)
		}
		if len(eff.Sandbox.WritableRoots) != 1 || eff.Sandbox.WritableRoots[0] != root {
			t.Fatalf("WritableRoots = %v, want [%s]", eff.Sandbox.WritableRoots, root)
		}
	})

	t.Run("contained inspect reports readOnly and deny network when no domains allowed", func(t *testing.T) {
		root, rErr := filepath.EvalSymlinks(t.TempDir())
		if rErr != nil {
			t.Fatal(rErr)
		}
		t.Setenv("MANVI_CLAUDE_SANDBOX", "1")
		t.Setenv("WAYLODE_ALLOWED_DOMAINS", "")
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // no operator settings

		outArgs, sb, owner, rErr := resolveClaudeIsolation(t.Context(), root, "inspect", claudeArgs("plan", "s1"), envOverrides{})
		if rErr != nil {
			t.Fatalf("resolveClaudeIsolation inspect: %v", rErr)
		}
		if owner != sandbox.OwnerProviderClaude {
			t.Fatalf("owner = %q, want %q", owner, sandbox.OwnerProviderClaude)
		}
		if sb.Type != "readOnly" || sb.NetworkAccess {
			t.Fatalf("unexpected inspect sandbox: %+v", sb)
		}
		settingsIdx := slices.Index(outArgs, "--settings")
		if settingsIdx < 0 || settingsIdx+1 >= len(outArgs) {
			t.Fatalf("expected --settings in args: %v", outArgs)
		}
		var parsed sandbox.ClaudeSettings
		if jErr := json.Unmarshal([]byte(outArgs[settingsIdx+1]), &parsed); jErr != nil {
			t.Fatalf("invalid --settings JSON: %v", jErr)
		}
		if !parsed.Sandbox.Enabled || !parsed.Sandbox.FailIfUnavailable {
			t.Fatalf("expected enabled + failIfUnavailable in --settings: %+v", parsed.Sandbox)
		}
	})

	t.Run("seat settings.json sandbox.enabled detected truthfully", func(t *testing.T) {
		root, rErr := filepath.EvalSymlinks(t.TempDir())
		if rErr != nil {
			t.Fatal(rErr)
		}
		seatDir := t.TempDir()
		if wErr := os.WriteFile(filepath.Join(seatDir, "settings.json"), []byte(`{"sandbox":{"enabled":true,"network":{"allowedDomains":[]}}}`), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
		t.Setenv("MANVI_CLAUDE_SANDBOX", "")

		_, sb, owner, rErr := resolveClaudeIsolation(t.Context(), root, "edit", claudeArgs("acceptEdits", "s1"), envOverrides{
			set: []string{"CLAUDE_CONFIG_DIR=" + seatDir},
		})
		if rErr != nil {
			t.Fatalf("resolveClaudeIsolation seat settings: %v", rErr)
		}
		if owner != sandbox.OwnerProviderClaude || sb.Type != "workspaceWrite" || sb.NetworkAccess {
			t.Fatalf("unexpected seat sandbox: owner=%q sb=%+v", owner, sb)
		}
	})

	t.Run("outer container owns isolation without nesting claude settings", func(t *testing.T) {
		root, rErr := filepath.EvalSymlinks(t.TempDir())
		if rErr != nil {
			t.Fatal(rErr)
		}
		sandbox.StubOuterContainerMarkerForTest(t, true)

		t.Setenv("WAYLODE_EGRESS_MODE", "deny_all")
		s, err := startClaude(t.Context(), Options{Program: bin, Cwd: root, Mode: "ask"}, fixtureArgs("normal"))
		if err != nil {
			t.Fatalf("startClaude container: %v", err)
		}
		defer func() { _, _ = s.Close() }()
		if err := s.Initialize(t.Context()); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		if s.SandboxOwner() != sandbox.OwnerOCIContainer {
			t.Fatalf("SandboxOwner = %q, want %q", s.SandboxOwner(), sandbox.OwnerOCIContainer)
		}
		eff := s.Effective()
		if eff.Sandbox.Type != "workspaceWrite" || eff.Sandbox.NetworkAccess {
			t.Fatalf("unexpected container sandbox: %+v", eff.Sandbox)
		}
	})

	t.Run("V2-06: bare host rejects spoofed container env vars instead of skipping settings", func(t *testing.T) {
		root, rErr := filepath.EvalSymlinks(t.TempDir())
		if rErr != nil {
			t.Fatal(rErr)
		}
		sandbox.StubOuterContainerMarkerForTest(t, false)
		t.Setenv("MANVI_CLAUDE_SANDBOX", "")

		cases := []struct {
			name    string
			owner   string
			posture string
		}{
			{name: "spoofed WAYLODE_SANDBOX_OWNER=oci_container", owner: string(sandbox.OwnerOCIContainer)},
			{name: "spoofed WAYLODE_SANDBOX_OWNER=apple_microvm", owner: string(sandbox.OwnerAppleMicroVM)},
			{name: "spoofed WAYLODE_ISOLATION_POSTURE=container", posture: string(sandbox.PostureContainer)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("WAYLODE_SANDBOX_OWNER", tc.owner)
				t.Setenv("WAYLODE_ISOLATION_POSTURE", tc.posture)
				_, _, owner, err := resolveClaudeIsolation(t.Context(), root, "edit", claudeArgs("acceptEdits", "s1"), envOverrides{})
				if err == nil {
					t.Fatalf("V2-06: expected fail-closed error on bare host for %s, got owner=%q", tc.name, owner)
				}
			})
		}
	})

	t.Run("contained posture in bypass mode on bare host fails closed", func(t *testing.T) {
		root, rErr := filepath.EvalSymlinks(t.TempDir())
		if rErr != nil {
			t.Fatal(rErr)
		}
		sandbox.StubOuterContainerMarkerForTest(t, false)
		t.Setenv("WAYLODE_ISOLATION_POSTURE", string(sandbox.PostureContained))
		t.Setenv("WAYLODE_SANDBOX_OWNER", "")
		t.Setenv("MANVI_CLAUDE_SANDBOX", "")

		if _, _, owner, err := resolveClaudeIsolation(t.Context(), root, "bypass", claudeArgs("bypassPermissions", "s1"), envOverrides{}); err == nil {
			t.Fatalf("expected fail-closed error for contained claude in bypass mode on bare host, got owner=%q", owner)
		}
	})
}

func TestClaudeExecutionCapsDefaultsOverridesAndValidation(t *testing.T) {
	defaults := claudeArgs("manual", "session-caps")
	joined := strings.Join(defaults, " ")
	if !strings.Contains(joined, "--max-turns 50") {
		t.Fatalf("expected default --max-turns 50 in %q", joined)
	}
	if !strings.Contains(joined, "--max-budget-usd 10.00") {
		t.Fatalf("expected default --max-budget-usd 10.00 in %q", joined)
	}

	// Custom valid overrides replace defaults cleanly.
	overridden, err := claudeArgsWithCaps("manual", "session-caps", 25, 4.5)
	if err != nil {
		t.Fatalf("claudeArgsWithCaps valid override failed: %v", err)
	}
	joinedOverride := strings.Join(overridden, " ")
	if !strings.Contains(joinedOverride, "--max-turns 25") || !strings.Contains(joinedOverride, "--max-budget-usd 4.50") {
		t.Fatalf("expected overridden caps in %q", joinedOverride)
	}
	if strings.Contains(joinedOverride, "--max-turns 50") || strings.Contains(joinedOverride, "--max-budget-usd 10.00") {
		t.Fatalf("default caps leaked alongside overrides: %q", joinedOverride)
	}

	// Flags are always placed before `--` separator.
	withSep := applyClaudeCapArgs([]string{"--permission-mode", "manual", "--", "fix the bug"}, 12, 2.25)
	sepIdx := slices.Index(withSep, "--")
	turnsIdx := slices.Index(withSep, "--max-turns")
	budgetIdx := slices.Index(withSep, "--max-budget-usd")
	if sepIdx < 0 || turnsIdx < 0 || budgetIdx < 0 || turnsIdx > sepIdx || budgetIdx > sepIdx {
		t.Fatalf("cap flags must precede `--`: %v", withSep)
	}

	// Invalid overrides are rejected.
	for _, tc := range []struct {
		name   string
		turns  int
		budget float64
	}{
		{name: "negative turns", turns: -1, budget: 0},
		{name: "turns above upper bound", turns: MaxClaudeTurnsBound + 1, budget: 0},
		{name: "negative budget", turns: 0, budget: -0.5},
		{name: "budget above upper bound", turns: 0, budget: MaxClaudeBudgetUSDBound + 0.01},
		{name: "NaN budget", turns: 0, budget: math.NaN()},
		{name: "Inf budget", turns: 0, budget: math.Inf(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := claudeArgsWithCaps("manual", "session-caps", tc.turns, tc.budget); err == nil {
				t.Fatalf("expected error for %s (turns=%d, budget=%v)", tc.name, tc.turns, tc.budget)
			}
		})
	}
}
