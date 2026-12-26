package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func shortRefusal(t *testing.T, lead time.Duration) {
	t.Helper()
	was, hook := refusalLead, beforeRefusalWrite
	refusalLead = lead
	t.Cleanup(func() { refusalLead, beforeRefusalWrite = was, hook })
}

// unansweredRun is a run in mode whose one request expires after expires.
func unansweredRun(t *testing.T, mode string, expires time.Duration, tune func(*managedTestSession)) *managedLifecycle {
	t.Helper()
	var m *managedLifecycle
	m = newManagedLifecycleIn(t, mode, t.TempDir(), "claude", func(ctx context.Context, o codingagent.Options) *managedTestSession {
		s := m.fixtureSession(ctx, o)
		s.requestIDs, s.expires = []string{"n:1"}, expires
		if tune != nil {
			tune(s)
		}
		return s
	})
	return m
}

func (m *managedLifecycle) lateApprovalRefused(row decisionRow) {
	m.t.Helper()
	late := fmt.Sprintf(`{"id":%q,"request_id":"late-%s","expected_revision":%d,"payload_digest":%q,"decision":"allow_once"}`, row.ID, row.ID[:8], row.Revision, row.Digest)
	if _, err := m.client.Workbench(m.t.Context(), "decisions.decide", json.RawMessage(late)); row.State != "cancelled" || err == nil {
		m.t.Errorf("row %s is %s and a late approval returned %v", row.ID, row.State, err)
	}
}

// An inspect run whose request nobody answers is denied and carried on, and the
// next request is not waited for. No later decision can allow either. Every
// other mode ends, as before.
func TestAnUnansweredInspectRequestIsDeniedAndTheRunGoesOn(t *testing.T) {
	for _, mode := range []string{"inspect", "ask"} {
		t.Run(mode, func(t *testing.T) {
			shortRefusal(t, time.Second)
			var session *managedTestSession
			m := unansweredRun(t, mode, 3*time.Second, func(s *managedTestSession) {
				session = s
				s.onRefuse = func(n int, request codingagent.Request) {
					if n == 1 {
						request.ID, request.ExpiresAt = "n:2", time.Now().Add(time.Hour)
						s.events <- codingagent.Event{Request: &request}
						return
					}
					s.events <- codingagent.Event{Text: "Planned without it", Status: "completed"}
				}
			})
			m.start("launch")
			run, raw := m.finished()
			if session == nil {
				t.Fatal("the run never opened a session")
			}
			if session.replies.Load() != 0 {
				t.Fatalf("%d approvals or answers reached the provider", session.replies.Load())
			}
			if mode != "inspect" {
				if run.ProviderState != "failed" || len(session.denials()) != 0 {
					t.Fatalf("%s: %s, denied %v", mode, raw, session.denials())
				}
				return
			}
			denied := session.denials()
			if run.ProviderState != "completed" || len(denied) != 2 || !strings.HasPrefix(denied[1], "n:2: Nobody answered") {
				t.Fatalf("denied %v: %s", denied, raw)
			}
			rows := m.decisions()
			if len(rows) != 2 {
				t.Fatalf("%d decision rows, want 2", len(rows))
			}
			for _, row := range rows {
				m.lateApprovalRefused(row)
			}
		})
	}
}

// A decision saved while the request was waited for is delivered, however late
// the run reads it: nothing wakes the run here.
func TestADecisionSavedInTimeCountsInAnInspectRun(t *testing.T) {
	shortRefusal(t, 2*time.Second)
	var session *managedTestSession
	m := unansweredRun(t, "inspect", 5*time.Second, func(s *managedTestSession) { session = s })
	m.start("launch")
	row := m.awaitDecisions(1)[0]
	enhancementCall(t, m.client, "decisions.decide", fmt.Sprintf(`{"id":%q,"request_id":"human","expected_revision":%d,"payload_digest":%q,"decision":"allow_once"}`, row.ID, row.Revision, row.Digest))
	run, raw := m.finished()
	if session == nil {
		t.Fatal("the run never opened a session")
	}
	if run.ProviderState != "completed" || session.replies.Load() != 1 || len(session.denials()) != 0 {
		t.Fatalf("replies %d, denied %v: %s", session.replies.Load(), session.denials(), raw)
	}
}

// A decision that lands between the run reading the row and cancelling it is
// delivered, and does not end the run.
func TestADecisionArrivingWhileARequestIsDeniedCounts(t *testing.T) {
	shortRefusal(t, 2*time.Second)
	var session *managedTestSession
	m := unansweredRun(t, "inspect", 5*time.Second, func(s *managedTestSession) { session = s })
	var clicked atomic.Bool
	beforeRefusalWrite = func() {
		if !clicked.CompareAndSwap(false, true) {
			return
		}
		// On the drive loop's goroutine, so no test failure is raised here.
		var page struct {
			Items []decisionRow `json:"items"`
		}
		raw, err := m.client.Workbench(context.Background(), "decisions.list", json.RawMessage(`{"run_id":"run"}`))
		if err != nil || json.Unmarshal(raw, &page) != nil || len(page.Items) != 1 {
			return
		}
		row := page.Items[0]
		_, _ = m.client.Workbench(context.Background(), "decisions.decide", json.RawMessage(fmt.Sprintf(`{"id":%q,"request_id":"human","expected_revision":%d,"payload_digest":%q,"decision":"allow_once"}`, row.ID, row.Revision, row.Digest)))
	}
	m.start("launch")
	run, raw := m.finished()
	if session == nil {
		t.Fatal("the run never opened a session")
	}
	if !clicked.Load() || run.ProviderState != "completed" || session.replies.Load() != 1 || len(session.denials()) != 0 {
		t.Fatalf("clicked %v, replies %d, denied %v: %s", clicked.Load(), session.replies.Load(), session.denials(), raw)
	}
}

// Whoever sends a follow-up is there again: its requests wait for them.
func TestAFollowUpEndsTheImmediateDenialOfAnInspectRun(t *testing.T) {
	shortContinueRate(t)
	shortRefusal(t, time.Second)
	var session *managedTestSession
	m := unansweredRun(t, "inspect", 3*time.Second, func(s *managedTestSession) {
		session = s
		s.continueApproval = "n:2"
		s.onRefuse = func(int, codingagent.Request) {
			s.events <- codingagent.Event{Text: "Planned without it", Status: "completed"}
		}
	})
	m.startContinuable(2)
	m.awaitState("parked")
	if _, err := m.send("follow", "look again"); err != nil {
		t.Fatal(err)
	}
	rows := m.awaitDecisions(2)
	if session == nil {
		t.Fatal("the run never opened a session")
	}
	time.Sleep(200 * time.Millisecond) // an immediate denial would have happened
	if denied := session.denials(); len(denied) != 1 {
		t.Fatalf("after a follow-up, denied %v", denied)
	}
	for _, row := range rows {
		if row.Request == "n:2" {
			m.allow(row)
		}
	}
	m.awaitState("parked")
	if session.replies.Load() != 1 || len(session.denials()) != 1 {
		t.Fatalf("replies %d, denied %v", session.replies.Load(), session.denials())
	}
	m.stop()
	m.finished()
}
