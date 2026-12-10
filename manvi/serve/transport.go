package serve

import (
	"bufio"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// transportQueueSize bounds how many encoded response lines may wait for
// delivery before backpressure engages the write-stall deadline.
const transportQueueSize = 256

// ErrWriteStall is reported when a host consumer stops reading responses past
// the configured write-stall timeout.
var ErrWriteStall = errors.New("protocol write stalled past deadline")

// Transport owns the outbound NDJSON write queue and enforces write-stall
// deadlines uniformly for stdio and unix socket connections.
type Transport interface {
	// Send enqueues one encoded response line (including trailing newline) for
	// delivery. It never holds Server.mu across I/O.
	Send(line []byte) error
	// Flush waits until all previously enqueued lines have been flushed to the
	// underlying stream, or returns the transport's terminal error.
	Flush() error
	// Close drains queued writes (unless stalled/failed), stops the writer
	// goroutine, and returns the first write or stall error encountered.
	Close() error
	// Err returns the first terminal write/stall error observed, if any.
	Err() error
	// Failed returns a channel closed as soon as a terminal write or stall
	// error occurs, so Serve can cancel the session context immediately.
	Failed() <-chan struct{}
}

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

type closeWithErrorer interface {
	CloseWithError(error) error
}

type transportMsg struct {
	data  []byte
	flush chan error
}

// streamTransport is the shared Transport implementation for both stdio and
// unix socket connections.
type streamTransport struct {
	w            io.Writer
	stallTimeout time.Duration

	queue      chan transportMsg
	closedCh   chan struct{}
	failed     chan struct{}
	writerDone chan struct{}

	startOnce sync.Once
	closeOnce sync.Once
	failOnce  sync.Once
	started   atomic.Bool

	mu  sync.Mutex
	err error
}

// NewTransport builds a deadline-enforcing Transport over w with a bounded
// write queue. A non-positive writeStall defaults to socketWriteStall.
func NewTransport(w io.Writer, writeStall time.Duration) Transport {
	if w == nil {
		w = io.Discard
	}
	if writeStall <= 0 {
		writeStall = socketWriteStall
	}
	return &streamTransport{
		w:            w,
		stallTimeout: writeStall,
		queue:        make(chan transportMsg, transportQueueSize),
		closedCh:     make(chan struct{}),
		failed:       make(chan struct{}),
		writerDone:   make(chan struct{}),
	}
}

func (t *streamTransport) ensureStarted() {
	t.startOnce.Do(func() {
		t.started.Store(true)
		go t.writerLoop()
	})
}

func (t *streamTransport) isFailed() bool {
	select {
	case <-t.failed:
		return true
	default:
		return false
	}
}

func (t *streamTransport) fail(err error) {
	if err == nil {
		return
	}
	t.failOnce.Do(func() {
		t.mu.Lock()
		t.err = err
		t.mu.Unlock()
		close(t.failed)
		// Unblock any in-progress write when the underlying stream supports it.
		if dw, ok := t.w.(writeDeadliner); ok {
			_ = dw.SetWriteDeadline(time.Now())
		}
		if cwe, ok := t.w.(closeWithErrorer); ok {
			_ = cwe.CloseWithError(err)
		}
	})
}

func (t *streamTransport) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *streamTransport) Failed() <-chan struct{} {
	return t.failed
}

func (t *streamTransport) Send(line []byte) error {
	if t.isFailed() {
		return t.Err()
	}
	t.ensureStarted()
	msg := transportMsg{data: line}
	select {
	case <-t.failed:
		return t.Err()
	case <-t.closedCh:
		return io.ErrClosedPipe
	case t.queue <- msg:
		return nil
	default:
	}
	timer := time.NewTimer(t.stallTimeout)
	defer timer.Stop()
	select {
	case <-t.failed:
		return t.Err()
	case <-t.closedCh:
		return io.ErrClosedPipe
	case t.queue <- msg:
		return nil
	case <-timer.C:
		t.fail(ErrWriteStall)
		return ErrWriteStall
	}
}

func (t *streamTransport) Flush() error {
	if t.isFailed() {
		return t.Err()
	}
	if !t.started.Load() {
		return nil
	}
	done := make(chan error, 1)
	msg := transportMsg{flush: done}
	select {
	case <-t.failed:
		return t.Err()
	case <-t.closedCh:
		return t.Err()
	case t.queue <- msg:
	default:
		timer := time.NewTimer(t.stallTimeout)
		defer timer.Stop()
		select {
		case <-t.failed:
			return t.Err()
		case <-t.closedCh:
			return t.Err()
		case t.queue <- msg:
		case <-timer.C:
			t.fail(ErrWriteStall)
			return ErrWriteStall
		}
	}
	select {
	case err := <-done:
		return err
	case <-t.failed:
		return t.Err()
	case <-t.writerDone:
		return t.Err()
	}
}

func (t *streamTransport) Close() error {
	t.closeOnce.Do(func() {
		close(t.closedCh)
	})
	if !t.started.Load() {
		return t.Err()
	}
	select {
	case <-t.writerDone:
	case <-t.failed:
		// Give writerLoop a brief moment to exit after SetWriteDeadline or
		// CloseWithError unblocks it, without hanging if a custom io.Writer
		// cannot be interrupted.
		grace := time.NewTimer(50 * time.Millisecond)
		defer grace.Stop()
		select {
		case <-t.writerDone:
		case <-grace.C:
		}
	}
	return t.Err()
}

func (t *streamTransport) writerLoop() {
	defer close(t.writerDone)
	bw := bufio.NewWriter(&deadlineWriter{t: t})
	flushBuf := func() error {
		if t.isFailed() {
			return t.Err()
		}
		if err := bw.Flush(); err != nil {
			t.fail(err)
			return err
		}
		return nil
	}
	handle := func(msg transportMsg) {
		if t.isFailed() {
			if msg.flush != nil {
				msg.flush <- t.Err()
			}
			return
		}
		if msg.data != nil {
			if _, err := bw.Write(msg.data); err != nil {
				t.fail(err)
				if msg.flush != nil {
					msg.flush <- err
				}
				return
			}
			// Flush promptly when no further lines are queued; batch naturally
			// while the queue has additional lines waiting.
			if len(t.queue) == 0 && msg.flush == nil {
				_ = flushBuf()
			}
		}
		if msg.flush != nil {
			msg.flush <- flushBuf()
		}
	}

	for {
		select {
		case msg := <-t.queue:
			handle(msg)
			if t.isFailed() {
				t.drainFailed()
				return
			}
		case <-t.failed:
			t.drainFailed()
			return
		case <-t.closedCh:
			for {
				select {
				case msg := <-t.queue:
					handle(msg)
					if t.isFailed() {
						t.drainFailed()
						return
					}
				default:
					_ = flushBuf()
					return
				}
			}
		}
	}
}

func (t *streamTransport) drainFailed() {
	err := t.Err()
	for {
		select {
		case msg := <-t.queue:
			if msg.flush != nil {
				msg.flush <- err
			}
		default:
			return
		}
	}
}

type deadlineWriter struct {
	t *streamTransport
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	if d.t.isFailed() {
		return 0, d.t.Err()
	}
	if dw, ok := d.t.w.(writeDeadliner); ok {
		dlErr := dw.SetWriteDeadline(time.Now().Add(d.t.stallTimeout))
		if dlErr == nil {
			n, err := d.t.w.Write(p)
			if err != nil {
				d.t.fail(err)
			}
			return n, err
		}
		if !errors.Is(dlErr, os.ErrNoDeadline) {
			d.t.fail(dlErr)
			return 0, dlErr
		}
		// Underlying descriptor does not support pollable deadlines; fall back
		// to the timer watchdog below.
	}
	var stalled atomic.Bool
	timer := time.AfterFunc(d.t.stallTimeout, func() {
		stalled.Store(true)
		d.t.fail(ErrWriteStall)
	})
	n, err := d.t.w.Write(p)
	timer.Stop()
	if stalled.Load() {
		return n, ErrWriteStall
	}
	if err != nil {
		d.t.fail(err)
	}
	return n, err
}
