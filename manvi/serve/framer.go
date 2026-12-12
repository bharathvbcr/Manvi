package serve

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// sessionState tracks one connection's lifecycle across stdio and Unix sockets.
type sessionState uint8

const (
	// sessionAwaitingHello is the initial state of every connection. Only hello
	// is permitted; any other operation returns E_HANDSHAKE_REQUIRED.
	sessionAwaitingHello sessionState = iota
	// sessionWaiting is a handshaken non-controlling Unix socket connection.
	// Only hello, serve.status, and serve.takeover are permitted; other ops
	// return E_CONTROLLER_BUSY.
	sessionWaiting
	// sessionControlling is a handshaken controlling connection (stdio or
	// active socket controller). Full operation dispatch is enabled.
	sessionControlling
	// sessionFailed is permanently latched when hello fails due to a protocol
	// mismatch. No further operations can execute on this connection.
	sessionFailed
)

// connSession holds per-connection handshake state shared across waiting and
// controlling phases of a connection.
type connSession struct {
	state           sessionState
	waiting         bool
	host            string
	budgetAuthority bool
}

// maxLineBytes returns the wire line limit for the connection's current state.
// Waiting socket connections (pre-handshake or handshaken while queued behind
// another controller) are capped at maxWaitingLine (4 KiB); active controlling
// connections (stdio and active socket controllers) use maxLineBytes (8 MiB).
func (cs *connSession) maxLineBytes() int {
	if cs.waiting || cs.state == sessionWaiting {
		return maxWaitingLine
	}
	return maxLineBytes
}

// frameKind classifies one decoded NDJSON input line.
type frameKind uint8

const (
	frameEmpty frameKind = iota
	frameRequest
	frameHostResponse
	frameBadRequest
)

// connFramer provides the single canonical NDJSON transport for stdio, waiting
// socket, and controlling socket connections. Every response written through
// connFramer is flushed immediately under the write lock.
type connFramer struct {
	r    *bufio.Reader
	logf func(string, ...any)

	mu       sync.Mutex
	out      *bufio.Writer
	writeErr error
}

func newConnFramer(r *bufio.Reader, w io.Writer) *connFramer {
	return newConnFramerWithLog(r, w, nil)
}

func newConnFramerWithLog(r *bufio.Reader, w io.Writer, logf func(string, ...any)) *connFramer {
	if w == nil {
		w = io.Discard
	}
	return &connFramer{
		r:    r,
		logf: logf,
		out:  bufio.NewWriter(w),
	}
}

func (f *connFramer) recordErrLocked(err error) {
	if err != nil && f.writeErr == nil {
		f.writeErr = err
	}
}

// writeResponse serializes one Response line and flushes immediately.
func (f *connFramer) writeResponse(resp Response) error {
	encoded, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.out.Write(encoded); err != nil {
		f.recordErrLocked(err)
		return err
	}
	if err := f.out.WriteByte('\n'); err != nil {
		f.recordErrLocked(err)
		return err
	}
	if err := f.out.Flush(); err != nil {
		f.recordErrLocked(err)
		return err
	}
	return nil
}

// writeResult marshals result and writes an OK response, or E_INTERNAL if
// encoding fails. The encoder error is logged rather than placed on the wire.
func (f *connFramer) writeResult(id string, result any) error {
	encoded, err := json.Marshal(result)
	if err != nil {
		if f.logf != nil {
			f.logf("encoding the answer to %s: %v", id, err)
		}
		return f.writeResponse(Response{
			ID: id,
			OK: false,
			Error: &Error{
				Code:      ErrInternal,
				Message:   "the harness failed to encode the response; this is a defect in manvi, not in the request",
				Retryable: false,
			},
		})
	}
	return f.writeResponse(Response{ID: id, OK: true, Result: encoded})
}

// writeHostRequest writes one reverse-RPC request line and flushes immediately.
func (f *connFramer) writeHostRequest(req Request) error {
	encoded, err := json.Marshal(req)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.out.Write(encoded); err != nil {
		f.recordErrLocked(err)
		return err
	}
	if err := f.out.WriteByte('\n'); err != nil {
		f.recordErrLocked(err)
		return err
	}
	if err := f.out.Flush(); err != nil {
		f.recordErrLocked(err)
		return err
	}
	return nil
}

// oversizedResponse builds the canonical E_TOO_LARGE refusal for an oversized
// line, recovering the correlation ID from the retained head where possible.
func oversizedResponse(oversized errLineTooLarge) Response {
	msg := fmt.Sprintf("request line exceeds %d bytes", oversized.max)
	if oversized.max == maxLineBytes {
		msg = fmt.Sprintf("request line exceeds %d bytes; send fewer messages or compact first", oversized.max)
	}
	return Response{
		ID: recoverID(oversized.head),
		OK: false,
		Error: &Error{
			Code:    ErrTooLarge,
			Message: msg,
		},
	}
}

// writeOversizedError writes the canonical E_TOO_LARGE refusal for an oversized
// line, recovering the correlation ID from the retained head where possible.
func (f *connFramer) writeOversizedError(oversized errLineTooLarge) error {
	return f.writeResponse(oversizedResponse(oversized))
}

func (f *connFramer) flush() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.out.Flush()
	f.recordErrLocked(err)
	return err
}

func (f *connFramer) err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writeErr
}

// decodeFrame parses one raw NDJSON line into an empty line, a reverse host RPC
// response, a valid Request, or an E_BAD_REQUEST error.
func decodeFrame(line []byte) (frameKind, Request, Response, *Error) {
	if len(line) == 0 {
		return frameEmpty, Request{}, Response{}, nil
	}
	var frame struct {
		ID     string          `json:"id"`
		Op     string          `json:"op"`
		Params json.RawMessage `json:"params,omitempty"`
		OK     *bool           `json:"ok,omitempty"`
		Result json.RawMessage `json:"result,omitempty"`
		Error  *Error          `json:"error,omitempty"`
	}
	if jsonErr := json.Unmarshal(line, &frame); jsonErr != nil {
		return frameBadRequest, Request{}, Response{}, badRequest("malformed request line: %v", jsonErr)
	}
	if frame.Op == "" && frame.OK != nil && frame.ID != "" {
		return frameHostResponse, Request{}, Response{
			ID:     frame.ID,
			OK:     *frame.OK,
			Result: frame.Result,
			Error:  frame.Error,
		}, nil
	}
	req := Request{ID: frame.ID, Op: frame.Op, Params: frame.Params}
	if req.ID == "" {
		return frameBadRequest, Request{}, Response{}, badRequest("request is missing an id; a response the host cannot route is indistinguishable from a hang")
	}
	return frameRequest, req, Response{}, nil
}

// handshakeRequiredError builds the canonical E_HANDSHAKE_REQUIRED refusal.
func handshakeRequiredError(op string) *Error {
	return &Error{
		Code:    ErrHandshakeRequired,
		Message: fmt.Sprintf("handshake required: send %q as the first operation before %q", OpHello, op),
	}
}

// handshakeFailedError builds the permanent refusal after a protocol mismatch.
func handshakeFailedError() *Error {
	return &Error{
		Code:      ErrBadRequest,
		Message:   "handshake failed due to protocol mismatch; this connection cannot execute further operations",
		Retryable: false,
	}
}

// readFrameLine reads one newline-terminated line up to max bytes.
//
// It returns the line without its terminator, and io.EOF only when no bytes
// were read — a final line without a trailing newline is returned as a line.
// A line longer than max drains to the next newline and returns errLineTooLarge
// with at most idHeadBytes retained for best-effort ID recovery.
// If reading fails after partial bytes were consumed (for example when a socket
// read deadline interrupts a waiting connection on promotion), those bytes are
// returned in partial so the promoted connection can replay them.
func readFrameLine(r *bufio.Reader, max int) (line, partial []byte, err error) {
	var buf []byte
	var head []byte
	for {
		chunk, readErr := r.ReadSlice('\n')
		if len(buf)+len(chunk) > max {
			// Retain the prefix BEFORE discardTo overwrites r's internal slice.
			if len(head) < idHeadBytes {
				take := len(chunk)
				if take > idHeadBytes-len(head) {
					take = idHeadBytes - len(head)
				}
				head = append(head, chunk[:take]...)
			}
			// Drain to the terminator so the next read starts at a real line
			// boundary rather than parsing the tail as separate requests.
			if errors.Is(readErr, bufio.ErrBufferFull) {
				_ = discardTo(r, '\n')
			}
			return nil, nil, errLineTooLarge{max: max, head: head}
		}
		buf = append(buf, chunk...)
		if len(head) < idHeadBytes {
			take := len(chunk)
			if take > idHeadBytes-len(head) {
				take = idHeadBytes - len(head)
			}
			head = append(head, chunk[:take]...)
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if readErr != nil {
			if readErr == io.EOF && len(buf) > 0 {
				return trimNewline(buf), nil, nil
			}
			return nil, buf, readErr
		}
		return trimNewline(buf), nil, nil
	}
}
