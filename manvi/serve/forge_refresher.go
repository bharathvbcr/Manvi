package serve

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

const (
	defaultForgeRefreshInterval   = 12 * time.Second
	defaultForgeProbeTimeout      = 5 * time.Second
	forgeProbeContextGrace        = 1 * time.Second
	defaultForgeRefreshMaxBackoff = 2 * time.Minute
	maxForgeProbeStderrBytes      = 4096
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
	// ProbeTimeout bounds each `forge-route --probe` invocation. When unset
	// (<= 0), StartForgeStatusRefresher honors FORGE_ROUTE_PROBE_TIMEOUT if
	// valid and otherwise defaults to 5s.
	ProbeTimeout time.Duration
	// MaxBackoff caps exponential backoff during repeated SSH failures
	// (defaults to 2m).
	MaxBackoff time.Duration
	// Log receives diagnostic messages on probe failure/recovery transitions;
	// defaults to io.Discard.
	Log io.Writer
	// SkipInitialProbe suppresses the immediate probe on startup (for tests).
	SkipInitialProbe bool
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
	trigger  chan struct{}
	log      io.Writer
	stopOnce sync.Once
}

func resolveForgeProbeTimeout(configured time.Duration) (effective time.Duration, explicit bool) {
	if configured > 0 {
		return configured, true
	}
	if raw := strings.TrimSpace(os.Getenv("FORGE_ROUTE_PROBE_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d, false
		}
	}
	return defaultForgeProbeTimeout, false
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
	probeTimeout, explicitProbeTimeout := resolveForgeProbeTimeout(cfg.ProbeTimeout)
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultForgeRefreshMaxBackoff
	}
	if maxBackoff < interval {
		maxBackoff = interval
	}
	logOut := cfg.Log
	if logOut == nil {
		logOut = io.Discard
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
			args := []string{"--probe"}
			if explicitProbeTimeout {
				args = append(args, "--probe-timeout", probeTimeout.String())
			}
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = devcouncil.ForgeRouteProbeEnv(root)
			cmd.Stdout = io.Discard
			var stderr boundedBuffer
			stderr.max = maxForgeProbeStderrBytes
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				if msg := strings.TrimSpace(stderr.buf.String()); msg != "" {
					return fmt.Errorf("forge-route --probe: %w: %s", err, msg)
				}
				return fmt.Errorf("forge-route --probe: %w", err)
			}
			return nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	r := &ForgeStatusRefresher{
		cancel:  cancel,
		done:    make(chan struct{}),
		trigger: make(chan struct{}, 1),
		log:     logOut,
	}
	go r.loop(ctx, interval, probeTimeout+forgeProbeContextGrace, maxBackoff, cfg.SkipInitialProbe, probeFn)
	return r
}

// TriggerNow requests an immediate asynchronous probe without blocking.
// Concurrent triggers are coalesced (single-flight), and triggers during
// failure backoff do not bypass backoff so unreachable Forge hosts never cause
// SSH storming.
func (r *ForgeStatusRefresher) TriggerNow() {
	if r == nil {
		return
	}
	select {
	case <-r.done:
		return
	default:
	}
	select {
	case r.trigger <- struct{}{}:
	default:
	}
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

func (r *ForgeStatusRefresher) loop(ctx context.Context, interval, probeTimeout, maxBackoff time.Duration, skipInitialProbe bool, probeFn func(context.Context) error) {
	defer close(r.done)

	var (
		consecutiveFailures int
		inFailureState      bool
		nextDelay           = interval
	)

	runOne := func() {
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
			if !inFailureState {
				inFailureState = true
				r.logf("forge status probe failed (backing off): %v", err)
			}
		} else {
			if inFailureState {
				inFailureState = false
				r.logf("forge status probe recovered")
			}
			consecutiveFailures = 0
		}
		nextDelay = forgeRefresherDelay(interval, maxBackoff, consecutiveFailures)
	}

	if !skipInitialProbe {
		runOne()
		if ctx.Err() != nil {
			return
		}
	}

	timer := time.NewTimer(nextDelay)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			runOne()
			timer.Reset(nextDelay)
		case <-r.trigger:
			// While in failure backoff, respect the backoff timer instead of
			// hammering SSH on rapid admission retries.
			if consecutiveFailures > 0 {
				continue
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			runOne()
			timer.Reset(nextDelay)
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

func (r *ForgeStatusRefresher) logf(format string, args ...any) {
	if r == nil || r.log == nil {
		return
	}
	_, _ = fmt.Fprintf(r.log, "manvi forge-refresher: "+format+"\n", args...)
}

type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if rem := b.max - b.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}
