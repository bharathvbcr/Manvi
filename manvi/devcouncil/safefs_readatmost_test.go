package devcouncil

import (
	"strings"
	"testing"
)

func TestReadAtMostRefusesAReaderThatOutgrowsTheLimit(t *testing.T) {
	// A source that yields more than the stat said it would: the read must stop
	// at the limit and refuse, not return (or buffer) everything.
	if _, err := readAtMost(strings.NewReader(strings.Repeat("x", 100)), "grows.txt", 10); err == nil {
		t.Fatal("a reader past the limit was accepted")
	}
	got, err := readAtMost(strings.NewReader("0123456789"), "exact.txt", 10)
	if err != nil || string(got) != "0123456789" {
		t.Fatalf("exactly the limit: %q, %v", got, err)
	}
	if got, err := readAtMost(strings.NewReader(strings.Repeat("y", 100)), "free.txt", 0); err != nil || len(got) != 100 {
		t.Fatalf("limit 0 is unbounded by contract: %d bytes, %v", len(got), err)
	}
}
