package retryqueue

import (
	"testing"
	"time"
)

func TestEnqueueAndRetry(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := New(time.Second, 8*time.Second, 3)
	q.Enqueue("j1", "alpha", t0)

	dead, err := q.Fail("j1", t0)
	if err != nil {
		t.Fatalf("Fail: %v", err)
	}
	if dead {
		t.Fatalf("expected job not dead-lettered on first failure")
	}
}
