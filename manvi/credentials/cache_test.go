package credentials

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestResolveAndRevealZeroProbesSteadyState verifies that steady-state
// concurrent Resolve + Reveal / RevealBytes on both environment and override
// paths never invoke lockedMemoryProbe (i.e. never enter guarded or acquire
// memguardSlot). Reintroducing per-call sealing or opening fails this test.
func TestResolveAndRevealZeroProbesSteadyState(t *testing.T) {
	const (
		envKey      = "sk-ant-steady-state-env-key-0123456789"  // #nosec G101 -- test fixture, not a credential
		overrideKey = "sk-ant-steady-state-override-9876543210" // #nosec G101 -- test fixture, not a credential
		workers     = 64
		iters       = 200
	)

	envResolver := resolverWith(map[string]string{"ANTHROPIC_API_KEY": envKey})
	// Warm the environment cache once before installing the probe counter.
	warmEnv, err := envResolver.Resolve("anthropic")
	if err != nil {
		t.Fatalf("warm env Resolve: %v", err)
	}
	if mustReveal(t, warmEnv) != envKey {
		t.Fatalf("warm env Reveal mismatch")
	}

	overrideResolver := resolverWith(nil)
	overrideResolver.Set("anthropic", NewSecret(overrideKey, "in-process"))
	warmOverride, err := overrideResolver.Resolve("anthropic")
	if err != nil {
		t.Fatalf("warm override Resolve: %v", err)
	}
	if mustReveal(t, warmOverride) != overrideKey {
		t.Fatalf("warm override Reveal mismatch")
	}

	var probes atomic.Int64
	saved := lockedMemoryProbe
	lockedMemoryProbe = func(pages int) error {
		probes.Add(1)
		return saved(pages)
	}
	t.Cleanup(func() { lockedMemoryProbe = saved })

	runPath := func(name string, r *Resolver, want string) {
		t.Helper()
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := range iters {
					s, err := r.Resolve("anthropic")
					if err != nil {
						t.Errorf("%s Resolve: %v", name, err)
						return
					}
					if i%2 == 0 {
						got, err := s.Reveal()
						if err != nil {
							t.Errorf("%s Reveal: %v", name, err)
							return
						}
						if got != want {
							t.Errorf("%s Reveal = %q, want %q", name, got, want)
							return
						}
					} else {
						err := s.RevealBytes(func(b []byte) error {
							if !bytes.Equal(b, []byte(want)) {
								return fmt.Errorf("got %q, want %q", b, want)
							}
							return nil
						})
						if err != nil {
							t.Errorf("%s RevealBytes: %v", name, err)
							return
						}
					}
				}
			}()
		}
		close(start)
		wg.Wait()
	}

	runPath("env", envResolver, envKey)
	runPath("override", overrideResolver, overrideKey)

	if got := probes.Load(); got != 0 {
		t.Fatalf("steady-state Resolve+Reveal triggered %d lockedMemoryProbe call(s), want 0", got)
	}
}

// TestResolverCacheInvalidationAndRotation verifies that environment rotation,
// Resolver.Set, and Resolver.Require immediately take effect without destroying
// buffers while concurrent Reveal / RevealBytes readers hold earlier Secrets.
func TestResolverCacheInvalidationAndRotation(t *testing.T) {
	var envMu sync.RWMutex
	env := map[string]string{"ANTHROPIC_API_KEY": "sk-ant-initial-key-0000000001"}

	r := NewResolver()
	r.lookup = func(name string) (string, bool) {
		envMu.RLock()
		defer envMu.RUnlock()
		v, ok := env[name]
		return v, ok
	}

	var probes atomic.Int64
	saved := lockedMemoryProbe
	lockedMemoryProbe = func(pages int) error {
		probes.Add(1)
		return saved(pages)
	}
	t.Cleanup(func() { lockedMemoryProbe = saved })

	first, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("initial Resolve: %v", err)
	}
	if mustReveal(t, first) != "sk-ant-initial-key-0000000001" {
		t.Fatal("initial Reveal mismatch")
	}
	if probes.Load() != 1 {
		t.Fatalf("cold Resolve triggered %d probes, want 1", probes.Load())
	}

	// Start concurrent readers holding `first` while we rotate the env var,
	// call Set, and call Require. Replacing cached buffers must never destroy
	// `first`'s buffer under active readers.
	stop := make(chan struct{})
	var readerWG sync.WaitGroup
	for range 8 {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
					v, err := first.Reveal()
					if err != nil || v != "sk-ant-initial-key-0000000001" {
						t.Errorf("concurrent Reveal on prior Secret failed: %q %v", v, err)
						return
					}
					err = first.RevealBytes(func(b []byte) error {
						if !bytes.Equal(b, []byte("sk-ant-initial-key-0000000001")) {
							return errors.New("byte mismatch")
						}
						return nil
					})
					if err != nil {
						t.Errorf("concurrent RevealBytes on prior Secret failed: %v", err)
						return
					}
				}
			}
		}()
	}

	// 1. Environment variable rotation immediately returns the new credential.
	envMu.Lock()
	env["ANTHROPIC_API_KEY"] = "sk-ant-rotated-key-0000000002"
	envMu.Unlock()

	rotated, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("rotated Resolve: %v", err)
	}
	if mustReveal(t, rotated) != "sk-ant-rotated-key-0000000002" {
		t.Fatal("rotated Reveal did not see updated env var")
	}
	if probes.Load() != 2 {
		t.Fatalf("rotated Resolve triggered %d total probes, want 2", probes.Load())
	}

	// 2. Resolver.Set invalidates the cached env entry and serves the override.
	overrideSec := NewSecret("sk-ant-override-key-0000000003", "in-process")
	r.Set("anthropic", overrideSec)
	got, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("override Resolve: %v", err)
	}
	if mustReveal(t, got) != "sk-ant-override-key-0000000003" {
		t.Fatal("override Reveal mismatch")
	}

	// Clearing the override falls back to env and re-seals because Set
	// invalidated the cached entry.
	probesBefore := probes.Load()
	r.Set("anthropic", Secret{})
	got, err = r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("post-clear Resolve: %v", err)
	}
	if mustReveal(t, got) != "sk-ant-rotated-key-0000000002" {
		t.Fatal("post-clear Reveal mismatch")
	}
	if probes.Load() != probesBefore+1 {
		t.Fatalf("expected 1 probe after Set invalidated cache, got %d", probes.Load()-probesBefore)
	}

	// 3. Resolver.Require invalidates the cached env entry for that provider.
	envMu.Lock()
	env["ALT_ANTHROPIC_KEY"] = "sk-ant-alt-key-0000000004"
	envMu.Unlock()
	r.Require(Requirement{
		Provider: "anthropic",
		EnvVars:  []string{"ALT_ANTHROPIC_KEY"},
	})
	got, err = r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("post-Require Resolve: %v", err)
	}
	if got.Source() != "ALT_ANTHROPIC_KEY" || mustReveal(t, got) != "sk-ant-alt-key-0000000004" {
		t.Fatalf("post-Require got source=%q val=%q", got.Source(), mustReveal(t, got))
	}

	close(stop)
	readerWG.Wait()
}

// TestWipedSecretBufferReturnsError verifies that if a Secret's locked buffer
// is destroyed (e.g. by a memguard Purge), Reveal and RevealBytes fail with an
// error instead of silently returning an empty credential, and Resolver re-seals.
func TestWipedSecretBufferReturnsError(t *testing.T) {
	r := resolverWith(map[string]string{"ANTHROPIC_API_KEY": probe})
	s, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	s.handle.buf.Destroy()

	if _, err := s.Reveal(); !errors.Is(err, errSecretWiped) {
		t.Fatalf("Reveal on wiped buffer = %v, want errSecretWiped", err)
	}
	if err := s.RevealBytes(func([]byte) error { return nil }); !errors.Is(err, errSecretWiped) {
		t.Fatalf("RevealBytes on wiped buffer = %v, want errSecretWiped", err)
	}

	// Resolver detects the dead cached buffer and allocates a fresh one.
	fresh, err := r.Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve after wipe: %v", err)
	}
	if mustReveal(t, fresh) != probe {
		t.Fatal("fresh Reveal mismatch after wipe")
	}
}

// BenchmarkResolveAndReveal64Way measures 64-way concurrent Resolve + Reveal
// throughput and p50/p99 latency on both environment and override paths.
func BenchmarkResolveAndReveal64Way(b *testing.B) {
	const (
		key     = "sk-ant-benchmark-credential-0123456789abcdef" // #nosec G101 -- test fixture, not a credential
		workers = 64
	)

	benchPath := func(b *testing.B, r *Resolver) {
		b.Helper()
		// Warm cache once.
		s, err := r.Resolve("anthropic")
		if err != nil {
			b.Fatalf("warm Resolve: %v", err)
		}
		v, err := s.Reveal()
		if err != nil || v != key {
			b.Fatalf("warm Reveal: %q %v", v, err)
		}

		// Collect per-op latency samples across 64 concurrent goroutines.
		latencies := make([][]time.Duration, workers)
		var remaining atomic.Int64
		remaining.Store(int64(b.N))

		var wg sync.WaitGroup
		start := make(chan struct{})
		b.ResetTimer()
		for w := range workers {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				local := make([]time.Duration, 0, b.N/workers+16)
				<-start
				for remaining.Add(-1) >= 0 {
					t0 := time.Now()
					sec, err := r.Resolve("anthropic")
					if err != nil {
						b.Errorf("Resolve: %v", err)
						return
					}
					val, err := sec.Reveal()
					if err != nil || val != key {
						b.Errorf("Reveal: %q %v", val, err)
						return
					}
					local = append(local, time.Since(t0))
				}
				latencies[w] = local
			}(w)
		}
		close(start)
		wg.Wait()
		b.StopTimer()

		all := make([]time.Duration, 0, b.N)
		for _, l := range latencies {
			all = append(all, l...)
		}
		if len(all) > 0 {
			slices.Sort(all)
			p50 := all[len(all)*50/100]
			p99 := all[len(all)*99/100]
			b.ReportMetric(float64(p50.Nanoseconds())/1e3, "p50-us")
			b.ReportMetric(float64(p99.Nanoseconds())/1e3, "p99-us")
		}
	}

	b.Run("env_path", func(b *testing.B) {
		r := resolverWith(map[string]string{"ANTHROPIC_API_KEY": key})
		benchPath(b, r)
	})

	b.Run("override_path", func(b *testing.B) {
		r := resolverWith(nil)
		r.Set("anthropic", NewSecret(key, "in-process"))
		benchPath(b, r)
	})
}
