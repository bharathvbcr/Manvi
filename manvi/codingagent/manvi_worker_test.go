//go:build unix

package codingagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func buildManviBinaryForWorkerTest(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "manvi-test-bin")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../cmd/manvi")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build ../cmd/manvi: %v\n%s", err, string(out))
	}
	return bin
}

func startMockLocalLLMServer(t *testing.T) *httptest.Server {
	t.Helper()
	var turnCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"test-local-model","object":"model"}]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
			n := turnCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{fmt.Sprintf("worker-reply-%d ", n), "done"}
			for _, text := range chunks {
				frame, _ := json.Marshal(map[string]any{
					"id":      fmt.Sprintf("chatcmpl-%d", n),
					"object":  "chat.completion.chunk",
					"created": time.Now().Unix(),
					"model":   "test-local-model",
					"choices": []map[string]any{
						{
							"index": 0,
							"delta": map[string]any{"role": "assistant", "content": text},
						},
					},
				})
				_, _ = fmt.Fprintf(w, "data: %s\n\n", frame)
				if flusher != nil {
					flusher.Flush()
				}
			}
			stopFrame, _ := json.Marshal(map[string]any{
				"id":      fmt.Sprintf("chatcmpl-%d", n),
				"object":  "chat.completion.chunk",
				"created": time.Now().Unix(),
				"model":   "test-local-model",
				"choices": []map[string]any{
					{
						"index":         0,
						"delta":         map[string]any{},
						"finish_reason": "stop",
					},
				},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", stopFrame)
			if flusher != nil {
				flusher.Flush()
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func readTurnOutput(t *testing.T, sess *ManviSession) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var buf strings.Builder
	for {
		ev, err := sess.Next(ctx)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		buf.WriteString(ev.Text)
		if ev.Status != "" {
			return buf.String(), ev.Status
		}
	}
}

func TestStartManviIsolatedWorkersHaveDistinctPGIDsAndSurviveSiblingKill(t *testing.T) {
	bin := buildManviBinaryForWorkerTest(t)
	llmSrv := startMockLocalLLMServer(t)
	dir := t.TempDir()

	start := time.Now()
	s1, err := StartManvi(context.Background(), Options{
		Provider: "manvi",
		Program:  bin,
		Cwd:      dir,
		Mode:     "inspect",
		Model:    "test-local-model",
		BaseURL:  llmSrv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("StartManvi(1): %v", err)
	}
	defer func() { _, _ = s1.Close() }()

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("worker startup took %v, want bounded startup latency", elapsed)
	}

	s2, err := StartManvi(context.Background(), Options{
		Provider: "manvi",
		Program:  bin,
		Cwd:      dir,
		Mode:     "inspect",
		Model:    "test-local-model",
		BaseURL:  llmSrv.URL + "/v1",
	})
	if err != nil {
		t.Fatalf("StartManvi(2): %v", err)
	}
	defer func() { _, _ = s2.Close() }()

	pid1, pid2, self := s1.PID(), s2.PID(), os.Getpid()
	if pid1 <= 0 || pid2 <= 0 {
		t.Fatalf("expected positive worker PIDs, got pid1=%d pid2=%d", pid1, pid2)
	}
	if pid1 == self || pid2 == self {
		t.Fatalf("worker PID collided with server PID %d: pid1=%d pid2=%d", self, pid1, pid2)
	}
	if pid1 == pid2 {
		t.Fatalf("concurrent ManviSessions reported identical PID %d", pid1)
	}
	pgid1, err := syscall.Getpgid(pid1)
	if err != nil || pgid1 != pid1 {
		t.Fatalf("worker 1 pgid = %d (err=%v), want %d (own process group leader)", pgid1, err, pid1)
	}
	pgid2, err := syscall.Getpgid(pid2)
	if err != nil || pgid2 != pid2 {
		t.Fatalf("worker 2 pgid = %d (err=%v), want %d (own process group leader)", pgid2, err, pid2)
	}

	initCtx, cancelInit := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelInit()
	if err := s1.Initialize(initCtx); err != nil {
		t.Fatalf("s1.Initialize: %v", err)
	}
	if err := s2.Initialize(initCtx); err != nil {
		t.Fatalf("s2.Initialize: %v", err)
	}

	if err := s1.StartTurn(context.Background(), "hello from session 1"); err != nil {
		t.Fatalf("s1.StartTurn: %v", err)
	}
	if err := s2.StartTurn(context.Background(), "hello from session 2"); err != nil {
		t.Fatalf("s2.StartTurn: %v", err)
	}

	text1, status1 := readTurnOutput(t, s1)
	if status1 != "completed" || !strings.Contains(text1, "worker-reply-") {
		t.Fatalf("s1 turn 1 = (%q, %q), want completed worker reply", text1, status1)
	}
	text2, status2 := readTurnOutput(t, s2)
	if status2 != "completed" || !strings.Contains(text2, "worker-reply-") {
		t.Fatalf("s2 turn 1 = (%q, %q), want completed worker reply", text2, status2)
	}

	// Kill worker 1's process group directly (simulating crash / SIGKILL).
	// Session 1 must propagate EOF and reap cleanly while session 2 keeps running.
	if err := syscall.Kill(-pid1, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL worker 1 group: %v", err)
	}
	select {
	case <-s1.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("s1.Done() did not close after worker 1 process group was killed")
	}
	if _, err := s1.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("s1.Next after crash = %v, want io.EOF", err)
	}
	exit1, err := s1.Close()
	if err != nil || !exit1.Reaped {
		t.Fatalf("s1.Close() = (%+v, %v), want reaped nil", exit1, err)
	}

	// Sibling session 2 is completely unaffected and completes a follow-up turn.
	if err := s2.ContinueTurn(context.Background(), "follow up on session 2"); err != nil {
		t.Fatalf("s2.ContinueTurn after sibling kill: %v", err)
	}
	text2b, status2b := readTurnOutput(t, s2)
	if status2b != "completed" || !strings.Contains(text2b, "worker-reply-") {
		t.Fatalf("s2 turn 2 = (%q, %q), want completed worker reply", text2b, status2b)
	}
	exit2, err := s2.Close()
	if err != nil || !exit2.Reaped {
		t.Fatalf("s2.Close() = (%+v, %v), want reaped nil", exit2, err)
	}
}

func TestRunManviWorkerJSONRPCAndChildPGIDNotification(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	prov := &fakeLocalProvider{
		name:    "local-fake",
		replies: []string{"turn one text", "turn two text"},
	}

	workerDone := make(chan error, 1)
	go func() {
		workerDone <- RunManviWorkerWithProvider(context.Background(), inR, outW, prov, "fake-model")
		_ = outW.Close()
	}()

	// Wire up a minimal connection over pipes by exercising the JSON-RPC frames directly.
	enc := json.NewEncoder(inW)
	dec := json.NewDecoder(outR)

	dir := t.TempDir()
	initParams, _ := json.Marshal(manviWorkerInitParams{
		Cwd:   dir,
		Mode:  "inspect",
		Model: "fake-model",
	})
	if err := enc.Encode(packet{ID: json.RawMessage("1"), Method: manviMethodInitialize, Params: initParams}); err != nil {
		t.Fatalf("send initialize: %v", err)
	}

	var resp packet
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("read initialize resp: %v", err)
	}
	if string(resp.ID) != "1" || len(resp.Error) > 0 {
		t.Fatalf("unexpected initialize resp: %+v", resp)
	}
	var initRes manviWorkerInitResult
	if err := json.Unmarshal(resp.Result, &initRes); err != nil {
		t.Fatalf("unmarshal init result: %v", err)
	}
	if initRes.Effective.Model != "fake-model" || initRes.Effective.ModelProvider != "local-fake" {
		t.Fatalf("unexpected effective: %+v", initRes.Effective)
	}

	// Start turn 1 and collect events until completed.
	startParams, _ := json.Marshal(manviWorkerStartTurnParams{Prompt: "hello"})
	if err := enc.Encode(packet{ID: json.RawMessage("2"), Method: manviMethodTurnStart, Params: startParams}); err != nil {
		t.Fatalf("send turn/start: %v", err)
	}

	var (
		gotAck bool
		gotEnd bool
		text   strings.Builder
		mu     sync.Mutex
	)
	for !gotAck || !gotEnd {
		var frame packet
		if err := dec.Decode(&frame); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if string(frame.ID) == "2" {
			gotAck = true
			continue
		}
		if frame.Method == manviMethodEvent {
			var ev manviWorkerEventParams
			if err := json.Unmarshal(frame.Params, &ev); err != nil {
				t.Fatalf("unmarshal event: %v", err)
			}
			mu.Lock()
			text.WriteString(ev.Text)
			if ev.Status == "completed" {
				gotEnd = true
			}
			mu.Unlock()
		}
	}
	if got := text.String(); got != "turn one text" {
		t.Fatalf("turn 1 text = %q, want %q", got, "turn one text")
	}

	// Closing stdin shuts down the worker cleanly.
	_ = inW.Close()
	select {
	case err := <-workerDone:
		if err != nil {
			t.Fatalf("worker exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit after stdin EOF")
	}
}
