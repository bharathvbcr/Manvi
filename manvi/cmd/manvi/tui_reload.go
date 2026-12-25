package main

import (
	"context"
	"fmt"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// reloadIfAdvanced replaces s's log with the stored one when another process
// added to the session, as a daemon wake-up does. Without it the next turn runs
// on the old history and its save is refused. The caller holds s's turn.
//
// An error means the input must not run: what it did could not be saved.
func (h *harnessHost) reloadIfAdvanced(ctx context.Context, s *tuiSession, sink ui.Sink) error {
	if s.storeID == "" || s.log == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A save still queued is this terminal's own write, not somebody else's.
	h.flushSession(s)
	store := h.sessionStore()
	sinceSeq, advanced, err := store.Advanced(s.storeID)
	if err != nil {
		return fmt.Errorf("cannot tell whether the saved session changed: %w", err)
	}
	if !advanced {
		return nil
	}
	loaded, _, err := store.Load(s.storeID)
	if err != nil {
		return fmt.Errorf("another process changed this session and it cannot be reloaded: %w", err)
	}

	sink.Emit(ui.Event{
		Kind: ui.KindNotice, At: time.Now().UTC(),
		Text: "another process added to this session; reloaded the saved copy. Anything this terminal could not save is not part of it.",
	})
	var added []session.Event
	for _, e := range loaded.Events() {
		if e.Seq > sinceSeq {
			added = append(added, e)
		}
	}
	for _, out := range projectSaved(added) {
		sink.Emit(out)
	}
	replayToolActivations(loaded, s.pipeline)
	attachToolActivationLogger(loaded, s.pipeline)
	attachLeaseLogger(loaded, s.native)
	loaded.Observe(ui.ProjectSink(sink))
	s.log = loaded
	attachLiveUsageObserver(s, func(a tui.Action) {
		if h.runner != nil {
			h.runner.Send(a)
		}
	})
	return nil
}
