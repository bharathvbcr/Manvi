package credentials

import (
	"bytes"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestResolverCachesSealedEnclaveAndResealsOnChange verifies that repeated
// Resolver.Resolve calls with an unchanged environment value invoke seal only
// once, re-seal immediately when the environment value or variable changes, and
// invalidate the cache on Require and Set.
func TestResolverCachesSealedEnclaveAndResealsOnChange(t *testing.T) {
	savedSeal := sealFn
	var sealCalls atomic.Int64
	sealFn = func(value, source string) (Secret, error) {
		sealCalls.Add(1)
		return savedSeal(value, source)
	}
	t.Cleanup(func() { sealFn = savedSeal })

	var envMu sync.RWMutex
	env := map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-cache-test-value-0001",
		"XAI_API_KEY":       "xai-shared-value-0001",
	}
	r := NewResolver()
	r.lookup = func(name string) (string, bool) {
		envMu.RLock()
		defer envMu.RUnlock()
		v, ok := env[name]
		return v, ok
	}

	// First Resolve seals once; repeated calls with unchanged value reuse the enclave.
	for i := 0; i < 10; i++ {
		s, err := r.Resolve("anthropic")
		if err != nil {
			t.Fatalf("Resolve #%d: %v", i, err)
		}
		if got := mustReveal(t, s); got != "sk-ant-cache-test-value-0001" {
			t.Fatalf("Reveal #%d = %q, want original key", i, got)
		}
	}
	if got := sealCalls.Load(); got != 1 {
		t.Fatalf("seal called %d times for unchanged env value, want 1", got)
	}

	// Verify the cached entry stores a keyed digest, never plaintext.
	r.mu.RLock()
	cached := r.envCache["anthropic"]
	r.mu.RUnlock()
	if bytes.Contains(cached.digest[:], []byte("sk-ant")) {
		t.Fatal("cached digest contains plaintext substring")
	}

	// Changing the env value re-seals immediately.
	envMu.Lock()
	env["ANTHROPIC_API_KEY"] = "sk-ant-cache-test-value-0002"
	envMu.Unlock()

	s, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve after change: %v", err)
	}
	if got := mustReveal(t, s); got != "sk-ant-cache-test-value-0002" {
		t.Fatalf("Reveal after change = %q, want updated key", got)
	}
	if got := sealCalls.Load(); got != 2 {
		t.Fatalf("seal called %d times after value change, want 2", got)
	}

	// Switching env var name with the same value updates Source via re-seal.
	x1, err := r.Resolve("xai")
	if err != nil || x1.Source() != "XAI_API_KEY" {
		t.Fatalf("xai initial resolve: source=%q err=%v", x1.Source(), err)
	}
	envMu.Lock()
	delete(env, "XAI_API_KEY")
	env["GROK_API_KEY"] = "xai-shared-value-0001"
	envMu.Unlock()
	x2, err := r.Resolve("xai")
	if err != nil || x2.Source() != "GROK_API_KEY" || mustReveal(t, x2) != "xai-shared-value-0001" {
		t.Fatalf("xai fallback resolve: source=%q err=%v", x2.Source(), err)
	}
	if got := sealCalls.Load(); got != 4 {
		t.Fatalf("seal called %d times after xai source switch, want 4", got)
	}

	// Require clears the cached enclave for that provider.
	r.Require(Requirement{Provider: "anthropic", EnvVars: []string{"ANTHROPIC_API_KEY"}})
	if _, err := r.Resolve("anthropic"); err != nil {
		t.Fatalf("Resolve after Require: %v", err)
	}
	if got := sealCalls.Load(); got != 5 {
		t.Fatalf("seal called %d times after Require invalidation, want 5", got)
	}

	// Set clears the cached enclave for that provider; clearing the override forces re-seal.
	r.Set("anthropic", NewSecret("sk-override-value", "in-process"))
	if got := sealCalls.Load(); got != 5 {
		// NewSecret calls seal directly, not sealFn.
		t.Fatalf("unexpected sealFn count %d", got)
	}
	r.Set("anthropic", Secret{})
	if _, err := r.Resolve("anthropic"); err != nil {
		t.Fatalf("Resolve after Set cleared override: %v", err)
	}
	if got := sealCalls.Load(); got != 6 {
		t.Fatalf("seal called %d times after Set invalidation, want 6", got)
	}
}

// TestRegressionResolverCacheHitAndParallelMemguardSlot fails if Resolver.Resolve
// calls seal on a cache hit or if memguardSlot reverts to capacity 1.
func TestRegressionResolverCacheHitAndParallelMemguardSlot(t *testing.T) {
	if cap(memguardSlot) <= 1 {
		t.Fatalf("cap(memguardSlot) = %d, want > 1 to avoid serializing all memguard calls", cap(memguardSlot))
	}

	r := resolverWith(map[string]string{"ANTHROPIC_API_KEY": probe})
	if _, err := r.Resolve("anthropic"); err != nil {
		t.Fatalf("warm Resolve: %v", err)
	}

	savedSeal := sealFn
	sealFn = func(value, source string) (Secret, error) {
		t.Errorf("seal called on Resolver.Resolve cache hit for %s", source)
		return savedSeal(value, source)
	}
	t.Cleanup(func() { sealFn = savedSeal })

	got, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("cached Resolve: %v", err)
	}
	if mustReveal(t, got) != probe {
		t.Fatal("cached Resolve returned wrong secret value")
	}
}

// TestGuardedConcurrentCallsShareMultiSlotProbe verifies that concurrent guarded
// calls within the verified page budget share a single atomic multi-slot probe
// instead of probing on every individual open, and still fail closed on error.
func TestGuardedConcurrentCallsShareMultiSlotProbe(t *testing.T) {
	savedProbe := lockedMemoryProbe
	var probeCalls atomic.Int64
	lockedMemoryProbe = func(int) error {
		probeCalls.Add(1)
		return nil
	}
	t.Cleanup(func() { lockedMemoryProbe = savedProbe })

	const workers = memguardConcurrency
	entered := make(chan struct{}, workers)
	release := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := guarded(enclavePages+1, func() int {
				entered <- struct{}{}
				<-release
				return 1
			}, nil)
			if err != nil {
				errs <- err
			}
		}()
	}

	for i := 0; i < workers; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("only %d/%d concurrent guarded calls entered; memguardSlot may be serialized", i, workers)
		}
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent guarded call failed: %v", err)
	}
	if got := probeCalls.Load(); got != 1 {
		t.Fatalf("lockedMemoryProbe called %d times for %d concurrent opens, want 1", got, workers)
	}

	// After all active calls finish, a subsequent probe failure must fail closed promptly.
	lockedMemoryProbe = func(int) error { return errors.New("exhausted") }
	called := false
	_, err := guarded(enclavePages+1, func() int {
		called = true
		return 1
	}, nil)
	if !errors.Is(err, ErrLockedMemory) {
		t.Fatalf("err = %v, want ErrLockedMemory", err)
	}
	if called {
		t.Fatal("op ran despite probe failure")
	}
}

// TestGuardedKeptPagesReprobeBeforeOvercommit verifies that pages kept locked
// after op returns (such as returned LockedBuffers from Secret.open or
// Scrubber buffers) are monotonically deducted from the verified budget so
// concurrent callers re-probe before exceeding OS limits.
func TestGuardedKeptPagesReprobeBeforeOvercommit(t *testing.T) {
	savedProbe := lockedMemoryProbe
	var probeCalls atomic.Int64
	lockedMemoryProbe = func(int) error {
		probeCalls.Add(1)
		return nil
	}
	t.Cleanup(func() { lockedMemoryProbe = savedProbe })

	// Hold one active guarded call open so the budget stays active across
	// repeated guardedWithKept completions.
	holderEntered := make(chan struct{})
	holderRelease := make(chan struct{})
	var holderWg sync.WaitGroup
	holderWg.Add(1)
	go func() {
		defer holderWg.Done()
		_, err := guarded(enclavePages, func() int {
			close(holderEntered)
			<-holderRelease
			return 1
		}, nil)
		if err != nil {
			t.Errorf("holder guarded call failed: %v", err)
		}
	}()
	<-holderEntered

	// Each call keeps 4 pages locked after returning; after enough completions
	// to exhaust memguardBudgetPages (40), a fresh probe must occur even though
	// memguardActive never dropped to zero.
	for i := 0; i < memguardBudgetPages/4+2; i++ {
		if _, err := guardedWithKept(enclavePages, 4, func() int { return i }, nil); err != nil {
			close(holderRelease)
			holderWg.Wait()
			t.Fatalf("guardedWithKept #%d failed: %v", i, err)
		}
	}

	close(holderRelease)
	holderWg.Wait()

	if got := probeCalls.Load(); got < 2 {
		t.Fatalf("lockedMemoryProbe called %d time(s), want >= 2 after kept pages exhausted initial budget", got)
	}
}

// TestGuardedLowQuotaSerializesWithoutOvercommit verifies that when the
// multi-slot probe fails with a quota error and only a single-call page count
// fits, concurrent callers serialize instead of overcommitting pending
// reservations.
func TestGuardedLowQuotaSerializesWithoutOvercommit(t *testing.T) {
	savedProbe := lockedMemoryProbe
	savedQuota := isLockedMemoryQuotaErrFn
	quotaErr := errors.New("synthetic quota error")

	const maxPages = enclavePages + 1
	lockedMemoryProbe = func(pages int) error {
		if pages > maxPages {
			return quotaErr
		}
		return nil
	}
	isLockedMemoryQuotaErrFn = func(err error) bool {
		return errors.Is(err, quotaErr)
	}
	t.Cleanup(func() {
		lockedMemoryProbe = savedProbe
		isLockedMemoryQuotaErrFn = savedQuota
	})

	var inFlight atomic.Int64
	var maxInFlight atomic.Int64
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := guarded(maxPages, func() int {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(5 * time.Millisecond)
				inFlight.Add(-1)
				return 1
			}, nil)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("low-quota guarded call failed: %v", err)
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent calls under tight quota = %d, want 1", got)
	}
}

// TestGuardedBudgetInvalidatedWhenLimitExhausted verifies that an active
// multi-slot budget is not reused if the process locked-memory limit drops
// below the requested pages while another call is in flight.
func TestGuardedBudgetInvalidatedWhenLimitExhausted(t *testing.T) {
	savedProbe := lockedMemoryProbe
	savedExhausted := lockedMemoryLimitExhaustedFn
	var exhausted atomic.Bool
	lockedMemoryProbe = func(int) error {
		if exhausted.Load() {
			return errors.New("limit dropped to zero")
		}
		return nil
	}
	lockedMemoryLimitExhaustedFn = func(int) bool {
		return exhausted.Load()
	}
	t.Cleanup(func() {
		lockedMemoryProbe = savedProbe
		lockedMemoryLimitExhaustedFn = savedExhausted
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := guarded(enclavePages, func() int {
			close(entered)
			<-release
			return 1
		}, nil)
		if err != nil {
			t.Errorf("holder guarded call failed: %v", err)
		}
	}()
	<-entered

	// Drop the limit while the holder keeps memguardActive > 0.
	exhausted.Store(true)
	called := false
	_, err := guarded(enclavePages, func() int {
		called = true
		return 1
	}, nil)
	close(release)
	wg.Wait()

	if !errors.Is(err, ErrLockedMemory) {
		t.Fatalf("err = %v, want ErrLockedMemory when limit drops mid-flight", err)
	}
	if called {
		t.Fatal("op ran despite exhausted locked-memory limit")
	}
}

// BenchmarkResolverResolveRevealConcurrent64 measures 64-way concurrent
// Resolver.Resolve + Secret.Reveal throughput and p50/p99 latency.
func BenchmarkResolverResolveRevealConcurrent64(b *testing.B) {
	const workers = 64
	r := resolverWith(map[string]string{"ANTHROPIC_API_KEY": probe})
	if _, err := r.Resolve("anthropic"); err != nil {
		b.Fatalf("warm Resolve: %v", err)
	}

	latencies := make([]time.Duration, b.N)
	var idx atomic.Int64
	var wg sync.WaitGroup

	b.ResetTimer()
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(idx.Add(1) - 1)
				if i >= b.N {
					return
				}
				opStart := time.Now()
				s, err := r.Resolve("anthropic")
				if err != nil {
					b.Errorf("Resolve: %v", err)
					return
				}
				if _, err := s.Reveal(); err != nil {
					b.Errorf("Reveal: %v", err)
					return
				}
				latencies[i] = time.Since(opStart)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	b.StopTimer()

	if b.N > 0 && elapsed > 0 {
		slices.Sort(latencies)
		p50 := latencies[len(latencies)/2]
		p99Idx := (len(latencies)*99 + 99) / 100
		if p99Idx >= len(latencies) {
			p99Idx = len(latencies) - 1
		}
		p99 := latencies[p99Idx]
		b.ReportMetric(float64(b.N)/elapsed.Seconds(), "ops/s")
		b.ReportMetric(float64(p50.Microseconds())/1000.0, "p50_ms")
		b.ReportMetric(float64(p99.Microseconds())/1000.0, "p99_ms")
	}
}
