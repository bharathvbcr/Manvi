package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// localWorkerCommand is the internal subcommand serve re-executes this binary
// with for a managed native manvi session. It is not a user command.
const localWorkerCommand = "_local-worker"

var errLocalWorkerTerminal = errors.New("manvi " + localWorkerCommand + " is internal: manvi serve starts it with a pipe on stdin, and it refuses a terminal")

// runLocalWorker serves the worker's JSON-RPC protocol on stdin/stdout until
// parent is cancelled or SIGINT/SIGTERM arrives. A
// terminal on stdin means a person typed the command, not that serve started
// it, so it is refused before anything is read.
func runLocalWorker(parent context.Context, stdin *os.File, out io.Writer) error {
	if stdinIsTerminal(stdin) {
		return errLocalWorkerTerminal
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return codingagent.RunManviWorker(ctx, stdin, out)
}

// stdinIsTerminal reports whether f is a character device, the same test
// readPipedPrompt uses to tell a terminal from a pipe.
func stdinIsTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
