package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

func TestLeaseChangedScrubsPayloadValuesAndRestoresOlderLogs(t *testing.T) {
	scrubber := credentials.NewScrubber()
	secret := "sk-lease-secret-999999"
	scrubber.WatchValue(secret, "test-secret")

	l := NewLog()
	l.SetScrubber(scrubber.Clean)

	mustAppend(t, l, LeaseChanged, LeaseChangedData{
		TaskID: "TASK-" + secret,
		Action: "acquired",
		Owner:  "owner-" + secret,
	})
	mustAppend(t, l, LeaseChanged, LeaseChangedData{
		TaskID: "TASK-" + secret,
		Action: "released",
		Owner:  "owner-" + secret,
	})

	events := l.Events()
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	for i, ev := range events {
		if strings.Contains(string(ev.Data), secret) {
			t.Fatalf("event %d leaked secret in stored log: %s", i, ev.Data)
		}
		var data LeaseChangedData
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("event %d unmarshal failed: %v", i, err)
		}
		if data.Action != "acquired" && data.Action != "released" {
			t.Fatalf("event %d action = %q, want acquired/released", i, data.Action)
		}
	}

	// Backward compatibility: restoring an older log that contains no
	// LeaseChanged records continues to succeed cleanly.
	old := NewLog()
	mustAppend(t, old, UserMessage, MessageData{Message: user("hello")})
	restored, err := RestoreLog(old.Events())
	if err != nil {
		t.Fatalf("RestoreLog on legacy log failed: %v", err)
	}
	msgs, err := restored.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages on legacy log failed: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
}
