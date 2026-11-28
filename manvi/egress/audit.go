package egress

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const defaultAuditRingSize = 512

// AuditEvent is one JSONL record emitted by the egress proxy. It never records
// credential values or query parameters.
type AuditEvent struct {
	Timestamp          time.Time `json:"timestamp"`
	Method             string    `json:"method"`
	Host               string    `json:"host"`
	Port               string    `json:"port,omitempty"`
	Origin             string    `json:"origin,omitempty"`
	Decision           string    `json:"decision"` // "allow" or "deny"
	Reason             string    `json:"reason"`
	CredentialInjected string    `json:"credential_injected,omitempty"`
	StatusCode         int       `json:"status_code"`
}

// AuditLogger records egress proxy decisions as JSONL and retains a bounded
// in-memory ring buffer for runtime inspection.
type AuditLogger struct {
	mu      sync.Mutex
	writer  io.Writer
	closer  io.Closer
	ring    []AuditEvent
	maxRing int
}

// NewAuditLogger creates an AuditLogger writing JSONL lines to w (optional) and
// keeping up to maxRing recent events in memory.
func NewAuditLogger(w io.Writer, maxRing int) *AuditLogger {
	if maxRing <= 0 {
		maxRing = defaultAuditRingSize
	}
	return &AuditLogger{
		writer:  w,
		maxRing: maxRing,
		ring:    make([]AuditEvent, 0, min(maxRing, 64)),
	}
}

// NewAuditFileLogger opens path (creating parent directories with 0700 and file
// with 0600) for append-only JSONL audit logging.
func NewAuditFileLogger(path string, maxRing int) (*AuditLogger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- caller-configured audit log path
	if err != nil {
		return nil, err
	}
	l := NewAuditLogger(f, maxRing)
	l.closer = f
	return l, nil
}

// Record appends ev to the in-memory ring buffer and writes a single JSON line
// if a writer was configured.
func (l *AuditLogger) Record(ev AuditEvent) error {
	if l == nil {
		return nil
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.ring) >= l.maxRing {
		copy(l.ring, l.ring[1:])
		l.ring[len(l.ring)-1] = ev
	} else {
		l.ring = append(l.ring, ev)
	}

	if l.writer != nil {
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		line = append(line, '\n')
		if _, err := l.writer.Write(line); err != nil {
			return err
		}
	}
	return nil
}

// Events returns a copy of the bounded in-memory audit history.
func (l *AuditLogger) Events() []AuditEvent {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]AuditEvent, len(l.ring))
	copy(out, l.ring)
	return out
}

// Close closes the underlying audit file if NewAuditFileLogger opened one.
func (l *AuditLogger) Close() error {
	if l == nil || l.closer == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.closer.Close()
	l.closer = nil
	l.writer = nil
	return err
}
