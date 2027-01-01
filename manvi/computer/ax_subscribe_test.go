package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"testing"
	"time"
)

func newPipeTestClient(t *testing.T) (*Client, *io.PipeReader, *io.PipeWriter, *io.PipeWriter) {
	t.Helper()
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{
		cmd:      &exec.Cmd{},
		in:       reqW,
		write:    make(chan struct{}, 1),
		pending:  map[string]chan pendingResult{},
		sessions: map[string]Session{},
		axSubs:   map[string]*axSubscription{},
		done:     make(chan struct{}),
	}
	go c.read(respR)
	t.Cleanup(func() {
		_ = respW.Close()
		_ = reqR.Close()
		<-c.done
	})
	return c, reqR, reqW, respW
}

func TestSubscribeAXDeliversValidatedSnapshotsDuringConcurrentCalls(t *testing.T) {
	c, reqR, _, respW := newPipeTestClient(t)
	var writeMu sync.Mutex
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = respW.Write(append(b, '\n'))
		return err
	}

	var mu sync.Mutex
	var ops []string
	win := Window{PID: 42, ID: 99, Title: "Bank", ProcessIdentity: "42:1:/bank", Scale: 1}
	sess := Session{ID: "sess-1", RunID: "run-1", Epoch: 1, Window: win, Surface: OSWindowSurface(win)}

	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			mu.Lock()
			ops = append(ops, req.Op)
			mu.Unlock()
			switch req.Op {
			case "attach":
				res, _ := json.Marshal(map[string]any{
					"session_id": sess.ID,
					"epoch":      sess.Epoch,
					"surface":    sess.Surface,
					"window":     sess.Window,
					"mode":       ModeDrive,
				})
				_ = writeLine(response{ID: req.ID, OK: true, Result: res})
			case "subscribe_ax":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":true}`)})
			case "unsubscribe_ax":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":false}`)})
			case "act":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"action_id":"a-1","delivery":"sent","verified":true}`)})
			case "observe":
				obs := Observation{
					ID:       "obs-rpc",
					Epoch:    1,
					Mode:     ObservationModeSemantic,
					Complete: true,
					Surface:  sess.Surface,
				}
				res, _ := json.Marshal(obs)
				_ = writeLine(response{ID: req.ID, OK: true, Result: res})
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	attached, err := c.Attach(ctx, "run-1", 42, nil)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	subCtx, subCancel := context.WithCancel(ctx)
	ch, err := c.SubscribeAX(subCtx)
	if err != nil {
		t.Fatalf("SubscribeAX: %v", err)
	}

	// Push an unsolicited frame with a screenshot attached (must be stripped),
	// plus an out-of-scope epoch and wrong window ID (must be dropped).
	badEpochObs, _ := json.Marshal(Observation{
		ID: "obs-bad-epoch", Epoch: 2, Complete: true, Surface: sess.Surface,
	})
	_ = writeLine(map[string]any{
		"event": eventAXObservation, "session_id": sess.ID, "epoch": 2, "observation": json.RawMessage(badEpochObs),
	})
	badWin := Window{PID: 42, ID: 777, ProcessIdentity: "42:1:/bank"}
	badWinObs, _ := json.Marshal(Observation{
		ID: "obs-bad-win", Epoch: 1, Complete: true, Surface: OSWindowSurface(badWin),
	})
	_ = writeLine(map[string]any{
		"event": eventAXObservation, "session_id": sess.ID, "epoch": 1, "observation": json.RawMessage(badWinObs),
	})
	badProc := Window{PID: 42, ID: 99, ProcessIdentity: "42:2:/other"}
	badProcObs, _ := json.Marshal(Observation{
		ID: "obs-bad-proc", Epoch: 1, Complete: true, Surface: OSWindowSurface(badProc),
	})
	_ = writeLine(map[string]any{
		"event": eventAXObservation, "session_id": sess.ID, "epoch": 1, "observation": json.RawMessage(badProcObs),
	})

	val := "$99.00"
	goodObs, _ := json.Marshal(Observation{
		ID:       "obs-good-1",
		Epoch:    1,
		Complete: true,
		Surface:  sess.Surface,
		Nodes:    []Node{{ID: "n1", Role: "text_field", Name: "Balance", Value: &val, Enabled: true}},
		Screenshot: &Screenshot{
			MIMEType: "image/png",
			Base64:   "AAAA",
			Width:    10,
			Height:   10,
		},
	})
	_ = writeLine(map[string]any{
		"event": eventAXObservation, "session_id": sess.ID, "epoch": 1, "observation": json.RawMessage(goodObs),
	})

	// Run concurrent Act and Observe calls alongside pushed frames.
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 5; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := c.Act(ctx, attached, Action{ActionID: "a-1", ObservationID: "obs-rpc", TargetID: "n1", Kind: "press", Effect: "read"}); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := c.ObserveMode(ctx, attached, ObservationModeSemantic); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent RPC failed under push traffic: %v", err)
	}

	select {
	case got := <-ch:
		if got.ID != "obs-good-1" {
			t.Fatalf("got observation ID %q, want obs-good-1", got.ID)
		}
		if got.Screenshot != nil {
			t.Fatalf("expected pushed observation screenshot to be stripped")
		}
		if len(got.Nodes) != 1 || got.Nodes[0].Value == nil || *got.Nodes[0].Value != "$99.00" {
			t.Fatalf("unexpected nodes: %+v", got.Nodes)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pushed observation")
	}

	// Cancelling subscription closes ch and sends unsubscribe_ax without retiring broker.
	subCancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected subscription channel to close on cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscription channel close")
	}

	// Broker remains usable after subscription cancellation (readOnlyOps).
	if _, err := c.ObserveMode(ctx, attached, ObservationModeSemantic); err != nil {
		t.Fatalf("client retired after cancelling AX subscription: %v", err)
	}
}

func TestSubscribeAXDropOldestUnderBurstStress(t *testing.T) {
	c, reqR, _, respW := newPipeTestClient(t)
	var writeMu sync.Mutex
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = respW.Write(append(b, '\n'))
		return err
	}

	win := Window{PID: 7, ID: 11, Title: "Chatty", ProcessIdentity: "7:1:/chatty", Scale: 1}
	sess := Session{ID: "sess-stress", RunID: "run-1", Epoch: 1, Window: win, Surface: OSWindowSurface(win)}

	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			switch req.Op {
			case "subscribe_ax":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":true}`)})
			case "unsubscribe_ax":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":false}`)})
			case "observe":
				obs := Observation{ID: "obs-live", Epoch: 1, Mode: ObservationModeSemantic, Complete: true, Surface: sess.Surface}
				res, _ := json.Marshal(obs)
				_ = writeLine(response{ID: req.ID, OK: true, Result: res})
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.SubscribeAXSession(ctx, sess)
	if err != nil {
		t.Fatalf("SubscribeAXSession: %v", err)
	}

	// Blast 500 unsolicited observation frames without reading ch; Client.read
	// must never block and concurrent Observe calls must complete promptly.
	const total = 500
	for i := 1; i <= total; i++ {
		obs, _ := json.Marshal(Observation{
			ID:       fmt.Sprintf("burst-%d", i),
			Epoch:    1,
			Complete: true,
			Surface:  sess.Surface,
		})
		if err := writeLine(map[string]any{
			"event": eventAXObservation, "session_id": sess.ID, "epoch": 1, "observation": json.RawMessage(obs),
		}); err != nil {
			t.Fatalf("write burst %d: %v", i, err)
		}
	}

	// Concurrent observe completes immediately even with unread burst queue.
	obsCtx, obsCancel := context.WithTimeout(ctx, 2*time.Second)
	defer obsCancel()
	if _, err := c.ObserveMode(obsCtx, sess, ObservationModeSemantic); err != nil {
		t.Fatalf("ObserveMode stalled under burst traffic: %v", err)
	}

	// Drain bounded channel: at most axSubQueueDepth items, containing the newest frames.
	var received []string
	for {
		select {
		case o := <-ch:
			received = append(received, o.ID)
		default:
			goto done
		}
	}
done:
	if len(received) == 0 || len(received) > axSubQueueDepth {
		t.Fatalf("received %d items (%v), want 1..=%d", len(received), received, axSubQueueDepth)
	}
	if received[len(received)-1] != fmt.Sprintf("burst-%d", total) {
		t.Fatalf("latest received = %q, want burst-%d", received[len(received)-1], total)
	}
}

func TestSubscribeAXReturnsStructuredUnsupportedErrorOnNonMacOS(t *testing.T) {
	c, reqR, _, respW := newPipeTestClient(t)
	win := Window{PID: 7, ID: 11, ProcessIdentity: "7:1:/app"}
	sess := Session{ID: "sess-1", RunID: "run-1", Epoch: 1, Window: win, Surface: OSWindowSurface(win)}

	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			out, _ := json.Marshal(response{
				ID: req.ID,
				OK: false,
				Error: &BrokerError{
					Code:     "unsupported_platform",
					Message:  "Accessibility push watcher is only supported on macOS",
					Delivery: "not_sent",
				},
			})
			_, _ = respW.Write(append(out, '\n'))
		}
	}()

	ch, err := c.SubscribeAXSession(context.Background(), sess)
	if ch != nil {
		t.Fatalf("expected nil channel on unsupported_platform")
	}
	var be *BrokerError
	if !errors.As(err, &be) || be.Code != "unsupported_platform" {
		t.Fatalf("err = %v, want BrokerError{Code: unsupported_platform}", err)
	}
}
