package ui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestProjectLeaseChangedAcquireReleaseAndClean(t *testing.T) {
	now := time.Now().UTC()

	acqRaw, _ := json.Marshal(session.LeaseChangedData{
		TaskID: "TASK-7",
		Action: "acquired",
		Owner:  "manvi",
	})
	acqEvents := Project(session.Event{Type: session.LeaseChanged, At: now, Data: acqRaw})
	if len(acqEvents) != 1 {
		t.Fatalf("acquired projected %d events, want 1", len(acqEvents))
	}
	if acqEvents[0].Kind != KindLease {
		t.Fatalf("acquired kind = %q, want %q", acqEvents[0].Kind, KindLease)
	}
	if acqEvents[0].TaskID != "TASK-7" {
		t.Fatalf("acquired TaskID = %q, want TASK-7", acqEvents[0].TaskID)
	}
	if !strings.Contains(acqEvents[0].Text, "TASK-7") {
		t.Fatalf("acquired Text = %q, want task id mention", acqEvents[0].Text)
	}

	relRaw, _ := json.Marshal(session.LeaseChangedData{
		TaskID: "TASK-7",
		Action: "released",
		Owner:  "manvi",
	})
	relEvents := Project(session.Event{Type: session.LeaseChanged, At: now, Data: relRaw})
	if len(relEvents) != 1 {
		t.Fatalf("released projected %d events, want 1", len(relEvents))
	}
	if relEvents[0].Kind != KindLease {
		t.Fatalf("released kind = %q, want %q", relEvents[0].Kind, KindLease)
	}
	if relEvents[0].TaskID != "" {
		t.Fatalf("released TaskID = %q, want empty", relEvents[0].TaskID)
	}

	// CleanEvent cleans TaskID and Text on projected KindLease events.
	dirtyRaw, _ := json.Marshal(session.LeaseChangedData{
		TaskID: "TASK-\x1b[31m9\x1b[0m",
		Action: "acquired",
		Owner:  "secret-owner",
	})
	dirty := Project(session.Event{Type: session.LeaseChanged, At: now, Data: dirtyRaw})[0]
	cleaned := CleanEvent(dirty, func(s string) string {
		return strings.ReplaceAll(Sanitize(s), "secret-owner", "[redacted]")
	})
	if strings.Contains(cleaned.TaskID, "\x1b") {
		t.Fatalf("cleaned TaskID still contains escape sequence: %q", cleaned.TaskID)
	}
	if strings.Contains(cleaned.Text, "secret-owner") {
		t.Fatalf("cleaned Text still contains secret: %q", cleaned.Text)
	}

	// Malformed payload surfaces decodeFailure rather than panicking or dropping silently.
	bad := Project(session.Event{Type: session.LeaseChanged, At: now, Data: json.RawMessage(`{bad`)})
	if len(bad) != 1 || bad[0].Kind != KindError {
		t.Fatalf("malformed LeaseChanged projected %+v, want single KindError", bad)
	}
}
