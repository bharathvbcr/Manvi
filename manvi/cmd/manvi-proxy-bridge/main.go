// Command manvi-proxy-bridge is a minimal, statically linked loopback
// TCP-to-Unix proxy forwarder mounted read-only into Linux `--network=none`
// containers under EgressAllowlist. It binds 127.0.0.1:0 inside the isolated
// network namespace, exports HTTP_PROXY/HTTPS_PROXY/ALL_PROXY (and lowercase
// variants) pointing to that local loopback listener, forwards each TCP stream
// over the bind-mounted host EgressProxy Unix socket, and executes the target
// container command.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: manvi-proxy-bridge <unix-socket-path> [--] <command> [args...]")
		return 2
	}
	sockPath := args[0]
	cmdArgs := args[1:]
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		_, _ = fmt.Fprintln(os.Stderr, "manvi-proxy-bridge: target command must not be empty")
		return 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bridge, err := sandbox.StartLoopbackBridge(ctx, sockPath)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "manvi-proxy-bridge: start loopback bridge: %v\n", err)
		return 1
	}
	defer func() { _ = bridge.Close() }()

	// #nosec G204 -- executes the caller-supplied container command argv inside the isolated container.
	cmd := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = withProxyEnv(childenv.Inherit(), bridge.URL())

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "manvi-proxy-bridge: exec %q: %v\n", cmdArgs[0], err)
		if errors.Is(err, exec.ErrNotFound) {
			return 127
		}
		return 126
	}

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	doneCh := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if cmd.Process != nil {
					_ = cmd.Process.Signal(sig)
				}
			case <-doneCh:
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	signal.Stop(sigCh)
	close(doneCh)

	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code := exitErr.ExitCode()
		if code >= 0 {
			return code
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
	}
	_, _ = fmt.Fprintf(os.Stderr, "manvi-proxy-bridge: wait: %v\n", waitErr)
	return 1
}

func withProxyEnv(baseEnv []string, proxyURL string) []string {
	proxyKeys := map[string]bool{
		"HTTP_PROXY":  true,
		"HTTPS_PROXY": true,
		"ALL_PROXY":   true,
		"http_proxy":  true,
		"https_proxy": true,
		"all_proxy":   true,
	}
	out := make([]string, 0, len(baseEnv)+len(proxyKeys))
	for _, entry := range baseEnv {
		name, _, _ := strings.Cut(entry, "=")
		if proxyKeys[name] {
			continue
		}
		out = append(out, entry)
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		out = append(out, k+"="+proxyURL)
	}
	return out
}
