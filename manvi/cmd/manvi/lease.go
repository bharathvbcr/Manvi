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

func leaseAcquireUsageFor(from surface) string {
	return "usage: " + commandInvocation("lease", from) + " acquire TASK OWNER [--ttl 15m]"
}

func parseLeaseArgs(args []string) (leaseOptions, error) {
	return parseLeaseArgsForSurface(args, surfaceShell)
}

func parseLeaseArgsForSurface(args []string, from surface) (leaseOptions, error) {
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
		return leaseOptions{}, unknownOptionErrorForSurface("lease", sub, from)
	}

	switch sub {
	case "list":
		if err := requireNoArgsForSurface("lease", rest, from); err != nil {
			return leaseOptions{}, err
		}
		return leaseOptions{sub: "list"}, nil

	case "acquire":
		acquireUsage := leaseAcquireUsageFor(from)
		values, positional, err := parseInterleavedFlags(rest, leaseAcquireFlags)
		if err != nil {
			return leaseOptions{}, fmt.Errorf("%w %s\n%s", err, helpPointer("lease", from), acquireUsage)
		}
		if len(positional) < 2 {
			return leaseOptions{}, errors.New(acquireUsage)
		}
		if len(positional) > 2 {
			return leaseOptions{}, fmt.Errorf("%w\n%s", unexpectedArgErrorForSurface("lease", positional[2], from), acquireUsage)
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
		parsed, err := parseStrictArgsForSurface("lease", rest, nil, nil, from)
		if err != nil {
			return leaseOptions{}, err
		}
		if len(parsed.positional) < 2 {
			return leaseOptions{}, fmt.Errorf("usage: %s release TASK TOKEN", commandInvocation("lease", from))
		}
		if len(parsed.positional) > 2 {
			return leaseOptions{}, unexpectedArgErrorForSurface("lease", parsed.positional[2], from)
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
	return leaseForSurface(ctx, out, args, surfaceShell)
}

func leaseForSurface(ctx context.Context, out io.Writer, args []string, from surface) error {
	opts, err := parseLeaseArgsForSurface(args, from)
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
