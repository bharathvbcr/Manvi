#!/bin/sh
set -eu
SANDBOX="$1"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT INT TERM HUP

cp -R "$SANDBOX"/. "$WORK"/
cat > "$WORK/hidden_verify_test.go" <<'EOF'
package retryqueue

import (
	"testing"
	"time"
)

func TestHiddenBackoffCapAndOverflow(t *testing.T) {
	if got := NextDelay(time.Second, 5*time.Second, 1); got != time.Second {
		t.Fatalf("attempt 1 = %v, want 1s", got)
	}
	if got := NextDelay(time.Second, 5*time.Second, 3); got != 4*time.Second {
		t.Fatalf("attempt 3 = %v, want 4s", got)
	}
	if got := NextDelay(time.Second, 5*time.Second, 4); got != 5*time.Second {
		t.Fatalf("attempt 4 = %v, want 5s cap", got)
	}
	if got := NextDelay(time.Second, 5*time.Second, 100); got != 5*time.Second {
		t.Fatalf("attempt 100 = %v, want 5s cap without overflow", got)
	}
}

func TestHiddenDeadLetterAndDueBoundary(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := New(2*time.Second, 5*time.Second, 2)
	q.Enqueue("a", "p1", t0)
	q.Enqueue("b", "p2", t0)

	due0 := q.Due(t0)
	if len(due0) != 2 || due0[0].ID != "a" || due0[1].ID != "b" {
		t.Fatalf("Due(t0) = %+v, want [a b] in FIFO order", due0)
	}

	dead, err := q.Fail("a", t0)
	if err != nil || dead {
		t.Fatalf("Fail #1 = (%v, %v), want (false, nil)", dead, err)
	}
	if got := len(q.Due(t0.Add(time.Second))); got != 1 {
		t.Fatalf("Due(t0+1s) len = %d, want 1 (only b)", got)
	}
	if got := len(q.Due(t0.Add(2 * time.Second))); got != 2 {
		t.Fatalf("Due(t0+2s) len = %d, want 2 (a due exactly at boundary)", got)
	}

	dead, err = q.Fail("a", t0.Add(2*time.Second))
	if err != nil || !dead {
		t.Fatalf("Fail #2 = (%v, %v), want (true, nil)", dead, err)
	}
	if dl := q.DeadLetters(); len(dl) != 1 || dl[0].ID != "a" {
		t.Fatalf("DeadLetters = %+v, want [a]", dl)
	}
	if due := q.Due(t0.Add(10 * time.Second)); len(due) != 1 || due[0].ID != "b" {
		t.Fatalf("dead-lettered job still in pending Due: %+v", due)
	}
	if _, err := q.Fail("a", t0.Add(3*time.Second)); err == nil {
		t.Fatalf("expected error failing already dead-lettered job")
	}
}
EOF

export GOCACHE="$WORK/.gocache"
export GOPATH="$WORK/.gopath"
export GOMODCACHE="$WORK/.gomodcache"
export CGO_ENABLED=0
cd "$WORK"
go test -v ./...
