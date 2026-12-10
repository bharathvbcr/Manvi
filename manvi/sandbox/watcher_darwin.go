//go:build darwin

package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

type darwinDirWatcher struct {
	realRoot string
	kq       int

	mu          sync.Mutex
	closed      bool
	byFD        map[int]string
	byPath      map[string]int
	pendingDirs map[string]struct{}
	overflow    bool
	rootInvalid bool
	readErr     error

	done chan struct{}
}

const (
	darwinVnodeMask = unix.NOTE_WRITE |
		unix.NOTE_DELETE |
		unix.NOTE_RENAME |
		unix.NOTE_REVOKE

	darwinWakeIdent      = 1
	darwinMaxPendingDirs = 65536
)

func newOSWatcher(realRoot string) (dirWatcher, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		if isDarwinWatchLimitErr(err) {
			return nil, fmt.Errorf("%w: %w", ErrWatchLimit, err)
		}
		return nil, fmt.Errorf("kqueue: %w", err)
	}
	unix.CloseOnExec(kq)

	wakeReg := []unix.Kevent_t{{
		Ident:  darwinWakeIdent,
		Filter: unix.EVFILT_USER,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
	}}
	if _, err := unix.Kevent(kq, wakeReg, nil, nil); err != nil {
		_ = unix.Close(kq)
		return nil, fmt.Errorf("kqueue register wakeup: %w", err)
	}

	w := &darwinDirWatcher{
		realRoot:    realRoot,
		kq:          kq,
		byFD:        make(map[int]string),
		byPath:      make(map[string]int),
		pendingDirs: make(map[string]struct{}),
		done:        make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

func isDarwinWatchLimitErr(err error) bool {
	return errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE) || errors.Is(err, unix.ENOSPC)
}

func (w *darwinDirWatcher) AddDir(dir string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("sandbox: watcher closed")
	}
	if _, exists := w.byPath[dir]; exists {
		return nil
	}
	fd, err := unix.Open(dir, unix.O_EVTONLY|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		if isDarwinWatchLimitErr(err) {
			return fmt.Errorf("%w: watching %s: %w", ErrWatchLimit, dir, err)
		}
		return fmt.Errorf("open %s: %w", dir, err)
	}
	ev := []unix.Kevent_t{{
		Ident:  uint64(fd), // #nosec G115 -- non-negative OS file descriptor
		Filter: unix.EVFILT_VNODE,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
		Fflags: darwinVnodeMask,
	}}
	if _, err := unix.Kevent(w.kq, ev, nil, nil); err != nil {
		_ = unix.Close(fd)
		if isDarwinWatchLimitErr(err) {
			return fmt.Errorf("%w: kevent %s: %w", ErrWatchLimit, dir, err)
		}
		return fmt.Errorf("kevent add %s: %w", dir, err)
	}
	w.byFD[fd] = dir
	w.byPath[dir] = fd
	return nil
}

func (w *darwinDirWatcher) RemoveDir(dir string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	fd, ok := w.byPath[dir]
	if !ok {
		return nil
	}
	delete(w.byPath, dir)
	delete(w.byFD, fd)
	return unix.Close(fd)
}

func (w *darwinDirWatcher) Drain() ([]watchEvent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errors.New("sandbox: watcher closed")
	}
	w.drainNonBlockingLocked()

	var events []watchEvent
	if w.readErr != nil {
		err := w.readErr
		w.readErr = nil
		events = append(events, watchEvent{kind: watchEventError, err: err})
	}
	if w.overflow {
		w.overflow = false
		events = append(events, watchEvent{kind: watchEventOverflow})
	}
	if w.rootInvalid {
		w.rootInvalid = false
		events = append(events, watchEvent{kind: watchEventRootInvalidated})
	}
	for dir := range w.pendingDirs {
		events = append(events, watchEvent{kind: watchEventDirDirty, dir: dir})
	}
	clear(w.pendingDirs)
	return events, nil
}

func (w *darwinDirWatcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	kq := w.kq
	w.mu.Unlock()

	wake := []unix.Kevent_t{{
		Ident:  darwinWakeIdent,
		Filter: unix.EVFILT_USER,
		Fflags: unix.NOTE_TRIGGER,
	}}
	_, _ = unix.Kevent(kq, wake, nil, nil)
	<-w.done

	w.mu.Lock()
	var errs []error
	for fd := range w.byFD {
		errs = append(errs, unix.Close(fd))
	}
	clear(w.byFD)
	clear(w.byPath)
	errs = append(errs, unix.Close(kq))
	w.mu.Unlock()
	return errors.Join(errs...)
}

func (w *darwinDirWatcher) loop() {
	defer close(w.done)

	var events [64]unix.Kevent_t
	for {
		n, err := unix.Kevent(w.kq, nil, events[:], nil)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.mu.Lock()
			if !w.closed {
				w.readErr = fmt.Errorf("kevent wait: %w", err)
			}
			w.mu.Unlock()
			return
		}
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return
		}
		if w.processEventsLocked(events[:n]) {
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
	}
}

func (w *darwinDirWatcher) drainNonBlockingLocked() {
	var events [64]unix.Kevent_t
	zero := unix.Timespec{}
	for {
		n, err := unix.Kevent(w.kq, nil, events[:], &zero)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.readErr = fmt.Errorf("kevent drain: %w", err)
			return
		}
		if n == 0 {
			return
		}
		w.processEventsLocked(events[:n])
		if n < len(events) {
			return
		}
	}
}

func (w *darwinDirWatcher) processEventsLocked(events []unix.Kevent_t) bool {
	for _, ev := range events {
		if ev.Filter == unix.EVFILT_USER && ev.Ident == darwinWakeIdent {
			return true
		}
		if ev.Filter != unix.EVFILT_VNODE {
			continue
		}
		fd := int(ev.Ident) // #nosec G115 -- EVFILT_VNODE ident is an OS file descriptor
		dir, ok := w.byFD[fd]
		if !ok {
			continue
		}
		if ev.Fflags&(unix.NOTE_DELETE|unix.NOTE_RENAME|unix.NOTE_REVOKE) != 0 {
			delete(w.byFD, fd)
			if curFD, exists := w.byPath[dir]; exists && curFD == fd {
				delete(w.byPath, dir)
			}
			_ = unix.Close(fd)
			if dir == w.realRoot {
				w.rootInvalid = true
				continue
			}
			w.markDirtyLocked(filepath.Dir(dir))
			w.markDirtyLocked(dir)
			continue
		}
		if ev.Fflags&unix.NOTE_WRITE != 0 {
			w.markDirtyLocked(dir)
		}
	}
	return false
}

func (w *darwinDirWatcher) markDirtyLocked(dir string) {
	if w.overflow {
		return
	}
	if len(w.pendingDirs) >= darwinMaxPendingDirs {
		clear(w.pendingDirs)
		w.overflow = true
		return
	}
	w.pendingDirs[dir] = struct{}{}
}
