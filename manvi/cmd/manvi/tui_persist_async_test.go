package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/session/sessiontest"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func appendUserText(t *testing.T, log *session.Log, text string) {
	t.Helper()
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: text}},
		},
	}); err != nil {
		t.Fatalf("append %q: %v", text, err)
	}
}

// TestTUIPersistCoalescesRapidTurns verifies that multiple rapid persist calls
// on the same tuiSession coalesce into at most two Store.Save calls and always
// persist the final log state.
func TestTUIPersistCoalescesRapidTurns(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var saveCount atomic.Int32

	h := &harnessHost{
		saveSession: func(store *session.Store, storeID string, log *session.Log) (session.SaveReport, error) {
			n := saveCount.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
			}
			return store.Save(storeID, log)
		},
	}
	t.Cleanup(func() { _ = h.closeSessionStore() })

	log := session.NewLog()
	s := &tuiSession{id: "S1", storeID: "aa11bb22", log: log}

	appendUserText(t, log, "turn 1")
	if err := h.persist(s); err != nil {
		t.Fatalf("persist turn 1: %v", err)
	}

	// Wait until the first save is actively in flight so subsequent calls arrive
	// while it is running and must coalesce into a single follow-up save.
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first background save did not start")
	}

	for i := 2; i <= 6; i++ {
		appendUserText(t, log, fmt.Sprintf("turn %d", i))
		if err := h.persist(s); err != nil {
			t.Fatalf("persist turn %d: %v", i, err)
		}
	}

	close(releaseFirst)
	h.Flush()

	if got := saveCount.Load(); got > 2 {
		t.Fatalf("Store.Save called %d times for 6 rapid persists, want at most 2", got)
	}
	if got := saveCount.Load(); got < 1 {
		t.Fatalf("Store.Save called %d times, want at least 1", got)
	}

	loaded, _, err := sessiontest.NewStore(t, sessionsDir()).Load("aa11bb22")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := len(loaded.Events()), len(log.Events()); got != want {
		t.Fatalf("persisted %d events, want %d (final log state)", got, want)
	}
}

// TestTUIPersistFlushBlocksAndSurfacesBackgroundErrors verifies that Flush
// blocks until all queued saves finish and that background Store.Save errors
// (such as ConflictError or TooLargeError) surface as ui.KindNotice events on
// the session sink.
func TestTUIPersistFlushBlocksAndSurfacesBackgroundErrors(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	saveStarted := make(chan struct{})
	releaseSave := make(chan struct{})
	wantErr := &session.TooLargeError{ID: "cc33dd44", Size: 99999999, Limit: 67108864}

	sink := &capturingSink{}
	h := &harnessHost{
		sinks: func(string) ui.Sink { return sink },
		saveSession: func(store *session.Store, storeID string, log *session.Log) (session.SaveReport, error) {
			close(saveStarted)
			<-releaseSave
			return session.SaveReport{}, wantErr
		},
	}
	t.Cleanup(func() { _ = h.closeSessionStore() })

	log := session.NewLog()
	appendUserText(t, log, "oversize turn")
	s := &tuiSession{id: "S1", storeID: "cc33dd44", log: log}

	if err := h.persist(s); err != nil {
		t.Fatalf("persist: %v", err)
	}
	select {
	case <-saveStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("background save did not start")
	}

	flushDone := make(chan struct{})
	go func() {
		h.Flush()
		close(flushDone)
	}()

	select {
	case <-flushDone:
		t.Fatal("Flush returned while background save was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseSave)

	select {
	case <-flushDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Flush did not return after background save completed")
	}

	sink.mu.Lock()
	events := append([]ui.Event(nil), sink.events...)
	sink.mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("got %d sink events, want 1: %+v", len(events), events)
	}
	if events[0].Kind != ui.KindNotice {
		t.Fatalf("event kind = %q, want %q", events[0].Kind, ui.KindNotice)
	}
	if !strings.Contains(events[0].Text, wantErr.Error()) {
		t.Fatalf("notice text = %q, want it to contain %q", events[0].Text, wantErr.Error())
	}
}

// TestTUIPersistDifferentSessionsRunConcurrently verifies that background saves
// for two different TUI sessions execute in parallel without blocking each other.
func TestTUIPersistDifferentSessionsRunConcurrently(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	bothInFlight := make(chan struct{})
	var inFlight atomic.Int32

	h := &harnessHost{
		saveSession: func(store *session.Store, storeID string, log *session.Log) (session.SaveReport, error) {
			if inFlight.Add(1) == 2 {
				close(bothInFlight)
			} else {
				select {
				case <-bothInFlight:
				case <-time.After(3 * time.Second):
				}
			}
			return store.Save(storeID, log)
		},
	}
	t.Cleanup(func() { _ = h.closeSessionStore() })

	log1 := session.NewLog()
	appendUserText(t, log1, "tab 1")
	s1 := &tuiSession{id: "S1", storeID: "1111aaaa", log: log1}

	log2 := session.NewLog()
	appendUserText(t, log2, "tab 2")
	s2 := &tuiSession{id: "S2", storeID: "2222bbbb", log: log2}

	if err := h.persist(s1); err != nil {
		t.Fatalf("persist s1: %v", err)
	}
	if err := h.persist(s2); err != nil {
		t.Fatalf("persist s2: %v", err)
	}

	select {
	case <-bothInFlight:
	case <-time.After(3 * time.Second):
		t.Fatal("background saves for two different TUI sessions did not run concurrently")
	}

	h.Flush()

	store := sessiontest.NewStore(t, sessionsDir())
	for _, id := range []string{"1111aaaa", "2222bbbb"} {
		loaded, _, err := store.Load(id)
		if err != nil {
			t.Fatalf("Load(%s): %v", id, err)
		}
		if len(loaded.Events()) != 1 {
			t.Fatalf("Load(%s) events = %d, want 1", id, len(loaded.Events()))
		}
	}
}

// TestTUIPersistConcurrentWithLogAppendNoRace exercises concurrent Log.Append
// on a new turn while a background save is executing for the same session.
func TestTUIPersistConcurrentWithLogAppendNoRace(t *testing.T) {
	t.Setenv("MANVI_STATE_DIR", t.TempDir())

	h := &harnessHost{}
	t.Cleanup(func() { _ = h.closeSessionStore() })
	log := session.NewLog()
	s := &tuiSession{id: "S1", storeID: "ee55ff66", log: log}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 25 {
			appendUserText(t, log, fmt.Sprintf("turn %d", i))
			if err := h.persist(s); err != nil {
				t.Errorf("persist %d: %v", i, err)
				return
			}
		}
	}()
	wg.Wait()
	h.Flush()

	loaded, _, err := sessiontest.NewStore(t, sessionsDir()).Load("ee55ff66")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, want := len(loaded.Events()), len(log.Events()); got != want {
		t.Fatalf("loaded %d events, want %d", got, want)
	}
}

type panickingProvider struct{}

func (panickingProvider) Name() string { return "panic-test" }
func (panickingProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:        "panic-test",
		Model:           model,
		ContextWindow:   128000,
		MaxOutputTokens: 16384,
		SupportsTools:   true,
	}, true
}
func (panickingProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	panic("boom during turn")
}

// TestTUISubmitPanicRecoveryFlushesQueuedSave verifies that a panic inside
// Submit enqueues and synchronously flushes the session log before propagating
// the panic.
func TestTUISubmitPanicRecoveryFlushesQueuedSave(t *testing.T) {
	t.Chdir(e2eRepo(t))
	t.Setenv("MANVI_STATE_DIR", t.TempDir())
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")

	reg := registryWith(t, nil)
	native, pipeline, err := nativeToolsWith(context.Background(), reg, nil)
	if err != nil {
		t.Fatalf("nativeToolsWith: %v", err)
	}
	p := panickingProvider{}
	models := llm.NewRegistry()
	if err := models.Register(p); err != nil {
		t.Fatal(err)
	}

	s := &tuiSession{
		id: "S1", storeID: "deadbeef12345678",
		log:      newSessionLog(),
		native:   native,
		pipeline: pipeline,
		subMeter: &subAgentMeter{},
		provider: p, registry: models, model: "m",
	}
	h := &harnessHost{
		reg:      reg,
		sessions: map[string]*tuiSession{"S1": s},
		saveSession: func(store *session.Store, storeID string, log *session.Log) (session.SaveReport, error) {
			time.Sleep(30 * time.Millisecond)
			return store.Save(storeID, log)
		},
	}
	t.Cleanup(func() { _ = h.closeSessionStore() })

	var (
		recovered any
		submitErr error
	)
	func() {
		defer func() {
			recovered = recover()
		}()
		submitErr = h.Submit(context.Background(), "S1", "trigger panic")
	}()

	if recovered != "boom during turn" {
		t.Fatalf("recovered = %v (submitErr = %v), want %q", recovered, submitErr, "boom during turn")
	}

	// Immediately after the panic unwinds (without calling h.Flush again), the
	// log must already be durable on disk.
	loaded, _, err := sessiontest.NewStore(t, sessionsDir()).Load("deadbeef12345678")
	if err != nil {
		t.Fatalf("session was not flushed before panic propagated: %v", err)
	}
	if len(loaded.Events()) == 0 {
		t.Fatal("flushed session had no events")
	}
}

// TestTUIPersistErrorFormatMatchesSubmit ensures synchronous and asynchronous
// persist errors produce the same visible notice format.
func TestTUIPersistErrorFormatMatchesSubmit(t *testing.T) {
	sink := &capturingSink{}
	h := &harnessHost{
		sinks: func(string) ui.Sink { return sink },
	}
	t.Cleanup(func() { _ = h.closeSessionStore() })
	h.reportPersistError("S1", errors.New("disk full"))
	if len(sink.events) != 1 || sink.events[0].Kind != ui.KindNotice || sink.events[0].Text != "this session is not being saved: disk full" {
		t.Fatalf("events = %+v, want KindNotice with exact message", sink.events)
	}
}
