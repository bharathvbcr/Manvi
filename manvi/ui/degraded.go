package ui

import "slices"

const (
	// UnrunLabel introduces the degraded entries that name a check that did
	// not run, or that this build knows nothing better about.
	UnrunLabel = "checks that did not run"
	// NotCleanLabel introduces the ones that name something that did happen.
	NotCleanLabel = "not a clean result"
)

// outcomeNotes are the degraded entries the end-of-turn summary writes for
// something that happened, as opposed to a check that could not. They are exact
// strings and not patterns: an entry this list does not know stays an unrun
// check, which is the reading that cannot hide one.
var outcomeNotes = map[string]bool{
	"end-of-turn check failed":                              true,
	"the end-of-turn check was never satisfied":             true,
	"turn ended with no answer":                             true,
	"answer truncated by the output cap":                    true,
	"turn truncated by the step ceiling":                    true,
	"history exceeded the context budget":                   true,
	"turn ended in a refusal":                               true,
	"provider-hosted tool turn paused and was not finished": true,
	"unrecognised stop reason":                              true,
	"repeated malformed tool calls exhausted retries":       true,
	"tool calls arrived malformed":                          true,
	"tool calls recovered from text":                        true,
	"declared reasoning prefill contradicted by the server": true,
	"reasoning tag corrected":                               true,
	"tool call arguments repaired":                          true,
	"duplicate tool call ids refused":                       true,
	"unrecognised block types dropped":                      true,
}

// SplitDegraded separates the checks that did not run from the notes about what
// did happen, keeping the order of each. Every entry is in exactly one of the
// two, so a face that draws both draws them all.
func SplitDegraded(items []string) (unrun, outcomes []string) {
	if !slices.ContainsFunc(items, func(s string) bool { return outcomeNotes[s] }) {
		return items, nil
	}
	for _, s := range items {
		if outcomeNotes[s] {
			outcomes = append(outcomes, s)
		} else {
			unrun = append(unrun, s)
		}
	}
	return unrun, outcomes
}
