package session

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// TestStoreSaveRunsConcurrentlyAcrossDifferentSessions verifies that per-session
// locking lets two different sessions execute disk I/O in writeNew at the same
// time without blocking each other on a shared Store mutex.
func TestStoreSaveRunsConcurrentlyAcrossDifferentSessions(t *testing.T) {
	store := newTestStore(t, t.TempDir())

	bothEntered := make(chan struct{})
	var entered atomic.Int32
	store.writeStep = func(step string) {
		if step != "written" {
			return
		}
		if entered.Add(1) == 2 {
			close(bothEntered)
			return
		}
		select {
		case <-bothEntered:
		case <-time.After(3 * time.Second):
		}
	}

	newLog := func(msg string) *Log {
		t.Helper()
		l := NewLog()
		if _, err := l.Append(UserMessage, MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: msg}}},
		}); err != nil {
			t.Fatal(err)
		}
		return l
	}

	logA := newLog("session A")
	logB := newLog("session B")

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := store.Save("aaaa1111", logA)
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := store.Save("bbbb2222", logB)
		errs <- err
	}()

	select {
	case <-bothEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("two Store.Save calls for different session IDs did not enter writeNew concurrently")
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Save failed: %v", err)
		}
	}

	for id, want := range map[string]string{"aaaa1111": "session A", "bbbb2222": "session B"} {
		loaded, _, err := store.Load(id)
		if err != nil {
			t.Fatalf("Load(%s): %v", id, err)
		}
		msgs, err := loaded.DeriveMessages()
		if err != nil {
			t.Fatalf("DeriveMessages(%s): %v", id, err)
		}
		if len(msgs) != 1 || msgs[0].Content[0].(llm.TextBlock).Text != want {
			t.Fatalf("Load(%s) messages = %+v, want %q", id, msgs, want)
		}
	}
}

// TestStoreSaveConcurrentWithLogAppend verifies there are no data races when a
// background Save runs while a new turn appends events to the same Log.
func TestStoreSaveConcurrentWithLogAppend(t *testing.T) {
	store := newTestStore(t, t.TempDir())
	l := NewLog()
	if _, err := l.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "seed"}}},
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 50 {
			_, _ = l.Append(UserMessage, MessageData{
				Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: fmt.Sprintf("turn %d", i)}}},
			})
		}
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			if _, err := store.Save("cccc3333", l); err != nil {
				t.Errorf("Save during concurrent Append: %v", err)
				return
			}
		}
	}()
	wg.Wait()

	if _, err := store.Save("cccc3333", l); err != nil {
		t.Fatalf("final Save: %v", err)
	}
	loaded, _, err := store.Load("cccc3333")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := len(loaded.Events()), len(l.Events()); got != want {
		t.Fatalf("loaded %d events, want %d", got, want)
	}
}
