package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func TestHelloExposesPolicyFlags(t *testing.T) {
	cases := []struct {
		name           string
		opts           Options
		wantPosture    string
		wantHardRules  bool
		wantOrigin     string
		wantNeighbors  bool
		wantSameDir    bool
		wantCmdDefault string
	}{
		{
			name: "host posture defaults",
			opts: Options{
				HardRules:       true,
				HardRulesOrigin: "default",
				AllowNeighbors:  true,
				AllowSameDir:    false,
				Posture:         PostureHost,
			},
			wantPosture:    string(PostureHost),
			wantHardRules:  true,
			wantOrigin:     "default",
			wantNeighbors:  true,
			wantSameDir:    false,
			wantCmdDefault: "demote",
		},
		{
			name: "devcouncil posture weakened hard rules",
			opts: Options{
				HardRules:       false,
				HardRulesOrigin: "posture:yolo(env)",
				AllowNeighbors:  false,
				AllowSameDir:    true,
				Posture:         PostureDevCouncil,
			},
			wantPosture:    string(PostureDevCouncil),
			wantHardRules:  false,
			wantOrigin:     "posture:yolo(env)",
			wantNeighbors:  false,
			wantSameDir:    true,
			wantCmdDefault: "enforce",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			params, err := json.Marshal(HelloParams{Protocol: ProtocolVersion})
			if err != nil {
				t.Fatal(err)
			}
			resp := roundTrip(t, tc.opts, Request{ID: "1", Op: OpHello, Params: params})[0]
			if !resp.OK {
				t.Fatalf("hello failed: %+v", resp.Error)
			}

			var raw map[string]any
			if err := json.Unmarshal(resp.Result, &raw); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{
				"hard_rules",
				"hard_rules_origin",
				"allow_neighbors",
				"allow_same_dir",
				"command_allowlist_default",
			} {
				if _, ok := raw[key]; !ok {
					t.Errorf("hello JSON omitted %q: %s", key, string(resp.Result))
				}
			}

			var hello HelloResult
			if err := json.Unmarshal(resp.Result, &hello); err != nil {
				t.Fatal(err)
			}
			if hello.Protocol != ProtocolVersion {
				t.Errorf("Protocol = %d, want %d", hello.Protocol, ProtocolVersion)
			}
			if hello.Posture != tc.wantPosture {
				t.Errorf("Posture = %q, want %q", hello.Posture, tc.wantPosture)
			}
			if hello.HardRules == nil || *hello.HardRules != tc.wantHardRules {
				t.Errorf("HardRules = %v, want %v", hello.HardRules, tc.wantHardRules)
			}
			if hello.HardRulesOrigin != tc.wantOrigin {
				t.Errorf("HardRulesOrigin = %q, want %q", hello.HardRulesOrigin, tc.wantOrigin)
			}
			if hello.AllowNeighbors == nil || *hello.AllowNeighbors != tc.wantNeighbors {
				t.Errorf("AllowNeighbors = %v, want %v", hello.AllowNeighbors, tc.wantNeighbors)
			}
			if hello.AllowSameDir == nil || *hello.AllowSameDir != tc.wantSameDir {
				t.Errorf("AllowSameDir = %v, want %v", hello.AllowSameDir, tc.wantSameDir)
			}
			if hello.CommandAllowlistDefault != tc.wantCmdDefault {
				t.Errorf("CommandAllowlistDefault = %q, want %q", hello.CommandAllowlistDefault, tc.wantCmdDefault)
			}
		})
	}
}

func TestHelloExposesPolicyFlagsOverSocket(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("socket-served mode needs peer credentials, which only darwin and linux provide")
	}
	dir, err := os.MkdirTemp("", "mvl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "policy.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := ListenSocket(ctx, SocketConfig{
		Path: path,
		Options: Options{
			HardRules:       false,
			HardRulesOrigin: "env",
			AllowNeighbors:  false,
			AllowSameDir:    true,
			Posture:         PostureDevCouncil,
		},
		IdleExit: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		t.Fatalf("dial socket: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.Write([]byte(`{"id":"1","op":"hello","params":{"protocol":1}}` + "\n")); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read hello: %v", err)
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil || !resp.OK {
		t.Fatalf("hello over socket failed: %s %v", line, err)
	}
	var hello HelloResult
	if err := json.Unmarshal(resp.Result, &hello); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	if hello.HardRules == nil || *hello.HardRules != false || hello.HardRulesOrigin != "env" {
		t.Errorf("hard rules = (%v, %q), want (false, %q)", hello.HardRules, hello.HardRulesOrigin, "env")
	}
	if hello.AllowNeighbors == nil || *hello.AllowNeighbors != false || hello.AllowSameDir == nil || *hello.AllowSameDir != true {
		t.Errorf("scope flags = (neighbors=%v, same_dir=%v), want (false, true)", hello.AllowNeighbors, hello.AllowSameDir)
	}
	if hello.CommandAllowlistDefault != "enforce" {
		t.Errorf("CommandAllowlistDefault = %q, want %q", hello.CommandAllowlistDefault, "enforce")
	}
}

func TestDevCouncilPostureDeniesUnscopedCommandsWithNoLease(t *testing.T) {
	root := t.TempDir()
	opts := Options{HardRules: true, Posture: PostureDevCouncil}

	for _, enforce := range []bool{false, true} {
		for _, command := range []string{"go test ./...", "npm test", "cargo build"} {
			d := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
				Command:          command,
				Root:             root,
				AllowedCommands:  []string{"go test *", "npm test", "cargo *", "*"},
				EnforceAllowlist: enforce,
			}))[0])
			if d.Action != policy.Deny {
				t.Errorf("%q (enforce=%v): action = %q rule = %q, want deny/%s",
					command, enforce, d.Action, d.Rule, policy.RuleCommandNoLease)
				continue
			}
			if d.Rule != policy.RuleCommandNoLease {
				t.Errorf("%q (enforce=%v): rule = %q, want %q",
					command, enforce, d.Rule, policy.RuleCommandNoLease)
			}
			if d.Demoted != "" {
				t.Errorf("%q (enforce=%v): unexpected Demoted = %q", command, enforce, d.Demoted)
			}
			if d.TaskID != "" {
				t.Errorf("%q (enforce=%v): TaskID = %q, want empty for unscoped command", command, enforce, d.TaskID)
			}
		}
	}

	// Bootstrap commands remain allowed without a task lease.
	boot := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
		Command: "git status",
		Root:    root,
	}))[0])
	if boot.Action != policy.Allow {
		t.Errorf("git status without scope: action = %q rule = %q, want allow", boot.Action, boot.Rule)
	}

	// With a bound scope, allowed commands pass and unlisted commands fail with command.not_allowed.
	scoped := &HostScope{TaskID: "TASK-7", AllowedCommands: []string{"go test *"}}
	okDec := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
		Command: "go test ./...",
		Root:    root,
		Scope:   scoped,
	}))[0])
	if okDec.Action != policy.Allow || okDec.TaskID != "TASK-7" {
		t.Errorf("scoped allowed command: action=%q rule=%q task=%q, want allow/TASK-7", okDec.Action, okDec.Rule, okDec.TaskID)
	}

	deniedDec := decodeDecision(t, roundTrip(t, opts, commandCheckWith(t, CommandCheckParams{
		Command: "cargo build",
		Root:    root,
		Scope:   scoped,
	}))[0])
	if deniedDec.Action != policy.Deny || deniedDec.Rule != policy.RuleCommandNotAllowed {
		t.Errorf("scoped unlisted command: action=%q rule=%q, want deny/%s", deniedDec.Action, deniedDec.Rule, policy.RuleCommandNotAllowed)
	}
}

func TestHostPosturePreservesScopedCommandDemotionDefault(t *testing.T) {
	root := t.TempDir()
	d := decodeDecision(t, roundTrip(t, hostOpts(), rawRequest(t, OpPolicyCheckCommand, map[string]any{
		"command": "cargo build",
		"root":    root,
		"scope":   gitpulseScope(root),
	}))[0])
	if d.Action != policy.Allow || d.Rule != policy.RuleCommandNotAllowed || d.Demoted == "" {
		t.Fatalf("scoped host command without enforce_allowlist: action=%q rule=%q demoted=%q, want demoted allow/%s",
			d.Action, d.Rule, d.Demoted, policy.RuleCommandNotAllowed)
	}
}
