package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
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
	if err := checkScheduledWorkspace(sched.WorkDir); err != nil {
		return err
	}
	if err := hostprogram.CheckHost(ctx, sched.WorkDir); err != nil {
		return err
	}
	runReg, plan, err := scheduledRegistry(reg, sched)
	if err != nil {
		return err
	}
	// A terminal can hold the session for as long as its turn or an unanswered
	// approval lasts. Wait for it without a worker slot.
	slot := serve.TurnSlotFrom(ctx)
	unlock, err := lockSessionTurn(ctx, store.Dir(), sched.SessionID, slot.Yield)
	if err != nil {
		return err
	}
	defer unlock()
	if err := slot.Resume(ctx); err != nil {
		return err
	}

	// A store of this turn's own: a Store remembers the generation it last saw
	// per session, so one shared between turns cannot detect that another wrote.
	runStore := session.NewStore(store.Dir())
	defer func() { _ = runStore.Close() }()
	loadedLog, _, err := runStore.Load(sched.SessionID)
	if err != nil {
		var notFound *session.NotFoundError
		if errors.As(err, &notFound) {
			return fmt.Errorf("session %s no longer exists; nothing was run", sched.SessionID)
		}
		return fmt.Errorf("load session %s: %w", sched.SessionID, err)
	}

	viewID := "D-" + sched.ID
	s, err := newSessionStateWithLog(ctx, runReg, viewID, sched.SessionID, loadedLog, approver)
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

	var saveMu sync.Mutex
	var saveErr error
	host := &harnessHost{
		reg:          runReg,
		sessions:     map[string]*tuiSession{viewID: s},
		store:        runStore,
		storeDir:     sessionsDir(),
		sinks:        func(string) ui.Sink { return discardSink },
		initialOpts:  tuiOptions{},
		turnLockHeld: true,
		// Nobody watches this face, so a failed save fails the schedule.
		saveSession: func(st *session.Store, id string, log *session.Log) (session.SaveReport, error) { //nolint:contextcheck // a canceled turn must still be saved, so the save does not take the turn's context
			report, err := st.Save(id, log)
			if err != nil {
				saveMu.Lock()
				saveErr = err
				saveMu.Unlock()
			}
			return report, err
		},
	}
	if plan {
		host.initialOpts.permissionMode = permissionModePlan
	}
	defer host.Flush()

	if notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi serve: waking scheduled session %s (schedule %s)\n", sched.SessionID, sched.ID)
	}
	// Before any request: an unattended turn needs a dollar limit.
	if s.attachment().provider == nil {
		if err := host.attachProvider(ctx, s); err != nil {
			return err
		}
	}
	if err := requireDollarCap(ctx, s.attachment()); err != nil {
		return fmt.Errorf("scheduled wake-up not run: %w", err)
	}
	runErr := host.Submit(ctx, viewID, sched.Prompt)
	host.Flush()
	saveMu.Lock()
	if saveErr != nil {
		runErr = errors.Join(runErr, fmt.Errorf("the turn was not saved to session %s: %w", sched.SessionID, saveErr))
	}
	saveMu.Unlock()
	if runErr != nil && notes != nil {
		_, _ = fmt.Fprintf(notes, "manvi serve: scheduled session %s failed after %s: %v\n", sched.SessionID, time.Now().UTC().Format(time.RFC3339), runErr)
	}
	return runErr
}
