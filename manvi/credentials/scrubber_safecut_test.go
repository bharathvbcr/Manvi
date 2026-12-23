package credentials

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// Cutting a stream where SafeCut says, and cleaning the parts, is cleaning the
// whole. The values overlap themselves and each other, and the alphabet is small
// so that they turn up, begin and break off often.
func TestCleaningAtSafeCutsIsCleaningTheWhole(t *testing.T) {
	s := NewScrubber()
	t.Cleanup(s.Close)
	values := []string{"abababab", "ababababcc", "bccabcca", "aaaaaaaa", "ccabcabab"}
	for _, v := range values {
		s.WatchValue(v, "TEST")
	}
	rng := rand.New(rand.NewPCG(1, 2)) // #nosec G404 -- a reproducible test, not a secret
	found := 0
	for range 20000 {
		var b strings.Builder
		for b.Len() < 40 {
			if rng.IntN(4) == 0 {
				b.WriteString(values[rng.IntN(len(values))])
			} else {
				b.WriteByte("abc "[rng.IntN(4)])
			}
		}
		text, pending, got := b.String(), "", ""
		for rest := text; rest != ""; {
			n := min(1+rng.IntN(9), len(rest))
			pending, rest = pending+rest[:n], rest[n:]
			cut := s.SafeCut(pending, len(pending))
			got, pending = got+s.Clean(pending[:cut]), pending[cut:]
		}
		got += s.Clean(pending)
		if want := s.Clean(text); got != want {
			t.Fatalf("%q: in parts %q, whole %q", text, got, want)
		}
		if got != text {
			found++
		}
	}
	if found < 1000 {
		t.Fatalf("only %d texts held a value", found)
	}
}

func TestSafeCut(t *testing.T) {
	s := NewScrubber()
	t.Cleanup(s.Close)
	if got := s.SafeCut("anything", 8); got != 8 {
		t.Errorf("watching nothing: %d", got)
	}
	s.WatchValue("abcd-0123-abcd", "TEST")
	for _, tc := range []struct {
		text        string
		limit, want int
	}{
		{"", 0, 0}, {"plain", 5, 5}, {"x abc", 5, 2}, {"x abcd-0123-abc", 15, 2}, {"x abd", 5, 5},
		{"abcd-0123-abcd", 14, 0}, // its end begins it again
		{"abcd-0123-abcd.", 15, 15}, {"abcd-0123-abcd.", 5, 0}, {"x abc", 1, 1},
	} {
		if got := s.SafeCut(tc.text, tc.limit); got != tc.want {
			t.Errorf("%q, %d: %d, want %d", tc.text, tc.limit, got, tc.want)
		}
	}
	s.values[0].Destroy()
	if got := s.SafeCut("x abc", 5); got != 5 {
		t.Errorf("wiped: %d", got)
	}
	s.markUnarmed(ErrLockedMemory)
	if got := s.SafeCut("x abc", 5); got != 5 {
		t.Errorf("unarmed: %d", got)
	}
}
