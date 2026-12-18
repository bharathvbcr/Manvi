package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

const (
	defaultForgeRefreshInterval = 12 * time.Second
	defaultForgeProbeTimeout    = 3 * time.Second
	defaultForgeMaxBackoff      = 60 * time.Second
	maxForgeProbeStderrBytes    = 4096
)

// ForgeStatusRefresherConfig configures the background forge-route --probe
// refresher for manvi serve.
type ForgeStatusRefresherConfig struct {
	// Interval between healthy background refreshes. Must be shorter than
	// defaultForgeStatusMaxAge (20s); defaults to 12s.
	Interval time.Duration
	// ProbeTimeout bounds each forge-route --probe subprocess; defaults to 3s.
	ProbeTimeout time.Duration
	// MaxBackoff caps exponential backoff when Forge is unreachable; defaults to 60s.
	MaxBackoff time.Duration
	// Bin optionally overrides MANVI_FORGE_ROUTE_BIN. Must still be absolute
	// and outside RepoRoot.
	Bin string
	// RepoRoot, when set, prevents executing a forge-route binary or forwarding
	// an SSH_AUTH_SOCK located inside an agent-writable repository root.
	RepoRoot string
	// CacheFile optionally overrides --cache-file passed to forge-route --probe.
	CacheFile string
	// Log receives diagnostic messages on probe state transitions; defaults to io.Discard.
	Log io.Writer
	// SkipInitialProbe suppresses the immediate probe on Start (for tests).
	SkipInitialProbe bool
	// ProbeFunc optionally overrides subprocess execution (for deterministic tests).
	ProbeFunc func(ctx context.Context) error
}

// ForgeStatusRefresher periodically refreshes forge-route's local status cache
// in the background using single-flight execution and exponential backoff on
// unreachable Forge failures.
type ForgeStatusRefresher struct {
	cfg ForgeStatusRefresherConfig

	mu      sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	trigger chan struct{}
}

// NewForgeStatusRefresher constructs a refresher with bounded defaults.
// Call Start(ctx) to begin background refreshing.
func NewForgeStatusRefresher(cfg ForgeStatusRefresherConfig) *ForgeStatusRefresher {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultForgeRefreshInterval
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = defaultForgeProbeTimeout
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultForgeMaxBackoff
	}
	if cfg.MaxBackoff < cfg.Interval {
		cfg.MaxBackoff = cfg.Interval
	}
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	return &ForgeStatusRefresher{
		cfg:     cfg,
		trigger: make(chan struct{}, 1),
	}
}

// Enabled reports whether the refresher is eligible to run: both
// MANVI_FORGE_OFFLOAD and MANVI_FORGE_PRESSURE_ADMIT must be enabled and a
// valid absolute forge-route binary must be configured outside RepoRoot.
func (r *ForgeStatusRefresher) Enabled() bool {
	if r == nil {
		return false
	}
	if !ForgeOffloadEnabled() || !ForgePressureAdmitEnabled() {
		return false
	}
	return devcouncil.ResolveForgeRouteBin(r.cfg.Bin, r.cfg.RepoRoot) != ""
}

// Start begins the background refresh loop when Enabled() is true. It is
// idempotent and returns true if the refresher is active.
func (r *ForgeStatusRefresher) Start(parent context.Context) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	if r.started {
		r.mu.Unlock()
		return true
	}
	if !r.Enabled() {
		r.mu.Unlock()
		return false
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.started = true
	r.wg.Add(1)
	r.mu.Unlock()

	go r.loop(ctx)
	return true
}

// TriggerNow requests an immediate asynchronous probe without blocking.
// Concurrent triggers are coalesced (single-flight), and triggers during
// failure backoff do not bypass backoff so unreachable Forge hosts never cause
// SSH storming.
func (r *ForgeStatusRefresher) TriggerNow() {
	if r == nil {
		return
	}
	r.mu.Lock()
	active := r.started && !r.closed
	r.mu.Unlock()
	if !active {
		return
	}
	select {
	case r.trigger <- struct{}{}:
	default:
	}
}

// Stop cancels any in-flight probe and waits for the background loop to exit.
// It is safe to call multiple times or on an unstarted/nil refresher.
func (r *ForgeStatusRefresher) Stop() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	r.wg.Wait()
}

func (r *ForgeStatusRefresher) loop(ctx context.Context) {
	defer r.wg.Done()

	var (
		consecutiveFailures int
		inFailureState      bool
		nextDelay           = r.cfg.Interval
	)

	runOne := func() {
		if ctx.Err() != nil {
			return
		}
		err := r.probeOnce(ctx)
		if err != nil {
			consecutiveFailures++
			if !inFailureState {
				inFailureState = true
				r.logf("forge status probe failed (backing off): %v", err)
			}
			nextDelay = r.backoffDelay(consecutiveFailures)
			return
		}
		if inFailureState {
			inFailureState = false
			r.logf("forge status probe recovered")
		}
		consecutiveFailures = 0
		nextDelay = r.cfg.Interval
	}

	if !r.cfg.SkipInitialProbe {
		runOne()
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

func (r *ForgeStatusRefresher) backoffDelay(failures int) time.Duration {
	if failures <= 1 {
		return min(r.cfg.Interval, r.cfg.MaxBackoff)
	}
	d := r.cfg.Interval
	for i := 1; i < failures; i++ {
		if d >= r.cfg.MaxBackoff/2 {
			return r.cfg.MaxBackoff
		}
		d *= 2
	}
	return min(d, r.cfg.MaxBackoff)
}

func (r *ForgeStatusRefresher) probeOnce(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, r.cfg.ProbeTimeout)
	defer cancel()

	if r.cfg.ProbeFunc != nil {
		return r.cfg.ProbeFunc(probeCtx)
	}

	bin := devcouncil.ResolveForgeRouteBin(r.cfg.Bin, r.cfg.RepoRoot)
	if bin == "" {
		return errors.New("forge-route binary not configured or invalid")
	}

	args := []string{"--probe"}
	if cacheFile := strings.TrimSpace(r.cfg.CacheFile); cacheFile != "" {
		args = append(args, "--cache-file", cacheFile)
	}

	cmd := exec.CommandContext(probeCtx, bin, args...)
	cmd.Env = devcouncil.ForgeRouteProbeEnv(r.cfg.RepoRoot)
	cmd.Stdout = io.Discard
	var stderr boundedBuffer
	stderr.max = maxForgeProbeStderrBytes
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.buf.String()); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func (r *ForgeStatusRefresher) logf(format string, args ...any) {
	if r == nil || r.cfg.Log == nil {
		return
	}
	_, _ = fmt.Fprintf(r.cfg.Log, "manvi forge-refresher: "+format+"\n", args...)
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
