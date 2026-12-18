package serve

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

const (
	defaultForgeRefreshInterval   = 12 * time.Second
	defaultForgeProbeTimeout      = 2 * time.Second
	defaultForgeRefreshMaxBackoff = 2 * time.Minute
)

// ForgeRefresherConfig configures the background Forge status cache refresher
// started by manvi serve when both MANVI_FORGE_OFFLOAD and
// MANVI_FORGE_PRESSURE_ADMIT are enabled.
type ForgeRefresherConfig struct {
	// Bin overrides MANVI_FORGE_ROUTE_BIN (validated as an absolute path outside
	// Root via devcouncil.ResolveForgeRouteBin).
	Bin string
	// Root is an optional agent-writable checkout root; binaries inside Root
	// are refused.
	Root string
	// Interval is the steady-state refresh cadence when Forge is reachable
	// (defaults to 12s, keeping ~/.cache/forge-route/status.json well within
	// the 20s status.updated and 30s fetched_at freshness windows).
	Interval time.Duration
	// ProbeTimeout bounds each `forge-route --probe` invocation (defaults to 2s).
	ProbeTimeout time.Duration
	// MaxBackoff caps exponential backoff during repeated SSH failures
	// (defaults to 2m).
	MaxBackoff time.Duration
	// ProbeFn optionally replaces the `forge-route --probe` subprocess call in
	// tests. When nil, the refresher executes the validated forge-route binary.
	ProbeFn func(ctx context.Context) error
}

// ForgeStatusRefresher periodically invokes `forge-route --probe` in the
// background so `~/.cache/forge-route/status.json` stays warm without ever
// running synchronous SSH probes on ManagedRunner.memguardAdmission.
type ForgeStatusRefresher struct {
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

// StartForgeStatusRefresher starts a background refresher when both
// MANVI_FORGE_OFFLOAD and MANVI_FORGE_PRESSURE_ADMIT are enabled and a
// validated forge-route binary (or test ProbeFn) is configured. It returns nil
// when disabled or unconfigured.
func StartForgeStatusRefresher(cfg ForgeRefresherConfig) *ForgeStatusRefresher {
	if !ForgeOffloadEnabled() || !ForgePressureAdmitEnabled() {
		return nil
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultForgeRefreshInterval
	}
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = defaultForgeProbeTimeout
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultForgeRefreshMaxBackoff
	}
	if maxBackoff < interval {
		maxBackoff = interval
	}

	probeFn := cfg.ProbeFn
	if probeFn == nil {
		bin := devcouncil.ResolveForgeRouteBin(cfg.Root, cfg.Bin)
		if bin == "" {
			return nil
		}
		if fi, err := os.Stat(bin); err != nil || fi.IsDir() {
			return nil
		}
		root := cfg.Root
		probeFn = func(ctx context.Context) error {
			cmd := exec.CommandContext(ctx, bin, "--probe", "--probe-timeout", probeTimeout.String())
			cmd.Env = devcouncil.ForgeRouteProbeEnv(root)
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("forge-route --probe: %w", err)
			}
			return nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &ForgeStatusRefresher{
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go r.loop(ctx, interval, probeTimeout, maxBackoff, probeFn)
	return r
}

func forgeRefresherDelay(base, maxBackoff time.Duration, consecutiveFailures int) time.Duration {
	if consecutiveFailures <= 0 {
		return base
	}
	shift := min(consecutiveFailures, 10)
	delay := base << shift
	if delay <= 0 || delay > maxBackoff {
		return maxBackoff
	}
	return delay
}

func (r *ForgeStatusRefresher) loop(ctx context.Context, interval, probeTimeout, maxBackoff time.Duration, probeFn func(context.Context) error) {
	defer close(r.done)
	consecutiveFailures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		err := probeFn(probeCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			consecutiveFailures++
		} else {
			consecutiveFailures = 0
		}
		delay := forgeRefresherDelay(interval, maxBackoff, consecutiveFailures)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Stop cancels any in-flight probe and waits for the background goroutine to
// exit. It is safe to call on a nil receiver or multiple times.
func (r *ForgeStatusRefresher) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		r.cancel()
		<-r.done
	})
}
