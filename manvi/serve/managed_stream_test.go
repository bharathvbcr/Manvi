package serve

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestManagedFollowCursorStreamingDeltasAndHierarchy(t *testing.T) {
	job := &managedJob{
		id:           "run-stream-1",
		checkout:     "/tmp/repo",
		done:         make(chan struct{}),
		streamNotify: make(chan struct{}),
		phase:        "running",
	}

	runner := &ManagedRunner{
		jobs: map[string]*managedJob{
			job.id: job,
		},
	}

	// Push live text delta, subagent tool event with parent_id, and an approval request with questions.
	job.pushStreamEvent(ManagedStreamEvent{
		TurnID: "turn-1",
		Text:   "Investigating tests...",
	})
	job.pushStreamEvent(ManagedStreamEvent{
		TurnID: "turn-1",
		Tools: []codingagent.Tool{
			{
				ID:       "tool-sub-1",
				ParentID: "tool-agent-0",
				Name:     "Bash",
				Input:    `{"command":"git status"}`,
				Status:   "running",
			},
		},
	})
	job.pushStreamEvent(ManagedStreamEvent{
		TurnID: "turn-1",
		Request: &ManagedStreamRequest{
			ID:         "req-1",
			DecisionID: "dec-42",
			Kind:       "approval",
			Payload:    `{"command":"git commit -m test"}`,
			Questions: []codingagent.Question{
				{
					ID:       "q1",
					Header:   "Scope",
					Question: "Proceed with commit?",
					IsSecret: false,
				},
			},
		},
	})

	// Cursor 0 should return all 3 events immediately with next_seq == 3.
	zero := int64(0)
	raw, err := json.Marshal(managedFollowParams{
		ID:       job.id,
		AfterSeq: &zero,
		WaitMS:   50,
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	res, err := runner.Follow(raw)
	if err != nil {
		t.Fatalf("Follow(after_seq=0): %v", err)
	}
	if len(res.Events) != 3 {
		t.Fatalf("len(Events) = %d, want 3", len(res.Events))
	}
	if res.NextSeq != 3 {
		t.Fatalf("NextSeq = %d, want 3", res.NextSeq)
	}
	if res.CheckoutLease != "active" {
		t.Fatalf("CheckoutLease = %q, want active", res.CheckoutLease)
	}
	if res.Events[1].Tools[0].ParentID != "tool-agent-0" {
		t.Fatalf("ParentID = %q, want tool-agent-0", res.Events[1].Tools[0].ParentID)
	}
	if res.Events[2].Request == nil || res.Events[2].Request.DecisionID != "dec-42" || len(res.Events[2].Request.Questions) != 1 {
		t.Fatalf("unexpected approval request event: %+v", res.Events[2].Request)
	}

	// Long-poll from after_seq=3 wakes up when a new event arrives and job closes.
	cursor := res.NextSeq
	go func() {
		time.Sleep(30 * time.Millisecond)
		job.pushStreamEvent(ManagedStreamEvent{
			TurnID: "turn-1",
			Status: "completed",
		})
		job.mu.Lock()
		job.phase = "completed"
		job.mu.Unlock()
		close(job.done)
		job.notifyStream()
	}()

	raw2, _ := json.Marshal(managedFollowParams{
		ID:       job.id,
		AfterSeq: &cursor,
		WaitMS:   1000,
	})
	res2, err := runner.Follow(raw2)
	if err != nil {
		t.Fatalf("Follow(after_seq=3): %v", err)
	}
	if len(res2.Events) != 1 || res2.Events[0].Status != "completed" {
		t.Fatalf("expected completed event, got %+v", res2.Events)
	}
	if res2.NextSeq != 4 {
		t.Fatalf("NextSeq = %d, want 4", res2.NextSeq)
	}

	// The event can be read before the job closes. A client then follows on from
	// its cursor, and is told of the end without being sent an event twice.
	if !res2.Ended {
		raw3, _ := json.Marshal(managedFollowParams{
			ID:       job.id,
			AfterSeq: &res2.NextSeq,
			WaitMS:   10_000,
		})
		res3, err := runner.Follow(raw3)
		if err != nil {
			t.Fatalf("Follow(after_seq=4): %v", err)
		}
		if !res3.Ended || res3.NextSeq != 4 || len(res3.Events) != 0 {
			t.Fatalf("expected Ended=true NextSeq=4 and no events, got %+v", res3)
		}
	}
}
