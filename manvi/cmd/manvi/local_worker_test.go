package main

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

// _local-worker is an internal re-exec target: no usage text, command help or
// clidocs entry names it.
func TestLocalWorkerStaysOutOfHelpAndClidocs(t *testing.T) {
	if strings.Contains(usage, localWorkerCommand) {
		t.Fatalf("usage text names %s", localWorkerCommand)
	}
	if _, ok := subcommandHelp[localWorkerCommand]; ok {
		t.Fatalf("subcommandHelp has an entry for %s", localWorkerCommand)
	}
	if lines := commandUsage(localWorkerCommand); lines != "" {
		t.Fatalf("commandUsage(%s) = %q, want nothing", localWorkerCommand, lines)
	}
	if _, ok := clidocs.LookupCommand(localWorkerCommand); ok {
		t.Fatalf("clidocs documents %s", localWorkerCommand)
	}
	if slices.ContainsFunc(clidocs.Commands(), func(c clidocs.CommandSpec) bool { return strings.Contains(c.Name, localWorkerCommand) }) {
		t.Fatalf("clidocs.Commands() lists %s", localWorkerCommand)
	}
	if strings.Contains(clidocs.FormatUsage("", ""), localWorkerCommand) {
		t.Fatalf("clidocs usage names %s", localWorkerCommand)
	}
}

// A terminal on stdin is refused before the worker reads anything; a pipe is
// what serve gives it.
func TestLocalWorkerRefusesATerminalStdin(t *testing.T) {
	tty, err := os.Open(os.DevNull) // a character device, as a terminal is
	if err != nil {
		t.Skipf("no %s: %v", os.DevNull, err)
	}
	defer tty.Close()
	if !stdinIsTerminal(tty) {
		t.Skipf("%s is not a character device here", os.DevNull)
	}
	var out strings.Builder
	if err := runLocalWorker(tty, &out); !errors.Is(err, errLocalWorkerTerminal) {
		t.Fatalf("runLocalWorker(char device) = %v, want errLocalWorkerTerminal", err)
	}
	if out.Len() != 0 {
		t.Fatalf("worker wrote %q before refusing", out.String())
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if stdinIsTerminal(r) {
		t.Fatal("a pipe was taken for a terminal")
	}
	_ = w.Close() // EOF: the worker exits cleanly with nothing to serve
	if err := runLocalWorker(r, &out); err != nil {
		t.Fatalf("runLocalWorker(pipe at EOF) = %v, want nil", err)
	}
}
