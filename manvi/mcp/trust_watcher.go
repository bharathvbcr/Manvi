package mcp

import (
	"os"
	"sync"
	"time"
)

// trustStatSig captures the filesystem stat metadata of mcp-trust.json plus
// the relevant trust environment variables so changes are detected without
// re-reading the file on every call.
type trustStatSig struct {
	path     string
	envList  string
	exists   bool
	size     int64
	modTime  int64
	mode     os.FileMode
	statErr  string
	verified bool
}

// TrustWatcher maintains a verified, in-memory snapshot of the MCP trust store
// for a workspace root, avoiding per-call disk reads while reacting immediately
// to file modifications, revocations, or unreadable states.
//
// It strictly preserves PathIsInside(root, path) checks on every reload so a
// checked-out repository can never authorize its own servers, and fails closed
// whenever the trust store cannot be verified.
type TrustWatcher struct {
	root         string
	pollInterval time.Duration
	onChange     func()

	mu       sync.RWMutex
	sig      trustStatSig
	snapshot trustStore
	closed   bool
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// NewTrustWatcher starts a watcher for root's trust store. If pollInterval <= 0,
// a responsive default (100ms) is used. onChange is invoked asynchronously
// whenever the trust store content or verification status changes.
func NewTrustWatcher(root string, pollInterval time.Duration, onChange func()) *TrustWatcher {
	if pollInterval <= 0 {
		pollInterval = 100 * time.Millisecond
	}
	w := &TrustWatcher{
		root:         root,
		pollInterval: pollInterval,
		onChange:     onChange,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	w.refresh(false)
	go w.loop()
	return w
}

// Snapshot returns the currently cached, verified trustStore. It performs a
// fast stat-signature check only when needed, avoiding per-call disk reads of
// mcp-trust.json when the file's stat metadata has not changed.
func (w *TrustWatcher) Snapshot() trustStore {
	w.mu.RLock()
	snap := w.snapshot
	sig := w.sig
	w.mu.RUnlock()

	// Fast path: verify stat signature without opening/reading the file.
	cur := w.statSignature()
	if cur == sig && sig.verified {
		return cloneTrustStore(snap)
	}
	w.refresh(true)
	w.mu.RLock()
	defer w.mu.RUnlock()
	return cloneTrustStore(w.snapshot)
}

// Close stops the background watcher goroutine cleanly.
func (w *TrustWatcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	close(w.stopCh)
	w.mu.Unlock()
	<-w.doneCh
}

func (w *TrustWatcher) loop() {
	defer close(w.doneCh)
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
			w.mu.RLock()
			prev := w.sig
			w.mu.RUnlock()
			cur := w.statSignature()
			if cur != prev {
				w.refresh(true)
			}
		}
	}
}

func (w *TrustWatcher) statSignature() trustStatSig {
	sig := trustStatSig{
		envList:  os.Getenv(TrustListEnv),
		verified: true,
	}
	path, err := trustFilePath()
	if err != nil {
		sig.statErr = err.Error()
		return sig
	}
	sig.path = path
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			sig.exists = false
			return sig
		}
		sig.statErr = err.Error()
		return sig
	}
	sig.exists = true
	sig.size = info.Size()
	sig.modTime = info.ModTime().UnixNano()
	sig.mode = info.Mode()
	return sig
}

func (w *TrustWatcher) refresh(notify bool) {
	sig := w.statSignature()
	// loadTrustStore enforces PathIsInside(w.root, path), O_NONBLOCK regular
	// file check, and maxTrustFileBytes cap.
	store := loadTrustStore(w.root)

	w.mu.Lock()
	changed := !trustStoresEqual(w.snapshot, store) || w.sig != sig
	w.sig = sig
	w.snapshot = store
	cb := w.onChange
	closed := w.closed
	w.mu.Unlock()

	if notify && changed && cb != nil && !closed {
		go cb()
	}
}

func cloneTrustStore(s trustStore) trustStore {
	out := trustStore{
		path:         s.path,
		fingerprints: make(map[string]struct{}, len(s.fingerprints)),
		err:          s.err,
	}
	for k := range s.fingerprints {
		out.fingerprints[k] = struct{}{}
	}
	return out
}

func trustStoresEqual(a, b trustStore) bool {
	if a.path != b.path {
		return false
	}
	if (a.err == nil) != (b.err == nil) {
		return false
	}
	if a.err != nil && b.err != nil && a.err.Error() != b.err.Error() {
		return false
	}
	if len(a.fingerprints) != len(b.fingerprints) {
		return false
	}
	for k := range a.fingerprints {
		if _, ok := b.fingerprints[k]; !ok {
			return false
		}
	}
	return true
}
