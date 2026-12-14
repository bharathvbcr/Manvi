// anthropic-account launches a command with one Anthropic organisation's API
// key in its environment.
//
// Prepaid credit lives in a Console organisation and cannot be pooled, so a
// machine with two funded organisations has two keys and must pick one per
// run. Every host that starts Manvi used to make that pick itself — a shell
// function, Blitztree, Vani — each reading one unnamed Keychain item and, in
// two of them, a workspace id that belonged to the other organisation. This is
// the one place the pick is made:
//
//	anthropic-account exec [--account NAME] [--repo DIR] [--no-fallback] [--credential-fd] [--keep-base-url] -- CMD [ARG...]
//	anthropic-account which [--account NAME] [--repo DIR] [--json]
//	anthropic-account list [--json]
//	anthropic-account doctor
//	anthropic-account version
//
// This binary is a thin entry point: the commands live in package
// anthropicaccount, which `manvi account` runs too, so the standalone
// launcher and the one folded into manvi cannot drift. It stays a separate,
// pure-Go (CGO_ENABLED=0) binary because hosts (Waylode, Blitztree, Vani)
// exec it by name and it links none of manvi's engine.
//
// It puts the key into a child's environment. Manvi reads the same Keychain
// item itself when its environment has no Anthropic key, choosing the account
// by the same rules, so a launch through exec and a bare manvi bill the same
// organisation from the same directory. Keys stay in the login Keychain as
// anthropic-api-key-<name>; ~/.anthropic-accounts lists the names, the first
// being the default. exec replaces itself with CMD, so the key exists only in
// CMD's environment and is never printed. With --credential-fd (and
// --no-fallback) the key is not in CMD's environment at all: it is written to
// a pipe whose read end CMD inherits, named by MANVI_CREDENTIAL_FD, which a
// Manvi that reports accepts_credential_fd reads once at start.
package main

import (
	"os"

	"github.com/bharathvbcr/Manvi/manvi/anthropicaccount"
)

// stampedVersion is the release stamp, set at link time:
//
//	go build -ldflags "-X main.stampedVersion=v1.2.3" ./cmd/anthropic-account
var stampedVersion string

func main() {
	os.Exit(anthropicaccount.RunMain("anthropic-account", anthropicaccount.VersionString(stampedVersion), os.Args[1:], os.Stdout, os.Stderr))
}
