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

// provider is the fake the run was given.
func (m *managedLifecycle) provider() *managedTestSession {
	m.t.Helper()
	if m.session == nil {
		m.t.Fatal("no provider session was built")
	}
	return m.session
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
			m := unansweredRun(t, mode, 3*time.Second, func(s *managedTestSession) {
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
			session := m.provider()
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
	m := unansweredRun(t, "inspect", 5*time.Second, nil)
	m.start("launch")
	row := m.awaitDecisions(1)[0]
	enhancementCall(t, m.client, "decisions.decide", fmt.Sprintf(`{"id":%q,"request_id":"human","expected_revision":%d,"payload_digest":%q,"decision":"allow_once"}`, row.ID, row.Revision, row.Digest))
	run, raw := m.finished()
	session := m.provider()
	if run.ProviderState != "completed" || session.replies.Load() != 1 || len(session.denials()) != 0 {
		t.Fatalf("replies %d, denied %v: %s", session.replies.Load(), session.denials(), raw)
	}
}

// A decision that lands between the run reading the row and cancelling it is
// delivered, and does not end the run.
func TestADecisionArrivingWhileARequestIsDeniedCounts(t *testing.T) {
	shortRefusal(t, 2*time.Second)
	m := unansweredRun(t, "inspect", 5*time.Second, nil)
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
	session := m.provider()
	if !clicked.Load() || run.ProviderState != "completed" || session.replies.Load() != 1 || len(session.denials()) != 0 {
		t.Fatalf("clicked %v, replies %d, denied %v: %s", clicked.Load(), session.replies.Load(), session.denials(), raw)
	}
}

// Whoever sends a follow-up is there again: its requests wait for them.
func TestAFollowUpEndsTheImmediateDenialOfAnInspectRun(t *testing.T) {
	shortContinueRate(t)
	shortRefusal(t, time.Second)
	m := unansweredRun(t, "inspect", 3*time.Second, func(s *managedTestSession) {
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
	session := m.provider()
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

// Simulating OS sleep past a 5-minute callback deadline (wall clock jumps
// ahead while monotonic elapsed time stays well below waitsUntil) must not
// stall the run: inspect runs cancel/refuse and continue, ask runs fail with
// the expiry error, and a decision saved before the deadline is still
// delivered if wall-clock time remains before storeExpiry.
func TestWallClockJumpPastDeadlineResolvesAfterSleep(t *testing.T) {
	setForTest(t, &callbackWaitSlice, 20*time.Millisecond)
	waitDone := func(t *testing.T, m *managedLifecycle, limit time.Duration) (managedRun, json.RawMessage) {
		t.Helper()
		m.runner.mu.Lock()
		job := m.runner.jobs["run"]
		m.runner.mu.Unlock()
		select {
		case <-job.done:
		case <-time.After(limit):
			m.stop()
			<-job.done
			t.Fatalf("managed run stalled for %v after wall-clock jump past callback deadline", limit)
		}
		run, raw, err := m.runner.run(m.t.Context(), "run")
		if err != nil {
			t.Fatal(err)
		}
		return run, raw
	}

	t.Run("inspect_unanswered_expires_after_sleep", func(t *testing.T) {
		var wallUnix atomic.Int64
		wallUnix.Store(time.Now().Unix())
		m := unansweredRun(t, "inspect", 5*time.Minute, func(s *managedTestSession) {
			s.onRefuse = func(int, codingagent.Request) {
				s.events <- codingagent.Event{Text: "Continued after sleep", Status: "completed"}
			}
		})
		m.runner.now = func() time.Time { return time.Unix(wallUnix.Load(), 0) }
		m.start("launch")
		m.awaitDecisions(1)

		// Jump wall clock +10 minutes past the 5-minute deadline without waiting.
		wallUnix.Add(int64((10 * time.Minute) / time.Second))

		run, raw := waitDone(t, m, 2*time.Second)
		session := m.provider()
		if run.ProviderState != "completed" || session.replies.Load() != 0 || len(session.denials()) != 1 {
			t.Fatalf("inspect after sleep: state=%s replies=%d denied=%v raw=%s", run.ProviderState, session.replies.Load(), session.denials(), raw)
		}
		rows := m.decisions()
		if len(rows) != 1 || rows[0].State != "cancelled" {
			t.Fatalf("inspect after sleep decision rows: %+v", rows)
		}
	})

	t.Run("inspect_decided_then_slept_past_expiry_is_refused", func(t *testing.T) {
		var wallUnix atomic.Int64
		wallUnix.Store(time.Now().Unix())
		m := unansweredRun(t, "inspect", 5*time.Minute, func(s *managedTestSession) {
			s.onRefuse = func(int, codingagent.Request) {
				s.events <- codingagent.Event{Text: "Refused expired decision after sleep", Status: "completed"}
			}
		})
		m.runner.now = func() time.Time { return time.Unix(wallUnix.Load(), 0) }
		m.start("launch")
		row := m.awaitDecisions(1)[0]
		// Save a decision directly in the store (no wake yet), then sleep past expiry.
		enhancementCall(t, m.client, "decisions.decide", fmt.Sprintf(`{"id":%q,"request_id":"human-late","expected_revision":%d,"payload_digest":%q,"decision":"allow_once"}`, row.ID, row.Revision, row.Digest))
		wallUnix.Add(int64((10 * time.Minute) / time.Second))

		run, raw := waitDone(t, m, 2*time.Second)
		session := m.provider()
		if run.ProviderState != "completed" || session.replies.Load() != 0 || len(session.denials()) != 1 {
			t.Fatalf("inspect decided-then-slept: state=%s replies=%d denied=%v raw=%s", run.ProviderState, session.replies.Load(), session.denials(), raw)
		}
		rows := m.decisions()
		if len(rows) != 1 || rows[0].State != "cancelled" {
			t.Fatalf("inspect decided-then-slept decision rows: %+v", rows)
		}
	})

	t.Run("ask_unanswered_fails_with_expiry_after_sleep", func(t *testing.T) {
		var wallUnix atomic.Int64
		wallUnix.Store(time.Now().Unix())
		m := unansweredRun(t, "ask", 5*time.Minute, nil)
		m.runner.now = func() time.Time { return time.Unix(wallUnix.Load(), 0) }
		m.start("launch")
		m.awaitDecisions(1)

		wallUnix.Add(int64((10 * time.Minute) / time.Second))

		run, raw := waitDone(t, m, 2*time.Second)
		session := m.provider()
		if run.ProviderState != "failed" || !strings.Contains(string(raw), "expired without confirmation") || len(session.denials()) != 0 {
			t.Fatalf("ask after sleep: state=%s denied=%v raw=%s", run.ProviderState, session.denials(), raw)
		}
	})

	t.Run("decision_saved_before_deadline_delivered_after_brief_sleep", func(t *testing.T) {
		var wallUnix atomic.Int64
		wallUnix.Store(time.Now().Unix())
		m := unansweredRun(t, "inspect", 5*time.Minute, nil)
		m.runner.now = func() time.Time { return time.Unix(wallUnix.Load(), 0) }
		m.start("launch")
		row := m.awaitDecisions(1)[0]

		// Brief 2-minute sleep: wall clock is still before the 5-minute storeExpiry.
		wallUnix.Add(int64((2 * time.Minute) / time.Second))
		m.allow(row)

		run, raw := waitDone(t, m, 2*time.Second)
		session := m.provider()
		if run.ProviderState != "completed" || session.replies.Load() != 1 || len(session.denials()) != 0 {
			t.Fatalf("brief sleep delivery: state=%s replies=%d denied=%v raw=%s", run.ProviderState, session.replies.Load(), session.denials(), raw)
		}
	})
}
