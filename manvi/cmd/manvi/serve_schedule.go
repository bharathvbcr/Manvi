package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/serve"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// newDaemonTurnExecutor returns a serve.SessionTurnExecutor that resumes a
// persisted session.Store session inside `manvi serve --listen`, clears stale
// process leases via replayResumedLeases semantics, runs the turn with the
// daemon's fail-closed approver, preserves session.Log provenance and durable
// grant ledger writes, and persists the updated log back to sessions.sqlite.
func newDaemonTurnExecutor(reg *flags.Registry, notes io.Writer, store *session.Store) serve.SessionTurnExecutor {
	return func(ctx context.Context, sched session.Schedule, approver ui.Approver) error {
		return executeScheduledSessionTurn(ctx, reg, notes, store, sched, approver)
	}
}

func executeScheduledSessionTurn(
	ctx context.Context,
	reg *flags.Registry,
	notes io.Writer,
	store *session.Store,
	sched session.Schedule,
	approver ui.Approver,
) error {
	if store == nil {
		return errors.New("daemon scheduled turn: session store is nil")
	}
	var loadedLog *session.Log
	loaded, _, err := store.Load(sched.SessionID) //nolint:contextcheck // session.Store.Load does not accept a context
	if err != nil {
		var notFound *session.NotFoundError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("load session %s: %w", sched.SessionID, err)
		}
		loadedLog = newSessionLog()
	} else {
		loadedLog = loaded
	}

	viewID := "D-" + sched.ID
	s, err := newSessionStateWithLog(reg, viewID, sched.SessionID, loadedLog, approver) //nolint:contextcheck // newSessionStateWithLog does not accept a context
	if err != nil {
		return fmt.Errorf("build session %s: %w", sched.SessionID, err)
	}
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer releaseCancel()
		_ = s.release(releaseCtx)
	}()

	// Enforce replayResumedLeases semantics: a resumed daemon session never
	// inherits a task/process lease from an earlier run.
	discardSink := ui.SinkFunc(func(ui.Event) {})
	held := ""
	if s.native != nil {
		held = s.native.Session().TaskID
	}
	replayResumedLeases(discardSink, s.log.Events(), held)

	host := &harnessHost{
		reg:      reg,
		sessions: map[string]*tuiSession{viewID: s},
		store:    store,
		storeDir: sessionsDir(),
		sinks:    func(string) ui.Sink { return discardSink },
	}
	defer host.Flush()

	if notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi serve: waking scheduled session %s (schedule %s)\n", sched.SessionID, sched.ID)
	}
	runErr := host.Submit(ctx, viewID, sched.Prompt)
	host.Flush()
	if runErr != nil && notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi serve: scheduled session %s failed after %s: %v\n", sched.SessionID, time.Now().UTC().Format(time.RFC3339), runErr)
	}
	return runErr
}
