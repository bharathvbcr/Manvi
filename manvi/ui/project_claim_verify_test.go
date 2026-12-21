package ui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestProjectClaimVerifyReportIsWireOnlyDiagnostic(t *testing.T) {
	payload := json.RawMessage(`{"advisory_only":true,"probe_count":2,"probe_failed":0,"receipt_count":2,"claim_count":1,"flagged":false,"violations":[]}`)
	events := Project(session.Event{
		Seq:  10,
		Type: session.ClaimVerifyReport,
		At:   time.Now().UTC(),
		Turn: 1,
		Data: payload,
	})
	if len(events) != 1 {
		t.Fatalf("len(events) = %d; want 1", len(events))
	}
	ev := events[0]
	if ev.Kind != KindDiagnostic {
		t.Fatalf("Kind = %q; want %q", ev.Kind, KindDiagnostic)
	}
	if !ev.Kind.WireOnly() {
		t.Fatalf("expected KindDiagnostic to be WireOnly")
	}
	if ev.Type != string(session.ClaimVerifyReport) {
		t.Fatalf("Type = %q; want %q", ev.Type, session.ClaimVerifyReport)
	}
	var decoded map[string]any
	if err := json.Unmarshal(ev.Data, &decoded); err != nil {
		t.Fatalf("unmarshal Data: %v", err)
	}
	if advisory, _ := decoded["advisory_only"].(bool); !advisory {
		t.Fatalf("expected advisory_only=true in diagnostic payload, got %s", string(ev.Data))
	}
}
