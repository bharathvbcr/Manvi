//go:build darwin || linux

package credentials

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// lockedMemChildEnv switches this test binary into the child half of
// TestSealingFailsClosedWithoutLockedMemory. Its value names the phase.
const lockedMemChildEnv = "MANVI_CREDENTIALS_LOCKED_MEM_CHILD"

// Markers the child prints. None of them carries a credential.
const (
	markerFailedClosed  = "LOCKED-MEM: failed closed"
	markerSealed        = "LOCKED-MEM: sealed without locked memory"
	markerNotEnforced   = "LOCKED-MEM: mlock limit not enforced here"
	fakeLockedMemKey    = "fake-key-for-locked-memory-test-0000"
	lockedMemChildBound = 20 * time.Second
)

// TestSealingFailsClosedWithoutLockedMemory: when the process cannot get
// locked memory, sealing a credential must return an error, and promptly.
//
// memguard v0.23.0 answers a failed mlock inside core.NewBuffer with
// core.Panic, whose Purge takes the key mutex and then the key coffer's mutex.
// Both callers that allocate on the sealing path already hold one of those —
// getOrCreateKey holds keyMtx across NewCoffer, Coffer.View holds the coffer
// across NewBuffer(32) — and Go mutexes are not reentrant, so the goroutine
// blocks on itself forever. A Vani test hung 9m25s in exactly that frame.
//
// The failure is made deterministic by lowering RLIMIT_MEMLOCK to zero in a
// child process, which is the only process whose limit the test may touch. The
// parent bounds the child: on code that deadlocks the child is killed and the
// test fails as a hang, never by hanging the suite.
//
// The phases cover every memguard allocation this package makes. memguard
// deadlocks on two different locks: "cold" fails the first allocation of the
// process (the key coffer, under keyMtx); "warm" seals once with memory
// available, so the key exists, and then fails the per-seal key view (under
// the coffer mutex). "reveal" and "watch" open a credential sealed while
// memory was available; there memguard does not deadlock but completes a Purge
// and panics, which wipes every buffer in the process — the scrubber's
// included — so it is no more acceptable than the hang.
func TestSealingFailsClosedWithoutLockedMemory(t *testing.T) {
	if phase := os.Getenv(lockedMemChildEnv); phase != "" {
		lockedMemChild(phase)
		return
	}
	for _, phase := range []string{"cold", "warm", "reveal", "watch"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), lockedMemChildBound)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSealingFailsClosedWithoutLockedMemory$", "-test.count=1")
			cmd.Env = append(os.Environ(), lockedMemChildEnv+"="+phase)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			err := cmd.Run()
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("sealing without locked memory hung for %s instead of failing closed; child output:\n%s", lockedMemChildBound, tail(out.Bytes()))
			}
			text := out.String()
			switch {
			case bytes.Contains(out.Bytes(), []byte(markerNotEnforced)):
				t.Skipf("this kernel does not enforce RLIMIT_MEMLOCK on mlock; the failure cannot be forced here")
			case bytes.Contains(out.Bytes(), []byte(markerSealed)):
				t.Fatalf("a credential was sealed with no locked memory available — that is a silent downgrade, not a fail-closed error:\n%s", tail(out.Bytes()))
			case !bytes.Contains(out.Bytes(), []byte(markerFailedClosed)):
				t.Fatalf("child exited (%v) without failing closed:\n%s", err, tail([]byte(text)))
			}
			if bytes.Contains(out.Bytes(), []byte(fakeLockedMemKey)) {
				t.Fatal("the child's output carried the credential value")
			}
			for _, line := range bytes.Split(out.Bytes(), []byte("\n")) {
				if bytes.HasPrefix(line, []byte("LOCKED-MEM:")) {
					t.Logf("child: %s", line)
				}
			}
		})
	}
}

// lockedMemChild runs one phase and exits; it never returns to the test
// framework, so its own result is only what it prints.
func lockedMemChild(phase string) {
	env := map[string]string{"ANTHROPIC_API_KEY": fakeLockedMemKey}
	r := resolverWith(env)
	var sealed Secret
	if phase != "cold" {
		var err error
		if sealed, err = r.Resolve("anthropic"); err != nil {
			fmt.Println("LOCKED-MEM: warm-up seal failed:", err)
			os.Exit(3)
		}
	}
	if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
		fmt.Println("LOCKED-MEM: setrlimit:", err)
		os.Exit(3)
	}
	if mlockStillWorks() {
		fmt.Println(markerNotEnforced)
		os.Exit(0)
	}
	switch phase {
	case "warm":
		// Rotate the environment value so Resolve misses its cache and must
		// allocate a fresh locked buffer through guarded, failing closed.
		env["ANTHROPIC_API_KEY"] = fakeLockedMemKey + "-rotated"
	case "reveal":
		// An uncached NewSecret allocation must fail closed when locked memory
		// is unavailable, and Reveal must report that error rather than "".
		uncached := NewSecret(fakeLockedMemKey, "ANTHROPIC_API_KEY")
		if _, err := uncached.Reveal(); err != nil {
			fmt.Println(markerFailedClosed+":", err)
			os.Exit(0)
		}
		fmt.Println("LOCKED-MEM: revealed uncached secret without locked memory")
		os.Exit(1)
	case "watch":
		// Watch has no error to return; refusing to arm is what failing
		// closed can mean for it, and the process must survive to say so.
		s := NewScrubber()
		s.Watch(sealed)
		if s.Count() != 0 {
			fmt.Println("LOCKED-MEM: armed the scrubber without locked memory")
			os.Exit(1)
		}
		if got := s.Clean("echo " + fakeLockedMemKey); !strings.HasPrefix(got, Withheld) {
			fmt.Println("LOCKED-MEM: an unarmed scrubber passed text on as cleaned")
			os.Exit(1)
		}
		fmt.Println(markerFailedClosed + ": scrubber unarmed and withholding")
		os.Exit(0)
	}
	_, err := r.Resolve("anthropic")
	if err == nil {
		fmt.Println(markerSealed)
		os.Exit(1)
	}
	fmt.Println(markerFailedClosed+":", err)
	os.Exit(0)
}

// mlockStillWorks reports whether one page can still be locked, which is what
// the child needs to be false before its result means anything.
func mlockStillWorks() bool {
	page, err := unix.Mmap(-1, 0, os.Getpagesize(), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return false
	}
	defer func() { _ = unix.Munmap(page) }()
	if err := unix.Mlock(page); err != nil {
		return false
	}
	_ = unix.Munlock(page)
	return true
}

func tail(b []byte) string {
	const max = 4000
	if len(b) > max {
		b = b[len(b)-max:]
	}
	return string(b)
}

const unlockedChildEnv = "MANVI_CREDENTIALS_UNLOCKED_OPTIN_CHILD"

// TestPreflightLockedMemoryDiagnosticUnderZeroMemlock verifies that when
// RLIMIT_MEMLOCK=0 and opt-in is disabled, PreflightLockedMemory fails closed
// with ErrLockedMemory and includes the current soft limit and remediation
// guidance (--ulimit memlock=-1:-1 / ulimit -l).
func TestPreflightLockedMemoryDiagnosticUnderZeroMemlock(t *testing.T) {
	if os.Getenv(unlockedChildEnv) == "preflight" {
		if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
			fmt.Println("LOCKED-MEM: setrlimit:", err)
			os.Exit(3)
		}
		if mlockStillWorks() {
			fmt.Println(markerNotEnforced)
			os.Exit(0)
		}
		pf, err := PreflightLockedMemory()
		if err == nil || !errors.Is(err, ErrLockedMemory) {
			fmt.Printf("unexpected preflight result: pf=%+v err=%v\n", pf, err)
			os.Exit(1)
		}
		if pf == nil || pf.Available || !pf.LimitKnown || pf.SoftLimitBytes != 0 {
			fmt.Printf("unexpected preflight struct: %+v\n", pf)
			os.Exit(1)
		}
		fmt.Println("PREFLIGHT-DIAG:", err.Error())
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), lockedMemChildBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPreflightLockedMemoryDiagnosticUnderZeroMemlock$", "-test.count=1")
	cmd.Env = append(os.Environ(), unlockedChildEnv+"=preflight")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if bytes.Contains(out.Bytes(), []byte(markerNotEnforced)) {
		t.Skip("kernel does not enforce RLIMIT_MEMLOCK on mlock")
	}
	if err != nil {
		t.Fatalf("child failed (%v):\n%s", err, tail(out.Bytes()))
	}
	text := out.String()
	for _, want := range []string{"RLIMIT_MEMLOCK soft limit is 0 bytes", "--ulimit memlock=-1:-1", "ulimit -l", AllowUnlockedCredentialsEnv} {
		if !strings.Contains(text, want) {
			t.Fatalf("preflight diagnostic missing %q:\n%s", want, text)
		}
	}
}

// TestUnlockedCredentialsOptInUnderZeroMemlock verifies that under
// RLIMIT_MEMLOCK=0 with explicit opt-in enabled, a warning is logged,
// credentials seal/reveal/scrub cleanly, and Close() zeroes the backing bytes.
func TestUnlockedCredentialsOptInUnderZeroMemlock(t *testing.T) {
	if os.Getenv(unlockedChildEnv) == "optin" {
		if err := unix.Setrlimit(unix.RLIMIT_MEMLOCK, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
			fmt.Println("LOCKED-MEM: setrlimit:", err)
			os.Exit(3)
		}
		if mlockStillWorks() {
			fmt.Println(markerNotEnforced)
			os.Exit(0)
		}
		var warn bytes.Buffer
		if !ConfigureUnlockedCredentials(false, &warn) {
			fmt.Println("expected ConfigureUnlockedCredentials to enable from env")
			os.Exit(1)
		}
		if !strings.Contains(warn.String(), "WARNING") {
			fmt.Println("expected startup warning when unlocked fallback is enabled")
			os.Exit(1)
		}
		r := resolverWith(map[string]string{"ANTHROPIC_API_KEY": fakeLockedMemKey})
		sec, err := r.Resolve("anthropic")
		if err != nil {
			fmt.Println("Resolve failed with opt-in:", err)
			os.Exit(1)
		}
		got, err := sec.Reveal()
		if err != nil || got != fakeLockedMemKey {
			fmt.Printf("Reveal mismatch: err=%v len=%d\n", err, len(got))
			os.Exit(1)
		}
		// Keep a direct reference to the backing unlocked slice to verify Close zeroes it.
		backing := sec.handle.unlocked
		if len(backing) == 0 {
			fmt.Println("expected unlocked backing buffer under RLIMIT_MEMLOCK=0")
			os.Exit(1)
		}
		scrubber := NewScrubber()
		scrubber.Watch(sec)
		if scrubber.Count() != 1 {
			fmt.Printf("expected scrubber to watch 1 secret, got %d\n", scrubber.Count())
			os.Exit(1)
		}
		cleaned := scrubber.Clean("leaked=" + fakeLockedMemKey)
		if strings.Contains(cleaned, fakeLockedMemKey) || !strings.Contains(cleaned, Redacted) {
			fmt.Println("scrubber did not redact credential")
			os.Exit(1)
		}
		scrubBacking := scrubber.values[0].unlocked
		sec.Close()
		scrubber.Close()
		for i, b := range backing {
			if b != 0 {
				fmt.Printf("secret unlocked byte %d was not zeroed on Close\n", i)
				os.Exit(1)
			}
		}
		for i, b := range scrubBacking {
			if b != 0 {
				fmt.Printf("scrubber unlocked byte %d was not zeroed on Close\n", i)
				os.Exit(1)
			}
		}
		if _, err := sec.Reveal(); !errors.Is(err, errSecretWiped) {
			fmt.Printf("expected errSecretWiped after Close, got %v\n", err)
			os.Exit(1)
		}
		fmt.Println("OPTIN-OK:", strings.TrimSpace(warn.String()))
		os.Exit(0)
	}

	ctx, cancel := context.WithTimeout(context.Background(), lockedMemChildBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUnlockedCredentialsOptInUnderZeroMemlock$", "-test.count=1")
	cmd.Env = append(os.Environ(), unlockedChildEnv+"=optin", AllowUnlockedCredentialsEnv+"=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if bytes.Contains(out.Bytes(), []byte(markerNotEnforced)) {
		t.Skip("kernel does not enforce RLIMIT_MEMLOCK on mlock")
	}
	if err != nil {
		t.Fatalf("child failed (%v):\n%s", err, tail(out.Bytes()))
	}
	if !strings.Contains(out.String(), "OPTIN-OK:") || !strings.Contains(out.String(), "WARNING") {
		t.Fatalf("missing warning or success marker:\n%s", out.String())
	}
	if strings.Contains(out.String(), fakeLockedMemKey) {
		t.Fatal("child output leaked credential value")
	}
}
