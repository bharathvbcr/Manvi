package serve

import (
	"bufio"
	"errors"
	"io"
	"sync"
	"time"
)

var (
	// responseQueueCap bounds how many serialized response frames may wait in
	// memory for the writer goroutine. Tests shorten it to exercise saturation.
	responseQueueCap = 64
	// responseQueueBytes bounds total buffered response bytes across queued
	// frames so a stalled client cannot drive unbounded memory growth.
	responseQueueBytes = 8 << 20
	// responseEnqueueTimeout bounds how long a producer waits for space in a
	// saturated response queue before the session is aborted.
	responseEnqueueTimeout = 5 * time.Second

	errResponseBackpressure = errors.New("response queue saturated: the client stopped reading")
	errStreamClosed         = errors.New("the response stream is closed")
)

// responseWriter owns one goroutine that frames and flushes NDJSON responses to
// an io.Writer, so no lock is ever held across a Write or Flush: a client that
// has stopped reading stalls the writer goroutine, never a lane or the read
// loop's other work.
//
// There is one per attachment (Server.attach). The queue is bounded in frame
// count and in buffered bytes. Under a burst the writer drains every frame that
// is already queued into its bufio.Writer before one Flush, and flushes at once
// when the queue is empty, so a lone response is never held back.
//
// The first write or flush error, or a producer waiting longer than
// responseEnqueueTimeout for space, fails the stream: queued frames are dropped,
// every later enqueue reports false, and onFail runs once. A cancelled session
// context is not a failure. A request cancelled by it still owes its one
// response, and that response is written.
type responseWriter struct {
	w      io.Writer
	onFail func()

	maxCount       int
	maxBytes       int
	enqueueTimeout time.Duration

	mu       sync.Mutex
	queue    [][]byte
	queued   int
	closed   bool
	failed   bool
	err      error
	nonEmpty chan struct{}
	space    chan struct{}

	failOnce sync.Once
	failedCh chan struct{}
	done     chan struct{}
}

// newResponseWriter starts the writer goroutine over w. onFail may be nil.
func newResponseWriter(w io.Writer, onFail func()) *responseWriter {
	rw := &responseWriter{
		w:              w,
		onFail:         onFail,
		maxCount:       max(responseQueueCap, 1),
		maxBytes:       max(responseQueueBytes, 1),
		enqueueTimeout: max(responseEnqueueTimeout, time.Millisecond),
		nonEmpty:       make(chan struct{}, 1),
		space:          make(chan struct{}),
		failedCh:       make(chan struct{}),
		done:           make(chan struct{}),
	}
	go rw.run()
	return rw
}

// enqueue adds one marshalled response line (without its newline) to the queue.
// It reports false when the stream has failed or closed, or when waiting for
// room outlasts the enqueue timeout, which fails the stream.
func (rw *responseWriter) enqueue(frame []byte) bool {
	frameBytes := len(frame) + 1
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		rw.mu.Lock()
		if rw.failed || rw.closed {
			rw.mu.Unlock()
			return false
		}
		// A frame larger than the byte cap is admitted alone, rather than never.
		if len(rw.queue) < rw.maxCount && (rw.queued == 0 || rw.queued+frameBytes <= rw.maxBytes) {
			rw.queue = append(rw.queue, frame)
			rw.queued += frameBytes
			rw.signalNonEmpty()
			rw.mu.Unlock()
			return true
		}
		wait := rw.space
		rw.mu.Unlock()

		if timer == nil {
			timer = time.NewTimer(rw.enqueueTimeout)
		}
		select {
		case <-wait:
		case <-timer.C:
			rw.fail(errResponseBackpressure)
			return false
		}
	}
}

// take removes and returns every queued frame. failed reports a failed stream;
// drained reports a closed queue with nothing left in it.
func (rw *responseWriter) take() (batch [][]byte, failed, drained bool) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.failed {
		return nil, true, false
	}
	batch = rw.queue
	rw.queue, rw.queued = nil, 0
	if len(batch) > 0 {
		rw.signalSpaceLocked()
	}
	return batch, false, rw.closed && len(batch) == 0
}

func (rw *responseWriter) run() {
	defer close(rw.done)
	bw := bufio.NewWriter(rw.w)
	for {
		batch, failed, drained := rw.take()
		if failed || drained {
			return
		}
		if len(batch) == 0 {
			<-rw.nonEmpty
			continue
		}
		for len(batch) > 0 {
			for _, frame := range batch {
				if _, err := bw.Write(frame); err != nil {
					rw.fail(err)
					return
				}
				if err := bw.WriteByte('\n'); err != nil {
					rw.fail(err)
					return
				}
			}
			// Frames that arrived while this batch was being buffered join the
			// same flush.
			var failed bool
			if batch, failed, _ = rw.take(); failed {
				return
			}
		}
		if err := bw.Flush(); err != nil {
			rw.fail(err)
			return
		}
	}
}

// fail records the first error, drops what is queued, and runs onFail once.
func (rw *responseWriter) fail(err error) {
	rw.mu.Lock()
	if rw.err == nil {
		rw.err = err
	}
	if !rw.failed {
		rw.failed = true
		rw.queue, rw.queued = nil, 0
		close(rw.failedCh)
		rw.signalSpaceLocked()
		rw.signalNonEmpty()
	}
	rw.mu.Unlock()
	if rw.onFail != nil {
		rw.failOnce.Do(rw.onFail)
	}
}

// hasFailed reports whether the stream has failed.
func (rw *responseWriter) hasFailed() bool {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.failed
}

// close ends the queue: frames already in it are still written.
func (rw *responseWriter) close() {
	rw.mu.Lock()
	if !rw.closed {
		rw.closed = true
		rw.signalSpaceLocked()
		rw.signalNonEmpty()
	}
	rw.mu.Unlock()
}

// wait blocks until the writer has flushed everything queued before close, or
// the stream failed. A failed stream is not waited on: its goroutine may be
// parked in a Write the peer never services, and the session must still end.
func (rw *responseWriter) wait() {
	select {
	case <-rw.done:
	case <-rw.failedCh:
	}
}

// streamErr is the error that failed the stream, or nil.
func (rw *responseWriter) streamErr() error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	return rw.err
}

func (rw *responseWriter) signalNonEmpty() {
	select {
	case rw.nonEmpty <- struct{}{}:
	default:
	}
}

func (rw *responseWriter) signalSpaceLocked() {
	close(rw.space)
	rw.space = make(chan struct{})
}
