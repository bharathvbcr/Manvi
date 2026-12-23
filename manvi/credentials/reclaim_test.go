package credentials

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/awnumar/memguard"
)

// waitFreed collects until buf has been destroyed.
func waitFreed(t *testing.T, buf *memguard.LockedBuffer) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); buf.IsAlive(); {
		if time.Now().After(deadline) {
			t.Fatal("the scrubber is unreachable and its page is still locked")
		}
		runtime.GC()
		time.Sleep(time.Millisecond)
	}
}

// A scrubber dropped without Close gives its locked pages back, and one still in
// use keeps them.
func TestADroppedScrubberReleasesItsLockedPages(t *testing.T) {
	const value = "sk-reclaim-0123456789"
	watched := func() *memguard.LockedBuffer {
		s := NewScrubber()
		s.Watch(NewSecret(value, "test"))
		if got := s.Clean("a " + value + " b"); strings.Contains(got, value) {
			t.Fatalf("not scrubbed: %q", got)
		}
		return s.values[0].locked
	}

	held := NewScrubber()
	held.Watch(NewSecret(value, "test"))
	waitFreed(t, watched())
	if got := held.Clean("a " + value + " b"); got != "a "+Redacted+" b" {
		t.Fatalf("collecting another scrubber changed this one: %q", got)
	}
}

// Running out of locked memory collects unreachable secrets before refusing, and
// still refuses when that frees nothing.
func TestRunningOutOfLockedMemoryReclaimsBeforeRefusing(t *testing.T) {
	saved := lockedMemoryProbe
	t.Cleanup(func() { lockedMemoryProbe = saved })
	exhausted := errors.New("mlock: cannot allocate memory")

	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	lockedMemoryProbe = func(pages int) error {
		var now runtime.MemStats
		runtime.ReadMemStats(&now)
		if now.NumForcedGC == before.NumForcedGC {
			return exhausted
		}
		return saved(pages)
	}
	if _, err := seal("sk-reclaim-0123456789", "test"); err != nil {
		t.Fatalf("refused although a collection freed locked memory: %v", err)
	}

	calls := 0
	lockedMemoryProbe = func(int) error { calls++; return exhausted }
	if _, err := seal("sk-reclaim-0123456789", "test"); !errors.Is(err, ErrLockedMemory) {
		t.Fatalf("err = %v, want ErrLockedMemory", err)
	}
	if calls != reclaimAttempts+1 {
		t.Fatalf("probed %d times, want %d", calls, reclaimAttempts+1)
	}
}
