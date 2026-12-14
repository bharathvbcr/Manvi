package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// writeBlockingStub writes an executable shell script that sleeps until killed
// by context cancellation, so tests can confirm a command honours ctx without
// waiting for its multi-second fallback timeout.
func writeBlockingStub(t *testing.T, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("blocking shell stub requires POSIX /bin/sh")
	}
	path := filepath.Join(t.TempDir(), name)
	// exec replaces the shell with sleep so killing the process group/PID ends
	// immediately without leaving a lingering child holding pipes open.
	script := "#!/bin/sh\nexec sleep 30\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil { //nolint:gosec // executable stand-in in t.TempDir
		t.Fatalf("write stub %s: %v", name, err)
	}
	return path
}

func TestCallToolCancelsMidExecution(t *testing.T) {
	started := make(chan struct{})
	reg := tools.NewRegistry(bus.New())
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "slow_tool",
			Description: "blocks until ctx is cancelled",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			close(started)
			<-ctx.Done()
			return tools.Result{IsError: true, Text: ctx.Err().Error()}
		},
		ReadOnly: true,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	var out, notes bytes.Buffer
	go func() {
		done <- callTool(ctx, &out, &notes, nil, reg, []string{"slow_tool"})
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow_tool did not start")
	}

	cancelAt := time.Now()
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("callTool returned nil after cancellation, want error")
		}
		if took := time.Since(cancelAt); took > 2*time.Second {
			t.Fatalf("callTool took %s to unwind after cancel", took)
		}
		if !strings.Contains(out.String(), context.Canceled.Error()) {
			t.Errorf("callTool output = %q, want %q", out.String(), context.Canceled.Error())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("callTool ignored context cancellation")
	}
}

func TestSlashToolCancelEmitsPairedResultAndWithdrawsApprovalCard(t *testing.T) {
	h, sink, _ := slashHost(t)
	actions := make(chan tui.Action, 4)
	approver := &tui.Approver{SessionID: "S1", Actions: actions}

	decisionCh := make(chan ui.Decision, 1)
	pipeline := tools.NewRegistry(bus.New())
	if err := pipeline.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "gated_write",
			Description: "asks the operator for approval before writing",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			d, err := approver.Approve(ctx, ui.Request{
				ID:      "req-1",
				Rule:    "file_write",
				Path:    "README.md",
				Subject: "edit README.md",
			})
			decisionCh <- d
			if err != nil {
				return tools.Result{IsError: true, Text: err.Error()}
			}
			if !d.Allow {
				return tools.Result{IsError: true, Text: "refused: " + d.Reason}
			}
			return tools.Result{Text: "written"}
		},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	h.sessions["S1"].pipeline = pipeline

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmdDone := make(chan error, 1)
	go func() {
		cmdDone <- h.Command(ctx, "S1", "tool", "gated_write")
	}()

	var reqAction tui.ActionApprovalRequest
	select {
	case act := <-actions:
		var ok bool
		reqAction, ok = act.(tui.ActionApprovalRequest)
		if !ok {
			t.Fatalf("got action %T, want ActionApprovalRequest", act)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gated_write did not raise an approval request")
	}

	if reqAction.Done == nil {
		t.Fatal("ActionApprovalRequest.Done is nil; turn context was not plumbed into callTool")
	}

	// Wire the request into a real tui.App so we exercise ApprovalCard retirement.
	app := tui.NewApp(tui.Theme{}, nil)
	app.Dispatch(tui.ActionSessionAdded{ID: "S1", Title: "S1"})
	app.Dispatch(reqAction)
	if app.Current().Approval() == nil {
		t.Fatal("approval card was not opened on session S1")
	}

	cancelAt := time.Now()
	cancel()

	select {
	case d := <-decisionCh:
		if d.Allow {
			t.Fatalf("cancelled approval returned Allow=true: %+v", d)
		}
		if !strings.Contains(d.Reason, "cancelled") {
			t.Errorf("decision reason = %q, want cancellation reason", d.Reason)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Approver.Approve did not return after context cancellation")
	}

	select {
	case err := <-cmdDone:
		if err != nil {
			t.Fatalf("h.Command returned error %v, want nil (reported to transcript)", err)
		}
		if took := time.Since(cancelAt); took > 2*time.Second {
			t.Fatalf("h.Command took %s to finish after cancel", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("h.Command did not finish after context cancellation")
	}

	// Pressing Enter on the now-withdrawn card must retire it as withdrawn rather
	// than accepting an answer.
	app.Dispatch(tui.ActionKey{Binding: "enter"})
	if app.Current().Approval() != nil {
		t.Fatal("withdrawn approval card was not retired")
	}

	// Verify harnessHost.Command emitted a paired KindToolResult with IsError.
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var sawStart, sawResult bool
	for _, ev := range sink.events {
		if ev.Kind == ui.KindToolStart && ev.Tool == "/tool" {
			sawStart = true
		}
		if ev.Kind == ui.KindToolResult && ev.IsError {
			sawResult = true
		}
	}
	if !sawStart || !sawResult {
		t.Fatalf("expected paired KindToolStart and error KindToolResult, got start=%v result=%v events=%+v",
			sawStart, sawResult, sink.events)
	}
}

func TestMapCommandRespectsContextCancellation(t *testing.T) {
	stub := writeBlockingStub(t, "devmap")
	t.Setenv("MANVI_MAP_BINARY", stub)
	t.Setenv("MANVI_PROJECT_ROOT", t.TempDir())

	reg := newTestRegistry(t)
	for _, sub := range []string{"build", "status"} {
		t.Run(sub, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
			defer cancel()

			start := time.Now()
			var out bytes.Buffer
			err := mapCommand(ctx, &out, reg, []string{sub})
			took := time.Since(start)
			if took > 2*time.Second {
				t.Fatalf("mapCommand(%q) took %s after 80ms context deadline", sub, took)
			}
			if sub == "build" && err == nil {
				t.Fatalf("mapCommand(build) returned nil error on cancelled context; out=%q", out.String())
			}
		})
	}
}

func TestShowProvidersRespectsContextCancellation(t *testing.T) {
	// A local server that accepts the connection and hangs until the client's
	// request context is cancelled.
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	reg := pinnedTo(t, srv.URL+"/v1")
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	var out bytes.Buffer
	if err := showProviders(ctx, &out, reg); err != nil {
		t.Fatalf("showProviders: %v", err)
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Fatalf("showProviders took %s, expected cancellation well before 3s local scan timeout", took)
	}
}

func TestDoctorRespectsContextCancellation(t *testing.T) {
	stub := writeBlockingStub(t, "slow-probe")
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	t.Setenv("MANVI_VERIFY_BINARY", stub)
	t.Setenv("MANVI_GREP_BINARY", stub)
	t.Setenv("MANVI_STORE_BINARY", stub)
	t.Setenv("MANVI_MAP_BINARY", stub)
	t.Setenv("MANVI_PROJECT_ROOT", t.TempDir())

	reg := pinnedTo(t, srv.URL+"/v1")
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	var out bytes.Buffer
	if err := doctor(ctx, &out, reg); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("doctor took %s, expected cancellation well before 10s probe timeout", took)
	}
}

func TestLeaseRespectsContextCancellation(t *testing.T) {
	stub := writeBlockingStub(t, "dcstore")
	t.Setenv("MANVI_STORE_BINARY", stub)
	t.Setenv("MANVI_PROJECT_ROOT", t.TempDir())

	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()

	start := time.Now()
	var out bytes.Buffer
	err := lease(ctx, &out, []string{"list"})
	took := time.Since(start)
	if err == nil {
		t.Fatalf("lease(list) returned nil error on cancelled context; out=%q", out.String())
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) && took > 2*time.Second {
		t.Fatalf("lease(list) took %s with err=%v", took, err)
	}
	if took > 2*time.Second {
		t.Fatalf("lease(list) took %s, expected cancellation well before 15s timeout", took)
	}
}
