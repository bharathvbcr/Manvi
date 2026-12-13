package codingagent

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	maxAcpArgs     = 128
	maxAcpArgBytes = 4096
	maxAcpEnvVars  = 64
	maxAcpEnvBytes = 16384
)

// StartAcp starts a custom Agent Client Protocol (ACP v1) JSON-RPC 2.0 stdio
// coding agent process behind Manvi's managed session interface. Unlike
// StartAgy, which pins Antigravity's CLI arguments, StartAcp launches the
// host-configured binary (`options.Program`) with `options.Args` and
// `options.ExtraEnv` while reusing the same ACP v1 stdio protocol bridge.
func StartAcp(ctx context.Context, options Options) (*Agy, error) {
	if strings.TrimSpace(options.Program) == "" || strings.ContainsAny(options.Program, "\x00\r\n") || !utf8.ValidString(options.Program) {
		return nil, beforeStart(errors.New("managed ACP requires a valid executable program"))
	}
	program, err := exec.LookPath(options.Program)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve managed ACP executable: %w", err))
	}
	options.Program = program
	if !filepath.IsAbs(program) || !filepath.IsAbs(options.Cwd) || strings.ContainsAny(program+options.Cwd, "\x00\r\n") {
		return nil, beforeStart(errors.New("managed ACP requires an absolute executable and checkout path"))
	}
	if len(options.Args) > maxAcpArgs {
		return nil, beforeStart(fmt.Errorf("managed ACP accepts at most %d arguments", maxAcpArgs))
	}
	args := make([]string, len(options.Args))
	for i, a := range options.Args {
		if strings.ContainsRune(a, 0) || !utf8.ValidString(a) || len(a) > maxAcpArgBytes {
			return nil, beforeStart(errors.New("managed ACP argument is invalid"))
		}
		args[i] = a
	}
	if len(options.ExtraEnv) > maxAcpEnvVars {
		return nil, beforeStart(fmt.Errorf("managed ACP accepts at most %d environment entries", maxAcpEnvVars))
	}
	for _, entry := range options.ExtraEnv {
		if strings.ContainsRune(entry, 0) || !utf8.ValidString(entry) || len(entry) > maxAcpEnvBytes {
			return nil, beforeStart(errors.New("managed ACP environment entry is invalid"))
		}
	}
	cwd, err := filepath.EvalSymlinks(options.Cwd)
	if err != nil {
		return nil, beforeStart(fmt.Errorf("resolve managed checkout: %w", err))
	}
	options.Cwd = cwd
	if _, _, _, _, err := agyPolicy(options); err != nil {
		return nil, beforeStart(err)
	}
	mcpServers, err := normalizeMcpServers("ACP", options.McpServers)
	if err != nil {
		return nil, beforeStart(err)
	}
	options.McpServers = mcpServers
	wire, err := startConnectionWithExtraEnv(ctx, program, args, cwd, options.ExtraEnv, validateAgyFrame)
	if err != nil {
		return nil, err
	}
	return &Agy{
		wire:    wire,
		options: options,
		pending: make(map[string]*agyPending),
		seen:    make(map[string]bool),
	}, nil
}
