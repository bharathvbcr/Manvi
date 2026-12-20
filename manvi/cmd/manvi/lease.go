package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

// --- lease ---

// errLeaseConflict is the sentinel returned by `manvi lease acquire` when
// another holder owns the task. The holder line has already been written to
// stdout, so statusFor maps this to exit status 1 without writing a duplicate
// line to stderr.
var errLeaseConflict = errors.New("lease held by another owner")

var leaseAcquireFlags = []clidocs.CLIFlagSpec{
	{
		Name:  "ttl",
		Value: "DURATION",
	},
}

func lease(ctx context.Context, out io.Writer, args []string) error {
	if len(args) == 0 {
		return errors.New("lease needs a subcommand: list, acquire, release")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := storeClient()
	defer client.Close()
	leaseCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	switch args[0] {
	case "list":
		leases, err := client.ActiveLeases(leaseCtx)
		if err != nil {
			return err
		}
		if len(leases) == 0 {
			_, _ = fmt.Fprintln(out, "no active leases")
			return nil
		}
		for _, l := range leases {
			_, _ = fmt.Fprintf(out, "%-14s %-16s expires %s\n", l.TaskID, l.Owner, l.ExpiresAt)
		}
		return nil

	case "acquire":
		usageErr := errors.New("usage: manvi lease acquire TASK OWNER [--ttl 15m]")
		parsed, positional, err := parseInterleavedFlags(args[1:], leaseAcquireFlags)
		if err != nil {
			return fmt.Errorf("%w\n%s", err, usageErr)
		}
		if len(positional) != 2 {
			return usageErr
		}
		ttl := 15 * time.Minute
		if rawTTL, ok := parsed["ttl"]; ok {
			parsedTTL, err := time.ParseDuration(rawTTL)
			if err != nil {
				return fmt.Errorf("--ttl %q: %w", rawTTL, err)
			}
			ttl = parsedTTL
		}
		l, err := client.Acquire(leaseCtx, store.AcquireRequest{
			TaskID: positional[0], Owner: positional[1], TTL: ttl,
		})
		var conflict *store.Conflict
		if errors.As(err, &conflict) {
			// Contention is routable information, not a crash.
			_, _ = fmt.Fprintf(out, "held by %s — take another task (%s)\n", conflict.Holder, conflict.Code())
			return errLeaseConflict
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "acquired %s\ntoken %s\nexpires %s\n", l.TaskID, l.Token, l.ExpiresAt)
		return nil

	case "release":
		if len(args) < 3 {
			return errors.New("usage: manvi lease release TASK TOKEN")
		}
		released, err := client.Release(leaseCtx, args[1], args[2])
		if err != nil {
			return err
		}
		if !released {
			_, _ = fmt.Fprintln(out, "nothing to release")
			return nil
		}
		_, _ = fmt.Fprintln(out, "released")
		return nil
	}
	return fmt.Errorf("unknown lease subcommand %q", args[0])
}
