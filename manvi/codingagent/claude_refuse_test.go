package codingagent

import (
	"strings"
	"testing"
	"time"
)

// A request whose time is up can no longer be answered, and can still be
// denied: once.
func TestClaudeRefuseDeniesAnExpiredRequestOnce(t *testing.T) {
	s := openFixture(t, "permission", "ask")
	if err := s.StartTurn(t.Context(), "Run something"); err != nil {
		t.Fatal(err)
	}
	_, _, request := collect(t, s)
	if request == nil {
		t.Fatal("no approval was captured")
	}
	expired := time.Now().Add(-time.Second)
	s.mu.Lock()
	pending := s.pending[request.ID]
	if pending != nil {
		pending.source.ExpiresAt = expired
	}
	s.mu.Unlock()
	if pending == nil {
		t.Fatal("the captured approval is not pending")
	}
	request.ExpiresAt = expired

	if err := s.Respond(t.Context(), *request, Response{Decision: "allow_once"}); err == nil {
		t.Fatal("a late approval was accepted")
	}
	if err := s.Refuse(t.Context(), *request, "nobody answered"); err != nil {
		t.Fatalf("refuse: %v", err)
	}
	if err := s.Refuse(t.Context(), *request, "nobody answered"); err == nil {
		t.Fatal("a request was denied twice")
	}
	text, status, _ := collect(t, s)
	if status != "completed" || !strings.Contains(text, "decision:deny") {
		t.Fatalf("status %q, the provider got %q", status, text)
	}
}
