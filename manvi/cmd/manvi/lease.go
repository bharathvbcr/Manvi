package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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

// leaseAcquireFlags are the flags `manvi lease acquire` accepts. Acquire is
// parsed by parseInterleavedFlags, the same clidocs-driven parser `check` and
// `allow` use, so all three name an unknown flag and a missing value alike.
var leaseAcquireFlags = []clidocs.CLIFlagSpec{
	{
		Name:  "ttl",
		Value: "DURATION",
	},
}

const leaseAcquireUsage = "usage: manvi lease acquire TASK OWNER [--ttl 15m]"

type leaseOptions struct {
	sub    string
	taskID string
	owner  string
	token  string
	ttl    time.Duration
}

func parseLeaseArgs(args []string) (leaseOptions, error) {
	if len(args) == 0 {
		return leaseOptions{}, errors.New("lease needs a subcommand: list, acquire, release")
	}
	sub := args[0]
	rest := args[1:]
	if sub == "--" {
		if len(rest) == 0 {
			return leaseOptions{}, errors.New("lease needs a subcommand: list, acquire, release")
		}
		sub = rest[0]
		rest = rest[1:]
	} else if strings.HasPrefix(sub, "-") && sub != "-" {
		return leaseOptions{}, unknownOptionError("lease", sub)
	}

	switch sub {
	case "list":
		if err := requireNoArgs("lease", rest); err != nil {
			return leaseOptions{}, err
		}
		return leaseOptions{sub: "list"}, nil

	case "acquire":
		values, positional, err := parseInterleavedFlags(rest, leaseAcquireFlags)
		if err != nil {
			return leaseOptions{}, fmt.Errorf("%w (see: manvi lease --help)\n%s", err, leaseAcquireUsage)
		}
		if len(positional) < 2 {
			return leaseOptions{}, errors.New(leaseAcquireUsage)
		}
		if len(positional) > 2 {
			return leaseOptions{}, fmt.Errorf("%w\n%s", unexpectedArgError("lease", positional[2]), leaseAcquireUsage)
		}
		ttl := 15 * time.Minute
		if rawTTL, ok := values["ttl"]; ok {
			parsedTTL, err := time.ParseDuration(rawTTL)
			if err != nil {
				return leaseOptions{}, fmt.Errorf("--ttl %q: %w", rawTTL, err)
			}
			ttl = parsedTTL
		}
		return leaseOptions{
			sub:    "acquire",
			taskID: positional[0],
			owner:  positional[1],
			ttl:    ttl,
		}, nil

	case "release":
		parsed, err := parseStrictArgs("lease", rest, nil, nil)
		if err != nil {
			return leaseOptions{}, err
		}
		if len(parsed.positional) < 2 {
			return leaseOptions{}, errors.New("usage: manvi lease release TASK TOKEN")
		}
		if len(parsed.positional) > 2 {
			return leaseOptions{}, unexpectedArgError("lease", parsed.positional[2])
		}
		return leaseOptions{
			sub:    "release",
			taskID: parsed.positional[0],
			token:  parsed.positional[1],
		}, nil
	}
	return leaseOptions{}, fmt.Errorf("unknown lease subcommand %q", sub)
}

func lease(ctx context.Context, out io.Writer, args []string) error {
	opts, err := parseLeaseArgs(args)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := storeClient(ctx)
	defer client.Close()
	leaseCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	switch opts.sub {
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
		l, err := client.Acquire(leaseCtx, store.AcquireRequest{
			TaskID: opts.taskID, Owner: opts.owner, TTL: opts.ttl,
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
		released, err := client.Release(leaseCtx, opts.taskID, opts.token)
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
	return fmt.Errorf("unknown lease subcommand %q", opts.sub)
}
