package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/mcp/broker"
)

const mcpBrokerUsage = `usage: manvi mcp-broker [--socket PATH] [--idle-timeout DURATION]

Run the persistent local MCP catalog broker service over an OS-user-authenticated
Unix domain socket. Shuts down cleanly after --idle-timeout with no active sessions.
`

func mcpBrokerCommand(out io.Writer, args []string) error {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			_, _ = fmt.Fprint(out, mcpBrokerUsage)
			return nil
		}
	}
	fs := flag.NewFlagSet("mcp-broker", flag.ContinueOnError)
	fs.SetOutput(out)
	var (
		sockPath    string
		idleTimeout time.Duration
	)
	fs.StringVar(&sockPath, "socket", "", "Unix domain socket path (defaults to per-user cache path)")
	fs.DurationVar(&idleTimeout, "idle-timeout", 5*time.Minute, "Idle duration before clean shutdown (0 disables)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	srv, err := broker.NewServer(broker.Options{
		SocketPath:  sockPath,
		IdleTimeout: idleTimeout,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return srv.Serve(ctx)
}

// connectMCPBroker connects to (or starts on demand) the persistent local MCP
// catalog broker when configured via MANVI_MCP_BROKER_SOCKET or
// MANVI_MCP_BROKER_AUTO=1. Returns (nil, nil) when MCP is disabled or broker
// mode is not requested, and fails closed if the broker is requested but
// unreachable.
func connectMCPBroker(reg *flags.Registry, root string) (*broker.Client, error) {
	on, _, err := reg.Bool(flags.MCPEnabled)
	if err != nil || !on {
		return nil, nil
	}
	sockEnv := strings.TrimSpace(os.Getenv(broker.SocketEnv))
	autoEnv := strings.TrimSpace(os.Getenv("MANVI_MCP_BROKER_AUTO"))
	if sockEnv == "" && autoEnv != "1" && !strings.EqualFold(autoEnv, "true") {
		return nil, nil
	}
	path, pathOrigin, err := reg.String(flags.MCPConfig)
	if err != nil {
		return nil, err
	}
	return broker.DialOrStart(context.Background(), broker.DialOptions{
		SocketPath:    sockEnv,
		WorkspaceRoot: root,
		ConfigSource: mcp.ConfigSource{
			Path:     path,
			Declared: pathOrigin != flags.OriginDefault,
		},
		AutoStart:   autoEnv == "1" || strings.EqualFold(autoEnv, "true"),
		IdleTimeout: 5 * time.Minute,
	})
}
