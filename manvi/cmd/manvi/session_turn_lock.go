package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/filelock"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

const sessionTurnLockWaitNoticeDelay = 50 * time.Millisecond

// acquireFileLock is a test seam over filelock.Lock so unit tests can verify
// fail-closed handling of filelock.ErrUnsupported on supported platforms.
var acquireFileLock = filelock.Lock

type sessionTurnLockEntry struct {
	ch   chan struct{}
	refs int
}

type sessionTurnLockRegistry struct {
	mu      sync.Mutex
	entries map[string]*sessionTurnLockEntry
}

var sessionTurnLocks = &sessionTurnLockRegistry{
	entries: map[string]*sessionTurnLockEntry{},
}

func validSessionTurnID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

func sessionTurnLockPath(storeDir, sessionID string) (string, error) {
	dir := strings.TrimSpace(storeDir)
	if dir == "" {
		return "", errors.New("session turn lock: session store directory is empty")
	}
	if !validSessionTurnID(sessionID) {
		return "", fmt.Errorf("session turn lock: invalid session id %q", sessionID)
	}
	return filepath.Join(filepath.Clean(dir), sessionID+".turn.lock"), nil
}

func (r *sessionTurnLockRegistry) acquireRef(key string) *sessionTurnLockEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = map[string]*sessionTurnLockEntry{}
	}
	entry, ok := r.entries[key]
	if !ok {
		entry = &sessionTurnLockEntry{ch: make(chan struct{}, 1)}
		r.entries[key] = entry
	}
	entry.refs++
	return entry
}

func (r *sessionTurnLockRegistry) releaseRef(key string, entry *sessionTurnLockEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry.refs--
	if entry.refs == 0 && r.entries[key] == entry {
		delete(r.entries, key)
	}
}

func (r *sessionTurnLockRegistry) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.entries)
}

// lockSessionTurn serializes turns and mutating session operations for a single
// session ID across both goroutines in this process and separate OS processes
// sharing storeDir.
//
// It combines a reference-counted in-process channel lock (so idle map entries
// are freed on release and waiters honor ctx cancellation) with a kernel-managed
// file lock from internal/filelock (so crashed processes release the lock
// automatically). Lock files are kept inside storeDir and are never deleted.
//
// If onWait is non-nil and lock acquisition blocks behind another holder,
// onWait is invoked at most once before lockSessionTurn returns.
func lockSessionTurn(ctx context.Context, storeDir, sessionID string, onWait func()) (func(), error) {
	lockPath, err := sessionTurnLockPath(storeDir, sessionID)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var (
		waitMu   sync.Mutex
		waitDone bool
		timer    *time.Timer
	)
	if onWait != nil {
		timer = time.AfterFunc(sessionTurnLockWaitNoticeDelay, func() {
			waitMu.Lock()
			defer waitMu.Unlock()
			if waitDone {
				return
			}
			onWait()
		})
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		waitMu.Lock()
		waitDone = true
		waitMu.Unlock()
	}()

	entry := sessionTurnLocks.acquireRef(lockPath)
	select {
	case entry.ch <- struct{}{}:
	case <-ctx.Done():
		sessionTurnLocks.releaseRef(lockPath, entry)
		return nil, ctx.Err()
	}

	dir := filepath.Dir(lockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil { // #nosec G703 -- validated session store directory
		<-entry.ch
		sessionTurnLocks.releaseRef(lockPath, entry)
		return nil, fmt.Errorf("session turn lock: create store dir: %w", err)
	}

	fileUnlock, err := acquireFileLock(ctx, lockPath)
	if err != nil {
		<-entry.ch
		sessionTurnLocks.releaseRef(lockPath, entry)
		if errors.Is(err, filelock.ErrUnsupported) {
			return nil, fmt.Errorf("cannot serialize turns for session %s across processes on this platform: %w", sessionID, err)
		}
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			return nil, err
		}
		return nil, fmt.Errorf("lock session %s: %w", sessionID, err)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			fileUnlock()
			<-entry.ch
			sessionTurnLocks.releaseRef(lockPath, entry)
		})
	}, nil
}

// lockSessionTurn acquires the cross-process session turn lock for s unless
// this host already holds it (e.g. a temporary harnessHost created inside
// executeScheduledSessionTurn) or s has no durable storeID.
func (h *harnessHost) lockSessionTurn(ctx context.Context, s *tuiSession, sink ui.Sink) (func(), error) {
	if h.turnLockHeld || s == nil || s.storeID == "" {
		return func() {}, nil
	}
	var onWait func()
	if sink != nil {
		onWait = func() {
			sink.Emit(ui.Event{
				Kind: ui.KindNotice,
				At:   time.Now().UTC(),
				Text: "waiting for another process to finish its turn on this session...",
			})
		}
	}
	return lockSessionTurn(ctx, h.sessionStore().Dir(), s.storeID, onWait)
}
