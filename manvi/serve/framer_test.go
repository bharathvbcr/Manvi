package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

// livePipeClient drives Server.Serve over an open io.Pipe to verify that every
// error and response flushes immediately without waiting for EOF.
type livePipeClient struct {
	t      *testing.T
	inW    *io.PipeWriter
	outR   *bufio.Reader
	cancel context.CancelFunc
	done   chan error
	n      int
}

func startLiveStdioServer(t *testing.T) *livePipeClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	srv := New(outW, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, inR)
		_ = outW.Close()
	}()
	c := &livePipeClient{
		t:      t,
		inW:    inW,
		outR:   bufio.NewReader(outR),
		cancel: cancel,
		done:   done,
	}
	t.Cleanup(func() {
		_ = inW.Close()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("live stdio server did not stop")
		}
	})
	return c
}

func (c *livePipeClient) writeRaw(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.inW, line); err != nil {
		c.t.Fatalf("writeRaw: %v", err)
	}
}

func (c *livePipeClient) send(op string, params any) string {
	c.t.Helper()
	c.n++
	id := fmt.Sprintf("p%d", c.n)
	req := Request{ID: id, Op: op}
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			c.t.Fatal(err)
		}
		req.Params = raw
	}
	line, err := json.Marshal(req)
	if err != nil {
		c.t.Fatal(err)
	}
	c.writeRaw(string(line) + "\n")
	return id
}

func (c *livePipeClient) readResponse(timeout time.Duration) Response {
	c.t.Helper()
	type result struct {
		line []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := c.outR.ReadBytes('\n')
		ch <- result{line, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			c.t.Fatalf("readResponse: %v", res.err)
		}
		var resp Response
		if err := json.Unmarshal(res.line, &resp); err != nil {
			c.t.Fatalf("unmarshal response %q: %v", res.line, err)
		}
		return resp
	case <-time.After(timeout):
		c.t.Fatalf("timed out after %v waiting for flushed response", timeout)
		return Response{}
	}
}

func (c *livePipeClient) call(op string, params any) Response {
	c.t.Helper()
	id := c.send(op, params)
	resp := c.readResponse(3 * time.Second)
	if resp.ID != id {
		c.t.Fatalf("response id = %q, want %q", resp.ID, id)
	}
	return resp
}

func TestStdioHandshakeRequiredFlushesImmediately(t *testing.T) {
	c := startLiveStdioServer(t)

	for _, op := range []string{OpPolicyCheckFile, OpServeStatus, OpServeTakeover, OpGovernanceStatus} {
		resp := c.call(op, nil)
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrHandshakeRequired {
			t.Fatalf("pre-hello %s: got %+v, want %s", op, resp, ErrHandshakeRequired)
		}
	}

	// Completing hello transitions the connection to controlling.
	helloResp := c.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "stdio-host"})
	if !helloResp.OK {
		t.Fatalf("hello failed: %+v", helloResp.Error)
	}

	// Subsequent operations now execute normally.
	govResp := c.call(OpGovernanceStatus, nil)
	if !govResp.OK {
		t.Fatalf("post-hello governance.status failed: %+v", govResp.Error)
	}
}

func TestStdioProtocolMismatchPermanentlyLatchesFailedState(t *testing.T) {
	c := startLiveStdioServer(t)

	badHello := c.call(OpHello, HelloParams{Protocol: ProtocolVersion + 99, Host: "bad-host"})
	if badHello.OK || badHello.Error == nil || badHello.Error.Code != ErrBadRequest {
		t.Fatalf("mismatched hello: got %+v, want %s", badHello, ErrBadRequest)
	}

	// Even a valid hello cannot recover a failed connection.
	retryHello := c.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "good-host"})
	if retryHello.OK || retryHello.Error == nil || retryHello.Error.Code != ErrBadRequest {
		t.Fatalf("retry hello after mismatch: got %+v, want %s", retryHello, ErrBadRequest)
	}

	// Any other operation is also permanently refused.
	govResp := c.call(OpGovernanceStatus, nil)
	if govResp.OK || govResp.Error == nil || govResp.Error.Code != ErrBadRequest {
		t.Fatalf("op after mismatch: got %+v, want %s", govResp, ErrBadRequest)
	}
}

func TestStdioFramingParityAndImmediateFlush(t *testing.T) {
	c := startLiveStdioServer(t)

	// Empty lines are silently skipped; malformed JSON and missing ID flush immediately.
	c.writeRaw("\n\nnot-json\n")
	badJSON := c.readResponse(3 * time.Second)
	if badJSON.OK || badJSON.Error == nil || badJSON.Error.Code != ErrBadRequest {
		t.Fatalf("malformed JSON: got %+v, want %s", badJSON, ErrBadRequest)
	}

	c.writeRaw(`{"op":"hello"}` + "\n")
	noID := c.readResponse(3 * time.Second)
	if noID.OK || noID.Error == nil || noID.Error.Code != ErrBadRequest {
		t.Fatalf("missing id: got %+v, want %s", noID, ErrBadRequest)
	}

	// Pipeline valid hello + a >4 KiB request in a single write to verify
	// controlling stdio connections accept lines above maxWaitingLine (4 KiB).
	helloLine := `{"id":"h1","op":"hello","params":{"protocol":1,"host":"pipe-host"}}` + "\n"
	largePad := strings.Repeat("x", maxWaitingLine+4096)
	largeReq := fmt.Sprintf(`{"id":"big-post","op":"policy.check.file","params":{"path":"foo.go","content":%q}}`+"\n", largePad)
	c.writeRaw(helloLine + largeReq)

	r1 := c.readResponse(3 * time.Second)
	if !r1.OK || r1.ID != "h1" {
		t.Fatalf("pipelined hello: got %+v", r1)
	}
	r2 := c.readResponse(3 * time.Second)
	if r2.ID != "big-post" {
		t.Fatalf("pipelined large req id = %q, want %q", r2.ID, "big-post")
	}
	if r2.Error != nil && r2.Error.Code == ErrTooLarge {
		t.Fatalf("pipelined large req after hello was wrongly rejected as E_TOO_LARGE: %+v", r2.Error)
	}
}

func TestSocketHandshakeRequiredAndFailedLatch(t *testing.T) {
	h := startSocketServer(t, SocketConfig{})

	// Controlling connection must complete hello first.
	ctrl := h.dialRaw()
	for _, op := range []string{OpServeStatus, OpPolicyCheckFile, OpServeTakeover} {
		resp := ctrl.call(op, nil)
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrHandshakeRequired {
			t.Fatalf("controlling pre-hello %s: got %+v, want %s", op, resp, ErrHandshakeRequired)
		}
	}
	if resp := ctrl.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "waylode"}); !resp.OK {
		t.Fatalf("ctrl hello failed: %+v", resp.Error)
	}

	// Waiting connection must also complete hello before serve.status or serve.takeover.
	waiter := h.dialRaw()
	for _, op := range []string{OpServeStatus, OpServeTakeover, OpPolicyCheckFile} {
		resp := waiter.call(op, nil)
		if resp.OK || resp.Error == nil || resp.Error.Code != ErrHandshakeRequired {
			t.Fatalf("waiting pre-hello %s: got %+v, want %s", op, resp, ErrHandshakeRequired)
		}
	}

	// Protocol mismatch on waiting connection permanently latches sessionFailed.
	badWaiter := h.dialRaw()
	badResp := badWaiter.call(OpHello, HelloParams{Protocol: ProtocolVersion + 7, Host: "broken"})
	if badResp.OK || badResp.Error == nil || badResp.Error.Code != ErrBadRequest {
		t.Fatalf("waiting mismatched hello: got %+v, want %s", badResp, ErrBadRequest)
	}
	retryResp := badWaiter.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "retry"})
	if retryResp.OK || retryResp.Error == nil || retryResp.Error.Code != ErrBadRequest {
		t.Fatalf("waiting retry hello after mismatch: got %+v, want %s", retryResp, ErrBadRequest)
	}
	statusAfterFail := badWaiter.call(OpServeStatus, nil)
	if statusAfterFail.OK || statusAfterFail.Error == nil || statusAfterFail.Error.Code != ErrBadRequest {
		t.Fatalf("waiting serve.status after mismatch: got %+v, want %s", statusAfterFail, ErrBadRequest)
	}
	badWaiter.close()

	// Waiting connection oversized line (>4 KiB) returns E_TOO_LARGE with ID recovery.
	if resp := waiter.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "jarvis"}); !resp.OK {
		t.Fatalf("waiter hello failed: %+v", resp.Error)
	}
	bigWaitLine := fmt.Sprintf(`{"id":"w-big","op":"serve.status","params":{"pad":%q}}`+"\n", strings.Repeat("z", maxWaitingLine+256))
	if _, err := waiter.conn.Write([]byte(bigWaitLine)); err != nil {
		t.Fatalf("write oversized waiting line: %v", err)
	}
	bigResp, err := waiter.read(3 * time.Second)
	if err != nil {
		t.Fatalf("read oversized waiting response: %v", err)
	}
	if bigResp.OK || bigResp.Error == nil || bigResp.Error.Code != ErrTooLarge || bigResp.ID != "w-big" {
		t.Fatalf("oversized waiting line: got %+v, want E_TOO_LARGE with id w-big", bigResp)
	}
}

func TestSocketServeStatusReportsControllerHostAcrossHandoverAndTakeover(t *testing.T) {
	h := startSocketServer(t, SocketConfig{})

	decodeStatus := func(t *testing.T, c *socketClient) ServeStatusResult {
		t.Helper()
		resp := c.call(OpServeStatus, nil)
		if !resp.OK {
			t.Fatalf("serve.status failed: %+v", resp.Error)
		}
		var st ServeStatusResult
		if err := json.Unmarshal(resp.Result, &st); err != nil {
			t.Fatalf("decode serve.status: %v", err)
		}
		return st
	}

	// Controller 1: waylode.
	c1 := h.dialRaw()
	if resp := c1.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "waylode"}); !resp.OK {
		t.Fatalf("c1 hello failed: %+v", resp.Error)
	}
	st1 := decodeStatus(t, c1)
	if !st1.Controller || st1.ControllerHost != "waylode" {
		t.Fatalf("c1 status = %+v, want controller=true controller_host=waylode", st1)
	}

	// Waiter 2: jarvis sees waylode as controller_host.
	c2 := h.dialRaw()
	if resp := c2.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "jarvis"}); !resp.OK {
		t.Fatalf("c2 hello failed: %+v", resp.Error)
	}
	st2 := decodeStatus(t, c2)
	if st2.Controller || st2.ControllerHost != "waylode" {
		t.Fatalf("c2 waiting status = %+v, want controller=false controller_host=waylode", st2)
	}

	// Closing c1 promotes c2 (FIFO); controller_host updates to jarvis.
	c1.close()
	waitFor(t, "c2 promoted to controller", func() bool {
		st := decodeStatus(t, c2)
		return st.Controller && st.ControllerHost == "jarvis"
	})

	// Client 3: vani sees jarvis, then takes over; controller_host updates to vani.
	c3 := h.dialRaw()
	if resp := c3.call(OpHello, HelloParams{Protocol: ProtocolVersion, Host: "vani"}); !resp.OK {
		t.Fatalf("c3 hello failed: %+v", resp.Error)
	}
	st3Before := decodeStatus(t, c3)
	if st3Before.Controller || st3Before.ControllerHost != "jarvis" {
		t.Fatalf("c3 pre-takeover status = %+v, want controller=false controller_host=jarvis", st3Before)
	}
	takeoverResp := c3.call(OpServeTakeover, nil)
	if !takeoverResp.OK {
		t.Fatalf("c3 takeover failed: %+v", takeoverResp.Error)
	}
	st3After := decodeStatus(t, c3)
	if !st3After.Controller || st3After.ControllerHost != "vani" {
		t.Fatalf("c3 post-takeover status = %+v, want controller=true controller_host=vani", st3After)
	}
}
