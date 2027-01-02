package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/serve"
)

// runShimCommand is the internal subcommand `manvi serve` re-executes this
// binary with to host one managed provider inside a detached per-run
// supervisor shim process. It is not a user command.
const runShimCommand = "_run-shim"

var errRunShimTerminal = errors.New("manvi " + runShimCommand + " is internal: manvi serve starts it with a pipe on stdin, and it refuses a terminal")

func runSupervisorShim(parent context.Context, args []string, stdin *os.File, out io.Writer) error {
	if stdinIsTerminal(stdin) {
		return errRunShimTerminal
	}
	var flagSocket string
	for i := 0; i < len(args); i++ {
		if args[i] == "--socket" && i+1 < len(args) {
			flagSocket = args[i+1]
			i++
		}
	}
	rd := bufio.NewReaderSize(stdin, 64<<10)
	line, err := rd.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		writeShimReadyError(out, fmt.Errorf("read shim launch config: %w", err))
		return err
	}
	var cfg serve.ShimLaunchConfig
	if err := json.Unmarshal(line, &cfg); err != nil {
		writeShimReadyError(out, fmt.Errorf("decode shim launch config: %w", err))
		return err
	}
	if cfg.SocketPath == "" && flagSocket != "" {
		cfg.SocketPath = flagSocket
	}
	if err := serve.CheckShimPlatformSupport(); err != nil {
		writeShimReadyError(out, err)
		return err
	}

	// Ignore SIGHUP/SIGPIPE so detaching from manvi serve never kills the shim.
	ignored := make(chan os.Signal, 1)
	signal.Notify(ignored, syscall.SIGHUP, syscall.SIGPIPE)
	defer signal.Stop(ignored)

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := cfg.Options
	opts.BindParentDeath = true
	session, err := startShimProvider(ctx, opts)
	if err != nil {
		writeShimReadyError(out, err)
		return err
	}
	srv, err := serve.NewShimServer(ctx, cfg, session)
	if err != nil {
		_, _ = session.Close()
		writeShimReadyError(out, err)
		return err
	}
	readyBytes, err := json.Marshal(srv.Ready())
	if err != nil {
		_, _ = srv.Close()
		return err
	}
	readyBytes = append(readyBytes, '\n')
	if _, err := out.Write(readyBytes); err != nil {
		_, _ = srv.Close()
		return err
	}
	return srv.Serve()
}

func writeShimReadyError(out io.Writer, err error) {
	b, merr := json.Marshal(serve.ShimReady{OK: false, Error: err.Error()})
	if merr != nil {
		return
	}
	_, _ = out.Write(append(b, '\n'))
}

func startShimProvider(ctx context.Context, options codingagent.Options) (serve.ManagedSession, error) {
	switch options.Provider {
	case "codex":
		if options.Program == "" {
			options.Program = toolBinary("MANVI_CODEX_BINARY", "codex")
		}
		if err := attachManagedServers(ctx, &options); err != nil {
			return nil, err
		}
		return codingagent.StartCodex(ctx, options)
	case "claude":
		if options.Program == "" {
			options.Program = managedAgentBinary("MANVI_CLAUDE_BINARY", "claude")
		}
		if err := attachManagedServers(ctx, &options); err != nil {
			return nil, err
		}
		return codingagent.StartClaude(ctx, options)
	case "agy":
		if options.Program == "" {
			options.Program = managedAgentBinary("MANVI_AGY_BINARY", "agy")
		}
		if err := attachManagedServers(ctx, &options); err != nil {
			return nil, err
		}
		return codingagent.StartAgy(ctx, options)
	case "manvi":
		if options.Program == "" {
			options.Program = managedWorkerProgram()
		}
		return codingagent.StartManvi(ctx, options)
	default:
		return nil, fmt.Errorf("no managed adapter for provider %q", options.Provider)
	}
}

// enableSocketShimsAndAdopt configures the mode-0700 shim state directory
// beside listenPath, enables per-run supervisor shims on managed, and adopts
// any live shims or checkout holds persisted by a prior daemon instance.
func enableSocketShimsAndAdopt(ctx context.Context, notes io.Writer, listenPath, selfProgram string, managed *serve.ManagedRunner) error {
	if managed == nil {
		return nil
	}
	if err := serve.CheckShimPlatformSupport(); err != nil {
		return err
	}
	stateDir := filepath.Join(filepath.Dir(listenPath), "runs")
	// Keep shim socket paths within sockaddr_un.sun_path (100 bytes).
	if len(filepath.Join(stateDir, "s", "s-0123456789abcdef.sock")) > 100 {
		stateDir = filepath.Join(os.TempDir(), fmt.Sprintf("manvi-runs-%d", os.Geteuid()))
	}
	if err := managed.EnableShims(selfProgram, stateDir); err != nil {
		return err
	}
	summary, err := managed.Adopt(ctx)
	if err != nil {
		return err
	}
	if len(summary.Adopted) > 0 || len(summary.Held) > 0 || len(summary.Reconciled) > 0 {
		_, _ = fmt.Fprintf(notes, "manvi serve: startup adoption: adopted=%d held=%d reconciled=%d\n",
			len(summary.Adopted), len(summary.Held), len(summary.Reconciled))
	}
	return nil
}
