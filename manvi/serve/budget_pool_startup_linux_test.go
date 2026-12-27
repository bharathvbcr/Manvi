package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// slowStartingStore is the real dcstore behind a delay at every start.
func slowStartingStore(t *testing.T, delay time.Duration) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "dcstore")
	body := fmt.Sprintf("#!/bin/sh\nsleep %.1f\nexec '%s' \"$@\"\n", delay.Seconds(), testsupport.DCStore(t))
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // the stand-in store has to be executable
		t.Fatal(err)
	}
	return script
}

func noManagedSession(context.Context, codingagent.Options) (ManagedSession, error) {
	return nil, errors.New("this test starts no session")
}

// A store that starts more slowly than the shared client allows one call still
// restores the pool: serve must not end because the first start was slow.
func TestManagedRunnerOutwaitsASlowStoreStart(t *testing.T) {
	db := filepath.Join(t.TempDir(), "profile.sqlite")
	const clientBound, start = 500 * time.Millisecond, 1500 * time.Millisecond
	client := store.New(slowStartingStore(t, start), db)
	client.Timeout = clientBound
	t.Cleanup(client.Close)

	if _, _, err := client.EvidenceList(t.Context(), BudgetPoolEvidenceTaskID); err == nil {
		t.Fatal("the store answered inside the shared client's bound, so this test shows nothing")
	}
	managed, err := NewManagedRunner(t.Context(), client, noManagedSession, error.Error)
	if err != nil {
		t.Fatalf("a slow store start ended the runner: %v", err)
	}
	t.Cleanup(func() { _ = managed.Close() })
	if client.Timeout != clientBound {
		t.Errorf("the shared client's bound is now %s, want %s left alone", client.Timeout, clientBound)
	}
	if managed.pool.store != budgetEvidenceStore(client) {
		t.Error("the pool does not write through the shared client")
	}
}

// Asking serve to stop ends the start-up read instead of waiting out its bound.
func TestManagedRunnerStartEndsWithItsContext(t *testing.T) {
	client := store.New(slowStartingStore(t, 20*time.Second), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	began := time.Now()
	if _, err := NewManagedRunner(ctx, client, noManagedSession, error.Error); err == nil {
		t.Fatal("the runner started although its context had ended")
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("stopping took %s", took)
	}
}
