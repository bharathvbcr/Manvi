package main

import (
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// newSessionLog builds a session log with the credential backstop already
// armed.
//
// It exists so that the session package's raw constructor is called exactly
// once in this package.
// The log is two boundaries at once — what session.Store writes to disk, and
// what DeriveMessages projects into the next request — so a log built without
// the backstop is a log that can put a credential in a file and then send it to
// a provider on the following turn. There were three construction sites, which
// is three chances to forget; a helper is one.
//
// TestSessionLogsAreArmedAtOneSite is what keeps that true rather than merely
// intended: it reads this package's own source and fails if the raw
// constructor is called anywhere else.
func newSessionLog() *session.Log {
	log := session.NewLog()
	resolver := credentials.NewResolver()
	log.SetScrubber(armedClean(newArmedScrubber(resolver), resolver))
	return log
}

// newGuardedSessionLog is newSessionLog for a child behind a childGuard, which
// is the egress rule for that child: it redacts credential patterns for a
// model off this machine and sends one on it the text as it is. The log is
// what the next request is built from, so scrubbing patterns here as well would
// take them from the local model too, unannounced. The credentials this
// process holds are still removed from it, whatever the model.
func newGuardedSessionLog() *session.Log {
	log := newSessionLog()
	resolver := credentials.NewResolver()
	scrubber := newArmedScrubber(resolver)
	log.SetScrubber(func(text string) string {
		armScrubber(scrubber, resolver)
		return scrubber.Clean(text)
	})
	return log
}
