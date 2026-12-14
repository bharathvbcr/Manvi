package devcouncil

import "testing"

type recordingLeaseSink struct {
	held    []string
	dropped []string
	owners  []string
	sess    *Session
}

func (r *recordingLeaseSink) HoldLease(taskID, _ string) {
	r.held = append(r.held, taskID)
	r.owners = append(r.owners, r.sess.State().Owner)
}

func (r *recordingLeaseSink) DropLease(taskID string) {
	r.dropped = append(r.dropped, taskID)
	r.owners = append(r.owners, r.sess.State().Owner)
}

func TestSessionSetLeaseSinkNotifiesAdoptAndClear(t *testing.T) {
	sess := &Session{}
	sink := &recordingLeaseSink{sess: sess}
	sess.SetLeaseSink(sink)

	sess.adopt("TASK-42", "secret-token", "agent-1")
	sess.clear()
	// Clearing an already empty session does not double-notify DropLease.
	sess.clear()

	if len(sink.held) != 1 || sink.held[0] != "TASK-42" {
		t.Fatalf("held = %v, want [TASK-42]", sink.held)
	}
	if len(sink.dropped) != 1 || sink.dropped[0] != "TASK-42" {
		t.Fatalf("dropped = %v, want [TASK-42]", sink.dropped)
	}
	if len(sink.owners) != 2 || sink.owners[0] != "agent-1" || sink.owners[1] != "agent-1" {
		t.Fatalf("owners = %v, want [agent-1 agent-1]", sink.owners)
	}
}
