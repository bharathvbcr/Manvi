package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// slowBroker is a stand-in broker that answers each request, echoing its id,
// after delay seconds.
func slowBroker(t *testing.T, delay string) *Client {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in broker is a shell script")
	}
	script := "#!/bin/sh\nwhile read line; do\n id=$(printf '%s' \"$line\" | sed -E 's/.*\"id\":\"([^\"]*)\".*/\\1/')\n sleep " + delay +
		"\n printf '{\"id\":\"%s\",\"ok\":true,\"result\":{\"answered\":\"%s\"}}\\n' \"$id\" \"$id\"\ndone\n"
	bin := filepath.Join(t.TempDir(), "manvi-desktop")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in executable under t.TempDir must be executable
		t.Fatal(err)
	}
	c, err := Start(context.Background(), bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// A read that outlives the runner's per-operation deadline must cost that one
// call, not the run: nothing in the repository starts a second broker, so a
// retired one leaves computer use dead until the process restarts.
func TestSlowReadOnlyCallDoesNotRetireTheBroker(t *testing.T) {
	for _, op := range []string{"observe", "resolve", "probe"} {
		t.Run(op, func(t *testing.T) {
			c := slowBroker(t, "0.4")
			slow, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			if _, err := c.Call(slow, op, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the slow call err = %v, want the deadline", err)
			}
			next, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			raw, err := c.Call(next, op, nil, nil)
			if err != nil {
				t.Fatalf("a call after a slow one failed: %v", err)
			}
			// The first request's late reply was discarded; this one is its own.
			var got struct{ Answered string }
			if err := json.Unmarshal(raw, &got); err != nil || got.Answered != "request-2" {
				t.Fatalf("the second call was answered with %s (err %v), want request-2's own reply", raw, err)
			}
		})
	}
}

// Every other op may act, or lift a fence, or move focus, so a cancel after its
// request is written retires the broker. An op nobody listed fails closed.
func TestCancelAfterWriteRetiresTheBrokerExceptForReadOnlyOps(t *testing.T) {
	for op, readOnly := range map[string]bool{
		"probe": true, "observe": true, "resolve": true, "pause": true, "detach": true,
		"act": false, "human_act": false, "approve": false, "attach": false, "focus": false, "resume": false,
		"an-op-added-later": false,
	} {
		t.Run(op, func(t *testing.T) {
			reqR, reqW := io.Pipe()
			respR, respW := io.Pipe()
			c := &Client{cmd: &exec.Cmd{}, in: reqW, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: make(chan struct{})}
			go c.read(respR)
			t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close() })
			got := make(chan struct{}, 1)
			go func() {
				sc := bufio.NewScanner(reqR)
				for sc.Scan() {
					var req request
					if json.Unmarshal(sc.Bytes(), &req) == nil && req.Op == "cancel" {
						out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"cancelled":true}`)})
						_, _ = respW.Write(append(out, '\n'))
						continue
					}
					select {
					case got <- struct{}{}:
					default:
					}
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			returned := make(chan error, 1)
			go func() { _, err := c.Call(ctx, op, nil, nil); returned <- err }()
			<-got
			// The write goroutine frees the slot after it has reported the finished
			// write, so an empty slot means Call can see the write is done.
			for len(c.write) != 0 {
				time.Sleep(time.Millisecond)
			}
			cancel()
			if err := <-returned; !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			c.mu.Lock()
			retired := c.closed
			c.mu.Unlock()
			if retired == readOnly {
				t.Fatalf("broker retired = %v after a cancelled %s, want %v", retired, op, !readOnly)
			}
		})
	}
}

// A stateful broker enforces session.pending and returns session_busy when a
// second observe arrives before the first finishes. Cancelling the first observe
// must send a cancel request that clears session.pending so an immediate retry
// succeeds without retiring the broker or advancing session.epoch.
func TestCancelledObserveAllowsImmediateRetryWithoutSessionBusy(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{cmd: &exec.Cmd{}, in: reqW, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: make(chan struct{})}
	go c.read(respR)
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close() })

	firstStarted := make(chan struct{}, 1)
	cancelReceived := make(chan request, 1)
	session := Session{ID: "session-1", RunID: "run-1", Epoch: 3}

	go func() {
		sc := bufio.NewScanner(reqR)
		var pendingID string
		for sc.Scan() {
			var req request
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				return
			}
			switch req.Op {
			case "observe":
				if pendingID != "" {
					out, _ := json.Marshal(response{
						ID:    req.ID,
						OK:    false,
						Error: &BrokerError{Code: "session_busy", Message: "A native operation is already in progress for this session", Delivery: "not_sent"},
					})
					_, _ = respW.Write(append(out, '\n'))
					continue
				}
				if req.ID == "request-1" {
					pendingID = req.ID
					select {
					case firstStarted <- struct{}{}:
					default:
					}
					// Hold request-1 until cancel arrives.
					continue
				}
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"observation_id":"obs-2","epoch":3}`)})
				_, _ = respW.Write(append(out, '\n'))
			case "cancel":
				var payload struct {
					RequestID string `json:"request_id"`
				}
				if err := json.Unmarshal(req.Payload, &payload); err != nil {
					return
				}
				if req.SessionID != session.ID || req.RunID != session.RunID || req.Epoch != session.Epoch {
					out, _ := json.Marshal(response{
						ID:    req.ID,
						OK:    false,
						Error: &BrokerError{Code: "stale_epoch", Message: "Session context mismatch", Delivery: "not_sent"},
					})
					_, _ = respW.Write(append(out, '\n'))
					continue
				}
				cancelled := false
				if pendingID != "" && pendingID == payload.RequestID {
					cancelled = true
					pendingID = ""
					origFail, _ := json.Marshal(response{
						ID:    payload.RequestID,
						OK:    false,
						Error: &BrokerError{Code: "cancelled", Message: "Native read-only operation cancelled", Delivery: "not_sent"},
					})
					_, _ = respW.Write(append(origFail, '\n'))
				}
				select {
				case cancelReceived <- req:
				default:
				}
				res, _ := json.Marshal(map[string]any{"cancelled": cancelled, "request_id": payload.RequestID})
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: res})
				_, _ = respW.Write(append(out, '\n'))
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() { _, err := c.Call(ctx, "observe", &session, nil); returned <- err }()
	<-firstStarted
	for len(c.write) != 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("first observe err = %v, want context.Canceled", err)
	}

	select {
	case cancelReq := <-cancelReceived:
		if cancelReq.SessionID != session.ID || cancelReq.RunID != session.RunID || cancelReq.Epoch != session.Epoch {
			t.Fatalf("cancel request context = (%q, %q, %d), want (%q, %q, %d)", cancelReq.SessionID, cancelReq.RunID, cancelReq.Epoch, session.ID, session.RunID, session.Epoch)
		}
	default:
		t.Fatal("broker never received cancel for abandoned observe")
	}

	c.mu.Lock()
	retired := c.closed
	c.mu.Unlock()
	if retired {
		t.Fatal("broker was retired after successful read-only cancel")
	}

	retryCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	raw, err := c.Call(retryCtx, "observe", &session, nil)
	if err != nil {
		t.Fatalf("immediate retry observe failed: %v", err)
	}
	var got struct {
		ObservationID string `json:"observation_id"`
		Epoch         uint64 `json:"epoch"`
	}
	if err := json.Unmarshal(raw, &got); err != nil || got.ObservationID != "obs-2" || got.Epoch != session.Epoch {
		t.Fatalf("retry observe returned %s (err %v), want obs-2 at epoch %d", raw, err, session.Epoch)
	}
}

// A wedged broker that never answers cancel must be retired via c.stop so
// callers fail closed instead of reusing an unresponsive broker.
func TestWedgedBrokerFailingCancelIsRetired(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{cmd: &exec.Cmd{}, in: reqW, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: make(chan struct{})}
	go c.read(respR)
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close() })

	got := make(chan string, 2)
	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) == nil {
				got <- req.Op
			}
			// Deliberately never write any response (wedged broker).
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan error, 1)
	go func() { _, err := c.Call(ctx, "observe", nil, nil); returned <- err }()
	if op := <-got; op != "observe" {
		t.Fatalf("first op = %q, want observe", op)
	}
	for len(c.write) != 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if op := <-got; op != "cancel" {
		t.Fatalf("second op = %q, want cancel", op)
	}
	if err := <-returned; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	c.mu.Lock()
	retired := c.closed
	c.mu.Unlock()
	if !retired {
		t.Fatal("wedged broker that did not answer cancel was not retired")
	}
	if _, err := c.Call(context.Background(), "observe", nil, nil); err == nil {
		t.Fatal("subsequent call on retired broker unexpectedly succeeded")
	}
}

// A reply that is in hand as the context ends is a completed call: the caller
// gets the receipt, not a cancellation, and the broker is left alone. select
// picks at random between a ready reply and a done context, so the state is
// built directly: both are ready every time.
func TestReplyInHandWinsOverCancellation(t *testing.T) {
	for _, op := range []string{"act", "observe"} {
		for range 50 {
			c := &Client{cmd: &exec.Cmd{}, in: nopWriteCloser{}, write: make(chan struct{}, 1), pending: map[string]chan pendingResult{}, done: make(chan struct{})}
			ch := make(chan pendingResult, 1)
			ch <- pendingResult{response: response{ID: "request-1", OK: true, Result: json.RawMessage(`{"done":true}`)}}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			raw, err := c.awaitReply(ctx, "request-1", op, nil, ch)
			if err != nil || string(raw) != `{"done":true}` {
				t.Fatalf("%s: a call whose reply had arrived returned %s, %v", op, raw, err)
			}
			c.mu.Lock()
			retired := c.closed
			c.mu.Unlock()
			if retired {
				t.Fatalf("%s: the broker was retired though the call completed", op)
			}
		}
	}
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }
