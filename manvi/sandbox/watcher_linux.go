//go:build linux

package sandbox

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

type linuxDirWatcher struct {
	realRoot    string
	inotifyFD   int
	wakeReadFD  int
	wakeWriteFD int

	mu          sync.Mutex
	closed      bool
	byWD        map[int32]string
	byPath      map[string]int32
	pendingDirs map[string]struct{}
	overflow    bool
	rootInvalid bool
	readErr     error

	done chan struct{}
}

const (
	linuxWatchMask = unix.IN_CREATE |
		unix.IN_DELETE |
		unix.IN_MOVED_FROM |
		unix.IN_MOVED_TO |
		unix.IN_DELETE_SELF |
		unix.IN_MOVE_SELF |
		unix.IN_ONLYDIR

	linuxInotifyHeaderSize = 16
	linuxMaxPendingDirs    = 65536
)

func newOSWatcher(realRoot string) (dirWatcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		if isLinuxWatchLimitErr(err) {
			return nil, fmt.Errorf("%w: %w", ErrWatchLimit, err)
		}
		return nil, fmt.Errorf("inotify_init1: %w", err)
	}
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(fd)
		if isLinuxWatchLimitErr(err) {
			return nil, fmt.Errorf("%w: %w", ErrWatchLimit, err)
		}
		return nil, fmt.Errorf("pipe2: %w", err)
	}

	w := &linuxDirWatcher{
		realRoot:    realRoot,
		inotifyFD:   fd,
		wakeReadFD:  pipeFDs[0],
		wakeWriteFD: pipeFDs[1],
		byWD:        make(map[int32]string),
		byPath:      make(map[string]int32),
		pendingDirs: make(map[string]struct{}),
		done:        make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

func isLinuxWatchLimitErr(err error) bool {
	return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EMFILE) || errors.Is(err, unix.ENFILE)
}

func (w *linuxDirWatcher) AddDir(dir string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("sandbox: watcher closed")
	}
	wdInt, err := unix.InotifyAddWatch(w.inotifyFD, dir, linuxWatchMask)
	if err != nil {
		if isLinuxWatchLimitErr(err) {
			return fmt.Errorf("%w: watching %s: %w", ErrWatchLimit, dir, err)
		}
		return fmt.Errorf("inotify_add_watch %s: %w", dir, err)
	}
	wd := int32(wdInt) // #nosec G115 -- Linux inotify watch descriptors are 32-bit signed integers
	if prevPath, ok := w.byWD[wd]; ok && prevPath != dir {
		delete(w.byPath, prevPath)
	}
	if prevWD, ok := w.byPath[dir]; ok && prevWD != wd {
		delete(w.byWD, prevWD)
	}
	w.byWD[wd] = dir
	w.byPath[dir] = wd
	return nil
}

func (w *linuxDirWatcher) RemoveDir(dir string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	wd, ok := w.byPath[dir]
	if !ok {
		return nil
	}
	delete(w.byPath, dir)
	delete(w.byWD, wd)
	if wd < 0 {
		return nil
	}
	_, err := unix.InotifyRmWatch(w.inotifyFD, uint32(wd)) // #nosec G115 -- non-negative Linux watch descriptor
	if err != nil && !errors.Is(err, unix.EINVAL) {
		return err
	}
	return nil
}

func (w *linuxDirWatcher) Drain() ([]watchEvent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil, errors.New("sandbox: watcher closed")
	}
	w.readAvailableLocked()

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

func (w *linuxDirWatcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	wakeWriteFD := w.wakeWriteFD
	w.mu.Unlock()

	var b [1]byte
	_, _ = unix.Write(wakeWriteFD, b[:])
	<-w.done

	err1 := unix.Close(w.inotifyFD)
	err2 := unix.Close(w.wakeReadFD)
	err3 := unix.Close(w.wakeWriteFD)
	return errors.Join(err1, err2, err3)
}

func (w *linuxDirWatcher) loop() {
	defer close(w.done)

	fds := []unix.PollFd{
		{Fd: int32(w.inotifyFD), Events: unix.POLLIN},  // #nosec G115 -- OS file descriptor fits in int32
		{Fd: int32(w.wakeReadFD), Events: unix.POLLIN}, // #nosec G115 -- OS file descriptor fits in int32
	}
	for {
		_, err := unix.Poll(fds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.mu.Lock()
			if !w.closed {
				w.readErr = fmt.Errorf("poll inotify: %w", err)
			}
			w.mu.Unlock()
			return
		}
		if fds[1].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			return
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			w.mu.Lock()
			if !w.closed {
				w.readErr = errors.New("inotify fd error")
			}
			w.mu.Unlock()
			return
		}
		if fds[0].Revents&unix.POLLIN != 0 {
			w.mu.Lock()
			if w.closed {
				w.mu.Unlock()
				return
			}
			w.readAvailableLocked()
			w.mu.Unlock()
		}
	}
}

func (w *linuxDirWatcher) readAvailableLocked() {
	var buf [32 * 1024]byte
	for {
		n, err := unix.Read(w.inotifyFD, buf[:])
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return
			}
			if errors.Is(err, unix.EINTR) {
				continue
			}
			w.readErr = fmt.Errorf("read inotify: %w", err)
			return
		}
		if n <= 0 {
			return
		}
		w.parseBufferLocked(buf[:n])
	}
}

func (w *linuxDirWatcher) parseBufferLocked(raw []byte) {
	offset := 0
	for offset+linuxInotifyHeaderSize <= len(raw) {
		wd := int32(binary.NativeEndian.Uint32(raw[offset : offset+4])) // #nosec G115 -- Linux inotify_event.wd is signed int32
		mask := binary.NativeEndian.Uint32(raw[offset+4 : offset+8])
		nameLen := int(binary.NativeEndian.Uint32(raw[offset+12 : offset+16]))
		offset += linuxInotifyHeaderSize + nameLen
		if offset > len(raw) {
			w.overflow = true
			return
		}

		if mask&unix.IN_Q_OVERFLOW != 0 {
			w.overflow = true
			continue
		}

		dir, ok := w.byWD[wd]
		if !ok {
			continue
		}

		if mask&unix.IN_IGNORED != 0 {
			delete(w.byWD, wd)
			if curWD, exists := w.byPath[dir]; exists && curWD == wd {
				delete(w.byPath, dir)
			}
		}

		if mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0 {
			if dir == w.realRoot {
				w.rootInvalid = true
				continue
			}
			w.markDirtyLocked(filepath.Dir(dir))
			w.markDirtyLocked(dir)
			continue
		}

		if mask&(unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVED_FROM|unix.IN_MOVED_TO) != 0 {
			w.markDirtyLocked(dir)
		}
	}
}

func (w *linuxDirWatcher) markDirtyLocked(dir string) {
	if w.overflow {
		return
	}
	if len(w.pendingDirs) >= linuxMaxPendingDirs {
		clear(w.pendingDirs)
		w.overflow = true
		return
	}
	w.pendingDirs[dir] = struct{}{}
}
