package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// --- watch ---

func parseWatchArgs(args []string) (bool, error) {
	parsed, err := parseStrictArgs("watch", args, []string{"--json"}, nil)
	if err != nil {
		return false, err
	}
	if len(parsed.positional) > 0 {
		return false, unexpectedArgError("watch", parsed.positional[0])
	}
	return parsed.bools["--json"], nil
}

// watch renders the harness event stream.
//
// It is here to make the structural point executable rather than only
// documented: the terminal is not a privileged consumer. The same events drive
// the JSON face, so anything visible here is visible to a CI job or an editor
// without a second code path to keep in step.
func watch(out io.Writer, reg *flags.Registry, args []string) (err error) {
	asJSON, err := parseWatchArgs(args)
	if err != nil {
		return err
	}

	scrubber := newArmedScrubber(nil)

	var sink ui.Sink
	if asJSON {
		sink = ui.NewJSONSink(out, scrubber)
	} else {
		sink = ui.NewRenderer(out, scrubber)
	}
	// Every return below reports on what the store said, and every one of those
	// reports leaves through this sink. A line that did not make it out makes
	// the report incomplete, and stdout is where the report went, so the fact
	// has to come back as the status. Deferred rather than repeated at each of
	// the five returns, because a path that forgets it exits 0 on a short
	// answer — which is the failure being closed here, rebuilt one level up.
	defer func() { err = outputStatus(err, os.Stderr, scrubber.Clean, faceFailure(sink)) }()

	posture, _, err := reg.String(flags.HarnessPosture)
	if err != nil {
		return err
	}
	model, _, err := reg.String(flags.LLMDefaultProvider)
	if err != nil {
		return err
	}
	sink.Emit(ui.Event{Kind: ui.KindSessionStart, At: time.Now().UTC(), Posture: posture, Model: model})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second) //nolint:gocritic // CLI watch entry point originates its own bounded poll context
	defer cancel()
	client := storeClient()
	defer client.Close()
	if err := client.Available(ctx); err != nil {
		sink.Emit(ui.Event{Kind: ui.KindError, At: time.Now().UTC(),
			Text: fmt.Sprintf("store unreachable: %v", err)})
		sink.Emit(ui.Event{Kind: ui.KindNotice, At: time.Now().UTC(),
			Text: "lease checks cannot run; writes that need one will be refused"})
		return nil
	}
	leases, err := client.ActiveLeases(ctx)
	if err != nil {
		return err
	}
	if len(leases) == 0 {
		sink.Emit(ui.Event{Kind: ui.KindNotice, At: time.Now().UTC(), Text: "no active leases"})
	}
	for _, lease := range leases {
		sink.Emit(ui.Event{
			Kind: ui.KindLease, At: time.Now().UTC(), TaskID: lease.TaskID,
			Text: fmt.Sprintf("%s held by %s until %s", lease.TaskID, lease.Owner, lease.ExpiresAt),
		})
	}

	// The store requires the gate mode. This report has no separate verification
	// snapshot, so it asks for enforce rather than the permissive list.
	ready, unreadable, err := client.ReadyReport(ctx, store.ReadyEnforce)
	if err != nil {
		return err
	}
	for _, lease := range unreadable {
		// Named, not counted away: the task is missing from the ready list
		// because its lease cannot be judged, and nothing else says so.
		sink.Emit(ui.Event{
			Kind: ui.KindError, At: time.Now().UTC(), TaskID: lease.TaskID,
			Text: fmt.Sprintf("%s: lease %s has an unreadable expiry; the task is withheld until it is acquired with force", lease.TaskID, lease.LeaseID),
		})
	}
	sink.Emit(ui.Event{Kind: ui.KindReport, At: time.Now().UTC(),
		Text: fmt.Sprintf("%d task(s) ready, %d lease(s) active", len(ready), len(leases))})
	return nil
}
