//go:build darwin || linux

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestRunShimStaysOutOfHelpAndClidocs(t *testing.T) {
	if strings.Contains(usage(), runShimCommand) {
		t.Fatalf("usage text names %s", runShimCommand)
	}
	if lines := clidocs.FormatCommandUsage(runShimCommand); lines != "" {
		t.Fatalf("clidocs.FormatCommandUsage(%s) = %q, want nothing", runShimCommand, lines)
	}
	if _, ok := clidocs.LookupCommand(runShimCommand); ok {
		t.Fatalf("clidocs documents %s", runShimCommand)
	}
	if slices.ContainsFunc(clidocs.Commands(), func(c clidocs.CommandSpec) bool { return strings.Contains(c.Name, runShimCommand) }) {
		t.Fatalf("clidocs.Commands() lists %s", runShimCommand)
	}
}

// writeFakeCodexScript writes a small executable mock `codex` script that speaks
// real Codex app-server JSON-RPC over stdio, writes readyFile once turn-1 is
// active, and waits for finishFile before emitting final output and completing.
func writeFakeCodexScript(t *testing.T, dir, readyFile, finishFile string) string {
	t.Helper()
	script := filepath.Join(dir, "fake-codex")
	body := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, sys, time

ready_file = %q
finish_file = %q

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    method = msg.get("method", "")
    req_id = msg.get("id")
    params = msg.get("params") or {}
    if method == "initialize":
        send({"id": req_id, "result": {"userAgent": "fixture/1", "platformOs": "fixture"}})
    elif method == "thread/start":
        cwd = params.get("cwd", "")
        approval = params.get("approvalPolicy", "on-request")
        reviewer = params.get("approvalsReviewer", "user")
        send({"id": req_id, "result": {
            "cwd": cwd,
            "approvalPolicy": approval,
            "approvalsReviewer": reviewer,
            "sandbox": {"type": "readOnly", "networkAccess": False},
            "model": "fixture-model",
            "modelProvider": "fixture",
            "thread": {"id": "thread-1", "cwd": cwd, "ephemeral": True},
        }})
    elif method == "turn/start":
        send({"id": req_id, "result": {"turn": {"id": "turn-1", "status": "inProgress", "items": []}}})
        send({"method": "turn/started", "params": {"threadId": "thread-1", "turn": {"id": "turn-1", "status": "inProgress", "items": []}}})
        send({"method": "item/completed", "params": {"threadId": "thread-1", "turnId": "turn-1", "item": {"id": "item-1", "type": "agentMessage", "text": "before-restart "}}})
        with open(ready_file, "w") as f:
            f.write(str(os.getpid()))
        while not os.path.exists(finish_file):
            time.sleep(0.025)
        send({"method": "item/completed", "params": {"threadId": "thread-1", "turnId": "turn-1", "item": {"id": "item-2", "type": "agentMessage", "text": "after-restart"}}})
        send({"method": "turn/completed", "params": {"threadId": "thread-1", "turn": {"id": "turn-1", "status": "completed", "items": []}}})
`, readyFile, finishFile)
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script
}

type serveDaemon struct {
	cmd    *exec.Cmd
	exited chan error
}

func startServeDaemon(t *testing.T, ctx context.Context, binary, dcstorePath, dbPath, sockPath, fakeCodex, workdir string) *serveDaemon {
	t.Helper()
	cmd := exec.CommandContext(ctx, binary, "serve", "--listen", sockPath, "--idle-exit", "10m", "--workbench-db", dbPath)
	cmd.Dir = workdir
	cmd.Env = append(os.Environ(),
		"MANVI_HARNESS_INIT_ENABLED=false",
		"MANVI_STORE_BINARY="+dcstorePath,
		"MANVI_CODEX_BINARY="+fakeCodex,
	)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	ready := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(reader)
		for sc.Scan() {
			line := sc.Text()
			if strings.Contains(line, "listening on") {
				ready <- line
				break
			}
		}
		// Drain remaining stderr so daemon never blocks on pipe write.
		for sc.Scan() {
		}
		_ = reader.Close()
	}()
	select {
	case line := <-ready:
		if !strings.Contains(line, "listening on") {
			t.Fatalf("daemon did not announce listening: %q", line)
		}
	case err := <-exited:
		t.Fatalf("daemon exited before listening: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("daemon timed out before listening")
	}
	return &serveDaemon{cmd: cmd, exited: exited}
}

func dialServeRPC(t *testing.T, ctx context.Context, sockPath string) (net.Conn, func(id, op string, params any) serve.Response) {
	t.Helper()
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
	if err != nil {
		t.Fatalf("dial %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	rd := bufio.NewReaderSize(conn, 64<<10)
	call := func(id, op string, params any) serve.Response {
		t.Helper()
		req := map[string]any{"id": id, "op": op}
		if params != nil {
			req["params"] = params
		}
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(append(b, '\n')); err != nil {
			t.Fatalf("write %s: %v", op, err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		line, err := rd.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read %s: %v", op, err)
		}
		var resp serve.Response
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("decode %s: %v (line=%q)", op, err, string(line))
		}
		return resp
	}
	resp := call("h", "hello", map[string]any{"protocol": 1})
	if !resp.OK {
		t.Fatalf("hello failed: %+v", resp.Error)
	}
	return conn, call
}

func setupFaultRepoAndRun(t *testing.T, dcstorePath, dbPath, runID string) string {
	t.Helper()
	repoDir := t.TempDir()
	gitDir := filepath.Join(repoDir, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	client := store.New(dcstorePath, dbPath)
	defer client.Close()
	call := func(method, body string) {
		t.Helper()
		if _, err := client.Workbench(t.Context(), method, json.RawMessage(body)); err != nil {
			t.Fatalf("store %s: %v", method, err)
		}
	}
	call("repositories.put", fmt.Sprintf(`{"id":"repo1","request_id":"r1","expected_revision":0,"name":"Repo","identity_key":%q}`, "local:"+gitDir))
	call("items.put", `{"id":"task1","request_id":"t1","expected_revision":0,"title":"Fault test task","repository_ids":["repo1"],"primary_repository_id":"repo1"}`)
	call("runs.prepare", fmt.Sprintf(`{"id":%q,"request_id":"prep1","expected_revision":0,"kind":"managed","task_id":"task1","source_revision":1,"repository_id":"repo1","repository_revision":1,"provider":"codex","permission_mode":"inspect","cwd":%q,"git_dir":%q,"git_common_dir":%q,"head_oid":null}`, runID, repoDir, gitDir, gitDir))
	return repoDir
}

func runServeRestartFaultScenario(t *testing.T, sig syscall.Signal, runID string) {
	t.Helper()
	binary := e2eBinary(t)
	dcstorePath := testsupport.DCStore(t)

	dir, err := os.MkdirTemp("", "mvfault-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "serve.sock")
	dbPath := filepath.Join(dir, "profile.sqlite")
	readyFile := filepath.Join(dir, "provider.ready")
	finishFile := filepath.Join(dir, "provider.finish")
	fakeCodex := writeFakeCodexScript(t, dir, readyFile, finishFile)
	repoDir := setupFaultRepoAndRun(t, dcstorePath, dbPath, runID)

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)

	d1 := startServeDaemon(t, ctx, binary, dcstorePath, dbPath, sockPath, fakeCodex, repoDir)
	conn1, call1 := dialServeRPC(t, ctx, sockPath)

	prepResp := call1("p1", "work.runs.managed.prepare", map[string]any{
		"id":                runID,
		"request_id":        "req-prep-1",
		"expected_revision": 1,
	})
	if !prepResp.OK {
		t.Fatalf("prepare failed: %+v", prepResp.Error)
	}
	var prepared serve.ManagedPrepared
	if err := json.Unmarshal(prepResp.Result, &prepared); err != nil {
		t.Fatalf("decode prepare: %v", err)
	}
	provStart, err := codingagent.ProcessStart(prepared.PID)
	if err != nil {
		t.Fatalf("ProcessStart(%d): %v", prepared.PID, err)
	}
	actResp := call1("a1", "work.runs.managed.activate", map[string]any{
		"id":            runID,
		"owner_id":      prepared.Owner,
		"session_id":    prepared.Session,
		"process_id":    prepared.PID,
		"process_start": strconv.FormatInt(provStart, 10),
	})
	if !actResp.OK {
		t.Fatalf("activate failed: %+v", actResp.Error)
	}

	// Wait until the mock provider has started its turn and emitted initial output.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("mock provider never reached mid-turn ready state")
	}
	_ = conn1.Close()

	// Kill (SIGKILL) or gracefully stop (SIGTERM) daemon 1.
	if err := d1.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signal %v to daemon 1: %v", sig, err)
	}
	select {
	case err := <-d1.exited:
		if sig == syscall.SIGTERM && err != nil {
			t.Fatalf("daemon 1 did not exit cleanly on SIGTERM: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("daemon 1 did not exit after %v", sig)
	}

	// Verify the provider process is STILL ALIVE after daemon 1 exited.
	alive, err := codingagent.CheckProcessAlive(prepared.PID, strconv.FormatInt(provStart, 10))
	if err != nil || !alive {
		t.Fatalf("provider pid %d died when daemon 1 received %v (alive=%v err=%v)", prepared.PID, sig, alive, err)
	}

	// Restart daemon 2 on the same socket and workbench DB.
	d2 := startServeDaemon(t, ctx, binary, dcstorePath, dbPath, sockPath, fakeCodex, repoDir)
	_, call2 := dialServeRPC(t, ctx, sockPath)

	// Confirm daemon 2 adopted the live running job in serve.status.
	stResp := call2("s1", "serve.status", nil)
	if !stResp.OK {
		t.Fatalf("serve.status failed: %+v", stResp.Error)
	}
	var st serve.ServeStatusResult
	if err := json.Unmarshal(stResp.Result, &st); err != nil {
		t.Fatalf("decode serve.status: %v", err)
	}
	if len(st.Jobs) != 1 || st.Jobs[0].ID != runID || st.Jobs[0].ProcessID != prepared.PID {
		t.Fatalf("serve.status after %v restart = %+v, want adopted job %s (pid %d)", sig, st.Jobs, runID, prepared.PID)
	}

	// Release the mock provider to emit final output and finish.
	if err := os.WriteFile(finishFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Wait until adopted job completes and leaves serve.status.
	waitEnd := time.Now().Add(20 * time.Second)
	for time.Now().Before(waitEnd) {
		r := call2("s-poll", "serve.status", nil)
		if r.OK {
			var cur serve.ServeStatusResult
			if json.Unmarshal(r.Result, &cur) == nil && len(cur.Jobs) == 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Verify run completed cleanly in dcstore with output preserved.
	sc := store.New(dcstorePath, dbPath)
	defer sc.Close()
	raw, err := sc.Workbench(ctx, "runs.get", json.RawMessage(fmt.Sprintf(`{"id":%q}`, runID)))
	if err != nil {
		t.Fatalf("runs.get: %v", err)
	}
	var got struct {
		Item struct {
			State  string `json:"state"`
			Output string `json:"output"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode runs.get: %v", err)
	}
	if got.Item.State != "exited" {
		t.Fatalf("run state = %q, want exited (raw=%s)", got.Item.State, string(raw))
	}
	if !strings.Contains(got.Item.Output, "before-restart") || !strings.Contains(got.Item.Output, "after-restart") {
		t.Fatalf("run output = %q, expected both pre- and post-restart output to be preserved", got.Item.Output)
	}

	// Verify zero orphaned provider processes remain.
	orphanWait := time.Now().Add(10 * time.Second)
	for time.Now().Before(orphanWait) {
		alive, err = codingagent.CheckProcessAlive(prepared.PID, strconv.FormatInt(provStart, 10))
		if err == nil && !alive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if alive {
		_ = syscall.Kill(-prepared.PID, syscall.SIGKILL)
		t.Fatalf("provider pid %d remained orphaned after run completion", prepared.PID)
	}
	_ = d2.cmd.Process.Signal(syscall.SIGTERM)
	<-d2.exited
}

func TestServeSurvivesSIGKILLAndAdoptsLiveRun(t *testing.T) {
	runServeRestartFaultScenario(t, syscall.SIGKILL, "run-sigkill")
}

func TestServeUpgradeSIGTERMDetachesAndAdoptsLiveRun(t *testing.T) {
	runServeRestartFaultScenario(t, syscall.SIGTERM, "run-sigterm")
}

func TestServeStopAllTerminatesShimsAndLeavesZeroOrphans(t *testing.T) {
	binary := e2eBinary(t)
	dcstorePath := testsupport.DCStore(t)

	dir, err := os.MkdirTemp("", "mvstopall-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(dir, "serve.sock")
	dbPath := filepath.Join(dir, "profile.sqlite")
	readyFile := filepath.Join(dir, "provider.ready")
	finishFile := filepath.Join(dir, "provider.finish")
	fakeCodex := writeFakeCodexScript(t, dir, readyFile, finishFile)
	repoDir := setupFaultRepoAndRun(t, dcstorePath, dbPath, "run-stopall")

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)

	d := startServeDaemon(t, ctx, binary, dcstorePath, dbPath, sockPath, fakeCodex, repoDir)
	_, call := dialServeRPC(t, ctx, sockPath)

	prepResp := call("p1", "work.runs.managed.prepare", map[string]any{
		"id":                "run-stopall",
		"request_id":        "req-prep-stopall",
		"expected_revision": 1,
	})
	if !prepResp.OK {
		t.Fatalf("prepare failed: %+v", prepResp.Error)
	}
	var prepared serve.ManagedPrepared
	if err := json.Unmarshal(prepResp.Result, &prepared); err != nil {
		t.Fatalf("decode prepare: %v", err)
	}
	provStart, err := codingagent.ProcessStart(prepared.PID)
	if err != nil {
		t.Fatalf("ProcessStart(%d): %v", prepared.PID, err)
	}
	actResp := call("a1", "work.runs.managed.activate", map[string]any{
		"id":            "run-stopall",
		"owner_id":      prepared.Owner,
		"session_id":    prepared.Session,
		"process_id":    prepared.PID,
		"process_start": strconv.FormatInt(provStart, 10),
	})
	if !actResp.OK {
		t.Fatalf("activate failed: %+v", actResp.Error)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatal("mock provider never started")
	}

	stopResp := call("stop", "serve.stop_all", map[string]any{"wait_ms": 10000})
	if !stopResp.OK {
		t.Fatalf("serve.stop_all failed: %+v", stopResp.Error)
	}
	var stopped serve.ServeStopAllResult
	if err := json.Unmarshal(stopResp.Result, &stopped); err != nil {
		t.Fatalf("decode stop_all: %v", err)
	}
	if !slices.Contains(stopped.Stopped, "run-stopall") {
		t.Fatalf("serve.stop_all = %+v, want run-stopall in Stopped", stopped)
	}

	// Verify provider process group is completely gone (zero orphans).
	orphanWait := time.Now().Add(10 * time.Second)
	var alive bool
	for time.Now().Before(orphanWait) {
		alive, err = codingagent.CheckProcessAlive(prepared.PID, strconv.FormatInt(provStart, 10))
		if err == nil && !alive {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if alive {
		_ = syscall.Kill(-prepared.PID, syscall.SIGKILL)
		t.Fatalf("provider pid %d remained alive after serve.stop_all", prepared.PID)
	}
	_ = d.cmd.Process.Signal(syscall.SIGTERM)
	<-d.exited
}
