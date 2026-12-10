package serve

import (
	"bufio"
	"context"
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
	// saturated response queue before aborting the session.
	responseEnqueueTimeout = 5 * time.Second

	errResponseBackpressure = errors.New("response queue saturated: client stopped reading")
)

// responseWriter owns one dedicated goroutine that frames and flushes NDJSON
// responses to an underlying io.Writer without holding any mutex across writes.
//
// The queue is strictly bounded in both message count and buffered bytes. Under
// burst load the writer drains all immediately available frames into its
// bufio.Writer before calling Flush, and flushes immediately once the queue is
// empty. Any write/flush error or enqueue backpressure timeout aborts the
// session context and invokes the optional onAbort hook once.
type responseWriter struct {
	w       io.Writer
	ctx     context.Context
	cancel  context.CancelFunc
	onAbort func()

	maxCount       int
	maxBytes       int
	enqueueTimeout time.Duration

	mu       sync.Mutex
	queue    [][]byte
	queued   int
	closed   bool
	aborted  bool
	err      error
	nonEmpty chan struct{}
	space    chan struct{}

	abortOnce sync.Once
	done      chan struct{}
}

func newResponseWriter(w io.Writer, ctx context.Context, cancel context.CancelFunc, onAbort func()) *responseWriter {
	maxCount := responseQueueCap
	if maxCount < 1 {
		maxCount = 1
	}
	maxBytes := responseQueueBytes
	if maxBytes < 1 {
		maxBytes = 1
	}
	timeout := responseEnqueueTimeout
	if timeout <= 0 {
		timeout = time.Millisecond
	}
	rw := &responseWriter{
		w:              w,
		ctx:            ctx,
		cancel:         cancel,
		onAbort:        onAbort,
		maxCount:       maxCount,
		maxBytes:       maxBytes,
		enqueueTimeout: timeout,
		nonEmpty:       make(chan struct{}, 1),
		space:          make(chan struct{}),
		done:           make(chan struct{}),
	}
	go rw.run()
	return rw
}

// enqueue adds one marshaled response line (without trailing newline) to the
// bounded queue. It returns false when the session has already closed/aborted
// or when waiting for queue capacity exceeds enqueueTimeout (which aborts the
// session).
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
		if rw.aborted || rw.closed || rw.ctx.Err() != nil {
			rw.mu.Unlock()
			return false
		}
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
		case <-rw.ctx.Done():
			return false
		case <-timer.C:
			rw.abort(errResponseBackpressure)
			return false
		}
	}
}

func (rw *responseWriter) run() {
	defer close(rw.done)
	bw := bufio.NewWriter(rw.w)
	for {
		rw.mu.Lock()
		for !rw.aborted && !rw.closed && len(rw.queue) == 0 {
			rw.mu.Unlock()
			<-rw.nonEmpty
			rw.mu.Lock()
		}
		if rw.aborted {
			rw.mu.Unlock()
			return
		}
		if len(rw.queue) == 0 && rw.closed {
			rw.mu.Unlock()
			return
		}
		batch := rw.queue
		rw.queue = nil
		rw.queued = 0
		rw.signalSpaceLocked()
		rw.mu.Unlock()

		for {
			for _, frame := range batch {
				if _, err := bw.Write(frame); err != nil {
					rw.abort(err)
					return
				}
				if err := bw.WriteByte('\n'); err != nil {
					rw.abort(err)
					return
				}
			}
			rw.mu.Lock()
			if rw.aborted {
				rw.mu.Unlock()
				return
			}
			if len(rw.queue) > 0 {
				batch = rw.queue
				rw.queue = nil
				rw.queued = 0
				rw.signalSpaceLocked()
				rw.mu.Unlock()
				continue
			}
			rw.mu.Unlock()
			break
		}
		if err := bw.Flush(); err != nil {
			rw.abort(err)
			return
		}
	}
}

func (rw *responseWriter) abort(err error) {
	rw.mu.Lock()
	if rw.err == nil {
		rw.err = err
	}
	if !rw.aborted {
		rw.aborted = true
		rw.queue = nil
		rw.queued = 0
		rw.signalSpaceLocked()
		rw.signalNonEmpty()
	}
	rw.mu.Unlock()
	rw.cancel()
	if rw.onAbort != nil {
		rw.abortOnce.Do(rw.onAbort)
	}
}

func (rw *responseWriter) close() {
	rw.mu.Lock()
	if !rw.closed {
		rw.closed = true
		rw.signalSpaceLocked()
		rw.signalNonEmpty()
	}
	rw.mu.Unlock()
}

func (rw *responseWriter) wait() {
	<-rw.done
}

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
