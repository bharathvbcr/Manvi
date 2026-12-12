package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func readPipeResponse(t *testing.T, reader *bufio.Reader, timeout time.Duration, label string) Response {
	t.Helper()
	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		line, err := reader.ReadString('\n')
		ch <- readResult{line: line, err: err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s: read response: %v", label, res.err)
		}
		var resp Response
		if err := json.Unmarshal([]byte(res.line), &resp); err != nil {
			t.Fatalf("%s: decode response %q: %v", label, res.line, err)
		}
		return resp
	case <-time.After(timeout):
		t.Fatalf("%s: timed out after %s waiting for flushed response", label, timeout)
		return Response{}
	}
}

// Acceptance criterion 1: A live io.Pipe test sends `{not json\n` and
// `{"id":"","op":"hello"}\n` without closing stdin and reads both
// E_BAD_REQUEST lines within 100 ms.
func TestLivePipeBadRequestsFlushWithin100ms(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	opts := hostOpts()
	opts.Diagnostics = io.Discard
	srv := New(outW, opts)
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR)
		_ = outW.Close()
		serveErr <- err
	}()

	reader := bufio.NewReader(outR)

	if _, err := io.WriteString(inW, "{not json\n"); err != nil {
		t.Fatal(err)
	}
	malformed := readPipeResponse(t, reader, 100*time.Millisecond, "malformed JSON")
	if malformed.OK || malformed.Error == nil || malformed.Error.Code != ErrBadRequest {
		t.Fatalf("malformed JSON response = %+v, want %s", malformed, ErrBadRequest)
	}

	if _, err := io.WriteString(inW, `{"id":"","op":"hello"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	missingID := readPipeResponse(t, reader, 100*time.Millisecond, "empty id")
	if missingID.OK || missingID.Error == nil || missingID.Error.Code != ErrBadRequest {
		t.Fatalf("empty id response = %+v, want %s", missingID, ErrBadRequest)
	}

	if err := inW.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}
}

// Acceptance criterion 2: A live io.Pipe test sends policy.check.file before
// hello and receives E_BAD_REQUEST, then sends a valid hello and succeeds on
// policy.check.file.
func TestLivePipeHelloGateBlocksPreHelloAndUnlocksAfterHello(t *testing.T) {
	root := t.TempDir()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	opts := hostOpts()
	opts.Diagnostics = io.Discard
	srv := New(outW, opts)
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(context.Background(), inR)
		_ = outW.Close()
		serveErr <- err
	}()

	reader := bufio.NewReader(outR)

	writeReq := func(req Request) {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inW.Write(append(raw, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	// Pre-hello domain operation is refused immediately.
	writeReq(fileCheck(t, "pre-1", root, "src/main.go"))
	preResp := readPipeResponse(t, reader, 100*time.Millisecond, "pre-hello policy.check.file")
	if preResp.OK || preResp.ID != "pre-1" || preResp.Error == nil || preResp.Error.Code != ErrBadRequest {
		t.Fatalf("pre-hello response = %+v, want %s with id pre-1", preResp, ErrBadRequest)
	}

	// Valid hello unlocks the connection.
	writeReq(Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1,"host":"test"}`)})
	helloResp := readPipeResponse(t, reader, 100*time.Millisecond, "valid hello")
	if !helloResp.OK || helloResp.ID != "h1" {
		t.Fatalf("hello response = %+v, want ok with id h1", helloResp)
	}

	// Domain operation now succeeds.
	writeReq(fileCheck(t, "post-1", root, "src/main.go"))
	postResp := readPipeResponse(t, reader, 100*time.Millisecond, "post-hello policy.check.file")
	if !postResp.OK || postResp.ID != "post-1" {
		t.Fatalf("post-hello response = %+v, want ok with id post-1", postResp)
	}

	if err := inW.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}
}

// Acceptance criterion 3: A test sends hello with protocol: 999, receives
// E_BAD_REQUEST, and verifies that a follow-up policy.check.file (and even
// another hello) also returns E_BAD_REQUEST.
func TestHelloProtocolMismatchLatchesConnectionFailure(t *testing.T) {
	root := t.TempDir()
	for _, allowPreHello := range []bool{false, true} {
		opts := hostOpts()
		opts.Diagnostics = io.Discard
		opts.AllowPreHelloOps = allowPreHello

		responses := roundTrip(t, opts,
			Request{ID: "bad-h", Op: OpHello, Params: json.RawMessage(`{"protocol":999,"host":"old-host"}`)},
			fileCheck(t, "after-mismatch", root, "src/main.go"),
			Request{ID: "retry-h", Op: OpHello, Params: json.RawMessage(`{"protocol":1,"host":"old-host"}`)},
		)
		if len(responses) != 3 {
			t.Fatalf("allowPreHello=%v: got %d responses, want 3: %+v", allowPreHello, len(responses), responses)
		}
		for _, resp := range responses {
			if resp.OK || resp.Error == nil || resp.Error.Code != ErrBadRequest {
				t.Fatalf("allowPreHello=%v: response %s = %+v, want %s", allowPreHello, resp.ID, resp, ErrBadRequest)
			}
		}
	}
}

// Acceptance criterion 4: A test sends hello with host: "waylode" and verifies
// that Options.Diagnostics records the declared host name and protocol version
// without writing diagnostics to the NDJSON wire stream.
func TestHelloRecordsDeclaredHostInDiagnosticsOnly(t *testing.T) {
	var diag bytes.Buffer
	var wire bytes.Buffer
	opts := hostOpts()
	opts.Diagnostics = &diag

	srv := New(&wire, opts)
	input := `{"id":"h1","op":"hello","params":{"protocol":1,"host":"waylode"}}` + "\n"
	if err := srv.Serve(context.Background(), strings.NewReader(input)); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	// Wire output must be strictly one valid JSON response line.
	wireLines := strings.Split(strings.TrimSpace(wire.String()), "\n")
	if len(wireLines) != 1 {
		t.Fatalf("wire lines = %d, want 1: %q", len(wireLines), wire.String())
	}
	var resp Response
	if err := json.Unmarshal([]byte(wireLines[0]), &resp); err != nil {
		t.Fatalf("wire line is not valid JSON: %v (%q)", err, wireLines[0])
	}
	if !resp.OK || resp.ID != "h1" {
		t.Fatalf("hello response = %+v, want ok with id h1", resp)
	}
	if strings.Contains(wire.String(), "waylode") {
		t.Fatalf("host diagnostic leaked onto wire stream: %q", wire.String())
	}

	// Diagnostics must record the declared host name and protocol version.
	gotDiag := diag.String()
	if !strings.Contains(gotDiag, "waylode") || !strings.Contains(gotDiag, "protocol=1") {
		t.Fatalf("diagnostics = %q, want host waylode and protocol=1", gotDiag)
	}
}

// Requirement 9: Options.AllowPreHelloOps provides an opt-in migration bridge
// while defaulting to false.
func TestAllowPreHelloOpsMigrationBridge(t *testing.T) {
	root := t.TempDir()
	raw, err := json.Marshal(fileCheck(t, "1", root, "src/main.go"))
	if err != nil {
		t.Fatal(err)
	}

	// Default (false): blocked.
	defaultOpts := hostOpts()
	defaultOpts.Diagnostics = io.Discard
	blocked := runLines(t, defaultOpts, string(raw)+"\n")
	if len(blocked) != 1 || blocked[0].OK || blocked[0].Error == nil || blocked[0].Error.Code != ErrBadRequest {
		t.Fatalf("default opts pre-hello = %+v, want %s", blocked, ErrBadRequest)
	}

	// Opt-in (true): allowed.
	bridgeOpts := hostOpts()
	bridgeOpts.Diagnostics = io.Discard
	bridgeOpts.AllowPreHelloOps = true
	allowed := runLines(t, bridgeOpts, string(raw)+"\n")
	if len(allowed) != 1 || !allowed[0].OK || allowed[0].ID != "1" {
		t.Fatalf("AllowPreHelloOps=true pre-hello = %+v, want ok", allowed)
	}
}

// Guardrail & Requirement 7: serve.status and serve.takeover work before hello
// (Waylode compatibility), domain ops require hello, and handshake state resets
// per connection on a persistent SocketServer.
func TestSocketControllerExemptsStatusAndTakeoverPreHelloAndResetsPerConnection(t *testing.T) {
	root := t.TempDir()
	opts := hostOpts()
	opts.Diagnostics = io.Discard
	h := startSocketServer(t, SocketConfig{Options: opts})

	// Connection A: serve.status and serve.takeover succeed before hello.
	a := h.dial()
	status := socketResult[ServeStatusResult](t, a.call(OpServeStatus, nil))
	if !status.Controller {
		t.Fatalf("expected controller=true, got %+v", status)
	}
	took := socketResult[ServeTakeoverResult](t, a.call(OpServeTakeover, nil))
	if !took.Controller || took.TookOver {
		t.Fatalf("expected controller=true took_over=false, got %+v", took)
	}

	// Domain op before hello fails with E_BAD_REQUEST.
	wantResponseCode(t, a.call(OpPolicyCheckFile, FileCheckParams{Root: root, Path: "src/main.go"}), ErrBadRequest)

	// After hello, domain op succeeds.
	a.mustHello()
	if resp := a.call(OpPolicyCheckFile, FileCheckParams{Root: root, Path: "src/main.go"}); !resp.OK {
		t.Fatalf("post-hello policy.check.file failed: %+v", resp.Error)
	}
	a.close()
	h.awaitNoController()

	// Connection B on the same persistent Server must negotiate hello again.
	b := h.dial()
	wantResponseCode(t, b.call(OpPolicyCheckFile, FileCheckParams{Root: root, Path: "src/main.go"}), ErrBadRequest)
	b.mustHello()
	if resp := b.call(OpPolicyCheckFile, FileCheckParams{Root: root, Path: "src/main.go"}); !resp.OK {
		t.Fatalf("B post-hello policy.check.file failed: %+v", resp.Error)
	}
}

// Acceptance criterion 5: A Unix socket test sends `\n` and a 5 KiB line with
// an `"id"` field to a waiting connection, confirms `\n` produces no error,
// confirms the 5 KiB line returns E_TOO_LARGE with the recovered id, and
// confirms a subsequent serve.status still succeeds.
func TestSocketWaitingConnectionSkipsEmptyLinesAndRecoversIDOnOversizedLine(t *testing.T) {
	opts := hostOpts()
	opts.Diagnostics = io.Discard
	h := startSocketServer(t, SocketConfig{Options: opts})

	// Controller A holds the slot.
	a := h.dial()
	a.mustHello()

	// Waiting client B connects while A controls.
	b := h.dial()
	waitFor(t, "B to queue as waiter", func() bool {
		return socketResult[ServeStatusResult](t, a.call(OpServeStatus, nil)).WaitingClients == 1
	})

	// Blank line must be skipped silently without closing or emitting an error.
	if _, err := b.conn.Write([]byte("\n")); err != nil {
		t.Fatalf("write empty line: %v", err)
	}
	b.expectSilence(100 * time.Millisecond)

	// 5 KiB line (over 4 KiB maxWaitingLine) with an id field must drain,
	// reply with E_TOO_LARGE + recovered id, and keep the connection open.
	oversized := `{"id":"wait-big-1","op":"serve.status","params":{"pad":"` + strings.Repeat("a", 5<<10) + `"}}` + "\n"
	if _, err := b.conn.Write([]byte(oversized)); err != nil {
		t.Fatalf("write 5 KiB line: %v", err)
	}
	resp, err := b.read(2 * time.Second)
	if err != nil {
		t.Fatalf("read E_TOO_LARGE response: %v", err)
	}
	if resp.OK || resp.ID != "wait-big-1" || resp.Error == nil || resp.Error.Code != ErrTooLarge {
		t.Fatalf("oversized waiting response = %+v, want %s with id wait-big-1", resp, ErrTooLarge)
	}

	// Subsequent serve.status on the same waiting connection still succeeds.
	st := socketResult[ServeStatusResult](t, b.call(OpServeStatus, nil))
	if st.Controller || !st.HasController {
		t.Fatalf("subsequent serve.status = %+v, want waiting status", st)
	}
}
