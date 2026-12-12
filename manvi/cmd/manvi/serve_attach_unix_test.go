//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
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
