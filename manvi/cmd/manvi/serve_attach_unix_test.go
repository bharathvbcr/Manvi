//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/serve"
)

func TestTakeSocketFlagsAttachValidation(t *testing.T) {
	if _, attach, _, _, err := takeSocketFlags([]string{"--attach", "/tmp/mavi/serve.sock"}); err != nil || attach != "/tmp/mavi/serve.sock" {
		t.Fatalf("valid --attach failed: attach=%q err=%v", attach, err)
	}
	if _, _, _, _, err := takeSocketFlags([]string{"--attach", "relative.sock"}); err == nil {
		t.Fatal("expected relative --attach path to be rejected")
	}
	if _, _, _, _, err := takeSocketFlags([]string{"--listen", "/tmp/a.sock", "--attach", "/tmp/b.sock"}); err == nil {
		t.Fatal("expected --listen + --attach to be rejected")
	}
	if _, _, _, _, err := takeSocketFlags([]string{"--attach", "/tmp/a.sock", "--idle-exit", "5m"}); err == nil {
		t.Fatal("expected --attach + --idle-exit to be rejected")
	}
}

func TestAttachToSocketBridgesNDJSON(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "mvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "s", "serve.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := serve.ListenSocket(ctx, serve.SocketConfig{
		Path:     sockPath,
		Options:  serve.Options{HardRules: true},
		IdleExit: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("ListenSocket: %v", err)
	}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.Serve(ctx) }()
	defer func() {
		cancel()
		<-srvDone
	}()

	in := strings.NewReader("{\"id\":\"h1\",\"op\":\"hello\",\"params\":{\"protocol\":1}}\n{\"id\":\"s1\",\"op\":\"serve.status\"}\n")
	var out, notes bytes.Buffer
	if err := attachToSocket(ctx, &notes, sockPath, in, &out); err != nil {
		t.Fatalf("attachToSocket: %v (notes=%s)", err, notes.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON lines, got %d: %q", len(lines), out.String())
	}
	for i, wantID := range []string{"h1", "s1"} {
		var resp serve.Response
		if err := json.Unmarshal([]byte(lines[i]), &resp); err != nil {
			t.Fatalf("line %d unmarshal: %v", i, err)
		}
		if !resp.OK || resp.ID != wantID {
			t.Fatalf("line %d unexpected response: %+v", i, resp)
		}
	}
}

func TestAttachToSocketAbortsOnStalledStdoutWrite(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "mvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "serve.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	peerClosed := make(chan struct{})
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("{\"id\":\"h1\",\"ok\":true}\n"))
		buf := make([]byte, 16)
		_, _ = conn.Read(buf)
		close(peerClosed)
	}()

	inR, inW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})

	bw := &blockingWriter{unblock: make(chan struct{})}
	t.Cleanup(func() { close(bw.unblock) })

	var notes bytes.Buffer
	attachDone := make(chan error, 1)
	go func() {
		attachDone <- attachToSocketWith(t.Context(), &notes, sockPath, inR, bw, 60*time.Millisecond, serve.CheckSocketPlatform)
	}()

	// attachToSocketWith must return the stall error promptly even while bw.Write
	// remains blocked (bw.unblock is only closed during t.Cleanup).
	select {
	case err := <-attachDone:
		if err == nil || !strings.Contains(err.Error(), "stdout write stalled") {
			t.Fatalf("attachToSocketWith error = %v, want stdout write stalled error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("attachToSocketWith hung on stalled stdout write")
	}

	if !strings.Contains(notes.String(), "stdout write stalled") {
		t.Fatalf("notes = %q, want stall diagnostic", notes.String())
	}

	select {
	case <-peerClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("peer socket connection was not closed after stdout stall")
	}
}

func TestAttachToSocketRejectsUnsupportedPlatformBeforeDial(t *testing.T) {
	sockDir, err := os.MkdirTemp("", "mvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "serve.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	dialed := make(chan struct{}, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		_ = conn.Close()
		dialed <- struct{}{}
	}()

	var out, notes bytes.Buffer
	err = attachToSocketWith(
		t.Context(),
		&notes,
		sockPath,
		strings.NewReader(""),
		&out,
		defaultStdioWriteTimeout,
		func() error { return serve.ErrSocketUnsupported },
	)
	if !errors.Is(err, serve.ErrSocketUnsupported) {
		t.Fatalf("attachToSocketWith error = %v, want ErrSocketUnsupported", err)
	}

	select {
	case <-dialed:
		t.Fatal("attachToSocketWith dialed unix socket despite unsupported platform")
	case <-time.After(100 * time.Millisecond):
	}
}
