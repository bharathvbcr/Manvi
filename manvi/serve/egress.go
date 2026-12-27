package serve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
)

// ErrEgressRedaction marks a model request held back because its text could not
// be redacted first. The message that wraps it says why.
var ErrEgressRedaction = errors.New("the text could not be redacted, so nothing more was sent to the model")

// Why a request was held back, each said only when it is the cause.
const (
	egressMissing = "a model that is not on this machine is sent text only through dcredact, the program that removes credentials from it, " +
		"and it was not found: install it with the analysis suite in Waylode's setup, or set MANVI_REDACT_BINARY to it"
	egressRefused  = "dcredact was found or named but cannot be used"
	egressUnarmed  = "Manvi's scrubber for its own credentials is not ready, so nothing could be checked; restart Manvi"
	egressTooLarge = "one piece of the text is over dcredact's 1 MiB limit"
	egressSlow     = "redaction did not finish in time"
	egressBroken   = "dcredact was run and did not give a usable answer"
)

// ModelEgress is what redacts a model request before it leaves this machine.
// The zero value finds dcredact as work.review.pr does and requires it.
type ModelEgress struct {
	// Program is what the host made of MANVI_REDACT_BINARY and of the search
	// at start. The zero value looks for dcredact at the time of the request.
	Program hostprogram.Component
	// RedactScrubber replaces the lookup, as PRReviewDeps.RedactScrubber does.
	RedactScrubber *dcredact.Scrubber
	// Credentials removes this process's own credentials; Rearm refreshes it.
	Credentials redact.CredentialCleaner
	Rearm       func()
	// Writable is the host's rule for a place a checked-out tree could have
	// written. A dcredact found, not named, is not run from one.
	Writable func(path string) bool
}

// Guard returns the provider a request may be sent through. A model server
// proven to be on loopback is returned as it is. Any other is wrapped so every
// request is redacted, and when dcredact cannot be found or does not run, the
// error says so and there is no provider to send through. root is the
// repository the request's text comes from, or empty; a dcredact inside it is
// refused. Nothing is remembered, so installing dcredact takes effect on the
// next call.
func (e ModelEgress) Guard(ctx context.Context, root string, provider llm.Provider) (llm.Provider, error) {
	class, refusal := prReviewEndpointClass(provider)
	if refusal != nil {
		// Not one of the three classes a review knows, so not proven local.
		class = "remote"
	}
	if class == PRReviewEndpointLoopback {
		return provider, nil
	}
	scrubber, err := e.resolve(ctx, root, class)
	if err != nil {
		why := egressRefused
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			why = egressMissing
		}
		return nil, fmt.Errorf("%w: %s (%w)", ErrEgressRedaction, why, err)
	}
	guarded := &redact.Provider{Inner: provider, DCRedact: scrubber, Credentials: e.Credentials, RearmCredentials: e.Rearm, LookBehindEscapes: true}
	if _, err := guarded.ScrubText(ctx, ""); err != nil {
		return nil, ExplainEgress(err)
	}
	return guarded, nil
}

// resolve is the dcredact this host may run for text from root. One a person
// named is taken as named, off included. One found by searching is judged: it
// is not run from inside the repository, and one refused when Manvi started is
// not looked for again.
func (e ModelEgress) resolve(ctx context.Context, root, class string) (*dcredact.Scrubber, error) {
	program := e.Program
	switch {
	case program.Refused != "":
		return nil, errors.New(program.Refused)
	case program.Rejected:
		return nil, errors.New("the dcredact found when Manvi started was not taken, so no other is looked for")
	}
	binary := program.Path
	if !program.Chosen && binary != "" && root != "" {
		found, err := program.For(ctx, root)
		if err != nil {
			return nil, err
		}
		binary = found
	}
	scrubber, err := resolveEgressScrubber(egressScrubberRequest{
		root: root, endpoint: class, purpose: "model",
		scrubber: e.RedactScrubber, binary: binary, requireBinary: true,
	})
	if err != nil || program.Chosen || root != "" || scrubber.Client == nil || e.Writable == nil {
		return scrubber, err
	}
	// With no repository to judge it by, the host's own rule is applied.
	if e.Writable(scrubber.Client.Binary) {
		return nil, errors.New("the dcredact found is inside the project Manvi was started in; name it with MANVI_REDACT_BINARY if it is meant")
	}
	return scrubber, nil
}

// RedactionNote tells a critic that what it reads may have been redacted.
const RedactionNote = "Parts of what you read may have been replaced by a redaction marker before reaching you. " +
	"A marker stands for text that is in the repository and is not a fault in the work.\n\n"

// ExplainEgress marks a redaction failure as ErrEgressRedaction and says which
// failure it was. Any other error, and a cancellation, is returned unchanged.
func ExplainEgress(err error) error {
	var why string
	switch {
	case errors.Is(err, ErrEgressRedaction), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, redact.ErrCredentialScrubberUnarmed):
		why = egressUnarmed
	case !errors.Is(err, redact.ErrRedactionFailed):
		return err
	case errors.Is(err, redact.ErrTextTooLarge):
		why = egressTooLarge
	case errors.Is(err, context.DeadlineExceeded):
		why = egressSlow
	default:
		why = egressBroken
	}
	return fmt.Errorf("%w: %s (%w)", ErrEgressRedaction, why, err)
}

// DiffTruncated follows a diff the critic was given only the start of.
const DiffTruncated = "\n[diff truncated]"

// CutPartialDiffLine drops the part of a line a truncated diff ends in, so a
// value split by the bound is not sent as a fragment the redaction would not
// recognise. It applies where the prompt is redacted; any other prompt is
// returned unchanged.
func CutPartialDiffLine(prompt string) string {
	body, truncated := strings.CutSuffix(strings.TrimRight(prompt, "\n"), DiffTruncated)
	if !truncated || strings.HasSuffix(body, "\n") {
		return prompt
	}
	return body[:strings.LastIndexByte(body, '\n')+1] + DiffTruncated
}

// egressScrubberRequest is what one resolution of the redaction program needs.
type egressScrubberRequest struct {
	root, endpoint, purpose string
	scrubber                *dcredact.Scrubber
	binary                  string
	requireBinary           bool
}

// resolveEgressScrubber is the one answer to which scrubber an egress uses.
func resolveEgressScrubber(r egressScrubberRequest) (*dcredact.Scrubber, error) {
	if r.scrubber != nil {
		if r.scrubber.Client != nil && strings.TrimSpace(r.scrubber.Client.Binary) != "" {
			if _, err := dcredact.ResolveOutside(r.root, strings.TrimSpace(r.scrubber.Client.Binary)); err != nil {
				return nil, hostprogram.Neutral(dcredact.ComponentID, r.root, err)
			}
		} else if r.requireBinary {
			return nil, fmt.Errorf("dcredact binary required for non-local %s egress (%s): %w", r.purpose, r.endpoint, exec.ErrNotFound)
		}
		return r.scrubber, nil
	}

	scrubber, err := dcredact.ResolveStrict(dcredact.StrictOptions{
		Root:               r.root,
		ExplicitPath:       strings.TrimSpace(r.binary),
		AllowLocalFallback: !r.requireBinary,
	})
	if err != nil {
		return nil, fmt.Errorf("dcredact binary required for %s egress (%s): %w", r.purpose, r.endpoint, hostprogram.Neutral(dcredact.ComponentID, r.root, err))
	}
	return scrubber, nil
}
