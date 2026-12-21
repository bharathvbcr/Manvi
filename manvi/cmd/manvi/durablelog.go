package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/durablelog"
	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// The durable log is for the one background mode only: `manvi serve`, a sidecar
// whose stderr the host that spawned it (Waylode, an editor) discards. Every
// other command writes to a terminal someone is watching, or to a CI log, and
// keeps doing so. There is no hook mode and no MCP-server mode in this binary,
// so there is no second stem: the broker's stderr (see computer.SetStderrSink)
// is a source inside serve, not a mode.
const (
	logAppDir       = "Manvi"
	logStem         = "manvi"
	logDirEnv       = "MANVI_LOG_DIR"
	logDisableEnv   = "MANVI_FILE_LOG"
	logLevelEnv     = "MANVI_LOG_LEVEL"
	logFlushTimeout = 2 * time.Second
	logModeServe    = "serve"
)

// durableLogOptions is Manvi's configuration of the shared package. Serve is
// eager and is the only mode that prunes; OwnedStems names only Manvi's own
// stem so a prune can never touch another product's files in a shared folder.
func durableLogOptions(mode string) durablelog.Options {
	return durablelog.Options{
		AppDir:     logAppDir,
		Stem:       logStem,
		OwnedStems: []string{logStem},
		DirEnv:     logDirEnv, DisableEnv: logDisableEnv, LevelEnv: logLevelEnv,
		Product: "manvi", Mode: mode, Version: buildLabel(),
		Prune: mode == logModeServe,
	}
}

// buildLabel is the version the start marker names, without a leading "v"
// (the marker adds one), or "0-dev" for a build that carries no version.
func buildLabel() string {
	if v := strings.TrimPrefix(strings.TrimSpace(currentBuild().Version), "v"); v != "" {
		return v
	}
	return "0-dev"
}

// backgroundMode names the durable-log mode an invocation runs in, or "" when
// it keeps its terminal output and no file log. args are as given to the
// process, so --yolo may sit on either side of the subcommand; a request for
// help is not a server and is not logged.
func backgroundMode(args []string) string {
	for _, flag := range globalBoolFlags {
		args, _ = takeGlobalBoolFlag(args, flag)
	}
	if len(args) == 0 || args[0] != "serve" {
		return ""
	}
	for _, a := range args[1:] {
		if a == "--" {
			break
		}
		if a == "-h" || a == "--help" || a == "help" {
			return ""
		}
	}
	return logModeServe
}

// openDurableLog never returns nil. A configuration error (a relative
// MANVI_LOG_DIR) is said once on notes, not in the log, and the logger it
// returns is disabled.
func openDurableLog(mode string, notes io.Writer) *durablelog.Logger {
	opts := durableLogOptions(mode)
	// The first write failure goes to the real diagnostic stream, not the log.
	opts.OnError = func(err error) { _, _ = fmt.Fprintf(notes, "manvi %s: durable log: %v\n", mode, err) }
	lg, err := durablelog.Open(opts)
	if err != nil {
		_, _ = fmt.Fprintf(notes, "manvi %s: %v\n", mode, err)
	}
	return lg
}

func closeDurableLog(lg *durablelog.Logger, code int) {
	if code != 0 {
		lg.SetOutcome(fmt.Sprintf("exit %d", code))
	}
	ctx, cancel := context.WithTimeout(context.Background(), logFlushTimeout) //nolint:gocritic // shutdown log flush must complete after the process context is cancelled
	defer cancel()
	lg.Close(ctx)
}

// mirrorWriter writes to the mirror first and ignores its failure, then to the
// base. The order and the ignored error are the point: under `serve --listen`
// the base (a closed stderr pipe) may fail, and an io.MultiWriter would stop at
// whichever failed first, silently dropping the other half.
type mirrorWriter struct{ base, mirror io.Writer }

func (m mirrorWriter) Write(p []byte) (int, error) {
	_, _ = m.mirror.Write(p)
	return m.base.Write(p)
}

// loggedExitStatus runs one background-mode invocation with its diagnostics
// mirrored into the durable log, bracketed by the package's start and end
// markers. It wraps the whole of exitStatus so that failures before dispatch
// (stale environment, an unreadable config) and the final "manvi: <error>"
// line, which statusFor writes to notes, are kept too.
//
// Nothing here touches stdout: the protocol channel is stdout and is passed
// through untouched.
func loggedExitStatus(mode string, stdout, notes io.Writer, args []string, run func(io.Writer, io.Writer, []string) int) int {
	lg := openDurableLog(mode, notes)
	mirrored := mirrorWriter{base: notes, mirror: lg.StderrWriter("stderr")}
	// The standard logger writes to os.Stderr by default, and serve/ uses it
	// for a handful of "could not record" lines. Redirected for the call and
	// handed back, so an in-process caller (a test) does not inherit it.
	previous := log.Writer()
	log.SetOutput(mirrored)
	// The native broker's stderr is discarded by the client today. It goes to
	// the log instead, which is a diagnostic file and not evidence: see
	// computer.SetStderrSink.
	restoreBroker := computer.SetStderrSink(lg.StderrWriter("desktop"))
	lg.Slog().Info("starting", "args", strings.Join(args, " "))
	code := run(stdout, mirrored, args)
	restoreBroker()
	log.SetOutput(previous)
	closeDurableLog(lg, code)
	return code
}

// logDirectory is the directory file logging would use, and whether it is on.
// It opens nothing and creates nothing, so it is safe for doctor and for
// `manvi logs`.
func logDirectory() (dir string, enabled bool, err error) {
	opts := durableLogOptions("")
	dir, err = durablelog.ResolveDir(opts)
	return dir, !durablelog.Disabled(opts), err
}
