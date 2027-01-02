package computer

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"testing"
	"time"
)

func TestClientReadMultiplexesAXEventsWithConcurrentCalls(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{
		cmd:     &exec.Cmd{},
		in:      reqW,
		write:   make(chan struct{}, 1),
		pending: map[string]chan pendingResult{},
		done:    make(chan struct{}),
	}
	go c.read(respR)

	var writeMu sync.Mutex
	writeLine := func(v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err = respW.Write(append(raw, '\n'))
		return err
	}

	var opsMu sync.Mutex
	var ops []string
	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			opsMu.Lock()
			ops = append(ops, req.Op)
			opsMu.Unlock()

			switch req.Op {
			case "subscribe_ax":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":true,"pid":42}`)})
				// Immediately push unsolicited AX events interleaved with upcoming RPC replies.
				for seq := uint64(1); seq <= 5; seq++ {
					payload, _ := json.Marshal(AXEvent{
						SessionID:   req.SessionID,
						Epoch:       req.Epoch,
						PID:         42,
						Kind:        AXEventFocusedElementChanged,
						Seq:         seq,
						TimestampMS: 1000 + seq,
					})
					_ = writeLine(struct {
						Event   string          `json:"event"`
						Payload json.RawMessage `json:"payload"`
					}{Event: BrokerEventAX, Payload: payload})
				}
			case "unsubscribe_ax":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":false}`)})
			case "act":
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"action_id":"a1","delivery":"sent"}`)})
			default:
				_ = writeLine(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"ok":true}`)})
			}
		}
	}()
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close(); <-c.done })

	sess := Session{
		ID:     "sess-1",
		RunID:  "run-1",
		Epoch:  1,
		Window: Window{PID: 42, ID: 7, ProcessIdentity: "42:1:/app"},
	}

	subCtx, cancelSub := context.WithCancel(context.Background())
	evCh, err := c.SubscribeAXEvents(subCtx, sess)
	if err != nil {
		t.Fatalf("SubscribeAXEvents: %v", err)
	}

	// Issue concurrent RPC calls while unsolicited events are streaming.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := c.Act(context.Background(), sess, Action{ActionID: "a1"})
			if err != nil {
				errs <- err
				return
			}
			if r.ActionID != "a1" {
				errs <- fmt.Errorf("unexpected action_id %q", r.ActionID)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Act failed: %v", err)
	}

	// All 5 pushed events should have arrived without loss.
	for want := uint64(1); want <= 5; want++ {
		select {
		case ev := <-evCh:
			if ev.Seq != want || ev.Kind != AXEventFocusedElementChanged || ev.SessionID != sess.ID {
				t.Fatalf("got event %+v, want seq=%d", ev, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for AXEvent seq=%d", want)
		}
	}

	// Cancel subscription -> channel closes and unsubscribe_ax is sent without retiring broker.
	cancelSub()
	select {
	case _, ok := <-evCh:
		if ok {
			t.Fatal("expected evCh to close after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for evCh close")
	}

	// Broker must remain usable after subscription cancellation.
	if _, err := c.Act(context.Background(), sess, Action{ActionID: "a1"}); err != nil {
		t.Fatalf("broker unusable after unsubscribe: %v", err)
	}
}

func TestAXSubscriberDropsOldestUnderBurstWithoutBlockingReadLoop(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{
		cmd:     &exec.Cmd{},
		in:      reqW,
		write:   make(chan struct{}, 1),
		pending: map[string]chan pendingResult{},
		done:    make(chan struct{}),
	}
	go c.read(respR)

	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			switch req.Op {
			case "subscribe_ax":
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":true}`)})
				_, _ = respW.Write(append(out, '\n'))
				// Flood 100 events (> axSubscriberBuffer) before any reader drains evCh.
				for seq := uint64(1); seq <= 100; seq++ {
					payload, _ := json.Marshal(AXEvent{
						SessionID:   req.SessionID,
						Epoch:       req.Epoch,
						PID:         42,
						Kind:        AXEventValueChanged,
						Seq:         seq,
						TimestampMS: seq,
					})
					frame, _ := json.Marshal(struct {
						Event   string          `json:"event"`
						Payload json.RawMessage `json:"payload"`
					}{Event: BrokerEventAX, Payload: payload})
					_, _ = respW.Write(append(frame, '\n'))
				}
			case "probe":
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{}`)})
				_, _ = respW.Write(append(out, '\n'))
			case "unsubscribe_ax":
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":false}`)})
				_, _ = respW.Write(append(out, '\n'))
			}
		}
	}()
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close(); <-c.done })

	sess := Session{ID: "sess-burst", RunID: "run-1", Epoch: 1, Window: Window{PID: 42, ID: 7}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	evCh, err := c.SubscribeAXEvents(ctx, sess)
	if err != nil {
		t.Fatalf("SubscribeAXEvents: %v", err)
	}

	// Probe must still complete promptly even though evCh is completely unread.
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer probeCancel()
	if _, err := c.Probe(probeCtx); err != nil {
		t.Fatalf("Probe blocked by unread AX burst: %v", err)
	}

	// Drain buffered events and verify the newest event (seq=100) was retained.
	var seqs []uint64
	for {
		select {
		case ev := <-evCh:
			seqs = append(seqs, ev.Seq)
		default:
			goto done
		}
	}
done:
	if len(seqs) != axSubscriberBuffer {
		t.Fatalf("buffered len = %d, want %d", len(seqs), axSubscriberBuffer)
	}
	if seqs[len(seqs)-1] != 100 {
		t.Fatalf("last seq = %d, want 100 (drop-oldest)", seqs[len(seqs)-1])
	}
}

// SubscribeAX delivers the broker's debounced snapshots of the active session. A
// metadata-only ax_event is for SubscribeAXEvents and never becomes one.
func TestSubscribeAXUsesActiveSessionAndIgnoresMetadataEvents(t *testing.T) {
	if !readOnlyOps["subscribe_ax"] || !readOnlyOps["unsubscribe_ax"] {
		t.Fatal("subscribe_ax and unsubscribe_ax must be classified in readOnlyOps")
	}

	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{
		cmd:     &exec.Cmd{},
		in:      reqW,
		write:   make(chan struct{}, 1),
		pending: map[string]chan pendingResult{},
		done:    make(chan struct{}),
	}
	go c.read(respR)

	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			switch req.Op {
			case "attach":
				out, _ := json.Marshal(response{
					ID: req.ID,
					OK: true,
					Result: json.RawMessage(`{
						"session_id":"sess-live",
						"epoch":1,
						"mode":"drive",
						"window":{"pid":55,"window_id":11,"process_identity":"55:1:/app"}
					}`),
				})
				_, _ = respW.Write(append(out, '\n'))
			case "subscribe_ax":
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":true}`)})
				_, _ = respW.Write(append(out, '\n'))
				payload, _ := json.Marshal(AXEvent{
					SessionID:   "sess-live",
					Epoch:       1,
					PID:         55,
					Kind:        AXEventSheetCreated,
					Seq:         9,
					TimestampMS: 5555,
				})
				frame, _ := json.Marshal(struct {
					Event   string          `json:"event"`
					Payload json.RawMessage `json:"payload"`
				}{Event: BrokerEventAX, Payload: payload})
				_, _ = respW.Write(append(frame, '\n'))
				obs, _ := json.Marshal(Observation{
					ID: "ax-observation-9", Epoch: 1, CapturedAtMillis: 5555, Complete: true,
					Surface: OSWindowSurface(Window{PID: 55, ID: 11, ProcessIdentity: "55:1:/app"}),
				})
				push, _ := json.Marshal(map[string]any{
					"event": eventAXObservation, "session_id": "sess-live", "epoch": 1,
					"observation": json.RawMessage(obs),
				})
				_, _ = respW.Write(append(push, '\n'))
			case "unsubscribe_ax":
				out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{"subscribed":false}`)})
				_, _ = respW.Write(append(out, '\n'))
			}
		}
	}()
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close(); <-c.done })

	if _, err := c.SubscribeAX(context.Background()); err == nil {
		t.Fatal("expected SubscribeAX without active session to fail")
	}

	if _, err := c.Attach(context.Background(), "run-1", 55, nil); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	subCtx, cancel := context.WithCancel(context.Background())
	obsCh, err := c.SubscribeAX(subCtx)
	if err != nil {
		t.Fatalf("SubscribeAX: %v", err)
	}
	select {
	case obs := <-obsCh:
		if obs.ID != "ax-observation-9" || obs.Epoch != 1 || obs.CapturedAtMillis != 5555 {
			t.Fatalf("unexpected pushed observation: %+v", obs)
		}
		if len(obs.Nodes) != 0 || obs.Screenshot != nil {
			t.Fatalf("pushed observation must not carry raw nodes or screenshots: %+v", obs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pushed observation")
	}
	cancel()
	select {
	case _, ok := <-obsCh:
		if ok {
			t.Fatal("expected obsCh to close after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for obsCh close")
	}
}

// Both kinds of subscriber share one broker watcher, so it is released only when
// the last of either kind leaves.
func TestAXWatcherIsReleasedOnlyByTheLastSubscriberOfEitherKind(t *testing.T) {
	c, reqR, _, respW := newPipeTestClient(t)
	ops := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(reqR)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			ops <- req.Op
			out, _ := json.Marshal(response{ID: req.ID, OK: true, Result: json.RawMessage(`{}`)})
			_, _ = respW.Write(append(out, '\n'))
		}
	}()
	win := Window{PID: 7, ID: 11, ProcessIdentity: "7:1:/app"}
	sess := Session{ID: "sess-1", RunID: "run-1", Epoch: 1, Window: win, Surface: OSWindowSurface(win)}

	evCtx, cancelEvents := context.WithCancel(context.Background())
	defer cancelEvents()
	events, err := c.SubscribeAXEvents(evCtx, sess)
	if err != nil {
		t.Fatalf("SubscribeAXEvents: %v", err)
	}
	obsCtx, cancelSnapshots := context.WithCancel(context.Background())
	defer cancelSnapshots()
	snapshots, err := c.SubscribeAXSession(obsCtx, sess)
	if err != nil {
		t.Fatalf("SubscribeAXSession: %v", err)
	}
	cancelEvents()
	if _, ok := <-events; ok {
		t.Fatal("expected the event channel to close")
	}
	// A release sent here would show up among the ops counted below.
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	second, err := c.SubscribeAXEvents(secondCtx, sess)
	if err != nil {
		t.Fatalf("second SubscribeAXEvents: %v", err)
	}
	cancelSnapshots()
	if _, ok := <-snapshots; ok {
		t.Fatal("expected the snapshot channel to close")
	}
	select {
	case ev := <-second:
		t.Fatalf("remaining subscriber got %+v or was closed", ev)
	case <-time.After(50 * time.Millisecond):
	}
	for i := 0; i < 3; i++ {
		if op := <-ops; op != "subscribe_ax" {
			t.Fatalf("op %d = %q before the last subscriber left, want subscribe_ax", i, op)
		}
	}
	select {
	case op := <-ops:
		t.Fatalf("unexpected %q while a subscriber remained", op)
	default:
	}
	cancelSecond()
	select {
	case op := <-ops:
		if op != "unsubscribe_ax" {
			t.Fatalf("op = %q, want unsubscribe_ax", op)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("last subscriber left and the watcher was not released")
	}
}
